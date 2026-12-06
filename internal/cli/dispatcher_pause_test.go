package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

const pauseStatusPath = "/v1/workstreams/default/dispatchers/build/status"

func readPauseStatus(t *testing.T, client api.Client) flow.DispatcherStatus {
	t.Helper()
	var status flow.DispatcherStatus
	if err := client.Get(t.Context(), pauseStatusPath, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestDispatcherPausePersistsAcrossServeRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	data := remoteRestartConfig(dir, "stored", "10ms", "true", 1, nil)
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--remote", "--poll", "10ms", "--idle", "5ms", "--max-idle", "10ms")
	const drained = "paused: true\nopen runs: 0\ndrained: true\n"
	if output := runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build"); output != drained {
		t.Fatal(output)
	}
	seedRemoteRestart(t, client, 1)
	stop()
	client, log, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
	waitFor(t, func() bool { return strings.Count(log.String(), "dispatcher paused; waiting") >= 3 })
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].Summary != "paused; 0 open runs" {
		t.Fatalf("restarted board health: %+v, %v", board.Loops, err)
	}
	for _, ev := range remoteRestartEvents(t, client) {
		if ev.Type == flow.EvSliceClaimed {
			t.Fatalf("paused service issued a claim: %s", ev.Data)
		}
	}
	out := runLoopCLI(t, client, 0, "dispatcher", "status", "default", "build", "--json")
	var status flow.DispatcherStatus
	if err := json.Unmarshal([]byte(out), &status); err != nil || !status.Paused || !status.Drained || status.OpenRuns != 0 {
		t.Fatalf("status: %s, %v", out, err)
	}
	out = runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")
	var list []api.DispatcherView
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 || !list[0].Paused {
		t.Fatalf("list: %s, %v", out, err)
	}
	for _, action := range []string{"pause", "resume", "status"} {
		runLoopCLI(t, client, 2, "dispatcher", action, "default")
		runLoopCLI(t, client, 2, "dispatcher", action, "default", "bad/name")
	}
	out = runLoopCLI(t, client, 0, "dispatcher", "resume", "default", "build", "--json")
	if err := json.Unmarshal([]byte(out), &status); err != nil || status.Paused || status.Drained {
		t.Fatalf("resumed status: %s, %v", out, err)
	}
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.token")) })
}

func TestDispatcherPauseReportsHealthAtCapacityAndDrains(t *testing.T) {
	const refresh = 100 * time.Millisecond
	t.Cleanup(cli.SetDispatchStatusRefresh(refresh))
	dir := t.TempDir()
	data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	seedRemoteRestart(t, client, 2)
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R1.token")) })
	out := runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build", "--json")
	var status flow.DispatcherStatus
	if err := json.Unmarshal([]byte(out), &status); err != nil || !status.Paused || status.OpenRuns != 1 || status.Drained {
		t.Fatalf("paused at capacity: %s, %v", out, err)
	}
	waitHealth := func(summary string) {
		t.Helper()
		deadline := time.Now().Add(refresh + 150*time.Millisecond)
		for {
			var board api.Board
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			if len(board.Loops) == 1 && board.Loops[0].Summary == summary {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("health did not refresh to %q at capacity: %+v", summary, board.Loops)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitHealth("paused; 1 open runs")
	if run := remoteRestartRun(t, client, "R1"); run.Closed {
		t.Fatal("pausing closed the active run")
	}
	runLoopCLI(t, client, 0, "dispatcher", "resume", "default", "build")
	waitHealth("running 1/1")
	if run := remoteRestartRun(t, client, "R1"); run.Closed {
		t.Fatal("run closed before health reflected resume")
	}
	runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
	waitHealth("paused; 1 open runs")
	writeServeConfig(t, filepath.Join(dir, "R1.done"), "")
	waitFor(t, func() bool { return readPauseStatus(t, client).Drained })
	pauseSeen := false
	for _, ev := range remoteRestartEvents(t, client) {
		pauseSeen = pauseSeen || ev.Type == flow.EvDispatcherPaused
		if pauseSeen && ev.Type == flow.EvSliceClaimed {
			t.Fatalf("claim followed pause: %s", ev.Data)
		}
	}
	if output := runLoopCLI(t, client, 0, "dispatcher", "resume", "default", "build"); !strings.HasPrefix(output, "paused: false\n") {
		t.Fatal(output)
	}
	if status := readPauseStatus(t, client); status.Paused || status.Drained {
		t.Fatalf("resumed status: %+v", status)
	}
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "R2.token")) })
}

func TestDispatcherResumeClearsRemovedFilePause(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json")
	data := remoteRestartConfig(dir, "config", "10ms", "true", 1, nil)
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	runLoopCLI(t, client, 0, "dispatcher", "pause", "default", "build")
	stop()
	delete(data["workstreams"].([]any)[0].(map[string]any), "dispatch")
	client, _, _ = startStoredLoopService(t, db, config, data, cli.Deps{})
	if status := readPauseStatus(t, client); !status.Drained {
		t.Fatalf("stale pause: %+v", status)
	}
	if output := runLoopCLI(t, client, 0, "dispatcher", "resume", "default", "build", "--json"); output != "null\n" {
		t.Fatal(output)
	}
	runLoopCLI(t, client, 1, "dispatcher", "status", "default", "build")
}
