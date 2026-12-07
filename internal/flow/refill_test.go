package flow_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestWorkstreamReadyRefill(t *testing.T) {
	const workstream = "example"
	for _, path := range []struct {
		name   string
		refill func(*harness, []flow.BacklogItem) flow.Result
	}{
		{"sync", func(h *harness, items []flow.BacklogItem) flow.Result {
			return h.ok(h.eng.SyncBacklog(ctx(), "pat", "", workstream, items))
		}},
		{"intake", func(h *harness, items []flow.BacklogItem) flow.Result {
			return h.ok(h.eng.IntakeSource(ctx(), "pat", "", workstream, "", items))
		}},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, test := range []struct {
				name       string
				threshold  int
				limit      int
				ready      int
				wantReady  int
				intakeNote string
			}{
				{"below scaled threshold", 6, 20, 6, 20, "(Ready 20 of 20, refill below 12)"},
				{"at scaled threshold", 6, 20, 12, 12, "(Ready 12 of 20, refill below 12)"},
				{"below custom threshold", 9, 10, 8, 10, ""},
				{"at custom threshold", 9, 10, 9, 9, ""},
				{"below scaled threshold with custom config", 9, 12, 6, 12, ""},
				{"at scaled threshold with custom config", 9, 12, 7, 7, ""},
				{"at capacity below threshold", 9, 5, 5, 5, ""},
				{"above lowered capacity below threshold", 9, 5, 8, 8, ""},
			} {
				t.Run(test.name, func(t *testing.T) {
					h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.ReadyRefillBelow = test.threshold })
					h.workstream(workstream, flow.PartialLimits{Ready: intp(test.ready)})
					items := refillSourceItems()
					path.refill(h, items[:test.ready])
					wantWorkstreamReady(t, h, workstream, test.ready)
					if test.limit != test.ready {
						h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", workstream, flow.PartialLimits{Ready: intp(test.limit)}))
					}

					result := path.refill(h, items)
					wantWorkstreamReady(t, h, workstream, test.wantReady)
					refilled := 0
					for _, event := range result.Events {
						if event.Type == flow.EvItemAdded || event.Type == flow.EvItemRestored {
							refilled++
						}
					}
					if want := test.wantReady - test.ready; refilled != want {
						t.Fatalf("added or restored %d items, want %d", refilled, want)
					}
					if path.name == "intake" && test.intakeNote != "" {
						wantNote(t, result, test.intakeNote)
					}
				})
			}
		})
	}
}

func TestIntakeRefillAfterShelving(t *testing.T) {
	const workstream = "example"
	h := newHarness(t, nil)
	h.workstream(workstream, flow.PartialLimits{Ready: intp(20)})
	items := refillSourceItems()
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", workstream, "", items[:12]))
	wantWorkstreamReady(t, h, workstream, 12)

	result := h.ok(h.eng.IntakeSource(ctx(), "pat", "", workstream, "", items[1:]))
	wantNote(t, result, "ACME-1 (I1) is no longer in the source; shelved")
	if item := h.item("I1"); item.Status != flow.ItemShelved {
		t.Fatalf("omitted item status = %s, want %s", item.Status, flow.ItemShelved)
	}
	added := 0
	for _, event := range result.Events {
		if event.Type == flow.EvItemAdded {
			added++
		}
	}
	if added != 9 {
		t.Fatalf("added %d items after shelving, want 9", added)
	}
	wantWorkstreamReady(t, h, workstream, 20)
}

func refillSourceItems() []flow.BacklogItem {
	numbers := make([]int, 30)
	for index := range numbers {
		numbers[index] = index + 1
	}
	return sourceItems(numbers...)
}

func wantWorkstreamReady(t *testing.T, h *harness, workstream string, want int) {
	t.Helper()
	h.eng.View(func(state *flow.State) {
		if got := state.StageUsage(workstream).Ready; got != want {
			t.Fatalf("%s Ready = %d, want %d", workstream, got, want)
		}
	})
}
