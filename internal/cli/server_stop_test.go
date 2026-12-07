package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func serverStopHelper(args []string) (int, error) {
	mode, dir := args[0], args[1]
	write := func(name, value string) error { return os.WriteFile(filepath.Join(dir, name), []byte(value), 0600) }
	if mode == "descendant" || mode == "escaped" {
		signal.Ignore(syscall.SIGTERM)
		if err := write("descendant", strconv.Itoa(os.Getpid())); err != nil {
			return 99, err
		}
		time.Sleep(12 * time.Second)
		return 0, nil
	}
	signals := make(chan os.Signal, 10)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	switch os.Getenv("METRONOME_STAGE") {
	case "plan":
		if err := os.WriteFile(os.Getenv("METRONOME_PLAN_FILE"), []byte(`[{"title":"Example","repo":"acme/app"}]`), 0600); err != nil {
			return 99, err
		}
	case "release":
		if err := os.WriteFile(os.Getenv("METRONOME_RELEASE_FILE"), []byte(`{"outcome":"released","summary":"Verified","evidence":"https://example.com/release"}`), 0600); err != nil {
			return 99, err
		}
	default:
		if err := os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte("example/branch"), 0600); err != nil {
			return 99, err
		}
	}
	if strings.Contains(mode, "tree") || mode == "pipe" || mode == "ignore-pipe" {
		descendant := "descendant"
		if mode == "escaped-tree" {
			descendant = "escaped"
		}
		cmd := exec.Command(os.Args[0], "server-stop-helper", descendant, dir)
		if mode != "redirected-tree" {
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		}
		if mode == "escaped-tree" {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		}
		if err := cmd.Start(); err != nil {
			return 99, err
		}
		deadline := time.Now().Add(5 * time.Second)
		for !fileExists(filepath.Join(dir, "descendant")) {
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				return 99, fmt.Errorf("descendant not ready")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := write("ready", strconv.Itoa(os.Getpid())); err != nil {
		return 99, err
	}
	if mode == "ignore-tree" || mode == "ignore-pipe" {
		time.Sleep(12 * time.Second)
		return 0, nil
	}
	select {
	case <-signals:
		file, err := os.OpenFile(filepath.Join(dir, "signals"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 99, err
		}
		_, err = file.WriteString("TERM\n")
		_ = file.Close()
		if err != nil {
			return 99, err
		}
		// Exercise cleanup and a nonzero trap exit after the delivered stop.
		select {
		case <-signals:
			_ = write("repeated", "TERM")
		case <-time.After(25 * time.Millisecond):
		}
		return 7, write("cleaned", "yes")
	case <-time.After(12 * time.Second):
		return 99, fmt.Errorf("no stop received")
	}
}

func cleanupStopHelpers(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for _, name := range []string{"ready", "descendant"} {
			data, _ := os.ReadFile(filepath.Join(dir, name))
			pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			if pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

func stopResponse(reason, id string) *http.Response {
	payload, _ := json.Marshal(map[string]string{"code": "conflict", "message": fmt.Sprintf("run %s is closed (%s)", id, reason)})
	return &http.Response{StatusCode: 409, Body: io.NopCloser(bytes.NewReader(payload))}
}

func processRunning(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return false
	}
	// An orphan can be a zombie until the host reaps it. It has terminated.
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		_, state, _ := strings.Cut(string(data), ") ")
		return !strings.HasPrefix(state, "Z ")
	}
	cmd := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid))
	data, err := cmd.Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(data)), "Z")
}

func TestRunServerStopFencesArtifacts(t *testing.T) {
	for _, stage := range []string{"execute", "plan", "release"} {
		for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped, flow.CloseReleased, flow.CloseLeaseExpired} {
			t.Run(stage+"/"+reason, func(t *testing.T) {
				t.Cleanup(cli.SetServerStopGrace(2 * time.Second))
				var e *env
				switch stage {
				case "plan":
					e = newEnv(t)
					seedPlanning(e)
				case "release":
					e = newEnv(t)
					seedRelease(e)
				default:
					e = newBriefEnv(t)
				}
				dir := t.TempDir()
				cleanupStopHelpers(t, dir)
				original := e.http.Transport
				var closed atomic.Bool
				var writes, reads atomic.Int32
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/heartbeat") && fileExists(filepath.Join(dir, "ready")) {
						closed.Store(true)
						return stopResponse(reason, strings.Split(req.URL.Path, "/")[3]), nil
					}
					if closed.Load() {
						if req.Method == "POST" {
							writes.Add(1)
						}
						if req.URL.Path == "/v1/runs/R1" {
							reads.Add(1)
						}
					}
					return original.RoundTrip(req)
				})
				source := new(recordingPR)
				deps := e.deps()
				deps.PROpener, deps.GitHub = source, source
				options := []string{"run", "--runner", "example", "--stage", stage, "--every", "5ms"}
				if stage == "execute" {
					options = append(options, "--open-pr")
				}
				options = append(options, "--")
				options = append(options, helper(t, "server-stop-helper", "trap", dir)...)
				var out bytes.Buffer
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				start := time.Now()
				code := cli.RunWithDeps(ctx, as("pat", options...), &out, &out, deps)
				if code != 7 || time.Since(start) > 6*time.Second || !fileExists(filepath.Join(dir, "cleaned")) || fileExists(filepath.Join(dir, "repeated")) || writes.Load() != 0 || reads.Load() != 0 {
					t.Fatalf("code=%d writes=%d reads=%d output=%s", code, writes.Load(), reads.Load(), out.String())
				}
				signals, _ := os.ReadFile(filepath.Join(dir, "signals"))
				if string(signals) != "TERM\n" {
					t.Fatalf("signals %q", signals)
				}
				// The PR source records calls; no PR was created from the prewritten branch.
				if source.creates != 0 || source.reads != 0 {
					t.Fatalf("unexpected PR calls: %+v", source)
				}
				if strings.Contains(out.String(), "submitted") || strings.Contains(out.String(), "proposed plan") || strings.Contains(out.String(), "reported released") {
					t.Fatal(out.String())
				}
			})
		}
	}
}

func TestServerStopBoundedTeardown(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		for _, mode := range []string{"ignore-tree", "early-tree", "redirected-tree", "escaped-tree", "pipe", "ignore-pipe"} {
			t.Run(reason+"/"+mode, func(t *testing.T) {
				grace := 2 * time.Second
				if mode == "ignore-tree" || mode == "ignore-pipe" {
					grace = 150 * time.Millisecond
				}
				t.Cleanup(cli.SetServerStopGrace(grace))
				e := newBriefEnv(t)
				dir := t.TempDir()
				cleanupStopHelpers(t, dir)
				original := e.http.Transport
				var reads atomic.Int32
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/heartbeat") && fileExists(filepath.Join(dir, "ready")) {
						return stopResponse(reason, "R1"), nil
					}
					if req.URL.Path == "/v1/runs/R1" {
						reads.Add(1)
						return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
					}
					if req.URL.Path == "/v1/claims" && fileExists(filepath.Join(dir, "ready")) {
						return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("finished"))}, nil
					}
					return original.RoundTrip(req)
				})
				command := "dispatch"
				if mode == "pipe" || mode == "ignore-pipe" {
					command = "run"
				}
				options := []string{command, "--runner", "example", "--every", "5ms", "--"}
				options = append(options, helper(t, "server-stop-helper", mode, dir)...)
				start := time.Now()
				out, code := e.run("pat", options...)
				elapsed := time.Since(start)
				if elapsed > 2*grace+4*time.Second || reads.Load() != 0 {
					t.Fatalf("elapsed=%s reads=%d code=%d: %s", elapsed, reads.Load(), code, out)
				}
				if command == "dispatch" && !strings.Contains(out, "closed by the server ("+reason+"); stopped its command") {
					t.Fatal(out)
				}
				if mode == "pipe" && code != 7 {
					t.Fatal(code, out)
				}
				if mode == "ignore-pipe" {
					if code != 128+int(syscall.SIGKILL) || elapsed < grace {
						t.Fatalf("code=%d elapsed=%s: %s", code, elapsed, out)
					}
					data, err := os.ReadFile(filepath.Join(dir, "ready"))
					if err != nil {
						t.Fatal(err)
					}
					pid, err := strconv.Atoi(string(data))
					if err != nil {
						t.Fatal(err)
					}
					if processRunning(pid) {
						t.Fatal("standalone leader survived SIGKILL")
					}
				}
				data, err := os.ReadFile(filepath.Join(dir, "descendant"))
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(string(data))
				if err != nil {
					t.Fatal(err)
				}
				if mode == "pipe" || mode == "ignore-pipe" || mode == "escaped-tree" {
					if !processRunning(pid) {
						t.Fatal("escaped descendant should survive PID/group-only stop")
					}
				} else {
					waitFor(t, func() bool { return !processRunning(pid) })
					if elapsed < grace {
						t.Fatalf("did not allow grace: %s", elapsed)
					}
				}
				if mode != "ignore-tree" && mode != "ignore-pipe" && !fileExists(filepath.Join(dir, "cleaned")) {
					t.Fatal("leader cleanup missing")
				}
			})
		}
	}
}

func TestDispatchServerStopFailureAccounting(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped, flow.CloseReleased, flow.CloseLeaseExpired} {
		t.Run(reason, func(t *testing.T) {
			t.Cleanup(cli.SetServerStopGrace(2 * time.Second))
			e := newBriefEnv(t)
			dir := t.TempDir()
			cleanupStopHelpers(t, dir)
			original := e.http.Transport
			var reads, stops atomic.Int32
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/runs/R2/heartbeat" && fileExists(filepath.Join(dir, "ready")) {
					// Release tracker capacity while the fake server reports the chosen reason.
					clone := req.Clone(req.Context())
					clone.URL.Path = "/v1/runs/R2/release"
					resp, err := original.RoundTrip(clone)
					if err != nil {
						return nil, err
					}
					_ = resp.Body.Close()
					stops.Add(1)
					return stopResponse(reason, "R2"), nil
				}
				if req.URL.Path == "/v1/runs/R2" {
					reads.Add(1)
					return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
				}
				if req.URL.Path == "/v1/runs/R3/release" && !fileExists(filepath.Join(dir, "cleaned")) {
					t.Error("slot reused before cleanup")
				}
				return original.RoundTrip(req)
			})
			script := `if [ "$METRONOME_RUN_ID" = R2 ]; then exec "$1" server-stop-helper trap "$2"; fi; exit 3`
			helper(t) // Give the shell's Go helper the helper environment.
			out, code := e.run("pat", "dispatch", "--runner", "example", "--max-failures", "2", "--idle", "1ms", "--every", "5ms", "--", "sh", "-c", script, "runner", os.Args[0], dir)
			wantLast := "R2"
			if reason == flow.CloseSuperseded || reason == flow.CloseSliceDropped {
				wantLast = "R3"
			}
			if code != 1 || reads.Load() != 0 || stops.Load() != 1 || !strings.Contains(out, "last: "+wantLast+" (") || !strings.Contains(out, "after 2 consecutive failed runs") {
				t.Fatal(code, reads.Load(), stops.Load(), out)
			}
			if (reason == flow.CloseSuperseded || reason == flow.CloseSliceDropped) && !strings.Contains(out, "closed by the server ("+reason+"); stopped its command") {
				t.Fatal(out)
			}
		})
	}
}

func TestDispatchSupersededCloseEvidence(t *testing.T) {
	for _, closeReason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		for _, stage := range []string{"execute", "plan", "release"} {
			for _, mode := range []string{"clean", "nonzero", "read fails", "wrong run", "open run", "unknown reason", "invalid artifact", "output error", "flush error", "credential refusal"} {
				t.Run(closeReason+"/"+stage+"/"+mode, func(t *testing.T) {
					var e *env
					switch stage {
					case "plan":
						e = newEnv(t)
						seedPlanning(e)
					case "release":
						e = newEnv(t)
						seedRelease(e)
					default:
						e = newBriefEnv(t)
					}
					t.Setenv("TMPDIR", e.dir)
					e.url = "http://127.0.0.1"
					t.Setenv("METRONOME_TOKEN", "wrapper-token")
					wrapperAuth := "Bearer wrapper-token"
					if mode == "credential refusal" && stage == "plan" {
						// Secure standalone planning refuses to send without a claim token;
						// actor-authenticated planning over HTTP sends wrapper credentials.
						e.url = "http://example.com"
						t.Setenv("METRONOME_TOKEN", "")
						wrapperAuth = ""
					}
					original := e.http.Transport
					var reads, closeCalls int
					e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
						path := req.URL.Path
						if strings.HasSuffix(path, "/claims") {
							resp, err := original.RoundTrip(req)
							if err != nil || resp.StatusCode != 200 {
								return resp, err
							}
							var claim map[string]any
							if err := json.NewDecoder(resp.Body).Decode(&claim); err != nil {
								return nil, err
							}
							_ = resp.Body.Close()
							if mode != "credential refusal" || stage != "release" {
								claim["run_token"] = "run-scoped-token"
							} else {
								delete(claim, "run_token")
							}
							data, _ := json.Marshal(claim)
							resp.Body = io.NopCloser(bytes.NewReader(data))
							resp.ContentLength = int64(len(data))
							return resp, nil
						}
						if req.Method == "POST" && strings.HasPrefix(path, "/v1/runs/") && !strings.HasSuffix(path, "/heartbeat") {
							closeCalls++
							if strings.HasSuffix(path, "/propose") || strings.HasSuffix(path, "/release-report") {
								wantAuth := "Bearer run-scoped-token"
								if mode == "credential refusal" {
									wantAuth = wrapperAuth
								}
								if req.Header.Get("Authorization") != wantAuth {
									t.Error("report/proposal used unexpected credentials")
								}
								return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("unauthorized"))}, nil
							}
							if mode == "credential refusal" {
								if req.Header.Get("Authorization") != wrapperAuth {
									t.Error("execute close did not use wrapper credentials")
								}
								return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("unauthorized"))}, nil
							}
							return stopResponse(closeReason, strings.Split(path, "/")[3]), nil
						}
						if req.Method == "GET" && strings.HasPrefix(path, "/v1/runs/") && len(strings.Split(path, "/")) == 4 {
							reads++
							if req.Header.Get("Authorization") != wrapperAuth {
								t.Error("run read did not use wrapper credentials")
							}
							if mode == "read fails" {
								return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
							}
							run := flow.Run{ID: strings.Split(path, "/")[3], Closed: true, ClosedReason: closeReason}
							switch mode {
							case "wrong run":
								run.ID = "R999"
							case "open run":
								run.Closed = false
							case "unknown reason":
								run.ClosedReason = "unknown"
							}
							data, _ := json.Marshal(run)
							return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
						}
						return original.RoundTrip(req)
					})
					script := `printf example > "$METRONOME_BRANCH_FILE"`
					switch stage {
					case "plan":
						script = `printf '%s' '[{"title":"Example","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"`
					case "release":
						script = `printf '%s' '{"outcome":"released","summary":"Verified","evidence":"https://example.com/release"}' > "$METRONOME_RELEASE_FILE"`
					}
					if mode == "nonzero" {
						script += "; exit 3"
					}
					if mode == "invalid artifact" {
						script = `printf invalid > "${METRONOME_PLAN_FILE:-${METRONOME_RELEASE_FILE:-$METRONOME_BRANCH_FILE}}"`
						if stage == "execute" {
							script = `printf 'first\nsecond' > "$METRONOME_BRANCH_FILE"`
						}
					}
					var output bytes.Buffer
					var stdout io.Writer = &output
					if mode == "output error" || mode == "flush error" {
						stdout = stopErrorWriter{}
						if mode == "output error" {
							script += "; printf 'output\\n'"
						} else {
							script += "; printf fragment"
						}
					}
					source := new(recordingPR)
					deps := e.deps()
					deps.PROpener, deps.GitHub = source, source
					deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
					args := []string{"--server", e.url, "--as", "pat", "dispatch", "--runner", "example", "--stage", stage, "--every", "5m", "--max-failures", "1", "--", "sh", "-c", script}
					if stage == "execute" {
						args = append(args[:len(args)-4], append([]string{"--open-pr"}, args[len(args)-4:]...)...)
					}
					code := cli.RunWithDeps(t.Context(), args, stdout, &output, deps)
					if source.creates != 0 || source.reads != 0 {
						t.Fatalf("unexpected PR activity: %+v", source)
					}
					clean := mode == "clean"
					neutral := strings.Contains(output.String(), "closed by the server ("+closeReason+")")
					if clean != neutral || strings.Contains(output.String(), "; stopped its command") || (clean && code != 0) || (!clean && code != 1) || reads == 0 || closeCalls == 0 {
						t.Fatalf("code=%d neutral=%v reads=%d closes=%d output=%s", code, neutral, reads, closeCalls, output.String())
					}
				})
			}
		}
	}
}

type stopErrorWriter struct{}

func (stopErrorWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("output unavailable") }

func TestRunNonStoppingClosureReasons(t *testing.T) {
	for _, reason := range []string{flow.CloseSubmitted, flow.CloseFlagged, flow.CloseProposed, flow.CloseReported, "unknown", "superseded) trailing", ""} {
		t.Run(reason, func(t *testing.T) {
			e := newBriefEnv(t)
			ready, release := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
			original := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/heartbeat") && fileExists(ready) {
					return stopResponse(reason, "R1"), nil
				}
				return original.RoundTrip(req)
			})
			cmd := startRun(e, append([]string{"run", "--runner", "example", "--every", "5ms", "--"}, helper(t, "wait", ready, release, "stdout", "finished")...)...)
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "stopped renewing") })
			select {
			case <-cmd.done:
				t.Fatal("command was stopped")
			default:
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			cmd.expectExit(t, 0)
			if cmd.out.String() != "finished\n" {
				t.Fatal(cmd.out.String())
			}
		})
	}
}

func TestDispatchServerStopDrain(t *testing.T) {
	t.Cleanup(cli.SetServerStopGrace(2 * time.Second))
	e := newBriefEnv(t)
	dir := t.TempDir()
	cleanupStopHelpers(t, dir)
	original := e.http.Transport
	var reads atomic.Int32
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/heartbeat") && fileExists(filepath.Join(dir, "ready")) {
			// The first interrupt starts a drain without signalling the child.
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				return nil, err
			}
			return stopResponse(flow.CloseSuperseded, "R1"), nil
		}
		if req.URL.Path == "/v1/runs/R1" {
			reads.Add(1)
			return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
		}
		return original.RoundTrip(req)
	})
	args := append([]string{"dispatch", "--runner", "example", "--every", "5ms", "--"}, helper(t, "server-stop-helper", "trap", dir)...)
	out, code := e.run("pat", args...)
	if code != 0 || reads.Load() != 0 || !strings.Contains(out, "closed by the server (superseded); stopped its command") || !strings.Contains(out, "stopping; waiting for 1 running runs") {
		t.Fatal(code, reads.Load(), out)
	}
}

func TestSuccessfulCommandInheritedOutput(t *testing.T) {
	for _, command := range []string{"run", "dispatch"} {
		t.Run(command, func(t *testing.T) {
			t.Cleanup(cli.SetServerStopGrace(50 * time.Millisecond))
			e := newBriefEnv(t)
			dir := t.TempDir()
			cleanupStopHelpers(t, dir)
			script := `echo example > "$METRONOME_BRANCH_FILE"; sleep 30 & echo $! > "$1"`
			args := []string{command, "--runner", "example"}
			if command == "dispatch" {
				// Success between failures must reset the ordinary failure count.
				script = `if [ "$METRONOME_RUN_ID" != R3 ]; then exit 1; fi; ` + script
				args = append(args, "--idle", "1ms", "--max-failures", "3")
			}
			args = append(args, "--", "sh", "-c", script, "runner", filepath.Join(dir, "descendant"))
			out, code := e.run("pat", args...)
			if !strings.Contains(out, "output drain timed out; closed inherited output pipes") ||
				strings.Contains(out, "WaitDelay") || strings.Contains(out, "failed (submitted") {
				t.Fatal(code, out)
			}
			if command == "run" {
				if code != 0 || !strings.Contains(out, "submitted") {
					t.Fatal(code, out)
				}
			} else if code != 1 || !strings.Contains(out, "last: R6 (") || !strings.Contains(out, "after 3 consecutive failed runs") {
				t.Fatal(code, out)
			}
		})
	}
}

func TestCleanupStopHelpersShellPID(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	t.Run("cleanup", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "descendant"), []byte(fmt.Sprintf("%d\n", cmd.Process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		cleanupStopHelpers(t, dir)
	})
	waitFor(t, func() bool { return !processRunning(cmd.Process.Pid) })
}
