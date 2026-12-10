package api_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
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

func gateMust(t *testing.T) func(flow.Result, error) flow.Result {
	return func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func TestReleaseSettingsRoutePartial(t *testing.T) {
	_, server := gateEngine(t)
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "operator"}
	var result flow.Result
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]string{"claim_tiers": "all"}, &result); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), "/v1/workstreams/default/release", "", map[string]bool{"slice_gate": true}, &result); err != nil {
		t.Fatal(err)
	}
	var streams []flow.WorkstreamView
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release != (flow.ReleaseSettings{ClaimTiers: "all", SliceGate: true}) {
		t.Fatal(streams, err)
	}
	if streams[0].Sources["release.claim_tiers"] != flow.SettingSourceWorkstream || streams[0].Sources["release.slice_gate"] != flow.SettingSourceWorkstream {
		t.Fatal(streams[0].Sources)
	}
}

func mergedMarkedSlice(t *testing.T) (*flow.Engine, *httptest.Server) {
	t.Helper()
	eng, server := gateEngine(t)
	must := gateMust(t)
	ctx := t.Context()
	tier := 0
	must(eng.SetMergeSettings(ctx, "operator", "", flow.DefaultWorkstream, flow.PartialMergeSettings{LandBeforeDependents: new(true)}))
	must(eng.SetReleaseSettings(ctx, "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(true)}))
	must(eng.SyncBacklog(ctx, "test", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Publish", Owner: "owner", PredictedTier: &tier}}))
	must(eng.StartPlan(ctx, "owner", "", "", "I1"))
	must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{
		{Title: "Publish the package", Repo: "acme/app", Release: true},
		{Title: "Consume the package", Repo: "acme/app", After: []int{1}},
	}, ""))
	must(eng.ApprovePlan(ctx, "owner", "", "I1", &tier))
	claim, ok := flow.ClaimFrom(must(eng.Claim(ctx, "builder", "", "builder", "", "I1.1")))
	if !ok {
		t.Fatal("missing slice claim")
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
			if !sl.Release || !sl.ReleasePending || sl.Released {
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
	if err != nil {
		t.Fatal(err)
	}
	claim, ok := flow.ReleaseClaimFrom(result)
	if !ok || claim.SliceID != "I1.1" {
		t.Fatal(claim, result)
	}
	resp, body := request(t, server, "GET", "/v1/runs/"+claim.RunID+"/brief")
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, string(body))
	}
	var names []string
	for key := range keys {
		names = append(names, key)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"claim", "history", "item", "prs", "slice"}) {
		t.Fatal(names)
	}
	var brief api.ReleaseBrief
	if err := json.Unmarshal(body, &brief); err != nil {
		t.Fatal(err)
	}
	if len(brief.PRs) != 1 || brief.PRs[0].SliceID != "I1.1" || brief.PRs[0].Number != 7 || brief.Slice == nil || brief.Slice.ID != "I1.1" ||
		!slices.Equal(brief.Slice.Dependents, []string{"I1.2"}) || brief.Item.ID != "I1" || brief.Claim.SliceID != "I1.1" || brief.History.Attempts == nil {
		t.Fatal(string(body))
	}
}
