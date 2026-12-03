package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

const restartStatus = `
	if [ -n "${METRONOME_RUN_TOKEN-}" ]; then token=present; else token=absent; fi
	printf '%s' "$token" > "$1/$METRONOME_RUN_ID.token"
	test "$METRONOME_TASK" = T1
	if [ -f "$1/block" ]; then
		: > "$1/status-blocked"
		exec sleep 60
	fi
	if [ -f "$1/$METRONOME_RUN_ID.done" ]; then
		printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"
		printf '%s\n' succeeded
	else
		printf '%s\n' running
	fi`

func remoteRestartConfig(dir, origin, poll, resumable string, concurrency int, status []string) map[string]any {
	if status == nil {
		status = []string{"sh", "-ec", restartStatus, "sh", dir}
	}
	payload, _ := json.Marshal(map[string]any{"task": "T1", "status": status, "resumable": json.RawMessage(resumable)})
	if resumable == "" {
		payload, _ = json.Marshal(map[string]any{"task": "T1", "status": status})
	}
	command := []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1/submits"; printf '%s\n' "$2"`, "sh", dir, string(payload)}
	workstream := map[string]any{"name": "default", "owners": []string{"owner"}}
	config := map[string]any{"version": 1, "actor": "owner", "workstreams": []any{workstream}}
	if origin == "stored" {
		config["commands"] = []any{map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": command}}
	} else {
		workstream["dispatch"] = []any{map[string]any{"name": "build", "runner": "builder", "actor": "builder", "remote": true,
			"poll": poll, "idle": "5ms", "max_idle": "10ms", "concurrency": concurrency, "command": command}}
	}
	return config
}

func seedRemoteRestart(t *testing.T, client api.Client, count int) {
	t.Helper()
	var items []flow.BacklogItem
	for number := 1; number <= count; number++ {
		items = append(items, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: "Example", Owner: "owner",
			Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}})
	}
	post := func(path string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: items})
	for number := 1; number <= count; number++ {
		id := fmt.Sprintf("I%d", number)
		post("/v1/plan/start", api.PlanStartRequest{ItemID: id})
		post("/v1/items/"+id+"/plan/approve", api.ApproveRequest{})
	}
}

func remoteRestartEvents(t *testing.T, client api.Client) []flow.Event {
	t.Helper()
	var events []flow.Event
	if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	return events
}

func remoteRestartRun(t *testing.T, client api.Client, id string) flow.Run {
	t.Helper()
	var run flow.Run
	if err := client.Get(t.Context(), "/v1/runs/"+id, &run); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestServeResumesRemoteRun(t *testing.T) {
	for _, origin := range []string{"stored", "config"} {
		t.Run(origin, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteRestartConfig(dir, origin, "10ms", "true", 1, nil)
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			client, firstLog, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemoteRestart(t, client, 1)
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--runner", "builder")
			}
			runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
			stop()
			if log := firstLog.String(); !strings.Contains(log, "left run R1 open") || strings.Contains(log, "run R1 failed") {
				t.Fatal(log)
			}
			if err := os.Remove(filepath.Join(dir, "block")); err != nil {
				t.Fatal(err)
			}
			client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			waitFor(t, func() bool {
				return strings.Contains(log.String(), "resumed polling remote task T1 after service restart")
			})
			if run := remoteRestartRun(t, client, "R1"); run.Closed || run.LastNote != "resumed polling remote task T1 after service restart" {
				t.Fatalf("adopted run = %+v", run)
			}
			if status := readPauseStatus(t, client); !status.Paused || status.OpenRuns != 1 || status.Drained {
				t.Fatalf("adopted dispatcher status: %+v", status)
			}
			writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
			assertRemoteRestartSubmitted(t, client, dir, origin)
			if status := readPauseStatus(t, client); !status.Drained {
				t.Fatalf("dispatcher with closed adopted run: %+v", status)
			}
		})
	}
}

func assertRemoteRestartSubmitted(t *testing.T, client api.Client, dir, origin string) {
	t.Helper()
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
	if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseSubmitted {
		t.Fatalf("completed run = %+v", run)
	}
	for name, want := range map[string]string{"submits": "R1\n", "R1.token": "absent"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; want %q", name, data, err, want)
		}
	}
	claims, records, closes, notes := 0, 0, 0, 0
	for _, event := range remoteRestartEvents(t, client) {
		switch event.Type {
		case flow.EvSliceClaimed:
			claims++
			if !strings.Contains(string(event.Data), `"origin":"`+origin+`"`) {
				t.Fatalf("dispatcher origin: %s", event.Data)
			}
		case flow.EvRemoteTaskRecorded:
			records++
		case flow.EvRunClosed:
			closes++
		case flow.EvRunTokenIssued:
			if claims > 0 {
				t.Fatal("run token reissued after claim")
			}
		case flow.EvHeartbeat:
			notes++
			if !strings.Contains(string(event.Data), "resumed polling remote task T1 after service restart") {
				t.Fatalf("unexpected heartbeat: %s", event.Data)
			}
		}
	}
	if claims != 1 || records != 1 || closes != 1 || notes != 1 {
		t.Fatalf("claims=%d records=%d closes=%d notes=%d", claims, records, closes, notes)
	}
}

func TestServeRecoversRemoteRunAfterCrash(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	data := remoteRestartConfig(dir, "config", "1s", "true", 1, nil)
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	writeServeConfig(t, config, string(body))
	argv := helper(t, "metronome", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h")
	cmd := exec.Command(argv[0], argv[1:]...)
	started := make(chan string, 1)
	var log runOutputBuffer
	cmd.Stdout, cmd.Stderr = serveOutput{&log, started}, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := sync.OnceFunc(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Error("service did not crash")
		}
	})
	t.Cleanup(kill)
	var client api.Client
	select {
	case address := <-started:
		client = api.Client{BaseURL: address, Actor: "owner"}
	case <-time.After(10 * time.Second):
		t.Fatal(log.String())
	}
	waitFor(t, func() bool { return client.Get(t.Context(), "/v1/board", new(api.Board)) == nil })
	seedRemoteRestart(t, client, 1)
	waitFor(t, func() bool {
		for _, event := range remoteRestartEvents(t, client) {
			if event.Type == flow.EvRemoteTaskRecorded {
				return true
			}
		}
		return false
	})
	kill()
	writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
	client, _, _ = startStoredLoopService(t, db, config, data, cli.Deps{})
	assertRemoteRestartSubmitted(t, client, dir, "config")
}

func TestServeRemoteAdoptionRespectsLowerConcurrency(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", "true", 2, nil), cli.Deps{})
	seedRemoteRestart(t, client, 3)
	waitFor(t, func() bool {
		return fileExists(filepath.Join(dir, "R1.token")) && fileExists(filepath.Join(dir, "R2.token"))
	})
	stop()
	client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", "true", 1, nil), cli.Deps{})
	waitFor(t, func() bool {
		return strings.HasPrefix(remoteRestartRun(t, client, "R1").LastNote, "resumed") && strings.HasPrefix(remoteRestartRun(t, client, "R2").LastNote, "resumed")
	})
	writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R1").Closed })
	if data, err := os.ReadFile(filepath.Join(dir, "submits")); err != nil || len(strings.Fields(string(data))) != 2 {
		t.Fatalf("claimed with one adopted run still running: %q, %v", data, err)
	}
	writeServeConfig(t, filepath.Join(dir, "R2.done"), "")
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R3.token")) })
	writeServeConfig(t, filepath.Join(dir, "R3.done"), "")
	waitFor(t, func() bool { return remoteRestartRun(t, client, "R3").Closed })
	for _, id := range []string{"R1", "R2", "R3"} {
		if run := remoteRestartRun(t, client, id); run.ClosedReason != flow.CloseSubmitted {
			t.Fatalf("run = %+v", run)
		}
	}
}

func TestServeRemoteStoredDefinitionChangeBeforeShutdown(t *testing.T) {
	for _, operation := range []string{"replace", "remove"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil)
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			var hold atomic.Bool
			held := make(chan struct{})
			t.Cleanup(cli.SetBeforeStoredReconcileHook(func(ctx context.Context) {
				if hold.Load() {
					close(held)
					<-ctx.Done()
				}
			}))
			client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemoteRestart(t, client, 1)
			runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			hold.Store(true)
			path := "/v1/workstreams/default/dispatchers/build"
			var body any = flow.DispatcherPatch{Assigned: new(true)}
			if operation == "remove" {
				path += "/remove"
				body = struct{}{}
			}
			var result flow.Result
			if err := client.Post(t.Context(), path, "change", body, &result); err != nil {
				t.Fatal(err)
			}
			select {
			case <-held:
			case <-time.After(10 * time.Second):
				t.Fatal("reconcile did not reach the hold")
			}
			if len(result.Events) != 2 || result.Events[1].Type != flow.EvRunClosed || !strings.Contains(string(result.Events[1].Data), "remote task T1") {
				t.Fatalf("change result = %+v", result)
			}
			stop()
			hold.Store(false)
			client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "remote task T1") {
				t.Fatalf("released run = %+v", run)
			}
			if strings.Contains(log.String(), "resumed polling") {
				t.Fatal(log.String())
			}
		})
	}
}

func TestServeRemoteDoesNotAdoptDifferentDispatcher(t *testing.T) {
	for _, mismatch := range []string{"actor", "origin", "local", "plan"} {
		t.Run(mismatch, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			origin := "config"
			if mismatch == "origin" {
				origin = "stored"
			}
			client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, origin, "10ms", "true", 1, nil), cli.Deps{})
			seedRemoteRestart(t, client, 1)
			if origin == "stored" {
				runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
			}
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.token")) })
			stop()
			data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
			dispatcher := data["workstreams"].([]any)[0].(map[string]any)["dispatch"].([]any)[0].(map[string]any)
			switch mismatch {
			case "actor":
				dispatcher["actor"] = "other"
			case "local":
				dispatcher["remote"] = false
				delete(dispatcher, "poll")
			case "plan":
				dispatcher["stage"] = "plan"
			}
			client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
			waitFor(t, func() bool { return strings.Contains(log.String(), "no work (") })
			if run := remoteRestartRun(t, client, "R1"); run.Closed || run.LastNote != "" || strings.Contains(log.String(), "resumed polling") {
				t.Fatalf("mismatched run = %+v\n%s", run, log.String())
			}
		})
	}
}

func TestServeRemoteNonResumableDropsOnShutdown(t *testing.T) {
	for _, value := range []string{"", "false", `"true"`, "1"} {
		t.Run("value="+value, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			writeServeConfig(t, filepath.Join(dir, "block"), "")
			client, _, stop := startStoredLoopService(t, db, config, remoteRestartConfig(dir, "config", "10ms", value, 1, nil), cli.Deps{})
			seedRemoteRestart(t, client, 1)
			waitFor(t, func() bool { return fileExists(filepath.Join(dir, "status-blocked")) })
			stop()
			client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", value, 1, nil), cli.Deps{})
			if run := remoteRestartRun(t, client, "R1"); run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "stopped waiting for remote task T1") {
				t.Fatalf("unrecorded run = %+v", run)
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded {
					t.Fatal("unrecorded task was persisted")
				}
			}
		})
	}
}

func TestServeRemoteRefusedRunDirectoryStaysPrivate(t *testing.T) {
	for _, location := range []string{"task", "argv"} {
		t.Run(location, func(t *testing.T) {
			dir := t.TempDir()
			db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
			data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
			status, err := json.Marshal([]string{"sh", "-ec", `
				actual=${METRONOME_BRIEF%/*}
				if [ "$2" = task ]; then test "$METRONOME_TASK" = "$actual"; else
					test "$METRONOME_TASK" = T1 && test "$3" = "$actual"
				fi
				printf '%s\n' "$actual" > "$1/status-blocked"
				exec sleep 60`, "sh", dir, location})
			if err != nil {
				t.Fatal(err)
			}
			dispatcher := data["workstreams"].([]any)[0].(map[string]any)["dispatch"].([]any)[0].(map[string]any)
			dispatcher["command"] = []string{"sh", "-ec", `
				actual=${METRONOME_BRIEF%/*}
				if [ "$1" = task ]; then
					printf '{"task":"%s","status":%s],"resumable":true}\n' "$actual" "$2"
				else
					printf '{"task":"T1","status":%s,"%s"],"resumable":true}\n' "$2" "$actual"
				fi`, "sh", location, strings.TrimSuffix(string(status), "]")}
			client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
			seedRemoteRestart(t, client, 1)
			var actual string
			waitFor(t, func() bool {
				path, _ := os.ReadFile(filepath.Join(dir, "status-blocked"))
				actual = strings.TrimSpace(string(path))
				return actual != ""
			})
			stop()
			client, _, _ = startStoredLoopService(t, db, config, remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil), cli.Deps{})
			wantRef := "T1"
			if location == "task" {
				wantRef = "[REDACTED]"
			}
			wantNote := "stopped waiting for remote task " + wantRef
			run := remoteRestartRun(t, client, "R1")
			if run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, wantNote) || strings.Contains(run.LastNote, actual) {
				t.Errorf("unexpected refused run: %+v", run)
			}
			if output := log.String(); !strings.Contains(output, "remote task is not resumable") || strings.Contains(output, actual) {
				t.Errorf("unexpected service log: %s", output)
			}
			for _, event := range remoteRestartEvents(t, client) {
				if event.Type == flow.EvRemoteTaskRecorded || strings.Contains(string(event.Data), actual) {
					t.Errorf("unexpected event: %+v", event)
				}
			}
		})
	}
}

func TestServeRemoteMissingStatusCommandDoesNotExposeArgv(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	const private = "private-status-executable"
	data := remoteRestartConfig(dir, "config", "10ms", "true", 1, []string{filepath.Join(dir, private), "private-status-arg"})
	client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
	seedRemoteRestart(t, client, 1)
	var board api.Board
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Loops) == 1 && strings.Contains(board.Loops[0].LastError, "status command could not be started")
	})
	for _, diagnostic := range []string{log.String(), board.Loops[0].LastError, remoteRestartRun(t, client, "R1").LastNote} {
		if !strings.Contains(diagnostic, "status command could not be started") || strings.Contains(diagnostic, "private-status-") {
			t.Fatalf("unexpected diagnostic: %s", diagnostic)
		}
	}
}
