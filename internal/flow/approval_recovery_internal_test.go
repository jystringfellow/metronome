package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		return d.restoreApproval(d.s.Slices["I1.1"], "head", "", "", observed, nil, nil)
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

type recoveryVerifierFunc func(context.Context, ApprovalScope) (ApprovalEvidence, error)

func (f recoveryVerifierFunc) VerifyApproval(ctx context.Context, scope ApprovalScope) (ApprovalEvidence, error) {
	return f(ctx, scope)
}

func TestKeptHumanApprovalRetryIsAtomic(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, mode := range []string{"transient", "pusher", "stale occurrence"} {
			t.Run(fmt.Sprintf("%s/explicit=%v", mode, explicit), func(t *testing.T) {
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
				ok(eng.PRRework(ctx, "github", "", "I1.1", "head", ResumeChecksFailedAfterApproval, "red", ReworkOutcome{}))

				calls := 0
				unavailable := errors.New("GitHub temporarily unavailable")
				cfg.ApprovalVerifier = recoveryVerifierFunc(func(_ context.Context, scope ApprovalScope) (ApprovalEvidence, error) {
					calls++
					if calls == 1 {
						return ApprovalEvidence{}, unavailable
					}
					return ApprovalEvidence{SliceID: scope.Slice.ID, ReviewID: "review-1", HeadSHA: scope.Slice.PR.HeadSHA, By: scope.By, AuthorType: "User", CanWrite: true, Kind: "human"}, nil
				})
				eng, err = NewEngine(ctx, cfg, storage, now)
				if err != nil {
					t.Fatal(err)
				}
				before, err := NewEngine(ctx, cfg, storage, now)
				if err != nil {
					t.Fatal(err)
				}
				seq := eng.LastSeq()
				event, by := "", ""
				if explicit {
					event = eng.state.Slices["I1.1"].ReworkEvent
				}
				if mode == "pusher" {
					by = "runner"
				}
				if mode == "stale occurrence" {
					event = "obsolete-event"
				}
				result, err = eng.ReworkFixedWith(ctx, "github", "retry", "I1.1", "acme/app", 7, "head", by, event)
				if mode == "transient" {
					if !errors.Is(err, unavailable) || calls != 1 {
						t.Fatal(result, err, calls)
					}
				} else if CodeOf(err) != CodeConflict || calls != 0 {
					t.Fatal(result, err, calls)
				}
				if len(result.Events) != 0 || eng.LastSeq() != seq || eng.Seen("retry") || !reflect.DeepEqual(before.state, eng.state) {
					t.Fatal("failed recovery changed state or consumed request", result)
				}
				replayed, err := NewEngine(ctx, cfg, storage, now)
				if err != nil || !reflect.DeepEqual(eng.state, replayed.state) {
					t.Fatal("failed recovery replay differs", err)
				}
				if mode != "transient" {
					return
				}
				result, err = eng.ReworkFixedWith(ctx, "github", "retry", "I1.1", "acme/app", 7, "head", "", event)
				ok(result, err)
				sl := eng.state.Slices["I1.1"]
				if calls != 2 || sl.Status != SliceApproved || sl.PR.ApprovedBy != "rev" || sl.PR.ApprovedKind != "human" || sl.keptApproval != (keptApproval{}) {
					t.Fatal("retry failed to restore original approval", sl, calls)
				}
				seq = eng.LastSeq()
				result, err = eng.ReworkFixedWith(ctx, "github", "retry", "I1.1", "acme/app", 7, "head", "", event)
				ok(result, err)
				if !result.Duplicate || calls != 2 || eng.LastSeq() != seq {
					t.Fatal("duplicate repeated verification", result, calls)
				}
				replayed, err = NewEngine(ctx, cfg, storage, now)
				if err != nil || !reflect.DeepEqual(eng.state, replayed.state) {
					t.Fatal("successful recovery replay differs", err)
				}
			})
		}
	}
}
