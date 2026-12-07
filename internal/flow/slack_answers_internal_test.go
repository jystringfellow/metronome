package flow

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestSlackAnswerEligibilityTickAndParkedAmend(t *testing.T) {
	for _, phase := range []string{"queued", "parked"} {
		for _, subject := range []string{SubjectItem, SubjectSlice} {
			t.Run(fmt.Sprintf("%s/%s", phase, subject), func(t *testing.T) {
				now := time.Now()
				cfg := DefaultConfig()
				cfg.Operators = []string{"pat"}
				eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, func() time.Time { return now })
				if err != nil {
					t.Fatal(err)
				}
				it := &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream, Status: ItemExecuting, PredictedTier: 1, ConfirmedTier: 1, PlanStalledAt: now.Add(-2 * cfg.StallTimeout), Amend: &PlanAmend{Phase: phase}}
				eng.state.Items[it.ID] = it
				target := Subject{Kind: SubjectItem, ID: it.ID}
				if subject == SubjectSlice {
					target = Subject{Kind: SubjectSlice, ID: "I1.1"}
					eng.state.Slices[target.ID] = &Slice{ID: target.ID, ItemID: it.ID, Workstream: DefaultWorkstream, Status: SliceQueued}
				}
				f := &Flag{ID: "F1", Subject: target, Ask: AskVerify, Owner: "pat"}
				eng.state.Flags[f.ID] = f
				if subject == SubjectItem {
					it.AutoApproval = &AutoApproval{NoticeID: f.ID}
				}
				span := SlackAskSpan{FlagID: f.ID, Person: "pat", OwnedSeq: 1}
				eng.state.slackAskOwners[f.ID] = []slackAskOwner{{person: "pat", seq: 1, action: "answer", recipient: "U1", post: SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "123.1"}}}
				principal := SlackDecision{Team: "T1", User: "U1", Channel: "D1", TS: "123.1"}
				if eng.state.tickWouldCloseFlag(f, now, cfg) {
					t.Fatal("fixture would close")
				}
				view := SlackAsk{SlackAskSpan: span, Op: SlackAskPost}
				eng.slackAskAction(&view, f, now)
				if view.Action != "answer" {
					t.Fatal("surviving ask excluded")
				}
				if _, err := eng.CanAnswerSlackAsk(t.Context(), "pat", f.ID, 1, principal); err != nil {
					t.Fatal(err)
				}
				if _, err := eng.AnswerSlackAsk(t.Context(), "pat", f.ID, 1, "ok", principal); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestSlackAnswerTierAndBoardOnlyKinds(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream, Status: ItemExecuting}
	eng.state.Items[it.ID] = it
	eng.state.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: it.ID, Workstream: DefaultWorkstream, Status: SliceQueued}
	for _, subject := range []Subject{{Kind: SubjectItem, ID: "I1"}, {Kind: SubjectSlice, ID: "I1.1"}} {
		for _, ask := range []AskType{AskDecide, AskAnswer, AskVerify, AskApprove, AskMerge, AskReview, AskReply} {
			f := &Flag{ID: "F1", Subject: subject, Ask: ask, Owner: "pat", TimeoutAt: eng.clock().Add(time.Hour)}
			eng.state.Flags[f.ID] = f
			span := SlackAskSpan{FlagID: f.ID, Person: "pat", OwnedSeq: 1}
			eng.state.slackAskOwners[f.ID] = []slackAskOwner{{person: "pat", seq: 1, action: "answer", recipient: "U1", post: SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "123.1"}}}
			for _, tier := range []int{-1, 0, 1, 2, 3, 9} {
				for _, defaulted := range []bool{false, true} {
					for _, signoff := range []bool{false, true} {
						it.PredictedTier, it.ConfirmedTier, it.TierDefaulted, it.tierConfirmed = tier, 0, defaulted, false
						it.ReleaseSignoff = ""
						if signoff {
							it.ReleaseSignoff = f.ID
						}
						allowed := tier >= 0 && tier < 3 && !defaulted && !signoff && (ask == AskDecide || ask == AskAnswer || ask == AskVerify || (ask == AskApprove && subject.Kind == SubjectSlice))
						view := SlackAsk{SlackAskSpan: span, Op: SlackAskPost}
						eng.slackAskAction(&view, f, eng.clock())
						if (view.Action == "answer") != allowed {
							t.Fatalf("%v %s tier=%d defaulted=%t signoff=%t: %+v", subject, ask, tier, defaulted, signoff, view)
						}
						if !allowed {
							before := eng.LastSeq()
							if _, err := eng.AnswerSlackAsk(t.Context(), "pat", f.ID, 1, "ok", SlackDecision{Team: "T1", User: "U1", Channel: "D1", TS: "123.1"}); err == nil || eng.LastSeq() != before {
								t.Fatal("forged answer accepted")
							}
						}
					}
				}
			}
		}
	}
}

func TestSlackAnswerCanceledWhileWaitingForEngine(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, precheck := range []bool{false, true} {
		commandCtx, cancel := context.WithCancel(t.Context())
		eng.mu.Lock()
		entered := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(entered)
			if precheck {
				_, err := eng.CanAnswerSlackAsk(commandCtx, "pat", "F1", 1, SlackDecision{})
				done <- err
			} else {
				_, err := eng.AnswerSlackAsk(commandCtx, "pat", "F1", 1, "ok", SlackDecision{})
				done <- err
			}
		}()
		<-entered
		cancel()
		eng.mu.Unlock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if eng.LastSeq() != 0 {
			t.Fatal("canceled command wrote events")
		}
	}
}

func TestSlackAnswerTickInvalidationWritesNothing(t *testing.T) {
	now := time.Now()
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	storage := &holdTestStore{}
	eng, err := NewEngine(t.Context(), cfg, storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	it := &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream, Status: ItemPlanning, PredictedTier: 1, PlanRunID: "R1"}
	eng.state.Items[it.ID] = it
	run := &Run{ID: "R1", Stage: "plan", ItemID: it.ID, LeaseUntil: now.Add(cfg.Lease)}
	eng.state.Runs[run.ID] = run
	flag := &Flag{ID: "F1", Subject: Subject{Kind: SubjectItem, ID: it.ID}, Ask: AskVerify, Owner: "pat", Question: "Proceed?"}
	eng.state.Flags[flag.ID] = flag
	span := SlackAskSpan{FlagID: flag.ID, Person: "pat", OwnedSeq: 1}
	eng.state.slackAskOwners[flag.ID] = []slackAskOwner{{person: "pat", seq: span.OwnedSeq, action: "answer", recipient: "U1", post: SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "123.1"}}}
	principal := SlackDecision{Team: "T1", User: "U1", Channel: "D1", TS: "123.1"}
	if question, err := eng.CanAnswerSlackAsk(t.Context(), span.Person, span.FlagID, span.OwnedSeq, principal); err != nil || question != flag.Question {
		t.Fatalf("fixture not eligible before stall: %q %v", question, err)
	}
	run.LeaseUntil = now.Add(-cfg.StallTimeout)
	if flag.answerTimedOut(now) || !eng.state.tickWouldCloseFlag(flag, now, cfg) {
		t.Fatal("fixture must be tick-invalidated without an answer timeout")
	}
	before := eng.LastSeq()
	view := SlackAsk{SlackAskSpan: span, Op: SlackAskPost}
	eng.slackAskAction(&view, flag, now)
	if view.Action != "" {
		t.Fatal("tick-invalidated ask offered a button")
	}
	if question, err := eng.CanAnswerSlackAsk(t.Context(), span.Person, span.FlagID, span.OwnedSeq, principal); CodeOf(err) != CodeConflict || question != "" {
		t.Fatalf("precheck returned %q, %v", question, err)
	}
	if _, err := eng.AnswerSlackAsk(t.Context(), span.Person, span.FlagID, span.OwnedSeq, "ok", principal); CodeOf(err) != CodeConflict {
		t.Fatal("tick-invalidated answer not refused", err)
	}
	if eng.LastSeq() != before || len(storage.events) != 0 || flag.Closed || run.Closed || it.Status != ItemPlanning {
		t.Fatal("refusal ticked or appended events")
	}
}
