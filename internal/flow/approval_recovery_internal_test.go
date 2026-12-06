package flow

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestRestoreApprovalRejectsHumanReworkAfterObservation(t *testing.T) {
	ctx := t.Context()
	storage := &holdTestStore{}
	cfg := DefaultConfig()
	now := func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) }
	eng, err := NewEngine(ctx, cfg, storage, now)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.SyncBacklog(ctx, "source", "", "", []BacklogItem{{Ref: "example-1", Title: "Example", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "planner", "", "", "I1"))
	ok(eng.ProposePlan(ctx, "planner", "", "I1", []SliceSpec{{Title: "Example", Repo: "acme/app"}}, ""))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", new(1)))
	result, err := eng.Claim(ctx, "runner", "", "runner", "", "")
	ok(result, err)
	claim, found := ClaimFrom(result)
	if !found {
		t.Fatal(result)
	}
	ok(eng.Submit(ctx, "runner", "", claim.RunID, "metronome/I1.1"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "head"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	ok(eng.PRApprovedWith(ctx, "github", "", "I1.1", "head", "rev", "User", true))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head", false))
	var observed keptApproval
	eng.View(func(s *State) { observed = s.Slices["I1.1"].keptApproval })
	if observed != (keptApproval{}) {
		t.Fatal("unexpected kept approval before rework", observed)
	}
	ok(eng.PRRework(ctx, "github", "", "I1.1", "head", ResumeChecksFailedAfterApproval, "red", ReworkOutcome{}))
	before, err := json.Marshal(eng.state)
	if err != nil {
		t.Fatal(err)
	}
	seq := eng.LastSeq()
	result, err = eng.execute(ctx, "github", "stale-observation", func(d *decider) error {
		return d.restoreApproval(d.s.Slices["I1.1"], "head", "", "", observed, nil)
	})
	if CodeOf(err) != CodeConflict || len(result.Events) != 0 || eng.LastSeq() != seq {
		t.Fatal("stale observation consumed human approval", result, err)
	}
	after, err := json.Marshal(eng.state)
	if err != nil || string(after) != string(before) {
		t.Fatal("rejected recovery changed state", err)
	}
	sl := eng.state.Slices["I1.1"]
	if sl.Status != SliceQueued || sl.ReworkEvent == "" || sl.keptApproval != (keptApproval{Head: "head", By: "rev", Kind: "human"}) {
		t.Fatal("human approval is no longer available for a fresh retry", sl)
	}
	replayed, err := NewEngine(ctx, cfg, storage, now)
	if err != nil || !reflect.DeepEqual(eng.state, replayed.state) {
		t.Fatal("replay differs after rejected recovery", err)
	}
}
