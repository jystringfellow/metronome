package flow

import (
	"context"
	"strings"
	"testing"
)

type holdTestStore struct {
	events []Event
}

func (store *holdTestStore) Load(context.Context) ([]Event, error) { return store.events, nil }

func (store *holdTestStore) Append(_ context.Context, events []Event) ([]Event, error) {
	for index := range events {
		events[index].Seq = int64(len(store.events) + index + 1)
	}
	store.events = append(store.events, events...)
	return events, nil
}

func TestMergeAndReviewAsksDoNotHoldClaims(t *testing.T) {
	ctx := t.Context()
	eng, err := NewEngine(ctx, DefaultConfig(), &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := eng.state
	state.Items["I1"] = &Item{ID: "I1", Status: ItemExecuting, Workstream: DefaultWorkstream, Slices: []string{"I1.1", "I1.2"}}
	for _, sliceID := range state.Items["I1"].Slices {
		state.Slices[sliceID] = &Slice{ID: sliceID, ItemID: "I1", Status: SliceQueued, Workstream: DefaultWorkstream}
		subject := Subject{Kind: SubjectSlice, ID: sliceID}
		for _, ask := range []AskType{AskMerge, AskReview} {
			id := sliceID + "-" + string(ask)
			state.Flags[id] = &Flag{ID: id, Subject: subject, Ask: ask, Owner: "pat"}
		}
		if view := state.SliceView(sliceID); len(view.HoldAsks) != 0 {
			t.Fatal(view.HoldAsks)
		}
	}
	state.Slices["I1.2"].WaitsOn = []string{"I1.1"}
	state.Slices["I1.2"].After = []string{"I1.1"}
	result, err := eng.Claim(ctx, "r1", "", "r1", "", "I1.1")
	if claim, ok := ClaimFrom(result); err != nil || !ok || claim.SliceID != "I1.1" {
		t.Fatal(result, err)
	}
	_, err = eng.Claim(ctx, "r2", "", "r2", "", "")
	if CodeOf(err) != CodeNoWork || !strings.Contains(err.Error(), "I1.2 waits on") || strings.Contains(err.Error(), "held:") {
		t.Fatal(err)
	}
	for id := range state.Flags {
		if strings.Contains(err.Error(), id) {
			t.Fatalf("no_work mentioned %s: %v", id, err)
		}
	}
}
