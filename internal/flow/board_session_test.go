package flow_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBoardApprovedRevisionReplay(t *testing.T) {
	for _, terminal := range []string{"send-back", "drop", "park"} {
		t.Run(terminal, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			revision := h.item("I1").ProposalRevision
			h.eng = h.reload()
			if item := h.item("I1"); revision == 0 || item.ApprovedRevision != revision {
				t.Fatalf("approved revision was not derived on replay: %+v", item)
			}
			original := h.eng.LastSeq()
			result := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "repeat", "I1", nil, &revision))
			if h.eng.LastSeq() != original || len(result.Events) != 0 || len(result.Notes) != 1 {
				t.Fatalf("unexpected repeat approval: %+v", result)
			}
			h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "Needs more detail", &revision))
			switch terminal {
			case "drop":
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
			case "park":
				h.clock.advance(h.cfg.StallTimeout)
				wantEventTypes(t, h.ok(h.eng.Tick(ctx())), flow.EvItemParked)
			}
			h.eng = h.reload()
			original = h.eng.LastSeq()
			result, err := h.eng.ApprovePlanAtRevision(ctx(), "pat", "old", "I1", nil, &revision)
			wantCode(t, err, flow.CodeConflict)
			if len(result.Events) != 0 || h.eng.LastSeq() != original || h.item("I1").ApprovedRevision != 0 {
				t.Fatal("old approval survived plan withdrawal")
			}
		})
	}
}

func TestBoardRequestIdentityOnReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	signed := flow.WithSessionAuth(ctx(), "https://issuer.example.com", "person-id", "assign-laptop")
	first := h.ok(h.eng.Assign(signed, "pat", "assign", "I1", "laptop"))
	wantEventTypes(t, first, flow.EvItemAssigned)
	h.eng = h.reload()
	before := h.eng.LastSeq()
	if retry := h.ok(h.eng.Assign(signed, "pat", "assign", "I1", "laptop")); !retry.Duplicate || len(retry.Events) != 1 || *retry.Events[0].Auth != *first.Events[0].Auth {
		t.Fatalf("lost the session binding on replay: %+v", retry)
	}
	for _, test := range []struct{ actor, issuer, subject, request string }{
		{"other", "https://issuer.example.com", "person-id", "assign-laptop"},
		{"pat", "https://other.example.com", "person-id", "assign-laptop"},
		{"pat", "https://issuer.example.com", "other-id", "assign-laptop"},
		{"pat", "https://issuer.example.com", "person-id", "other-request"},
	} {
		_, err := h.eng.Assign(flow.WithSessionAuth(ctx(), test.issuer, test.subject, test.request), test.actor, "assign", "I1", "laptop")
		wantCode(t, err, flow.CodeConflict)
	}
	if h.eng.LastSeq() != before {
		t.Fatal("replays wrote events")
	}
}
