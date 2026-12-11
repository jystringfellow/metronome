package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/flow"
)

func adoCriteriaItems(t *testing.T, works ...ado.WorkItem) []flow.BacklogItem {
	t.Helper()
	result, err := ado.Backlog(works, "pat", []string{"New"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return result.Items
}

func adoCriteriaWork(id int, criteria string) ado.WorkItem {
	rank := float64(id)
	return ado.WorkItem{ID: id, Title: "Export", State: "New", Description: "<p>Export records</p>", AcceptanceCriteria: criteria, Rank: &rank}
}

func marshalState(h *harness) string {
	h.t.Helper()
	var data []byte
	h.eng.View(func(s *flow.State) { data, _ = json.Marshal(s) })
	return string(data)
}

func TestADOCriteriaRefreshReadyItems(t *testing.T) {
	h := newHarness(t, nil)
	plain := adoCriteriaWork(1, "<ul><li>One</li><li>Two</li></ul>")
	marked := adoCriteriaWork(2, "<p>Repo: acme/app</p><ul><li>Slice check</li></ul>")
	h.intake(adoCriteriaItems(t, plain, marked)...)
	if it := h.item("I1"); it.Status != flow.ItemReady || !reflect.DeepEqual(it.Criteria, []string{"One", "Two"}) || len(it.PlannedSlices) != 0 {
		t.Fatal(it)
	}
	if it := h.item("I2"); !reflect.DeepEqual(it.Criteria, []string{"Slice check"}) || len(it.PlannedSlices) != 1 || !reflect.DeepEqual(it.PlannedSlices[0].Criteria, []string{"Slice check"}) {
		t.Fatal(it)
	}
	plain.AcceptanceCriteria = "<ul><li>One</li><li>Three</li></ul>"
	marked.AcceptanceCriteria = "<p>Repo: acme/app</p><ul><li>Revised check</li></ul>"
	wantEventTypes(t, h.intake(adoCriteriaItems(t, plain, marked)...), flow.EvItemUpdated, flow.EvItemUpdated)
	if it := h.item("I1"); !reflect.DeepEqual(it.Criteria, []string{"One", "Three"}) {
		t.Fatal(it)
	}
	if it := h.item("I2"); !reflect.DeepEqual(it.Criteria, []string{"Revised check"}) || !reflect.DeepEqual(it.PlannedSlices[0].Criteria, []string{"Slice check"}) {
		t.Fatal(it)
	}
	plain.AcceptanceCriteria = ""
	wantEventTypes(t, h.intake(adoCriteriaItems(t, plain, marked)...), flow.EvItemUpdated)
	if it := h.item("I1"); it.Criteria != nil {
		t.Fatal(it)
	}
	wantEventTypes(t, h.intake(adoCriteriaItems(t, plain, marked)...))
}

func TestADOCriteriaRefreshIdlePlanningItem(t *testing.T) {
	h := newHarness(t, nil)
	work := adoCriteriaWork(1, "<p>First paragraph</p><p>Second paragraph</p>")
	h.intake(adoCriteriaItems(t, work)...)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	if it := h.item("I1"); it.Status != flow.ItemPlanning || !reflect.DeepEqual(it.Criteria, []string{"First paragraph", "Second paragraph"}) {
		t.Fatal(it)
	}
	work.AcceptanceCriteria = "<ul><li>Listed check</li></ul>"
	wantEventTypes(t, h.intake(adoCriteriaItems(t, work)...), flow.EvItemUpdated)
	if it := h.item("I1"); it.Status != flow.ItemPlanning || !reflect.DeepEqual(it.Criteria, []string{"Listed check"}) {
		t.Fatal(it)
	}
}

func TestADOCriteriaKeepOwnerRevision(t *testing.T) {
	h := newHarness(t, nil)
	work := adoCriteriaWork(1, "<ul><li>Source check</li></ul>")
	h.intake(adoCriteriaItems(t, work)...)
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "default", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	h.ok(h.eng.ReviseCriteria(ctx(), "pat", "", criteriaRequest("I1", 0, "owner criterion")))
	work.AcceptanceCriteria = "<ul><li>Changed source check</li></ul>"
	seq := h.eng.LastSeq()
	result := h.intake(adoCriteriaItems(t, work)...)
	if len(result.Events) != 0 || h.eng.LastSeq() != seq || !strings.Contains(strings.Join(result.Notes, " "), "source criteria diverge from owner revision 1") || !reflect.DeepEqual(h.item("I1").Criteria, []string{"owner criterion"}) {
		t.Fatal(result, h.item("I1"))
	}
}

func TestADOCriteriaReplayPreChangeLog(t *testing.T) {
	h := newHarness(t, nil)
	_, err := h.store.Append(ctx(), []flow.Event{
		{ID: "added-1", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","ref":"AB#1","title":"Export","intent":"Export records","details":"Export records","owner":"pat","owner_defaulted":true,"predicted_tier":1,"tier_defaulted":true,"rank":1}`)},
		{ID: "added-2", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I2","ref":"AB#2","title":"Export","intent":"Export records","details":"Export records","owner":"pat","owner_defaulted":true,"predicted_tier":1,"tier_defaulted":true,"rank":2,"slices":[{"title":"Export","repo":"acme/app","criteria":["Slice check"],"approvers":[]}]}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	before := marshalState(h)
	if it := h.item("I1"); it.Criteria != nil || it.Status != flow.ItemReady {
		t.Fatal(it)
	}
	if it := h.item("I2"); it.Criteria != nil || !reflect.DeepEqual(it.PlannedSlices[0].Criteria, []string{"Slice check"}) {
		t.Fatal(it)
	}
	h.eng = h.reload()
	if after := marshalState(h); after != before {
		t.Fatalf("pre-change log replay differs:\n%s\n%s", before, after)
	}
	wantEventTypes(t, h.intake(adoCriteriaItems(t, adoCriteriaWork(1, "<ul><li>One</li></ul>"), adoCriteriaWork(2, "<p>Repo: acme/app</p><ul><li>Slice check</li></ul>"))...), flow.EvItemUpdated, flow.EvItemUpdated)
	if it := h.item("I2"); !reflect.DeepEqual(it.Criteria, []string{"Slice check"}) || !reflect.DeepEqual(it.PlannedSlices[0].Criteria, []string{"Slice check"}) {
		t.Fatal(it)
	}
	refreshed := marshalState(h)
	h.eng = h.reload()
	if after := marshalState(h); after != refreshed {
		t.Fatalf("refreshed replay differs:\n%s\n%s", refreshed, after)
	}
}

func adoCriteriaOverCap() string {
	var list strings.Builder
	for index := range 51 {
		fmt.Fprintf(&list, "<li>Check %d</li>", index+1)
	}
	return "<ul>" + list.String() + "</ul>"
}

func TestADOCriteriaOverCapKeepsReadyCriteria(t *testing.T) {
	h := newHarness(t, nil)
	work := adoCriteriaWork(1, "<ul><li>One</li><li>Two</li></ul>")
	h.intake(adoCriteriaItems(t, work)...)
	work.AcceptanceCriteria = adoCriteriaOverCap()
	items := adoCriteriaItems(t, work)
	if !items[0].CriteriaWithheld || items[0].Criteria != nil {
		t.Fatal(items[0])
	}
	result := h.intake(items...)
	wantEventTypes(t, result)
	wantNote(t, result, "AB#1 (I1): the source withheld its criteria; kept stored criteria")
	if it := h.item("I1"); !reflect.DeepEqual(it.Criteria, []string{"One", "Two"}) {
		t.Fatal(it)
	}
	work.Title = "Export all"
	wantEventTypes(t, h.intake(adoCriteriaItems(t, work)...), flow.EvItemUpdated)
	if it := h.item("I1"); it.Title != "Export all" || !reflect.DeepEqual(it.Criteria, []string{"One", "Two"}) {
		t.Fatal(it)
	}
	work.AcceptanceCriteria = "<ul><li>Three</li></ul>"
	wantEventTypes(t, h.intake(adoCriteriaItems(t, work)...), flow.EvItemUpdated)
	if it := h.item("I1"); !reflect.DeepEqual(it.Criteria, []string{"Three"}) {
		t.Fatal(it)
	}
}

func TestADOCriteriaOverCapKeepsIdlePlanningCriteria(t *testing.T) {
	h := newHarness(t, nil)
	work := adoCriteriaWork(1, "<ul><li>One</li></ul>")
	h.intake(adoCriteriaItems(t, work)...)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	work.AcceptanceCriteria = adoCriteriaOverCap()
	wantEventTypes(t, h.intake(adoCriteriaItems(t, work)...))
	if it := h.item("I1"); it.Status != flow.ItemPlanning || !reflect.DeepEqual(it.Criteria, []string{"One"}) {
		t.Fatal(it)
	}
}

func TestADOCriteriaOverCapKeepsRestoredCriteria(t *testing.T) {
	h := newHarness(t, nil)
	work := adoCriteriaWork(1, "<ul><li>One</li></ul>")
	h.intake(adoCriteriaItems(t, work)...)
	wantEventTypes(t, h.intake(), flow.EvItemShelved)
	work.AcceptanceCriteria = adoCriteriaOverCap()
	wantEventTypes(t, h.intake(adoCriteriaItems(t, work)...), flow.EvItemRestored)
	if it := h.item("I1"); it.Status != flow.ItemReady || !reflect.DeepEqual(it.Criteria, []string{"One"}) {
		t.Fatal(it)
	}
}

func TestADOCriteriaOverCapNewItemCarriesNone(t *testing.T) {
	h := newHarness(t, nil)
	wantEventTypes(t, h.intake(adoCriteriaItems(t, adoCriteriaWork(1, adoCriteriaOverCap()))...), flow.EvItemAdded)
	if it := h.item("I1"); it.Criteria != nil {
		t.Fatal(it)
	}
}

func TestBacklogCriteriaWithheldRefusesCriteria(t *testing.T) {
	h := newHarness(t, nil)
	_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{{Ref: "AB#1", Title: "Export", Owner: "pat", Criteria: []string{"One"}, CriteriaWithheld: true}})
	if err == nil || !strings.Contains(err.Error(), "criteria_withheld and criteria") {
		t.Fatal(err)
	}
}
