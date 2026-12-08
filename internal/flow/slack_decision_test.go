package flow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSlackTierIsCheckedAgainForBothDecisions(t *testing.T) {
	for _, verb := range []string{"confirm", "decline"} {
		for _, change := range []string{"tier three", "unknown tier"} {
			t.Run(verb+"/"+change, func(t *testing.T) {
				ctx := t.Context()
				eng, err := NewEngine(ctx, DefaultConfig(), &holdTestStore{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				check := func(result Result, err error) Result {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				tier := 0
				check(eng.SyncBacklog(ctx, "pat", "", "", []BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: &tier}}))
				check(eng.RaiseFlag(ctx, "bot", "", Subject{Kind: SubjectItem, ID: "I1"}, AskAnswer, "question", "pat"))
				id := check(eng.ProposeAction(WithAuth(ctx, "https://login.example.com", "bot-id"), "bot", "", ProposalRequest{
					Kind: ProposalAnswer, FlagID: "F1", Args: json.RawMessage(`{"answer":"answer"}`),
				})).ProposalID
				view, _ := eng.SlackProposal(id)
				if !view.ButtonsEligible {
					t.Fatal("explicit zero should be eligible")
				}
				check(eng.RecordSlackDelivery(ctx, id, false, SlackReceipt{Team: "T1", Recipient: "U1", Channel: "D1", TS: "123.0001", Buttons: true, Revision: view.Revision}))
				eng.View(func(st *State) {
					if change == "tier three" {
						st.Items["I1"].ConfirmedTier = 3
					} else {
						st.Items["I1"].TierDefaulted = true
					}
				})
				pending, _ := eng.SlackProposal(id)
				if pending.Status != "pending" || pending.ButtonsEligible {
					t.Fatal(pending)
				}
				decide := eng.ConfirmAction
				if verb == "decline" {
					decide = func(ctx context.Context, actor, key, id string) (Result, error) {
						return eng.DeclineAction(ctx, actor, key, id, "")
					}
				}
				seq := eng.LastSeq()
				_, err = decide(WithSlackDecision(ctx, SlackDecision{Team: "T1", User: "U1", Channel: "D1", TS: "123.0001"}), "pat", "slack:"+id+":"+verb, id)
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != CodeForbidden || eng.LastSeq() != seq {
					t.Fatalf("unsafe Slack decision: %v", err)
				}
				check(decide(WithAuth(ctx, "https://login.example.com", "pat-id"), "pat", "board", id))
			})
		}
	}
}

func TestSlackTierProjection(t *testing.T) {
	eng, err := NewEngine(t.Context(), DefaultConfig(), &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := eng.state
	state.Items["I1"] = &Item{ID: "I1", TierDefaulted: true, Status: ItemPlanning}
	state.Slices["I1.1"] = &Slice{ItemID: "I1"}
	state.Flags["F1"] = &Flag{Subject: Subject{Kind: SubjectSlice, ID: "I1.1"}}
	item := state.Items["I1"]
	answer := &Proposal{Kind: ProposalAnswer, ItemID: "I1", FlagID: "F1"}
	plan := &Proposal{Kind: ProposalPlanApprove, ItemID: "I1", Args: json.RawMessage(`{"tier":0}`)}
	check := func(p *Proposal, tier int, known bool) {
		t.Helper()
		if got, ok := state.slackTier(p); got != tier || ok != known {
			t.Fatalf("tier=(%d,%t), want (%d,%t)", got, ok, tier, known)
		}
	}
	item.PlanConfirmedTier = true
	check(answer, 0, false)
	check(plan, 0, false)
	if err := state.Apply(Event{Type: EvPlanApproved, At: time.Now(), Data: json.RawMessage(`{"item_id":"I1","confirmed_tier":0}`)}); err != nil {
		t.Fatal(err)
	}
	check(answer, 0, true)
	check(plan, 0, true)
	plan.Args = json.RawMessage(`{"tier":3}`)
	check(plan, 3, true)
	plan.Args = json.RawMessage(`{}`)
	check(plan, 0, false)
	item.PredictedTier, item.ConfirmedTier = 2, 1
	check(answer, 2, true)
	item.ConfirmedTier = 3
	check(answer, 3, true)
	delete(state.Slices, "I1.1")
	check(answer, 0, false)
}
