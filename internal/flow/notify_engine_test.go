package flow_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRecordWaitsNotifiedAfterSliceRemoved(t *testing.T) {
	h := planGateHarness(t, flow.PlanGate{Approval: "never"}, intp(1))
	proposeWithToken(h, claimGatePlan(h))
	h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskAnswer, "Which format?", ""))
	issued, err := h.eng.NotifyBatch("default", nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []flow.NotifiedPair
	for _, wait := range issued {
		if wait.SliceID == "I1.1" {
			pairs = append(pairs, flow.NotifiedPair{Wait: wait.Wait, Person: wait.Person})
		}
	}
	if len(pairs) != 1 {
		t.Fatal(issued)
	}
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Split the export", nil))
	h.eng = h.reload()
	h.eng.View(func(state *flow.State) {
		if state.Slices["I1.1"] != nil {
			t.Fatal("slice was not removed")
		}
	})
	result := h.ok(h.eng.RecordWaitsNotified(ctx(), "instance", "default", pairs))
	wantEventTypes(t, result, flow.EvWaitsNotified)
	h.eng = h.reload()
	wantEventTypes(t, h.ok(h.eng.RecordWaitsNotified(ctx(), "instance", "default", pairs)))
}
