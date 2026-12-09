package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

const cancelStatus = `if [ -f "$1/platform" ] && [ -f "$1/$METRONOME_TASK.cancelled" ]; then echo cancelled by cancel command
elif [ -f "$1/$METRONOME_RUN_ID.done" ]; then printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"; echo succeeded
else : > "$1/$METRONOME_RUN_ID.polling"; echo running; fi`

const cancelScript = `{ printf 'task=%s param=%s\n' "$METRONOME_TASK" "${METRONOME_PARAM_REPO-}"
 if [ -n "${METRONOME_RUN_TOKEN-}" ]; then echo token=present; fi
 if IFS= read -r line; then echo stdin=present; fi
} >> "$1/cancels"
if [ -f "$1/fail-$METRONOME_TASK" ]; then exit 3; fi
if [ -f "$1/slow" ]; then : > "$1/cancel-started"; while [ ! -f "$1/release" ]; do sleep 0.02; done; fi
: > "$1/$METRONOME_TASK.cancelled"`

func cancelConfig(dir string, resumable bool) map[string]any {
	status, _ := json.Marshal([]string{"sh", "-ec", cancelStatus, "sh", dir})
	optIn := ""
	if resumable {
		optIn = `,"resumable":true`
	}
	submit := []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/submits"
if [ -f "$1/hold-submit" ]; then : > "$1/submitting"; while [ ! -f "$1/submit-go" ]; do sleep 0.02; done; fi
printf '{"task":"T-%s","status":%s%s}\n' "$METRONOME_RUN_ID" "$2" "$3"`, "sh", dir, string(status), optIn}
	return map[string]any{"version": 1, "actor": "owner",
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
		"commands": []any{map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": submit,
			"cancel": []string{"sh", "-ec", cancelScript, "sh", dir}, "params": []any{map[string]any{"name": "repo", "pattern": "[a-z/]+"}}}},
	}
}

func startCancelService(t *testing.T, dir string, resumable bool, items int, extra ...string) (api.Client, *runOutputBuffer) {
	t.Helper()
	client, logs, _ := startCancelServer(t, dir, resumable)
	seedRemoteRestart(t, client, items)
	runLoopCLI(t, client, 0, append([]string{"dispatcher", "add", "default", "build", "--command", "worker", "--param", "repo=acme/app", "--runner", "builder",
		"--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms"}, extra...)...)
	return client, logs
}

func startCancelServer(t *testing.T, dir string, resumable bool) (api.Client, *runOutputBuffer, func()) {
	t.Helper()
	client, logs, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), cancelConfig(dir, resumable), cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	return client, logs, stop
}

func setRunner(t *testing.T, client api.Client, requestID string) flow.Result {
	t.Helper()
	var result flow.Result
	if err := client.Post(t.Context(), "/v1/workstreams/default/dispatchers/build", requestID, flow.DispatcherPatch{Runner: new("updated")}, &result); err != nil {
		t.Fatal(err)
	}
	if result.Dispatcher == nil {
		t.Fatalf("no dispatcher change: %+v", result)
	}
	return result
}

func cancelLines(t *testing.T, dir string) []string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "cancels"))
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func cancelClose(t *testing.T, client api.Client, runID string) map[string]any {
	t.Helper()
	for _, ev := range remoteRestartEvents(t, client) {
		var p map[string]any
		if ev.Type == flow.EvRunClosed && json.Unmarshal(ev.Data, &p) == nil && p["run_id"] == runID {
			return p
		}
	}
	return nil
}

func dispatcherDefs(t *testing.T, client api.Client) []api.DispatcherView {
	t.Helper()
	var defs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil {
		t.Fatal(err)
	}
	return defs
}

func noVerificationHolds(t *testing.T, client api.Client) {
	t.Helper()
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	for _, flag := range board.Flags {
		if flag.UnconfirmedRemote != nil {
			t.Fatalf("confirmed cancellation raised a verification hold: %+v", flag)
		}
	}
}

func TestServeCancelsRemoteTaskBeforeReclaim(t *testing.T) {
	for _, mode := range []string{"resumable", "in-memory"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			client, _ := startCancelService(t, dir, mode == "resumable", 1)
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.polling")) })
			if recorded := slices.ContainsFunc(remoteRestartEvents(t, client), func(ev flow.Event) bool { return ev.Type == flow.EvRemoteTaskRecorded }); recorded != (mode == "resumable") {
				t.Fatalf("remote task recorded = %v", recorded)
			}
			revision := dispatcherDefs(t, client)[0].Revision
			result := setRunner(t, client, "update-1")
			c := result.Dispatcher
			if c.Outcome != "cancelled" || !slices.Equal(c.AffectedRuns, []string{"R1"}) || !slices.Equal(c.CancelledRuns, []string{"R1"}) || len(c.PendingRuns) != 0 {
				t.Fatalf("change = %+v", c)
			}
			if got := cancelLines(t, dir); !slices.Equal(got, []string{"task=T-R1 param=acme/app"}) {
				t.Fatalf("cancel invocation = %q", got)
			}
			closed := cancelClose(t, client, "R1")
			if closed["reason"] != flow.CloseReleased || closed["remote_terminated"] != true || !strings.Contains(closed["note"].(string), "T-R1") {
				t.Fatalf("close = %+v", closed)
			}
			noVerificationHolds(t, client)
			waitFor(t, func() bool {
				raw, _ := os.ReadFile(filepath.Join(dir, "submits"))
				return slices.Equal(strings.Fields(string(raw)), []string{"R1", "R2"})
			})
			if run := remoteRestartRun(t, client, "R2"); run.RunnerID != "updated" || run.SliceID != "I1.1" {
				t.Fatalf("reclaim = %+v", run)
			}
			if defs := dispatcherDefs(t, client); defs[0].Pending != nil || defs[0].Revision == revision {
				t.Fatalf("not promoted: %+v", defs)
			}

			retry := setRunner(t, client, "update-1")
			if !retry.Duplicate || retry.Dispatcher.Outcome != "cancelled" || !slices.Equal(retry.Dispatcher.CancelledRuns, []string{"R1"}) {
				t.Fatalf("retry = %+v %+v", retry, retry.Dispatcher)
			}
			if got := cancelLines(t, dir); len(got) != 1 {
				t.Fatalf("retry cancelled again; retries and repeated reconciles must never cancel a task twice: %q", got)
			}
		})
	}
}

func TestServePartialCancelKeepsUncancelledRunsOpen(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"platform", "fail-T-R2"} {
		writeServeConfig(t, filepath.Join(dir, name), "")
	}
	client, logs := startCancelService(t, dir, true, 2, "--concurrency", "2", "--max-failures", "1")
	waitFor(t, func() bool {
		return fileExists(filepath.Join(dir, "R1.polling")) && fileExists(filepath.Join(dir, "R2.polling"))
	})
	result := setRunner(t, client, "")
	c := result.Dispatcher
	if c.Outcome != "pending" || !slices.Equal(c.AffectedRuns, []string{"R1", "R2"}) || !slices.Equal(c.CancelledRuns, []string{"R1"}) || !slices.Equal(c.PendingRuns, []string{"R2"}) {
		t.Fatalf("change = %+v", c)
	}
	if closed := cancelClose(t, client, "R1"); closed["remote_terminated"] != true {
		t.Fatalf("R1 close = %+v", closed)
	}
	var defs []api.DispatcherView
	if err := json.Unmarshal([]byte(runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")), &defs); err != nil {
		t.Fatal(err)
	}
	if defs[0].Pending == nil || len(defs[0].Pending.Cancellations) != 2 {
		t.Fatalf("list = %+v", defs)
	}
	for _, record := range defs[0].Pending.Cancellations {
		if want := map[string]string{"R1": flow.CancelSucceeded, "R2": flow.CancelFailed}[record.RunID]; record.State != want || (want == flow.CancelFailed && !strings.Contains(record.Detail, "exited 3")) {
			t.Fatalf("cancellation = %+v", record)
		}
	}
	var status flow.DispatcherStatus
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers/build/status", &status); err != nil || status.PendingUpdate == nil || len(status.PendingUpdate.Cancellations) != 2 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	polls := func() time.Time {
		info, err := os.Stat(filepath.Join(dir, "R2.polling"))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	waitFor(t, func() bool {
		return strings.Contains(logs.String(), "run R1 closed after its remote task was cancelled for a pending dispatcher update")
	})
	before := polls()
	waitFor(t, func() bool { return polls().After(before) })
	if run := remoteRestartRun(t, client, "R2"); run.Closed {
		t.Fatalf("uncancelled run closed: %+v", run)
	}
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].State == "stopped" {
		t.Fatalf("a run whose task was cancelled must not count as a dispatch failure, but partial cancel tripped max_failures: %+v, %v", board.Loops, err)
	}
	noVerificationHolds(t, client)
	writeServeConfig(t, filepath.Join(dir, "R2.done"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R2").Closed })
	if run := remoteRestartRun(t, client, "R2"); run.ClosedReason != flow.CloseSubmitted {
		t.Fatalf("R2 = %+v", run)
	}
	waitFor(t, func() bool {
		defs := dispatcherDefs(t, client)
		return defs[0].Pending == nil && defs[0].Runner == "updated"
	})
	if got := cancelLines(t, dir); len(got) != 2 {
		t.Fatalf("cancels = %q", got)
	}
}

func TestServeSlowCancelReturnsPendingWithinWaitBudget(t *testing.T) {
	dir := t.TempDir()
	writeServeConfig(t, filepath.Join(dir, "slow"), "")
	client, _ := startCancelService(t, dir, true, 1)
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.polling")) })
	started := time.Now()
	out := runLoopCLI(t, client, 0, "--request-id", "slow-update", "dispatcher", "set", "default", "build", "--runner", "updated", "--json")
	elapsed := time.Since(started)
	var result flow.Result
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	c := result.Dispatcher
	if c == nil || c.Outcome != "pending" || !slices.Equal(c.PendingRuns, []string{"R1"}) || len(c.CancelledRuns) != 0 {
		t.Fatalf("change = %+v", c)
	}
	if elapsed < api.DefaultDispatcherCancelWait-time.Second || elapsed >= 20*time.Second {
		t.Fatalf("waited %s; a dispatcher update must return after DefaultDispatcherCancelWait (%s), well inside the CLI's 30s client timeout", elapsed, api.DefaultDispatcherCancelWait)
	}
	if !fileExists(filepath.Join(dir, "cancel-started")) || remoteRestartRun(t, client, "R1").Closed {
		t.Fatal("cancellation must continue in the background after the update request returns, but the cancel did not stay in flight")
	}

	retried := make(chan flow.Result, 1)
	go func() {
		var retry flow.Result
		_ = client.Post(t.Context(), "/v1/workstreams/default/dispatchers/build", "slow-update", flow.DispatcherPatch{Runner: new("updated")}, &retry)
		retried <- retry
	}()
	time.Sleep(200 * time.Millisecond)
	writeServeConfig(t, filepath.Join(dir, "release"), "")
	retry := <-retried
	if !retry.Duplicate || retry.Dispatcher == nil || retry.Dispatcher.Outcome != "cancelled" {
		t.Fatalf("retry = %+v", retry)
	}
	waitFor(t, func() bool {
		defs := dispatcherDefs(t, client)
		return defs[0].Pending == nil && defs[0].Runner == "updated"
	})
	if closed := cancelClose(t, client, "R1"); closed["remote_terminated"] != true || !strings.Contains(closed["note"].(string), "T-R1") {
		t.Fatalf("close = %+v", closed)
	}
	if got := cancelLines(t, dir); len(got) != 1 {
		t.Fatalf("duplicate cancel: %q", got)
	}
}

func TestServeCancelsTaskReportedWhilePending(t *testing.T) {
	dir := t.TempDir()
	writeServeConfig(t, filepath.Join(dir, "hold-submit"), "")
	client, _ := startCancelService(t, dir, false, 1)
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "submitting")) })
	result := setRunner(t, client, "")
	if c := result.Dispatcher; c.Outcome != "pending" || !slices.Equal(c.PendingRuns, []string{"R1"}) || len(c.CancelledRuns) != 0 {
		t.Fatalf("change = %+v", c)
	}
	if fileExists(filepath.Join(dir, "cancels")) {
		t.Fatal("cancelled before the task reference was known")
	}
	writeServeConfig(t, filepath.Join(dir, "submit-go"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
	if closed := cancelClose(t, client, "R1"); closed["remote_terminated"] != true || !strings.Contains(closed["note"].(string), "T-R1") {
		t.Fatalf("close = %+v", closed)
	}
	waitFor(t, func() bool {
		defs := dispatcherDefs(t, client)
		return defs[0].Pending == nil && defs[0].Runner == "updated"
	})
	if got := cancelLines(t, dir); !slices.Equal(got, []string{"task=T-R1 param=acme/app"}) {
		t.Fatalf("cancels = %q", got)
	}
}

func TestServeRestartResumesPendingCancel(t *testing.T) {
	dir := t.TempDir()
	writeServeConfig(t, filepath.Join(dir, "fail-T-R1"), "")
	client, _, stop := startCancelServer(t, dir, true)
	seedRemoteRestart(t, client, 1)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--param", "repo=acme/app", "--runner", "builder",
		"--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.polling")) })
	if c := setRunner(t, client, "").Dispatcher; c.Outcome != "pending" || !slices.Equal(c.PendingRuns, []string{"R1"}) {
		t.Fatalf("change = %+v", c)
	}
	stop()
	if err := os.Remove(filepath.Join(dir, "fail-T-R1")); err != nil {
		t.Fatal(err)
	}
	client, _, _ = startCancelServer(t, dir, true)
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
	if closed := cancelClose(t, client, "R1"); closed["remote_terminated"] != true || !strings.Contains(closed["note"].(string), "T-R1") {
		t.Fatalf("close = %+v", closed)
	}
	waitFor(t, func() bool {
		defs := dispatcherDefs(t, client)
		return defs[0].Pending == nil && defs[0].Runner == "updated"
	})
	if got := cancelLines(t, dir); len(got) != 2 {
		t.Fatalf("cancels = %q", got)
	}
	noVerificationHolds(t, client)
}
