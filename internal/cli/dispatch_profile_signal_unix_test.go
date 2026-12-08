//go:build unix

package cli_test

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestDispatchProfileSignalsReachBothStages(t *testing.T) {
	for _, name := range []string{"drain", "terminate"} {
		t.Run(name, func(t *testing.T) {
			e := newProfileEnv(t)
			planReady, executeReady, proceed := filepath.Join(e.dir, "plan-ready"), filepath.Join(e.dir, "execute-ready"), filepath.Join(e.dir, "go")
			path := profileFile(e, map[string]any{
				"plan":    map[string]any{"command": helper(t, "wait", planReady, proceed, "plan", profilePlan), "workstream": "example"},
				"execute": map[string]any{"command": helper(t, "wait", executeReady, proceed, "branch", "example")},
			})
			cmd := startRun(e, "dispatch", "--profile", path)
			waitFor(t, func() bool { return fileExists(planReady) && fileExists(executeReady) })
			dispatchSignal(t)
			waitFor(t, func() bool {
				out := cmd.errOut.String()
				const draining = ": metronome dispatch: stopping; waiting for 1 running"
				return strings.Contains(out, "plan"+draining) && strings.Contains(out, "execute"+draining)
			})
			wantPlan, wantExecute := flow.CloseProposed, flow.CloseSubmitted
			if name == "drain" {
				writeRemote(e, "go", "")
				cmd.expectExit(t, 0)
				assertProfileSummary(t, cmd.errOut.String(), "0: plan stopped on signal; execute stopped on signal")
			} else {
				dispatchSignal(t)
				cmd.expectExit(t, 1)
				wantPlan, wantExecute = flow.CloseReleased, flow.CloseReleased
			}
			client := api.Client{BaseURL: "http://metronome.test", Actor: "pat", HTTP: e.http}
			closed := map[string]string{}
			for _, id := range []string{"R1", "R2"} {
				var run flow.Run
				if err := client.Get(t.Context(), "/v1/runs/"+id, &run); err != nil || !run.Closed {
					t.Fatalf("run %s not closed: %+v, %v", id, run, err)
				}
				closed[run.SliceID] = run.ClosedReason
			}
			if closed[""] != wantPlan || closed["I1.1"] != wantExecute || len(e.board().Runs) != 0 {
				t.Fatalf("unexpected run state: %v\n%s", closed, cmd.errOut.String())
			}
		})
	}
}

func TestDispatchProfileFailuresWhileDraining(t *testing.T) {
	for _, terminate := range []bool{false, true} {
		name := "child failure"
		if terminate {
			name = "second signal"
		}
		t.Run(name, func(t *testing.T) {
			e := newProfileEnv(t)
			stop := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(stop) })
			transport := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/claims" {
					if err := waitProfileBarrier(req.Context(), stop); err != nil {
						return nil, err
					}
					return profileRefusal(""), nil
				}
				return transport.RoundTrip(req)
			})
			ready, proceed := filepath.Join(e.dir, "plan-ready"), filepath.Join(e.dir, "go")
			path := profileWithMode(e, "exit", map[string]any{
				"plan":    map[string]any{"command": helper(t, "wait", ready, proceed, "exit", "1"), "workstream": "example"},
				"execute": map[string]any{"command": []string{"true"}},
			})
			cmd := startRun(e, "dispatch", "--profile", path)
			t.Cleanup(unblock)
			waitFor(t, func() bool { return fileExists(ready) })
			unblock()
			waitFor(t, func() bool {
				return strings.Contains(cmd.errOut.String(), "execute: metronome dispatch: POST /v1/claims: 403 Forbidden")
			})
			if terminate {
				dispatchSignal(t)
				waitFor(t, func() bool {
					return strings.Contains(cmd.errOut.String(), "plan: metronome dispatch: stopping; waiting for 1 running")
				})
				assertProfileRunning(t, cmd)
				dispatchSignal(t)
			} else {
				writeRemote(e, "go", "")
			}
			cmd.expectExit(t, 1)
			out := cmd.errOut.String()
			if terminate {
				var run flow.Run
				client := api.Client{BaseURL: e.serverURL(), Actor: "pat", HTTP: e.http}
				if err := client.Get(t.Context(), "/v1/runs/R1", &run); err != nil || !run.Closed || run.ClosedReason != flow.CloseReleased {
					t.Fatalf("plan run not released after second signal: %+v, %v", run, err)
				}
			} else {
				assertProfileSummary(t, out, "1: plan drained (on_stage_stop exit) with failures while draining; execute stopped itself (claim refused: POST /v1/claims: 403 Forbidden: not allowed)")
			}
		})
	}
}
