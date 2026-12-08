package skill

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if address := os.Getenv("METRONOME_SKILL_GIT_HELPER"); address != "" {
		os.Exit(runGitStreamHelper(address))
	}
	os.Exit(m.Run())
}

// The test binary impersonates Git only for this test's child environment. It
// sends a partial response and synchronizes over a control socket before waiting
// for cancellation, so the failure occurs during a stream rather than at startup.
func runGitStreamHelper(address string) int {
	control, err := net.Dial("tcp", address)
	if err != nil {
		return 1
	}
	defer control.Close()
	id := strings.Repeat("a", 40)
	switch os.Args[1] {
	case "ls-tree":
		_, err = fmt.Fprintf(os.Stdout, "100644 blob %s 4\tpartial", id)
	case "cat-file":
		_, err = bufio.NewReader(os.Stdin).ReadString('\n')
		if err == nil {
			_, err = fmt.Fprintf(os.Stdout, "%s blob 4\nx", id)
		}
	default:
		return 1
	}
	if err != nil {
		return 1
	}
	if _, err = control.Write([]byte{'R'}); err != nil {
		return 1
	}
	_, err = io.Copy(io.Discard, control)
	if err != nil {
		return 1
	}
	return 0
}

type streamErrorContext struct {
	context.Context
	terminal error
}

func (c streamErrorContext) Err() error {
	if c.Context.Err() != nil {
		return c.terminal
	}
	return nil
}

func TestFetchStreamContextErrors(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	helperDir := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(helperDir, name), binary, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, stage := range []string{"metadata", "blobs"} {
		for _, terminal := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(stage+"/"+terminal.Error(), func(t *testing.T) {
				listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				if err := listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				base, cancel := context.WithCancel(t.Context())
				defer cancel()
				// Trigger both terminal error kinds manually after the helper handshake;
				// no elapsed-time assumption decides whether cancellation is mid-stream.
				ctx := streamErrorContext{Context: base, terminal: terminal}
				env := []string{"PATH=" + helperDir, "SystemRoot=" + os.Getenv("SystemRoot"), "METRONOME_SKILL_GIT_HELPER=" + listener.Addr().String()}
				dir := t.TempDir()
				result := make(chan error, 1)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					if stage == "metadata" {
						limits, _ := ResolveLimits(Limits{})
						_, _, err := treeMetadata(ctx, dir, env, "tree", limits)
						result <- err
					} else {
						entry := Entry{Path: "file", Mode: 0100644, file: filepath.Join(dir, "blob"), size: 4}
						result <- fetchBlobs(ctx, dir, env, []Entry{entry}, []string{strings.Repeat("a", 40)})
					}
				}()
				t.Cleanup(func() { cancel(); listener.Close(); <-finished })
				control, err := listener.Accept()
				if err != nil {
					t.Fatalf("helper connection: %v", err)
				}
				defer control.Close()
				if err := control.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				var ready [1]byte
				if _, err := io.ReadFull(control, ready[:]); err != nil || ready[0] != 'R' {
					t.Fatalf("helper handshake: %v", err)
				}
				cancel()
				if err := <-result; !errors.Is(err, terminal) {
					t.Fatalf("parent error lost: want %v got %v", terminal, err)
				}
			})
		}
	}
}
