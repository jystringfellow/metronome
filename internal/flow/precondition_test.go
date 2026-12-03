package flow_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPlanProposalRevisionReplays(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	for _, title := range []string{"First", "Second"} {
		before := h.item("I1").ProposalRevision
		result := h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: title, Repo: "acme/app"}}, ""))
		var revision int64
		for _, event := range result.Events {
			if event.Type == flow.EvPlanProposed {
				revision = event.Seq
			}
		}
		var replayed int64
		h.reload().View(func(state *flow.State) { replayed = state.Items["I1"].ProposalRevision })
		if revision <= before || replayed != revision {
			t.Fatal(before, revision, replayed)
		}
	}
}

func TestSendBackRevisionPrecondition(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		approved  bool
		eventType string
	}{
		{"decline pending plan", false, flow.EvPlanDeclined},
		{"withdraw approved plan", true, flow.EvPlanSentBack},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
			h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
			if scenario.approved {
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(2)))
			}
			revision := h.item("I1").ProposalRevision
			stale := revision + 1
			const reason = "Needs more detail"
			var decline struct {
				ItemID   string `json:"item_id"`
				Revision int64  `json:"revision"`
			}
			assertUnchanged := func(before flow.Item, seq int64) {
				t.Helper()
				if after := h.item("I1"); !reflect.DeepEqual(after, before) {
					t.Fatalf("item changed: %+v → %+v", before, after)
				}
				for _, event := range h.eng.EventsAfter(seq, 0) {
					if event.Type == scenario.eventType {
						if err := json.Unmarshal(event.Data, &decline); err != nil || decline.ItemID == "I1" {
							t.Fatal(event, err)
						}
					}
				}
			}
			before, seq := h.item("I1"), h.eng.LastSeq()
			_, err := h.eng.SendBackPlanAtRevision(ctx(), "pat", "stale", "I1", reason, &stale)
			wantCode(t, err, flow.CodeConflict)
			assertUnchanged(before, seq)

			first := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &revision))
			for _, event := range first.Events {
				if event.Type == scenario.eventType {
					if err := json.Unmarshal(event.Data, &decline); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, seq = h.item("I1"), h.eng.LastSeq()
			if decline.ItemID != "I1" || decline.Revision != revision || before.Status != flow.ItemPlanning || len(before.Proposal) != 0 || before.SendBackReason != reason {
				t.Fatal(first, before)
			}
			replay := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &revision))
			if !replay.Duplicate || !reflect.DeepEqual(first.Events, replay.Events) {
				t.Fatal(first, replay)
			}
			assertUnchanged(before, seq)
			_, err = h.eng.SendBackPlanAtRevision(ctx(), "pat", "confirmed", "I1", reason, &stale)
			wantCode(t, err, flow.CodeConflict)
			assertUnchanged(before, seq)
		})
	}
}

func TestFlagOwnerPreconditionDoesNotReplayAClosureAsAnAnswer(t *testing.T) {
	tier := 2
	h := planGateHarness(t, flow.PlanGate{Approval: "never"}, &tier)
	proposeWithToken(h, claimGatePlan(h))
	item := h.item("I1")
	if item.AutoApproval == nil || item.ProposalRevision <= 0 {
		t.Fatal(item)
	}
	closed := h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "send-back", "I1", "Needs detail", &item.ProposalRevision))
	wantEventTypes(t, closed, flow.EvFlagResolved, flow.EvPlanSentBack)
	after := h.eng.LastSeq()
	result, err := h.eng.ResolveFlagAsOwner(ctx(), "pat", "send-back", item.AutoApproval.NoticeID, "Answer", "pat")
	wantCode(t, err, flow.CodeConflict)
	if len(result.Events) != 0 || result.Duplicate {
		t.Fatal(result)
	}
	for _, event := range h.eng.EventsAfter(after, 0) {
		if event.Type == flow.EvFlagResolved {
			t.Fatal(event)
		}
	}
}
