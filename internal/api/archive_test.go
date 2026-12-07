package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestWorkstreamArchiveAPI(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	require := boardRequireResult(t)
	require(eng.CreateWorkstream(t.Context(), "pat", "", "old", flow.PartialLimits{}))
	require(eng.SetWorkstreamGroups(t.Context(), "pat", "", "old", []string{"team"}))
	require(eng.SyncBacklog(t.Context(), "pat", "", "old", []flow.BacklogItem{{Ref: "ref", Title: "Archived title", Owner: "pat"}}))
	server := httptest.NewServer(api.Handler(eng))
	defer server.Close()
	post := func(actor, key, action string, want int) flow.Result {
		t.Helper()
		req, _ := http.NewRequest("POST", server.URL+"/v1/workstreams/old/"+action, strings.NewReader(`{}`))
		req.Header.Set(api.HeaderActor, actor)
		req.Header.Set(api.HeaderRequestID, key)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result flow.Result
		if resp.StatusCode != want {
			t.Fatalf("%s: %d want %d", action, resp.StatusCode, want)
		}
		if want == 200 {
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	post("pat", "", "archive", 403)
	res := post("operator", "archive", "archive", 200)
	if len(res.DroppedItems) != 1 || res.DroppedItems[0] != "I1" {
		t.Fatal(res)
	}
	for _, path := range []string{"/v1/workstreams", "/v1/board", "/v1/workstreams?archived=false", "/v1/board?archived=false", "/v1/board?workstream=old", "/v1/board?group=team"} {
		resp, body := request(t, server, "GET", path)
		if resp.StatusCode != 200 || strings.Contains(string(body), `"name":"old"`) || strings.Contains(string(body), `"id":"I1"`) {
			t.Fatalf("%s: %s", path, body)
		}
	}
	for _, path := range []string{"/v1/workstreams?archived=true", "/v1/board?archived=true", "/v1/board?workstream=old&archived=true&group=team"} {
		resp, body := request(t, server, "GET", path)
		if resp.StatusCode != 200 || !strings.Contains(string(body), `"archived":true`) || !strings.Contains(string(body), `"archived_at"`) {
			t.Fatalf("%s: %s", path, body)
		}
	}
	for _, path := range []string{"/v1/board?archived=", "/v1/workstreams?archived=no", "/v1/board?archived=true&archived=false", "/v1/workstreams?archived=true&archived=true"} {
		resp, _ := request(t, server, "GET", path)
		if resp.StatusCode != 400 {
			t.Fatal(path, resp.StatusCode)
		}
	}
	resp, body := request(t, server, "GET", "/v1/events?after=0&limit=100")
	if resp.StatusCode != 200 || !strings.Contains(string(body), flow.EvWorkstreamArchived) {
		t.Fatal(string(body))
	}
	post("pat", "", "unarchive", 403)
	post("operator", "", "archive", 409)
	post("operator", "unarchive", "unarchive", 200)
	post("operator", "", "unarchive", 409)
	duplicate := post("operator", "archive", "archive", 200)
	if !duplicate.Duplicate || len(duplicate.DroppedItems) != 1 {
		t.Fatal(duplicate)
	}
	resp, body = request(t, server, "GET", "/v1/board")
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"name":"old"`) || strings.Contains(string(body), `"archived"`) {
		t.Fatal(string(body))
	}
}

func TestWorkstreamArchiveBoardSessionForbidden(t *testing.T) {
	f := newBoardFixture(t, false)
	require := boardRequireResult(t)
	require(f.eng.CreateWorkstream(t.Context(), "operator", "", "old", flow.PartialLimits{}))
	cookie := f.signIn("operator", "operator-id", time.Hour)
	for _, action := range []string{"archive", "unarchive"} {
		call := f.marked("/v1/workstreams/old/"+action, cookie)
		call.body = `{}`
		f.request(call).check(t, 403)
	}
}

func TestWorkstreamArchiveRunTokenForbidden(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	require := boardRequireResult(t)
	require(eng.CreateWorkstream(t.Context(), "operator", "", "old", flow.PartialLimits{}))
	require(eng.SyncBacklog(t.Context(), "operator", "", "default", []flow.BacklogItem{{Ref: "ref", Title: "work", Owner: "operator"}}))
	res, err := eng.ClaimPlan(t.Context(), "operator", "", "runner", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService()
	service.Ready(eng, storage)
	server := httptest.NewServer(service)
	defer server.Close()
	for _, action := range []string{"archive", "unarchive"} {
		req, _ := http.NewRequest("POST", server.URL+"/v1/workstreams/old/"+action, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+res.RunToken)
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatal(action, response.StatusCode)
		}
	}
}

func TestArchivedItemHistoryAPI(t *testing.T) {
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	require := boardRequireResult(t)
	require(eng.CreateWorkstream(t.Context(), "operator", "", "old", flow.PartialLimits{}))
	require(eng.SyncBacklog(t.Context(), "pat", "", "old", []flow.BacklogItem{{Ref: "ref", Title: "Historical work", Owner: "pat", PredictedTier: new(2)}}))
	require(eng.StartPlan(t.Context(), "pat", "", "old", "I1"))
	require(eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Historical slice", Repo: "acme/app"}}, "pat"))
	require(eng.ApprovePlan(t.Context(), "pat", "", "I1", new(2)))
	res, err := eng.Claim(t.Context(), "pat", "", "runner", "old", "I1.1")
	if err != nil {
		t.Fatal(err)
	}
	claim, _ := flow.ClaimFrom(res)
	require(eng.Submit(t.Context(), "pat", "", claim.RunID, "topic"))
	require(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 1, "abc"))
	require(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
	require(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
	require(eng.PRApproved(t.Context(), "github", "", "I1.1", "abc", "rev"))
	require(eng.PRMerged(t.Context(), "github", "", "I1.1", "rev"))
	releaseResult, err := eng.ClaimRelease(t.Context(), "releaser", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	if err != nil {
		t.Fatal(err)
	}
	release, _ := flow.ReleaseClaimFrom(releaseResult)
	require(eng.ReportRelease(t.Context(), "releaser", "", release.RunID, flow.ReleaseReport{Outcome: "released", Summary: "Deployment verified", Evidence: "https://example.com/deployments/1"}))
	require(eng.ReleaseDone(t.Context(), "pat", "", "I1"))
	require(eng.ArchiveWorkstream(t.Context(), "operator", "", "old"))
	paths := []string{"/v1/runs/" + release.RunID, "/v1/runs/" + claim.RunID, "/v1/runs/" + claim.RunID + "/history", "/v1/items/I1/release-history"}
	before := map[string]string{}
	snapshot := func(engine *flow.Engine) {
		server := httptest.NewServer(api.Handler(engine))
		defer server.Close()
		for _, path := range paths {
			resp, body := request(t, server, "GET", path)
			if resp.StatusCode != 200 {
				t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
			}
			if previous, ok := before[path]; ok && previous != string(body) {
				t.Fatal("history changed", path)
			}
			before[path] = string(body)
		}
	}
	snapshot(eng)
	require(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ref", Title: "New work", Owner: "sam"}}))
	eng, err = flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot(eng)
	server := httptest.NewServer(api.Handler(eng))
	defer server.Close()
	_, body := request(t, server, "GET", "/v1/board?archived=true")
	if !strings.Contains(string(body), "Historical work") || !strings.Contains(string(body), "New work") {
		t.Fatal(string(body))
	}
}
