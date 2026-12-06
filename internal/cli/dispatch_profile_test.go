package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func newProfileEnv(t *testing.T, extraItems ...flow.BacklogItem) *env {
	t.Helper()
	e := newEnv(t)
	items := []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Execute", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Plan elsewhere", Owner: "pat"},
		{Ref: "ACME-3", Title: "Unassigned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}},
	}
	e.ok("pat", "backlog", "sync", e.file("execute.json", api.BacklogRequest{Items: append(items, extraItems...)}))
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

func prepareProfileRelease(e *env, itemID string) {
	e.t.Helper()
	e.ok("pat", "plan", "start", itemID)
	e.ok("pat", "plan", "approve", itemID)
	sliceID := itemID + ".1"
	var b struct{ Claim flow.Claim }
	if err := json.Unmarshal([]byte(e.ok("builder", "next", "--runner", "builder", "--slice", sliceID, "--json")), &b); err != nil {
		e.t.Fatal(err)
	}
	e.ok("builder", "submit", b.Claim.RunID, "--branch", "feature")
	e.ok("github", "github", "pr-opened", "--slice", sliceID, "--repo", "acme/app", "--number", "42", "--head", "abc")
	e.ok("github", "github", "merged", "--slice", sliceID, "--by", "pat", "--merge-commit", releaseTestCommit, "--merged-at", releaseTestMergeTime)
}

func TestDispatchProfileUsage(t *testing.T) {
	t.Parallel()
	e := newProfileEnv(t)
	transport := e.http.Transport
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/claims", "/v1/plan/claims", "/v1/release/claims":
			t.Errorf("unexpected claim at %s", req.URL.Path)
		}
		return transport.RoundTrip(req)
	})
	execute := map[string]any{"command": []string{"true"}}
	invalid := e.file("bad.json", map[string]any{"version": 2})
	valid := profileFile(e, map[string]any{"execute": execute})
	for _, mode := range []string{"", "Exit", "stop"} {
		path := e.file("bad-stop.json", map[string]any{
			"version": 1, "runner": "laptop", "on_stage_stop": mode, "stages": map[string]any{"execute": execute},
		})
		if out, code := e.run("pat", "dispatch", "--profile", path); code != 2 || !strings.Contains(out, "on_stage_stop must be") {
			t.Fatalf("mode %q: exit %d: %s", mode, code, out)
		}
	}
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
	} {
		if out, code := e.run("pat", tc.args...); code != 2 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v: exit %d: %s", tc.args, code, out)
		}
	}
}

func TestDispatchProfileRunsStages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		plan, execute, release bool
	}{
		{name: "plan only", plan: true},
		{name: "execute only", execute: true},
		{name: "release only", release: true},
		{name: "plan and execute", plan: true, execute: true},
		{name: "plan, execute and release", plan: true, execute: true, release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var extraItems []flow.BacklogItem
			if tc.release {
				extraItems = append(extraItems, flow.BacklogItem{
					Ref: "ACME-5", Title: "Release", Owner: "pat", PredictedTier: intp(2),
					Slices: []flow.SliceSpec{{Title: "Release candidate", Repo: "acme/app"}},
				})
			}
			e := newProfileEnv(t, extraItems...)
			ids := map[string]string{}
			for _, item := range e.board().Items {
				ids[item.Ref] = item.ID
			}
			executeID, unassignedID, planID, releaseID := ids["ACME-1"], ids["ACME-3"], ids["ACME-4"], ids["ACME-5"]
			stages := map[string]any{}
			wantExecute := flow.SliceQueued
			if tc.execute {
				e.ok("operator", "workstream", "owners", "add", "default", "pat@example.com")
				e.ok("pat@example.com", "assign", executeID, "--runner", "laptop")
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
test "$METRONOME_ITEM_ID" = "$1"
test -z "$METRONOME_SLICE_ID"
printf '%s\n' "$2" > "$METRONOME_PLAN_FILE"
printf 'plan child\n'
printf 'plan stderr ready\nplan stderr tail' >&2`, "sh", planID, profilePlan},
				}
			}
			if tc.release {
				prepareProfileRelease(e, releaseID)
				status := []string{"sh", "-ec", `test "$METRONOME_STAGE" = release
test "$METRONOME_ITEM_ID" = "$1"
test -z "$METRONOME_BRANCH_FILE"
grep -q 'acme/app' "$METRONOME_BRIEF"
grep -q "$2" "$METRONOME_BRIEF"
printf '%s\n' '{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}' > "$METRONOME_RELEASE_FILE"
printf 'succeeded\n'
printf 'release stderr ready\nrelease stderr tail' >&2`, "sh", releaseID, releaseTestCommit}
				payload, err := json.Marshal(map[string]any{"task": "T1", "status": status})
				if err != nil {
					t.Fatal(err)
				}
				stages["release"] = map[string]any{
					"workstream": "default", "remote": true, "poll": "10ms",
					"command": []string{"sh", "-ec", `printf '%s\n' "$1"`, "sh", string(payload)},
				}
			}
			var out, errOut bytes.Buffer
			deps := e.deps()
			deps.Wait = func(_ context.Context, delay time.Duration) error {
				if delay == 10*time.Millisecond {
					return nil
				}
				return context.Canceled
			}
			code := cli.RunWithDeps(t.Context(), as("sam", "dispatch", "--profile="+profileFile(e, stages)), &out, &errOut, deps)
			if code != 0 {
				t.Fatalf("exit %d:\n%s%s", code, out.String(), errOut.String())
			}
			if tc.execute {
				assertProfileStage(t, out.String(), errOut.String(), "execute", "slice "+executeID+".1", flow.CloseSubmitted)
			}
			if tc.plan {
				assertProfileStage(t, out.String(), errOut.String(), "plan", "item "+planID, flow.CloseProposed)
			}
			if tc.release {
				assertProfileStage(t, out.String(), errOut.String(), "release", "item "+releaseID, flow.CloseReported)
			}
			board := e.board()
			statuses := map[string]flow.SliceStatus{}
			for _, slice := range board.Slices {
				statuses[slice.ID] = slice.Status
			}
			if len(board.Runs)+len(board.PlanRuns)+len(board.ReleaseRuns) != 0 ||
				statuses[executeID+".1"] != wantExecute || statuses[unassignedID+".1"] != flow.SliceQueued {
				t.Fatalf("unexpected claims or close state:\n%s", errOut.String())
			}
			for _, item := range board.Items {
				switch item.ID {
				case ids["ACME-2"]:
					if item.Status != flow.ItemReady {
						t.Fatalf("planning claimed outside its workstream: %+v", item)
					}
				case planID:
					if (len(item.Proposal) > 0) != tc.plan {
						t.Fatalf("unexpected plan proposal: %+v", item)
					}
				case releaseID:
					if item.ReleaseSignoff == "" || item.LastRelease == nil || item.LastRelease.Summary != "Deployment verified" {
						t.Fatalf("release report or sign-off ask missing: %+v", item)
					}
				}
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
	switch stage {
	case "plan":
		closeMessage = "metronome run: proposed plan for " + strings.TrimPrefix(subject, "item ")
	case "release":
		closeMessage = "metronome run: reported released for " + strings.TrimPrefix(subject, "item ")
	}
	var stderr []string
	for line := range strings.SplitSeq(errOut, "\n") {
		if text, ok := strings.CutPrefix(line, prefix); ok {
			stderr = append(stderr, text)
		}
	}
	if !ok || !strings.HasPrefix(claim, runID+" claimed "+subject+" ") ||
		!strings.Contains(errOut, stage+": metronome dispatch: run "+runID+" "+reason+"\n") ||
		(stage != "release" && !strings.Contains(out, prefix+stage+" child\n")) ||
		!strings.HasSuffix(strings.Join(stderr, "\n"), stage+" stderr ready\n"+stage+" stderr tail\n"+closeMessage) {
		t.Fatalf("missing prefixed output for %s:\n%s%s", stage, out, errOut)
	}
}

func TestDispatchRemoteStderrFraming(t *testing.T) {
	t.Parallel()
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

func TestDispatchProfileStageStops(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"omitted", "continue", "exit"} {
		for _, cause := range []string{"failure limit", "fatal claim"} {
			t.Run(mode+"/"+cause, func(t *testing.T) {
				t.Parallel()
				e := newProfileEnv(t)
				ready, proceed := filepath.Join(e.dir, "plan-ready"), filepath.Join(e.dir, "go")
				execute := map[string]any{"command": helper(t, "wait", filepath.Join(e.dir, "execute-ready"), ready, "exit", "1"), "max_failures": 1}
				want := "execute: metronome dispatch: stopped dispatching for runner laptop (execute)"
				var planClaims atomic.Int32
				readyToStop := make(chan struct{})
				releaseStop := sync.OnceFunc(func() { close(readyToStop) })
				transport := e.http.Transport
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/plan/claims" {
						planClaims.Add(1)
					}
					if cause == "fatal claim" && req.URL.Path == "/v1/claims" {
						if err := waitProfileBarrier(req.Context(), readyToStop); err != nil {
							return nil, err
						}
						return profileRefusal(""), nil
					}
					return transport.RoundTrip(req)
				})
				if cause == "fatal claim" {
					want = "execute: metronome dispatch: POST /v1/claims: 403 Forbidden"
				}
				path := profileWithMode(e, mode, map[string]any{
					"plan":    map[string]any{"command": helper(t, "wait", ready, proceed, "plan", profilePlan), "workstream": "example"},
					"execute": execute,
				})
				cmd := startRun(e, "dispatch", "--profile", path)
				t.Cleanup(releaseStop)
				waitFor(t, func() bool { return fileExists(ready) })
				releaseStop()
				waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), want) })
				record := profileStopRecord(t, cmd.errOut.String(), "execute")
				reason := "claim refused: POST /v1/claims: 403 Forbidden: not allowed"
				if cause == "failure limit" {
					var ok bool
					reason, _, ok = strings.Cut(record, " (1/1")
					if !ok || !strings.HasPrefix(reason, "failure limit reached by run R") {
						t.Fatal(record)
					}
				} else if !strings.Contains(record, "this claim returned no run") {
					t.Fatal(record)
				}
				assertProfileRunning(t, cmd)
				writeRemote(e, "go", "")
				if mode != "exit" {
					waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "plan: metronome dispatch: no work (") })
					cmd.cancel()
				}
				cmd.expectExit(t, 1)
				planStatus := "stopped (context canceled)"
				if mode == "exit" {
					planStatus = "drained (on_stage_stop exit)"
				}
				if claims := planClaims.Load(); (mode == "exit" && claims != 1) || (mode != "exit" && claims < 2) {
					t.Fatalf("plan made %d claims", claims)
				}
				out := cmd.errOut.String()
				profileStopRecord(t, out, "execute")
				assertProfileSummary(t, out, "1: plan "+planStatus+"; execute stopped itself ("+reason+")")
				if !strings.Contains(out, " proposed\n") || len(e.board().PlanRuns) != 0 {
					t.Fatalf("plan did not complete: %s", out)
				}
			})
		}
	}
}

func profileWithMode(e *env, mode string, stages map[string]any) string {
	if mode == "omitted" {
		return profileFile(e, stages)
	}
	return e.file("runner.json", map[string]any{"version": 1, "runner": "laptop", "on_stage_stop": mode, "stages": stages})
}

func waitProfileBarrier(ctx context.Context, barrier <-chan struct{}) error {
	select {
	case <-barrier:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func profileRefusal(body string) *http.Response {
	if body == "" {
		body = "not allowed"
	}
	return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: io.NopCloser(strings.NewReader(body))}
}

func profileStopRecord(t *testing.T, out, stage string) string {
	t.Helper()
	prefix := stage + ": metronome dispatch: stage " + stage + " stopped itself: "
	if strings.Count(out, prefix) != 1 {
		t.Fatalf("expected one stop record for %s:\n%s", stage, out)
	}
	_, rest, _ := strings.Cut(out, prefix)
	record, _, _ := strings.Cut(rest, "\n")
	return record
}

func assertProfileSummary(t *testing.T, out, want string) {
	t.Helper()
	const prefix = "metronome dispatch: profile exiting "
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if strings.Count(out, prefix) != 1 || lines[len(lines)-1] != prefix+want {
		t.Fatalf("want final summary %q:\n%s", prefix+want, out)
	}
}

func assertProfileRunning(t *testing.T, cmd *runningCommand) {
	t.Helper()
	select {
	case <-cmd.done:
		t.Fatalf("profile exited before its child finished:\n%s", cmd.errOut.String())
	default:
	}
}

func TestDispatchProfileWorkstreamCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, workstream, want string
		failLookup             bool
		code, lookups, claims  int32
	}{
		{name: "unknown", workstream: "missing", code: 2, lookups: 1, want: `stage execute: unknown workstream "missing"`},
		{name: "case mismatch", workstream: "Example", code: 2, lookups: 1, want: `stage execute: unknown workstream "Example"`},
		{name: "lookup failure", workstream: "example", failLookup: true, code: 1, lookups: 1, want: "list workstreams:"},
		{name: "one startup snapshot", workstream: "example", lookups: 1, claims: 3},
		{name: "no workstreams", claims: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.ok("pat", "workstream", "create", "example")
			var lookups, claims atomic.Int32
			transport := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1/workstreams":
					if req.Method != http.MethodGet || claims.Load() != 0 {
						t.Errorf("unexpected workstream lookup: %s after %d claims", req.Method, claims.Load())
					}
					lookups.Add(1)
					if tc.failLookup {
						return &http.Response{StatusCode: 500, Status: "500 Internal Server Error", Body: http.NoBody}, nil
					}
				case "/v1/claims", "/v1/plan/claims", "/v1/release/claims":
					claims.Add(1)
					if lookups.Load() != tc.lookups {
						t.Errorf("claim before startup workstream snapshot")
					}
				}
				return transport.RoundTrip(req)
			})
			planStream := ""
			if tc.workstream != "" {
				planStream = "example"
			}
			path := profileFile(e, map[string]any{
				"plan":    map[string]any{"command": []string{"true"}, "workstream": planStream},
				"execute": map[string]any{"command": []string{"true"}, "workstream": tc.workstream},
				"release": map[string]any{"command": []string{"true"}},
			})
			deps := e.deps()
			deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
			var out bytes.Buffer
			code := cli.RunWithDeps(t.Context(), as("pat", "dispatch", "--profile", path), io.Discard, &out, deps)
			if code != int(tc.code) || lookups.Load() != tc.lookups || claims.Load() != tc.claims || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("exit %d, %d lookups, %d claims: %s", code, lookups.Load(), claims.Load(), out.String())
			}
		})
	}
}

func TestDispatchProfileAdmissionBoundary(t *testing.T) {
	t.Parallel()
	e := newProfileEnv(t)
	planAdmitted, releasePlan, idleRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblockPlan := sync.OnceFunc(func() { close(releasePlan) })
	var planClaims, releaseClaims atomic.Int32
	transport := e.http.Transport
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/plan/claims":
			if planClaims.Add(1) == 1 {
				close(planAdmitted)
				if err := waitProfileBarrier(req.Context(), releasePlan); err != nil {
					return nil, err
				}
			}
		case "/v1/release/claims":
			if releaseClaims.Add(1) == 1 {
				close(idleRelease)
			}
		case "/v1/claims":
			for _, barrier := range []<-chan struct{}{planAdmitted, idleRelease} {
				if err := waitProfileBarrier(req.Context(), barrier); err != nil {
					return nil, err
				}
			}
			return profileRefusal(""), nil
		}
		return transport.RoundTrip(req)
	})
	ready, proceed := filepath.Join(e.dir, "plan-ready"), filepath.Join(e.dir, "go")
	path := profileWithMode(e, "exit", map[string]any{
		"plan":    map[string]any{"command": helper(t, "wait", ready, proceed, "plan", profilePlan), "workstream": "example"},
		"execute": map[string]any{"command": []string{"true"}},
		"release": map[string]any{"command": []string{"true"}},
	})
	cmd := startRun(e, "dispatch", "--profile", path)
	t.Cleanup(unblockPlan)
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "execute stopped itself: ") })
	unblockPlan()
	waitFor(t, func() bool { return fileExists(ready) })
	assertProfileRunning(t, cmd)
	writeRemote(e, "go", "")
	cmd.expectExit(t, 1)
	if planClaims.Load() != 1 || releaseClaims.Load() != 1 || !strings.Contains(cmd.errOut.String(), " proposed\n") {
		t.Fatalf("%d plan claims, %d release claims:\n%s", planClaims.Load(), releaseClaims.Load(), cmd.errOut.String())
	}
	assertProfileSummary(t, cmd.errOut.String(), "1: plan drained (on_stage_stop exit); execute stopped itself (claim refused: POST /v1/claims: 403 Forbidden: not allowed); release drained (on_stage_stop exit)")
}

func TestDispatchProfileOverlappingStops(t *testing.T) {
	t.Parallel()
	e := newProfileEnv(t)
	var arrived atomic.Int32
	barrier := make(chan struct{})
	transport := e.http.Transport
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/claims", "/v1/plan/claims":
			if arrived.Add(1) == 2 {
				close(barrier)
			}
			if err := waitProfileBarrier(req.Context(), barrier); err != nil {
				return nil, err
			}
			return profileRefusal(""), nil
		}
		return transport.RoundTrip(req)
	})
	stage := map[string]any{"command": []string{"true"}}
	cmd := startRun(e, "dispatch", "--profile", profileWithMode(e, "exit", map[string]any{"plan": stage, "execute": stage}))
	cmd.expectExit(t, 1)
	out := cmd.errOut.String()
	profileStopRecord(t, out, "plan")
	profileStopRecord(t, out, "execute")
	assertProfileSummary(t, out, "1: plan stopped itself (claim refused: POST /v1/plan/claims: 403 Forbidden: not allowed); execute stopped itself (claim refused: POST /v1/claims: 403 Forbidden: not allowed)")
}

func TestDispatchProfileFailureLimitNamesThresholdRun(t *testing.T) {
	t.Parallel()
	e := newProfileEnv(t)
	command := []string{"sh", "-ec", `dir=$1; shift; exec "$@" wait "$dir/$METRONOME_RUN_ID-ready" "$dir/$METRONOME_RUN_ID-go" exit 1`, "sh", e.dir}
	command = append(command, helper(t)...)
	path := profileFile(e, map[string]any{
		"execute": map[string]any{"command": command, "concurrency": 2, "max_failures": 1},
	})
	cmd := startRun(e, "dispatch", "--profile", path)
	waitFor(t, func() bool {
		return fileExists(filepath.Join(e.dir, "R1-ready")) && fileExists(filepath.Join(e.dir, "R2-ready"))
	})
	writeRemote(e, "R2-go", "")
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "execute stopped itself: ") })
	if record := profileStopRecord(t, cmd.errOut.String(), "execute"); !strings.HasPrefix(record, "failure limit reached by run R2 (1/1") || !strings.HasSuffix(record, "; 1 runs still running") {
		t.Fatal(record)
	}
	assertProfileRunning(t, cmd)
	writeRemote(e, "R1-go", "")
	cmd.expectExit(t, 1)
	profileStopRecord(t, cmd.errOut.String(), "execute")
	assertProfileSummary(t, cmd.errOut.String(), "1: execute stopped itself (failure limit reached by run R2)")
}

func TestDispatchProfileStopRecordOneLine(t *testing.T) {
	for _, cause := range []string{"fatal claim after a successful run", "run read"} {
		t.Run(cause, func(t *testing.T) {
			e := newProfileEnv(t)
			const secret = "example-sensitive-value"
			const message = "a\nb\rc\u0085d\u2028e\u2029f " + secret
			t.Setenv("EXAMPLE_SECRET", secret)
			var claims atomic.Int32
			transport := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if cause == "fatal claim after a successful run" && req.URL.Path == "/v1/claims" && claims.Add(1) > 1 {
					return profileRefusal(message), nil
				}
				if cause == "run read" && req.Method == http.MethodGet && req.URL.Path == "/v1/runs/R1" {
					return profileRefusal(message), nil
				}
				return transport.RoundTrip(req)
			})
			path := profileWithMode(e, "exit", map[string]any{
				"execute": map[string]any{"command": helper(t, "branch", "example"), "max_failures": 1},
			})
			cmd := startRun(e, "dispatch", "--profile", path)
			cmd.expectExit(t, 1)
			out := cmd.errOut.String()
			record := profileStopRecord(t, out, "execute")
			if !strings.Contains(record, "a; b; c; d; e; f [redacted]") || strings.ContainsAny(record, "\n\r\u0085\u2028\u2029") || strings.Contains(record, secret) || !strings.HasSuffix(record, "; 0 runs still running") {
				t.Fatalf("malformed stop record: %q", record)
			}
			if cause == "fatal claim after a successful run" && (!strings.Contains(out, "run R1 submitted\n") || !strings.Contains(record, "this claim returned no run") || strings.Contains(record, "R1")) {
				t.Fatalf("fatal claim record names earlier work or misses no-run marker: %q\n%s", record, out)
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
