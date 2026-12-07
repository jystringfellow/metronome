package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestHeartbeatCloseReason(t *testing.T) {
	for _, test := range []struct{ message, want string }{
		{"run R1 is closed (superseded)", flow.CloseSuperseded},
		{"run R1 is closed (slice_dropped)", flow.CloseSliceDropped},
		{"run R1 is closed (released)", flow.CloseReleased},
		{"run R1 is closed (lease_expired)", flow.CloseLeaseExpired},
		{"run R1 is closed (submitted)", flow.CloseSubmitted},
		{"run R2 is closed (superseded)", ""},
		{"diagnostic: run R1 is closed (superseded)", ""},
		{"run R1 is closed (superseded) trailing", ""},
		{"run R1 is closed ((superseded))", ""},
		{"run R1 is closed (unknown)", "unknown"},
	} {
		err := &api.StatusError{Code: 409, Err: &flow.Error{Code: flow.CodeConflict, Message: test.message}}
		if got := heartbeatCloseReason(err, "R1"); got != test.want {
			t.Errorf("%q: %q, want %q", test.message, got, test.want)
		}
	}
	if heartbeatCloseReason(errors.New("run R1 is closed (superseded)"), "R1") != "" {
		t.Fatal("accepted arbitrary diagnostic")
	}
}

func TestQueuedServerStopPreservesReapedExit(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "dispatch"}[group], func(t *testing.T) {
			oldGrace, oldHook := serverStopGrace, localCommandLifecycle
			serverStopGrace = 50 * time.Millisecond
			t.Cleanup(func() { serverStopGrace, localCommandLifecycle = oldGrace, oldHook })
			// Keep a descendant holding output after the leader has actually been
			// reaped. The barrier below observes Wait, not a child's pre-exit marker.
			dir := t.TempDir()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			cmd := exec.Command("sh", "-c", `trap '' TERM; sleep 10 & echo $! > "$1"; read line; exit 3`, "runner", filepath.Join(dir, "descendant"))
			cmd.Stdin = reader
			if group {
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			}
			var output bytes.Buffer
			var mu sync.Mutex
			cmd.Stdout, cmd.Stderr = guardedOutput(&mu, &output), guardedOutput(&mu, &output)
			var pipes commandOutput
			if err := pipes.prepare(cmd); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				pipes.closeWriters()
				_, _ = pipes.finish()
				t.Fatal(err)
			}
			pipes.closeWriters()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				if group {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				data, _ := os.ReadFile(filepath.Join(dir, "descendant"))
				var pid int
				_, _ = fmt.Sscanf(string(data), "%d", &pid)
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			reaped := make(chan struct{})
			localCommandLifecycle = func(event string) {
				switch event {
				case "waited":
					close(reaped)
				case "stop":
					// Deliver stdin EOF only once the stop is queued and its handler paused.
					_ = writer.Close()
					select {
					case <-reaped:
					case <-time.After(3 * time.Second):
						t.Error("leader was not reaped")
					}
				}
			}
			stop := make(chan struct{})
			close(stop)
			a := app{group: group, errOut: io.Discard}
			outcome := a.waitLocalCommand(t.Context(), cmd, nil, false, stop)
			if outcome.stopped || outcome.code != 3 || outcome.err != nil {
				t.Fatalf("outcome: %+v", outcome)
			}
			<-reaped
			if forced, err := pipes.finish(); !forced || err != nil {
				t.Fatalf("pipe drain: forced=%t err=%v", forced, err)
			}
		})
	}
}

func TestLocalShutdownDoesNotEscalate(t *testing.T) {
	old := serverStopGrace
	serverStopGrace = 20 * time.Millisecond
	t.Cleanup(func() { serverStopGrace = old })
	cmd := exec.Command("sh", "-c", `trap 'sleep 0.1; exit 0' TERM; echo ready; while :; do sleep 0.01; done`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	reader, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	buf := make([]byte, 6)
	if _, err := io.ReadFull(reader, buf); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a := app{group: true, errOut: io.Discard}
	outcome := a.waitLocalCommand(ctx, cmd, nil, false, nil)
	if outcome.stopped || outcome.code != 0 {
		t.Fatalf("shutdown acquired escalation: %+v", outcome)
	}
}

// Use a minimal server-issued brief so these tests can control heartbeat and
// close responses independently of tracker state transitions.
func serverClosureBrief(stage string) brief {
	claim := api.BriefClaim{Stage: stage, RunID: "R1", ItemID: "I1", SliceID: "I1.1", Workstream: "default", LeaseUntil: time.Now().Add(time.Hour)}
	b := brief{Brief: api.Brief{Claim: claim, Item: api.BriefItem{ID: "I1"}}}
	switch stage {
	case "plan":
		b.Plan = &api.PlanningBrief{Claim: flow.PlanClaim{RunID: "R1", ItemID: "I1", LeaseUntil: claim.LeaseUntil}, Item: api.PlanningItem{BriefItem: api.BriefItem{ID: "I1"}}}
	case "release":
		b.Release = &api.ReleaseBrief{Claim: flow.ReleaseClaim{RunID: "R1", ItemID: "I1", LeaseUntil: claim.LeaseUntil}, Item: api.ReleaseItem{BriefItem: api.BriefItem{ID: "I1"}}}
	}
	return b
}

func serverClosureArtifact(stage string) string {
	switch stage {
	case "plan":
		return `printf '%s' '[{"title":"Example","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"`
	case "release":
		return `printf '%s' '{"outcome":"released","summary":"Verified","evidence":"https://example.com/release"}' > "$METRONOME_RELEASE_FILE"`
	default:
		return `printf example > "$METRONOME_BRANCH_FILE"`
	}
}

func closedRunResponse(reasons ...string) *http.Response {
	reason := flow.CloseSuperseded
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"R1","closed":true,"closed_reason":"%s"}`, reason)))}
}

func closedHeartbeatResponse(reasons ...string) *http.Response {
	reason := flow.CloseSuperseded
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"code":"conflict","message":"run R1 is closed (%s)"}`, reason)))}
}

func TestShutdownZeroExitCannotBeCleanSuperseded(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		for _, stage := range []string{"execute", "plan", "release"} {
			for _, heartbeat := range []bool{false, true} {
				for _, invalid := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/heartbeat=%t/invalid=%t", stage, heartbeat, invalid), func(t *testing.T) {
						ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
						defer cancel()
						dir := t.TempDir()
						ready, cleaned := filepath.Join(dir, "ready"), filepath.Join(dir, "cleaned")
						reaped := make(chan struct{})
						oldHook := localCommandLifecycle
						localCommandLifecycle = func(event string) {
							if event == "waited" {
								close(reaped)
							}
						}
						t.Cleanup(func() { localCommandLifecycle = oldHook })
						var closes, reads int
						client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
							switch {
							case strings.HasSuffix(req.URL.Path, "/heartbeat"):
								if err := waitDiagnosticFile(ctx, ready); err != nil {
									return nil, err
								}
								cancel()
								select {
								case <-reaped:
								case <-time.After(3 * time.Second):
									return nil, errors.New("child did not exit on cancellation")
								}
								return closedHeartbeatResponse(reason), nil
							case req.Method == "GET":
								reads++
								return closedRunResponse(reason), nil
							default:
								closes++
								return closedHeartbeatResponse(reason), nil
							}
						})}
						local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: client}, out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay}
						script := serverClosureArtifact(stage)
						if invalid {
							script = `printf invalid > "${METRONOME_PLAN_FILE:-${METRONOME_RELEASE_FILE:-$METRONOME_BRANCH_FILE}}"`
							if stage == "execute" {
								script = `printf 'first\nsecond' > "$METRONOME_BRANCH_FILE"`
							}
						}
						script += `; trap 'touch "$2"; exit 0' TERM; : > "$1"; while :; do sleep 0.01; done`
						every := time.Hour
						if heartbeat {
							every = time.Millisecond
						}
						options := runOptions{stage: stage, runner: "example", every: every, args: []string{"sh", "-c", script, "runner", ready, cleaned}}
						var raw runResult
						var result finishedRun
						done := make(chan struct{})
						go func() {
							defer close(done)
							result = local.dispatchRun(ctx, "R1", func(child *app) (runResult, error) {
								var err error
								raw, err = child.runClaim(ctx, serverClosureBrief(stage), options)
								return raw, err
							})
						}()
						defer func() { cancel(); <-done }()
						if !heartbeat {
							err := waitDiagnosticFile(ctx, ready)
							cancel()
							if err != nil {
								t.Fatal(err)
							}
						}
						<-done
						<-reaped
						if raw.childExitedZero || result.supersededCleanExit || result.stoppedByServer || result.reason != reason || !errors.Is(result.err, exitStatus(143)) {
							t.Fatalf("raw=%+v finished=%+v", raw, result)
						}
						if _, err := os.Stat(cleaned); err != nil {
							t.Fatal("zero-exit trap did not finish:", err)
						}
						wantCloses := 1
						if heartbeat {
							wantCloses = 0
						}
						if closes != wantCloses || reads == 0 {
							t.Fatalf("closes=%d reads=%d", closes, reads)
						}
					})
				}
			}
		}
	}
}

func TestSupersededRenewalReconciliationReadError(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		for _, stage := range []string{"plan", "release"} {
			for _, failRead := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/failRead=%t", stage, failRead), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					dir := t.TempDir()
					ready, exit := filepath.Join(dir, "ready"), filepath.Join(dir, "exit")
					reaped := make(chan struct{})
					oldHook := localCommandLifecycle
					localCommandLifecycle = func(event string) {
						if event == "waited" {
							close(reaped)
						}
					}
					t.Cleanup(func() { localCommandLifecycle = oldHook })
					var reads, closes int
					client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
						switch {
						case strings.HasSuffix(req.URL.Path, "/heartbeat"):
							if err := waitDiagnosticFile(ctx, ready); err != nil {
								return nil, err
							}
							if err := os.WriteFile(exit, nil, 0600); err != nil {
								return nil, err
							}
							// Deliver the conflict only after Wait has reaped an ordinary zero
							// exit, so the stop cannot own this completion.
							select {
							case <-reaped:
							case <-time.After(3 * time.Second):
								return nil, errors.New("child was not reaped")
							}
							return closedHeartbeatResponse(reason), nil
						case req.Method == "GET":
							reads++
							if failRead && reads == 1 {
								return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
							}
							return closedRunResponse(reason), nil
						default:
							closes++
							return closedHeartbeatResponse(reason), nil
						}
					})}
					local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: client}, out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay}
					script := serverClosureArtifact(stage) + `; : > "$1"; while [ ! -f "$2" ]; do sleep 0.01; done`
					options := runOptions{stage: stage, runner: "example", every: time.Millisecond, args: []string{"sh", "-c", script, "runner", ready, exit}}
					var raw runResult
					result := local.dispatchRun(ctx, "R1", func(child *app) (runResult, error) {
						var err error
						raw, err = child.runClaim(ctx, serverClosureBrief(stage), options)
						return raw, err
					})
					<-reaped
					if !raw.childExitedZero || !raw.supersededClose || result.stoppedByServer || result.supersededCleanExit == failRead || (raw.wrapperErr != nil) != failRead || reads != 2 || closes != 0 {
						t.Fatalf("reads=%d closes=%d raw=%+v finished=%+v", reads, closes, raw, result)
					}
					if failRead && !errors.Is(result.err, exitStatus(1)) {
						t.Fatal(result.err)
					}
				})
			}
		}
	}
}

// Keep Wait blocked until the stop handler has observed the zombie. A pre-exit
// marker or Signal(0) cannot prove this ordering.
func TestQueuedServerStopPreservesUnreapedExit(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		for _, group := range []bool{false, true} {
			for _, code := range []int{0, 3} {
				t.Run(fmt.Sprintf("group=%t/code=%d", group, code), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					dir := t.TempDir()
					pidFile := filepath.Join(dir, "pid")
					release := make(chan struct{})
					var once sync.Once
					unblock := func() { once.Do(func() { close(release) }) }
					defer unblock()
					old := localCommandLifecycle
					localCommandLifecycle = func(event string) {
						switch event {
						case "before wait":
							select {
							case <-release:
							case <-ctx.Done():
							}
						case "probed":
							unblock()
						}
					}
					defer func() { localCommandLifecycle = old }()
					var observed bool
					client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
						if strings.HasSuffix(req.URL.Path, "/heartbeat") {
							if err := waitDiagnosticFile(ctx, pidFile); err != nil {
								return nil, err
							}
							data, err := os.ReadFile(pidFile)
							if err != nil {
								return nil, err
							}
							var pid int
							if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
								return nil, err
							}
							for {
								exited, err := commandExited(pid)
								if err != nil {
									return nil, err
								}
								if exited {
									observed = true
									return closedHeartbeatResponse(reason), nil
								}
								if err := waitDelay(ctx, time.Millisecond); err != nil {
									return nil, err
								}
							}
						}
						if req.Method == "GET" {
							return closedRunResponse(reason), nil
						}
						t.Error("unexpected write after server closure:", req.URL.Path)
						return closedHeartbeatResponse(reason), nil
					})}
					local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: client}, out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay, terminal: func() bool { return false }}
					options := runOptions{runner: "example", every: time.Millisecond, args: []string{"sh", "-c", serverClosureArtifact("execute") + fmt.Sprintf("; echo $$ > \"$1.tmp\" && mv \"$1.tmp\" \"$1\"; exit %d", code), "runner", pidFile}}
					var raw runResult
					var err error
					if group {
						finished := local.dispatchRun(ctx, "R1", func(child *app) (runResult, error) {
							raw, err = child.runClaim(ctx, serverClosureBrief("execute"), options)
							return raw, err
						})
						if finished.stoppedByServer || finished.supersededCleanExit != (code == 0) {
							t.Fatalf("finished=%+v", finished)
						}
					} else {
						raw, err = local.runClaim(ctx, serverClosureBrief("execute"), options)
					}
					if !observed || raw.stoppedByServer || raw.childExitedZero != (code == 0) {
						t.Fatalf("observed=%t raw=%+v err=%v", observed, raw, err)
					}
					if code != 0 && !errors.Is(err, exitStatus(code)) {
						t.Fatalf("exit=%v, want %d", err, code)
					}
				})
			}
		}
	}
}

func TestCommandOutputForcedDrain(t *testing.T) {
	for _, streams := range []string{"stdout", "stderr", "both", "eof", "write error", "read error"} {
		t.Run(streams, func(t *testing.T) {
			old := serverStopGrace
			serverStopGrace = 20 * time.Millisecond
			defer func() { serverStopGrace = old }()
			var stdout, stderr bytes.Buffer
			cmd := exec.Command("sh", "-c", "exit 0")
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if streams == "write error" {
				cmd.Stdout = failingCommandWriter{}
			}
			var output commandOutput
			if err := output.prepare(cmd); err != nil {
				t.Fatal(err)
			}
			if streams == "stderr" || streams == "eof" {
				_ = output.pipes[0].writer.Close()
			}
			if streams == "stdout" || streams == "eof" {
				_ = output.pipes[1].writer.Close()
			}
			if streams == "write error" {
				_, _ = output.pipes[0].writer.Write([]byte("example"))
				// Leave stderr held open while the independent writer fails.
			}
			if streams == "read error" {
				_ = output.pipes[0].reader.Close()
			}
			forced, err := output.finish()
			output.closeWriters()
			if forced != (streams != "eof") || (err != nil) != (streams == "write error" || streams == "read error") {
				t.Fatalf("forced=%t err=%v", forced, err)
			}
		})
	}
}

// A genuine read error can already be queued when another stream reaches the
// drain deadline. Only the readers closed by finish may have errors suppressed.
func TestCommandOutputForcedDrainPreservesQueuedReadError(t *testing.T) {
	old := serverStopGrace
	serverStopGrace = 20 * time.Millisecond
	defer func() { serverStopGrace = old }()
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	var output commandOutput
	if err := output.prepare(cmd); err != nil {
		t.Fatal(err)
	}
	defer output.closeWriters()
	// Leave stdout open and ensure stderr's independent error is queued before
	// finish reaches stdout's deadline, without depending on goroutine scheduling.
	if err := output.pipes[1].reader.Close(); err != nil {
		t.Fatal(err)
	}
	err := <-output.pipes[1].done
	output.pipes[1].done <- err
	forced, err := output.finish()
	var readErr commandReadError
	if !forced || !errors.As(err, &readErr) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("forced=%t err=%v; want the independent stderr read error", forced, err)
	}
}

type failingCommandWriter struct{}

func (failingCommandWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestDispatchUnreapedExitCountsAsFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	old := localCommandLifecycle
	localCommandLifecycle = func(event string) {
		switch event {
		case "before wait":
			select {
			case <-release:
			case <-ctx.Done():
			}
		case "probed":
			unblock()
		}
	}
	defer func() { localCommandLifecycle = old }()
	response := func(body string) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	}
	client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/claims":
			return response(`{"events":[{"type":"slice_claimed","data":{"run_id":"R1","slice_id":"I1.1","lease_until":"2099-01-01T00:00:00Z"}}]}`), nil
		case "/v1/board":
			return response(`{"slices":[{"id":"I1.1","item_id":"I1"}],"items":[{"id":"I1"}]}`), nil
		case "/v1/runs/R1/history":
			return response("{}"), nil
		case "/v1/runs/R1/heartbeat":
			if err := waitDiagnosticFile(ctx, pidFile); err != nil {
				return nil, err
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				return nil, err
			}
			var pid int
			if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
				return nil, err
			}
			for {
				exited, err := commandExited(pid)
				if err != nil {
					return nil, err
				}
				if exited {
					return closedHeartbeatResponse(), nil
				}
				if err := waitDelay(ctx, time.Millisecond); err != nil {
					return nil, err
				}
			}
		case "/v1/runs/R1":
			return closedRunResponse(), nil
		default:
			t.Error("unexpected request:", req.Method, req.URL.Path)
			return closedHeartbeatResponse(), nil
		}
	})}
	var output bytes.Buffer
	code := RunWithDeps(ctx, []string{"--server", "http://example.com", "--as", "pat", "dispatch", "--runner", "example", "--max-failures", "1", "--every", "1ms", "--", "sh", "-c", `echo $$ > "$1.tmp" && mv "$1.tmp" "$1"; exit 3`, "runner", pidFile}, &output, &output, Deps{HTTP: client})
	if code != 1 || !strings.Contains(output.String(), "after 1 consecutive failed runs; last: R1 (superseded, command exited 3)") ||
		strings.Contains(output.String(), "; stopped its command") {
		t.Fatal(code, output.String())
	}
}

// A stopped leader must still receive server-stop TERM and the KILL deadline.
func TestCommandExitedWhileStopped(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "dispatch"}[group], func(t *testing.T) {
			// Darwin can terminate a stopped process on a default-action TERM.
			// Ignore TERM explicitly so escalation is required on either platform.
			cmd := exec.Command("sh", "-c", "trap '' TERM; kill -STOP $$; exit 0")
			if group {
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
			var status syscall.WaitStatus
			for {
				_, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil)
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				// Darwin interprets SIGSTOP as continued in WaitStatus.Stopped.
				// The raw stopped encoding recognizes SIGSTOP on both platforms.
				if err != nil || status&0xff != 0x7f {
					t.Fatalf("observe stopped child: status=%v err=%v", status, err)
				}
				break
			}
			exited, err := commandExited(cmd.Process.Pid)
			if err != nil || exited {
				t.Fatalf("stopped child reported exited=%t err=%v", exited, err)
			}
			oldGrace := serverStopGrace
			serverStopGrace = 50 * time.Millisecond
			defer func() { serverStopGrace = oldGrace }()
			stop := make(chan struct{})
			close(stop)
			a := app{group: group, errOut: io.Discard}
			start := time.Now()
			outcome := a.waitLocalCommand(t.Context(), cmd, nil, false, stop)
			if !outcome.stopped || outcome.code != 128+int(syscall.SIGKILL) || outcome.err != nil {
				t.Fatalf("stopped-child teardown: %+v", outcome)
			}
			if elapsed := time.Since(start); elapsed < serverStopGrace {
				t.Fatalf("escalated before grace deadline: %s", elapsed)
			}
		})
	}
}

// Confirmed closure must not erase an independent error in runner output.
func TestRejectedClosedSubmitPreservesReplyError(t *testing.T) {
	for _, reason := range []string{flow.CloseSuperseded, flow.CloseSliceDropped} {
		replies := filepath.Join(t.TempDir(), "replies.json")
		if err := os.WriteFile(replies, []byte("invalid"), 0600); err != nil {
			t.Fatal(err)
		}
		var reads, submits int
		client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/v1/runs/R1/submit":
				submits++
				return closedHeartbeatResponse(reason), nil
			case req.Method == http.MethodGet && req.URL.Path == "/v1/runs/R1":
				reads++
				return closedRunResponse(reason), nil
			default:
				t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, errors.New("unexpected request")
			}
		})}
		a := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: client}, out: io.Discard, errOut: io.Discard, now: time.Now}
		b := serverClosureBrief("execute")
		var result runResult
		err := a.closeAfterExit(t.Context(), b, "example", "example/branch", "", b.Claim.LeaseUntil, nil, &result, "", replies)
		if err == nil || !strings.Contains(err.Error(), "invalid replies file") || result.supersededClose || result.branch != "" || submits != 1 || reads != 1 {
			t.Fatalf("err=%v result=%+v submits=%d reads=%d", err, result, submits, reads)
		}
	}
}
