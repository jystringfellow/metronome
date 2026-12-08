package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestBoardCacheQueryVariants(t *testing.T) {
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.CreateWorkstream(t.Context(), "pat", "", "billing", flow.PartialLimits{}))
	ok(eng.CreateWorkstream(t.Context(), "operator", "", "retired", flow.PartialLimits{}))
	ok(eng.ArchiveWorkstream(t.Context(), "operator", "", "retired"))
	ok(eng.SetWorkstreamGroups(t.Context(), "pat", "", "billing", []string{"platform"}))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "billing", []flow.BacklogItem{{Ref: "EX-1", Title: "Billing", Owner: "pat", Labels: []string{"selected"}}}))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-2", Title: "Default", Owner: "pat"}}))
	h := api.Handler(eng)
	get := func(query, tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/board"+query, nil)
		r.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, r)
		return res
	}
	var tags []string
	var bodies [][]byte
	for index, tc := range []struct {
		query              string
		items, workstreams int
	}{
		{"", 2, 2}, {"?archived=true", 2, 3}, {"?workstream=default", 1, 1},
		{"?group=platform", 1, 1}, {"?label=selected", 1, 2},
		{"?workstream=default&label=selected", 0, 1},
	} {
		response := get(tc.query, "")
		var board api.Board
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &board) != nil || len(board.Items) != tc.items || len(board.Workstreams) != tc.workstreams {
			t.Fatalf("%s: %d %s", tc.query, response.Code, response.Body)
		}
		tag := response.Header().Get("ETag")
		for previous, previousTag := range tags {
			if tag == previousTag || bytes.Equal(bodies[previous], response.Body.Bytes()) {
				t.Fatalf("queries %d/%d share representation or tag", previous, index)
			}
		}
		tags = append(tags, tag)
		bodies = append(bodies, bytes.Clone(response.Body.Bytes()))
		if res := get(tc.query, tag); res.Code != 304 || res.Body.Len() != 0 {
			t.Fatal("query not reused", tc.query)
		}
	}
	for _, tc := range []struct {
		query string
		index int
	}{
		{"?archived=false", 0}, {"?label=Selected", 4}, {"?group=PLATFORM", 3},
	} {
		if res := get(tc.query, tags[tc.index]); res.Code != 304 {
			t.Fatalf("normalized query %s: %d %s", tc.query, res.Code, res.Body)
		}
	}
	for _, tag := range []string{tags[0], "*"} {
		for _, tc := range []struct {
			query string
			code  int
		}{
			{"?workstream=unknown", 404}, {"?archived=invalid", 400}, {"?group=", 400}, {"?label=", 400},
		} {
			if res := get(tc.query, tag); res.Code != tc.code {
				t.Fatalf("%s: %d want %d", tc.query, res.Code, tc.code)
			}
		}
	}
	if builds, serializations := api.BoardCacheCounts(h); builds != uint64(len(tags)) || serializations != builds {
		t.Fatalf("query builds/serializations %d/%d want %d", builds, serializations, len(tags))
	}
}

func TestBoardCacheReplacementRepresentations(t *testing.T) {
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Original", Owner: "pat"}}))
	svc := api.NewService()
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc.Health(supervise.NewHealth(func() time.Time { return clock }, nil))
	svc.Ready(eng, storage)
	get := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/board", nil)
		r.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		svc.ServeHTTP(res, r)
		return res
	}
	original := get("")
	seq := eng.LastSeq()
	clock = clock.Add(time.Hour)
	svc.Health(supervise.NewHealth(func() time.Time { return clock }, nil))
	svc.Ready(eng, storage)
	changed := get(original.Header().Get("ETag"))
	if changed.Code != http.StatusOK || changed.Header().Get("ETag") == original.Header().Get("ETag") || bytes.Equal(original.Body.Bytes(), changed.Body.Bytes()) || eng.LastSeq() != seq {
		t.Fatal("same-position health replacement reused validator")
	}
	replacement, replacementStorage := boardEngine(t)
	ok(replacement.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Replacement", Owner: "pat"}}))
	if replacement.LastSeq() != seq {
		t.Fatal("replacement fixture differs in sequence")
	}
	svc.Ready(replacement, replacementStorage)
	restored := get(changed.Header().Get("ETag"))
	if restored.Code != 200 || restored.Header().Get("ETag") == changed.Header().Get("ETag") || !bytes.Contains(restored.Body.Bytes(), []byte(`"title":"Replacement"`)) {
		t.Fatal("replacement log reused validator")
	}
	if get(restored.Header().Get("ETag")).Code != 304 {
		t.Fatal("replacement did not stabilize")
	}
}
