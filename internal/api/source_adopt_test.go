package api_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestSourceAdoptHTTP(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	policy, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "feed", Kind: "intake", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops = policy
	eng, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	const ws, name = "default", "incoming"
	items := []flow.BacklogItem{{Ref: "example-1", Title: "Adopt me", Owner: "owner"}, {Ref: "example-2", Title: "Other", Owner: "operator"}}
	must(eng.SeedOwners(ctx, "operator", map[string][]string{ws: {"owner"}}))
	must(eng.CreateWorkstream(ctx, "operator", "", "team", flow.PartialLimits{}))
	must(eng.IntakeBacklog(ctx, "operator", "", "team", []flow.BacklogItem{{Ref: "other-1", Title: "Other stream", Owner: "owner"}}))
	must(eng.IntakeBacklog(ctx, "operator", "", ws, items))
	must(eng.AddSource(ctx, "operator", "", ws, flow.SourceSpec{Name: name, Command: "feed"}))
	claim := must(eng.ClaimPlan(ctx, "operator", "", "example", ws, "I3"))
	if claim.RunToken == "" {
		t.Fatal("fixture did not issue a run token")
	}

	svc := api.NewService()
	calls := 0
	rows := items[:1]
	var duringRead func()
	svc.Sources(func(_ context.Context, gotWS string, source flow.StoredSource) ([]flow.BacklogItem, error) {
		calls++
		if gotWS != ws || source.Name != name || source.Command != "feed" {
			t.Fatalf("incorrect resolved source: %s %+v", gotWS, source)
		}
		if duringRead != nil {
			duringRead()
		}
		return rows, nil
	})
	svc.Ready(eng, storage)
	const path = "/v1/workstreams/default/sources/incoming/adopt"
	const apply = `{"refs":["example-1"]}`
	const preview = `{"refs":["example-1"],"dry_run":true}`
	request := func(ctx context.Context, actor, body, token string, key bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(body))
		req.Header.Set(api.HeaderActor, actor)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key {
			req.Header.Set(api.HeaderRequestID, "")
		}
		response := httptest.NewRecorder()
		svc.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("got %d, want %d: %s", response.Code, status, response.Body)
		}
		return response
	}
	before := eng.LastSeq()
	request(ctx, "owner", apply, "", false, 403)
	request(ctx, "runner", apply, "", false, 403)
	request(ctx, "operator", apply, claim.RunToken, false, 403)
	request(ctx, "operator", apply, "", true, 400)
	for _, body := range []string{"null", `[]`, `{"refs":[]}`, apply + " {}", `{"refs":["\n"]}`, `{"refs":["example-1","example-1"]}`, `{"refs":["` + "\xff" + `"]}`, strings.Repeat(" ", 1<<20) + apply, `{"refs":["example-1"],"other":true}`} {
		request(ctx, "operator", body, "", false, 400)
	}
	request(ctx, "operator", `{"refs":["example-1","missing"]}`, "", false, 404)
	request(ctx, "operator", `{"refs":["other-1"]}`, "", false, 404)
	if calls != 0 || eng.LastSeq() != before {
		t.Fatal("local rejection ran source or changed event log")
	}
	now = now.Add(cfg.Lease)
	for _, bad := range [][]flow.BacklogItem{nil, {items[0], {Ref: "unrelated"}}, {items[0], items[1], items[1]}} {
		rows = bad
		status := 400
		if len(rows) == 0 {
			status = 409
		}
		request(ctx, "operator", apply, "", false, status)
	}
	rows = items[:1]
	decode := func(response *httptest.ResponseRecorder) flow.SourceAdoptResult {
		t.Helper()
		var result flow.SourceAdoptResult
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := decode(request(ctx, "operator", preview, "", false, 200)); !result.DryRun || len(result.Moves) != 1 || len(result.Events) != 0 || eng.LastSeq() != before {
		t.Fatalf("preview or refusal wrote events: %+v", result)
	}
	if result := decode(request(ctx, "operator", apply, "", false, 200)); result.DryRun || len(result.Events) != 1 || result.Events[0].Type != flow.EvItemSourceAdopted {
		t.Fatalf("unexpected adoption: %+v", result)
	}
	if result := decode(request(ctx, "operator", apply, "", false, 200)); !result.Moves[0].Unchanged || len(result.Events) != 0 || eng.LastSeq() != before+1 {
		t.Fatalf("repeat wrote events: %+v", result)
	}
	readCtx, cancel := context.WithCancel(ctx)
	duringRead = cancel
	request(readCtx, "operator", apply, "", false, 500)
	if eng.LastSeq() != before+1 {
		t.Fatal("canceled adoption changed event log")
	}
	duringRead = func() {
		every := "2m"
		must(eng.SetSource(ctx, "operator", "", ws, name, flow.SourcePatch{Every: &every}))
	}
	request(ctx, "operator", apply, "", false, 409)
	duringRead = func() { must(eng.RemoveSource(ctx, "operator", "", ws, name)) }
	request(ctx, "operator", preview, "", false, 409)
	if events := eng.EventsAfter(before, 0); len(events) != 3 || events[1].Type != flow.EvSourceSet || events[2].Type != flow.EvSourceRemoved {
		t.Fatalf("revision refusals wrote events: %+v", events)
	}
	must(eng.AddSource(ctx, "operator", "", ws, flow.SourceSpec{Name: name, Command: "feed"}))
	must(eng.StartPlan(ctx, "owner", "", ws, "I2"))
	var closedAt int64
	duringRead = func() {
		must(eng.DropPlan(ctx, "owner", "", "I2"))
		closedAt = eng.LastSeq()
	}
	request(ctx, "operator", apply, "", false, 409)
	duringRead = nil
	callsBefore := calls
	request(ctx, "operator", apply, "", false, 409)
	if closedAt == 0 || eng.LastSeq() != closedAt || calls != callsBefore {
		t.Fatal("dropped item allowed a query or adoption")
	}
}
