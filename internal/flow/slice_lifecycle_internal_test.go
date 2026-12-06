package flow

import (
	"context"
	"encoding/json"
	"testing"
)

func TestSliceLifecycleCutoverAndSuperseded(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Source: "example", SourceTarget: "target", sourceAdoptedSeq: 5, planGen: 2}
	state.Slices["I1.1"] = &Slice{ID: "I1.1", planGen: 2, createdSeq: 8}
	source := &StoredSource{SourceSpec: SourceSpec{Name: "example"}, Target: "target", PublishTarget: "publish", Paired: true}
	state.Workstreams["default"].Sources = map[string]*StoredSource{"example": source}
	engine := &Engine{state: state, transitions: []Transition{{Workstream: "default", ItemID: "I1", SliceID: "I1.1", Seq: 6, PlanGen: 1, SliceCreatedSeq: 6, Transition: TransitionSliceCreated}, {Workstream: "default", ItemID: "I1", SliceID: "I1.1", Seq: 8, PlanGen: 2, SliceCreatedSeq: 8, Transition: "claimed"}, {Workstream: "default", ItemID: "I1", SliceID: "I1.2", Seq: 9, PlanGen: 2, SliceCreatedSeq: 8, Transition: TransitionSliceSuperseded}}}
	options := BatchOptions{SliceLifecycle: true}
	for _, test := range []struct{ since, want int64 }{{0, 0}, {3, 5}, {7, 7}} {
		source.SliceMirrorSince = test.since
		batch, err := engine.SourcePublisherBatchWithOptions(context.Background(), "default", "example", 100, options)
		if err != nil || len(batch.Transitions) != 3 {
			t.Fatal(batch, err)
		}
		for index, record := range batch.Transitions {
			if record.SliceCutover != test.want || record.Superseded != (index != 1) {
				t.Fatal(record)
			}
		}
	}
	batch, err := engine.PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil || batch.Transitions[0].SliceCutover != 0 || !batch.Transitions[0].Superseded {
		t.Fatal(batch, err)
	}
	legacy, err := engine.SourcePublisherBatch(context.Background(), "default", "example", 1)
	if err != nil || len(legacy.Transitions) != 1 || legacy.More || legacy.Transitions[0].PlanGen != 0 || legacy.Transitions[0].SliceCreatedSeq != 0 || legacy.Transitions[0].Superseded || legacy.Transitions[0].SliceCutover != 0 {
		t.Fatal(legacy, err)
	}
}

func TestSliceLifecycleApprovalAndLegacyBatch(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Status: ItemPlanning, Proposal: []SliceSpec{{Title: "First"}, {Title: "Second", After: []int{1}}}}
	event := Event{Seq: 7, Type: EvPlanApproved, Actor: "team", Data: json.RawMessage(`{"item_id":"I1","slice_ids":["I1.1","I1.2"]}`)}
	transitions, err := state.ApplyTransitions(event)
	if err != nil {
		t.Fatal(err)
	}
	if len(transitions) != 3 || transitions[0].Transition != TransitionSliceCreated || transitions[1].Transition != TransitionSliceCreated || transitions[2].Transition != string(ItemExecuting) || transitions[1].PlanGen != 1 || transitions[1].SliceCreatedSeq != 7 || transitions[1].SliceAfterSeq["I1.1"] != 7 {
		t.Fatalf("unexpected transitions: %+v", transitions)
	}
	engine := &Engine{state: state, transitions: transitions}
	legacy, err := engine.PublisherBatch("default", "example", 1)
	if err != nil || len(legacy.Transitions) != 1 || legacy.More || legacy.Transitions[0].Transition != string(ItemExecuting) {
		t.Fatalf("legacy: %+v, %v", legacy, err)
	}
	batch, err := engine.PublisherBatchWithOptions("default", "example", 1, BatchOptions{SliceLifecycle: true})
	if err != nil || len(batch.Transitions) != 3 || batch.More {
		t.Fatalf("opt-in: %+v, %v", batch, err)
	}
	batch.Transitions[1].SliceAfterSeq["I1.1"] = 99
	if transitions[1].SliceAfterSeq["I1.1"] != 7 {
		t.Fatal("cached transition mutated")
	}
}
