package api_test

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPlanRevisionPreconditions(t *testing.T) {
	for _, command := range []string{"approve", "send-back", "decline"} {
		t.Run(command, func(t *testing.T) {
			ctx := t.Context()
			config := flow.DefaultConfig()
			config.Operators = []string{"operator"}
			engine, err := flow.NewEngine(ctx, config, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			tier := 2
			must(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier}}))
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			var proposal flow.Result
			if command == "send-back" {
				must(engine.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "never"}))
				claim, err := engine.ClaimPlan(flow.WithAuth(ctx, "https://example.com", "planner"), "planner", "", "laptop", "", "I1")
				must(claim, err)
				plan, ok := flow.PlanClaimFrom(claim)
				if !ok {
					t.Fatal(claim)
				}
				grant, err := engine.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				proposal, err = engine.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", plan.RunID, "I1", specs)
				must(proposal, err)
			} else {
				must(engine.StartPlan(ctx, "pat", "", "", "I1"))
				proposal, err = engine.ProposePlan(ctx, "planner", "", "I1", specs, "")
				must(proposal, err)
			}
			must(engine.RaiseFlag(ctx, "pat", "foreign-command", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
			must(engine.SetPlanGate(ctx, "operator", "management-command", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 3}))
			server := httptest.NewServer(api.Handler(engine))
			t.Cleanup(server.Close)
			client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
			item := func() flow.Item {
				t.Helper()
				var board api.Board
				if err := client.Get(ctx, "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				return board.Items[0]
			}
			var revision int64
			for _, event := range proposal.Events {
				if event.Type == flow.EvPlanProposed {
					revision = event.Seq
				}
			}
			if revision <= 0 || item().ProposalRevision != revision {
				t.Fatal(revision, item())
			}
			post := func(requestID string, revision int64, result *flow.Result) error {
				if command == "approve" {
					return client.Post(ctx, "/v1/items/I1/plan/approve", requestID, api.ApproveRequest{Revision: &revision, Tier: &tier}, result)
				}
				return client.Post(ctx, "/v1/items/I1/plan/send-back", requestID, api.SendBackRequest{Revision: &revision, Reason: "More detail"}, result)
			}
			refuse := func(requestID string, revision int64) {
				t.Helper()
				before, seq := item(), engine.LastSeq()
				var ignored flow.Result
				wantPreconditionConflict(t, post(requestID, revision, &ignored))
				if after := item(); !reflect.DeepEqual(before, after) {
					t.Fatalf("item changed: %+v → %+v", before, after)
				}
				for _, event := range engine.EventsAfter(seq, 0) {
					if event.Type == flow.EvPlanApproved || event.Type == flow.EvPlanSentBack || event.Type == flow.EvPlanDeclined {
						var target struct {
							ItemID string `json:"item_id"`
						}
						if err := json.Unmarshal(event.Data, &target); err != nil || target.ItemID == "I1" {
							t.Fatal(event, err)
						}
					}
				}
			}
			refuse("stale", revision+1)
			refuse("foreign-command", revision)
			refuse("management-command", revision)
			var first, replay flow.Result
			if err := post("confirmed", revision, &first); err != nil {
				t.Fatal(err)
			}
			if command == "decline" {
				after := item()
				if after.Status != flow.ItemPlanning || len(after.Proposal) != 0 || !after.PlanSentBack || after.SendBackReason != "More detail" {
					t.Fatal(after)
				}
			}
			if err := post("confirmed", revision, &replay); err != nil {
				t.Fatal(err)
			}
			if !replay.Duplicate || len(first.Events) == 0 || !reflect.DeepEqual(first.Events, replay.Events) || item().ProposalRevision != revision {
				t.Fatal(first, replay, item())
			}
			beforeConflict := engine.LastSeq()
			refuse("confirmed", revision+1)
			if events := engine.EventsAfter(beforeConflict, 0); len(events) != 0 {
				t.Fatalf("different-revision replay appended events: %+v", events)
			}
			client.Actor = "sam"
			refuse("confirmed", revision)
		})
	}
}

func wantPreconditionConflict(t *testing.T, err error) {
	t.Helper()
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != 409 {
		t.Fatalf("want HTTP 409, got %v", err)
	}
}

func TestResolveOwnerPrecondition(t *testing.T) {
	ctx := t.Context()
	server := testServer(t, store.NewMemory())
	client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
	post := func(path, id string, body any) flow.Result {
		t.Helper()
		var result flow.Result
		if err := client.Post(ctx, path, id, body, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	post("/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}})
	post("/v1/flags", "created", api.FlagRequest{Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Ask: flow.AskAnswer, Question: "Which format?"})
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Flags) != 1 {
		t.Fatal(board.Flags, err)
	}
	flag := board.Flags[0]
	path := "/v1/flags/" + flag.ID + "/resolve"
	wantPreconditionConflict(t, client.Post(ctx, path, "", api.AnswerRequest{Answer: "CSV", Owner: "sam"}, nil))
	wantPreconditionConflict(t, client.Post(ctx, path, "created", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	post("/v1/items/I1/owner", "", api.ItemOwnerRequest{Owner: "sam"})
	wantPreconditionConflict(t, client.Post(ctx, path, "", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == flow.EvFlagResolved {
			t.Fatalf("resolved pinned flag after refusal: %s", event.Data)
		}
	}
	client.Actor = "sam"
	first := post(path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "sam"})
	replay := post(path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "sam"})
	if !replay.Duplicate || !reflect.DeepEqual(first.Events, replay.Events) {
		t.Fatal(first, replay)
	}
	wantPreconditionConflict(t, client.Post(ctx, path, "confirmed", api.AnswerRequest{Answer: "CSV", Owner: "pat"}, nil))
	post("/v1/flags", "", api.FlagRequest{Subject: flag.Subject, Ask: flow.AskAnswer, Question: "Which encoding?"})
	board = api.Board{}
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Flags) != 1 {
		t.Fatal(board.Flags, err)
	}
	post("/v1/flags/"+board.Flags[0].ID+"/resolve", "", api.AnswerRequest{Answer: "UTF-8"})
}
