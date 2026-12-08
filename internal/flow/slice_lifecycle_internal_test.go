package flow

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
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
	batch.Transitions[1].SliceAfter[0] = "mutated"
	if transitions[1].SliceAfterSeq["I1.1"] != 7 || transitions[1].SliceAfter[0] != "I1.1" {
		t.Fatal("cached transition mutated")
	}
}

// Lifecycle-only sequences must not consume legacy page capacity or imply More.
func TestLegacyLifecyclePagination(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Source: "example", SourceTarget: "target"}
	state.Workstreams["default"].Sources = map[string]*StoredSource{"example": {Target: "target", PublishTarget: "publish", Paired: true}}
	base := Transition{Workstream: "default", ItemID: "I1", SliceID: "I1.1", PlanGen: 1, SliceCreatedSeq: 1}
	var records []Transition
	for _, record := range []struct {
		seq  int64
		kind string
	}{
		{1, TransitionSliceCreated}, {1, "claimed"}, {1, "asked"},
		{2, TransitionSliceUpdated}, {3, "submitted"}, {4, TransitionSliceSuperseded},
	} {
		tr := base
		tr.Seq, tr.Transition = record.seq, record.kind
		records = append(records, tr)
	}
	engine := &Engine{state: state, transitions: records}
	for _, route := range []string{"transitions", "publisher", "source"} {
		t.Run(route, func(t *testing.T) {
			var cursor int64
			for page, expected := range [][]string{{"claimed", "asked"}, {"submitted"}, {}} {
				state.Publishers[publisherKey("default", "example", "")] = PublisherCursor{Seq: cursor}
				state.Publishers[publisherKey("default", "example", "publish")] = PublisherCursor{Seq: cursor}
				var batch PublishBatch
				var err error
				switch route {
				case "transitions":
					batch.Transitions, batch.More = engine.Transitions("default", cursor, 1)
					batch.Cursor = cursor
				case "publisher":
					batch, err = engine.PublisherBatch("default", "example", 1)
				case "source":
					batch, err = engine.SourcePublisherBatch(t.Context(), "default", "example", 1)
				}
				if err != nil || batch.Cursor != cursor || batch.More != (page == 0) || len(batch.Transitions) != len(expected) {
					t.Fatalf("page %d: %+v, %v", page, batch, err)
				}
				for i, record := range batch.Transitions {
					if record.Transition != expected[i] {
						t.Fatal(record)
					}
					data, _ := json.Marshal(record)
					var fields map[string]any
					json.Unmarshal(data, &fields)
					for _, field := range []string{"plan_gen", "slice_created_seq", "slice_title", "slice_after", "slice_after_seq", "slice_cutover", "superseded"} {
						if _, ok := fields[field]; ok {
							t.Fatalf("legacy field %s in %s", field, data)
						}
					}
					cursor = record.Seq
				}
			}
		})
	}
}

func TestSliceLifecycleAmendMetadata(t *testing.T) {
	for _, change := range []string{"title", "dependency", "notes", "criteria"} {
		t.Run(change, func(t *testing.T) {
			state := NewState()
			it := &Item{ID: "I1", Workstream: "default", Status: ItemExecuting, planGen: 2, Slices: []string{"I1.1"}}
			it.RetiredCriteria = map[string]RetiredCriteria{"I1.2": {Criteria: []string{"retired"}, CriteriaMetadata: CriteriaMetadata{CriteriaRevision: 3}}}
			state.Items[it.ID] = it
			state.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: it.ID, Title: "Original", Status: SliceQueued, planGen: 2, createdSeq: 7, Criteria: []string{"original"}, CriteriaMetadata: CriteriaMetadata{CriteriaRevision: 1, CriteriaRevisedBy: "owner", CriteriaRevisedReason: "clarified"}}
			replacement := SliceSpec{Replaces: 1, Title: "Original", Notes: "new notes", Criteria: []string{"original"}}
			before := state.Slices["I1.1"].CriteriaMetadata.Clone()
			if change == "criteria" {
				replacement.Criteria = []string{"amended"}
			}
			if change == "title" {
				replacement.Title = "Revised"
			}
			if change == "dependency" {
				replacement.After = []int{2}
			}
			it.Amend = &PlanAmend{Patch: []SliceSpec{replacement, {Title: "Appended", Criteria: []string{"restored"}}, {Title: "Dependent", After: []int{2}}}}
			records, err := state.ApplyTransitions(Event{ID: "amend/0", Seq: 10, Type: EvAmendApproved, Actor: "owner", At: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), Data: json.RawMessage(`{"item_id":"I1"}`)})
			want := 3
			if change == "notes" || change == "criteria" {
				want = 2
			}
			if err != nil || len(records) != want {
				t.Fatal(records, err)
			}
			revised := state.Slices["I1.1"]
			if change == "criteria" {
				if revised.CriteriaRevision != 2 || revised.CriteriaRevisedBy != "" || revised.CriteriaRevisedReason != "" || len(revised.CriteriaHistory) != 1 {
					t.Fatal(revised)
				}
				entry := revised.CriteriaHistory[0]
				if entry.EventID != "amend/0" || entry.Actor != "owner" || entry.At.IsZero() || entry.Origin != EvAmendApproved || entry.PreviousRevision != 1 {
					t.Fatal(entry)
				}
			} else if !reflect.DeepEqual(revised.CriteriaMetadata, before) {
				t.Fatal("metadata-only amend changed criteria attribution", revised)
			}
			for i, record := range records[:2] {
				if record.Transition != TransitionSliceCreated || record.PlanGen != 2 || record.SliceCreatedSeq != 10 || record.SliceTitle == "" {
					t.Fatal(i, record)
				}
			}
			restored := state.Slices["I1.2"]
			if restored.CriteriaRevision != 4 || len(restored.CriteriaHistory) != 1 || restored.CriteriaHistory[0].PreviousRevision != 3 || restored.CriteriaHistory[0].Origin != EvAmendApproved {
				t.Fatal("amend lost retired criteria generation", restored)
			}
			if records[1].SliceAfterSeq["I1.2"] != 10 {
				t.Fatal(records[1])
			}
			if want == 3 {
				record := records[2]
				if record.Transition != TransitionSliceUpdated || record.SliceID != "I1.1" || record.PlanGen != 2 || record.SliceCreatedSeq != 7 {
					t.Fatal(record)
				}
				if change == "dependency" && record.SliceAfterSeq["I1.2"] != 10 {
					t.Fatal(record)
				}
			}
		})
	}
}

func TestSliceLifecycleWithdrawalStatus(t *testing.T) {
	for _, queued := range []bool{false, true} {
		state := NewState()
		state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Status: ItemExecuting, PlanApprovedBy: "team", planGen: 1, Slices: []string{"I1.1"}}
		state.Slices["I1.1"] = &Slice{ID: "I1.1", Status: SliceQueued, planGen: 1, createdSeq: 3}
		data, _ := json.Marshal(planSentBack{ItemID: "I1", SliceIDs: []string{"I1.1"}, Queued: queued})
		records, err := state.ApplyTransitions(Event{Seq: 5, Type: EvPlanSentBack, Data: data})
		want := "planning"
		if queued {
			want = "ready"
		}
		if err != nil || len(records) != 2 || records[0].Transition != TransitionSliceSuperseded || records[0].SliceCreatedSeq != 3 || records[0].PlanGen != 1 || records[1].Transition != want {
			t.Fatal(records, err)
		}
	}
}
