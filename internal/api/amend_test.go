package api_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestAmendClaimAndBrief(t *testing.T) {
	owner, board := decisionAPIPlan(t, proposalDecisions)
	planner := owner
	planner.Actor = "planner"
	post := func(client api.Client, path, key string, body, into any) {
		t.Helper()
		if err := client.Post(t.Context(), path, key, body, into); err != nil {
			t.Fatal(err)
		}
	}
	const itemPath = "/v1/items/I1/plan/"
	revision := board.Items[0].ProposalRevision
	post(owner, itemPath+"approve", "approve", api.ApproveRequest{Revision: &revision}, nil)
	for _, invalid := range []api.DecideRequest{
		{Revision: &revision},
		{Revision: &revision, Decisions: []flow.DecisionOverride{{Decision: 0, Answer: "JSON"}}},
		{Revision: &revision, Decisions: []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}, {Decision: 2, Answer: "XML"}}},
	} {
		if err := owner.Post(t.Context(), itemPath+"decide", "", invalid, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(invalid, err)
		}
	}
	request := api.DecideRequest{Revision: &revision, Decisions: []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}}}
	if err := planner.Post(t.Context(), itemPath+"decide", "", request, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	post(owner, itemPath+"decide", "decide", request, nil)
	if err := owner.Post(t.Context(), itemPath+"decide", "other", request, nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal(err)
	}
	var result, replay flow.Result
	post(planner, "/v1/plan/claims", "claim", api.PlanClaimRequest{RunnerID: "laptop"}, &result)
	post(planner, "/v1/plan/claims", "claim", api.PlanClaimRequest{RunnerID: "laptop"}, &replay)
	claim, ok := flow.PlanClaimFrom(result)
	if second, found := flow.PlanClaimFrom(replay); !ok || !found || !replay.Duplicate || claim != second || claim.ItemID != "I1" {
		t.Fatal(claim, second, result, replay)
	}
	scoped := planner
	scoped.Token = func(context.Context) (string, error) { return replay.RunToken, nil }
	if err := scoped.Post(t.Context(), itemPath+"decide", "decide", request, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	var brief api.PlanningBrief
	if err := scoped.Get(t.Context(), "/v1/runs/"+claim.RunID+"/brief", &brief); err != nil {
		t.Fatal(err)
	}
	history := brief.History
	if history.Reason != "amend" || !reflect.DeepEqual(history.Affected, []int{1}) || len(history.Baseline) != 1 || history.Baseline[0].Title != "Export" ||
		history.Baseline[0].Position != 1 || history.Baseline[0].ID != "I1.1" || history.Decisions[1].Answer != "JSON" || history.Changes[0].Previous != "CSV" {
		t.Fatal(history)
	}
}
