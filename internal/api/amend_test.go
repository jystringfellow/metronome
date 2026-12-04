package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestAmendApprovalRejectsOutsiderForOwnerClaimant(t *testing.T) {
	for _, mode := range []string{"no sign-in", "verified sign-in"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			engine, storage := boardEngine(t)
			auth := api.AuthOptions{}
			var issuerURL string
			if mode == "verified sign-in" {
				issuer := oidctest.New(t)
				issuerURL = issuer.URL
				auth.Authenticator = oidc.Issuers{issuerURL: {
					Keys: &oidc.KeySet{Issuer: issuerURL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
				}}
			}
			service := api.NewService(auth)
			service.Ready(engine, storage)
			server := httptest.NewServer(service)
			defer server.Close()
			client := func(actor string) api.Client {
				client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: actor}
				if issuerURL != "" {
					token := oidctest.Sign(t, "RS256", "first", map[string]any{
						"iss": issuerURL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
						"sub": actor + "-id", "preferred_username": actor,
					})
					client.Token = func(context.Context) (string, error) { return token, nil }
				}
				return client
			}
			owner, planner, outsider, approver := client("pat"), client("planner"), client("jo"), client("lee")
			var identity api.Identity
			if err := outsider.Get(ctx, "/v1/whoami", &identity); err != nil || identity.Actor != "jo" || identity.Authenticated != (issuerURL != "") {
				t.Fatal(identity, err)
			}
			post := func(client api.Client, path string, body, result any) {
				t.Helper()
				if err := client.Post(ctx, path, "", body, result); err != nil {
					t.Fatal(err)
				}
			}
			board := func() api.Board {
				t.Helper()
				var result api.Board
				if err := owner.Get(ctx, "/v1/board", &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			const planPath = "/v1/items/I1/plan/"
			post(owner, "/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}, nil)
			post(planner, "/v1/plan/start", api.PlanStartRequest{ItemID: "I1"}, nil)
			post(planner, planPath+"propose", api.ProposeRequest{
				Slices: []flow.SliceSpec{{Title: "Export CSV", Repo: "acme/app"}}, Decisions: proposalDecisions,
			}, nil)
			baseline := board().Items[0].ProposalRevision
			post(owner, planPath+"approve", api.ApproveRequest{Revision: &baseline}, nil)
			post(owner, planPath+"decide", api.DecideRequest{
				Revision: &baseline, Decisions: []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}},
			}, nil)
			var claimed flow.Result
			post(owner, "/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, &claimed)
			claim, ok := flow.PlanClaimFrom(claimed)
			if !ok {
				t.Fatal(claimed)
			}
			patch := []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}}
			post(owner, "/v1/runs/"+claim.RunID+"/propose", api.RunProposeRequest{ItemID: "I1", Slices: patch}, nil)
			before, seq := board(), engine.LastSeq()
			amend := before.Items[0].Amend
			if amend == nil || amend.Source != "claimant" || amend.Approver != "pat" || !before.Slices[0].AmendHold || before.Usage.Plan != 1 {
				t.Fatal(before)
			}
			var status *api.StatusError
			if err := outsider.Post(ctx, planPath+"approve", "", api.ApproveRequest{Revision: &amend.Revision}, nil); !errors.As(err, &status) || status.Code != http.StatusConflict {
				t.Fatalf("outsider approval: got %v, want HTTP 409", err)
			}
			if after := board(); engine.LastSeq() != seq || !reflect.DeepEqual(after, before) {
				t.Fatal("refused approval changed the board or event log")
			}
			post(owner, planPath+"propose", api.ProposeRequest{Slices: patch, Approver: "lee"}, nil)
			current := board().Items[0].Amend.Revision
			post(approver, planPath+"approve", api.ApproveRequest{Revision: &current}, nil)
			if after := board(); after.Items[0].Amend != nil || after.Slices[0].AmendHold || after.Slices[0].Title != "Export JSON" || after.Usage.Plan != 0 {
				t.Fatal(after)
			}
		})
	}
}

func TestAmendClaimAndBrief(t *testing.T) {
	sibling := flow.SliceSpec{Title: "Document", Repo: "acme/docs", Notes: "Use an example", Approvers: []string{"sam"}, Criteria: []string{"Has example"}, After: []int{1}}
	owner, board := decisionAPIPlan(t, proposalDecisions, sibling)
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
	var decided, retried flow.Result
	post(owner, itemPath+"decide", "decide", request, &decided)
	readBoard := func() api.Board {
		t.Helper()
		var snapshot api.Board
		if err := owner.Get(t.Context(), "/v1/board", &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	before := readBoard()
	post(owner, itemPath+"decide", "decide", request, &retried)
	if !retried.Duplicate || !reflect.DeepEqual(decided.Events, retried.Events) {
		t.Fatal(decided, retried)
	}
	changed := api.DecideRequest{Revision: &before.Items[0].DecisionRevision, Decisions: []flow.DecisionOverride{{Decision: 2, Answer: "XML"}}}
	for key, body := range map[string]api.DecideRequest{"stale": request, "decide": changed, "second-amend": changed} {
		if err := owner.Post(t.Context(), itemPath+"decide", key, body, nil); flow.CodeOf(err) != flow.CodeConflict {
			t.Fatal(key, err)
		}
	}
	if after := readBoard(); !reflect.DeepEqual(before, after) {
		t.Fatal("decide retry or conflict changed the board")
	}
	var result, replay flow.Result
	post(owner, "/v1/plan/claims", "claim", api.PlanClaimRequest{RunnerID: "laptop"}, &result)
	post(owner, "/v1/plan/claims", "claim", api.PlanClaimRequest{RunnerID: "laptop"}, &replay)
	claim, ok := flow.PlanClaimFrom(result)
	if second, found := flow.PlanClaimFrom(replay); !ok || !found || !replay.Duplicate || claim != second || claim.ItemID != "I1" || replay.RunToken == "" {
		t.Fatal(claim, second, result, replay)
	}
	scoped := owner
	scoped.Token = func(context.Context) (string, error) { return replay.RunToken, nil }
	before = readBoard()
	if err := scoped.Post(t.Context(), itemPath+"decide", "scoped", changed, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal(err)
	}
	if after := readBoard(); !reflect.DeepEqual(before, after) {
		t.Fatal("scoped decide changed the board")
	}
	var brief api.PlanningBrief
	if err := scoped.Get(t.Context(), "/v1/runs/"+claim.RunID+"/brief", &brief); err != nil {
		t.Fatal(err)
	}
	history := brief.History
	wantBaseline := []flow.BaselineSlice{{Position: 1, ID: "I1.1", SliceSpec: flow.SliceSpec{Title: "Export", Repo: "acme/app"}},
		{Position: 2, ID: "I1.2", SliceSpec: sibling}}
	if history.Reason != "amend" || !reflect.DeepEqual(history.Affected, []int{1}) || !reflect.DeepEqual(history.Baseline, wantBaseline) ||
		!reflect.DeepEqual(history.Decisions, before.Items[0].Decisions) ||
		!reflect.DeepEqual(history.Changes, []flow.DecisionChange{{Decision: 2, Previous: "CSV", Answer: "JSON"}}) {
		t.Fatal(history)
	}
}
