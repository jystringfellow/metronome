package flow_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBacklogStartedAndTakeoverValidation(t *testing.T) {
	limit := strings.Repeat("é", 200)
	long := limit + "é"
	for _, test := range []struct {
		name     string
		started  string
		takeover *flow.Takeover
	}{
		{name: "long started", started: long},
		{name: "newline started", started: "Active\n"},
		{name: "delete started", started: "Active\x7f"},
		{name: "long assignee", takeover: &flow.Takeover{Assignee: long, State: "Active"}},
		{name: "long state", takeover: &flow.Takeover{Assignee: "pat", State: long}},
		{name: "control assignee", takeover: &flow.Takeover{Assignee: "pat\t", State: "Active"}},
		{name: "control state", takeover: &flow.Takeover{Assignee: "pat", State: "Active\u0085"}},
		{name: "missing assignee", takeover: &flow.Takeover{State: "Active"}},
		{name: "missing state", takeover: &flow.Takeover{Assignee: "pat"}},
		{name: "blank assignee", takeover: &flow.Takeover{Assignee: " ", State: "Active"}},
		{name: "blank state", takeover: &flow.Takeover{Assignee: "pat", State: " "}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			items := sourceItems(1, 2)
			items[1].Started, items[1].Takeover = test.started, test.takeover
			before := h.eng.LastSeq()
			_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
			wantCode(t, err, flow.CodeInvalid)
			if !strings.Contains(err.Error(), "ACME-2") || h.eng.LastSeq() != before {
				t.Fatalf("intake should name the invalid ref and reject the whole batch: %v", err)
			}
		})
	}
	h := newHarness(t, nil)
	item := sourceItems(1)[0]
	item.Started, item.Takeover = limit, &flow.Takeover{Assignee: limit, State: limit}
	h.intake(item)
	if got := h.item("I1"); got.Started != limit || *got.Takeover != *item.Takeover {
		t.Fatal(got)
	}
}

func TestIntakeStartedAndTakeoverLifecycle(t *testing.T) {
	first := &flow.Takeover{Assignee: " pat@example.com ", State: "Active"}
	second := &flow.Takeover{Assignee: "sam@example.com", State: "In Progress"}
	for _, captureOnUpdate := range []bool{false, true} {
		name := "add"
		if captureOnUpdate {
			name = "first update"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			item := sourceItems(1)[0]
			check := func(result flow.Result, eventType, started string, payload, stored *flow.Takeover) {
				t.Helper()
				wantEventTypes(t, result, eventType)
				var event flow.BacklogItem
				if err := json.Unmarshal(result.Events[0].Data, &event); err != nil {
					t.Fatal(err)
				}
				if event.Started != started || !reflect.DeepEqual(event.Takeover, payload) {
					t.Fatalf("unexpected event payload: %s", result.Events[0].Data)
				}
				live := h.item("I1")
				if live.Started != started || !reflect.DeepEqual(live.Takeover, stored) {
					t.Fatalf("unexpected source metadata: %+v", live)
				}
				h.reload().View(func(state *flow.State) {
					if !reflect.DeepEqual(*state.Items["I1"], live) {
						t.Fatal("replay changed item")
					}
				})
			}
			item.Started = " Active "
			if captureOnUpdate {
				check(h.intake(item), flow.EvItemAdded, item.Started, nil, nil)
				item.Takeover = first
				check(h.intake(item), flow.EvItemUpdated, item.Started, first, first)
			} else {
				item.Takeover = first
				check(h.intake(item), flow.EvItemAdded, item.Started, first, first)
			}
			item.Takeover = second
			wantEventTypes(t, h.intake(item))
			item.Started = "In Progress"
			check(h.intake(item), flow.EvItemUpdated, item.Started, nil, first)
			item.Started = ""
			check(h.intake(item), flow.EvItemUpdated, "", nil, first)
			wantEventTypes(t, h.intake(item))
		})
	}
}

func TestIntakeRestoreReplacesStartedAndTakeover(t *testing.T) {
	h := newHarness(t, nil)
	item := sourceItems(1)[0]
	item.Started, item.Takeover = "Active", &flow.Takeover{Assignee: "pat@example.com", State: "Active"}
	h.intake(item)
	for _, takeover := range []*flow.Takeover{{Assignee: "sam@example.com", State: "In Progress"}, nil} {
		wantEventTypes(t, h.intake(), flow.EvItemShelved)
		item.Started, item.Takeover = "In Progress", takeover
		if takeover == nil {
			item.Started = ""
		}
		result := h.intake(item)
		wantEventTypes(t, result, flow.EvItemRestored)
		var payload flow.BacklogItem
		if err := json.Unmarshal(result.Events[0].Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Started != item.Started || !reflect.DeepEqual(payload.Takeover, takeover) {
			t.Fatal(string(result.Events[0].Data))
		}
		h.eng = h.reload()
		if got := h.item("I1"); got.Started != item.Started || !reflect.DeepEqual(got.Takeover, takeover) {
			t.Fatal(got)
		}
	}
}

func TestPlanStartedItemWithAuthoredSlices(t *testing.T) {
	for _, mode := range []string{"auto-pick ready", "explicit ready", "start then claim", "unstarted", "started with PR"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			item := sourceItems(1)[0]
			item.Started = "Active"
			item.Slices = []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Criteria: []string{"CSV"}, Approvers: []string{}}}
			if mode == "unstarted" {
				item.Started = ""
			}
			if mode == "started with PR" {
				item.PRs = []string{"acme/app#12"}
			}
			h.intake(item)
			switch mode {
			case "unstarted":
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
				if got := h.item("I1"); got.ProposalSource != "backlog" || !reflect.DeepEqual(got.Proposal, item.Slices) {
					t.Fatal(got)
				}
				return
			case "start then claim":
				wantEventTypes(t, h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1")), flow.EvPlanStarted)
				if got := h.item("I1"); got.Status != flow.ItemPlanning || len(got.Proposal) != 0 {
					t.Fatal(got)
				}
			case "started with PR":
				_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
				wantCode(t, err, flow.CodeConflict)
				if !strings.Contains(err.Error(), "already has a plan or PR") {
					t.Fatal(err)
				}
				return
			}
			itemID := "I1"
			if mode == "auto-pick ready" {
				itemID = ""
			}
			claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", itemID)))
			if !ok || claim.ItemID != "I1" {
				t.Fatal(claim)
			}
		})
	}
}

func TestTakeoverTransitionSnapshotAndLegacyReplay(t *testing.T) {
	for _, mode := range []string{"planned", "adopted", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			item := sourceItems(1)[0]
			if mode != "legacy" {
				item.Started = "Active"
				item.Takeover = &flow.Takeover{Assignee: "pat@example.com", State: "Active"}
			}
			if mode == "adopted" {
				item.PRs = []string{"acme/app#12"}
			}
			h.intake(item)
			if item.Takeover != nil {
				changed := item
				changed.Takeover = &flow.Takeover{Assignee: "sam@example.com", State: "New"}
				wantEventTypes(t, h.intake(changed))
			}
			var expected []string
			if mode == "adopted" {
				req := adoption()
				req.ItemID = "I1"
				h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
				expected = []string{"adopted", "executing"}
			} else {
				plan, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
				h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", plan.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}}))
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", intp(1)))
				claim := h.claim("laptop")
				h.toReview(claim.SliceID)
				h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, "sha-"+claim.SliceID, "rev"))
				h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "rev"))
				expected = []string{"planning", "plan_claimed", "claimed", "done"}
			}
			live, _ := h.eng.Transitions("default", 0, 100)
			seen := map[string]bool{}
			for _, record := range live {
				seen[record.Transition] = true
				if !reflect.DeepEqual(record.Takeover, item.Takeover) {
					t.Fatalf("%s has takeover %v, want %v", record.Transition, record.Takeover, item.Takeover)
				}
			}
			for _, name := range expected {
				if !seen[name] {
					t.Errorf("missing transition %q", name)
				}
			}
			events := h.eng.EventsAfter(0, 0)
			replayed, replayEngine := flow.NewState(), h.reload()
			records, _ := replayEngine.Transitions("default", 0, 100)
			if !reflect.DeepEqual(records, live) {
				t.Fatal("replay changed transitions")
			}
			for _, event := range events {
				if _, err := replayed.ApplyTransitions(event); err != nil {
					t.Fatal(err)
				}
			}
			if got := replayed.Items["I1"]; got.Started != item.Started || !reflect.DeepEqual(got.Takeover, item.Takeover) {
				t.Fatal(got)
			}
			if mode == "legacy" {
				for _, value := range []any{events, replayed, live} {
					data, err := json.Marshal(value)
					if err != nil || bytes.Contains(data, []byte(`"started"`)) || bytes.Contains(data, []byte(`"takeover"`)) {
						t.Fatalf("legacy JSON changed: %s (%v)", data, err)
					}
				}
			}
		})
	}
}
