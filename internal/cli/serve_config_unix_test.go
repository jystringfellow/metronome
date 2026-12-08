//go:build unix

package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestServeStoredDispatcher(t *testing.T) {
	dir := t.TempDir()
	data := map[string]any{
		"version": 1, "actor": "operator",
		"commands": []any{
			map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": []string{"sh", "-ec", `
				test "$METRONOME_ACTOR" = builder
				test "$METRONOME_STAGE" = plan
				test "$METRONOME_PARAM_MODE" = live
				printf '%s\n' "$$" > "$2/$METRONOME_RUN_ID.pid"
				exec "$1" trap "$2/$METRONOME_RUN_ID.ready" "$2/$METRONOME_RUN_ID.signal"`, "sh", helper(t)[0], dir},
				"params": []any{map[string]any{"name": "mode", "pattern": "live", "required": true}}},
			map[string]any{"name": "remote-worker", "kind": "dispatch", "actor": "builder", "command": []string{helper(t)[0], "remote-submit", dir}},
		},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	ctx := t.Context()
	const path = "/v1/workstreams/default/dispatchers"
	post := func(path string, value any) {
		t.Helper()
		if err := client.Post(ctx, path, "", value, nil); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "ACME-1", Title: "One", Owner: "owner"},
		{Ref: "ACME-2", Title: "Two", Owner: "owner"},
		{Ref: "ACME-3", Title: "Three", Owner: "owner"},
		{Ref: "ACME-4", Title: "Four", Owner: "owner"},
	}})
	assign := func(id, runner string) {
		post("/v1/items/"+id+"/assign", api.AssignRequest{Runner: runner})
	}
	assign("I1", "first")
	assign("I2", "first")
	assign("I3", "second")
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "alpha", "--command", "worker",
		"--link-template", "https://example.com/{task}", "--param", "mode=live", "--every", "17s", "--runner", "first", "--stage", "plan",
		"--assigned", "--concurrency", "2", "--idle", "5ms", "--max-idle", "10ms", "--max-failures", "2")
	got := runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")
	var list []flow.StoredDispatcher
	if err := json.Unmarshal([]byte(got), &list); err != nil || len(list) != 1 {
		t.Fatalf("dispatcher list = %s; %v", got, err)
	}
	first := list[0]
	if first.Name != "alpha" || first.Command != "worker" || first.Every != "17s" || first.Params["mode"] != "live" ||
		first.DispatcherSettings != (flow.DispatcherSettings{LinkTemplate: "https://example.com/{task}", Runner: "first", Stage: "plan", Assigned: true,
			Concurrency: 2, Idle: "5ms", MaxIdle: "10ms", MaxFailures: 2}) {
		t.Fatalf("dispatcher settings did not round-trip: %+v", first)
	}
	ready := func(id string) bool { return fileExists(filepath.Join(dir, id+".ready")) }
	waitFor(t, func() bool { return ready("R1") && ready("R2") })
	assertRun := func(id, runner string, closed bool) {
		t.Helper()
		var run flow.Run
		if err := client.Get(ctx, "/v1/runs/"+id, &run); err != nil || run.Closed != closed || run.RunnerID != runner {
			t.Fatalf("run %s = %+v, %v", id, run, err)
		}
	}
	assertStopped := func(id, runner string) {
		t.Helper()
		assertRun(id, runner, true)
		signal, err := os.ReadFile(filepath.Join(dir, id+".signal"))
		if err != nil || string(signal) != syscall.SIGTERM.String() {
			t.Fatalf("run %s did not exit on TERM: %q, %v", id, signal, err)
		}
		var pid int
		body, err := os.ReadFile(filepath.Join(dir, id+".pid"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscan(string(body), &pid); err != nil || pid <= 1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Fatalf("old child %s still exists: pid=%d err=%v", id, pid, err)
		}
	}
	assertRun("R1", "first", false)
	assertRun("R2", "first", false)
	post(path+"/alpha", map[string]string{"runner": "second"})
	waitFor(t, func() bool { return ready("R3") })
	assertStopped("R1", "first")
	assertStopped("R2", "first")
	assertRun("R3", "second", false)
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].Revision <= first.Revision ||
		board.Loops[0].Origin != "stored" || board.Loops[0].EverySeconds != 17 || board.Loops[0].Stage != "plan" {
		t.Fatalf("replacement health = %+v, %v", board.Loops, err)
	}
	runLoopCLI(t, client, 0, "dispatcher", "remove", "default", "alpha")
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 0 })
	assertStopped("R3", "second")
	assign("I4", "second")
	time.Sleep(45 * time.Millisecond)
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	claims := 0
	for _, ev := range events {
		if ev.Type == flow.EvPlanClaimed {
			claims++
			if ev.Actor != "builder" {
				t.Fatalf("claim used the wrong actor: %+v", ev)
			}
		}
	}
	if claims != 3 {
		t.Fatalf("got %d claims, want exactly 3", claims)
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("failed"), 0600); err != nil {
		t.Fatal(err)
	}
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "remote", "--command", "remote-worker",
		"--runner", "second", "--stage", "plan", "--assigned", "--remote", "--poll", "5ms", "--max-failures", "1")
	waitFor(t, func() bool {
		return fileExists(filepath.Join(dir, "polls")) && client.Get(ctx, "/v1/board", &board) == nil &&
			len(board.Loops) == 1 && board.Loops[0].State == "stopped"
	})
	// A presentation edit must not restart a loop stopped at its failure limit.
	oldRevision := board.Loops[0].Revision
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "remote", "--link-template", "https://example.com/{task}")
	runLoopCLI(t, client, 0, "dispatcher", "set", "default", "remote", "--link-template", "")
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].Revision != oldRevision || board.Loops[0].State != "stopped" {
		t.Fatalf("template edit restarted stopped loop: %+v %v", board.Loops, err)
	}
	post(path+"/remote/remove", struct{}{})
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 0 })
}
