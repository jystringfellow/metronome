package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func dispatchArgs(options ...string) []string {
	return append([]string{"dispatch", "--runner", "example"}, options...)
}

func TestDispatchUsage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, options := range []string{"--concurrency 0", "--concurrency 65", "--idle 6m", "--max-idle 0s", "--max-failures 0", "--slice I1.1", "--item I1", "--stage plan --open-pr", "--poll 2s", "--stage other"} {
		args := append(dispatchArgs(strings.Fields(options)...), "--", "true")
		if out, code := e.run("pat", args...); code != 2 {
			t.Fatal(args, code, out)
		}
	}
	for _, args := range [][]string{{"dispatch", "--", "true"}, dispatchArgs(), {"--request-id", "duplicate", "dispatch", "--runner", "example", "--", "true"}} {
		if out, code := e.run("pat", args...); code != 2 {
			t.Fatal(args, code, out)
		}
	}
	if out, code := e.run("pat", dispatchArgs("--workstream", "missing", "--", "true")...); code != 1 || !strings.Contains(out, "workstream") {
		t.Fatal(code, out)
	}
}

func TestDispatchAssignmentRouting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.ok("operator", "workstream", "owners", "add", "default", "pat@example.com")
	e.ok("pat", "backlog", "sync", e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Assigned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Assigned slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Unassigned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Unassigned slice", Repo: "acme/app"}}},
	}}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("pat@example.com", "assign", "I1", "--runner", "platform")
	deps := e.deps()
	deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
	var output bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), as("sam", "dispatch", "--runner", "laptop", "--", "false"), &output, &output, deps); code != 0 ||
		!strings.Contains(output.String(), "I1.1 is assigned to runner platform") {
		t.Fatal(code, output.String())
	}
	e.ok("pat", "plan", "start", "I2")
	e.ok("pat", "plan", "approve", "I2")
	output.Reset()
	if code := cli.RunWithDeps(t.Context(), as("sam", "dispatch", "--runner", "platform", "--assigned", "--",
		"sh", "-ec", `test "$METRONOME_RUN_AS" = pat@example.com; printf '%s\n' assigned > "$METRONOME_BRANCH_FILE"`), &output, &output, deps); code != 0 {
		t.Fatal(code, output.String())
	}
	after := e.board().Slices
	if len(after) != 2 || after[0].Status != flow.SliceSubmitted || after[1].Status != flow.SliceQueued {
		t.Fatal(after, output.String())
	}
}

func TestDispatchBacksOffWithJitter(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	deps := e.deps()
	deps.Random = func() float64 { return .5 }
	var delays []time.Duration
	deps.Wait = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		if len(delays) == 5 {
			return context.Canceled
		}
		return nil
	}
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("laptop", dispatchArgs("--idle", "4s", "--max-idle", "16s", "--", "true")...), &output, &output, deps)
	if code != 0 || !slices.Equal(delays, []time.Duration{3 * time.Second, 6 * time.Second, 12 * time.Second, 12 * time.Second, 12 * time.Second}) || strings.Count(output.String(), "no work (") != 5 {
		t.Fatal(code, delays, output.String())
	}
}

func TestDispatchTreatsHeldWorkAsIdle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Example", Owner: "pat"}, []flow.SliceSpec{{Title: "Held slice", Repo: "acme/app"}})
	hold := raiseCLIHold(e, "I1.1", "pat")
	deps := e.deps()
	waited := false
	deps.Wait = func(context.Context, time.Duration) error {
		waited = true
		return context.Canceled
	}
	marker := filepath.Join(t.TempDir(), "started")
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("pat", dispatchArgs("--idle", "1ms", "--max-idle", "10ms", "--", "sh", "-c", `touch "$1"`, "runner", marker)...), &output, &output, deps)
	if code != 0 || !waited || !strings.Contains(output.String(), "no work (") || !strings.Contains(output.String(), hold+" waiting on pat") {
		t.Fatal(code, output.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("runner marker: %v", err)
	}
}

func TestDispatchConsecutiveFailures(t *testing.T) {
	t.Parallel()
	for _, script := range []string{"exit 1", "exit 0", `case "$METRONOME_RUN_ID" in R3) echo example > "$METRONOME_BRANCH_FILE";; *) exit 1;; esac`} {
		e := newBriefEnv(t)
		out, code := e.run("pat", dispatchArgs("--idle", "1ms", "--max-failures", "3", "--", "sh", "-ec", script)...)
		claims := 3
		if strings.Contains(script, "R3") {
			claims = 6
		}
		if code != 1 || !strings.Contains(out, "stopped dispatching for runner example") || strings.Count(out, "metronome dispatch: run R") != 2*claims || len(e.board().Runs) != 0 {
			t.Fatal(code, out)
		}
	}
}

func TestDispatchConflictBackoffResetsOnClaim(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	deps := e.deps()
	original := e.http.Transport
	attempts := 0
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/claims" {
			attempts++
			if attempts != 3 {
				return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"code":"conflict","message":"try again"}`))}, nil
			}
		}
		return original.RoundTrip(req)
	})}
	deps.Random = func() float64 { return 0 }
	var delays []time.Duration
	deps.Wait = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		if len(delays) == 4 {
			return context.Canceled
		}
		return nil
	}
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("laptop", dispatchArgs("--idle", "4s", "--", "sh", "-c", `echo example > "$METRONOME_BRANCH_FILE"`)...), &output, &output, deps)
	if code != 0 || !slices.Equal(delays, []time.Duration{2 * time.Second, 4 * time.Second, 2 * time.Second, 4 * time.Second}) {
		t.Fatal(code, delays, output.String())
	}
	assertRunClosed(e, flow.CloseSubmitted, "example")
}

func TestDispatchCarriesItsActor(t *testing.T) {
	for _, mode := range []string{"unset", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("USER", "")
			if err := os.Unsetenv("USER"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("METRONOME_ACTOR", "someone-else")
			if mode == "unset" {
				if err := os.Unsetenv("METRONOME_ACTOR"); err != nil {
					t.Fatal(err)
				}
			}
			e := newBriefEnv(t)
			footer := "Written by example."
			e.ok("operator", "workstream", "set", "default", "--pr-footer", footer)
			deps := e.deps()
			source := new(recordingPR)
			deps.PROpener, deps.GitHub = source, source
			var mu sync.Mutex
			var requests []struct{ path, actor string }
			original := e.http.Transport
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				requests = append(requests, struct{ path, actor string }{req.URL.Path, req.Header.Get(api.HeaderActor)})
				mu.Unlock()
				return original.RoundTrip(req)
			})}
			deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
			var output bytes.Buffer
			args := as("dispatcher", dispatchArgs("--idle", "1ms", "--open-pr", "--", "sh", "-ec", `test "$METRONOME_ACTOR" = dispatcher; echo example > "$METRONOME_BRANCH_FILE"`)...)
			if code := cli.RunWithDeps(t.Context(), args, &output, &output, deps); code != 0 || source.creates != 1 || source.pr.Head != "example" || !strings.HasSuffix(source.pr.Body, "\n\n"+footer) {
				t.Fatal(code, source, output.String())
			}
			assertRunClosed(e, flow.CloseSubmitted, "example")
			mu.Lock()
			defer mu.Unlock()
			paths := map[string]bool{}
			for _, request := range requests {
				if request.actor != "dispatcher" {
					t.Errorf("%s: actor %q, want dispatcher", request.path, request.actor)
				}
				paths[request.path] = true
			}
			for _, path := range []string{"/v1/claims", "/v1/workstreams", "/v1/runs/R1"} {
				if !paths[path] {
					t.Errorf("missing request to %s", path)
				}
			}
		})
	}
}

func TestDispatchReservesSlotUntilCloseConfirmed(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	cmd := startRun(e, dispatchArgs("--idle", "1ms", "--max-idle", "10ms", "--max-failures", "2", "--", "sh", "-ec", `echo example > "$METRONOME_BRANCH_FILE"; echo '[{"comment":"unknown","addressed":true}]' > "$METRONOME_REPLIES_FILE"`)...)
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "before reusing a slot") })
	if runs := e.board().Runs; len(runs) != 1 || runs[0].ID != "R1" {
		t.Fatal(runs)
	}
	e.ok("pat", "drop", "R1")
	cmd.expectExit(t, 1)
	if runs := e.board().Runs; len(runs) != 1 || runs[0].ID != "R2" {
		t.Fatal(runs)
	}
	e.ok("pat", "drop", "R2")
}

func TestDispatchTransientClaimRetriesSameRequestID(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	deps := e.deps()
	original := e.http.Transport
	var ids []string
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := original.RoundTrip(req)
		if req.URL.Path == "/v1/claims" {
			ids = append(ids, req.Header.Get(api.HeaderRequestID))
			if len(ids) == 1 {
				resp.Body.Close()
				return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
			}
		}
		return resp, err
	})}
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("laptop", dispatchArgs("--idle", "1ms", "--max-failures", "1", "--", "false")...), &output, &output, deps)
	if code != 1 || len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] || len(e.board().Runs) != 0 {
		t.Fatal(ids, code, output.String())
	}
}

func TestDispatchConcurrencyAndWIP(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{1, 3} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.approvedItem(flow.BacklogItem{Title: "Example", Ref: "ACME-1", Owner: "pat", PredictedTier: intp(1)}, []flow.SliceSpec{{Title: "first", Repo: "acme/app"}, {Title: "second", Repo: "acme/app"}, {Title: "third", Repo: "acme/app"}})
			e.ok("operator", "workstream", "set", "default", "--execute", strconv.Itoa(limit))
			command := helper(t)
			args := dispatchArgs("--concurrency", "2", "--idle", "10ms", "--", "sh", "-ec", `if read -r input; then exit 1; fi; exec "$1" wait "$2/$METRONOME_RUN_ID" "$2/go" branch "$METRONOME_RUN_ID"`, "sh", command[0], e.dir)
			cmd := startRun(e, args...)
			count := min(limit, 2)
			waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, fmt.Sprintf("R%d", count))) })
			if limit == 1 {
				waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "no capacity") })
			}
			if got := len(e.board().Runs); got != count {
				t.Fatalf("%d open, want %d", got, count)
			}
			writeRemote(e, "go", "")
			if limit == 1 {
				for number := 1; number <= 2; number++ {
					id := fmt.Sprintf("R%d", number)
					waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "metronome dispatch: run "+id+" submitted") })
					if out, code := e.poll(branchPRs{id: {Repo: "acme/app", Number: number, HeadSHA: "abc1234", HeadChecks: github.ChecksSuccess, State: github.PROpen}}); code != 0 {
						t.Fatal(out)
					}
				}
			}
			for number := 1; number <= 3; number++ {
				message := fmt.Sprintf("metronome dispatch: run R%d submitted", number)
				waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), message) })
			}
			cmd.cancel()
			cmd.expectExit(t, 0)
			if len(e.board().Runs) != 0 {
				t.Fatal("open runs")
			}
		})
	}
}

func TestDispatchPlanningRemoteAndAsk(t *testing.T) {
	for _, mode := range []string{"planning", "remote", "ask"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			var args []string
			var reason string
			switch mode {
			case "planning":
				seedPlanning(e)
				t.Setenv("METRONOME_SUMMARY_FILE", "stale")
				args = dispatchArgs("--stage", "plan", "--", "sh", "-ec", `test -z "${METRONOME_SUMMARY_FILE+x}"; echo '[{"title":"Example","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"`)
				reason = "proposed"
			case "remote":
				e = newBriefEnv(t)
				writeRemote(e, "state", "succeeded")
				writeRemote(e, "branch", "example")
				args = remoteArgs(e)
				args[0] = "dispatch"
				reason = "submitted"
			case "ask":
				e = newBriefEnv(t)
				args = append(dispatchArgs("--", "sh", "-ec", `if [ "$METRONOME_RUN_ID" = R1 ]; then exec "$1" wait "$2/ready" "$2/go"; fi; echo example > "$METRONOME_BRANCH_FILE"`, "sh"), helper(t)[0], e.dir)
				reason = "flagged"
			}
			cmd := startRun(e, args...)
			if mode == "ask" {
				waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "ready")) })
				e.ok("pat", "ask", "--run", "R1", "--type", "answer", "--question", "Which format?")
				writeRemote(e, "go", "")
			}
			waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "no work (") })
			cmd.cancel()
			cmd.expectExit(t, 0)
			if !strings.Contains(cmd.errOut.String(), "metronome dispatch: run R1 "+reason) {
				t.Fatal(cmd.errOut.String())
			}
		})
	}
}

func TestDispatchReleaseReportResetsFailureCount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedRelease(e)
	args := dispatchArgs("--stage", "release", "--max-failures", "2", "--idle", "5ms", "--max-idle", "10ms", "--", "sh", "-ec", `
case "$METRONOME_RUN_ID" in
  R2|R4) printf '%s\n' '{' > "$METRONOME_RELEASE_FILE" ;;
  R3) printf '%s\n' '{"outcome":"failed","reason":"Unhealthy"}' > "$METRONOME_RELEASE_FILE" ;;
  R5) printf '%s\n' '{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}' > "$METRONOME_RELEASE_FILE" ;;
  *) exit 99 ;;
esac`)
	cmd := startRun(e, args...)
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "metronome dispatch: run R3 reported") })
	board := e.board()
	if len(board.ReleaseRuns) != 0 || board.Items[0].ReleaseFailure == "" {
		t.Fatal(board)
	}
	e.ok("pat", "answer", board.Items[0].ReleaseFailure, "Retry")
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "metronome dispatch: run R5 reported") })
	cmd.cancel()
	cmd.expectExit(t, 0)
	log := cmd.errOut.String()
	if !strings.Contains(log, "run R2 failed") || !strings.Contains(log, "run R4 failed") ||
		strings.Count(log, "1/2 consecutive failures") != 2 {
		t.Fatal(log)
	}
	if board := e.board(); len(board.ReleaseRuns) != 0 || board.Items[0].ReleaseSignoff == "" {
		t.Fatal(board)
	}
}

func TestDispatchBriefReadFailureDropsClaim(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	original := e.http.Transport
	fail := true
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if fail && req.URL.Path == "/v1/board" {
			fail = false
			return nil, errors.New("unavailable")
		}
		return original.RoundTrip(req)
	})
	out, code := e.run("pat", dispatchArgs("--idle", "1ms", "--max-failures", "1", "--", "false")...)
	if code != 1 || !strings.Contains(out, "brief could not be read") || len(e.board().Runs) != 0 {
		t.Fatal(code, out)
	}
}
