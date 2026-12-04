package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestWorkstreamGroupsAPI(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "billing", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(t.Context(), "sam", "", "search", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(t.Context(), "pat", "", "billing", []flow.BacklogItem{{Ref: "ACME-1", Title: "Billing fix", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(t.Context(), "sam", "", "search", []flow.BacklogItem{{Ref: "ACME-2", Title: "Search fix", Owner: "sam"}}); err != nil {
		t.Fatal(err)
	}

	h := api.Handler(eng)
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
		h.ServeHTTP(rec, req)
		return rec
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
	var board api.Board
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Workstreams) != 1 || board.Workstreams[0].Name != "billing" || len(board.Items) != 1 || board.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected grouped board: %+v", board)
	}

	rec = do("GET", "/v1/board?group=missing", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("board empty group: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil || len(board.Workstreams) != 0 || len(board.Items) != 0 {
		t.Fatalf("expected empty grouped board: %+v %v", board, err)
	}

	if rec := do("GET", "/v1/workstreams?group=bad/group", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid workstreams group: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do("GET", "/v1/board?group=bad/group", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid board group: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do("GET", "/v1/board?workstream=billing&group=platform", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("combined workstream and group: %d %s", rec.Code, rec.Body.String())
	}
}
