package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestReviewReworkRemembersCarriedCommandAndReplays(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	h.clock.advance(time.Minute)
	h.ok(h.eng.ReviewReworkFenced(ctx(), "github", "", flow.ReviewReworkRequest{SliceID: sl.ID, HeadSHA: sl.PR.HeadSHA, Trigger: "command", By: "pat", CommandID: "C1",
		Comments: []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", Text: "fix it"}}}))
	before := h.slice(sl.ID)
	if !slices.Equal(before.CarriedCommands, []string{"C1"}) {
		t.Fatalf("carried = %v", before.CarriedCommands)
	}
	h.eng = h.reload()
	if !reflect.DeepEqual(before, h.slice(sl.ID)) {
		t.Fatal("replay changed slice", h.slice(sl.ID))
	}
}

// A log written before trusted feedback counted at any time carries neither field; replaying it
// must give the same state as before, with the time floor still in force.
func TestPreChangeLogReplaysWithTimeFloor(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("example")
	h.toReview(claim.SliceID)
	sl := h.slice(claim.SliceID)
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		var data map[string]json.RawMessage
		if json.Unmarshal(events[i].Data, &data) != nil {
			continue
		}
		delete(data, "feedback_any_time")
		delete(data, "command_id")
		events[i].Data, _ = json.Marshal(data)
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	got := h.slice(sl.ID)
	if got.PR == nil || got.PR.FeedbackAnyTime || len(got.CarriedCommands) != 0 || got.PR.HeadSHA != sl.PR.HeadSHA || got.Status != sl.Status {
		t.Fatalf("pre-change replay differs: %+v", got.PR)
	}
}
