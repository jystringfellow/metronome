package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

var proposalDecisions = []flow.PlanDecision{
	{Question: "Which label?", Assumed: "Export"},
	{Question: "Which format?", Assumed: "CSV", Affects: []int{1}},
}

func decisionAPIPlan(t *testing.T, decisions []flow.PlanDecision, siblings ...flow.SliceSpec) (api.Client, api.Board) {
	t.Helper()
	storage := store.NewMemory()
	engine, err := flow.NewEngine(t.Context(), operatedConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService()
	service.Ready(engine, storage)
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)
	owner := api.Client{BaseURL: server.URL, Actor: "pat", HTTP: server.Client()}
	planner := owner
	planner.Actor = "planner"
	post := func(client api.Client, path string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}
	post(owner, "/v1/backlog/intake", api.IntakeRequest{Workstream: "default", Items: &items})
	post(planner, "/v1/plan/start", api.PlanStartRequest{ItemID: "I1"})
	post(planner, "/v1/items/I1/plan/propose", api.ProposeRequest{Slices: append([]flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, siblings...), Decisions: decisions})
	var board api.Board
	if err := owner.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Items) != 1 {
		t.Fatal(board, err)
	}
	return owner, board
}

func TestApprovalAskDecisions(t *testing.T) {
	owner, board := decisionAPIPlan(t, proposalDecisions)
	if len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskApprove || !reflect.DeepEqual(board.Items[0].ProposalDecisions, proposalDecisions) {
		t.Fatal(board)
	}
	for _, decision := range proposalDecisions {
		if !strings.Contains(board.Flags[0].Question, decision.Question+"\n   Assumed: "+decision.Assumed) {
			t.Fatal(board.Flags[0].Question)
		}
	}
	request := api.ApproveRequest{Revision: &board.Items[0].ProposalRevision, Decisions: []flow.DecisionOverride{{Decision: 1, Answer: "Download"}}}
	if err := owner.Post(t.Context(), "/v1/items/I1/plan/approve", "approve", request, nil); err != nil {
		t.Fatal(err)
	}
	var approved api.Board
	if err := owner.Get(t.Context(), "/v1/board", &approved); err != nil {
		t.Fatal(err)
	}
	if got := approved.Items[0].Decisions; len(got) != 2 || got[0].Answer != "Download" || got[0].AnsweredBy != "pat" || got[1].Answer != "CSV" {
		t.Fatal(got)
	}
}

func TestApproveDecisionsBoardSession(t *testing.T) {
	fixture := newBoardFixture(t, false)
	ok, ctx := boardRequireResult(t), t.Context()
	ok(fixture.eng.AddOwner(ctx, "operator", "", "default", "pat"))
	ok(fixture.eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Export", Owner: "pat"}}))
	ok(fixture.eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(fixture.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "example/app"}}, proposalDecisions, "pat"))
	var revision int64
	fixture.eng.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
	request := fixture.marked(boardApprove, fixture.signIn("pat", "pat-sub", time.Minute))
	request.key = "approve-decisions"
	body := func(pin int64, answer string) string {
		return fmt.Sprintf(`{"proposal_revision":%d,"decisions":[{"decision":2,"answer":%q}]}`, pin, answer)
	}
	before := fixture.eng.LastSeq()
	request.body = body(revision-1, "JSON")
	fixture.request(request).check(t, http.StatusConflict)
	if fixture.eng.LastSeq() != before {
		t.Fatal("stale approval wrote events")
	}
	request.body = body(revision, "JSON")
	fixture.request(request).check(t, http.StatusOK)
	fixture.eng.View(func(state *flow.State) {
		item := state.Items["I1"]
		if len(item.Decisions) != 2 || item.Decisions[1].Answer != "JSON" || item.Decisions[1].AnsweredBy != "pat" ||
			item.Amend == nil || !state.Slices["I1.1"].AmendHold {
			t.Fatalf("signed-in override did not queue an amend: %+v", item)
		}
	})
	before = fixture.eng.LastSeq()
	replay := fixture.request(request)
	replay.check(t, http.StatusOK)
	if !boardDecode[flow.Result](t, replay).Duplicate {
		t.Fatal("exact approval retry was not a duplicate")
	}
	request.body = body(revision, "XML")
	fixture.request(request).check(t, http.StatusConflict)
	if fixture.eng.LastSeq() != before {
		t.Fatal("approval retries wrote events")
	}

	proposeAmend := func(title string) int64 {
		t.Helper()
		claim, err := fixture.eng.ClaimPlan(flow.WithAuth(ctx, fixture.issuer.URL, "planner-sub"), "planner", "", "laptop", "default", "I1")
		ok(claim, err)
		grant, err := fixture.eng.RunGrant(claim.RunToken)
		if err != nil {
			t.Fatal(err)
		}
		ok(fixture.eng.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", grant.RunID, "I1", []flow.SliceSpec{{Replaces: 1, Title: title, Repo: "example/app"}}))
		var pin int64
		fixture.eng.View(func(state *flow.State) { pin = state.Items["I1"].Amend.Revision })
		return pin
	}
	first := proposeAmend("First JSON patch")
	decline := fixture.marked(boardSendBack, request.cookies...)
	decline.key, decline.body = "decline-amend", fmt.Sprintf(`{"revision":%d,"reason":"Revise"}`, first)
	fixture.request(decline).check(t, http.StatusOK)
	current := proposeAmend("Revised JSON patch")
	before = fixture.eng.LastSeq()
	for _, stale := range []int64{revision, first} {
		request.key, request.body = fmt.Sprintf("stale-approve-%d", stale), fmt.Sprintf(`{"proposal_revision":%d}`, stale)
		fixture.request(request).check(t, http.StatusConflict)
		decline.key, decline.body = fmt.Sprintf("stale-decline-%d", stale), fmt.Sprintf(`{"revision":%d,"reason":"Revise"}`, stale)
		fixture.request(decline).check(t, http.StatusConflict)
	}
	if fixture.eng.LastSeq() != before {
		t.Fatal("stale amend actions wrote events")
	}
	request.key, request.body = "approve-amend", fmt.Sprintf(`{"proposal_revision":%d}`, current)
	fixture.request(request).check(t, http.StatusOK)
	fixture.eng.View(func(state *flow.State) {
		if item, slice := state.Items["I1"], state.Slices["I1.1"]; item.Amend != nil || item.ApprovedRevision != revision || slice.AmendHold || slice.Title != "Revised JSON patch" {
			t.Fatal(item, slice)
		}
	})
}

func TestStaleDecisions(t *testing.T) {
	owner, board := decisionAPIPlan(t, proposalDecisions)
	planner := owner
	planner.Actor = "planner"
	post := func(client api.Client, action string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), "/v1/items/I1/plan/"+action, action, body, nil); err != nil {
			t.Fatal(err)
		}
	}
	read := func(status flow.ItemStatus) flow.Item {
		t.Helper()
		var fresh api.Board
		if err := owner.Get(t.Context(), "/v1/board", &fresh); err != nil || len(fresh.Items) != 1 || fresh.Items[0].Status != status {
			t.Fatalf("want %s: %+v, %v", status, fresh.Items, err)
		}
		return fresh.Items[0]
	}
	post(owner, "approve", api.ApproveRequest{Revision: &board.Items[0].ProposalRevision})
	if item := read(flow.ItemExecuting); len(item.Decisions) != len(proposalDecisions) {
		t.Fatal(item)
	}
	post(owner, "send-back", api.SendBackRequest{Reason: "More detail"})
	if item := read(flow.ItemPlanning); len(item.Decisions) != 0 {
		t.Fatal(item)
	}
	replacement := []flow.PlanDecision{{Question: "Which delimiter?", Assumed: "Comma"}}
	post(planner, "propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, Decisions: replacement})
	if item := read(flow.ItemPlanning); len(item.Decisions) != 0 || !reflect.DeepEqual(item.ProposalDecisions, replacement) {
		t.Fatal(item)
	}
	post(owner, "drop", struct{}{})
	if item := read(flow.ItemDropped); len(item.ProposalDecisions) != 0 || len(item.Decisions) != 0 {
		t.Fatal(item)
	}
}

func TestExecutionBriefDecisions(t *testing.T) {
	for _, withDecisions := range []bool{false, true} {
		name := "empty"
		if withDecisions {
			name = "recorded"
		}
		t.Run(name, func(t *testing.T) {
			var decisions []flow.PlanDecision
			var overrides []flow.DecisionOverride
			if withDecisions {
				decisions, overrides = proposalDecisions, []flow.DecisionOverride{{Decision: 1, Answer: "Download\nrecords"}}
			}
			owner, board := decisionAPIPlan(t, decisions, flow.SliceSpec{Title: "Document", Repo: "acme/docs"})
			if err := owner.Post(t.Context(), "/v1/items/I1/plan/approve", "approve", api.ApproveRequest{Revision: &board.Items[0].ProposalRevision, Decisions: overrides}, nil); err != nil {
				t.Fatal(err)
			}
			var result flow.Result
			if err := owner.Post(t.Context(), "/v1/claims", "claim", api.ClaimRequest{RunnerID: "laptop", SliceID: "I1.1"}, &result); err != nil {
				t.Fatal(err)
			}
			claim, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatal(result)
			}
			var brief api.Brief
			if err := owner.Get(t.Context(), "/v1/runs/"+claim.RunID+"/brief", &brief); err != nil {
				t.Fatal(err)
			}
			if brief.Decisions == nil || len(brief.Decisions) != len(decisions) {
				t.Fatalf("unexpected decisions: %#v", brief.Decisions)
			}
			var text strings.Builder
			api.WriteDecisionsText(&text, brief.Decisions)
			if !withDecisions {
				data, err := json.Marshal(brief)
				if err != nil || !strings.Contains(string(data), `"decisions":[]`) || text.Len() != 0 {
					t.Fatal(string(data), text.String(), err)
				}
				return
			}
			if first := brief.Decisions[0]; first.Answer != overrides[0].Answer || first.AnsweredBy != "pat" || first.Assumed != "Export" || first.AnsweredAt.IsZero() || brief.Decisions[1].Answer != "CSV" ||
				!strings.Contains(text.String(), "answer: Download\n     records (by pat; assumed Export)") {
				t.Fatal(brief.Decisions, text.String())
			}
			post := func(path, key string, request, result any) {
				t.Helper()
				if err := owner.Post(t.Context(), path, key, request, result); err != nil {
					t.Fatal(err)
				}
			}
			post("/v1/items/I1/plan/decide", "edit", api.DecideRequest{Revision: &board.Items[0].ProposalRevision,
				Decisions: []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}}}, nil)
			post("/v1/claims", "claim-next", api.ClaimRequest{RunnerID: "other", SliceID: "I1.2"}, &result)
			next, ok := flow.ClaimFrom(result)
			if !ok || next.SliceID != "I1.2" {
				t.Fatal(result)
			}
			var oldBrief, nextBrief api.Brief
			for runID, into := range map[string]*api.Brief{claim.RunID: &oldBrief, next.RunID: &nextBrief} {
				if err := owner.Get(t.Context(), "/v1/runs/"+runID+"/brief", into); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(oldBrief.Decisions, brief.Decisions) || len(nextBrief.Decisions) != 2 || nextBrief.Decisions[1].Answer != "JSON" {
				t.Fatal(oldBrief.Decisions, nextBrief.Decisions)
			}
		})
	}
}
