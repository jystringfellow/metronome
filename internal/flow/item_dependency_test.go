package flow_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func itemDependencyView(h *harness, id string) flow.Slice {
	var view flow.Slice
	h.eng.View(func(s *flow.State) { view = s.SliceView(id) })
	return view
}

func issuedDependencyBrief(h *harness, runID string) api.Brief {
	h.t.Helper()
	service := api.NewService()
	service.Ready(h.eng, h.store)
	request := httptest.NewRequestWithContext(h.t.Context(), http.MethodGet, "/v1/runs/"+runID+"/brief", nil)
	request.Header.Set(api.HeaderActor, "pat")
	response := httptest.NewRecorder()
	service.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		h.t.Fatalf("run brief returned %d: %s", response.Code, response.Body)
	}
	var brief api.Brief
	if err := json.Unmarshal(response.Body.Bytes(), &brief); err != nil {
		h.t.Fatal(err)
	}
	return brief
}

func TestSupersededPlannedDependenciesAreNotActive(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	items[1].Slices = dependencySpecs(nil)
	items[1].Slices[0].AfterItems = []string{"ACME-1"}
	h.intake(items...)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I2", dependencySpecs(nil), ""))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	specs := dependencySpecs(nil)
	specs[0].AfterItems = []string{"ACME-2"}
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, ""))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I2", dependencySpecs(nil), ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I2", nil))
	h.eng = h.reload()
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, ""))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	result := h.intake(items...)
	if strings.Contains(strings.Join(result.Notes, "\n"), "ACME-2 (I2) does not wait on ACME-1") || len(itemDependencyView(h, "I2.1").ItemDependencies) != 0 {
		t.Fatal(result)
	}
}

func TestReturningMissingPredecessorRestoresBeforeSuccessor(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready, cfg.Limits.ReadyRefillBelow = 1, 1 })
	h.intake(sourceItems(1)...)
	h.intake()
	items := sourceItems(2, 1)
	items[0].After = []string{"ACME-1"}
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemRestored)
	if h.item("I1").Status != flow.ItemReady || strings.Contains(strings.Join(result.Notes, "\n"), "left the source") {
		t.Fatal(result, h.item("I1"))
	}
	h.approvedItemAt("I1", 1, 1)
	wantEventTypes(t, h.intake(items...), flow.EvItemAdded)
	h.approvedItemAt("I2", 1, 1)
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
	wantCode(t, err, flow.CodeConflict)
}

func TestRestoredPredecessorDoesNotMakeActiveSliceWait(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	items[1].After = []string{"ACME-1"}
	h.intake(items...)
	h.approvedItemAt("I2", 1, 1)
	h.intake(items[1:]...)
	h.claim("laptop")
	h.intake(items...)
	check := func(status flow.SliceStatus) {
		t.Helper()
		view := itemDependencyView(h, "I2.1")
		if view.Status != status || len(view.WaitsOnItems) != 0 || len(view.ItemDependencies) != 1 || !view.ItemDependencies[0].Waiting {
			t.Fatal(view)
		}
	}
	check(flow.SliceRunning)
	h.toReview("I2.1")
	check(flow.SliceInReview)
	h.ok(h.eng.PRApproved(ctx(), "github", "", "I2.1", "sha-I2.1", "rev"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", ""))
	check(flow.SliceMerged)
}

func TestSourceEditsToHeldDependenciesDoNotPreventIntake(t *testing.T) {
	for _, syncOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(syncOnly), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2, 3)
			items[1].After = []string{"ACME-1"}
			h.intake(items[:2]...)
			if !syncOnly {
				h.approvedItemAt("I1", 1, 1)
				h.approvedItemAt("I2", 1, 1)
			}
			items[0].After = []string{"ACME-2", "ACME-9"}
			items[1].After = nil
			var result flow.Result
			if syncOnly {
				result = h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", items))
			} else {
				result = h.intake(items...)
				wantNote(t, result, "the source changed after; intake updates after only on Ready items")
			}
			wantEventTypes(t, result, flow.EvItemAdded)
			if len(h.item("I1").After) != 0 || !reflect.DeepEqual(h.item("I2").After, []string{"ACME-1"}) || strings.Contains(strings.Join(result.Notes, "\n"), "lists after ACME-9") || h.item("I3").Ref != "ACME-3" {
				t.Fatal(result)
			}
		})
	}
}

func TestShelvedItemAfterIsInactiveUntilRestored(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(2, 1, 3, 4)
	items[1].After = []string{"ACME-2"}
	h.intake(items[:3]...)
	items[1].ClaimedBy = "pat"
	h.intake(items[:3]...)
	items[0].After = []string{"ACME-1"}
	items[1].After = []string{"ACME-4"}
	items[1].ClaimedBy = ""
	items[3].ClaimedBy = "pat"
	h.intake(items...)
	if h.item("I2").Status != flow.ItemShelved || !reflect.DeepEqual(h.item("I1").After, []string{"ACME-1"}) {
		t.Fatal(h.item("I2"), h.item("I1"))
	}
	h.eng = h.reload()
	h.approvedItemAt("I3", 1, 1)
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", items[:1]))
	h.intake(items[:1]...)
	items[1].After = []string{"ACME-2"}
	_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items[:2])
	wantCode(t, err, flow.CodeInvalid)
}

func TestIntakeKeepsAbsentReleasingPredecessor(t *testing.T) {
	for _, shelved := range []bool{false, true} {
		t.Run(fmt.Sprintf("shelved=%t", shelved), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].After = []string{"ACME-1"}
			h.intake(items...)
			if shelved {
				h.intake(items[:1]...)
			}
			h.approvedItemAt("I1", 1, 2)
			h.claim("laptop")
			h.mergeDependency("I1.1")
			h.intake(sourceItems(2)...)
			h.eng = h.reload()
			h.approvedItemAt("I2", 1, 1)
			_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
			wantCode(t, err, flow.CodeConflict)
			if !strings.Contains(err.Error(), "item ACME-1 (I1, releasing)") {
				t.Fatal(err)
			}
			h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
			h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
		})
	}
}

func TestAbsentReadyOrClaimedPredecessorIsNotKept(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		for _, adopting := range []bool{false, true} {
			t.Run(fmt.Sprintf("claimed=%t/adopting=%t", claimed, adopting), func(t *testing.T) {
				h := newHarness(t, nil)
				items := sourceItems(1, 2)
				items[1].After = []string{"ACME-1"}
				h.intake(items...)
				event := flow.EvItemShelved
				if claimed {
					items[0].ClaimedBy = "pat"
					h.intake(items...)
					event = flow.EvItemUnlisted
				}
				items[1].After = nil
				if adopting {
					items[1].PRs = []string{"acme/app#7"}
				}
				result := h.intake(items[1:]...)
				wantEventTypes(t, result, event, flow.EvItemUpdated)
				if predecessor, successor := h.item("I1"), h.item("I2"); predecessor.Status != flow.ItemShelved || predecessor.ShelvedReason != "missing" || len(successor.After) != 0 || !reflect.DeepEqual(successor.PRs, items[1].PRs) {
					t.Fatal(predecessor, successor)
				}
				if strings.Contains(strings.Join(result.Notes, "\n"), "does not wait on ACME-1") {
					t.Fatal(result)
				}
				wantEventTypes(t, h.intake(items[1:]...))
			})
		}
	}
}

func TestAdoptingSuccessorDoesNotFailOnAbsentHeldPredecessor(t *testing.T) {
	for _, shelved := range []bool{false, true} {
		t.Run(fmt.Sprintf("shelved=%t", shelved), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].After = []string{"ACME-1"}
			h.intake(items...)
			if shelved {
				h.intake(items[:1]...)
			}
			h.approvedItemAt("I1", 1, 2)
			h.claim("laptop")
			h.mergeDependency("I1.1")
			items[1].After = nil
			items[1].PRs = []string{"acme/app#7"}
			result := h.intake(items[1:]...)
			if shelved {
				wantEventTypes(t, result, flow.EvItemRestored)
			} else {
				wantEventTypes(t, result, flow.EvItemUpdated)
			}
			if successor := h.item("I2"); successor.Status != flow.ItemReady || len(successor.After) != 0 || !reflect.DeepEqual(successor.PRs, items[1].PRs) {
				t.Fatal(successor)
			}
			wantNote(t, result, "ACME-2 names PRs; after ACME-1 is not kept")
		})
	}
}

func TestShelvingAReadyItemDoesNotCreateAFalseCycle(t *testing.T) {
	for _, reason := range []string{"missing", "claimed"} {
		t.Run(reason, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[0].After = []string{"ACME-2"}
			h.intake(items...)
			items[1].After = []string{"ACME-1"}
			if reason == "missing" {
				h.intake(items[1:]...)
			} else {
				items[0].ClaimedBy = "pat"
				h.intake(items...)
			}
			if predecessor, successor := h.item("I2"), h.item("I1"); predecessor.Ref != "ACME-1" || successor.Ref != "ACME-2" || predecessor.Status != flow.ItemShelved || predecessor.ShelvedReason != reason || !reflect.DeepEqual(successor.After, items[1].After) {
				t.Fatal(predecessor, successor)
			}
		})
	}
}

func TestNewSuccessorWaitsForAbsentReleasingPredecessor(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready, cfg.Limits.ReadyRefillBelow = 1, 1 })
	items := sourceItems(1, 2)
	items[1].After = []string{"ACME-1"}
	wantEventTypes(t, h.intake(items...), flow.EvItemAdded)
	h.approvedItemAt("I1", 1, 2)
	h.claim("laptop")
	h.mergeDependency("I1.1")
	wantEventTypes(t, h.intake(items[1:]...), flow.EvItemAdded)
	if !reflect.DeepEqual(h.item("I2").After, items[1].After) {
		t.Fatal(h.item("I2"))
	}
	h.approvedItemAt("I2", 1, 1)
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "item ACME-1 (I1, releasing)") {
		t.Fatal(err)
	}
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
}

func TestIntakeDoesNotReportClosedOrOmittedHeldDependenciesAsEdits(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ACME-8")
	items := sourceItems(1, 2)
	items[1].After = []string{"ACME-1", "ACME-8", "ACME-9"}
	h.intake(items...)
	h.approvedItemAt("I2", 1, 1)
	h.approvedItemAt("I3", 1, 1)
	h.claim("laptop")
	h.mergeDependency("I2.1")
	items[1].After = items[1].After[1:]
	result := h.intake(items[1:]...)
	if strings.Contains(strings.Join(result.Notes, "\n"), "source changed after") {
		t.Fatal(result.Notes)
	}
}

func TestIntakeIgnoresUnappliedSliceDependencyEdits(t *testing.T) {
	for _, shelved := range []bool{false, true} {
		t.Run(fmt.Sprint(shelved), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[0].Slices = dependencySpecs(nil)
			items[1].After = []string{"ACME-1"}
			h.intake(items...)
			if shelved {
				h.intake(items[1:]...)
			}
			items[0].Slices = dependencySpecs(nil)
			items[0].Slices[0].AfterItems = []string{"ACME-2", "ACME-9"}
			result := h.intake(items...)
			wantNote(t, result, "the source changed value, tier or slices")
			if len(h.item("I1").PlannedSlices[0].AfterItems) != 0 || strings.Contains(strings.Join(result.Notes, "\n"), "lists after ACME-9") || h.item("I1").Status != flow.ItemReady {
				t.Fatal(result, h.item("I1"))
			}
		})
	}
}

func TestStoredPlannedDependenciesStillPreventCycles(t *testing.T) {
	for _, shelved := range []bool{false, true} {
		t.Run(fmt.Sprint(shelved), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].Slices = dependencySpecs(nil)
			items[1].Slices[0].AfterItems = []string{"ACME-1"}
			h.intake(items...)
			if shelved {
				h.intake(items[:1]...)
			}
			items[0].After = []string{"ACME-2"}
			items[1].Slices = dependencySpecs(nil)
			_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
			wantCode(t, err, flow.CodeInvalid)
		})
	}
}

func TestIntakeIgnoresDependencyEditsOnTerminalAndForeignItems(t *testing.T) {
	h := newHarness(t, nil)
	h.intake(sourceItems(1, 2)...)
	h.approvedItemAt("I1", 1, 1)
	h.claim("laptop")
	h.mergeDependency("I1.1")
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I2"))
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ACME-3")
	items := sourceItems(1, 2, 3, 4)
	for index := range items[:3] {
		items[index].After = []string{"ACME-9"}
		items[index].Slices = dependencySpecs(nil)
		items[index].Slices[0].AfterItems = []string{"ACME-8"}
	}
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemAdded)
	if strings.Contains(strings.Join(result.Notes, "\n"), "lists after") || h.item("I4").Ref != "ACME-4" {
		t.Fatal(result)
	}
}

func TestSourceAdoptionWithPredecessorDoesNotPreventIntake(t *testing.T) {
	h := newHarness(t, nil)
	issues := []github.Issue{{Number: 1, Title: "Library"}, {Number: 2, Title: "Adopt", Body: "After: #1"}, {Number: 3, Title: "Other work"}}
	items, notes, err := github.IssueBacklogWithNotes("acme/app", "pat", issues, nil, github.IssueOptions{Linked: map[int][]string{2: {"acme/app#7"}}})
	if err != nil || len(notes) != 1 {
		t.Fatal(items, notes, err)
	}
	wantEventTypes(t, h.intake(items...), flow.EvItemAdded, flow.EvItemAdded, flow.EvItemAdded)
	if !reflect.DeepEqual(h.item("I2").PRs, []string{"acme/app#7"}) || len(h.item("I2").After) != 0 || h.item("I3").Ref != "acme/app#3" {
		t.Fatal(h.item("I2"), h.item("I3"))
	}
}

func TestASliceWaitsUntilTheItemsItNamesAreDone(t *testing.T) {
	for _, tier := range []int{1, 2} {
		t.Run(fmt.Sprint(tier), func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].After = []string{"ACME-1"}
			h.intake(items...)
			h.approvedItemAt("I1", 1, tier)
			h.approvedItemAt("I2", 1, 1)
			checkWaiting := func(status flow.ItemStatus) {
				t.Helper()
				before := len(h.eng.EventsAfter(0, 0))
				_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
				wantCode(t, err, flow.CodeConflict)
				if !strings.Contains(err.Error(), fmt.Sprintf("item ACME-1 (I1, %s) to be done", status)) {
					t.Fatal(err)
				}
				if len(h.eng.EventsAfter(0, 0)) != before {
					t.Fatal("waiting claim wrote events")
				}
				view := itemDependencyView(h, "I2.1")
				if !reflect.DeepEqual(view.WaitsOnItems, []string{"ACME-1"}) || len(view.ItemDependencies) != 1 || !view.ItemDependencies[0].Waiting {
					t.Fatal(view)
				}
			}
			checkWaiting(flow.ItemExecuting)
			if got := h.claim("laptop"); got.SliceID != "I1.1" {
				t.Fatal(got)
			}
			_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "")
			wantCode(t, err, flow.CodeNoWork)
			if !strings.Contains(err.Error(), "I2.1 waits on item ACME-1 to be done") {
				t.Fatal(err)
			}
			before := itemDependencyView(h, "I2.1")
			h.eng = h.reload()
			if !reflect.DeepEqual(before, itemDependencyView(h, "I2.1")) {
				t.Fatal("replay changed dependencies")
			}
			h.mergeDependency("I1.1")
			if tier == 2 {
				checkWaiting(flow.ItemReleasing)
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
			}
			h.eng = h.reload()
			view := itemDependencyView(h, "I2.1")
			if len(view.WaitsOnItems) != 0 || view.ItemDependencies[0].Status != flow.ItemDone || view.ItemDependencies[0].Waiting {
				t.Fatal(view)
			}
			if got := h.claim("laptop"); got.SliceID != "I2.1" {
				t.Fatal(got)
			}
		})
	}
}

func TestSliceItemDependenciesAffectOnlyThatSlice(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	specs := dependencySpecs(nil, []int{1})
	specs[1].AfterItems = []string{"ACME-1"}
	h.planWith("I2", specs)
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.2")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "I2.1 (queued) to merge and on item ACME-1 (I1, ready) to be done") {
		t.Fatal(err)
	}
	if got := h.claim("laptop"); got.SliceID != "I2.1" {
		t.Fatal(got)
	}
}

func TestApprovedDigestSliceRequiresBothPrerequisites(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	specs := dependencySpecs(nil, []int{1})
	specs[1].AfterItems = []string{"ACME-1"}
	h.planWith("I2", specs)
	assertBlocked := func(contains string) {
		t.Helper()
		_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.2")
		wantCode(t, err, flow.CodeConflict)
		if !strings.Contains(err.Error(), contains) {
			t.Fatal(err)
		}
	}
	if view := itemDependencyView(h, "I2.2"); !reflect.DeepEqual(view.AfterItems, specs[1].AfterItems) || len(view.ItemDependencies) != 1 || view.ItemDependencies[0].ItemID != "I1" {
		t.Fatalf("approved plan did not bind item dependency: %+v", view)
	}
	assertBlocked("I2.1 (queued) to merge and on item")
	if claim := h.claim("laptop"); claim.SliceID != "I1.1" {
		t.Fatal(claim)
	}
	h.mergeDependency("I1.1")
	assertBlocked("I2.1 (queued) to merge and on item ACME-1 (I1, releasing)")
	if claim := h.claim("laptop"); claim.SliceID != "I2.1" {
		t.Fatal(claim)
	}
	h.mergeDependency("I2.1")
	assertBlocked("item ACME-1 (I1, releasing) to be done")
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.eng = h.reload()
	claim := h.claim("laptop")
	if claim.SliceID != "I2.2" {
		t.Fatal(claim)
	}
	view := itemDependencyView(h, claim.SliceID)
	brief := api.ExecutionBrief(claim, view, []flow.Slice{h.slice("I2.1")}, h.item("I2"), flow.SliceHistory{})
	if deps := brief.Slice.ItemDependencies; len(deps) != 1 || deps[0].ItemID != "I1" || deps[0].Status != flow.ItemDone || deps[0].Reason != "" {
		t.Fatalf("claim brief did not resolve item dependency: %+v", brief.Slice)
	}
	if len(brief.Slice.After) != 1 || brief.Slice.After[0].Status != flow.SliceMerged {
		t.Fatalf("claim brief did not resolve positional dependency: %+v", brief.Slice)
	}
}

func TestApprovedDigestSliceWaitsForSiblingAfterItemRelease(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	specs := dependencySpecs(nil, []int{1})
	specs[1].AfterItems = []string{"ACME-1"}
	h.planWith("I2", specs)
	if claim := h.claim("laptop"); claim.SliceID != "I1.1" {
		t.Fatal(claim)
	}
	h.mergeDependency("I1.1")
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.eng = h.reload()
	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.2")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "I2.1 (queued) to merge") {
		t.Fatal(err)
	}
	if claim := h.claim("laptop"); claim.SliceID != "I2.1" {
		t.Fatal(claim)
	}
	_, err = h.eng.Claim(ctx(), "pat", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoWork)
	h.mergeDependency("I2.1")
	h.eng = h.reload()
	if claim, ok := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.2"))); !ok || claim.SliceID != "I2.2" {
		t.Fatal(claim)
	}
}

func TestApprovedSliceNotesDoNotInstallAnItemDependency(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	specs := dependencySpecs(nil, []int{1})
	specs[1].Notes = `after_items: ["ACME-1"]`
	h.planWith("I2", specs)

	_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.2")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "I2.1 (queued) to merge") {
		t.Fatalf("positional dependency did not block the claim: %v", err)
	}
	h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.1"))
	h.mergeDependency("I1.1")
	h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
	h.mergeDependency("I2.1")
	h.eng = h.reload()
	if upstream := h.item("I1"); upstream.Status != flow.ItemReleasing {
		t.Fatalf("upstream must still be releasing: %s", upstream.Status)
	}
	for _, requested := range []string{"I2.2", ""} {
		claim, ok := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", requested)))
		if !ok || claim.SliceID != "I2.2" {
			t.Fatalf("missing structured edge should leave the slice claimable (requested %q): %+v", requested, claim)
		}
		h.eng = h.reload()
		issued := issuedDependencyBrief(h, claim.RunID)
		if issued.Claim.RunID != claim.RunID || issued.Slice.Notes != specs[1].Notes ||
			issued.Slice.ItemDependencies == nil || len(issued.Slice.ItemDependencies) != 0 ||
			len(issued.Slice.After) != 1 || issued.Slice.After[0].SliceID != "I2.1" || issued.Slice.After[0].Status != flow.SliceMerged {
			t.Fatalf("issued brief should show the merged sibling and notes, but an empty item_dependencies array (requested %q): %+v", requested, issued.Slice)
		}
		h.ok(h.eng.ReleaseRun(ctx(), "pat", "", claim.RunID))
		h.eng = h.reload()
	}
}

func TestSliceItemDependencyCorrectionThroughApprovedAmend(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		claimedOnce bool
		dropClaim   bool
	}{
		{name: "unclaimed slice can be amended"},
		{name: "an active claim cannot be amended", claimedOnce: true},
		{name: "dropping a claim does not make the slice replaceable", claimedOnce: true, dropClaim: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(2)
			h.approvedItemAt("I2", 1, 2)
			specs := dependencySpecs(nil, []int{1}, []int{2})
			specs[1].Notes = `after_items: ["ACME-2"]`
			decisions := []flow.PlanDecision{{Question: "What release must precede slice 2?", Assumed: "None", Affects: []int{2}}}
			h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
			h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", specs, decisions, ""))
			h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
			h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.1"))
			h.mergeDependency("I1.1")
			h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
			h.mergeDependency("I2.1")
			if view := itemDependencyView(h, "I1.2"); len(view.ItemDependencies) != 0 || len(view.WaitsOn) != 0 || h.item("I2").Status != flow.ItemReleasing {
				t.Fatalf("fixture needs a merged sibling and only a prose dependency on an unreleased item: %+v", view)
			}
			var activeRun string
			var issuedSlice api.BriefSlice
			if scenario.claimedOnce {
				claimed, ok := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.2")))
				if !ok {
					t.Fatal("prose must not block the claim")
				}
				if scenario.dropClaim {
					h.ok(h.eng.ReleaseRun(ctx(), "pat", "", claimed.RunID))
				} else {
					activeRun = claimed.RunID
					issuedSlice = issuedDependencyBrief(h, activeRun).Slice
					if issuedSlice.ItemDependencies == nil || len(issuedSlice.ItemDependencies) != 0 ||
						len(issuedSlice.After) != 1 || issuedSlice.After[0].Status != flow.SliceMerged {
						t.Fatalf("expected the merged sibling but no structured item dependency in the issued brief: %+v", issuedSlice)
					}
				}
			}
			decideAmend(h, "", 1, "ACME-2")
			if scenario.claimedOnce {
				h.eng = h.reload()
				if h.item("I1").Amend != nil || len(itemDependencyView(h, "I1.2").ItemDependencies) != 0 {
					t.Fatal("an answer change must not rewrite the prerequisites of a previously claimed slice")
				}
				if run := h.slice("I1.2").RunID; run != activeRun {
					t.Fatalf("an answer change replaced or cleared the claim: got %q, want %q", run, activeRun)
				}
				if activeRun != "" {
					if brief := issuedDependencyBrief(h, activeRun); !reflect.DeepEqual(brief.Slice, issuedSlice) {
						t.Fatalf("an answer change rewrote the issued slice: before=%+v after=%+v", issuedSlice, brief.Slice)
					}
				}
				return
			}
			first, unrelated := h.slice("I1.1"), h.slice("I1.3")
			plan, result := claimAmend(h, "planner", "", "I1")
			replacement := specs[1]
			replacement.Replaces = 2
			replacement.AfterItems = []string{"ACME-2"}
			h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", plan.RunID, "I1", []flow.SliceSpec{replacement}))
			if len(itemDependencyView(h, "I1.2").ItemDependencies) != 0 {
				t.Fatal("a proposed patch must not install a dependency before approval")
			}
			revision := h.item("I1").Amend.Revision
			h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
			h.eng = h.reload()
			if !reflect.DeepEqual(h.slice("I1.1"), first) || !reflect.DeepEqual(h.slice("I1.3"), unrelated) {
				t.Fatal("amending a dependency changed another slice")
			}
			view := itemDependencyView(h, "I1.2")
			if deps := view.ItemDependencies; len(deps) != 1 || deps[0].ItemID != "I2" || deps[0].Workstream != view.Workstream || deps[0].Status != flow.ItemReleasing || !deps[0].Waiting {
				t.Fatalf("board projection did not resolve the amended dependency: %+v", deps)
			}
			_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.2")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.Claim(ctx(), "pat", "", "laptop", "", "")
			wantCode(t, err, flow.CodeNoWork)
			h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I2"))
			h.eng = h.reload()
			claim := h.claim("laptop")
			if claim.SliceID != "I1.2" {
				t.Fatal(claim)
			}
			h.eng = h.reload()
			brief := issuedDependencyBrief(h, claim.RunID)
			if deps := brief.Slice.ItemDependencies; len(deps) != 1 || deps[0].Ref != "ACME-2" || deps[0].Status != flow.ItemDone ||
				len(brief.Slice.After) != 1 || brief.Slice.After[0].SliceID != "I1.1" || brief.Slice.After[0].Status != flow.SliceMerged {
				t.Fatalf("fresh execution brief did not prove both prerequisites: %+v", brief.Slice)
			}
		})
	}
}

func TestApprovedSliceItemDependencyWaitsForRelease(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	specs := dependencySpecs(nil)
	specs[0].AfterItems = []string{"ACME-1"}
	h.planWith("I2", specs)

	assertBlocked := func(status flow.ItemStatus) {
		t.Helper()
		_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
		wantCode(t, err, flow.CodeConflict)
		if !strings.Contains(err.Error(), fmt.Sprintf("item ACME-1 (I1, %s) to be done", status)) {
			t.Fatal(err)
		}
	}
	assertBlocked(flow.ItemExecuting)
	if got := h.claim("laptop"); got.SliceID != "I1.1" {
		t.Fatal(got)
	}
	h.mergeDependency("I1.1")
	h.eng = h.reload()
	assertBlocked(flow.ItemReleasing)
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	view := itemDependencyView(h, "I2.1")
	if deps := view.ItemDependencies; len(deps) != 1 || deps[0].ItemID != "I1" || deps[0].Status != flow.ItemDone || deps[0].Waiting {
		t.Fatal(view)
	}
	h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
}

func TestItemDependencyReleaseWhenTargetLeaves(t *testing.T) {
	for _, scenario := range []string{"dropped", "missing", "claimed then missing"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].After = []string{"ACME-1"}
			h.intake(items...)
			h.approvedItemAt("I2", 1, 1)
			reason := "left the source"
			switch scenario {
			case "dropped":
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
				reason = "dropped"
			case "claimed then missing":
				items[0].ClaimedBy = "pat"
				h.intake(items...)
				_, err := h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1")
				wantCode(t, err, flow.CodeConflict)
				if !strings.Contains(err.Error(), "shelved: claimed by pat in the source") {
					t.Fatal(err)
				}
				result := h.intake(items[1:]...)
				wantEventTypes(t, result, flow.EvItemUnlisted)
				wantNote(t, result, "ACME-2 (I2) does not wait on ACME-1: left the source")
			case "missing":
				h.intake(items[1:]...)
			}
			h.eng = h.reload()
			view := itemDependencyView(h, "I2.1")
			if len(view.WaitsOnItems) != 0 || view.ItemDependencies[0].Reason != reason {
				t.Fatal(view)
			}
			result := h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I2.1"))
			wantNote(t, result, "I2.1 does not wait on ACME-1: "+reason)
		})
	}
}

func TestItemDependencyCarryAndDeferral(t *testing.T) {
	for _, room := range []int{1, 2} {
		t.Run(fmt.Sprint(room), func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready = room; cfg.Limits.ReadyRefillBelow = room })
			items := sourceItems(2, 1)
			items[0].After = []string{"ACME-1", "ACME-9"}
			result := h.intake(items...)
			wantNote(t, result, "ACME-2 lists after ACME-9, which is not in the source or Metronome; not waited on")
			if h.item("I1").Ref != "ACME-1" || h.item("I1").Rank != 2 {
				t.Fatal(h.item("I1"))
			}
			if room == 1 {
				wantNote(t, result, "1 source items wait for Ready room")
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
				h.intake(items...)
			}
			if it := h.item("I2"); it.Rank != 1 || !reflect.DeepEqual(it.After, []string{"ACME-1"}) {
				t.Fatal(it)
			}
		})
	}
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ACME-1")
	items := sourceItems(2, 3)
	items[0].After = []string{"ACME-1", "ACME-3"}
	items[1].ClaimedBy = "pat"
	result := h.intake(items...)
	wantEventTypes(t, result)
	wantNote(t, result, "which is in workstream example; not waited on")
	wantNote(t, result, "ACME-2 waits for ACME-3 to enter Metronome first, claimed by pat in the source")
}

func TestItemDependencyValidationAndReadyUpdates(t *testing.T) {
	h := newHarness(t, nil)
	items := sourceItems(1, 2)
	for _, refs := range [][]string{{"ACME-1"}, {"ACME-2", "ACME-2"}, {" "}, {" ACME-2"}, make([]string, 21)} {
		items[0].After = refs
		_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
		wantCode(t, err, flow.CodeInvalid)
	}
	items[0].After = []string{"ACME-2"}
	items[1].After = []string{"ACME-1"}
	_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
	wantCode(t, err, flow.CodeInvalid)
	items[1].After = nil
	items[0].PRs = []string{"acme/app#7"}
	_, err = h.eng.SyncBacklog(ctx(), "pat", "", "", items)
	wantCode(t, err, flow.CodeInvalid)
	items[0].PRs = nil
	items[0].After = nil
	items[1].After = nil
	h.intake(items...)
	items[1].After = []string{"ACME-1"}
	wantEventTypes(t, h.intake(items...), flow.EvItemUpdated)
	items[0].After = []string{"ACME-2"}
	_, err = h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
	wantCode(t, err, flow.CodeInvalid)
	items[0].After = nil
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	specs := dependencySpecs(nil)
	for _, ref := range []string{"ACME-2", "ACME-9"} {
		specs[0].AfterItems = []string{ref}
		_, err = h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, "")
		wantCode(t, err, flow.CodeInvalid)
	}
	h.approvedItemAt("I2", 1, 1)
	items[1].After = nil
	result := h.intake(items...)
	wantNote(t, result, "source changed after; intake updates after only on Ready items")
	if !reflect.DeepEqual(h.item("I2").After, []string{"ACME-1"}) {
		t.Fatal(h.item("I2"))
	}
}

func TestLogsWithoutItemDependenciesReplayUnchanged(t *testing.T) {
	h := newHarness(t, nil)
	var events []flow.Event
	for number := 1; number <= 2; number++ {
		itemID := fmt.Sprintf("I%d", number)
		payloads := []struct{ kind, data string }{
			{flow.EvItemAdded, fmt.Sprintf(`{"item_id":%q,"ref":"ACME-%d","title":"example","owner":"pat","predicted_tier":1,"rank":%d}`, itemID, number, number)},
			{flow.EvItemUpdated, fmt.Sprintf(`{"item_id":%q,"title":"updated","rank":%d}`, itemID, number)},
			{flow.EvPlanStarted, fmt.Sprintf(`{"item_id":%q}`, itemID)},
			{flow.EvPlanProposed, fmt.Sprintf(`{"item_id":%q,"slices":[{"title":"example","repo":"acme/app"}]}`, itemID)},
			{flow.EvPlanApproved, fmt.Sprintf(`{"item_id":%q,"confirmed_tier":1,"slice_ids":[%q]}`, itemID, itemID+".1")},
		}
		for index, payload := range payloads {
			events = append(events, flow.Event{ID: fmt.Sprintf("legacy-%s-%d", itemID, index), Type: payload.kind, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(payload.data)})
		}
	}
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	if got := itemDependencyView(h, "I1.1"); len(got.ItemDependencies) != 0 {
		t.Fatal(got)
	}
	if got := h.claim("laptop"); got.SliceID != "I1.1" {
		t.Fatal(got)
	}
}

func TestItemDependencyResolution(t *testing.T) {
	for _, scenario := range []struct {
		status      flow.ItemStatus
		shelved, ws string
		waiting     bool
		reason      string
	}{
		{flow.ItemReady, "", "default", true, ""}, {flow.ItemPlanning, "", "default", true, ""}, {flow.ItemExecuting, "", "default", true, ""}, {flow.ItemAwaitingRelease, "", "default", true, ""}, {flow.ItemReleasing, "", "default", true, ""}, {flow.ItemDone, "", "default", false, ""}, {flow.ItemDropped, "", "default", false, "dropped"}, {flow.ItemShelved, "claimed", "default", true, "claimed by pat in the source"}, {flow.ItemShelved, "missing", "default", false, "left the source"}, {flow.ItemReady, "", "example", false, "in workstream example"}, {"", "", "", false, "not in Metronome"},
	} {
		t.Run(string(scenario.status)+scenario.shelved+scenario.ws, func(t *testing.T) {
			s := flow.NewState()
			s.Workstreams["example"] = &flow.Workstream{Name: "example"}
			add := func(id, ref, ws string, after []string) {
				data, err := json.Marshal(map[string]any{"item_id": id, "ref": ref, "workstream": ws, "after": after})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Apply(flow.Event{ID: id, Type: flow.EvItemAdded, Data: data}); err != nil {
					t.Fatal(err)
				}
			}
			add("I2", "ACME-2", "default", []string{"ACME-1"})
			if scenario.status != "" {
				add("I1", "ACME-1", scenario.ws, nil)
				target := s.Items["I1"]
				target.Status, target.ShelvedReason, target.ClaimedBy = scenario.status, scenario.shelved, "pat"
			}
			deps := s.ItemDependenciesOf("I2")
			if len(deps) != 1 || deps[0].Waiting != scenario.waiting || deps[0].Reason != scenario.reason || deps[0].Status != scenario.status {
				t.Fatal(deps)
			}
		})
	}
}
