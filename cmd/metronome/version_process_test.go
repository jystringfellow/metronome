package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/buildinfo"
)

func TestServeReportsStampedBuild(t *testing.T) {
	goTool, err := exec.LookPath(filepath.Join(runtime.GOROOT(), "bin", "go"))
	if err != nil {
		goTool, err = exec.LookPath("go")
		if err != nil {
			t.Skip("Go tool not available")
		}
	}
	tmp := t.TempDir()
	var revision [20]byte
	rand.Read(revision[:])
	commit := hex.EncodeToString(revision[:])
	const version, olderVersion = "v1.4.2", "v1.2.0"
	const stamp = "-X github.com/jystringfellow/metronome/internal/buildinfo."
	buildCtx, stopBuild := context.WithTimeout(t.Context(), 5*time.Minute)
	defer stopBuild()
	buildStamped := func(name, version string) string {
		bin := filepath.Join(tmp, name)
		ldflags := stamp + "version=" + version + " " + stamp + "commit=" + commit + " " + stamp + "modified=false"
		build := exec.CommandContext(buildCtx, goTool, "build", "-o", bin, "-ldflags", ldflags, "./")
		build.Env = append(os.Environ(), "GOTMPDIR="+tmp)
		build.WaitDelay = 5 * time.Second
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build stamped binary %s: %v\n%s", version, err, output)
		}
		return bin
	}
	bin := buildStamped("metronome", version)
	olderCLI := buildStamped("metronome-older", olderVersion)

	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(key, "METRONOME_") || key == "HOME" || key == "XDG_CONFIG_HOME" || key == "TMPDIR"
	})
	env = append(env, "HOME="+tmp, "XDG_CONFIG_HOME="+tmp, "TMPDIR="+tmp)
	child := exec.Command(bin, "serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(tmp, "metronome.db"), "--tick", "1h")
	child.Dir, child.Env = tmp, env
	var stderr syncBuffer
	child.Stderr = &stderr
	stdout, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stdout = writer
	if err := child.Start(); err != nil {
		_ = writer.Close()
		_ = stdout.Close()
		t.Fatal(err)
	}
	_ = writer.Close()
	exited, drained := make(chan struct{}), make(chan struct{})
	var exitErr error
	go func() {
		exitErr = child.Wait()
		close(exited)
	}()
	firstLine := make(chan string, 1)
	go func() {
		defer close(drained)
		reader := bufio.NewReader(stdout)
		line, _ := reader.ReadString('\n')
		firstLine <- line
		_, _ = io.Copy(io.Discard, reader)
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = stdout.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, done := range []<-chan struct{}{exited, drained} {
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("could not clean up serve child")
			}
		}
	})

	startCtx, stopStart := context.WithTimeout(t.Context(), 15*time.Second)
	defer stopStart()
	var serverURL string
	select {
	case line := <-firstLine:
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.HasPrefix(line, "metronome serving on ") || !strings.HasPrefix(fields[3], "http://127.0.0.1:") {
			t.Fatalf("invalid startup line %q; stderr: %s", line, &stderr)
		}
		serverURL = fields[3]
	case <-exited:
		t.Fatalf("serve exited: %v; stderr: %s", exitErr, &stderr)
	case <-startCtx.Done():
		t.Fatalf("no startup line; stderr: %s", &stderr)
	}

	assertBuild := func(label string, info *buildinfo.Info) {
		t.Helper()
		if info == nil || info.Version != version || info.Commit != commit || info.Modified == nil || *info.Modified {
			t.Fatalf("%s: got %+v, want %s %s modified false", label, info, version, commit)
		}
	}
	pollCtx, stopPoll := context.WithTimeout(t.Context(), 15*time.Second)
	defer stopPoll()
	client := &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-exited:
			t.Fatalf("serve exited: %v; stderr: %s", exitErr, &stderr)
		default:
		}
		req, err := http.NewRequestWithContext(pollCtx, http.MethodGet, serverURL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			var health struct {
				Status string `json:"status"`
				buildinfo.Info
			}
			decodeErr := json.NewDecoder(resp.Body).Decode(&health)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if decodeErr != nil || health.Status != "ok" {
					t.Fatalf("invalid health: %+v; %v", health, decodeErr)
				}
				assertBuild("healthz", &health.Info)
				break
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		select {
		case <-exited:
			t.Fatalf("serve exited: %v; stderr: %s", exitErr, &stderr)
		case <-pollCtx.Done():
			t.Fatalf("healthz deadline: %v; stderr: %s", err, &stderr)
		case <-poll.C:
		}
	}

	versionCtx, stopVersion := context.WithTimeout(t.Context(), 15*time.Second)
	defer stopVersion()
	command := exec.CommandContext(versionCtx, bin, "--server", serverURL, "version", "--json")
	command.Dir, command.Env, command.WaitDelay = tmp, env, 5*time.Second
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("version: %v\n%s", err, output)
	}
	var reported struct {
		CLI         *buildinfo.Info `json:"cli"`
		Server      *buildinfo.Info `json:"server"`
		ServerError string          `json:"server_error"`
	}
	if err := json.Unmarshal(output, &reported); err != nil || reported.ServerError != "" {
		t.Fatalf("version response: %s; %v", output, err)
	}
	assertBuild("cli", reported.CLI)
	assertBuild("server", reported.Server)

	skew := exec.CommandContext(versionCtx, olderCLI, "--server", serverURL, "version")
	skew.Dir, skew.Env, skew.WaitDelay = tmp, env, 5*time.Second
	var skewOut, skewErr bytes.Buffer
	skew.Stdout, skew.Stderr = &skewOut, &skewErr
	if err := skew.Run(); err != nil {
		t.Fatalf("older CLI version: %v\n%s%s", err, &skewOut, &skewErr)
	}
	if !strings.Contains(skewErr.String(), "warning: this CLI is "+olderVersion+" but the server is "+version) {
		t.Fatalf("older CLI against %s server printed no skew warning: stdout %q stderr %q", version, &skewOut, &skewErr)
	}
}
