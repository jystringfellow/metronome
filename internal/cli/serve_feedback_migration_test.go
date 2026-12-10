package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

// serve moves the open slices of a log written before the any-time feedback rule onto it when it starts, and a
// restart on the same database moves nothing more.
func TestServeMovesOpenSlicesOntoAnyTimeFeedbackRule(t *testing.T) {
	ctx := t.Context()
	original := store.NewMemory()
	first, err := flow.NewEngine(ctx, operatedConfig(), original, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
	check(first.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat",
		Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}}}))
	check(first.StartPlan(ctx, "pat", "", "", "I1"))
	check(first.ApprovePlan(ctx, "pat", "", "I1", nil))
	check(first.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	check(first.Submit(ctx, "runner", "", "R1", "branch"))
	check(first.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head"))
	events, err := original.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		var data map[string]json.RawMessage
		if json.Unmarshal(events[i].Data, &data) == nil {
			delete(data, "feedback_any_time")
			events[i].Data, _ = json.Marshal(data)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "events.db")
	db, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Append(ctx, events); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config.json")
	data := map[string]any{"version": 1, "actor": "instance", "operators": []string{"ops"}}
	for start := 1; start <= 2; start++ {
		client, log, stop := startStoredLoopService(t, path, config, data, cli.Deps{})
		client.Actor = "pat"
		var board api.Board
		if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Slices) != 1 || board.Slices[0].FeedbackRule != flow.FeedbackRuleAnyTime {
			t.Fatalf("start %d: %+v %v", start, board.Slices, err)
		}
		var logged []flow.Event
		if err := client.Get(ctx, "/v1/events", &logged); err != nil {
			t.Fatal(err)
		}
		moves := 0
		for _, ev := range logged {
			if ev.Type == flow.EvFeedbackAnyTimeEnabled {
				moves++
			}
		}
		if moves != 1 {
			t.Fatalf("start %d: %d migration events", start, moves)
		}
		if said := strings.Contains(log.String(), "moved 1 open slice(s) onto the any-time feedback rule: I1.1"); said != (start == 1) {
			t.Fatalf("start %d: startup message present = %v\n%s", start, said, log.String())
		}
		stop()
	}
}
