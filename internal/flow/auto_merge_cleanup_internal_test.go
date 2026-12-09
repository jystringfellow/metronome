package flow

import (
	"reflect"
	"testing"
	"time"
)

func TestFinishAutoMergeHoldEndsOncePerCommand(t *testing.T) {
	for _, attempt := range []string{"", "attempt"} {
		t.Run("attempt="+attempt, func(t *testing.T) {
			fixture := func() *State {
				s := NewState()
				s.Items["I1"] = &Item{ID: "I1", Status: ItemExecuting, Slices: []string{"I1.1"}}
				s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Status: SliceApproved, HoldsReview: true}
				return s
			}
			s := fixture()
			var history []Event
			apply := func(events []Event) {
				t.Helper()
				for _, event := range events {
					if err := s.Apply(event); err != nil {
						t.Fatal(err)
					}
					history = append(history, event)
				}
			}
			start := func(id string, attemptID string) {
				d := &decider{s: s, requestID: id, now: time.Unix(100, 0)}
				d.emit(EvAutoMergeHoldStarted, autoMergeEvent{SliceID: "I1.1", Hold: &AutoMergeHold{HeadSHA: "head", AttemptID: attemptID}})
				d.emit(EvFlagRaised, flagRaised{FlagID: id, Subject: Subject{Kind: SubjectSlice, ID: "I1.1"}, Ask: AskAutoMergeHold})
				apply(d.events)
			}
			start("first", attempt)
			sl := s.Slices["I1.1"]
			if sl.HoldsReview {
				t.Fatal("hold retained review reservation")
			}
			d := &decider{s: s, requestID: "finish", now: time.Unix(101, 0)}
			if attempt != "" {
				d.cancelAutoMergeHold(sl, "ordinary cancellation")
				if len(d.events) != 0 {
					t.Fatal("ordinary cancellation ended an active attempt", d.events)
				}
			}
			d.finishAutoMergeHold(sl, "finished")
			d.cancelAutoMergeHold(sl, "later cancellation")
			d.finishAutoMergeHold(sl, "repeated finalization")
			if len(d.events) != 2 || d.events[0].Type != EvAutoMergeHoldCancelled || d.events[1].Type != EvFlagResolved {
				t.Fatal("expected one terminal hold event and one flag closure", d.events)
			}
			apply(d.events)
			if sl.AutoMergeHold != nil || sl.AutoMergeHoldGen != 2 || !sl.HoldsReview || !s.Flags["first"].Closed {
				t.Fatal("hold cleanup lost reservation or advanced generation twice", sl, s.Flags["first"])
			}
			start("second", "")
			next := &decider{s: s, requestID: "cancel", now: time.Unix(102, 0)}
			next.cancelAutoMergeHold(sl, "new command")
			apply(next.events)
			if sl.AutoMergeHold != nil || sl.AutoMergeHoldGen != 4 || !sl.HoldsReview || !s.Flags["second"].Closed {
				t.Fatal("command-local bookkeeping suppressed later cleanup", sl, s.Flags["second"])
			}
			replayed := fixture()
			for _, event := range history {
				if err := replayed.Apply(event); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(s, replayed) {
				t.Fatal("hold cleanup replay changed state")
			}
		})
	}
}
