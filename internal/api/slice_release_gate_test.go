package api_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func gateEngine(t *testing.T) (*flow.Engine, *httptest.Server) {
	t.Helper()
	eng, err := flow.NewEngine(context.Background(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	return eng, server
}

func TestReleaseSettingsRoutePartial(t *testing.T) {
	_, server := gateEngine(t)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	var result flow.Result
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]string{"claim_tiers": "all"}, &result); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]bool{"slice_gate": false}, &result); err != nil {
		t.Fatal(err)
	}
	var streams []flow.WorkstreamView
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release != (flow.ReleaseSettings{ClaimTiers: "all"}) {
		t.Fatal(streams, err)
	}
	if streams[0].Sources["release.claim_tiers"] != flow.SettingSourceWorkstream || streams[0].Sources["release.slice_gate"] != flow.SettingSourceWorkstream {
		t.Fatal(streams[0].Sources)
	}
	err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]bool{"slice_gate": true}, &result)
	if err == nil || !strings.Contains(err.Error(), "not yet implemented") {
		t.Fatal(err)
	}
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release != (flow.ReleaseSettings{ClaimTiers: "all"}) {
		t.Fatal(streams, err)
	}
}

// sliceGateStore records release.slice_gate as true by rewriting the log; the setter refuses true.
func sliceGateStore(t *testing.T) *store.Memory {
	t.Helper()
	seed := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), seed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SetReleaseSettings(t.Context(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)}); err != nil {
		t.Fatal(err)
	}
	events, err := seed.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		if events[i].Type != flow.EvWorkstreamReleaseSet {
			continue
		}
		var data map[string]json.RawMessage
		var settings map[string]any
		if err := json.Unmarshal(events[i].Data, &data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data["settings"], &settings); err != nil {
			t.Fatal(err)
		}
		settings["slice_gate"] = true
		data["settings"], _ = json.Marshal(settings)
		events[i].Data, _ = json.Marshal(data)
	}
	gated := store.NewMemory()
	if _, err := gated.Append(t.Context(), events); err != nil {
		t.Fatal(err)
	}
	return gated
}

func mergedMarkedSlice(t *testing.T) (*flow.Engine, *httptest.Server) {
	t.Helper()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), sliceGateStore(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	ctx := t.Context()
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tier := 0
	must(eng.SetMergeSettings(ctx, "operator", "", flow.DefaultWorkstream, flow.PartialMergeSettings{LandBeforeDependents: new(true)}))
	must(eng.SyncBacklog(ctx, "test", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Publish", Owner: "owner", PredictedTier: &tier}, {Ref: "ACME-2", Title: "Other", Owner: "owner"}}))
	must(eng.StartPlan(ctx, "owner", "", "", "I1"))
	must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{
		{Title: "Publish the package", Repo: "acme/app", Release: true},
		{Title: "Consume the package", Repo: "acme/app", After: []int{1}},
	}, ""))
	must(eng.ApprovePlan(ctx, "owner", "", "I1", &tier))
	result, err := eng.Claim(ctx, "builder", "", "builder", "", "I1.1")
	claim, ok := flow.ClaimFrom(result)
	if err != nil || !ok {
		t.Fatal("missing slice claim", err)
	}
	must(eng.Submit(ctx, "builder", "", claim.RunID, "feature"))
	must(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "abc"))
	must(eng.ChecksCompleted(ctx, "github", "", "I1.1", "abc", true))
	must(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	must(eng.PRApproved(ctx, "github", "", "I1.1", "abc", "owner"))
	must(eng.PRMerged(ctx, "github", "", "I1.1", ""))
	return eng, server
}

func TestBoardNamesSliceReleaseWait(t *testing.T) {
	_, server := mergedMarkedSlice(t)
	resp, body := request(t, server, "GET", "/v1/board")
	var board struct {
		Slices []flow.Slice `json:"slices"`
	}
	if err := json.Unmarshal(body, &board); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, string(body))
	}
	if len(board.Slices) != 2 {
		t.Fatal(board.Slices)
	}
	for _, sl := range board.Slices {
		switch sl.ID {
		case "I1.1":
			if !sl.Release || !sl.ReleasePending || len(sl.WaitsFor) != 0 {
				t.Fatal(sl)
			}
		case "I1.2":
			if !slices.Equal(sl.WaitsFor, []string{"release of I1.1"}) || !slices.Equal(sl.WaitsOn, []string{"I1.1"}) {
				t.Fatal(sl.WaitsFor, sl.WaitsOn)
			}
		}
	}
}

func TestSliceReleaseBrief(t *testing.T) {
	eng, server := mergedMarkedSlice(t)
	result, err := eng.ClaimRelease(t.Context(), "owner", "", flow.ReleaseClaimRequest{Runner: "deploy", Item: "I1"})
	claim, ok := flow.ReleaseClaimFrom(result)
	if err != nil || !ok || claim.SliceID != "I1.1" {
		t.Fatal(claim, err)
	}
	resp, body := request(t, server, "GET", "/v1/runs/"+claim.RunID+"/brief")
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, string(body))
	}
	if names := slices.Sorted(maps.Keys(keys)); !slices.Equal(names, []string{"claim", "history", "item", "prs", "slice"}) {
		t.Fatal(names)
	}
	var brief api.ReleaseBrief
	if err := json.Unmarshal(body, &brief); err != nil {
		t.Fatal(err)
	}
	if len(brief.PRs) != 1 || brief.PRs[0].SliceID != "I1.1" || brief.PRs[0].Number != 7 || brief.Slice == nil || brief.Slice.ID != "I1.1" || brief.Slice.Repo != "acme/app" ||
		!slices.Equal(brief.Slice.Dependents, []string{"I1.2"}) || brief.Item.ID != "I1" || brief.Claim.SliceID != "I1.1" || brief.History.Attempts == nil {
		t.Fatal(string(body))
	}
}

func TestSliceReleaseHistoryRoute(t *testing.T) {
	eng, server := mergedMarkedSlice(t)
	result, err := eng.ClaimRelease(t.Context(), "owner", "", flow.ReleaseClaimRequest{Runner: "deploy"})
	claim, ok := flow.ReleaseClaimFrom(result)
	if err != nil || !ok || claim.SliceID != "I1.1" {
		t.Fatal(claim, err)
	}
	grant, err := eng.RunGrant(result.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	report := flow.ReleaseReport{Outcome: "released", Summary: "Published", Evidence: "https://example.com/releases/1"}
	if _, err := eng.ReportRelease(flow.WithRunGrant(t.Context(), grant), "deploy", "", claim.RunID, report); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/v1/items/I1/release-history?slice=I1.1": 1, "/v1/items/I1/release-history": 0} {
		resp, body := request(t, server, "GET", path)
		var history flow.ReleaseHistory
		if err := json.Unmarshal(body, &history); err != nil || resp.StatusCode != 200 || len(history.Attempts) != want {
			t.Fatal(path, resp.StatusCode, string(body))
		}
		if want == 1 && (history.Attempts[0].RunID != claim.RunID || history.Attempts[0].Outcome != "released") {
			t.Fatal(string(body))
		}
	}
	for _, path := range []string{"/v1/items/I2/release-history?slice=I1.1", "/v1/items/I1/release-history?slice=I9.1"} {
		if resp, body := request(t, server, "GET", path); resp.StatusCode != 404 {
			t.Fatal(path, resp.StatusCode, string(body))
		}
	}
}
