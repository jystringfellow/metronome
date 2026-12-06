package flow_test

import (
	"reflect"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func standbyMergedHistory(t *testing.T) *harness {
	t.Helper()
	h, hold := heldMergeFixture(t)
	h.ok(h.eng.SetMergeHold(ctx(), "github", "hold", "I3.1", hold))
	h.ok(h.eng.ReleaseMergeHold(ctx(), "operator", "release", "I3.1"))
	policy, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "feed", Kind: "intake", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h.cfg.Loops = policy
	h.eng = h.reload()
	h.ok(h.eng.AddSource(ctx(), "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "feed"}))
	if _, err := h.eng.AdoptSourceItems(ctx(), "operator", "", "default", "incoming", []string{"ACME-1"},
		[]flow.BacklogItem{{Ref: "ACME-1", Title: "item 1", Owner: "pat"}}, false); err != nil {
		t.Fatal(err)
	}
	return h
}

func checkStandbyMergedReplay(t *testing.T, h *harness, replayed *flow.Engine) {
	t.Helper()
	if !reflect.DeepEqual(h.eng.EventsAfter(0, 0), replayed.EventsAfter(0, 0)) || h.eng.LastSeq() != replayed.LastSeq() {
		t.Fatal("cold replay changed the event history")
	}
	replayed.View(func(state *flow.State) {
		if state.Items["I1"].Source != "incoming" || state.SliceView("I3.1").MergeHold != nil || state.SliceView("I3.1").MergeHoldBypassHead != "head-I3" {
			t.Fatal("cold replay lost source adoption or merge hold release")
		}
	})
}

func TestStandbyMergedEventHistory(t *testing.T) {
	h := standbyMergedHistory(t)
	seen := map[string]bool{}
	for _, event := range h.eng.EventsAfter(0, 0) {
		if !flow.KnownEventType(event.Type) {
			t.Fatalf("standby would reject replay-supported event %q", event.Type)
		}
		seen[event.Type] = true
	}
	for _, eventType := range []string{flow.EvItemSourceAdopted, flow.EvMergeHoldSet, flow.EvMergeHoldLifted} {
		if !seen[eventType] {
			t.Fatalf("fixture lacks %s", eventType)
		}
	}
	checkStandbyMergedReplay(t, h, h.reload())
}

func TestPostgresStandbyMergedEventHistory(t *testing.T) {
	dsn := pgtest.URL(t)
	h := standbyMergedHistory(t)
	writer, err := store.OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Append(t.Context(), h.eng.EventsAfter(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	candidate, err := store.OpenPostgresStandby(t.Context(), dsn, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	replayed, err := flow.NewEngine(t.Context(), h.cfg, candidate, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	checkStandbyMergedReplay(t, h, replayed)
}
