package flow_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBacklogDetailsValidation(t *testing.T) {
	for _, test := range []struct {
		name, details string
		valid         bool
	}{
		{"empty", "", true},
		{"exact limit", strings.Repeat("界", 4000), true},
		{"newline and tab", "a\n\tb", true},
		{"over limit", strings.Repeat("界", 4001), false},
		{"escape", "a\x1bb", false},
		{"carriage return", "a\rb", false},
		{"null", "a\x00", false},
		{"C1 control", "\u0085", false},
		{"invalid UTF-8", "\xff", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1)
			items[0].Details = test.details
			_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
			var invalid *flow.Error
			if test.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.As(err, &invalid) || invalid.Code != flow.CodeInvalid {
				t.Fatalf("want CodeInvalid, got %v", err)
			}
		})
	}
}

func TestIntakeCarriesDetails(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	check := func(kind, details string) {
		t.Helper()
		seq := h.eng.LastSeq()
		wantEventTypes(t, h.intake(items...), kind)
		var payload flow.BacklogItem
		if events := h.eng.EventsAfter(seq, 0); len(events) != 1 || json.Unmarshal(events[0].Data, &payload) != nil || payload.Details != details {
			t.Fatalf("want %s carrying %q, got %+v", kind, details, events)
		}
		if got := h.item("I1").Details; got != details {
			t.Fatalf("item details: %q, want %q", got, details)
		}
	}
	items[0].Details = "Problem:\n- first"
	check(flow.EvItemAdded, items[0].Details)
	seq := h.eng.LastSeq()
	wantEventTypes(t, h.intake(items...))
	if h.eng.LastSeq() != seq {
		t.Fatal("identical intake appended an event")
	}
	items[0].Details = "Problem:\n- second"
	check(flow.EvItemUpdated, items[0].Details)
	items[0].Details = ""
	check(flow.EvItemUpdated, "")
	wantEventTypes(t, h.intake(), flow.EvItemShelved)
	items[0].Details = "Returned with a proposal"
	check(flow.EvItemRestored, items[0].Details)
	h.eng = h.reload()
	if got := h.item("I1").Details; got != items[0].Details {
		t.Fatalf("replayed details: %q", got)
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	items[0].Details = "Mirrored while idle in planning"
	check(flow.EvItemUpdated, items[0].Details)
	wantEventTypes(t, h.intake(items...))
}

func TestLogsWithoutDetailsReplayUnchanged(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Append(ctx(), []flow.Event{
		{ID: "legacy-add", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","ref":"ACME-1","title":"example","owner":"pat","predicted_tier":1,"rank":1}`)},
		{ID: "legacy-update", Type: flow.EvItemUpdated, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","title":"updated","rank":1}`)},
	}); err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	item := h.item("I1")
	data, err := json.Marshal(item)
	if err != nil || item.Details != "" || item.Title != "updated" || strings.Contains(string(data), `"details"`) {
		t.Fatalf("legacy item: %s (%v)", data, err)
	}
}

func sourceItems(numbers ...int) []flow.BacklogItem {
	items := make([]flow.BacklogItem, 0, len(numbers))
	for _, number := range numbers {
		items = append(items, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: fmt.Sprintf("item %d", number), Owner: "pat"})
	}
	return items
}

func (h *harness) intake(items ...flow.BacklogItem) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
}

func wantNote(t *testing.T, result flow.Result, text string) {
	t.Helper()
	if !strings.Contains(strings.Join(result.Notes, "\n"), text) {
		t.Fatalf("notes %v do not contain %q", result.Notes, text)
	}
}

type loopTestPolicy struct{}

func (loopTestPolicy) ValidateLoop(_, _, _, _ string, _ map[string]string) error { return nil }

func TestStoredIntakeFencesRevisionsAndSharesCapacity(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.workstream("example", flow.PartialLimits{Ready: intp(3), Plan: intp(1)})
	h.workstream("team", flow.PartialLimits{})
	h.backlogIn("team", "ACME-4")
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", sourceItems(1)))
	add := func(name string) int64 {
		t.Helper()
		return h.ok(h.eng.AddSource(ctx(), "pat", "", "example", flow.SourceSpec{Name: name, Command: "backlog"})).Events[0].Seq
	}
	alpha, beta := add("alpha"), add("beta")
	intake := func(name string, revision int64, numbers ...int) flow.Result {
		t.Helper()
		return h.ok(h.eng.IntakeSource(flow.WithLoopRevision(ctx(), "example", name, revision), "pat", "", "example", name, sourceItems(numbers...)))
	}
	wantEventTypes(t, intake("alpha", alpha, 2), flow.EvItemAdded)
	res := intake("beta", beta, 1, 2, 3, 4, 5)
	wantEventTypes(t, res, flow.EvItemAdded)
	wantNote(t, res, "belongs to legacy intake")
	wantNote(t, res, "belongs to source alpha")
	wantNote(t, res, "is in workstream team")
	wantNote(t, res, "wait for Ready room")
	legacy := h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", sourceItems(1, 2, 3)))
	wantEventTypes(t, legacy)
	wantNote(t, legacy, "belongs to source alpha")
	wantNote(t, legacy, "belongs to source beta")
	wantEventTypes(t, h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", sourceItems(1))))
	wantEventTypes(t, intake("alpha", alpha, 2))
	for _, id := range []string{"I2", "I3", "I4"} {
		if item := h.item(id); item.Status != flow.ItemReady {
			t.Fatalf("foreign omission shelved %s: %s", item.Ref, item.Status)
		}
	}
	every := "1m"
	current := h.ok(h.eng.SetSource(ctx(), "pat", "", "example", "alpha", flow.SourcePatch{Every: &every})).Events[0].Seq
	stale := func(revision int64) {
		t.Helper()
		before := h.eng.LastSeq()
		res, err := h.eng.IntakeSource(flow.WithLoopRevision(ctx(), "example", "alpha", revision), "pat", "", "example", "alpha", nil)
		wantCode(t, err, flow.CodeConflict)
		if len(res.Events) != 0 || before != h.eng.LastSeq() {
			t.Fatal("stale intake changed the log")
		}
	}
	stale(alpha)
	h.ok(h.eng.ClaimPlan(ctx(), "pat", "", "planner", "example", "I3"))
	_, err := h.eng.ClaimPlan(ctx(), "pat", "", "planner", "example", "I4")
	if err == nil {
		t.Fatal("a second source bypassed shared Plan WIP")
	}
	h.ok(h.eng.RemoveSource(ctx(), "pat", "", "example", "alpha"))
	stale(current)
}

func TestStoredIntakeKeepsForeignDependencies(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.workstream("example", flow.PartialLimits{})
	for _, name := range []string{"alpha", "beta"} {
		h.ok(h.eng.AddSource(ctx(), "pat", "", "example", flow.SourceSpec{Name: name, Command: "backlog"}))
	}
	intake := func(name string, items []flow.BacklogItem) (flow.Result, error) {
		return h.eng.IntakeSource(ctx(), "pat", "", "example", name, items)
	}
	h.ok(intake("alpha", sourceItems(2)))
	h.ok(intake("beta", sourceItems(3)))
	legacy := sourceItems(1)
	legacy[0].After = []string{"ACME-2"}
	legacy[0].Slices = []flow.SliceSpec{{Title: "Example", Repo: "acme/app", AfterItems: []string{"ACME-3"}}}
	h.ok(intake("", legacy))

	cycle := sourceItems(2)
	cycle[0].After = []string{"ACME-1"}
	before := h.eng.LastSeq()
	_, err := intake("alpha", cycle)
	wantCode(t, err, flow.CodeInvalid)
	if !strings.Contains(err.Error(), "cycle") || h.eng.LastSeq() != before {
		t.Fatalf("expected atomic cross-source cycle rejection, got %v", err)
	}

	incoming := sourceItems(2, 1, 3, 4)
	incoming[1].PRs = []string{"acme/app#12"}
	incoming[2].After = []string{"ACME-missing"}
	result := h.ok(intake("alpha", incoming))
	wantEventTypes(t, result, flow.EvItemAdded)
	wantNote(t, result, "ACME-1 belongs to legacy intake")
	wantNote(t, result, "ACME-3 belongs to source beta")
	if strings.Contains(strings.Join(result.Notes, "\n"), "ACME-missing") {
		t.Fatalf("reported dependencies for a foreign ref: %v", result.Notes)
	}
	if got := h.item("I3"); !reflect.DeepEqual(got.After, legacy[0].After) || len(got.PRs) != 0 ||
		!reflect.DeepEqual(got.PlannedSlices[0].AfterItems, legacy[0].Slices[0].AfterItems) {
		t.Fatalf("legacy dependencies were overwritten: %+v", got)
	}
}

func TestIntakeAddsNewItemsWithinReadyLimits(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{Ready: intp(3)})
	result := h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", sourceItems(1, 2, 3, 4, 5)))
	wantEventTypes(t, result, flow.EvItemAdded, flow.EvItemAdded, flow.EvItemAdded)
	wantNote(t, result, "2 source items wait for Ready room")
	for index := 1; index <= 3; index++ {
		if it := h.item(fmt.Sprintf("I%d", index)); it.Rank != index || it.Workstream != "example" || !it.TierDefaulted {
			t.Fatal(it)
		}
	}
	h.eng.View(func(s *flow.State) {
		if s.StageUsage("default").Ready != 0 || s.StageUsage("example").Ready != 3 {
			t.Fatal(s.Usage())
		}
	})
	wantEventTypes(t, h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", sourceItems(1, 2, 3, 4, 5))))
}

func TestIntakeReranksAndUpdatesReadyItems(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	h.intake(sourceItems(1, 2, 3)...)
	items := sourceItems(2, 1, 3)
	items[0].Title, items[1].Intent = "new title", "new intent"
	items[2].Owner = "example"
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemUpdated, flow.EvItemUpdated, flow.EvItemOwnerChanged)
	wantNote(t, result, "the source changed owner from pat to example")
	if it := h.item("I1"); it.Rank != 2 || it.Intent != "new intent" {
		t.Fatal(it)
	}
	if it := h.item("I2"); it.Rank != 1 || it.Title != "new title" {
		t.Fatal(it)
	}
	if it := h.item("I3"); it.Owner != "example" {
		t.Fatal(it)
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", ""))
	if h.item("I2").Status != flow.ItemPlanning {
		t.Fatal("wrong priority")
	}
}

func TestIntakeShelvesAndRestoresReadyItems(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Ready: intp(2)}))
	h.intake(sourceItems(1, 2, 3)...)
	wantEventTypes(t, h.intake(sourceItems(2, 3)...), flow.EvItemShelved, flow.EvItemUpdated, flow.EvItemAdded)
	if it := h.item("I1"); it.Status != flow.ItemShelved || it.ShelvedReason != "missing" || h.usage().Ready != 2 {
		t.Fatal(it)
	}
	_, err := h.eng.StartPlan(ctx(), "pat", "", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	items := sourceItems(1, 2)
	items[0].Title = "returned"
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated, flow.EvItemShelved, flow.EvItemRestored)
	if it := h.item("I1"); it.Status != flow.ItemReady || it.Title != "returned" || it.Rank != 1 || it.ShelvedReason != "" {
		t.Fatal(it)
	}
}

func TestIntakeNeverDropsItemsInPlanOrLater(t *testing.T) {
	h := newHarness(t, nil)
	h.intake(sourceItems(1, 2)...)
	h.approvedItem("I2", 1)
	h.claim("laptop")
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	second := h.item("I2")
	items := sourceItems(2, 1)
	items[0].Title, items[1].Title = "changed", "changed"
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	first := h.item("I1")
	result := h.intake()
	wantEventTypes(t, result)
	wantNote(t, result, "ACME-1 (I1, planning) is no longer in the source")
	wantNote(t, result, "ACME-2 (I2, executing) is no longer in the source")
	if !reflect.DeepEqual(first, h.item("I1")) || !reflect.DeepEqual(second, h.item("I2")) {
		t.Fatal("authored items changed")
	}
}

func TestIdlePlanningRefreshAfterSendBack(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	items[0].Criteria = []string{"original criterion"}
	h.intake(items...)
	claim := claimGatePlan(h)
	items[0].Title = "new title"
	wantEventTypes(t, h.intake(items...))
	proposeWithToken(h, claim)
	wantEventTypes(t, h.intake(items...))
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "More detail"))
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", "held"))
	items[0].Details = "new details"
	items[0].Labels = []string{"report"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	if it := h.item("I1"); it.SendBackReasonStale || it.Title != items[0].Title || it.Details != items[0].Details {
		t.Fatal(it)
	}
	items[0].Criteria = nil
	items[0].Labels = nil
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	wantEventTypes(t, h.intake(items...))
	if it := h.item("I1"); !it.SendBackReasonStale || !it.PlanSentBack || it.SendBackReason != "More detail" || it.Criteria != nil || !reflect.DeepEqual(it.Labels, []string{}) {
		t.Fatal(it)
	}
	items[0].Intent = "new intent"
	items[0].Criteria = []string{"new criterion"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	before := h.item("I1")
	if !before.SendBackReasonStale {
		t.Fatal(before)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.item("I1")) {
		t.Fatal("refresh replay differs")
	}
	next, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "pat", "", "held", "default", "I1")))
	if !ok {
		t.Fatal("missing next claim")
	}
	brief := issuedDependencyBrief(h, next.RunID)
	if !reflect.DeepEqual(brief.Item.Criteria, items[0].Criteria) || brief.Item.Intent != items[0].Intent {
		t.Fatal(brief)
	}
	h.eng.View(func(state *flow.State) {
		history, ok := state.PlanHistoryOf(next.RunID)
		if !ok || !history.SendBackReasonStale || history.SendBackReason != "More detail" || !state.Items["I1"].PlanSentBack {
			t.Fatal(history)
		}
	})
}

func TestPlanningRefreshDoesNotRestoreMergeTierConfirmation(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	items[0].PredictedTier = new(1)
	h.intake(items...)
	tiers, approvers := []int{1}, []string{"team"}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &approvers}))
	proposeWithToken(h, claimGatePlan(h))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	if !h.item("I1").PlanConfirmedTier {
		t.Fatal("approved plan has no tier confirmation")
	}
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Revise criteria"))
	items[0].Intent = "Updated intent"
	items[0].Criteria = []string{"Updated criterion"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	check := func(confirmed bool) {
		t.Helper()
		h.eng.View(func(s *flow.State) {
			it, ws := s.Items["I1"], s.Workstreams["default"]
			kind, allowed := ws.MergeSettings().ApprovalKind(*it, ws.ReviewSettings(), nil, "team[bot]", "Bot", false)
			if it.PlanConfirmedTier != confirmed || !it.SendBackReasonStale || allowed != confirmed || confirmed && kind != "delegate" {
				t.Fatalf("confirmation=%v stale=%v kind=%q allowed=%v, want confirmation=%v", it.PlanConfirmedTier, it.SendBackReasonStale, kind, allowed, confirmed)
			}
		})
	}
	check(false)
	h.eng = h.reload()
	check(false)
	h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	proposeWithToken(h, claimGatePlan(h))
	// A sent-back plan requires human approval even with an automatic plan gate.
	if h.item("I1").PlanConfirmedTier {
		t.Fatal("proposal restored confirmation before approval")
	}
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	check(true)
	h.eng = h.reload()
	check(true)
}

func TestPlanningRefreshExclusions(t *testing.T) {
	for _, scenario := range []string{"run", "proposal", "ask", "approved", "foreign"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1)
			h.intake(items...)
			h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
			switch scenario {
			case "run":
				claimGatePlan(h)
			case "proposal", "approved":
				proposeWithToken(h, claimGatePlan(h))
				if scenario == "approved" {
					h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
				}
			case "ask":
				h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
			case "foreign":
				items[0].ClaimedBy = "other"
			}
			before := h.item("I1")
			items[0].Title, items[0].Intent, items[0].Details = "changed", "changed", "changed"
			items[0].Criteria, items[0].Labels = []string{"changed"}, []string{"changed"}
			result := h.intake(items...)
			wantEventTypes(t, result)
			if !reflect.DeepEqual(before, h.item("I1")) {
				t.Fatal(h.item("I1"))
			}
			if scenario == "foreign" {
				wantNote(t, result, "is claimed by other in the source")
				return
			}
			state := flow.NewState()
			for _, event := range h.eng.EventsAfter(0, 0) {
				if err := state.Apply(event); err != nil {
					t.Fatal(err)
				}
			}
			wantCode(t, state.Apply(flow.Event{Type: flow.EvItemUpdated, Data: json.RawMessage(`{"item_id":"I1","title":"changed"}`)}), flow.CodeConflict)
			if scenario == "ask" {
				h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "CSV"))
				wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
			}
		})
	}
}

func TestPlanningRefreshPreservesOperationalFields(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	items[0] = coveredPRItem()
	items[0].Started = "Active"
	h.intake(items...)
	observeItem(h, 1, observedPR(items[0].PRs[0], "MERGED", h.clock.Now()))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	before := h.item("I1")
	items[0].Title = "changed"
	items[0].PRs, items[0].PRsComplete = nil, false
	items[0].After, items[0].Started = []string{"ACME-2"}, ""
	items[0].Takeover = &flow.Takeover{Assignee: "sam", State: "Active"}
	result := h.intake(items[1], items[0])
	wantNote(t, result, "source names PRs")
	wantNote(t, result, "source changed after")
	after := h.item("I1")
	before.Title = "changed"
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("operational fields changed: before %+v after %+v", before, after)
	}
	result = h.intake(items[1])
	wantNote(t, result, "I1, planning) is no longer in the source")
	if !reflect.DeepEqual(after, h.item("I1")) {
		t.Fatal(h.item("I1"))
	}
}

func TestSendBackRefreshStalenessLifecycle(t *testing.T) {
	for _, scenario := range []string{"planning", "queued", "parked", "restored"} {
		for _, reset := range []string{"decline", "withdraw"} {
			t.Run(scenario+"/"+reset, func(t *testing.T) {
				h := newHarness(t, nil)
				items := sourceItems(1, 2)
				h.intake(items...)
				if scenario == "queued" {
					h.approvedItem("I1", 1)
					h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(1)}))
					h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I2"))
				} else {
					proposeWithToken(h, claimGatePlan(h))
				}
				h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Original reason"))
				if scenario == "parked" || scenario == "restored" {
					h.clock.advance(h.cfg.StallTimeout)
					h.ok(h.eng.Tick(ctx()))
				}
				if scenario != "planning" && h.item("I1").Status != flow.ItemReady {
					t.Fatal(h.item("I1"))
				}
				if scenario == "restored" {
					wantEventTypes(t, h.intake(items[1]), flow.EvItemShelved, flow.EvItemUpdated)
				}
				items[0].Intent = "changed intent only"
				result := h.intake(items...)
				if scenario == "restored" {
					wantEventTypes(t, result, flow.EvItemUpdated, flow.EvItemRestored)
				}
				check := func(stale bool, reason string) {
					t.Helper()
					before := h.item("I1")
					if before.SendBackReasonStale != stale || !before.PlanSentBack || before.SendBackReason != reason {
						t.Fatal(before)
					}
					h.eng = h.reload()
					if !reflect.DeepEqual(before, h.item("I1")) {
						t.Fatal("replay differs")
					}
				}
				check(true, "Original reason")
				items[0].Intent = ""
				wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
				check(true, "Original reason")
				if scenario == "queued" {
					h.ok(h.eng.DropPlan(ctx(), "pat", "", "I2"))
				}
				claim := claimGatePlan(h)
				wantSentBackHistory(h, claim, "Original reason")
				h.eng.View(func(state *flow.State) {
					if history, _ := state.PlanHistoryOf(claim.RunID); !history.SendBackReasonStale {
						t.Fatal(history)
					}
				})
				proposeWithToken(h, claim)
				if reset == "withdraw" {
					h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
				}
				h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "New reason"))
				check(false, "New reason")
			})
		}
	}
}

func TestIntakeRespectsClaimsInTheSource(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	items[1].ClaimedBy = "laptop-b"
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemAdded)
	wantNote(t, result, "ACME-2 is claimed by laptop-b")
	items[0].ClaimedBy = "laptop-b"
	wantEventTypes(t, h.intake(items...), flow.EvItemShelved)
	if it := h.item("I1"); it.Status != flow.ItemShelved || it.ShelvedReason != "claimed" || it.ClaimedBy != "laptop-b" {
		t.Fatal(it)
	}
	wantEventTypes(t, h.intake(items...))
	items[0].ClaimedBy = ""
	wantEventTypes(t, h.intake(items...), flow.EvItemRestored)
	if it := h.item("I1"); it.ClaimedBy != "" || it.ShelvedReason != "" {
		t.Fatal(it)
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	items[0].ClaimedBy = "laptop-b"
	result = h.intake(items...)
	wantEventTypes(t, result)
	wantNote(t, result, "ACME-1 (I1, planning) is claimed by laptop-b")
	result = h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", items))
	wantEventTypes(t, result)
	wantNote(t, result, "ACME-2 is claimed by laptop-b")
}

func TestIntakeIsIdempotentAndReplays(t *testing.T) {
	h := newHarness(t, nil)
	initial := sourceItems(1, 2, 3)
	initial[0].Labels = []string{"old"}
	initial[2].Labels = []string{"shelved"}
	h.intake(initial...)
	h.intake(sourceItems(1, 2)...)
	items := sourceItems(3, 1, 4)
	items[1].Intent = "updated"
	items[0].Labels = []string{"Report", "slow"}
	items[1].Labels = []string{"business"}
	items[2].Labels = []string{"new"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated, flow.EvItemShelved, flow.EvItemRestored, flow.EvItemAdded)
	before := h.eng.EventsAfter(0, 0)
	wantEventTypes(t, h.intake(items...))
	if !reflect.DeepEqual(before, h.eng.EventsAfter(0, 0)) {
		t.Fatal("repeat changed log")
	}
	var state []flow.Item
	for index := 1; index <= 4; index++ {
		state = append(state, h.item(fmt.Sprintf("I%d", index)))
	}
	h.eng = h.reload()
	for index, it := range state {
		if !reflect.DeepEqual(it, h.item(fmt.Sprintf("I%d", index+1))) {
			t.Fatal("replay changed item", it)
		}
	}
}

func TestIntakeRefusesInvalidSourcesAtomically(t *testing.T) {
	h := newHarness(t, nil)
	h.intake(sourceItems(1)...)
	before := h.eng.EventsAfter(0, 0)
	for _, items := range [][]flow.BacklogItem{
		sourceItems(2, 2),
		{{Ref: "ACME-2", Title: "missing owner"}},
		{{Ref: "ACME-2", Title: "bad tier", Owner: "pat", PredictedTier: intp(4)}},
		{{Ref: "ACME-2", Title: "bad slices", Owner: "pat", Slices: []flow.SliceSpec{{Title: "missing repo"}}}},
	} {
		result, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
		wantCode(t, err, flow.CodeInvalid)
		if len(result.Events) != 0 || !reflect.DeepEqual(before, h.eng.EventsAfter(0, 0)) {
			t.Fatal("invalid source changed state")
		}
	}
	_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "missing", sourceItems(2))
	wantCode(t, err, flow.CodeNotFound)
}

func TestIntakeUpdatesAndRestoresPRReferences(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	h.intake(items...)
	items[0].PRs = []string{"ACME/app#12", "acme/app#12"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	if got := h.item("I1").PRs; !reflect.DeepEqual(got, []string{"acme/app#12"}) {
		t.Fatal(got)
	}
	wantEventTypes(t, h.intake(items...))
	h.intake()
	items[0].PRs = []string{"acme/app#13"}
	wantEventTypes(t, h.intake(items...), flow.EvItemRestored)
	h.eng = h.reload()
	if got := h.item("I1").PRs; !reflect.DeepEqual(got, items[0].PRs) {
		t.Fatal(got)
	}
	items[0].PRs = nil
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	if len(h.item("I1").PRs) != 0 {
		t.Fatal(h.item("I1"))
	}
}

func TestIntakePRDifferencesOnlyForActiveItems(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	h.intake(items...)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	items[0].PRs = []string{"acme/app#12"}
	check := func(want string) {
		t.Helper()
		for _, result := range []flow.Result{h.intake(items...), h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", items))} {
			if want == "" {
				if len(result.Notes) != 0 {
					t.Fatal(result)
				}
			} else {
				wantNote(t, result, want)
			}
		}
	}
	check("the source names PRs acme/app#12")
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	check("")
	h = newHarness(t, nil)
	h.intake(items...)
	req := adoption()
	req.ItemID = "I1"
	h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
	items[0].PRs = nil
	check("the source names PRs none")
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I1.1", "abc", true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I1.1"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	if h.item("I1").Status != flow.ItemDone {
		t.Fatal(h.item("I1"))
	}
	check("")
}

func TestIntakeDoesNotReportDirectAdoptionMissing(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.AdoptPR(ctx(), "github", "", adoption()))
	for _, result := range []flow.Result{h.intake(), h.intake(sourceItems(1)...), h.intake(sourceItems(1)...)} {
		if len(result.Notes) != 0 {
			t.Fatal(result)
		}
	}
	h.eng = h.reload()
	if result := h.intake(sourceItems(1)...); len(result.Notes) != 0 {
		t.Fatal(result)
	}
}

func TestIntakeIgnoresPRsAlreadyFollowedByTheItem(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1)
	h.intake(items...)
	h.approvedItemAt("I1", 1, 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	items[0].PRs = []string{"acme/app#10"}
	for _, result := range []flow.Result{h.intake(items...), h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", items))} {
		if len(result.Notes) != 0 || len(result.Events) != 0 {
			t.Fatal(result)
		}
	}
	items[0].PRs = append(items[0].PRs, "acme/app#12")
	wantNote(t, h.intake(items...), "the source names PRs acme/app#10, acme/app#12")
}

func TestIntakeSkipsRefsOfOtherWorkstreams(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ACME-1")
	result := h.intake(sourceItems(1)...)
	wantEventTypes(t, result)
	wantNote(t, result, "ACME-1 is in workstream example; not synced")
	if h.item("I1").Workstream != "example" {
		t.Fatal("item moved")
	}
}

func TestBacklogSyncSkipsForeignClaimsEvenWithRepeatedRefs(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 1, 2)
	items[1].ClaimedBy = "laptop-b"
	result := h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", items))
	wantEventTypes(t, result, flow.EvItemAdded)
	wantNote(t, result, "ACME-1 is claimed by laptop-b")
	if it := h.item("I1"); it.Ref != "ACME-2" || it.Rank != 3 {
		t.Fatal(it)
	}
}
