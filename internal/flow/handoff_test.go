package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func handoffPlan(h *harness, actor, runner, item string) flow.PlanClaim {
	h.t.Helper()
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), actor, "", runner, "", item)))
	if !ok {
		h.t.Fatal("missing plan claim")
	}
	return claim
}

func handoffRun(h *harness, id string) flow.Run {
	h.t.Helper()
	var out flow.Run
	h.eng.View(func(s *flow.State) { out = *s.Runs[id] })
	return out
}

func TestHandoffConditionedReplay(t *testing.T) {
	for _, releaseOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(releaseOnly), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(2)
			run := handoffPlan(h, "pat", "laptop", "I1")
			h.ok(h.eng.Assign(ctx(), "pat", "", "I2", "laptop"))
			items, note := []string{"I2", "I1"}, "pushed branch"
			if releaseOnly {
				original := h.ok(h.eng.HandOff(ctx(), "pat", "legacy", "laptop", "cloud", "", "", false))
				for _, ev := range original.Events {
					if strings.Contains(string(ev.Data), `"request"`) {
						t.Fatal(ev)
					}
				}
				_, err := h.eng.HandOffExpected(ctx(), "pat", "legacy", "laptop", "cloud", "", "", false, &flow.HandoffExpected{Items: items})
				wantCode(t, err, flow.CodeConflict)
				items, note = nil, ""
			}
			before := h.eng.LastSeq()
			preview, err := h.eng.PreviewHandoff(ctx(), "pat", "laptop", "cloud", "", true)
			if err != nil || len(preview.Items) != len(items) || len(preview.Runs) != 1 || preview.Runs[0].ID != run.RunID || h.eng.LastSeq() != before ||
				(!releaseOnly && (preview.Items[0].Assignment != nil || preview.Items[1].Assignment.Runner != "laptop")) {
				t.Fatalf("preview: %+v, %v", preview, err)
			}
			expected := &flow.HandoffExpected{Items: items, Runs: []string{run.RunID}}
			first := h.ok(h.eng.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", note, true, expected))
			if first.Duplicate || len(first.Events) != len(items)+1 || !handoffRun(h, run.RunID).Closed {
				t.Fatal(first)
			}
			for _, ev := range first.Events {
				var payload struct {
					HandoffID string `json:"handoff_id"`
					Request   struct {
						From, To, Workstream, Note string
						ReleaseRunning             bool `json:"release_running"`
						Expected                   flow.HandoffExpected
					}
				}
				if err := json.Unmarshal(ev.Data, &payload); err != nil || payload.HandoffID != "H1" || payload.Request.From != "laptop" ||
					payload.Request.To != "cloud" || payload.Request.Note != note || payload.Request.Workstream != "" || !payload.Request.ReleaseRunning ||
					!slices.Equal(payload.Request.Expected.Items, slices.Sorted(slices.Values(items))) || !slices.Equal(payload.Request.Expected.Runs, expected.Runs) {
					t.Fatalf("binding: %s (%v)", ev.Data, err)
				}
			}
			for _, engine := range []*flow.Engine{h.eng, h.reload()} {
				retry := h.ok(engine.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", note, true,
					&flow.HandoffExpected{Items: slices.Sorted(slices.Values(items)), Runs: expected.Runs}))
				if !retry.Duplicate || !reflect.DeepEqual(retry.Events, first.Events) {
					t.Fatal(retry)
				}
				for _, test := range []struct {
					from, to, stream, note string
					release                bool
					set                    *flow.HandoffExpected
				}{
					{"desk", "cloud", "", note, true, expected}, {"laptop", "desk", "", note, true, expected},
					{"laptop", "cloud", "default", note, true, expected}, {"laptop", "cloud", "", "different", true, expected},
					{"laptop", "cloud", "", note, false, expected},
					{"laptop", "cloud", "", note, true, &flow.HandoffExpected{Items: items}},
					{"laptop", "cloud", "", note, true, &flow.HandoffExpected{Items: append(slices.Clone(items), "I99"), Runs: expected.Runs}},
				} {
					_, err := engine.HandOffExpected(ctx(), "pat", "move", test.from, test.to, test.stream, test.note, test.release, test.set)
					wantCode(t, err, flow.CodeConflict)
				}
				if legacy := h.ok(engine.HandOff(ctx(), "pat", "move", "other", "desk", "", "", false)); !legacy.Duplicate {
					t.Fatal(legacy)
				}
				_, err := engine.TakeBackExpected(ctx(), "pat", "move", "H1", &flow.TakeBackExpected{})
				wantCode(t, err, flow.CodeConflict)
				engine.View(func(state *flow.State) {
					if len(state.Handoffs) != 1 {
						t.Fatal(state.Handoffs)
					}
				})
			}
			previewBack, err := h.eng.PreviewTakeBack(ctx(), "pat", "H1")
			if err != nil || len(previewBack.Items) != 2 || previewBack.Items[0].Restored != nil || previewBack.Items[1].Restored.Runner != "laptop" {
				t.Fatalf("take-back preview: %+v (%v)", previewBack, err)
			}
			takeSet := &flow.TakeBackExpected{Items: []string{"I2", "I1"}}
			take := h.ok(h.eng.TakeBackExpected(ctx(), "pat", "take", "H1", takeSet))
			for _, ev := range take.Events {
				if strings.Contains(string(ev.Data), `"request"`) {
					t.Fatal(ev)
				}
			}
			for _, engine := range []*flow.Engine{h.eng, h.reload()} {
				retry := h.ok(engine.TakeBackExpected(ctx(), "pat", "take", "H1", takeSet))
				if !retry.Duplicate || !reflect.DeepEqual(take.Events, retry.Events) {
					t.Fatal(retry)
				}
				_, err := engine.TakeBackExpected(ctx(), "pat", "take", "H2", takeSet)
				wantCode(t, err, flow.CodeConflict)
				_, err = engine.TakeBackExpected(ctx(), "pat", "take", "H1", &flow.TakeBackExpected{Items: []string{"I2"}})
				wantCode(t, err, flow.CodeConflict)
				_, err = engine.HandOffExpected(ctx(), "pat", "take", "laptop", "cloud", "", note, true, expected)
				wantCode(t, err, flow.CodeConflict)
			}
			if releaseOnly {
				h.ok(h.eng.HandOffExpected(ctx(), "pat", "next", "laptop", "cloud", "", "", false, &flow.HandoffExpected{Items: []string{"I1", "I2"}}))
				if h.item("I1").HandoffID != "H2" || h.item("I2").HandoffID != "H2" {
					t.Fatal("release-only handoff consumed an ID")
				}
			}
		})
	}
}

func TestHandoffLeaseBoundary(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	claim := handoffPlan(h, "pat", "laptop", "I1")
	before := h.eng.LastSeq()
	preview, err := h.eng.PreviewHandoff(ctx(), "pat", "laptop", "cloud", "", true)
	if err != nil || len(preview.Items) != 1 || len(preview.Runs) != 1 || h.eng.LastSeq() != before {
		t.Fatalf("preview ticked or missed candidates: %+v (%v)", preview, err)
	}
	h.clock.advance(handoffRun(h, claim.RunID).LeaseUntil.Sub(h.clock.Now()) + time.Second)
	stillOpen, err := h.eng.PreviewHandoff(ctx(), "pat", "laptop", "cloud", "", true)
	if err != nil || !reflect.DeepEqual(stillOpen, preview) || h.eng.LastSeq() != before {
		t.Fatalf("preview ran lease housekeeping: %+v (%v)", stillOpen, err)
	}
	_, err = h.eng.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", "", true,
		&flow.HandoffExpected{Items: []string{"I1"}, Runs: []string{claim.RunID}})
	wantCode(t, err, flow.CodeConflict)
	events := h.eng.EventsAfter(before, 0)
	if len(events) != 1 || events[0].Type != flow.EvRunClosed || !strings.Contains(string(events[0].Data), `"reason":"lease_expired"`) ||
		strings.Contains(string(events[0].Data), `"via"`) || h.item("I1").Assignment != nil || !handoffRun(h, claim.RunID).Closed {
		t.Fatalf("expected independent lease expiry only: %+v", events)
	}
	move := h.ok(h.eng.HandOffExpected(ctx(), "pat", "move", "laptop", "cloud", "", "", true, &flow.HandoffExpected{Items: []string{"I1"}}))
	if move.Duplicate || h.item("I1").HandoffID != "H1" {
		t.Fatal(move)
	}
}

func TestHandoffConditionedSetChanges(t *testing.T) {
	for _, change := range []string{"reassigned item", "new item", "opened run", "closed run", "changed restore"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			if change == "changed restore" {
				h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
				preview, err := h.eng.PreviewTakeBack(ctx(), "pat", "H1")
				if err != nil || len(preview.Items) != 1 {
					t.Fatal(preview, err)
				}
				h.ok(h.eng.Assign(ctx(), "pat", "", "I1", "desk"))
				before := h.eng.LastSeq()
				_, err = h.eng.TakeBackExpected(ctx(), "pat", "stale", "H1", &flow.TakeBackExpected{Items: []string{preview.Items[0].ID}})
				wantCode(t, err, flow.CodeConflict)
				if h.eng.LastSeq() != before || h.item("I1").Assignment.Runner != "desk" {
					t.Fatal(h.eng.EventsAfter(before, 0))
				}
				return
			}
			if change == "closed run" {
				handoffPlan(h, "pat", "laptop", "I1")
			}
			preview, err := h.eng.PreviewHandoff(ctx(), "pat", "laptop", "cloud", "", true)
			if err != nil || len(preview.Items) != 1 {
				t.Fatal(preview, err)
			}
			switch change {
			case "reassigned item":
				h.ok(h.eng.Assign(ctx(), "pat", "", "I1", "desk"))
			case "new item":
				h.backlog(2)
			case "opened run":
				handoffPlan(h, "pat", "laptop", "I1")
			case "closed run":
				h.ok(h.eng.ReleaseRun(ctx(), "pat", "", preview.Runs[0].ID))
			}
			before := h.eng.LastSeq()
			expected := &flow.HandoffExpected{Items: []string{preview.Items[0].ID}}
			for _, run := range preview.Runs {
				expected.Runs = append(expected.Runs, run.ID)
			}
			_, err = h.eng.HandOffExpected(ctx(), "pat", "stale", "laptop", "cloud", "", "", true, expected)
			wantCode(t, err, flow.CodeConflict)
			if h.eng.LastSeq() != before || h.item("I1").HandoffID != "" {
				t.Fatal(h.eng.EventsAfter(before, 0))
			}
		})
	}
}

func TestHandoffMovesOwnedItems(t *testing.T) {
	h := newHarness(t, nil)
	var intake []flow.BacklogItem
	for number := 1; number <= 9; number++ {
		intake = append(intake, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: "Example work", Owner: "pat", PredictedTier: intp(2)})
	}
	h.ok(h.eng.IntakeBacklog(ctx(), "operator", "", "default", intake))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
	h.approvedItem("I3", 1)
	for _, item := range []string{"I4", "I5", "I6"} {
		tier := 2
		if item == "I6" {
			tier = 1
		}
		h.approvedItemAt(item, 1, tier)
		h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", item+".1"))
		h.mergeDependency(item + ".1")
	}
	h.claimRelease("pat", "I5")
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I7"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I7"))
	h.ok(h.eng.IntakeBacklog(ctx(), "operator", "", "default", intake[:7]))
	if actual := h.item("I8").Status; actual != flow.ItemShelved {
		t.Fatalf("expected shelved fixture, got %s", actual)
	}
	h.ok(h.eng.CreateWorkstream(ctx(), "lee", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "example", []flow.BacklogItem{{Ref: "EX-1", Title: "Other workstream", Owner: "pat"}}))
	h.ok(h.eng.Assign(flow.WithAuth(ctx(), "https://login.example.com", "account"), "pat", "", "I2", "laptop"))
	previous := h.item("I2").Assignment
	result := h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "default", "resume", false))
	var moved []string
	for _, event := range result.Events {
		var payload struct {
			ItemID string           `json:"item_id"`
			Prior  *flow.Assignment `json:"previous_assignment"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		var want *flow.Assignment
		if payload.ItemID == "I2" {
			want = previous
		}
		if event.Type != flow.EvItemHandedOff || !reflect.DeepEqual(payload.Prior, want) || !strings.Contains(string(event.Data), `"previous_assignment":`) {
			t.Fatalf("unexpected event: %+v %s", event, event.Data)
		}
		moved = append(moved, payload.ItemID)
	}
	if !reflect.DeepEqual(moved, []string{"I1", "I2", "I3"}) {
		t.Fatalf("moved %v", moved)
	}
	for _, id := range moved {
		if item := h.item(id); item.Assignment.Runner != "cloud" || item.HandoffID != "H1" {
			t.Fatalf("item not moved: %+v", item)
		}
	}
	for number := 4; number <= 10; number++ {
		if item := h.item(fmt.Sprintf("I%d", number)); item.Assignment != nil || item.HandoffID != "" {
			t.Fatalf("unexpected move: %+v", item)
		}
	}
	result = h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
	if len(result.Events) != 1 || h.item("I10").HandoffID != "H2" {
		t.Fatalf("all-workstream handoff: %+v", result)
	}
}

func TestHandoffMixedRunnersAndOwnerFence(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Plan, cfg.Limits.Execute = 10, 10 })
	h.backlog(8)
	h.approvedItem("I2", 4)
	var runs []flow.Run
	for index, pair := range [][2]string{{"pat", "laptop"}, {"pat", "third"}, {"lee", "laptop"}, {"pat", "cloud"}} {
		claim, ok := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), pair[0], "", pair[1], "", fmt.Sprintf("I2.%d", index+1))))
		if !ok {
			t.Fatal("missing execute claim")
		}
		runs = append(runs, handoffRun(h, claim.RunID))
	}
	h.ok(h.eng.Assign(ctx(), "pat", "", "I2", "laptop"))
	h.ok(h.eng.Assign(ctx(), "pat", "", "I3", "third"))
	third := handoffPlan(h, "pat", "third", "I4")
	for _, id := range []string{"I5", "I6", "I7", "I8"} {
		h.ok(h.eng.SetOwner(ctx(), "pat", "", id, "lee"))
	}
	h.ok(h.eng.Assign(ctx(), "lee", "", "I5", "laptop"))
	other := handoffPlan(h, "pat", "laptop", "I6")
	for _, claim := range []flow.PlanClaim{third, other} {
		runs = append(runs, handoffRun(h, claim.RunID))
	}
	result := h.ok(h.eng.HandOff(ctx(), "pat", "move", "laptop", "cloud", "", "", true))
	if len(result.Events) != 3 || result.Events[2].Type != flow.EvRunClosed ||
		!strings.Contains(string(result.Events[2].Data), `"reason":"released"`) || !strings.Contains(string(result.Events[2].Data), `"via":"handoff"`) ||
		!reflect.DeepEqual(result.Notes, []string{"ACME-3 (I3): other_runner", "ACME-4 (I4): other_runner"}) {
		t.Fatalf("unexpected handoff: %+v", result)
	}
	for _, id := range []string{"I1", "I2"} {
		if item := h.item(id); item.HandoffID != "H1" || item.Assignment.Runner != "cloud" {
			t.Fatalf("item not moved: %+v", item)
		}
	}
	if h.item("I3").Assignment.Runner != "third" || h.item("I4").Assignment != nil || h.item("I5").Assignment.Runner != "laptop" || h.item("I6").Assignment != nil {
		t.Fatal("changed out-of-scope assignments")
	}
	if run := handoffRun(h, runs[0].ID); !run.Closed || run.ClosedReason != flow.CloseReleased {
		t.Fatalf("source run still open: %+v", run)
	}
	for _, before := range runs[1:] {
		if after := handoffRun(h, before.ID); !reflect.DeepEqual(before, after) {
			t.Fatalf("run %s changed: %+v -> %+v", before.ID, before, after)
		}
	}
	h.ok(h.eng.RaiseFlag(ctx(), "lee", "", flow.Subject{Kind: flow.SubjectItem, ID: "I5"}, flow.AskAnswer, "Which format?", ""))
	if claim := handoffPlan(h, "pat", "laptop", ""); claim.ItemID != "I7" {
		t.Fatalf("source runner could not claim someone else's unassigned work: %+v", claim)
	}
}

func TestHandoffTakeBackSkipsChangedReleaseAndClosed(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(6)
	for _, id := range []string{"I4", "I5"} {
		h.approvedItem(id, 1)
	}
	h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", "third"))
	h.ok(h.eng.Unassign(ctx(), "pat", "", "I2"))
	for _, id := range []string{"I4", "I5"} {
		h.ok(h.eng.Claim(ctx(), "pat", "", "cloud", "", id+".1"))
		h.mergeDependency(id + ".1")
	}
	h.ok(h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "cloud", Item: "I5"}))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I6"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I6"))
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I2", "lee"))
	h.ok(h.eng.HandOff(ctx(), "pat", "", "cloud", "third", "", "", false))
	result, err := h.eng.TakeBack(ctx(), "pat", "", "H1")
	wantCode(t, err, flow.CodeConflict)
	if len(result.Events) != 0 {
		t.Fatalf("unexpected restorations: %+v", result)
	}
	for _, skip := range []string{"(I1): changed", "(I2): changed", "(I3): changed", "(I4): release_stage", "(I5): release_stage", "(I6): closed"} {
		if !strings.Contains(err.Error(), skip) {
			t.Errorf("missing %q in %v", skip, err)
		}
	}
}

func TestHandoffReleaseOnlyAndTakeBackRetry(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	plan := handoffPlan(h, "pat", "laptop", "I1")
	assignmentAuth := flow.WithAuth(ctx(), "https://login.example.com", "pat-id")
	h.ok(h.eng.Assign(assignmentAuth, "pat", "", "I2", "laptop"))
	previous := h.item("I2").Assignment
	move := h.ok(h.eng.HandOff(ctx(), "pat", "move", "laptop", "cloud", "", "", false))
	if handoffRun(h, plan.RunID).Closed {
		t.Fatal("default handoff released the run")
	}
	assertDuplicate := func(first, second flow.Result) {
		t.Helper()
		if first.Duplicate || !second.Duplicate || !reflect.DeepEqual(first.Events, second.Events) || len(second.Notes) != 0 {
			t.Fatalf("retry differs: %+v / %+v", first, second)
		}
	}
	assertDuplicate(move, h.ok(h.eng.HandOff(ctx(), "pat", "move", "laptop", "cloud", "", "", false)))
	_, err := h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "new note", true)
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "H1") || handoffRun(h, plan.RunID).Closed {
		t.Fatalf("release-only note refusal: %v", err)
	}
	release := h.ok(h.eng.HandOff(ctx(), "pat", "release", "laptop", "cloud", "", "", true))
	if len(release.Events) != 1 || release.Events[0].Type != flow.EvRunClosed ||
		!strings.Contains(string(release.Events[0].Data), `"handoff_id":"H1"`) || h.item("I1").PlanResume != "dropped" {
		t.Fatalf("release only: %+v", release)
	}
	h.eng = h.reload()
	assertDuplicate(release, h.ok(h.eng.HandOff(ctx(), "pat", "release", "laptop", "cloud", "", "", true)))
	destination := handoffPlan(h, "pat", "cloud", "I1")
	take := h.ok(h.eng.TakeBack(ctx(), "pat", "take", "H1"))
	assertDuplicate(take, h.ok(h.eng.TakeBack(ctx(), "pat", "take", "H1")))
	if len(take.Events) != 2 || h.item("I1").Assignment != nil || !reflect.DeepEqual(h.item("I2").Assignment, previous) ||
		h.item("I1").HandoffID != "" || h.item("I2").HandoffID != "" || handoffRun(h, destination.RunID).Closed {
		t.Fatalf("take-back: %+v", take)
	}
	var recorded map[string]*flow.Handoff
	h.eng.View(func(s *flow.State) { recorded = s.Handoffs })
	h.reload().View(func(s *flow.State) {
		if len(recorded) != 1 || !reflect.DeepEqual(s.Handoffs, recorded) ||
			!reflect.DeepEqual(s.ItemView("I1"), h.item("I1")) || !reflect.DeepEqual(s.ItemView("I2"), h.item("I2")) {
			t.Fatal("handoff state changed on replay")
		}
	})
	_, err = h.eng.TakeBack(ctx(), "pat", "", "unknown")
	wantCode(t, err, flow.CodeNotFound)
	_, err = h.eng.TakeBack(ctx(), "pat", "", "H1")
	wantCode(t, err, flow.CodeConflict)
	for _, note := range []string{"ACME-1 (I1): changed", "ACME-2 (I2): changed"} {
		if !strings.Contains(err.Error(), note) {
			t.Fatal(err)
		}
	}
}

func TestHandoffReleaseStallsAndParks(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.claim("laptop")
	h.toReview("I1.1")
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I1.1", "sha-I1.1", false))
	claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.1")))
	previous := h.slice("I1.1").Branch
	h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "pushed branch feat/x", true))
	if slice := h.slice("I1.1"); previous == "" || slice.Status != flow.SliceStalled || slice.Branch != previous || !slice.HoldsExecute || !slice.HoldsReview || !handoffRun(h, claim.RunID).Closed {
		t.Fatalf("released slice: %+v", slice)
	}
	h.clock.advance(h.cfg.StallTimeout + time.Second)
	h.ok(h.eng.Tick(ctx()))
	if slice := h.slice("I1.1"); slice.Status != flow.SliceQueued || slice.Branch != previous || slice.HoldsExecute || slice.HoldsReview {
		t.Fatalf("parked slice: %+v", slice)
	}
}

func TestHandoffOwnerChangeAndTakeBackPermission(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.IntakeActors = []string{"intake"} })
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "one", Owner: "pat"}, {Ref: "ACME-2", Title: "two", Owner: "pat"}}
	h.ok(h.eng.IntakeBacklog(ctx(), "intake", "", "default", items))
	h.ok(h.eng.CreateWorkstream(ctx(), "lee", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "example", []flow.BacklogItem{{Ref: "EX-1", Title: "three", Owner: "pat"}}))
	h.backlog(3)
	h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
	_, err := h.eng.TakeBack(ctx(), "sam", "", "H1")
	wantCode(t, err, flow.CodeForbidden)
	before := h.item("I1").Assignment
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "lee"))
	items[1].Owner = "lee"
	h.ok(h.eng.IntakeBacklog(ctx(), "intake", "", "default", items))
	for _, id := range []string{"I1", "I2"} {
		if item := h.item(id); item.Owner != "lee" || item.HandoffID != "" || !reflect.DeepEqual(item.Assignment, before) {
			t.Fatalf("owner change: %+v", item)
		}
	}
	seq := h.eng.LastSeq()
	preview, err := h.eng.PreviewTakeBack(ctx(), "lee", "H1")
	if err != nil || len(preview.Items) != 1 || preview.Items[0].ID != "I3" || !strings.Contains(strings.Join(preview.Notes, " "), "(I4): not_permitted") || h.eng.LastSeq() != seq {
		t.Fatalf("workstream owner preview: %+v (%v)", preview, err)
	}
	partial := h.ok(h.eng.TakeBack(ctx(), "lee", "", "H1"))
	if len(partial.Events) != 1 || h.item("I3").HandoffID != "" || !strings.Contains(strings.Join(partial.Notes, " "), "(I4): not_permitted") {
		t.Fatalf("workstream owner result: %+v", partial)
	}
	restored := h.ok(h.eng.TakeBack(ctx(), "pat", "", "H1"))
	if len(restored.Events) != 1 || !strings.Contains(strings.Join(restored.Notes, " "), "(I1): changed") ||
		!strings.Contains(strings.Join(restored.Notes, " "), "(I2): changed") || h.item("I4").Assignment != nil {
		t.Fatalf("creator result: %+v", restored)
	}
	h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
	h.ok(h.eng.TakeBack(ctx(), "operator", "", "H2"))
}

func TestHandoffGuardsRequestIDAndRunScope(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(3)
	h.approvedItem("I1", 1)
	claim := h.ok(h.eng.Claim(ctx(), "pat", "", "laptop", "", "I1.1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	scoped := flow.WithRunGrant(ctx(), grant)
	_, err = h.eng.HandOff(scoped, "pat", "", "laptop", "cloud", "", "", true)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.TakeBack(scoped, "pat", "", "H1")
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.Submit(ctx(), "pat", "submit", grant.RunID, "feat/x"))
	plan := handoffPlan(h, "pat", "laptop", "I2")
	h.ok(h.eng.ReleaseRun(ctx(), "pat", "drop", plan.RunID))
	h.ok(h.eng.RaiseFlag(ctx(), "pat", "flag", flow.Subject{Kind: flow.SubjectItem, ID: "I3"}, flow.AskAnswer, "Which format?", ""))
	h.ok(h.eng.HandOff(ctx(), "pat", "move", "laptop", "cloud", "", "", false))
	h.ok(h.eng.TakeBack(ctx(), "pat", "take", "H1"))
	before := h.eng.LastSeq()
	for _, id := range []string{"drop", "submit", "flag", "take"} {
		_, err := h.eng.HandOff(ctx(), "pat", id, "laptop", "cloud", "", "", false)
		wantCode(t, err, flow.CodeConflict)
	}
	for _, id := range []string{"drop", "submit", "flag", "move"} {
		_, err := h.eng.TakeBack(ctx(), "pat", id, "H1")
		wantCode(t, err, flow.CodeConflict)
	}
	_, err = h.eng.HandOff(ctx(), "lee", "move", "laptop", "cloud", "", "", false)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.TakeBack(ctx(), "operator", "take", "H1")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ReleaseRun(ctx(), "pat", "move", grant.RunID)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.Assign(ctx(), "pat", "move", "I1", "laptop")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.Submit(ctx(), "pat", "move", grant.RunID, "feat/x")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ReleaseRun(scoped, "pat", "move", grant.RunID)
	wantCode(t, err, flow.CodeUnauthenticated)
	_, err = h.eng.Submit(scoped, "pat", "move", grant.RunID, "feat/x")
	wantCode(t, err, flow.CodeUnauthenticated)
	if h.eng.LastSeq() != before {
		t.Fatal("conflicts emitted events")
	}
}

func TestHandoffValidationAndBoundedRefusal(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Ready = 22 })
	h.backlog(22)
	for _, invalid := range []string{"", " laptop", "pat\nlee", "\xff", strings.Repeat("a", 257)} {
		_, err := h.eng.HandOff(ctx(), invalid, "", "laptop", "cloud", "", "", false)
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.HandOff(ctx(), "pat", "", invalid, "cloud", "", "", false)
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.HandOff(ctx(), "pat", "", "laptop", invalid, "", "", false)
		wantCode(t, err, flow.CodeInvalid)
	}
	_, err := h.eng.HandOff(ctx(), "pat", "", "laptop", "laptop", "", "", false)
	wantCode(t, err, flow.CodeInvalid)
	_, err = h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "unknown", "", false)
	wantCode(t, err, flow.CodeNotFound)
	for _, note := range []string{strings.Repeat("é", 251), "one\ntwo", "one\rtwo", "\xff", flow.RunTokenPrefix + "R1_" + strings.Repeat("x", 43)} {
		_, err = h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", note, false)
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false))
	_, err = h.eng.HandOff(ctx(), "pat", "", "laptop", "cloud", "", "", false)
	wantCode(t, err, flow.CodeConflict)
	if strings.Count(err.Error(), "already_on_runner") != 20 || !strings.HasSuffix(err.Error(), "and 2 more") {
		t.Fatal(err)
	}
	h.ok(h.eng.TakeBack(ctx(), "pat", "", "H1"))
	_, err = h.eng.TakeBack(ctx(), "pat", "", "H1")
	wantCode(t, err, flow.CodeConflict)
	if strings.Count(err.Error(), ": changed") != 20 || !strings.HasSuffix(err.Error(), "and 2 more") {
		t.Fatal(err)
	}
}
