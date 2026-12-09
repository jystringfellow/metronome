package flow_test

import (
	"encoding/json"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestOwnerDriverMemberRunGrant(t *testing.T) {
	h := driverHarness(t, true, "driver")
	h.ok(h.eng.AddCollaborator(proposalAuth("operator"), "operator", "", "default", "member"))
	other := driverItem()
	other.Ref = "ACME-2"
	h.driverIntake(driverItem(), other)
	person := proposalAuth("member")
	claim := h.ok(h.eng.ClaimPlan(person, "member", "claim", "planner", "", "I2"))
	wantEventTypes(t, claim, flow.EvPlanStarted, flow.EvItemOwnerChanged, flow.EvPlanClaimed)
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	scoped := flow.WithRunGrant(person, grant)
	result, err := h.eng.StartPlan(scoped, "member", "", "", "I1")
	wantCode(t, err, flow.CodeForbidden)
	wantEventTypes(t, result)
	checkDriverOwner(h, result, "acme-team", false)
}

func TestOwnerDriverMemberAssignedClaim(t *testing.T) {
	h := driverHarness(t, true, "driver")
	h.ok(h.eng.AddCollaborator(proposalAuth("operator"), "operator", "", "default", "member"))
	h.driverIntake(driverItem())
	_, err := h.store.Append(ctx(), []flow.Event{{ID: "historical-assignment", Actor: "member", At: h.clock.Now(),
		Type: flow.EvItemAssigned, Auth: flow.VerifiedAuth(proposalAuth("member")),
		Data: json.RawMessage(`{"item_id":"I1","runner":"planner"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	if assignment := h.item("I1").Assignment; assignment == nil || assignment.By != "member" || assignment.Subject != "member-id" {
		t.Fatalf("unexpected recorded assignment: %+v", assignment)
	}
	result := h.ok(h.eng.ClaimPlanAssigned(proposalAuth("runner"), "runner", "", "planner", "", "I1"))
	wantEventTypes(t, result, flow.EvPlanStarted, flow.EvPlanClaimed)
	checkDriverOwner(h, result, "acme-team", false)
}
