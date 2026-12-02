package flow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func applyNotifyEvent(t *testing.T, state *State, typ string, at time.Time, payload any) Event {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	seq := state.lastSeq + 1
	event := Event{ID: fmt.Sprintf("event-%d", seq), Seq: seq, Type: typ, Data: data, At: at}
	if err := state.Apply(event); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestWaits(t *testing.T) {
	state := NewState()
	now := time.Now()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Owner: "pat", Approver: "sam"}
	state.Items["I2"] = &Item{ID: "I2", Workstream: "default", Owner: "pat"}
	state.Items["I3"] = &Item{ID: "I3", Workstream: "other", Owner: "pat"}
	for _, sl := range []*Slice{
		{ID: "S1", ItemID: "I1", Workstream: "default", Approvers: []string{"sam", "pat", "sam", ""}},
		{ID: "S2", ItemID: "I1", Workstream: "default", Approvers: []string{""}},
		{ID: "S3", ItemID: "I2", Workstream: "default"},
		{ID: "S4", ItemID: "I3", Workstream: "other"},
	} {
		state.Slices[sl.ID] = sl
		applyNotifyEvent(t, state, EvPRReadyForReview, now, sliceRef{SliceID: sl.ID})
	}
	for _, flag := range []flagRaised{
		{FlagID: "F1", Subject: Subject{Kind: SubjectItem, ID: "I1"}, Owner: "pat"},
		{FlagID: "F2", Subject: Subject{Kind: SubjectSlice, ID: "S1"}, Owner: "sam"},
		{FlagID: "F3", Subject: Subject{Kind: SubjectItem, ID: "I1"}},
		{FlagID: "F4", Subject: Subject{Kind: SubjectItem, ID: "I1"}, Owner: "pat"},
		{FlagID: "F5", Subject: Subject{Kind: SubjectItem, ID: "I3"}, Owner: "pat"},
		{FlagID: "F6", Subject: Subject{Kind: SubjectSlice, ID: "S4"}, Owner: "pat"},
	} {
		applyNotifyEvent(t, state, EvFlagRaised, now, flag)
	}
	state.Flags["F4"].Closed = true
	assert := func(want []NotifiedPair) {
		t.Helper()
		var got []NotifiedPair
		for _, pair := range state.Waits("default") {
			if !pair.Since.Equal(now) || pair.ID != WaitPairID(pair.Wait, pair.Person) {
				t.Fatal(pair)
			}
			got = append(got, NotifiedPair{Wait: pair.Wait, Person: pair.Person})
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("waits = %v; want %v", got, want)
		}
	}
	want := []NotifiedPair{{"ask:F1", "pat"}, {"ask:F2", "sam"}, {"review:S1@1", "pat"}, {"review:S1@1", "sam"}, {"review:S2@2", "sam"}, {"review:S3@3", "pat"}}
	assert(want)
	first := state.Waits("default")
	if first[2].ID == first[3].ID || !reflect.DeepEqual(first, state.Waits("default")) {
		t.Fatal("ids are not stable and distinct per person")
	}
	applyNotifyEvent(t, state, EvWaitsNotified, now, waitsNotified{Waits: want[:1]})
	assert(want[1:])
	state.Flags["F2"].RaisedAt = now.Add(-time.Hour)
	state.Flags["F0"] = &Flag{ID: "F0", Owner: "pat", Subject: Subject{Kind: SubjectItem, ID: "I1"}, RaisedAt: now}
	carry := []string{first[5].ID, first[0].ID, first[4].ID, first[5].ID, "missing"}
	wantBatch := []NotifiedPair{want[5], want[4], want[1], {"ask:F0", "pat"}, want[2], want[3]}
	for _, limit := range []int{1, 2, 1000} {
		batch := state.NotifyBatch("default", carry, limit)
		if len(batch) != min(limit, len(wantBatch)) {
			t.Fatal(batch)
		}
		for index, pair := range batch {
			want := wantBatch[index]
			if pair.Wait != want.Wait || pair.Person != want.Person || pair.ID != WaitPairID(want.Wait, want.Person) {
				t.Fatalf("batch[%d] = %v; want %+v", index, pair, want)
			}
		}
	}
}

func TestNotifyBatchRecordBudget(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default"}
	for index := range 1000 {
		id := fmt.Sprintf("F%d", index)
		state.Flags[id] = &Flag{ID: id, Owner: strings.Repeat("<", 256), Subject: Subject{Kind: SubjectItem, ID: "I1"}}
	}
	batch := state.NotifyBatch("default", nil, 1000)
	var pairs []NotifiedPair
	for _, pair := range batch {
		pairs = append(pairs, NotifiedPair{Wait: pair.Wait, Person: pair.Person})
	}
	encoded, err := json.Marshal(waitsNotified{Waits: pairs})
	if err != nil || len(batch) == 0 || len(batch) == 1000 || len(encoded) > NotifyRecordBudget || len(encoded) < NotifyRecordBudget-2000 {
		t.Fatalf("batch count %d, encoded size %d, error %v", len(batch), len(encoded), err)
	}
}

func TestReviewWaitKey(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Owner: "pat"}
	state.Slices["S1"] = &Slice{ID: "S1", ItemID: "I1", Workstream: "default", Status: SliceSubmitted}
	now := time.Now()
	apply := func(typ string, payload any) Event {
		now = now.Add(time.Minute)
		return applyNotifyEvent(t, state, typ, now, payload)
	}
	assert := func(event Event) {
		t.Helper()
		waits := state.Waits("default")
		if len(waits) != 1 || waits[0].Wait != fmt.Sprintf("review:S1@%d", event.Seq) || !waits[0].Since.Equal(event.At) {
			t.Fatalf("after %s: waits = %v", event.Type, waits)
		}
	}
	apply(EvPROpened, prOpened{SliceID: "S1", Repo: "acme/app", Number: 1, HeadSHA: "old"})
	first := apply(EvPRReadyForReview, sliceRef{SliceID: "S1"})
	assert(first)
	apply(EvPROpened, prOpened{SliceID: "S1", Repo: "acme/app", Number: 1, HeadSHA: "new"})
	assert(first)
	apply(EvPRReadyForReview, sliceRef{SliceID: "S1"})
	assert(first)
	apply(EvChecksCompleted, checksCompleted{SliceID: "S1", HeadSHA: "new"})
	if waits := state.Waits("default"); len(waits) != 0 {
		t.Fatal(waits)
	}
	assert(apply(EvReworkFixed, reworkFixed{SliceID: "S1", HeadSHA: "fixed"}))
	apply(EvPRApproved, prApproved{SliceID: "S1", HeadSHA: "fixed"})
	apply(EvApprovalWithdrawn, sliceRef{SliceID: "S1"})
	if waits := state.Waits("default"); len(waits) != 0 {
		t.Fatal(waits)
	}
	assert(apply(EvPRReadyForReview, sliceRef{SliceID: "S1"}))
}

func TestMovedAskWaitsNotifiedEvent(t *testing.T) {
	state := NewState()
	state.Items["I1"] = &Item{ID: "I1", Workstream: "default", Owner: "pat"}
	now := time.Now()
	applyNotifyEvent(t, state, EvFlagRaised, now, flagRaised{FlagID: "F1", Subject: Subject{Kind: SubjectItem, ID: "I1"}, Owner: "pat"})
	first := state.Waits("default")[0]
	recordedAt := now.Add(time.Minute)
	event := applyNotifyEvent(t, state, EvWaitsNotified, recordedAt, waitsNotified{Waits: []NotifiedPair{{first.Wait, first.Person}}})
	if string(event.Data) != `{"waits":[{"wait":"ask:F1","person":"pat"}]}` {
		t.Fatal(string(event.Data))
	}
	if transitions, err := state.ApplyTransitions(event); err != nil || len(transitions) != 0 {
		t.Fatalf("transitions = %v, %v", transitions, err)
	}
	applyNotifyEvent(t, state, EvItemOwnerChanged, recordedAt, itemOwnerChanged{ItemID: "I1", Owner: "sam", Previous: "pat", Flags: []string{"F1"}})
	batch := state.NotifyBatch("default", []string{first.ID}, 100)
	if len(batch) != 1 || batch[0].Wait != first.Wait || batch[0].Person != "sam" || batch[0].ID == first.ID {
		t.Fatal(batch)
	}
	if !state.notified[notifyPairKey(first.Wait, first.Person)].Equal(recordedAt) {
		t.Fatal("previous delivery was not retained with the envelope time")
	}
	event.Type = "waits_notified_v2"
	if err := NewState().Apply(event); err == nil || !strings.Contains(err.Error(), "unknown event type") {
		t.Fatalf("unknown event: %v", err)
	}
}
