package flow

import (
	"testing"
	"time"
)

func TestHoldReleaseSlotMovesAwaitingItemToReleasing(t *testing.T) {
	ctx := t.Context()
	eng, err := NewEngine(ctx, DefaultConfig(), &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := true
	state := eng.state
	state.Workstreams[DefaultWorkstream].OwnRelease = PartialReleaseSettings{SliceGate: &gate}
	if state.Workstreams[DefaultWorkstream].Limits().Release < 1 {
		t.Fatal(state.Workstreams[DefaultWorkstream].Limits())
	}
	it := &Item{ID: "I1", Status: ItemAwaitingRelease, Workstream: DefaultWorkstream, Slices: []string{"I1.1"}}
	state.Items[it.ID] = it
	state.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: it.ID, Status: SliceMerged, Workstream: DefaultWorkstream, Release: true, ReleasePending: true}
	d := eng.newDecider(time.Now(), "github", "")
	d.holdReleaseSlot(it)
	if len(d.events) != 1 || d.events[0].Type != EvReleaseSlotTaken {
		t.Fatalf("events %v, want one %s", d.events, EvReleaseSlotTaken)
	}
	if _, err := eng.commit(ctx, d); err != nil {
		t.Fatal(err)
	}
	if it.Status != ItemReleasing || !it.HoldsRelease || it.SliceReleaseSlot {
		t.Fatal(it)
	}
}
