//go:build unix

package cli_test

import (
	"path/filepath"
	"strings"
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
