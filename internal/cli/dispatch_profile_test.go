package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

const profilePlan = `[{"title":"Example","repo":"acme/app"}]`

func profileFile(e *env, stages map[string]any) string {
	e.t.Helper()
	return e.file("runner.json", map[string]any{"version": 1, "runner": "laptop", "stages": stages})
}

func newProfileEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.ok("pat", "backlog", "sync", e.file("execute.json", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Execute", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Plan elsewhere", Owner: "pat"},
		{Ref: "ACME-3", Title: "Unassigned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}},
	}}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("pat", "plan", "start", "I3")
	e.ok("pat", "plan", "approve", "I3")
	e.ok("pat", "workstream", "create", "example")
	e.ok("pat", "backlog", "sync", "--workstream", "example", e.file("plan.json", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "ACME-4", Title: "Plan here", Owner: "pat"},
	}}))
	return e
}

func TestDispatchProfileUsage(t *testing.T) {
	e := newProfileEnv(t)
	transport := e.http.Transport
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/claims" || req.URL.Path == "/v1/plan/claims" {
			t.Errorf("unexpected claim at %s", req.URL.Path)
		}
		return transport.RoundTrip(req)
	})
	execute := map[string]any{"command": []string{"true"}}
	valid := profileFile(e, map[string]any{"execute": execute})
	invalid := e.file("bad.json", map[string]any{"version": 2})
	three := e.file("three.json", map[string]any{"version": 1, "runner": "laptop", "stages": map[string]any{
		"plan": execute, "execute": execute, "release": execute,
	}})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"dispatch", "--profile"}, "needs an argument"},
		{[]string{"dispatch", "--profile", valid, "--"}, "cannot be combined"},
		{[]string{"dispatch", "--profile", valid, "--", "true"}, "cannot be combined"},
		{[]string{"dispatch", "--profile", valid, "--runner", "example"}, "flag provided but not defined"},
		{[]string{"dispatch", "--runner", "example", "--profile", valid, "--", "true"}, "flag provided but not defined"},
		{[]string{"--request-id", "example", "dispatch", "--profile", valid}, "generates its own request IDs"},
		{[]string{"dispatch", "--profile", filepath.Join(e.dir, "missing.json")}, "missing.json"},
		{[]string{"dispatch", "--profile", invalid}, "version must be 1"},
		{[]string{"dispatch", "--profile", three}, "stage release: the tracker does not hand out release runs yet"},
	} {
		if out, code := e.run("pat", tc.args...); code != 2 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v: exit %d: %s", tc.args, code, out)
		}
	}
}

func TestDispatchProfileRunsStages(t *testing.T) {
	for _, tc := range []struct {
		name          string
		plan, execute bool
	}{
		{"plan only", true, false},
		{"execute only", false, true},
		{"plan and execute", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newProfileEnv(t)
			stages := map[string]any{}
			wantExecute := flow.SliceQueued
			if tc.execute {
				e.ok("pat@example.com", "assign", "I1", "--runner", "laptop")
				wantExecute = flow.SliceSubmitted
				stages["execute"] = map[string]any{
					"workstream": "default", "assigned": true,
					"command": []string{"sh", "-ec", `test "$METRONOME_STAGE" = execute
test "$METRONOME_RUN_AS" = pat@example.com
echo example > "$METRONOME_BRANCH_FILE"
printf 'execute child'
printf 'execute stderr ready\nexecute stderr tail' >&2`},
				}
			}
			if tc.plan {
				stages["plan"] = map[string]any{
					"workstream": "example",
					"command": []string{"sh", "-ec", `test "$METRONOME_STAGE" = plan
test "$METRONOME_ITEM_ID" = I4
test -z "$METRONOME_SLICE_ID"
printf '%s\n' "$1" > "$METRONOME_PLAN_FILE"
printf 'plan child\n'
printf 'plan stderr ready\nplan stderr tail' >&2`, "sh", profilePlan},
				}
			}
			var out, errOut bytes.Buffer
			deps := e.deps()
			deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
			code := cli.RunWithDeps(t.Context(), as("sam", "dispatch", "--profile="+profileFile(e, stages)), &out, &errOut, deps)
			if code != 0 {
				t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
			}
			for stage := range stages {
				subject, reason := "slice I1.1", "submitted"
				if stage == "plan" {
					subject, reason = "item I4", "proposed"
				}
				assertProfileStage(t, out.String(), errOut.String(), stage, subject, reason)
			}
			board := e.board()
			if len(board.Runs) != 0 || board.Slices[0].Status != wantExecute ||
				board.Slices[1].Status != flow.SliceQueued || strings.Contains(errOut.String(), "claimed item I2") {
				t.Fatalf("unexpected claims or close state:\n%s", errOut.String())
			}
		})
	}
}

func assertProfileStage(t *testing.T, out, errOut, stage, subject, reason string) {
	t.Helper()
	_, claim, ok := strings.Cut(errOut, stage+": metronome dispatch: run ")
	runID, _, _ := strings.Cut(claim, " ")
	prefix := stage + ": " + runID + ": "
	closeMessage := "metronome run: submitted " + runID + " on example"
	if stage == "plan" {
		closeMessage = "metronome run: proposed plan for I4"
	}
	var stderr []string
	for line := range strings.SplitSeq(errOut, "\n") {
		if text, ok := strings.CutPrefix(line, prefix); ok {
			stderr = append(stderr, text)
		}
	}
	if !ok || !strings.HasPrefix(claim, runID+" claimed "+subject+" ") ||
		!strings.Contains(errOut, stage+": metronome dispatch: run "+runID+" "+reason+"\n") ||
		!strings.Contains(out, prefix+stage+" child\n") ||
		!strings.HasSuffix(strings.Join(stderr, "\n"), stage+" stderr ready\n"+stage+" stderr tail\n"+closeMessage) {
		t.Fatalf("missing prefixed output for %s:\n%s%s", stage, out, errOut)
	}
}

func TestDispatchRemoteStderrFraming(t *testing.T) {
	e := newBriefEnv(t)
	task := e.file("task.json", map[string]any{
		"task": "T1",
		"status": []string{"sh", "-ec", `printf 'status tail' >&2
echo example > "$METRONOME_BRANCH_FILE"
echo succeeded`},
	})
	deps := e.deps()
	deps.Wait = func(_ context.Context, delay time.Duration) error {
		if delay == time.Millisecond {
			return nil
		}
		return context.Canceled
	}
	var out, errOut bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("sam", dispatchArgs("--remote", "--poll", "1ms", "--",
		"sh", "-ec", `printf 'submit tail' >&2; cat "$1"`, "sh", task)...), &out, &errOut, deps)
	const want = "R1: submit tail\nR1: metronome run: remote task T1 submitted for run R1; polling every 1ms\n" +
		"R1: status tail\nR1: metronome run: submitted R1 on example\n"
	if code != 0 || !strings.Contains(errOut.String(), "\n"+want) {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
	}
}

func TestDispatchProfileFailureDoesNotStopOtherStage(t *testing.T) {
	for _, name := range []string{"failure limit", "fatal claim error", "unknown workstream"} {
		t.Run(name, func(t *testing.T) {
			e := newProfileEnv(t)
			execute := map[string]any{"command": []string{"false"}, "max_failures": 1}
			want := "execute: metronome dispatch: stopped dispatching for runner laptop (execute)"
			switch name {
			case "fatal claim error":
				transport := e.http.Transport
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/claims" {
						return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: http.NoBody}, nil
					}
					return transport.RoundTrip(req)
				})
				want = "execute: metronome dispatch: POST /v1/claims: 403 Forbidden"
			case "unknown workstream":
				execute["workstream"] = "missing"
				want = `execute: metronome dispatch: not_found: unknown workstream "missing"`
			}
			ready, proceed := filepath.Join(e.dir, "plan-ready"), filepath.Join(e.dir, "go")
			path := profileFile(e, map[string]any{
				"plan":    map[string]any{"command": helper(t, "wait", ready, proceed, "plan", profilePlan), "workstream": "example"},
				"execute": execute,
			})
			cmd := startRun(e, "dispatch", "--profile", path)
			waitFor(t, func() bool { return fileExists(ready) && strings.Contains(cmd.errOut.String(), want) })
			writeRemote(e, "go", "")
			waitFor(t, func() bool {
				out := cmd.errOut.String()
				return strings.Contains(out, " proposed\n") && strings.Contains(out, "plan: metronome dispatch: no work (")
			})
			cmd.cancel()
			cmd.expectExit(t, 1)
			if len(e.board().Runs) != 0 {
				t.Fatal("run still open")
			}
		})
	}
}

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
