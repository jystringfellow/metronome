package api_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestDetailsAcrossBriefs(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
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
		if err := client.Post(ctx, path, "", body, result); err != nil {
			t.Fatal(path, err)
		}
	}
	claim := func(path string, body any) {
		t.Helper()
		var result flow.Result
		post(path, body, &result)
		if result.RunToken == "" {
			t.Fatal(path, "missing run token")
		}
		client.Token = func(context.Context) (string, error) { return result.RunToken, nil }
	}
	check := func(run, want string) {
		t.Helper()
		var brief struct {
			Item struct{ Details *string }
		}
		if err := client.Get(ctx, "/v1/runs/"+run+"/brief", &brief); err != nil {
			t.Fatal(run, err)
		}
		if brief.Item.Details == nil || *brief.Item.Details != want {
			t.Fatalf("%s: expected item.details %q, got %+v", run, want, brief)
		}
	}
	const details = "Problem:\n- first\n\nProposal:\nKeep the full context."
	tier := 2
	items := []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier, Details: details},
		{Ref: "ACME-2", Title: "Import", Owner: "pat"},
	}
	post("/v1/backlog/intake", api.IntakeRequest{Workstream: "default", Items: &items}, nil)
	claim("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "planner", ItemID: "I1"})
	check("R1", details)
	post("/v1/runs/R1/propose", api.RunProposeRequest{Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, nil)
	client.Token = nil
	post("/v1/items/I1/plan/approve", json.RawMessage(`{}`), nil)
	claim("/v1/claims", api.ClaimRequest{RunnerID: "builder", SliceID: "I1.1"})
	check("R2", details)
	client.Token = nil
	post("/v1/runs/R2/submit", json.RawMessage(`{"branch":"feature"}`), nil)
	post("/v1/github/pr-opened", json.RawMessage(`{"slice_id":"I1.1","repo":"acme/app","number":42,"head_sha":"abc"}`), nil)
	post("/v1/github/merged", json.RawMessage(`{"slice_id":"I1.1","by":"pat"}`), nil)
	claim("/v1/release/claims", api.ReleaseClaimRequest{Runner: "releaser", Item: "I1"})
	check("R3", details)
	client.Token = nil
	claim("/v1/plan/claims", api.PlanClaimRequest{RunnerID: "planner", ItemID: "I2"})
	check("R4", "")
}
