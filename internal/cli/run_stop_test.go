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
				_ = pipes.finish(true)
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
			if err := pipes.finish(false); !errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("pipe drain: %v", err)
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

func closedRunResponse() *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"R1","closed":true,"closed_reason":"superseded"}`))}
}

func closedHeartbeatResponse() *http.Response {
	return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"code":"conflict","message":"run R1 is closed (superseded)"}`))}
}

func TestShutdownZeroExitCannotBeCleanSuperseded(t *testing.T) {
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
							return closedHeartbeatResponse(), nil
						case req.Method == "GET":
							reads++
							return closedRunResponse(), nil
						default:
							closes++
							return closedHeartbeatResponse(), nil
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
					if raw.childExitedZero || result.supersededCleanExit || result.stoppedByServer || result.reason != flow.CloseSuperseded || !errors.Is(result.err, exitStatus(143)) {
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

func TestSupersededRenewalReconciliationReadError(t *testing.T) {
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
						return closedHeartbeatResponse(), nil
					case req.Method == "GET":
						reads++
						if failRead && reads == 1 {
							return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("forbidden"))}, nil
						}
						return closedRunResponse(), nil
					default:
						closes++
						return closedHeartbeatResponse(), nil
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
