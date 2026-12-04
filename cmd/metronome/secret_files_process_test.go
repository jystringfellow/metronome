package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServeSecretFilesProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "metronome")
	buildCtx, cancelBuild := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, "./")
	build.WaitDelay = 5 * time.Second
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build metronome: %v\n%s", err, output)
	}
	const secret = "example-process-token-for-hash"
	secretPath, resultPath := filepath.Join(dir, "credential"), filepath.Join(dir, "result")
	if err := os.WriteFile(secretPath, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	const stub = `
digest=$(printf '%s' "${GH_TOKEN:?}" | sha256sum)
printf '%s\n%s\n' "${digest%% *}" "${GH_TOKEN_FILE+x}" > "$1.tmp"
mv "$1.tmp" "$1"
printf '%s\n' '{"items":[]}'`
	config, err := json.Marshal(map[string]any{
		"version": 1, "actor": "operator",
		"workstreams": []any{map[string]any{
			"name": "example", "intake": map[string]any{"every": "1h", "command": []string{"/bin/sh", "-ec", stub, "sh", resultPath}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "instance.json")
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, bin, "serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "test.db"),
		"--config", configPath, "--secret-files-only", "--secret-file", "GH_TOKEN")
	child.Dir, child.Env = dir, []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "GH_TOKEN_FILE=" + secretPath}
	child.WaitDelay = 5 * time.Second
	var stdout, stderr syncBuffer
	child.Stdout, child.Stderr = &stdout, &stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = child.Wait()
		close(exited)
	}()
	defer func() {
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = child.Process.Kill()
			<-exited
			t.Error("serve did not shut down gracefully")
		}
	}()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	wait := func(label string, check func() bool) {
		t.Helper()
		for !check() {
			select {
			case <-exited:
				t.Fatalf("serve exited while waiting for %s: %v", label, exitErr)
			case <-ctx.Done():
				t.Fatal("timed out waiting for", label)
			case <-ticker.C:
			}
		}
	}
	client := &http.Client{Timeout: time.Second}
	wait("readiness", func() bool {
		line, _, _ := strings.Cut(stdout.String(), "\n")
		fields := strings.Fields(line)
		if !strings.HasPrefix(line, "metronome serving on ") || len(fields) < 4 {
			return false
		}
		response, err := client.Get(fields[3] + "/readyz")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", child.Process.Pid))
	if err != nil || len(data) == 0 {
		t.Fatal("could not read serve procfs environment", err)
	}
	var foundPath bool
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("GH_TOKEN=")) {
			t.Fatal("serve inherited a direct GH_TOKEN entry")
		}
		foundPath = foundPath || bytes.Equal(entry, []byte("GH_TOKEN_FILE="+secretPath))
	}
	if !foundPath || bytes.Contains(data, []byte(secret)) {
		t.Fatal("serve procfs environment did not contain only the credential path")
	}
	wait("intake credential hash", func() bool {
		result, err := os.ReadFile(resultPath)
		if os.IsNotExist(err) {
			return false
		}
		if err != nil || string(result) != fmt.Sprintf("%x\n\n", sha256.Sum256([]byte(secret))) {
			t.Fatal("intake did not receive the correct value without its path variable")
		}
		return true
	})
}
