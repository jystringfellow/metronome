package ado

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestPublisherSnapshotAllocationBudget(t *testing.T) {
	state := publishState{Slices: map[string]sliceWork{}, Items: map[string]publishedItem{}}
	for i := range 250 {
		key := fmt.Sprintf("AB#12/I3.%d/g1", i)
		state.Slices[key] = sliceWork{Ref: "AB#12", ItemID: "I3", SliceID: key, Gen: 1, Created: int64(i), Title: "Example"}
	}
	var snapshot publishState
	allocations := testing.AllocsPerRun(3, func() { snapshot = clonePublishState(state) })
	if !reflect.DeepEqual(state, snapshot) {
		t.Fatal("snapshot changed publisher state")
	}
	t.Logf("snapshot allocations: %.0f", allocations)
	if allocations > 512 {
		t.Fatalf("cloning 250 bindings allocated %.0f objects; budget 512", allocations)
	}
}

func TestPublisherSnapshotPreservesStateAndIsolation(t *testing.T) {
	work := sliceWork{Failures: 2, FailedRound: "round", Ref: "AB#12", ItemID: "I3", SliceID: "I3.1", Gen: 1, Created: 5, Adopted: 3, ID: 101, Title: "Example", State: "New", Links: []string{"https://example.com/pr/1"}, Retire: true, Attempted: true, Finalize: true, LookupOnly: true, Predecessors: []int{102}, After: []string{"I3.2"}, SyncLinks: true}
	for _, state := range []publishState{
		{},
		{Slices: map[string]sliceWork{}, Pending: map[string]sliceWork{}, Ambiguous: map[string]sliceWork{}, Items: map[string]publishedItem{}, Round: &sliceRound{}, MetronomeHealth: &mirrorHealth{Omitted: map[string]omittedIssue{}, TrackedRefs: map[string]int64{}, Issues: []mirrorIssue{}}, Completed: []string{}, mirrorFieldsPresent: true},
		{Failure: "queue_full", SliceType: "Task", Config: "example", Seq: 12, Completed: []string{"completed"}, mirrorFieldsPresent: true,
			Items:  map[string]publishedItem{"AB#12": {AdoptedSeq: 3, State: "Active", Baseline: "source", Assigned: "pat", Linked: []string{"https://example.com/pr/1"}, Taken: true}},
			Slices: map[string]sliceWork{"bound": work}, Pending: map[string]sliceWork{"pending": work}, Ambiguous: map[string]sliceWork{"uncertain": work},
			Round:           &sliceRound{RateLimited: true, ID: "round", Drained: true, Hold: true, Counts: map[string]int{"AB#12": 1}},
			MetronomeHealth: &mirrorHealth{UnresolvedOverflow: 1, UnresolvedOverflowRounds: 2, UnresolvedOverflowAgeRound: "round", Omitted: map[string]omittedIssue{"omitted": {Rounds: 2, AgeRound: "round", CreateHold: true, Completing: 1, Count: 1, Ref: "AB#12", Adopted: 3, Code: "retry_exhausted"}}, HasPending: true, Config: "example", TrackedRefs: map[string]int64{"AB#12": 3}, Issues: []mirrorIssue{{Rounds: 2, AgeRound: "round", CreateHold: true, Key: "issue", Code: "queue_full", Summary: "Retry later", Ref: "AB#12", Adopted: 3}}, IssuesOverflow: 1}},
	} {
		before, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		var expected publishState
		if err := json.Unmarshal(before, &expected); err != nil {
			t.Fatal(err)
		}
		if state.Slices != nil && expected.Slices == nil {
			expected.Slices = map[string]sliceWork{}
		}
		if state.Pending != nil && expected.Pending == nil {
			expected.Pending = map[string]sliceWork{}
		}
		if state.Ambiguous != nil && expected.Ambiguous == nil {
			expected.Ambiguous = map[string]sliceWork{}
		}
		if expected.Round != nil && expected.Round.Counts == nil {
			expected.Round.Counts = map[string]int{}
		}
		copy := clonePublishState(state)
		if !reflect.DeepEqual(expected, copy) {
			t.Fatalf("snapshot differs from persisted representation:\n%+v\n%+v", expected, copy)
		}
		for _, entries := range []map[string]sliceWork{copy.Slices, copy.Pending, copy.Ambiguous} {
			for key, value := range entries {
				value.Links[0], value.After[0], value.Predecessors[0] = "changed", "changed", 999
				delete(entries, key)
			}
		}
		for key, value := range copy.Items {
			value.Linked[0] = "changed"
			delete(copy.Items, key)
		}
		if len(copy.Completed) > 0 {
			copy.Completed[0] = "changed"
		}
		if copy.Round != nil {
			copy.Round.ID = "changed"
			copy.Round.Counts["AB#12"] = 999
		}
		if copy.MetronomeHealth != nil {
			copy.MetronomeHealth.Config = "changed"
			delete(copy.MetronomeHealth.Omitted, "omitted")
			delete(copy.MetronomeHealth.TrackedRefs, "AB#12")
			if len(copy.MetronomeHealth.Issues) > 0 {
				copy.MetronomeHealth.Issues[0].Summary = "changed"
			}
		}
		after, err := json.Marshal(state)
		if err != nil || string(before) != string(after) {
			t.Fatal("mutating a snapshot changed its source", err)
		}
	}
}
