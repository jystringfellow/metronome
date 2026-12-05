package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestWorkstreamGroupsAPI(t *testing.T) {
	ctx := t.Context()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	mem := store.NewMemory()
	eng, err := flow.NewEngine(ctx, cfg, mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(ctx, "pat", "", "billing", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(ctx, "sam", "", "search", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "pat", "", "billing", []flow.BacklogItem{{Ref: "ACME-1", Title: "Billing fix", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "sam", "", "search", []flow.BacklogItem{{Ref: "ACME-2", Title: "Search fix", Owner: "sam"}}); err != nil {
		t.Fatal(err)
	}

	clock := func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "github_poll", Kind: "github_poll", Every: time.Minute, Round: func(context.Context) error { return nil }},
		{Name: "intake billing", Workstream: "billing", Kind: "intake", Every: time.Minute, Round: func(context.Context) error { return nil }},
		{Name: "intake search", Workstream: "search", Kind: "intake", Every: time.Minute, Round: func(context.Context) error { return nil }},
	}
	health.Register(loops)
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, mem)

	do := func(method, target, actor, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec
	}
	assertBoardShape := func(t *testing.T, body []byte, wantEmpty bool, wantLoops []string) api.Board {
		t.Helper()
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("decode raw board JSON: %v\n%s", err, body)
		}
		if string(raw["review_reads"]) != "{}" {
			t.Fatalf("raw JSON review_reads = %s, want {} (full: %s)", raw["review_reads"], body)
		}
		for _, omitted := range []string{"plan_runs", "release_runs", "proposals"} {
			if _, exists := raw[omitted]; exists {
				t.Fatalf("raw JSON unexpectedly included %q: %s", omitted, body)
			}
		}
		emptyFields := []string{"slices", "runs", "flags"}
		if wantEmpty {
			emptyFields = append(emptyFields, "workstreams", "items")
		}
		for _, field := range emptyFields {
			if string(raw[field]) != "[]" {
				t.Fatalf("raw JSON field %q = %s, want [] (full: %s)", field, raw[field], body)
			}
		}
		var board api.Board
		if err := json.Unmarshal(body, &board); err != nil {
			t.Fatal(err)
		}
		if board.Usage.Ready != 2 {
			t.Fatalf("board usage should remain global (ready=2), got %+v", board.Usage)
		}
		var gotLoops []string
		for _, loop := range board.Loops {
			gotLoops = append(gotLoops, loop.Name)
		}
		slices.Sort(gotLoops)
		slices.Sort(wantLoops)
		if !slices.Equal(gotLoops, wantLoops) {
			t.Fatalf("board loops = %v, want %v", gotLoops, wantLoops)
		}
		return board
	}

	if rec := do("POST", "/v1/workstreams/billing/groups", "pat", `{"groups":["Platform","pat"]}`); rec.Code != http.StatusOK {
		t.Fatalf("set billing groups: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do("POST", "/v1/workstreams/search/groups", "sam", `{"groups":["platform"]}`); rec.Code != http.StatusOK {
		t.Fatalf("set search groups: %d %s", rec.Code, rec.Body.String())
	}

	rec := do("GET", "/v1/workstreams?group=Platform", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list by group: %d %s", rec.Code, rec.Body.String())
	}
	var views []flow.WorkstreamView
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].Name != "billing" || !slices.Equal(views[0].Groups, []string{"pat", "platform"}) || views[1].Name != "search" {
		t.Fatalf("unexpected workstreams: %+v", views)
	}

	rec = do("GET", "/v1/workstreams?group=empty", "", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty group workstreams: %d %s", rec.Code, rec.Body.String())
	}

	rec = do("GET", "/v1/board?group=pat", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("board by group: %d %s", rec.Code, rec.Body.String())
	}
	board := assertBoardShape(t, rec.Body.Bytes(), false, []string{"github_poll", "intake billing"})
	if len(board.Workstreams) != 1 || board.Workstreams[0].Name != "billing" || len(board.Items) != 1 || board.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected grouped board: %+v", board)
	}

	rec = do("GET", "/v1/board?group=missing", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("board empty group: %d %s", rec.Code, rec.Body.String())
	}
	assertBoardShape(t, rec.Body.Bytes(), true, []string{"github_poll"})

	rec = do("GET", "/v1/board?workstream=billing&group=platform", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("matching intersection: %d %s", rec.Code, rec.Body.String())
	}
	board = assertBoardShape(t, rec.Body.Bytes(), false, []string{"github_poll", "intake billing"})
	if len(board.Workstreams) != 1 || board.Workstreams[0].Name != "billing" || len(board.Items) != 1 || board.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected matching intersection: %+v", board)
	}

	rec = do("GET", "/v1/board?workstream=search&group=pat", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("disjoint intersection: %d %s", rec.Code, rec.Body.String())
	}
	assertBoardShape(t, rec.Body.Bytes(), true, []string{"github_poll"})

	if rec := do("GET", "/v1/board?workstream=unknown&group=platform", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown workstream with group: %d %s", rec.Code, rec.Body.String())
	}

	for _, target := range []string{
		"/v1/workstreams?group=",
		"/v1/workstreams?group=bad/group",
		"/v1/workstreams?group=pat&group=platform",
		"/v1/board?group=",
		"/v1/board?group=bad/group",
		"/v1/board?group=pat&group=platform",
	} {
		if rec := do("GET", target, "", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d (%s), want 400", target, rec.Code, rec.Body.String())
		}
	}
}

func TestWorkstreamGroupsBoardEmptyLoopsJSON(t *testing.T) {
	ctx := t.Context()
	mem := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ owner, workstream, group string }{
		{"pat", "billing", "platform"},
		{"sam", "search", "acme"},
	} {
		if _, err := eng.CreateWorkstream(ctx, fixture.owner, "", fixture.workstream, flow.PartialLimits{}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.SetWorkstreamGroups(ctx, fixture.owner, "", fixture.workstream, []string{fixture.group}); err != nil {
			t.Fatal(err)
		}
	}

	clock := func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	health := supervise.NewHealth(clock, nil)
	health.Register([]supervise.Loop{{Name: "intake billing", Workstream: "billing", Kind: "intake", Every: time.Minute}})
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, mem)

	getBoard := func(handler http.Handler, target string) (map[string]json.RawMessage, []byte) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		body := rec.Body.Bytes()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got status %d, want 200: %s", target, rec.Code, body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("%s: decode raw board JSON: %v: %s", target, err, body)
		}
		return raw, body
	}
	assertEmptyLoops := func(handler http.Handler, target string, wantLoopsSince bool) {
		t.Helper()
		raw, body := getBoard(handler, target)
		if string(raw["loops"]) != "[]" {
			t.Fatalf("%s: raw loops = %q, want []: %s", target, raw["loops"], body)
		}
		if _, exists := raw["loops_since"]; exists != wantLoopsSince {
			t.Fatalf("%s: loops_since present = %t, want %t: %s", target, exists, wantLoopsSince, body)
		}
	}

	assertEmptyLoops(svc, "/v1/board?group=acme", true)

	const matchingTarget = "/v1/board?group=platform"
	raw, body := getBoard(svc, matchingTarget)
	var loops []supervise.LoopStatus
	if err := json.Unmarshal(raw["loops"], &loops); err != nil {
		t.Fatalf("%s: decode loops: %v: %s", matchingTarget, err, body)
	}
	if len(loops) != 1 || loops[0].Name != "intake billing" || loops[0].Workstream != "billing" {
		t.Fatalf("%s: want only the billing intake loop: %s", matchingTarget, body)
	}

	assertEmptyLoops(api.Handler(eng), matchingTarget, false)
}
