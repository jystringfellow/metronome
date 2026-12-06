package flow_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestIgnoredIntakePreservesTrackedItems(t *testing.T) {
	for _, status := range []flow.ItemStatus{flow.ItemReady, flow.ItemShelved, flow.ItemPlanning, flow.ItemExecuting, flow.ItemAwaitingRelease, flow.ItemReleasing, flow.ItemDone, flow.ItemDropped} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 0 })
			h.intake(sourceItems(1)...)
			// Reconciliation must treat each status identically for deliberately excluded refs.
			h.eng.View(func(s *flow.State) {
				s.Items["I1"].Status = status
				s.Items["I1"].ShelvedReason = "claimed"
				s.Items["I1"].ClaimedBy = "other"
			})
			before := h.item("I1")
			usage := h.usage()
			seq := h.eng.LastSeq()
			result := h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", nil, []string{"ACME-1", "unknown"}))
			if !reflect.DeepEqual(before, h.item("I1")) || h.eng.LastSeq() != seq || !reflect.DeepEqual(usage, h.usage()) {
				t.Fatalf("changed ignored item: %+v", result)
			}
			if strings.Contains(strings.Join(result.Notes, "\n"), "no longer in the source") {
				t.Fatal(result)
			}
		})
	}
	h := newHarness(t, nil)
	h.intake(sourceItems(1)...)
	h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", nil, []string{"ACME-1"}))
	h.eng = h.reload()
	if h.item("I1").Status != flow.ItemReady {
		t.Fatal("replay changed Ready")
	}
	wantEventTypes(t, h.intake(), flow.EvItemShelved)
}

func TestIgnoredIntakeValidationIsAtomic(t *testing.T) {
	for _, refs := range [][]string{{""}, {" "}, {" ref"}, {"ref "}, {"a\n"}, {"a\u0085b"}, {"\xff"}, {"same", "same"}, {"ACME-1"}} {
		h := newHarness(t, nil)
		seq := h.eng.LastSeq()
		_, err := h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", sourceItems(1), refs)
		var invalid *flow.Error
		if !errors.As(err, &invalid) || invalid.Code != flow.CodeInvalid || h.eng.LastSeq() != seq {
			t.Fatalf("%q: %v", refs, err)
		}
	}
	if err := flow.ValidateIgnoredRefs([]flow.BacklogItem{{Ref: " ACME-1 "}}, []string{"ACME-1"}); err == nil {
		t.Fatal("normalized overlap accepted")
	}
	for _, refs := range [][]string{nil, {}, {"unknown"}} {
		h := newHarness(t, nil)
		h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", sourceItems(1), refs))
	}
}

func TestIgnoredReadyDependenciesStillRejectCycles(t *testing.T) {
	for _, planned := range []bool{false, true} {
		h := newHarness(t, nil)
		items := sourceItems(1, 2)
		if planned {
			items[0].Slices = dependencySpecs(nil)
			items[0].Slices[0].AfterItems = []string{"ACME-2"}
		} else {
			items[0].After = []string{"ACME-2"}
		}
		h.intake(items...)
		before := h.item("I1")
		seq := h.eng.LastSeq()
		items[1].After = []string{"ACME-1"}
		_, err := h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", items[1:], []string{"ACME-1"})
		var invalid *flow.Error
		if !errors.As(err, &invalid) || invalid.Code != flow.CodeInvalid || !strings.Contains(err.Error(), "cycle") || h.eng.LastSeq() != seq || !reflect.DeepEqual(before, h.item("I1")) {
			t.Fatalf("planned=%v: %v", planned, err)
		}
		items[1].After = nil
		h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "", items[1:], []string{"ACME-1"}))
	}
}

func TestIgnoredIntakeKeepsSourceProvenance(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	for _, name := range []string{"alpha", "beta"} {
		h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: name, Command: "backlog"}))
	}
	h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "alpha", sourceItems(1)))
	before := h.item("I1")
	seq := h.eng.LastSeq()
	for range 2 {
		h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "beta", nil, []string{"ACME-1"}))
		h.ok(h.eng.IntakeSourceWithIgnored(ctx(), "pat", "", "default", "alpha", nil, []string{"ACME-1"}))
	}
	if !reflect.DeepEqual(before, h.item("I1")) || h.eng.LastSeq() != seq {
		t.Fatal("ignored changed provenance")
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.item("I1")) {
		t.Fatal("replay changed provenance")
	}
	result := h.ok(h.eng.IntakeSource(ctx(), "pat", "", "default", "alpha", nil))
	wantEventTypes(t, result, flow.EvItemShelved)
}
