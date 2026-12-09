package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestServeTunedIntervalsApplyToSubsequentRuns(t *testing.T) {
	type pollWait struct {
		ctx      context.Context
		interval time.Duration
	}
	polls := make(chan pollWait, 4)
	wait := func(ctx context.Context, delay time.Duration) error {
		if delay == time.Hour || delay == 2*time.Hour {
			polls <- pollWait{ctx, delay}
			<-ctx.Done()
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	dir := t.TempDir()
	data := remoteRestartConfig(dir, "stored", "1h", "true", 1, nil)
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{Wait: wait})
	seedRemoteRestart(t, client, 2)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "1h", "--every", "1h")
	nextPoll := func(want time.Duration) pollWait {
		t.Helper()
		select {
		case got := <-polls:
			if got.interval != want {
				t.Fatalf("poll interval = %s, want %s", got.interval, want)
			}
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("poll did not start")
			return pollWait{}
		}
	}
	original := nextPoll(time.Hour)
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--concurrency", "2", "--poll", "2h", "--every", "5ms")
	nextPoll(2 * time.Hour)
	waitFor(t, func() bool {
		renewals := 0
		for _, ev := range remoteRestartEvents(t, client) {
			if ev.Type == flow.EvHeartbeat && strings.Contains(string(ev.Data), `"run_id":"R2"`) {
				renewals++
			}
		}
		return renewals >= 3
	})
	if original.ctx.Err() != nil {
		t.Fatal("tuning cancelled the original polling interval")
	}
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type == flow.EvRunClosed || ev.Type == flow.EvHeartbeat && strings.Contains(string(ev.Data), `"run_id":"R1"`) {
			t.Fatalf("tuning changed the original run or renewal interval: %+v", ev)
		}
	}
}

func TestServeTuningStoppedDispatcherWaitsForOtherRunsToDrain(t *testing.T) {
	dir := t.TempDir()
	data := remoteRestartConfig(dir, "stored", "", "", 2, nil)
	data["commands"].([]any)[0].(map[string]any)["command"] = []string{"sh", "-ec", `
 printf '%s\n' "$METRONOME_RUN_ID" >> "$1/attempts"
 if [ "$METRONOME_RUN_ID" = R1 ]; then
  while [ ! -f "$1/fail" ]; do sleep 0.01; done
  exit 1
 fi
 while [ ! -f "$1/$METRONOME_RUN_ID.done" ]; do sleep 0.01; done
 printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"`, "sh", dir}
	client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	seedRemoteRestart(t, client, 2)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--concurrency", "2", "--max-failures", "1", "--idle", "5ms", "--max-idle", "10ms")
	attempts := func() []string {
		raw, _ := os.ReadFile(filepath.Join(dir, "attempts"))
		return strings.Fields(string(raw))
	}
	waitFor(t, func() bool { return len(attempts()) == 2 })
	writeServeConfig(t, filepath.Join(dir, "fail"), "")
	var board api.Board
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && board.Loops[0].State == "stopped"
	})
	revision := board.Loops[0].Revision
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--every", "1m")
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && board.Loops[0].EverySeconds == 60
	})
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--link-template", "https://example.com/{task}")
	if got := remoteRestartRun(t, client, "R2"); got.Closed || len(attempts()) != 2 {
		t.Fatalf("tuning interrupted drain: %+v, attempts=%v", got, attempts())
	}
	writeServeConfig(t, filepath.Join(dir, "R2.done"), "")
	waitFor(t, func() bool { return len(attempts()) == 3 })
	var defs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil || len(defs) != 1 || defs[0].Revision != revision {
		t.Fatalf("restart changed execution revision: %+v, %v", defs, err)
	}
	waitFor(t, func() bool { return strings.Count(logs.String(), "stored dispatch default/build replaced") == 1 })
}

func TestServeStoredDispatcherTunesConcurrencyWithoutReclaim(t *testing.T) {
	dir := t.TempDir()
	status := []string{"sh", "-ec", `printf '.\n' >> "$1/$METRONOME_RUN_ID.polls"
 if [ -f "$1/$METRONOME_RUN_ID.done" ]; then
 printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"
 printf '%s\n' succeeded
 else printf '%s\n' running; fi`, "sh", dir}
	data := remoteRestartConfig(dir, "stored", "5ms", "true", 1, status)
	client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	seedRemoteRestart(t, client, 4)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
	submitted := func() []string {
		raw, _ := os.ReadFile(filepath.Join(dir, "submits"))
		return strings.Fields(string(raw))
	}
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.polls")) })
	var original flow.Run
	if err := client.Get(t.Context(), "/v1/runs/R1", &original); err != nil {
		t.Fatal(err)
	}
	var defs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil {
		t.Fatal(err)
	}
	revision := defs[0].Revision
	set := func(patch flow.DispatcherPatch, affected []string) {
		t.Helper()
		var result flow.Result
		if err := client.Post(t.Context(), "/v1/workstreams/default/dispatchers/build", "", patch, &result); err != nil {
			t.Fatal(err)
		}
		if result.Dispatcher == nil || result.Dispatcher.Outcome != "applied_in_place" || !slices.Equal(result.Dispatcher.AffectedRuns, affected) || len(result.Dispatcher.PendingRuns) != 0 {
			t.Fatalf("set = %+v", result)
		}
	}
	set(flow.DispatcherPatch{Concurrency: new(3), SourcePatch: flow.SourcePatch{Every: new("1m")}}, []string{"R1"})
	waitFor(t, func() bool { return len(submitted()) == 3 && fileExists(filepath.Join(dir, "R3.polls")) })
	if got := remoteRestartRun(t, client, "R1"); got.Closed || got.ID != original.ID {
		t.Fatalf("original run changed: %+v", got)
	}
	var board api.Board
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && board.Loops[0].EverySeconds == 60
	})
	set(flow.DispatcherPatch{Concurrency: new(1)}, []string{"R1", "R2", "R3"})
	for _, id := range []string{"R1", "R2"} {
		writeServeConfig(t, filepath.Join(dir, id+".done"), "")
		waitFor(t, func() bool { return remoteRestartRun(t, client, id).Closed })
		raw, _ := os.ReadFile(filepath.Join(dir, "R3.polls"))
		count := len(raw)
		waitFor(t, func() bool { raw, _ := os.ReadFile(filepath.Join(dir, "R3.polls")); return len(raw) > count+4 })
		if len(submitted()) != 3 {
			t.Fatalf("claimed above lowered limit: %v", submitted())
		}
	}
	writeServeConfig(t, filepath.Join(dir, "R3.done"), "")
	waitFor(t, func() bool { return len(submitted()) == 4 })
	ids := submitted()
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"R1", "R2", "R3", "R4"}) {
		t.Fatalf("duplicate submit: %v", ids)
	}
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil || defs[0].Revision != revision {
		t.Fatalf("definition restarted: %+v, %v", defs, err)
	}
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type != flow.EvRunClosed {
			continue
		}
		var p struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(ev.Data, &p) != nil || p.Reason != flow.CloseSubmitted {
			t.Fatalf("tuning closed a run: %+v", ev)
		}
	}
}

func TestServePendingRemoteUnconfirmedClosures(t *testing.T) {
	for _, scenario := range []string{"status-errors", "started-submit-fails", "invalid-submit-output", "non-resumable-shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
			status := []string{"sh", "-ec", `if [ -f "$1/fail" ]; then exit 1; fi
 : > "$1/polling"
 printf '%s\n' running`, "sh", dir}
			optIn := "true"
			if scenario == "non-resumable-shutdown" {
				optIn = "false"
			}
			data := remoteRestartConfig(dir, "stored", "5ms", optIn, 1, status)
			if scenario == "started-submit-fails" || scenario == "invalid-submit-output" {
				cmd := data["commands"].([]any)[0].(map[string]any)
				exit := "exit 1"
				if scenario == "invalid-submit-output" {
					exit = "echo invalid-task-output"
				}
				cmd["command"] = []string{"sh", "-ec", `: > "$1/platform-task"
 while [ ! -f "$1/fail" ]; do sleep 0.01; done
 ` + exit, "sh", dir}
			}
			client, logs, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(logs.String())
				}
			})
			seedRemoteRestart(t, client, 1)
			runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
			marker := "polling"
			if scenario == "started-submit-fails" || scenario == "invalid-submit-output" {
				marker = "platform-task"
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, marker)) })
			runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--assigned")
			if scenario == "non-resumable-shutdown" {
				stop()
				client, _, _ = startStoredLoopService(t, db, config, data, cli.Deps{})
			} else {
				writeServeConfig(t, filepath.Join(dir, "fail"), "")
			}
			waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
			var board api.Board
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, flag := range board.Flags {
				if flag.UnconfirmedRemote != nil && !flag.Closed && flag.Ask == flow.AskVerify {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing verification hold: %+v", board.Flags)
			}
			var result flow.Result
			err := client.Post(t.Context(), "/v1/claims", "", api.ClaimRequest{RunnerID: "another", SliceID: "I1.1"}, &result)
			if flow.CodeOf(err) != flow.CodeConflict {
				t.Fatalf("unconfirmed platform task reclaimed: %v %+v", err, result)
			}
			for _, ev := range remoteRestartEvents(t, client) {
				if ev.Type == flow.EvRunClosed && strings.Contains(string(ev.Data), `"remote_terminated":true`) {
					t.Fatalf("unconfirmed termination: %+v", ev)
				}
			}
		})
	}
}

func TestServeTuningRestartsStoppedDispatcherWithoutRevisionChange(t *testing.T) {
	dir := t.TempDir()
	data := remoteRestartConfig(dir, "stored", "", "", 1, nil)
	cmd := data["commands"].([]any)[0].(map[string]any)
	cmd["command"] = []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/attempts"; exit 1`, "sh", dir}
	client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	seedRemoteRestart(t, client, 1)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--max-failures", "1", "--idle", "5ms", "--max-idle", "10ms")
	var board api.Board
	stopped := func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && board.Loops[0].State == "stopped"
	}
	waitFor(t, stopped)
	var defs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil {
		t.Fatal(err)
	}
	revision := defs[0].Revision
	for _, args := range [][]string{
		{"--link-template", "https://example.com/{task}"},
		{"--link-template", ""},
		{},
	} {
		runLoopCLI(t, client, 0, append([]string{"dispatcher", "set", "default", "build"}, args...)...)
	}
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--every", "1m", "--json")
	waitFor(t, func() bool {
		raw, _ := os.ReadFile(filepath.Join(dir, "attempts"))
		return len(strings.Fields(string(raw))) == 2 && stopped()
	})
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil || defs[0].Revision != revision {
		t.Fatalf("stopped tuning bumped revision: %+v %v", defs, err)
	}
	if got := strings.Count(logs.String(), "stored dispatch default/build replaced"); got != 1 {
		t.Fatalf("metadata restarted stopped loop: replacements=%d\n%s", got, logs.String())
	}
}

func TestDispatcherSetOutput(t *testing.T) {
	for _, outcome := range []string{"unchanged", "applied_in_place", "applied", "pending"} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", outcome, asJSON), func(t *testing.T) {
				dir := t.TempDir()
				data := remoteRestartConfig(dir, "stored", "5ms", "true", 1, []string{"sh", "-ec", `: > "$1/polling"; echo running`, "sh", dir})
				client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
				runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
				if outcome == "pending" || outcome == "applied_in_place" {
					seedRemoteRestart(t, client, 1)
					waitFor(t, func() bool { return fileExists(filepath.Join(dir, "polling")) })
				}
				args := []string{"--server", client.BaseURL, "--as", client.Actor, "dispatcher", "set", "default", "build"}
				switch outcome {
				case "applied_in_place":
					args = append(args, "--concurrency", "2")
				case "applied", "pending":
					args = append(args, "--runner", "next")
				}
				if asJSON {
					args = append(args, "--json")
				}
				var out, errOut bytes.Buffer
				if code := cli.Run(t.Context(), args, &out, &errOut); code != 0 {
					t.Fatalf("exit %d: %s", code, errOut.String())
				}
				affected, pending := []string{}, []string{}
				if outcome == "pending" {
					affected, pending = []string{"R1"}, []string{"R1"}
				} else if outcome == "applied_in_place" {
					affected = []string{"R1"}
				}
				if asJSON {
					var result flow.Result
					if err := json.Unmarshal(out.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					c := result.Dispatcher
					if c == nil || c.Outcome != outcome || !reflect.DeepEqual(c.AffectedRuns, affected) || !reflect.DeepEqual(c.PendingRuns, pending) {
						t.Fatalf("output: %s", out.String())
					}
				} else {
					affectedText, pendingText := "-", "-"
					if len(affected) != 0 {
						affectedText = strings.Join(affected, ",")
					}
					if len(pending) != 0 {
						pendingText = strings.Join(pending, ",")
					}
					want := fmt.Sprintf("dispatcher default/build: %s; affected runs: %s; cancelled runs: -; pending runs: %s\n", outcome, affectedText, pendingText)
					if out.String() != want {
						t.Fatalf("stdout = %q, want %q", out.String(), want)
					}
				}
			})
		}
	}
}

func TestServeNonCancellablePendingWaitsForTerminalStatus(t *testing.T) {
	for _, outcome := range []string{"failed", "succeeded"} {
		t.Run(outcome, func(t *testing.T) { testServeNonCancellablePendingCompletion(t, outcome) })
	}
}

func testServeNonCancellablePendingCompletion(t *testing.T, outcome string) {
	dir := t.TempDir()
	status := []string{"sh", "-ec", `trap 'echo signal >> "$1/signals"' TERM INT
 echo poll >> "$1/polls"
 if [ "$METRONOME_RUN_ID" = R1 ] && [ -f "$1/done" ]; then
  if [ "$2" = succeeded ]; then
   printf '%s\n' example/complete > "$METRONOME_BRANCH_FILE"
   echo succeeded
  else echo failed complete; fi
 else echo running; fi`, "sh", dir, outcome}
	data := remoteRestartConfig(dir, "stored", "5ms", "true", 1, status)
	client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	seedRemoteRestart(t, client, 2)
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "polls")) })
	var original []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &original); err != nil {
		t.Fatal(err)
	}
	revision := original[0].Revision
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--runner", "updated")
	raw, _ := os.ReadFile(filepath.Join(dir, "polls"))
	count := len(raw)
	waitFor(t, func() bool { raw, _ := os.ReadFile(filepath.Join(dir, "polls")); return len(raw) > count+20 })
	if got := remoteRestartRun(t, client, "R1"); got.Closed {
		t.Fatalf("run changed during drain: %+v", got)
	}
	var pendingDefs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &pendingDefs); err != nil {
		t.Fatal(err)
	}
	if pendingDefs[0].Revision != revision || pendingDefs[0].Pending == nil || !slices.Equal(pendingDefs[0].Pending.AffectedRuns, []string{"R1"}) {
		t.Fatalf("pending definition: %+v", pendingDefs)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "submits"))
	if string(raw) != "R1\n" || fileExists(filepath.Join(dir, "signals")) {
		t.Fatalf("drain interrupted or resubmitted: %q", raw)
	}
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type == flow.EvRunClosed {
			t.Fatalf("closed before platform termination: %s", ev.Data)
		}
	}
	writeServeConfig(t, filepath.Join(dir, "done"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
	wantReason := flow.CloseReleased
	if outcome == "succeeded" {
		wantReason = flow.CloseSubmitted
	}
	if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != wantReason {
		t.Fatalf("completion: %+v", run)
	}
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	for _, flag := range board.Flags {
		if flag.UnconfirmedRemote != nil {
			t.Fatalf("platform-confirmed completion raised hold: %+v", flag)
		}
	}
	waitFor(t, func() bool {
		var defs []api.DispatcherView
		return client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs) == nil && len(defs) == 1 && defs[0].Pending == nil && defs[0].Revision != revision
	})
	waitFor(t, func() bool {
		raw, _ := os.ReadFile(filepath.Join(dir, "submits"))
		return len(strings.Fields(string(raw))) >= 2
	})
	var claimedRef flow.DispatcherRef
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type == flow.EvSliceClaimed {
			var p struct {
				RunID      string             `json:"run_id"`
				Dispatcher flow.DispatcherRef `json:"dispatcher"`
			}
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				t.Fatal(err)
			}
			if p.RunID == "R2" {
				claimedRef = p.Dispatcher
			}
		}
	}
	if claimedRef.Revision == 0 || claimedRef.Revision == revision {
		t.Fatalf("subsequent claim used stale definition: %+v", claimedRef)
	}
	run := remoteRestartRun(t, client, "R2")
	if run.RunnerID != "updated" {
		t.Fatalf("updated definition not used: %+v", run)
	}
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type == flow.EvRunClosed && strings.Contains(string(ev.Data), `"run_id":"R1"`) && !strings.Contains(string(ev.Data), `"remote_terminated":true`) {
			t.Fatalf("terminal status not confirmed: %s", ev.Data)
		}
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "submits"))
	ids := strings.Fields(string(raw))
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"R1", "R2"}) {
		t.Fatalf("duplicate submit: %v", ids)
	}
}

func TestServePendingSucceededPlanAndRelease(t *testing.T) {
	for _, stage := range []string{"plan", "release"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			status := []string{"sh", "-ec", `printf '%s' "$METRONOME_RUN_ID" > "$1/polling"
 if [ ! -f "$1/done" ]; then echo running; exit; fi
 case "$METRONOME_STAGE" in
 plan) printf '%s\n' '[{"title":"Example","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE";;
 release) printf '%s\n' '{"outcome":"released","summary":"Verified","evidence":"https://example.com/deploy/42"}' > "$METRONOME_RELEASE_FILE";;
 esac
 echo succeeded`, "sh", dir}
			data := remoteRestartConfig(dir, "stored", "5ms", "true", 1, status)
			if stage == "plan" {
				data["workstreams"].([]any)[0].(map[string]any)["plan_gate"] = map[string]any{"approval": "never"}
			}
			client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(logs.String())
				}
			})
			if stage == "plan" {
				seedRemotePlanRestart(t, client)
			} else {
				seedRelease(&env{t: t, dir: dir, url: client.BaseURL})
			}
			runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--stage", stage, "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
			var runID string
			waitFor(t, func() bool {
				raw, _ := os.ReadFile(filepath.Join(dir, "polling"))
				runID = string(raw)
				return runID != ""
			})
			var defs []api.DispatcherView
			if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil {
				t.Fatal(err)
			}
			revision := defs[0].Revision
			runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--runner", "next")
			if run := remoteRestartRun(t, client, runID); run.Closed {
				t.Fatalf("pending closed task: %+v", run)
			}
			writeServeConfig(t, filepath.Join(dir, "done"), "")
			waitFor(t, func() bool { return remoteRestartRun(t, client, runID).Closed })
			wantReason := flow.CloseProposed
			wantEvent := flow.EvPlanProposed
			if stage == "release" {
				wantReason = flow.CloseReported
				wantEvent = flow.EvReleaseReported
			}
			if run := remoteRestartRun(t, client, runID); run.ClosedReason != wantReason {
				t.Fatalf("completion: %+v", run)
			}
			waitFor(t, func() bool {
				return client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs) == nil && len(defs) == 1 && defs[0].Pending == nil && defs[0].Revision != revision
			})
			var board api.Board
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			for _, flag := range board.Flags {
				if flag.UnconfirmedRemote != nil {
					t.Fatalf("confirmed completion raised remote hold: %+v", flag)
				}
			}
			foundClose, foundSource := false, false
			for _, ev := range remoteRestartEvents(t, client) {
				var p struct {
					RunID            string `json:"run_id"`
					Source           string `json:"source"`
					RemoteTerminated bool   `json:"remote_terminated"`
				}
				if err := json.Unmarshal(ev.Data, &p); err != nil {
					t.Fatal(err)
				}
				if p.RunID != runID {
					continue
				}
				if ev.Type == flow.EvRunClosed {
					foundClose = true
					if !p.RemoteTerminated {
						t.Fatalf("lost platform confirmation: %s", ev.Data)
					}
				}
				if ev.Type == wantEvent {
					foundSource = true
					if p.Source != "run" {
						t.Fatalf("lost token provenance: %s", ev.Data)
					}
				}
			}
			if !foundClose || !foundSource {
				t.Fatal("missing completion/provenance events")
			}
			raw, err := os.ReadFile(filepath.Join(dir, "submits"))
			if err != nil || string(raw) != runID+"\n" {
				t.Fatalf("duplicate submit: %q %v", raw, err)
			}
			if stage == "plan" {
				var result flow.Result
				if err := client.Post(t.Context(), "/v1/claims", "", api.ClaimRequest{RunnerID: "implementer", SliceID: "I1.1"}, &result); err != nil {
					t.Fatalf("confirmed plan blocked child claim: %v", err)
				}
			} else if len(board.Items) != 1 || board.Items[0].ReleaseSignoff == "" {
				t.Fatalf("normal release sign-off lost: %+v", board.Items)
			}
		})
	}
}
