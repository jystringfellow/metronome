package flow_test

import (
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
