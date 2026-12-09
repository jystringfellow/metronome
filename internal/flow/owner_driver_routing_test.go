package flow_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func checkDriverAsk(h *harness, id string, ask flow.AskType, owner string) {
	h.t.Helper()
	h.eng.View(func(state *flow.State) {
		if flag := state.Flags[id]; flag == nil || flag.Closed || flag.Ask != ask || flag.Owner != owner {
			h.t.Fatalf("ask %+v, want open %s ask to %s", flag, ask, owner)
		}
	})
}

func TestOwnerDriverRunnerAskRouting(t *testing.T) {
	for _, mode := range []string{"assigned", "self"} {
		t.Run(mode, func(t *testing.T) {
			h := driverHarness(t, true, "driver", "alice")
			h.driverIntake(driverItem())
			actor, auth := "alice", proposalAuth("alice")
			if mode == "assigned" {
				h.ok(h.eng.Assign(auth, actor, "", "I1", "runner"))
				actor, auth = "runner", ctx()
			}
			result := h.ok(h.eng.ClaimPlan(auth, actor, "", "runner", "", "I1"))
			checkDriverOwner(h, result, "alice", true)
			claim, ok := flow.PlanClaimFrom(result)
			if !ok {
				t.Fatal(result)
			}
			h.ok(h.eng.FlagRun(auth, actor, "", claim.RunID, flow.AskAnswer, "Which format?", ""))
			checkDriverAsk(h, "F1", flow.AskAnswer, "alice")
		})
	}
}

func TestOwnerDriverMovesAskAndStalesAnswer(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	h.driverIntake(driverItem())
	flag := proposalFlag(h, proposalItem, flow.AskAnswer, "")
	checkDriverAsk(h, flag, flow.AskAnswer, "acme-team")
	pending := proposeAnswer(h, "answer", flag).ProposalID
	proposalStatus(h, pending, "pending")
	result := h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1"))
	wantEventTypes(t, result, flow.EvPlanStarted, flow.EvItemOwnerChanged, flow.EvActionClosed)
	checkDriverAsk(h, flag, flow.AskAnswer, "alice")
	proposalStatus(h, pending, "stale")
}

func TestOwnerDriverOwnerPermissions(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	h.driverIntake(driverItem())
	h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1"))
	_, err := h.eng.SetOwner(proposalAuth("acme-team"), "acme-team", "", "I1", "bob")
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "bob"))
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "carol"))
	h.ok(h.eng.SetOwner(proposalAuth("alice"), "alice", "", "I1", "bob"))
	h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", "carol"))
	if owner := h.item("I1").Owner; owner != "carol" {
		t.Fatal(owner)
	}
}

func TestOwnerDriverIntakeReconciliation(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	item := driverItem()
	h.driverIntake(item)
	h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1"))
	checkDriverOwner(h, h.driverIntake(item), "alice", false)
	item.Owner, item.OwnerDefaulted = "intake", true
	checkDriverOwner(h, h.driverIntake(item), "alice", false)
	item.Owner, item.OwnerDefaulted = "acme-ops", false
	result := h.driverIntake(item)
	wantEventTypes(t, result, flow.EvItemOwnerChanged)
	if got := proposalData(t, result.Events[0]); got["source"] != true || got["driver"] != nil || got["owner"] != item.Owner || h.item("I1").Owner != item.Owner {
		t.Fatal(got)
	}
}

func TestOwnerDriverSourceTakeoverApproval(t *testing.T) {
	for _, test := range []struct {
		name, approver string
		authored       bool
	}{
		{"authored/former driver", "alice", true},
		{"authored/current owner", "acme-ops", true},
		{"run/current owner only", "acme-ops", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := driverHarness(t, true, "driver", "alice")
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "acme-ops"))
			item := driverItem()
			specs := plannedBacklogItem().Slices
			if test.authored {
				item.Slices = specs
			}
			h.driverIntake(item)
			auth := proposalAuth("alice")
			if test.authored {
				checkDriverOwner(h, h.ok(h.eng.StartPlan(auth, "alice", "", "", "I1")), "alice", true)
			} else {
				result := h.ok(h.eng.ClaimPlan(auth, "alice", "claim", "runner", "", "I1"))
				checkDriverOwner(h, result, "alice", true)
				claim, ok := flow.PlanClaimFrom(result)
				if !ok {
					t.Fatal("missing planning claim")
				}
				grant, err := h.eng.RunGrant(result.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(auth, grant), "alice", "", claim.RunID, "I1", specs))
			}
			checkDriverAsk(h, "F1", flow.AskApprove, "alice")
			item.Owner = "acme-ops"
			wantEventTypes(t, h.driverIntake(item), flow.EvItemOwnerChanged)
			h.eng = h.reload()
			if got := h.item("I1"); got.Owner != item.Owner || got.Approver != item.Owner {
				t.Fatalf("owner %q and approver %q; want %q", got.Owner, got.Approver, item.Owner)
			}
			checkDriverAsk(h, "F1", flow.AskApprove, item.Owner)
			if !test.authored {
				before := h.eng.LastSeq()
				_, err := h.eng.ApprovePlan(auth, "alice", "", "I1", nil)
				wantCode(t, err, flow.CodeForbidden)
				if h.eng.LastSeq() != before {
					t.Fatal("refused approval wrote events")
				}
			}
			if test.approver != item.Owner {
				before := h.eng.LastSeq()
				result, err := h.eng.ApprovePlan(proposalAuth(test.approver), test.approver, "", "I1", nil)
				h.wantForbiddenWrite(before, result, err)
				return
			}
			result := h.ok(h.eng.ApprovePlan(proposalAuth(test.approver), test.approver, "", "I1", nil))
			wantEventTypes(t, result, flow.EvFlagResolved, flow.EvPlanApproved)
			if got := h.item("I1"); got.PlanApprovedBy != test.approver || got.Owner != item.Owner {
				t.Fatalf("approved by %q with owner %q; want %q and %q", got.PlanApprovedBy, got.Owner, test.approver, item.Owner)
			}
		})
	}
}
