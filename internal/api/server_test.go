package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func operatedConfig() flow.Config {
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	return cfg
}

func testServer(t *testing.T, storage flow.Store) *httptest.Server {
	t.Helper()
	eng, err := flow.NewEngine(context.Background(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	return server
}

func TestBoardForks(t *testing.T) {
	for _, forks := range []map[string]string{nil, {"acme/app": "example/app"}} {
		cfg := operatedConfig()
		cfg.Forks = forks
		eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(api.Handler(eng))
		resp, body := request(t, server, "GET", "/v1/board")
		server.Close()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["forks"]; resp.StatusCode != 200 || ok != (len(forks) > 0) {
			t.Fatal(string(body))
		}
	}
}

func request(t *testing.T, server *httptest.Server, method, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func TestUnknownRunHistory(t *testing.T) {
	server := testServer(t, store.NewMemory())
	resp, body := request(t, server, http.MethodGet, "/v1/runs/R9/history")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), `"code":"not_found"`) {
		t.Fatalf("history returned %d: %s", resp.StatusCode, body)
	}
}

func TestSliceDropDefaultHandlers(t *testing.T) {
	for _, mode := range []string{"handler", "default"} {
		t.Run(mode, func(t *testing.T) {
			eng, _ := humanReviewFixture(t)
			var handler http.Handler = api.Handler(eng)
			if mode != "handler" {
				service := api.NewService()
				service.Ready(eng, nil)
				handler = service
			}
			server := httptest.NewServer(handler)
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			const path = "/v1/slices/I1.1/drop"
			before := eng.LastSeq()
			stale := flow.SliceQueued
			for _, test := range []struct {
				actor string
				body  api.SliceDropRequest
				code  flow.ErrorCode
			}{
				{"lee", api.SliceDropRequest{}, flow.CodeForbidden},
				{"pat", api.SliceDropRequest{SliceDropPreconditions: flow.SliceDropPreconditions{ExpectedStatus: &stale}}, flow.CodeConflict},
				{"pat", api.SliceDropRequest{Reason: "invalid\nreason"}, flow.CodeInvalid},
				{"pat", api.SliceDropRequest{Reason: "ghp_" + strings.Repeat("a", 36)}, flow.CodeInvalid},
				{"pat", api.SliceDropRequest{Reason: "mrt_R1_" + strings.Repeat("a", 43)}, flow.CodeInvalid},
			} {
				client.Actor = test.actor
				err := client.Post(t.Context(), path, "drop", test.body, nil)
				if flow.CodeOf(err) != test.code || eng.LastSeq() != before {
					t.Fatal(err, eng.LastSeq())
				}
				if strings.HasPrefix(test.body.Reason, "ghp_") || strings.HasPrefix(test.body.Reason, "mrt_") {
					if strings.Contains(err.Error(), test.body.Reason) {
						t.Fatal("credential echoed in rejection")
					}
				}
			}
			client.Actor = "pat"
			if err := client.Post(t.Context(), path, "drop", api.SliceDropRequest{Reason: "Refile work"}, nil); err != nil {
				t.Fatal(err)
			}
			eng.View(func(st *flow.State) {
				if sl := st.Slices["I1.1"]; sl.Status != flow.SliceDropped || sl.PR == nil || sl.DroppedBy != "pat" || sl.DroppedReason != "Refile work" || sl.DroppedAt.IsZero() {
					t.Fatal(sl)
				}
			})
		})
	}
}

func TestSliceDropLiveRunPreconditions(t *testing.T) {
	for _, body := range []string{`{}`, `{"reason":"Refile work"}`, `{"expected_status":"running","expected_run":"R2"}`, `{"expected_status":"queued"}`, `{"expected_run":"R99"}`, `{"expected_run":""}`} {
		t.Run(body, func(t *testing.T) {
			eng, _ := humanReviewFixture(t)
			ok := boardRequireResult(t)
			ok(eng.PRRework(t.Context(), "github", "rework", "I1.1", "head-a", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
			ok(eng.Claim(t.Context(), "runner", "reclaim", "runner", "", "I1.1"))
			service := api.NewService()
			service.Ready(eng, nil)
			server := httptest.NewServer(service)
			defer server.Close()
			before := eng.LastSeq()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/slices/I1.1/drop", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(api.HeaderActor, "pat")
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			conflict := body == `{"expected_status":"queued"}` || body == `{"expected_run":"R99"}` || body == `{"expected_run":""}`
			if conflict {
				if response.StatusCode != http.StatusConflict || eng.LastSeq() != before {
					t.Fatalf("%d: %s", response.StatusCode, data)
				}
				eng.View(func(st *flow.State) {
					if st.Slices["I1.1"].Status != flow.SliceRunning || st.Runs["R2"].Closed {
						t.Fatal("conflict changed live run")
					}
				})
				return
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("%d: %s", response.StatusCode, data)
			}
			eng.View(func(st *flow.State) {
				sl := st.Slices["I1.1"]
				if sl.Status != flow.SliceDropped || sl.PR == nil || sl.PR.Number != 7 || !st.Runs["R2"].Closed {
					t.Fatal("drop did not close run and retain PR", sl)
				}
			})
			events := eng.EventsAfter(before, 100)
			if len(events) < 2 || events[0].Type != "run_closed" || events[1].Type != "slice_dropped" {
				t.Fatal(events)
			}
		})
	}
}

func TestSliceDropHTTPContract(t *testing.T) {
	for _, test := range []struct {
		name, actor, body, id, terminal string
		status                          int
	}{
		{name: "empty body", status: 200},
		{name: "matching status", body: `{"expected_status":"in_review"}`, status: 200},
		{name: "workstream owner", actor: "owner", body: `{}`, status: 200},
		{name: "operator", actor: "operator", body: `{}`, status: 200},
		{name: "malformed", body: `{`, status: 400},
		{name: "unknown field", body: `{"unexpected":true}`, status: 400},
		{name: "long reason", body: `{"reason":"` + strings.Repeat("a", 501) + `"}`, status: 400},
		{name: "missing slice", body: `{}`, id: "I99.1", status: 404},
		{name: "merged", body: `{}`, terminal: "merged", status: 409},
		{name: "already dropped", body: `{}`, terminal: "dropped", status: 409},
	} {
		t.Run(test.name, func(t *testing.T) {
			eng, _ := humanReviewFixture(t)
			ok := boardRequireResult(t)
			ok(eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
			switch test.terminal {
			case "merged":
				ok(eng.PRMerged(t.Context(), "github", "", "I1.1", "pat"))
			case "dropped":
				ok(eng.DropSlice(t.Context(), "pat", "", "I1.1", ""))
			}
			service := api.NewService()
			service.Ready(eng, nil)
			server := httptest.NewServer(service)
			defer server.Close()
			id, actor := test.id, test.actor
			if id == "" {
				id = "I1.1"
			}
			if actor == "" {
				actor = "pat"
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/slices/"+id+"/drop", strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(api.HeaderActor, actor)
			before := eng.LastSeq()
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != test.status || test.status != 200 && eng.LastSeq() != before {
				t.Fatalf("%d: %s", response.StatusCode, data)
			}
			if test.status == 200 {
				var result flow.Result
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], "acme/app#") || !strings.Contains(result.Notes[0], "recorded as open") || !strings.Contains(result.Notes[0], "can still be merged") {
					t.Fatal(result)
				}
				eng.View(func(st *flow.State) {
					if sl := st.Slices[id]; sl.Status != flow.SliceDropped || sl.DroppedBy != actor {
						t.Fatal(sl)
					}
				})
			}
		})
	}
}

func TestReviewCommandRequiresPayload(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, Actor: "github", HTTP: server.Client()}
	err := client.Post(t.Context(), "/v1/github/review-command", "", api.GitHubRequest{SliceID: "I1.1"}, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadRequest || !strings.Contains(err.Error(), "missing review command") {
		t.Fatal(err)
	}
}

func TestSetOwnerAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	if err := client.Post(t.Context(), "/v1/backlog/sync", "", api.BacklogRequest{
		Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	const path = "/v1/items/I1/owner"
	for _, tt := range []struct {
		actor, body string
		status      int
	}{
		{"lee", `{"owner":"sam"}`, http.StatusForbidden},
		{"pat", `{`, http.StatusBadRequest},
		{"pat", `{"owner":"` + "\xff" + `"}`, http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(tt.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(api.HeaderActor, tt.actor)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tt.status {
			t.Fatalf("%q: got %d, want %d", tt.body, resp.StatusCode, tt.status)
		}
	}
	var result flow.Result
	if err := client.Post(t.Context(), path, "", api.ItemOwnerRequest{Owner: "sam"}, &result); err != nil ||
		len(result.Events) != 1 || result.Events[0].Type != flow.EvItemOwnerChanged {
		t.Fatal(result, err)
	}
}

func TestIntakeOwnerRefusalAPI(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.IntakeActors = []string{"pat"}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}
	if _, err := eng.IntakeBacklog(t.Context(), "pat", "", "default", items); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/backlog/intake", strings.NewReader(`{"workstream":"default","items":[{"ref":"ACME-1","title":"Export","owner":"lee"}]}`))
	req.Header.Set(api.HeaderActor, "lee")
	res := httptest.NewRecorder()
	api.Handler(eng).ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "only the instance's intake or an operator can change owners; kept pat") {
		t.Fatal(res.Code, res.Body.String())
	}
	eng.View(func(s *flow.State) {
		if item := s.ItemView("I1"); item.Owner != "pat" || item.SourceOwner != "pat" {
			t.Fatal(item)
		}
	})
}

func TestReleaseAPI(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := api.NewService()
	s.Ready(eng, storage)
	requestWithID := func(method, path, actor, token, body, requestID string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if actor != "" {
			req.Header.Set(api.HeaderActor, actor)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if requestID != "" {
			req.Header.Set(api.HeaderRequestID, requestID)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		return rec
	}
	request := func(method, path, actor, token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return requestWithID(method, path, actor, token, body, "", status)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		return request(http.MethodPost, path, "releaser", "", body, http.StatusOK)
	}
	const item = "/v1/items/I1"
	post("/v1/backlog/sync", `{"items":[{"ref":"ACME-1","title":"Export","owner":"pat","predicted_tier":2}]}`)
	request(http.MethodPost, "/v1/workstreams/default/release", "operator", "", `{"claim_tiers":"all"}`, http.StatusOK)
	post("/v1/plan/start", `{"item_id":"I1"}`)
	post(item+"/plan/propose", `{"slices":[{"title":"Export","repo":"acme/app"}]}`)
	request(http.MethodPost, item+"/plan/approve", "pat", "", `{}`, http.StatusOK)
	var executeClaim flow.Result
	claimResponse := post("/v1/claims", `{"runner_id":"builder"}`)
	if err := json.Unmarshal(claimResponse.Body.Bytes(), &executeClaim); err != nil || executeClaim.RunToken == "" {
		t.Fatal(claimResponse.Body.String(), err)
	}
	for _, body := range []string{`{"auto_tiers":[1]}`, `{"approvers":["team"]}`, `{"auto_merge_delay":"1s"}`} {
		request(http.MethodPost, "/v1/workstreams/default/merge", "", executeClaim.RunToken, body, http.StatusForbidden)
	}
	refused := request(http.MethodPost, "/v1/workstreams/default/release", "", executeClaim.RunToken, `{"claim_tiers":"none"}`, http.StatusForbidden)
	var denial flow.Error
	if err := json.Unmarshal(refused.Body.Bytes(), &denial); err != nil || denial.Code != flow.CodeForbidden {
		t.Fatal(refused.Body.String(), err)
	}
	request(http.MethodPost, "/v1/workstreams/default/inherit", "", executeClaim.RunToken, `{"fields":["release.claim_tiers"]}`, http.StatusForbidden)
	request(http.MethodPost, "/v1/slices/I1.1/merge-hold/release", "", executeClaim.RunToken, ``, http.StatusForbidden)
	post("/v1/runs/R1/submit", `{"branch":"feature"}`)
	post("/v1/github/pr-opened", `{"slice_id":"I1.1","repo":"acme/app","number":42,"head_sha":"abc"}`)
	request(http.MethodPost, "/v1/github/merged", "github", "", `{"slice_id":"I1.1","by":"pat","merged_at":"invalid"}`, 400)
	post("/v1/github/merged", `{"slice_id":"I1.1","by":"pat","merge_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","merged_at":"2026-12-01T01:02:03Z"}`)
	const claims = "/v1/release/claims"
	const claimBody = `{"runner_id":"release"}`
	claimRelease := func() flow.Result {
		t.Helper()
		rec := requestWithID(http.MethodPost, claims, "releaser", "", claimBody, "release-claim", http.StatusOK)
		var result flow.Result
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		claim, ok := flow.ReleaseClaimFrom(result)
		if !ok || claim.RunID != "R2" || result.RunToken == "" {
			t.Fatal("expected release claim R2 with a token")
		}
		return result
	}
	initial := claimRelease()
	seq := eng.LastSeq()
	result := claimRelease()
	events := eng.EventsAfter(seq, 0)
	if initial.Duplicate || !result.Duplicate || result.RunToken == initial.RunToken ||
		len(events) != 1 || events[0].Type != flow.EvRunTokenIssued {
		t.Fatal("replaying the release claim should only rotate its token")
	}
	request(http.MethodGet, "/v1/runs/R2/brief", "", initial.RunToken, "", 401)
	request(http.MethodPost, claims, "", result.RunToken, claimBody, 403)
	request(http.MethodGet, item+"/release-history", "", result.RunToken, "", 403)
	request(http.MethodGet, "/v1/runs/R1/brief", "", result.RunToken, "", 403)
	rec := request(http.MethodGet, "/v1/runs/R2/brief", "", result.RunToken, "", 200)
	var brief api.ReleaseBrief
	if err := json.Unmarshal(rec.Body.Bytes(), &brief); err != nil || brief.Claim.Stage != "release" || len(brief.PRs) != 1 ||
		brief.PRs[0].MergeCommit != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || brief.History.Attempts == nil || len(brief.History.Attempts) != 0 {
		t.Fatal(rec.Body.String(), err)
	}
	getBoard := func() api.Board {
		var board api.Board
		if err := json.Unmarshal(request(http.MethodGet, "/v1/board", "", "", "", 200).Body.Bytes(), &board); err != nil {
			t.Fatal(err)
		}
		return board
	}
	board := getBoard()
	if len(board.ReleaseRuns) != 1 || board.ReleaseRuns[0].ID != "R2" || len(board.Runs) != 0 || board.Items[0].ReleaseRunID != "R2" || board.Items[0].ReleaseAttempts != 1 || board.Workstreams[0].Release.ClaimTiers != "all" {
		t.Fatal(board)
	}
	const report = `{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`
	request(http.MethodPost, "/v1/runs/R1/release-report", "", result.RunToken, report, 403)
	request(http.MethodPost, "/v1/runs/R2/release-report", "", result.RunToken, "{\"outcome\":\"failed\",\"reason\":\"\xff\"}", 400)
	request(http.MethodPost, "/v1/runs/R2/release-report", "", result.RunToken, report, 200)
	request(http.MethodPost, "/v1/runs/R2/release-report", "", result.RunToken, report, 401)
	request(http.MethodGet, "/v1/runs/R2/history", "", "", "", 404)
	request(http.MethodGet, "/v1/runs/R2/plan-history", "", "", "", 404)
	var history flow.ReleaseHistory
	if err := json.Unmarshal(request(http.MethodGet, item+"/release-history", "", "", "", 200).Body.Bytes(), &history); err != nil || len(history.Attempts) != 1 || history.Attempts[0].Outcome != "released" {
		t.Fatal(history, err)
	}
	board = getBoard()
	if len(board.ReleaseRuns) != 0 || board.Items[0].ReleaseSignoff == "" || board.Items[0].LastRelease == nil || board.Items[0].LastRelease.Summary != "Deployment verified" {
		t.Fatal(board)
	}
}

func TestBoardReleaseWait(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Limits.Release = 1
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(ctx, cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Ready(eng, storage)
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	boardItem := func(id string, wantStatus flow.ItemStatus, want *flow.ReleaseWait) flow.Item {
		t.Helper()
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/board", nil))
		var board struct{ Items []json.RawMessage }
		if err := json.Unmarshal(rec.Body.Bytes(), &board); rec.Code != http.StatusOK || err != nil {
			t.Fatal(rec.Code, rec.Body.String(), err)
		}
		for _, raw := range board.Items {
			var item flow.Item
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatal(err)
			}
			if item.ID != id {
				continue
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if item.Status != wantStatus || !reflect.DeepEqual(item.ReleaseWait, want) || (fields["release_wait"] != nil) != (want != nil) {
				t.Fatalf("item %s: want status %s and wait %+v, got %s", id, wantStatus, want, raw)
			}
			eng.View(func(state *flow.State) {
				if state.Items[id].ReleaseWait != nil {
					t.Fatal("board display persisted on the item")
				}
			})
			return item
		}
		t.Fatalf("item %s missing from board", id)
		return flow.Item{}
	}
	tier := 2
	must(eng.SyncBacklog(ctx, "owner", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "owner", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Import", Owner: "owner", PredictedTier: &tier},
		{Ref: "ACME-3", Title: "Index", Owner: "owner", PredictedTier: &tier},
		{Ref: "ACME-4", Title: "Search", Owner: "owner", PredictedTier: &tier},
	}))
	approve := func(id string, number int) string {
		t.Helper()
		must(eng.StartPlan(ctx, "owner", "", "", id))
		must(eng.ProposePlan(ctx, "planner", "", id, []flow.SliceSpec{{Title: "Implement", Repo: "acme/app"}}, ""))
		must(eng.ApprovePlan(ctx, "owner", "", id, nil))
		boardItem(id, flow.ItemExecuting, nil)
		claim, ok := flow.ClaimFrom(must(eng.Claim(ctx, "builder", "", "builder", "", id+".1")))
		if !ok {
			t.Fatal("missing slice claim")
		}
		must(eng.Submit(ctx, "builder", "", claim.RunID, "feature"))
		must(eng.PROpened(ctx, "github", "", claim.SliceID, "acme/app", number, "abc"))
		must(eng.ChecksCompleted(ctx, "github", "", claim.SliceID, "abc", true))
		must(eng.ReadyForReview(ctx, "github", "", claim.SliceID))
		must(eng.PRApproved(ctx, "github", "", claim.SliceID, "abc", "owner"))
		return claim.SliceID
	}
	claimRelease := func(id string) string {
		t.Helper()
		claim, ok := flow.ReleaseClaimFrom(must(eng.ClaimRelease(ctx, "releaser", "", flow.ReleaseClaimRequest{Runner: "deploy", Item: id})))
		if !ok {
			t.Fatal("missing release claim")
		}
		return claim.RunID
	}
	boardItem("I4", flow.ItemReady, nil)
	first := approve("I1", 1)
	boardItem("I1", flow.ItemReleasing, nil)
	must(eng.PRMerged(ctx, "github", "", first, ""))
	unclaimed := &flow.ReleaseWait{Kind: "unclaimed", Text: "No release runner is dispatching for this workstream"}
	boardItem("I1", flow.ItemReleasing, unclaimed)
	subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	raise := func() string {
		var ask struct {
			FlagID string `json:"flag_id"`
		}
		result := must(eng.RaiseFlag(ctx, "builder", "", subject, flow.AskAnswer, "What should the notes say?", "owner"))
		if err := json.Unmarshal(result.Events[0].Data, &ask); err != nil || ask.FlagID == "" {
			t.Fatal(result, err)
		}
		return ask.FlagID
	}
	unrelated := raise()
	boardItem("I1", flow.ItemReleasing, unclaimed)
	must(eng.ResolveFlag(ctx, "owner", "", unrelated, "Use the summary"))
	runID := claimRelease("I1")
	running := &flow.ReleaseWait{Kind: "run", RunID: runID, Runner: "deploy", Text: "Release run " + runID + " by deploy"}
	boardItem("I1", flow.ItemReleasing, running)
	raise()
	boardItem("I1", flow.ItemReleasing, running)
	must(eng.ReportRelease(ctx, "releaser", "", runID, flow.ReleaseReport{Outcome: "released", Summary: "Deployment verified", Evidence: "https://example.com/deployments/42"}))
	var signoff string
	eng.View(func(state *flow.State) { signoff = state.Items["I1"].ReleaseSignoff })
	if signoff == "" {
		t.Fatal("missing release sign-off ask")
	}
	boardItem("I1", flow.ItemReleasing, &flow.ReleaseWait{Kind: "verify", FlagID: signoff, Owner: "owner", Text: "Verify ask " + signoff + " waiting on owner"})
	must(eng.ResolveFlag(ctx, "owner", "", signoff, flow.SignoffAnswer))
	boardItem("I1", flow.ItemDone, nil)

	second := approve("I2", 2)
	must(eng.PRMerged(ctx, "github", "", second, ""))
	must(eng.ReportRelease(ctx, "releaser", "", claimRelease("I2"), flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}))
	failed := boardItem("I2", flow.ItemReleasing, unclaimed)
	if failed.ReleaseFailure == "" || failed.LastRelease == nil || failed.LastRelease.Reason != "Health check failed" {
		t.Fatal(failed)
	}
	must(eng.ResolveFlag(ctx, "owner", "", failed.ReleaseFailure, "Retry"))
	third := approve("I3", 3)
	boardItem("I3", flow.ItemAwaitingRelease, nil)
	retry := claimRelease("I2")
	must(eng.SetReleaseSettings(ctx, "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new("none")}))
	boardItem("I3", flow.ItemAwaitingRelease, nil)
	boardItem("I2", flow.ItemReleasing, &flow.ReleaseWait{Kind: "run", RunID: retry, Runner: "deploy", Text: "Release run " + retry + " by deploy"})
	must(eng.ReportRelease(ctx, "releaser", "", retry, flow.ReleaseReport{Outcome: "released", Summary: "Deployment verified", Evidence: "https://example.com/deployments/43"}))
	var retrySignoff string
	eng.View(func(state *flow.State) { retrySignoff = state.Items["I2"].ReleaseSignoff })
	boardItem("I2", flow.ItemReleasing, &flow.ReleaseWait{Kind: "verify", FlagID: retrySignoff, Owner: "owner", Text: "Verify ask " + retrySignoff + " waiting on owner"})
	boardItem("I3", flow.ItemAwaitingRelease, nil)
	must(eng.ResolveFlag(ctx, "owner", "", retrySignoff, flow.SignoffAnswer))
	boardItem("I2", flow.ItemDone, nil)
	boardItem("I3", flow.ItemReleasing, nil)
	must(eng.PRMerged(ctx, "github", "", third, ""))
	boardItem("I3", flow.ItemReleasing, unclaimed)
}

func TestPlanGateAPI(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Ready(eng, storage)
	server := httptest.NewServer(svc)
	t.Cleanup(server.Close)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	post := func(path string, body, result any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, result); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/workstreams", map[string]string{"name": "example"}, nil)
	gate := flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}
	post("/v1/workstreams/example/plan-gate", gate, nil)
	tier := 1
	post("/v1/backlog/sync", api.BacklogRequest{Workstream: "example", Items: []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Import", Owner: "pat", PredictedTier: &tier},
	}}, nil)
	client.Actor = "planner"
	var result flow.Result
	post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, &result)
	token := result.RunToken
	if token == "" {
		t.Fatal("planning claim returned no token")
	}
	client.Token = func(context.Context) (string, error) { return token, nil }
	post("/v1/runs/R1/propose", api.RunProposeRequest{Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, nil)
	client.Token = nil
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || board.Workstreams[1].PlanGate != gate || board.Items[0].AutoApproval == nil {
		t.Fatal(board, err)
	}
	const sendBack = "/v1/items/I1/plan/send-back"
	request := api.SendBackRequest{Reason: "Split the export"}
	var status *api.StatusError
	if err := client.Post(t.Context(), sendBack, "", request, nil); !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatal(err)
	}
	client.Actor = "pat"
	post(sendBack, request, &result)
	if len(result.Events) != 2 || result.Events[1].Type != flow.EvPlanSentBack {
		t.Fatal(result)
	}
	post("/v1/workstreams/example/plan-gate", flow.PlanGate{Approval: "never"}, nil)
	client.Actor = "planner"
	post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I2"}, nil)
	proposal := api.RunProposeRequest{Slices: []flow.SliceSpec{{Title: "Import", Repo: "acme/app"}}}
	client.Actor = "other"
	if err := client.Post(t.Context(), "/v1/runs/R2/propose", "", proposal, nil); !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatal(err)
	}
	client.Actor = "planner"
	post("/v1/runs/R2/propose", proposal, nil)
	board = api.Board{}
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if item := board.Items[1]; item.ID != "I2" || item.AutoApproval != nil || item.Status != flow.ItemPlanning ||
		len(board.Flags) != 1 || board.Flags[0].Subject.ID != "I2" || board.Flags[0].Ask != flow.AskApprove {
		t.Fatal(item, board.Flags)
	}
	const sendBackI2 = "/v1/items/I2/plan/send-back"
	request = api.SendBackRequest{Reason: "Split the import"}
	client.Actor = "other"
	if err := client.Post(t.Context(), sendBackI2, "", request, nil); !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatal(err)
	}
	client.Actor = "pat"
	post(sendBackI2, request, &result)
	if len(result.Events) != 2 || result.Events[0].Type != flow.EvFlagResolved || result.Events[1].Type != flow.EvPlanDeclined {
		t.Fatal(result.Events)
	}
	client.Actor = "planner"
	post("/v1/items/I2/plan/propose", api.ProposeRequest{Slices: proposal.Slices, Approver: "sam"}, nil)
	client.Actor = "alex"
	post("/v1/items/I2/plan/approve", api.ApproveRequest{}, nil)
	post(sendBackI2, request, &result)
	if len(result.Events) != 1 || result.Events[0].Type != flow.EvPlanSentBack {
		t.Fatal(result.Events)
	}
}

func TestRetargetedTokenlessPlanRefusesSelfApprovalAndDecline(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	post := func(path string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{
		Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}},
	})
	client.Actor = "lee"
	post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "example", ItemID: "I1"})
	post("/v1/runs/R1/propose", api.RunProposeRequest{
		Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}},
	})
	client.Actor = "pat"
	post("/v1/items/I1/owner", api.ItemOwnerRequest{Owner: "lee"})
	client.Actor = "lee"
	for _, action := range []struct {
		name   string
		body   any
		status int
		code   flow.ErrorCode
	}{
		{"send-back", api.SendBackRequest{Reason: "Split the export"}, http.StatusForbidden, flow.CodeForbidden},
		{"approve", api.ApproveRequest{}, http.StatusConflict, flow.CodeConflict},
	} {
		t.Run(action.name, func(t *testing.T) {
			err := client.Post(t.Context(), "/v1/items/I1/plan/"+action.name, "", action.body, nil)
			var status *api.StatusError
			var refusal *flow.Error
			if !errors.As(err, &status) || !errors.As(err, &refusal) {
				t.Fatalf("want HTTP %d %s, got %v", action.status, action.code, err)
			}
			if status.Code != action.status || refusal.Code != action.code {
				t.Fatalf("want HTTP %d %s, got HTTP %d %v", action.status, action.code, status.Code, refusal)
			}
		})
	}
}

func TestPlanningAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	post := func(path string, body any, result any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, result); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Plan export", Owner: "pat"}, {Ref: "ACME-2", Title: "Execute export", Owner: "pat"}}}, nil)
	client.Actor = "operator"
	post("/v1/workstreams/default/repos", api.ReposRequest{Repos: []string{"Acme/App"}}, nil)
	client.Actor = "pat"
	post("/v1/plan/start", api.PlanStartRequest{ItemID: "I2"}, nil)
	client.Actor = "planner"
	post("/v1/items/I2/plan/propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, nil)
	client.Actor = "pat"
	post("/v1/items/I2/plan/approve", api.ApproveRequest{}, nil)
	post("/v1/claims", api.ClaimRequest{RunnerID: "runner"}, nil)
	client.Actor = "planner"
	var result flow.Result
	post("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", Workstream: "default", ItemID: "I1"}, &result)
	claim, ok := flow.PlanClaimFrom(result)
	if !ok || claim.RunID != "R2" || claim.ItemID != "I1" || claim.Stage != "plan" {
		t.Fatal(claim)
	}
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Runs) != 1 || board.Runs[0].ID != "R1" || len(board.PlanRuns) != 1 || board.PlanRuns[0].ID != "R2" || board.PlanRuns[0].Stage != "plan" || board.PlanRuns[0].ItemID != "I1" || !reflect.DeepEqual(board.Workstreams[0].Repos, []string{"acme/app"}) {
		t.Fatal(board)
	}
	for _, path := range []string{"/v1/runs/R2/history", "/v1/runs/R1/plan-history"} {
		resp, body := request(t, server, http.MethodGet, path)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatal(path, resp.StatusCode, string(body))
		}
	}
	var history flow.PlanHistory
	if err := client.Get(t.Context(), "/v1/runs/R2/plan-history", &history); err != nil || history.Reason != "" || history.PreviousRun != "" || history.Asks == nil {
		t.Fatal(history, err)
	}
	err := client.Post(t.Context(), "/v1/runs/R2/propose", "", map[string]any{"item_id": "I1", "slices": []flow.SliceSpec{{Title: "Plan export", Repo: "acme/app"}}, "approver": "planner"}, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadRequest || !strings.Contains(err.Error(), "unknown field") {
		t.Fatal(err)
	}
	post("/v1/runs/R2/propose", api.RunProposeRequest{ItemID: "I1", Slices: []flow.SliceSpec{{Title: "Plan export", Repo: "acme/app"}}}, nil)
	board = api.Board{}
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.PlanRuns) != 0 || len(board.Runs) != 1 || board.Items[0].ProposalRun != "R2" || board.Items[0].Approver != "pat" {
		t.Fatal(board, err)
	}
}

func TestMergeReadyAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "github"}
	post := func(path, id string, body any) flow.Result {
		t.Helper()
		var result flow.Result
		if err := client.Post(t.Context(), path, id, body, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	post("/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}})
	post("/v1/plan/start", "", api.PlanStartRequest{ItemID: "I1"})
	client.Actor = "planner"
	post("/v1/items/I1/plan/propose", "", api.ProposeRequest{Approver: "merger", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}})
	client.Actor = "github"
	post("/v1/items/I1/plan/approve", "", api.ApproveRequest{})
	post("/v1/claims", "", api.ClaimRequest{RunnerID: "runner"})
	post("/v1/runs/R1/submit", "", api.SubmitRequest{Branch: "export"})
	req := api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "aaa", Success: true, By: "rev"}
	for _, event := range []string{"pr-opened", "checks", "ready-for-review", "approved"} {
		post("/v1/github/"+event, "", req)
	}
	first := post("/v1/github/merge-ready", "ready", req)
	again := post("/v1/github/merge-ready", "ready", req)
	if len(first.Events) != 1 || first.Events[0].Type != flow.EvFlagRaised || first.Duplicate ||
		!again.Duplicate || !reflect.DeepEqual(first.Events, again.Events) {
		t.Fatalf("readiness results = %+v, %+v", first, again)
	}
	var inbox []flow.Flag
	if err := client.Get(t.Context(), "/v1/inbox/merger", &inbox); err != nil ||
		len(inbox) != 1 || inbox[0].Ask != flow.AskMerge || inbox[0].Owner != "merger" {
		t.Fatalf("merger inbox = %+v, %v", inbox, err)
	}
}

func TestWorkstreamAIReviewSettings(t *testing.T) {
	storage := store.NewMemory()
	server := testServer(t, storage)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	checkBoard := func(wantReviewers, wantApprovers []string) {
		t.Helper()
		var board api.Board
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Workstreams) != 1 {
			t.Fatal(board.Workstreams, err)
		}
		review := board.Workstreams[0].Review
		if !reflect.DeepEqual(review.RequiredAIReviewers, wantReviewers) || !reflect.DeepEqual(review.FallbackApprovers, wantApprovers) {
			t.Fatal(review)
		}
	}
	checkBoard([]string{}, []string{})
	path := "/v1/workstreams/default/review"
	var result flow.Result
	settings := map[string][]string{"required_ai_reviewers": {" Example[bot] ", "example"}, "fallback_approvers": {"sam", "Pat", "Pat"}}
	if err := client.Post(t.Context(), path, "", settings, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	client.Actor = "operator"
	if err := client.Post(t.Context(), path, "", settings, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvWorkstreamReviewSet {
		t.Fatal(result, err)
	}
	checkBoard([]string{"example"}, []string{"Pat", "sam"})
	for field, value := range map[string]string{"required_ai_reviewers": "!bad", "fallback_approvers": " pat"} {
		err := client.Post(t.Context(), path, "", map[string][]string{field: {value}}, nil)
		var status *api.StatusError
		if !errors.As(err, &status) || status.Code != http.StatusBadRequest || flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(field, err)
		}
	}
	events, err := storage.Load(t.Context())
	if err != nil || !reflect.DeepEqual(events, result.Events) {
		t.Fatal(events, err)
	}
}

func TestWorkstreamOlderMergeSettingsAPI(t *testing.T) {
	cfg := operatedConfig()
	cfg.WorkstreamDefaults.Merge = flow.PartialMergeSettings{LandOlderFirst: new(true), HoldTimeout: new("4h0m0s")}
	engine, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(engine))
	t.Cleanup(server.Close)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	const mergePath = "/v1/workstreams/default/merge"
	post := func(path, body string, code flow.ErrorCode) {
		t.Helper()
		err := client.Post(t.Context(), path, "", json.RawMessage(body), nil)
		if (code == "" && err != nil) || (code != "" && flow.CodeOf(err) != code) {
			t.Fatal(body, err)
		}
	}
	check := func(older bool, timeout, olderSource, timeoutSource string) {
		t.Helper()
		var board api.Board
		var views []flow.WorkstreamView
		if err := client.Get(t.Context(), "/v1/workstreams", &views); err != nil || len(views) != 1 {
			t.Fatal(views, err)
		}
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil || !reflect.DeepEqual(views, board.Workstreams) {
			t.Fatal(board.Workstreams, err)
		}
		view := views[0]
		if view.Merge.LandOlderFirst != older || view.Merge.HoldTimeout != timeout || view.Merge.OnConflict != "rework" ||
			view.Sources["merge.land_older_first"] != olderSource || view.Sources["merge.hold_timeout"] != timeoutSource {
			t.Fatal(view)
		}
	}
	check(true, "4h0m0s", "defaults", "defaults")
	post(mergePath, `{"land_older_first":true,"hold_timeout":"90m"}`, "")
	post(mergePath, `{"land_older_first":false}`, "")
	before := engine.LastSeq()
	post(mergePath, `{"land_older_first":true,"hold_timeout":"0s"}`, flow.CodeInvalid)
	post(mergePath, `{"land_older_first":"on","hold_timeout":"1s"}`, flow.CodeInvalid)
	post(mergePath, `{"hold_timeout":1}`, flow.CodeInvalid)
	client.Actor = "pat"
	post(mergePath, `{"land_older_first":true}`, flow.CodeForbidden)
	client.Actor = "operator"
	if engine.LastSeq() != before {
		t.Fatal("invalid or unauthorized patch changed settings")
	}
	check(false, "1h30m0s", "workstream", "workstream")
	post("/v1/workstreams/default/inherit", `{"fields":["merge.land_older_first","merge.hold_timeout"]}`, "")
	check(true, "4h0m0s", "defaults", "defaults")
}

func TestWorkstreamInheritAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	post := func(path, id string, body, response any) error {
		return client.Post(t.Context(), path, id, body, response)
	}
	mustPost := func(path, id string, body, response any) {
		t.Helper()
		if err := post(path, id, body, response); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/v1/workstreams/default/inherit"
	const ordinary = "/v1/backlog/sync"
	mustPost("/v1/workstreams", "", api.WorkstreamCreateRequest{Name: "example"}, nil)
	mustPost("/v1/workstreams/default/review", "", map[string][]string{"trusted_bots": {"example-bot"}}, nil)
	mustPost("/v1/workstreams/default/limits", "", map[string]int{"ready": 15}, nil)
	request := api.InheritRequest{Fields: []string{"review.trusted_bots", "limits.ready", "review.trusted_bots", "limits.plan"}}
	for _, fields := range [][]string{{}, {"limits.ready", "review.command"}} {
		if err := post(path, "", api.InheritRequest{Fields: fields}, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(fields, err)
		}
	}
	client.Actor = "pat"
	if err := post(path, "", request, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	client.Actor = "operator"
	items := api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "example", Owner: "pat"}}}
	var previous, result flow.Result
	mustPost(ordinary, "ordinary", items, &previous)
	mustPost(path, "ordinary", request, &result)
	if !result.Duplicate || !reflect.DeepEqual(previous.Events, result.Events) {
		t.Fatal(previous, result)
	}
	result = flow.Result{}
	mustPost(path, "inherit", request, &result)
	if len(result.Events) != 1 || result.Events[0].Type != flow.EvWorkstreamSettingsInherited || string(result.Events[0].Data) != `{"workstream":"default","fields":["limits.ready","review.trusted_bots"]}` {
		t.Fatal(result)
	}
	if err := post(ordinary, "inherit", items, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	if err := post("/v1/workstreams/example/inherit", "inherit", request, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	mustPost(path, "", request, &result)
	if len(result.Events) != 0 {
		t.Fatal(result)
	}
	var workstreams []flow.WorkstreamView
	var board api.Board
	if err := client.Get(t.Context(), "/v1/workstreams", &workstreams); err != nil {
		t.Fatal(err)
	}
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || !reflect.DeepEqual(workstreams, board.Workstreams) {
		t.Fatal(board.Workstreams, err)
	}
	for _, view := range workstreams {
		for _, field := range flow.WorkstreamSettingFields {
			if view.Sources[field] != "built_in" {
				t.Fatal(view.Name, field, view.Sources)
			}
		}
	}
}

func TestReviewFooterUTF8(t *testing.T) {
	storage := store.NewMemory()
	server := testServer(t, storage)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	path := "/v1/workstreams/default/review"
	var seeded flow.Result
	if err := client.Post(t.Context(), path, "", map[string]string{"reply_footer": "Signed \uFFFD"}, &seeded); err != nil || len(seeded.Events) != 1 {
		t.Fatal(seeded, err)
	}
	req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(`{"changes_requested":false,"reply_footer":"x`+"\xff"+`y"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(api.HeaderActor, "operator")
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var failure flow.Error
	if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil || resp.StatusCode != http.StatusBadRequest || failure.Code != flow.CodeInvalid {
		t.Errorf("invalid footer: HTTP %d, %+v, %v", resp.StatusCode, failure, err)
	}
	events, err := storage.Load(t.Context())
	if err != nil || !reflect.DeepEqual(events, seeded.Events) {
		t.Fatalf("expected only the seed event, got %d events: %v", len(events), err)
	}
}

func TestAdoptionAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	err := client.Post(t.Context(), "/v1/github/adopt", "", map[string]any{"unknown": true}, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadRequest || !strings.Contains(err.Error(), "unknown field") {
		t.Fatal(err)
	}
	var result flow.Result
	client.Actor = "operator"
	if err := client.Post(t.Context(), "/v1/workstreams/default/adopt-label", "", api.AdoptLabelRequest{Label: "adopt"}, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvWorkstreamAdoptLabelSet {
		t.Fatal(result, err)
	}
	client.Actor = "pat"
	if err := client.Post(t.Context(), "/v1/github/adopt", "", api.AdoptRequest{Repo: "acme/app", Number: 12, HeadRepo: "acme/app", Branch: "feature-x", HeadSHA: "abc", Author: "pat", Title: "Export"}, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPRAdopted {
		t.Fatal(result, err)
	}
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil || board.Workstreams[0].AdoptLabel != "adopt" || board.Slices[0].Adopted.Number != 12 {
		t.Fatal(board, err)
	}
}

func TestPRObservationAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	ctx := t.Context()
	item := flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "pat", PRs: []string{"acme/app#12"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}}
	if err := client.Post(ctx, "/v1/backlog/sync", "", map[string]any{"items": []flow.BacklogItem{item}}, nil); err != nil {
		t.Fatal(err)
	}
	obs := flow.PRObservation{Ref: item.PRs[0], State: "MERGED", UpdatedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
	client.Actor = "operator"
	var result flow.Result
	if err := client.Post(ctx, "/v1/github/observe-prs", "", api.PRObservationRequest{ItemID: "I1", Check: 1, Observations: []flow.PRObservation{obs}}, &result); err != nil ||
		len(result.Events) != 1 || result.Events[0].Type != flow.EvItemPRsObserved {
		t.Fatal(result, err)
	}
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Items) != 1 {
		t.Fatal(board, err)
	}
	if got := board.Items[0]; got.PRCheck != 1 || !got.PRsComplete || !got.EarlierWork || len(got.PRObserved) != 1 || got.PRObserved[0] != obs {
		t.Fatal(got)
	}
}

func TestRunLookup(t *testing.T) {
	ctx := context.Background()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export reports", Owner: "pat"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.StartPlan(ctx, "pat", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "CSV export", Repo: "acme/app"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	tier := 1
	_, err = eng.ApprovePlan(ctx, "pat", "", "I1", &tier)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Claim(ctx, "laptop", "", "laptop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(eng))
	defer server.Close()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client()}
	var open flow.Run
	if err := client.Get(ctx, "/v1/runs/R1", &open); err != nil || open.ID != "R1" || open.Closed || open.SliceID != "I1.1" || open.LeaseUntil.IsZero() {
		t.Fatalf("open run %+v: %v", open, err)
	}
	if _, err := eng.ReleaseRun(ctx, "laptop", "", "R1"); err != nil {
		t.Fatal(err)
	}
	var closed flow.Run
	if err := client.Get(ctx, "/v1/runs/R1", &closed); err != nil || !closed.Closed || closed.ClosedReason != flow.CloseReleased || !closed.LeaseUntil.Equal(open.LeaseUntil) {
		t.Fatalf("closed run %+v: %v", closed, err)
	}
	resp, body := request(t, server, http.MethodGet, "/v1/runs/R9")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), `"code":"not_found"`) {
		t.Fatalf("unknown run returned %d: %s", resp.StatusCode, body)
	}
}

func TestClientStatusError(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, message string
		code          flow.ErrorCode
	}{
		{503, "unavailable", "unavailable", ""},
		{500, `{"code":"internal","message":"unavailable"}`, "internal: unavailable", "internal"},
		{409, `{"code":"conflict","message":"run is closed"}`, "conflict: run is closed", flow.CodeConflict},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, HTTP: server.Client()}
			err := client.Post(context.Background(), "/v1/runs/R1/submit", "", nil, nil)
			var status *api.StatusError
			if !errors.As(err, &status) || status.Code != tc.status || flow.CodeOf(err) != tc.code || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("status error %v (%+v), want %d, %s", err, status, tc.status, tc.code)
			}
		})
	}
}

func TestResumedBriefOverHTTP(t *testing.T) {
	dir := t.TempDir()
	storage, err := store.OpenSQLite(context.Background(), filepath.Join(dir, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	server := testServer(t, storage)
	run := func(actor string, args ...string) string {
		t.Helper()
		var output, stderr bytes.Buffer
		code := cli.RunWithHTTP(context.Background(), append([]string{"--server", server.URL, "--as", actor}, args...), &output, &stderr, server.Client())
		if code != 0 {
			t.Fatalf("%v: exit %d: %s%s", args, code, output.String(), stderr.String())
		}
		return output.String()
	}
	backlog := filepath.Join(dir, "backlog.json")
	slices := filepath.Join(dir, "slices.json")
	if err := os.WriteFile(backlog, []byte(`{"items":[{"ref":"ACME-1","title":"Export reports","owner":"pat","predicted_tier":1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slices, []byte(`[{"title":"CSV export","repo":"acme/app"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("pat", "backlog", "sync", backlog)
	run("pat", "plan", "start")
	run("planner", "plan", "propose", "I1", "--slices", slices)
	run("pat", "plan", "approve", "I1")
	run("laptop", "next", "--runner", "laptop")
	run("laptop", "ask", "--run", "R1", "--type", "answer", "--question", "CSV or JSON?")
	run("pat", "answer", "F2", "CSV")
	first := run("cloud", "--request-id", "resume", "next", "--runner", "cloud", "--json")
	var brief struct {
		History flow.SliceHistory `json:"history"`
	}
	if err := json.Unmarshal([]byte(first), &brief); err != nil {
		t.Fatal(err)
	}
	if history := brief.History; history.Reason != flow.ResumeAnswered || history.PreviousRun != "R1" || len(history.Asks) != 1 || history.Asks[0].Answer != "CSV" {
		t.Fatalf("unexpected resume brief: %s", first)
	}
	wrapped := run("cloud", "--request-id", "resume", "run", "--runner", "cloud", "--", "sh", "-c", `cat "$METRONOME_BRIEF"`)
	if wrapped != first {
		t.Fatalf("wrapped brief = %s, want %s", wrapped, first)
	}
}

func TestBoardAssets(t *testing.T) {
	server := testServer(t, store.NewMemory())
	template := string(boardFile(t, "board/index.html"))
	seenNonces := map[string]bool{}
	for _, target := range []string{"/", "/items/I1", "/"} {
		resp, body := request(t, server, http.MethodGet, target)
		csp := resp.Header.Get("Content-Security-Policy")
		match := pageNonce.FindStringSubmatch(csp)
		if match == nil || seenNonces[match[1]] {
			t.Fatalf("%s: missing or reused nonce: %s", target, csp)
		}
		nonce := match[1]
		seenNonces[nonce] = true
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
			resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			csp != strings.Replace(boardPageCSP, "style-src 'self'", "style-src 'self' 'nonce-"+nonce+"'", 1) ||
			string(body) != strings.Replace(template, "METRONOME_STYLE_NONCE", nonce, 1) {
			t.Fatalf("%s: unexpected page response: %d %v", target, resp.StatusCode, resp.Header)
		}
		page := string(body)
		for _, marker := range []string{`<div id="root">`, `src="/assets/index.js"`, `href="/assets/index.css"`,
			`<meta name="csp-nonce" content="` + nonce + `">`, `<title>Metronome</title>`, `href="/favicon.svg"`} {
			if !strings.Contains(page, marker) {
				t.Errorf("%s: missing %s", target, marker)
			}
		}
		for _, banned := range []string{"<form", "<select", "<textarea", "<style", "://", "/brand/"} {
			if strings.Contains(strings.ToLower(page), banned) {
				t.Errorf("%s: contains %s", target, banned)
			}
		}
		if regexp.MustCompile(`(?i)\son[a-z]+\s*=`).MatchString(page) || regexp.MustCompile(`(?is)<script[^>]*>\s*[^\s<]`).MatchString(page) {
			t.Errorf("%s: page contains inline script", target)
		}
	}
	seenAssets := map[string]bool{}
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}
	for _, target := range append(boardAssetPaths(t), "/favicon.svg") {
		file := "board" + target
		if target == "/favicon.svg" {
			file = "web" + target
		}
		seenAssets[target] = true
		resp, body := request(t, server, http.MethodGet, target)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != types[filepath.Ext(target)] ||
			resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			len(body) == 0 || !bytes.Equal(body, boardFile(t, file)) {
			t.Errorf("%s: unexpected asset response: %d %v", target, resp.StatusCode, resp.Header)
		}
		if target == "/assets/index.css" && (bytes.Contains(body, []byte("url(")) || bytes.Contains(body, []byte("@import"))) {
			t.Error("bundle stylesheet refers to other resources")
		}
	}
	if !seenAssets["/assets/index.js"] || !seenAssets["/assets/index.css"] {
		t.Fatal("missing required bundle assets")
	}
	for _, target := range []string{"/", "/items/I1"} {
		resp, body := request(t, server, http.MethodHead, target)
		if resp.StatusCode != 200 || len(body) != 0 {
			t.Errorf("HEAD %s: %d, %d bytes", target, resp.StatusCode, len(body))
		}
	}
	for _, target := range []string{"/board.js", "/board.css", "/ui-v2/assets/index.js", "/ui-v2/assets/index.css", "/ui-v2/other",
		"/assets/x", "/items/", "/items/I1/extra", "/brand/logo", "/brand/logo-dark", "/brand/favicon", "/brand/theme.css"} {
		if resp, _ := request(t, server, http.MethodGet, target); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", target, resp.StatusCode)
		}
	}
}

func TestBranding(t *testing.T) {
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(assets *brand.Assets) *httptest.Server {
		svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}})
		svc.Brand(assets)
		svc.Ready(eng, st)
		server := httptest.NewServer(svc)
		t.Cleanup(server.Close)
		return server
	}
	const name = `Acme <Delivery> & "Co"`
	const logo = `<svg xmlns="http://www.w3.org/2000/svg"><script>document.title = 'not allowed'</script></svg>`
	svg := &brand.Image{Type: "image/svg+xml", Data: []byte(logo)}
	dark := &brand.Image{Type: "image/svg+xml", Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)}
	icon := &brand.Image{Type: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}
	theme := []byte(":root { --accent: red; }")
	server := serve(&brand.Assets{Name: name, Logo: svg, LogoDark: dark, Favicon: icon, Theme: theme, ShowMark: true})
	for _, tt := range []struct {
		path, media string
		data        []byte
	}{
		{"/brand/logo", svg.Type, svg.Data}, {"/brand/logo-dark", dark.Type, dark.Data},
		{"/brand/favicon", icon.Type, icon.Data}, {"/brand/theme.css", "text/css; charset=utf-8", theme},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			res, body := request(t, server, method, tt.path)
			want := tt.data
			if method == http.MethodHead {
				want = nil
			}
			if res.StatusCode != 200 || !bytes.Equal(body, want) ||
				res.Header.Get("Content-Type") != tt.media || res.Header.Get("Cache-Control") != "no-cache" ||
				res.Header.Get("X-Content-Type-Options") != "nosniff" ||
				res.Header.Get("Content-Security-Policy") != "default-src 'none'; style-src 'unsafe-inline'; sandbox" {
				t.Errorf("%s %s: %d %v %q", method, tt.path, res.StatusCode, res.Header, body)
			}
		}
	}
	if res, _ := request(t, server, http.MethodGet, "/v1/board"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("branding must not open board data: %d", res.StatusCode)
	}
	defaultPage, _ := request(t, serve(nil), http.MethodGet, "/")
	maskNonce := func(headers http.Header) string {
		return pageNonce.ReplaceAllString(headers.Get("Content-Security-Policy"), "'nonce-X'")
	}
	for _, target := range []string{"/", "/items/I1"} {
		res, body := request(t, server, http.MethodGet, target)
		if res.StatusCode != 200 || maskNonce(res.Header) != maskNonce(defaultPage.Header) {
			t.Fatalf("%s: board response changed: %d %v", target, res.StatusCode, res.Header)
		}
		rendered, escaped := string(body), html.EscapeString(name)
		for _, want := range []string{
			"<title>" + escaped + "</title>", `content="` + escaped + `"`, escaped + `</a>`,
			`href="/brand/favicon" type="image/png"`, `<picture><source srcset="/brand/logo-dark"`,
			`<img class="brand-logo" src="/brand/logo"`, `Powered by <svg class="mark"`,
		} {
			if !strings.Contains(rendered, want) || strings.Contains(rendered, name) {
				t.Errorf("page lacks %q or contains the unescaped name", want)
			}
		}
		base, custom := strings.Index(rendered, `href="/assets/index.css"`), strings.Index(rendered, `href="/brand/theme.css"`)
		if base < 0 || custom <= base {
			t.Error("theme must load after the built-in stylesheet")
		}
	}
	for _, tt := range []struct {
		logo               *brand.Image
		showMark, wantMark bool
	}{{nil, true, true}, {nil, false, false}, {svg, false, false}} {
		variant := serve(&brand.Assets{Name: "Acme", Logo: tt.logo, ShowMark: tt.showMark})
		_, body := request(t, variant, http.MethodGet, "/")
		page := string(body)
		if strings.Contains(page, `class="mark"`) != tt.wantMark || strings.Contains(page, "Powered by ") ||
			strings.Contains(page, "<source") || strings.Contains(page, `src="/brand/logo"`) != (tt.logo != nil) ||
			!strings.Contains(page, `href="/favicon.svg"`) || !strings.Contains(page, "<title>Acme</title>") {
			t.Errorf("unexpected fallback with logo=%t, show_mark=%t", tt.logo != nil, tt.showMark)
		}
		if res, _ := request(t, variant, http.MethodGet, "/brand/logo-dark"); res.StatusCode != http.StatusNotFound {
			t.Errorf("unconfigured dark logo: %d", res.StatusCode)
		}
	}
}

func TestThemeContract(t *testing.T) {
	light, dark := boardThemeDefaults(t, "../../ui/src/theme-defaults.css")
	docs := string(boardFile(t, "../../docs/theming.md"))
	_, table, _ := strings.Cut(docs, "| Group | Supported custom properties |")
	table, _, _ = strings.Cut(table, "\n\n")
	if properties := regexp.MustCompile("`--[a-z0-9-]+`").FindAllString(table, -1); len(properties) != 24 {
		t.Fatalf("theme table lists %d properties, want 24", len(properties))
	}
	colors := strings.Fields("--bg --surface --surface-2 --text --muted --border --focus --ok --ok-bg --warn --warn-bg --danger --danger-bg --accent --accent-text --brand-ink --brand-pendulum")
	other := strings.Fields("--info --info-bg --radius-s --radius-m --radius-l --font --brand-logo-height")
	for _, property := range append(colors, other...) {
		if light[property] == "" || !strings.Contains(table, "`"+property+"`") {
			t.Errorf("theme property %s must have a default and be documented", property)
		}
	}
	for _, property := range colors {
		if dark[property] == "" {
			t.Errorf("theme property %s must have a dark default", property)
		}
	}
}

func TestBoardRoutesDoNotShadowAPI(t *testing.T) {
	server := testServer(t, store.NewMemory())
	for _, route := range []struct {
		method, path string
		status       int
		json         bool
	}{
		{"GET", "/nope", 404, false},
		{"GET", "/v1/nope", 404, false},
		{"POST", "/", 405, false},
		{"GET", "/v1/board", 200, true},
		{"GET", "/v1/inbox/pat", 200, true},
		{"GET", "/v1/events", 200, true},
		{"POST", "/v1/tick", 200, true},
		{"POST", "/v1/backlog/sync", 400, true},
		{"POST", "/v1/plan/start", 400, true},
		{"POST", "/v1/items/I1/plan/propose", 400, true},
		{"POST", "/v1/items/I1/plan/approve", 400, true},
		{"POST", "/v1/items/I1/plan/drop", 400, true},
		{"POST", "/v1/items/I1/release-done", 400, true},
		{"POST", "/v1/items/I1/release-fix", 400, true},
		{"POST", "/v1/flags", 400, true},
		{"POST", "/v1/flags/F1/resolve", 400, true},
		{"POST", "/v1/claims", 400, true},
		{"POST", "/v1/runs/R1/heartbeat", 400, true},
		{"POST", "/v1/runs/R1/flag", 400, true},
		{"POST", "/v1/runs/R1/submit", 400, true},
		{"POST", "/v1/runs/R1/release", 400, true},
		{"POST", "/v1/github/pr-opened", 400, true},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			resp, body := request(t, server, route.method, route.path)
			if resp.StatusCode != route.status || (route.json && resp.Header.Get("Content-Type") != "application/json") {
				t.Fatalf("got %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
			}
			if route.status == 400 {
				var failure flow.Error
				if err := json.Unmarshal(body, &failure); err != nil || failure.Code != flow.CodeInvalid {
					t.Fatalf("expected invalid error, got %s", body)
				}
			}
		})
	}
}

func TestBoardLoopHealth(t *testing.T) {
	ctx := t.Context()
	st := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"example", "team"} {
		if _, err := eng.CreateWorkstream(ctx, "pat", "", name, flow.PartialLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 11, 30, 9, 14, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	health := supervise.NewHealth(clock, nil)
	intake := supervise.Loop{Name: "intake example", Kind: "intake", Workstream: "example", Every: time.Minute}
	token := "ghs_" + strings.Repeat("x", 24)
	intake.Round = func(context.Context) error { return errors.New("failed " + token) }
	health.Register([]supervise.Loop{intake,
		{Name: "publish team/board", Kind: "publish", Workstream: "team", Target: "board"},
		{Name: "github poll", Kind: "github_poll"},
	})
	supervise.Run(ctx, []supervise.Loop{intake}, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(health)
	svc.Ready(eng, st)
	read := func(h http.Handler, query string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/board"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("board: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	for _, tt := range []struct {
		query string
		names []string
	}{
		{"", []string{"intake example", "publish team/board", "github poll"}},
		{"?workstream=example&label=slow", []string{"intake example", "github poll"}},
	} {
		raw := read(svc, tt.query)
		var board api.Board
		if err := json.Unmarshal([]byte(raw), &board); err != nil {
			t.Fatal(err)
		}
		if board.LoopsSince == nil || *board.LoopsSince != now || len(board.Loops) != len(tt.names) ||
			strings.Contains(raw, token) || board.Loops[0].LastError != "failed [redacted]" ||
			strings.Contains(raw, "last_success_at") || strings.Contains(raw, "stopped_at") {
			t.Fatal(raw)
		}
		for i, name := range tt.names {
			if board.Loops[i].Name != name {
				t.Fatal(board.Loops)
			}
		}
	}
	if raw := read(api.Handler(eng), ""); !strings.Contains(raw, `"loops":[]`) || strings.Contains(raw, "loops_since") {
		t.Fatal(raw)
	}
}

func TestBoardData(t *testing.T) {
	dir := t.TempDir()
	storage, err := store.OpenSQLite(context.Background(), filepath.Join(dir, "board.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	server := testServer(t, storage)
	run := func(actor string, args ...string) {
		t.Helper()
		var output bytes.Buffer
		code := cli.RunWithHTTP(context.Background(), append([]string{"--server", server.URL, "--as", actor}, args...), &output, &output, server.Client())
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, output.String())
		}
	}
	backlog := filepath.Join(dir, "backlog.json")
	slices := filepath.Join(dir, "slices.json")
	if err := os.WriteFile(backlog, []byte(`{"items":[{"ref":"ACME-1","title":"Export reports","owner":"pat","predicted_tier":1,"labels":[" Slow ","business"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slices, []byte(`[{"title":"CSV export","repo":"acme/app","criteria":["exports CSV"],"approvers":["rev"]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("pat", "backlog", "sync", backlog)
	run("pat", "plan", "start")
	run("planner", "plan", "propose", "I1", "--slices", slices)
	run("pat", "plan", "approve", "I1")
	run("laptop", "next", "--runner", "laptop")
	run("pat", "ask", "--item", "I1", "--type", "answer", "--question", "CSV or JSON?")
	run("pat", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "abcdef0")

	page, _ := request(t, server, http.MethodGet, "/")
	if page.StatusCode != 200 || page.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("populated board page: %d %v", page.StatusCode, page.Header)
	}
	resp, body := request(t, server, http.MethodGet, "/v1/board")
	if _, err := http.ParseTime(resp.Header.Get("Date")); err != nil {
		t.Fatalf("board response lacks server time: %v", err)
	}
	var board api.Board
	if err := json.Unmarshal(body, &board); err != nil || resp.StatusCode != 200 {
		t.Fatalf("board: %d %s: %v", resp.StatusCode, body, err)
	}
	if len(board.Items) != 1 || board.Items[0].Title != "Export reports" || len(board.Slices) != 1 || board.Slices[0].PR == nil || board.Slices[0].PR.Number != 7 || board.Slices[0].PR.Repo != "acme/app" {
		t.Fatalf("unexpected items or slices: %s", body)
	}
	if len(board.Runs) != 1 || board.Runs[0].RunnerID != "laptop" || !board.Runs[0].LeaseUntil.After(time.Now()) || len(board.Flags) != 1 || board.Flags[0].Owner != "pat" || board.Flags[0].Question != "CSV or JSON?" {
		t.Fatalf("unexpected runs or flags: %s", body)
	}
	if board.Limits != flow.DefaultConfig().Limits || board.Usage.Execute != 1 || board.Usage.Review != 1 || board.Usage.PerApprover == nil {
		t.Fatalf("unexpected limits or usage: %s", body)
	}
	if board.LeaseSeconds != int64(flow.DefaultConfig().Lease/time.Second) {
		t.Fatalf("unexpected lease seconds: %d", board.LeaseSeconds)
	}
	if !reflect.DeepEqual(board.Items[0].Labels, []string{"business", "slow"}) {
		t.Fatal(board.Items[0].Labels)
	}
	for _, query := range []string{"label=slow", "label=SLOW", "label=slow&workstream=default"} {
		resp, body := request(t, server, http.MethodGet, "/v1/board?"+query)
		var filtered api.Board
		if err := json.Unmarshal(body, &filtered); err != nil || resp.StatusCode != 200 || !reflect.DeepEqual(board, filtered) {
			t.Fatalf("%s: %d %s: %v", query, resp.StatusCode, body, err)
		}
	}
	resp, body = request(t, server, http.MethodGet, "/v1/board?label=missing")
	var filtered api.Board
	if err := json.Unmarshal(body, &filtered); err != nil || resp.StatusCode != 200 ||
		!reflect.DeepEqual(filtered.Items, []flow.Item{}) || !reflect.DeepEqual(filtered.Slices, []flow.Slice{}) ||
		!reflect.DeepEqual(filtered.Runs, []flow.Run{}) || !reflect.DeepEqual(filtered.Flags, []flow.Flag{}) ||
		!reflect.DeepEqual(board.Usage, filtered.Usage) || !reflect.DeepEqual(board.Workstreams, filtered.Workstreams) || board.Limits != filtered.Limits || board.LeaseSeconds != filtered.LeaseSeconds {
		t.Fatalf("nonmatching label: %d %s: %v", resp.StatusCode, body, err)
	}
	for _, query := range []string{"label=a,b", "label="} {
		resp, body := request(t, server, http.MethodGet, "/v1/board?"+query)
		if resp.StatusCode != 400 || !strings.Contains(string(body), `"code":"invalid"`) {
			t.Fatalf("invalid label: %d %s", resp.StatusCode, body)
		}
	}
	run("pat", "workstream", "create", "example", "--execute", "2")
	if err := os.WriteFile(backlog, []byte(`{"items":[{"ref":"ACME-2","title":"Import reports","owner":"pat"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("pat", "backlog", "sync", "--workstream", "example", backlog)
	resp, body = request(t, server, http.MethodGet, "/v1/board")
	var grouped api.Board
	if err := json.Unmarshal(body, &grouped); err != nil || resp.StatusCode != 200 || len(grouped.Workstreams) != 2 || len(grouped.Items) != 2 {
		t.Fatalf("grouped board: %d %s: %v", resp.StatusCode, body, err)
	}
	defaultView, exampleView := grouped.Workstreams[0], grouped.Workstreams[1]
	if defaultView.Name != "default" || defaultView.Limits.Execute != 5 || defaultView.Usage.Execute != 1 || exampleView.Name != "example" || exampleView.Limits.Execute != 2 || exampleView.Usage.Execute != 0 || exampleView.Usage.Ready != 1 {
		t.Fatalf("unexpected workstreams: %+v", grouped.Workstreams)
	}
	items, sliceStreams := map[string]string{}, map[string]string{}
	for _, item := range grouped.Items {
		items[item.ID] = item.Workstream
	}
	for _, slice := range grouped.Slices {
		sliceStreams[slice.ID] = slice.Workstream
		if slice.Workstream == "" || items[slice.ItemID] != slice.Workstream {
			t.Fatalf("slice without matching item workstream: %+v", slice)
		}
	}
	for _, activeRun := range grouped.Runs {
		if sliceStreams[activeRun.SliceID] == "" {
			t.Fatalf("run without slice workstream: %+v", activeRun)
		}
	}
	for _, flag := range grouped.Flags {
		if flag.Subject.Kind == flow.SubjectItem && items[flag.Subject.ID] == "" || flag.Subject.Kind == flow.SubjectSlice && sliceStreams[flag.Subject.ID] == "" {
			t.Fatalf("flag without subject workstream: %+v", flag)
		}
	}
	resp, body = request(t, server, http.MethodGet, "/v1/board?workstream=example")
	var example api.Board
	if err := json.Unmarshal(body, &example); err != nil || resp.StatusCode != 200 || example.LeaseSeconds != board.LeaseSeconds || !reflect.DeepEqual(example.Workstreams, []flow.WorkstreamView{exampleView}) || len(example.Items) != 1 || example.Items[0].Workstream != "example" || len(example.Runs) != 0 || len(example.Flags) != 0 {
		t.Fatalf("scoped board: %d %s: %v", resp.StatusCode, body, err)
	}
	readEvents := func(path string) []flow.Event {
		t.Helper()
		resp, body := request(t, server, http.MethodGet, path)
		var events []flow.Event
		if err := json.Unmarshal(body, &events); err != nil || resp.StatusCode != 200 || events == nil {
			t.Fatalf("events: %d %s: %v", resp.StatusCode, body, err)
		}
		return events
	}
	first := readEvents("/v1/events?after=0&limit=2")
	all := readEvents("/v1/events?after=0")
	if len(first) != 2 || len(all) <= 2 || first[0].Seq != all[0].Seq || first[1].Seq != all[1].Seq {
		t.Fatalf("unexpected event pages: %v / %v", first, all)
	}
	for index := 1; index < len(all); index++ {
		if all[index].Seq <= all[index-1].Seq {
			t.Fatal("events out of order")
		}
	}
	if remaining := readEvents("/v1/events?after=" + strconv.FormatInt(all[len(all)-1].Seq, 10)); len(remaining) != 0 {
		t.Fatalf("expected empty tail, got %v", remaining)
	}
	t.Logf("page: %d %s; execute: %d/%d; review: %d/%d; open runs: %d; open asks: %d; events: %d", page.StatusCode, page.Header.Get("Content-Type"), board.Usage.Execute, board.Limits.Execute, board.Usage.Review, board.Limits.Review, len(board.Runs), len(board.Flags), len(all))
}

func TestDroppedPRMergeHTTPContract(t *testing.T) {
	for _, test := range []struct {
		name, actor string
		status      int
	}{
		{"item owner", "pat", 403}, {"outsider", "outsider", 403},
		{"request ID", "operator", 400}, {"active slice", "operator", 409}, {"PR mismatch", "operator", 409},
		{"operator", "operator", 200}, {"poller", "github", 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			eng, target := humanReviewFixture(t)
			if test.name != "active slice" {
				boardRequireResult(t)(eng.DropSlice(t.Context(), "pat", "", target.SliceID, ""))
			}
			storage := store.NewMemory()
			if _, err := storage.Append(t.Context(), eng.EventsAfter(0, 10000)); err != nil {
				t.Fatal(err)
			}
			cfg := operatedConfig()
			cfg.CriteriaSyncActor = "github"
			var err error
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			observation := flow.DroppedPRObservation{SliceID: target.SliceID, Repo: target.Repo, Number: target.Number}
			if test.name == "PR mismatch" {
				observation.Number++
			}
			body, err := json.Marshal(api.GitHubRequest{SliceID: observation.SliceID, Repo: observation.Repo, Number: observation.Number})
			if err != nil {
				t.Fatal(err)
			}
			key := flow.DroppedPRMergedID(observation)
			if test.name == "request ID" {
				key = "wrong"
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/github/dropped-pr-merged", bytes.NewReader(body))
			req.Header.Set(api.HeaderActor, test.actor)
			req.Header.Set(api.HeaderRequestID, key)
			recorder := httptest.NewRecorder()
			service := api.NewService()
			service.Ready(eng, nil)
			seq := eng.LastSeq()
			service.ServeHTTP(recorder, req)
			if recorder.Code != test.status {
				t.Fatalf("%d: %s", recorder.Code, recorder.Body.String())
			}
			if test.status != 200 && eng.LastSeq() != seq {
				t.Fatal("refusal wrote events")
			}
			if test.status == 200 {
				var result flow.Result
				if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Events) != 1 || result.Events[0].Type != flow.EvFlagRaised {
					t.Fatal(result)
				}
				eng.View(func(s *flow.State) {
					if observed := s.Slices[target.SliceID].DroppedPRMerged; observed == nil || *observed != observation {
						t.Fatal(observed)
					}
				})
			}
		})
	}
}

func TestDroppedPRMergeHTTPAuthRefusals(t *testing.T) {
	fixture := newBoardFixture(t, false)
	session := fixture.signIn("operator", "operator-sub", time.Hour)
	ok := boardRequireResult(t)
	ok(fixture.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "operator"}}))
	claimed, err := fixture.eng.ClaimPlan(t.Context(), "operator", "claim", "runner", "", "I1")
	if err != nil || claimed.RunToken == "" {
		t.Fatal(err)
	}
	seq := fixture.eng.LastSeq()
	const path = "/v1/github/dropped-pr-merged"
	fixture.request(boardRequest{method: http.MethodPost, path: path, body: `{}`}).check(t, http.StatusUnauthorized)
	marked := fixture.marked(path, session)
	marked.body = `{}`
	fixture.request(marked).check(t, http.StatusForbidden)
	fixture.request(boardRequest{method: http.MethodPost, path: path, body: `{}`, authorization: "Bearer " + claimed.RunToken}).check(t, http.StatusForbidden)
	if fixture.eng.LastSeq() != seq {
		t.Fatal("refusal wrote events")
	}
}

func submittedDropFixture(t *testing.T) *flow.Engine {
	t.Helper()
	eng, _ := boardEngine(t)
	ok, ctx := boardRequireResult(t), t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Export", Owner: "pat", PredictedTier: new(2)}}))
	ok(eng.StartPlan(ctx, "planner", "", "default", "I1"))
	ok(eng.ProposePlanWithDecisions(ctx, "planner", "", "I1",
		[]flow.SliceSpec{{Title: "Surviving work", Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "Discarded work", Repo: "acme/app"}},
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{1}}}, ""))
	var revision int64
	eng.View(func(s *flow.State) { revision = s.Items["I1"].ProposalRevision })
	ok(eng.ApprovePlanDecisions(ctx, "pat", "", "I1", nil, &revision, nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "default", "I1.2"))
	ok(eng.Submit(ctx, "runner", "", "R1", "example/topic"))
	return eng
}

func TestSliceDropHTTPSubmittedWithoutPR(t *testing.T) {
	eng := submittedDropFixture(t)
	service := api.NewService()
	service.Ready(eng, nil)
	server := httptest.NewServer(service)
	defer server.Close()
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	body := api.SliceDropRequest{Reason: "Refile", SliceDropPreconditions: flow.SliceDropPreconditions{ExpectedStatus: new(flow.SliceSubmitted), ExpectedRun: new("")}}
	var original flow.Result
	if err := client.Post(t.Context(), "/v1/slices/I1.2/drop", "drop-submitted", body, &original); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original.Notes, []string{flow.SubmittedWithoutPRWarning("I1.2", "example/topic")}) {
		t.Fatal(original)
	}
	seq := eng.LastSeq()
	var replay flow.Result
	if err := client.Post(t.Context(), "/v1/slices/I1.2/drop", "drop-submitted", body, &replay); err != nil || !replay.Duplicate || !reflect.DeepEqual(replay.Events, original.Events) || !reflect.DeepEqual(replay.Notes, original.Notes) || eng.LastSeq() != seq {
		t.Fatal(replay, err)
	}
	body.Reason = "Changed reason"
	if err := client.Post(t.Context(), "/v1/slices/I1.2/drop", "drop-submitted", body, nil); flow.CodeOf(err) != flow.CodeConflict || eng.LastSeq() != seq {
		t.Fatal(err)
	}
	eng.View(func(s *flow.State) {
		if sl := s.Slices["I1.2"]; sl.Status != flow.SliceDropped || sl.PR != nil || sl.Branch != "example/topic" {
			t.Fatal(sl)
		}
	})
}

func TestDroppedPRHTTPClaimHolds(t *testing.T) {
	for _, stage := range []string{"release", "amend"} {
		for _, item := range []string{"", "I1"} {
			t.Run(stage+"/"+item, func(t *testing.T) {
				eng := submittedDropFixture(t)
				ok, ctx := boardRequireResult(t), t.Context()
				ok(eng.PROpened(ctx, "github", "", "I1.2", "acme/app", 42, "dropped-head"))
				ok(eng.DropSlice(ctx, "pat", "", "I1.2", "Refile"))
				observation := flow.DroppedPRObservation{SliceID: "I1.2", Repo: "acme/app", Number: 42}
				ok(eng.DroppedPRMerged(ctx, "operator", flow.DroppedPRMergedID(observation), observation))
				if stage == "release" {
					ok(eng.Claim(ctx, "runner", "", "runner", "default", "I1.1"))
					ok(eng.Submit(ctx, "runner", "", "R2", "survivor"))
					ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 43, "abc"))
					ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "abc", true))
					ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
					ok(eng.PRApproved(ctx, "github", "", "I1.1", "abc", "rev"))
					ok(eng.PRMerged(ctx, "github", "", "I1.1", "rev"))
				} else {
					var revision int64
					eng.View(func(s *flow.State) { revision = s.Items["I1"].DecisionRevision })
					ok(eng.DecidePlan(ctx, "pat", "", "I1", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
				}
				var flagID string
				eng.View(func(s *flow.State) {
					for _, flag := range s.Flags {
						if flag.DroppedPR != nil && *flag.DroppedPR == observation {
							flagID = flag.ID
						}
					}
					it := s.Items["I1"]
					if stage == "release" && !it.HoldsRelease || stage == "amend" && (it.Amend == nil || it.Amend.Phase != "queued") {
						t.Fatal(it)
					}
				})
				if flagID == "" {
					t.Fatal("missing reconciliation flag")
				}
				service := api.NewService()
				service.Ready(eng, nil)
				server := httptest.NewServer(service)
				defer server.Close()
				client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
				path := "/v1/release/claims"
				var body any = api.ReleaseClaimRequest{Runner: "runner", Item: item}
				if stage == "amend" {
					path, body = "/v1/plan/claims", api.PlanClaimRequest{RunnerID: "planner", ItemID: item}
				}
				seq := eng.LastSeq()
				err := client.Post(ctx, path, "blocked-claim", body, nil)
				var status *api.StatusError
				code := flow.CodeNoWork
				if item != "" {
					code = flow.CodeConflict
				}
				if !errors.As(err, &status) || status.Code != http.StatusConflict || flow.CodeOf(err) != code || eng.LastSeq() != seq {
					t.Fatal(err)
				}
				eng.View(func(s *flow.State) {
					it, flag := s.Items["I1"], s.Flags[flagID]
					if flag.Closed || it.PlanRunID != "" || it.ReleaseRunID != "" || it.HoldsPlan {
						t.Fatal(it, flag)
					}
				})
				if err := client.Post(ctx, "/v1/flags/"+flagID+"/resolve", "resolve", api.AnswerRequest{Answer: "Reconciled"}, nil); err != nil {
					t.Fatal(err)
				}
				var result flow.Result
				if err := client.Post(ctx, path, "unblocked-claim", body, &result); err != nil {
					t.Fatal(err)
				}
				if stage == "release" {
					claim, found := flow.ReleaseClaimFrom(result)
					if !found || claim.ItemID != "I1" {
						t.Fatal(result)
					}
				} else {
					claim, found := flow.PlanClaimFrom(result)
					if !found || claim.ItemID != "I1" {
						t.Fatal(result)
					}
					eng.View(func(s *flow.State) {
						if s.Runs[claim.RunID].PlanHistory.Reason != "amend" {
							t.Fatal(s.Runs[claim.RunID])
						}
					})
				}
				eng.View(func(s *flow.State) {
					flag := s.Flags[flagID]
					if !flag.Closed || flag.Answer != "Reconciled" || flag.AnsweredBy != "pat" || s.Slices["I1.2"].DroppedPRMerged == nil || *s.Slices["I1.2"].DroppedPRMerged != observation {
						t.Fatal(flag)
					}
				})
			})
		}
	}
}
