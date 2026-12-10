package flow_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func importedChildren() []flow.SliceSpec {
	return []flow.SliceSpec{
		{Title: "Schema", Repo: "acme/app", Criteria: []string{"schema is migrated"}, Approvers: []string{}, SourceRef: "AB#11", PRs: []string{"acme/app#4"}},
		{Title: "Export", Repo: "acme/app", Criteria: []string{"records export"}, Approvers: []string{}, SourceRef: "AB#12", After: []int{1}},
	}
}

func importedItem(children []flow.SliceSpec) flow.BacklogItem {
	return flow.BacklogItem{Ref: "AB#10", Title: "Export records", Owner: "pat", PredictedTier: intp(3), Slices: children}
}

func importedHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Plan = 1 })
	h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", flow.PlanGate{Approval: "never"}))
	h.intake(importedItem(importedChildren()))
	return h
}

func lastProposal(t *testing.T, h *harness) (string, []flow.SliceSpec) {
	t.Helper()
	events := h.eng.EventsAfter(0, 0)
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].Type == flow.EvPlanProposed {
			var proposal struct {
				Source string           `json:"source"`
				Slices []flow.SliceSpec `json:"slices"`
			}
			if err := json.Unmarshal(events[index].Data, &proposal); err != nil {
				t.Fatal(err)
			}
			return proposal.Source, proposal.Slices
		}
	}
	return "", nil
}

func countProposals(h *harness) int {
	count := 0
	for _, event := range h.eng.EventsAfter(0, 0) {
		if event.Type == flow.EvPlanProposed {
			count++
		}
	}
	return count
}

func TestImportedChildrenProposedThroughPlanGate(t *testing.T) {
	h := importedHarness(t)
	if got := h.item("I1").PlannedSlices; !slices.EqualFunc(got, importedChildren(), func(a, b flow.SliceSpec) bool {
		return a.SourceRef == b.SourceRef && a.Title == b.Title && slices.Equal(a.PRs, b.PRs) && slices.Equal(a.After, b.After)
	}) {
		t.Fatalf("planned slices = %+v", got)
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	source, specs := lastProposal(t, h)
	if source != "imported" || len(specs) != 2 || specs[0].SourceRef != "AB#11" {
		t.Fatalf("proposal %q %+v", source, specs)
	}
	it := h.item("I1")
	if it.Status != flow.ItemPlanning || it.AutoApproval != nil || it.PlanApprovedBy != "" {
		t.Fatalf("imported plan skipped human approval: %+v", it)
	}
	ask := wantPlanApprovalAsk(h, "pat", "", true)
	if !strings.Contains(ask.Question, "child work items") {
		t.Fatal(ask.Question)
	}
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(3)))
	first, second := h.slice("I1.1"), h.slice("I1.2")
	if first.SourceRef != "AB#11" || !slices.Equal(first.SourcePRs, []string{"acme/app#4"}) || second.SourceRef != "AB#12" || !slices.Equal(second.After, []string{"I1.1"}) {
		t.Fatalf("slices %+v %+v", first, second)
	}
	if len(h.item("I1").PRs) != 0 {
		t.Fatal("child PRs leaked onto the item")
	}
	batch, err := h.eng.PublisherBatchWithOptions("default", "example", 100, flow.BatchOptions{SliceLifecycle: true})
	if err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, record := range batch.Transitions {
		if record.Transition == flow.TransitionSliceCreated {
			created = append(created, record.SliceSourceRef)
		}
	}
	if !slices.Equal(created, []string{"AB#11", "AB#12"}) {
		t.Fatalf("slice_created source refs %v", created)
	}
	h.eng = h.reload()
	if got := h.slice("I1.1"); got.SourceRef != "AB#11" {
		t.Fatal("source ref lost on replay")
	}
}

func sentBackImport(t *testing.T) *harness {
	t.Helper()
	h := importedHarness(t)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(3)))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "pat"}}))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "split the schema work"))
	if it := h.item("I1"); it.Status != flow.ItemReady || len(it.Slices) != 0 || !it.PlanSentBack {
		t.Fatalf("send-back: %+v", it)
	}
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(2)}))
	return h
}

func TestImportedPlanIsNotReinstalledAfterSendBack(t *testing.T) {
	t.Run("same children go to the planner and are re-approved", func(t *testing.T) {
		h := sentBackImport(t)
		h.intake(importedItem(importedChildren()), flow.BacklogItem{Ref: "ACME-2", Title: "Other", Owner: "pat"})
		proposals := countProposals(h)
		h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
		if countProposals(h) != proposals || len(h.item("I1").Proposal) != 0 {
			t.Fatal("the withdrawn imported plan was reinstalled")
		}
		claim := claimGatePlanAs(h, "planner")
		if claim.ItemID != "I1" {
			t.Fatal(claim)
		}
		proposeWithToken(h, claim)
		if source, _ := lastProposal(t, h); source != "run" {
			t.Fatalf("next plan source %q, want the planner's run", source)
		}
		h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(3)))
		if got := h.slice("I1.1"); got.SourceRef != "" || got.Title != gateTestSlices[0].Title || len(h.item("I1").Slices) != 1 {
			t.Fatalf("re-approved plan %+v", got)
		}
		h.eng = h.reload()
		if it := h.item("I1"); it.Status != flow.ItemExecuting || len(it.Slices) != 1 {
			t.Fatal("replay diverged", it)
		}
	})

	t.Run("changed children are offered again", func(t *testing.T) {
		h := sentBackImport(t)
		changed := importedChildren()
		changed[1].Title = "Export as CSV"
		result := h.intake(importedItem(changed), flow.BacklogItem{Ref: "ACME-2", Title: "Other", Owner: "pat"})
		wantNote(t, result, "imported plan follows them")
		h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
		source, specs := lastProposal(t, h)
		if source != "imported" || specs[1].Title != "Export as CSV" {
			t.Fatalf("proposal %q %+v", source, specs)
		}
		h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(3)))
		if got := h.slice("I1.2"); got.Title != "Export as CSV" || got.SourceRef != "AB#12" {
			t.Fatal(got)
		}
	})
}

func TestImportedPlanDeclineGoesToPlanner(t *testing.T) {
	h := importedHarness(t)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	wantEventTypes(t, h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "plan it fresh")), flow.EvFlagResolved, flow.EvPlanDeclined)
	h.intake(importedItem(importedChildren()))
	claim := claimGatePlanAs(h, "planner")
	proposeWithToken(h, claim)
	if source, _ := lastProposal(t, h); source != "run" {
		t.Fatal(source)
	}
}

func TestAuthoredSlicesKeepBacklogAdoption(t *testing.T) {
	h := newHarness(t, nil)
	authored := []flow.SliceSpec{
		{Title: "One", Repo: "acme/app", Criteria: []string{"a"}, Approvers: []string{}},
		{Title: "Two", Repo: "acme/app", Criteria: []string{"b"}, Approvers: []string{}, After: []int{1}},
		{Title: "Three", Repo: "acme/docs", Criteria: []string{"c"}, Approvers: []string{}},
	}
	h.intake(flow.BacklogItem{Ref: "ACME-1", Title: "Authored", Owner: "pat", Slices: authored})
	changed := slices.Clone(authored)
	changed[2].Title = "Three, edited"
	wantNote(t, h.intake(flow.BacklogItem{Ref: "ACME-1", Title: "Authored", Owner: "pat", Slices: changed}), "intake updates only rank")
	if got := h.item("I1").PlannedSlices; got[2].Title != "Three" {
		t.Fatal("authored slices were refreshed from the source")
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	if source, specs := lastProposal(t, h); source != "backlog" || len(specs) != 3 {
		t.Fatalf("proposal %q %+v", source, specs)
	}
	_, err := h.eng.SendBackPlan(ctx(), "pat", "", "I1", "no")
	wantCode(t, err, flow.CodeConflict)
	if _, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1"); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal(err)
	}
}

func TestImportedSlicesValidation(t *testing.T) {
	h := newHarness(t, nil)
	mixed := importedChildren()
	mixed[1].SourceRef = ""
	repeated := importedChildren()
	repeated[1].SourceRef = "AB#11"
	self := importedChildren()
	self[0].SourceRef = "AB#10"
	badPR := importedChildren()
	badPR[0].PRs = []string{"not a pr"}
	prsOnly := []flow.SliceSpec{{Title: "One", Repo: "acme/app", PRs: []string{"acme/app#1"}}}
	for name, specs := range map[string][]flow.SliceSpec{"mixed": mixed, "repeated": repeated, "self": self, "bad pr": badPR, "prs without source": prsOnly} {
		_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{importedItem(specs)})
		if flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("%s: %v", name, err)
		}
	}
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	_, err := h.eng.ProposePlan(ctx(), "pat", "", "I1", []flow.SliceSpec{{Title: "x", Repo: "acme/app", SourceRef: "AB#3"}}, "sam")
	wantCode(t, err, flow.CodeInvalid)
}

func TestImportHeldWhileChildIsTrackedItem(t *testing.T) {
	for _, executing := range []bool{false, true} {
		h := newHarness(t, nil)
		h.intake(flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "pat"})
		if executing {
			h.approvedItem("I1", 1)
		}
		result := h.intake(flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "pat"}, importedItem(importedChildren()))
		wantNote(t, result, "AB#10 is held: child work item AB#12 is already tracked as item I1")
		count := 0
		h.eng.View(func(s *flow.State) { count = len(s.Items) })
		if count != 1 {
			t.Fatalf("executing=%v: parent was imported while its child is live", executing)
		}
		if want := flow.ItemReady; executing {
			if h.item("I1").Status != flow.ItemExecuting {
				t.Fatal("child item disturbed")
			}
		} else if h.item("I1").Status != want {
			t.Fatal("child item disturbed")
		}
	}
}

func TestStartedImportedSliceEditsAreReported(t *testing.T) {
	h := importedHarness(t)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(3)))
	claim := h.claim("laptop")
	if claim.SliceID != "I1.1" {
		t.Fatal(claim)
	}
	changed := importedChildren()
	changed[0].Title, changed[0].Criteria = "Schema v2", []string{"schema v2 is migrated"}
	changed[1].Title = "Export v2"
	changed = append(changed, flow.SliceSpec{Title: "Docs", Repo: "acme/docs", Approvers: []string{}, Criteria: []string{}, SourceRef: "AB#13"})
	result := h.intake(importedItem(changed))
	wantNote(t, result, "child work item AB#11 changed in the source, but slice I1.1 has started; the edit is reported, not applied")
	wantNote(t, result, "child work item AB#12 changed in the source, but slice I1.2 has not started")
	wantNote(t, result, "child work item AB#13 is not in the plan")
	if got := h.slice("I1.1"); got.Title != "Schema" || !slices.Equal(got.Criteria, []string{"schema is migrated"}) {
		t.Fatalf("started slice changed: %+v", got)
	}
	if got := h.slice("I1.2"); got.Title != "Export" {
		t.Fatal(got)
	}
	result = h.intake(importedItem(importedChildren()[:1]))
	wantNote(t, result, "child work item AB#12 of slice I1.2 is no longer an open child")
}

func TestSourceAdoptionAcceptsImportedChildren(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{
		Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"},
	}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = policy })
	h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: "alpha", Command: "issues", Params: map[string]string{"repo": "acme/app"}}))
	items := []flow.BacklogItem{importedItem(importedChildren())}
	h.intake(items...)
	refs := []string{"AB#10"}
	source, err := h.eng.PrecheckSourceAdoption(ctx(), "operator", "", "default", "alpha", refs)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := h.eng.AdoptSourceItems(flow.WithLoopRevision(ctx(), "default", "alpha", source.Revision), "operator", "", "default", "alpha", refs, items, false)
	if err != nil || len(moved.Moves) != 1 {
		t.Fatal(moved, err)
	}
	h.ok(h.eng.IntakeSource(flow.WithLoopRevision(ctx(), "default", "alpha", source.Revision), "operator", "", "default", "alpha", items))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	if src, specs := lastProposal(t, h); src != "imported" || len(specs) != 2 {
		t.Fatal(src, specs)
	}
}
