package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestSlackTickInvalidationParity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	boundary := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, kind := range []string{"planning", "planning run", "planning stall", "amend run", "amend queued", "amend pending", "amend parked", "slice run", "slice stalled", "slice flagged", "slice review"} {
		for _, delta := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
			for _, answer := range []bool{false, true} {
				for _, flagSet := range []int{0, 1, 2} {
					t.Run(fmt.Sprintf("%s/%s/answer=%t/flags=%d", kind, delta, answer, flagSet), func(t *testing.T) {
						s := NewState()
						now := boundary.Add(delta)
						it := &Item{ID: "I1", Status: ItemPlanning, Workstream: DefaultWorkstream, AutoApproval: &AutoApproval{NoticeID: "F1"}}
						s.Items[it.ID] = it
						sl := &Slice{ID: "I1.1", ItemID: it.ID, Workstream: DefaultWorkstream, Status: SliceQueued}
						s.Slices[sl.ID] = sl
						it.Slices = []string{sl.ID}
						subject := Subject{Kind: SubjectItem, ID: it.ID}
						switch kind {
						case "planning run":
							it.PlanRunID = "R1"
							s.Runs["R1"] = &Run{ID: "R1", Stage: "plan", ItemID: it.ID, LeaseUntil: boundary.Add(-cfg.StallTimeout)}
						case "planning stall":
							it.PlanStalledAt = boundary.Add(-cfg.StallTimeout)
						case "amend run", "amend queued", "amend pending", "amend parked":
							it.Status = ItemExecuting
							it.Amend = &PlanAmend{Phase: "queued"}
							it.PlanStalledAt = boundary.Add(-cfg.StallTimeout)
							if kind == "amend run" {
								it.PlanRunID = "R1"
								s.Runs["R1"] = &Run{ID: "R1", Stage: "plan", ItemID: it.ID, LeaseUntil: boundary.Add(-cfg.StallTimeout)}
							}
							if kind == "amend pending" {
								it.Amend.Phase = "proposed"
								it.Amend.Revision = 5
								it.Amend.Flag = "F2"
							}
							if kind == "amend parked" {
								it.HoldsPlan = false
								it.PlanStalledAt = time.Time{}
							}
						case "slice run", "slice stalled", "slice flagged", "slice review":
							it.Status = ItemExecuting
							subject = Subject{Kind: SubjectSlice, ID: sl.ID}
							switch kind {
							case "slice run":
								sl.Status = SliceRunning
								s.Runs["R1"] = &Run{ID: "R1", Stage: "execute", ItemID: it.ID, SliceID: sl.ID, LeaseUntil: boundary.Add(-cfg.StallTimeout)}
							case "slice stalled":
								sl.Status = SliceStalled
								sl.StalledAt = boundary.Add(-cfg.StallTimeout)
							case "slice flagged":
								sl.Status = SliceFlagged
							case "slice review":
								sl.Status = SlicePROpen
							}
						}
						// The auto-approval notice and an unrelated slice flag survive amend parking.
						for i, ask := range []AskType{AskDecide, AskApprove, AskReview, AskMerge, AskReply, AskVerify} {
							if flagSet == 0 || (flagSet == 1 && i > 0) {
								continue
							}
							id := fmt.Sprintf("F%d", i+1)
							s.Flags[id] = &Flag{ID: id, Subject: subject, Ask: ask, Owner: "pat", TimeoutAt: boundary}
						}
						s.Flags["slice"] = &Flag{ID: "slice", Subject: Subject{Kind: SubjectSlice, ID: sl.ID}, Ask: AskVerify, Owner: "pat"}
						if answer {
							s.Flags["answer"] = &Flag{ID: "answer", Subject: subject, Ask: AskAnswer, TimeoutAt: boundary}
						}
						if subject.Kind == SubjectItem && flagSet == 2 {
							s.Flags["dropped-pr"] = &Flag{ID: "dropped-pr", Subject: subject, Ask: AskDecide, Owner: "pat", DroppedPR: &DroppedPRObservation{SliceID: "I1.2", Repo: "acme/app", Number: 42}}
							if s.tickWouldCloseFlag(s.Flags["dropped-pr"], now, cfg) {
								t.Fatal("tick would close dropped PR flag")
							}
						}
						before, err := json.Marshal(s)
						if err != nil {
							t.Fatal(err)
						}
						closed := map[string]bool{}
						for id, f := range s.Flags {
							closed[id] = s.tickWouldCloseFlag(f, now, cfg)
							engine := &Engine{state: s, cfg: cfg}
							view := SlackAsk{SlackAskSpan: SlackAskSpan{Person: f.Owner}, Op: SlackAskPost}
							engine.slackAskAction(&view, f, now)
							if view.Action != "" {
								t.Fatalf("ineligible flag %s exposed approval: %+v", id, view)
							}
						}
						parkItem, parkAmend := s.tickWouldParkItem(it, now, cfg), s.tickWouldParkAmend(it, now, cfg)
						after, _ := json.Marshal(s)
						if !reflect.DeepEqual(before, after) {
							t.Fatal("predicate mutated state")
						}
						d := &decider{s: s, cfg: cfg, now: now, actor: "metronome"}
						d.tick()
						actual := map[string]bool{}
						var itemParked, amendParked bool
						for _, ev := range d.events {
							switch ev.Type {
							case EvFlagResolved, EvFlagTimedOut:
								var p flagRef
								if err := json.Unmarshal(ev.Data, &p); err != nil {
									t.Fatal(err)
								}
								actual[p.FlagID] = true
							case EvItemParked:
								itemParked = true
							case EvAmendParked:
								amendParked = true
							}
						}
						if parkItem != itemParked || parkAmend != amendParked {
							t.Fatalf("parking differs: item %t/%t amend %t/%t", parkItem, itemParked, parkAmend, amendParked)
						}
						for id, want := range closed {
							if actual[id] != want {
								t.Fatalf("flag %s predicate=%t tick=%t events=%+v", id, want, actual[id], d.events)
							}
						}
						if it.Amend != nil {
							for _, id := range []string{"F1", "slice"} {
								if closed[id] {
									t.Fatalf("unrelated flag %s invalidated", id)
								}
							}
						}
					})
				}
			}
		}
	}
}

func TestSlackAskActionTierAndAssociation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	eng, err := NewEngine(t.Context(), cfg, &holdTestStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream, Status: ItemPlanning, ProposalRevision: 3, ProposalFlag: "F1", Proposal: []SliceSpec{{Title: "Example", Repo: "acme/app"}}}
	eng.state.Items[it.ID] = it
	f := &Flag{ID: "F1", Subject: Subject{Kind: SubjectItem, ID: it.ID}, Ask: AskApprove, Owner: "pat"}
	eng.state.Flags[f.ID] = f
	for _, amend := range []bool{false, true} {
		if amend {
			it.Status = ItemExecuting
			it.Amend = &PlanAmend{Flag: "F1", Revision: 4, Source: proposalRun, Phase: "proposed", Patch: []SliceSpec{{Title: "Example", Repo: "acme/app"}}}
		}
		it.PredictedTier, it.ConfirmedTier, it.TierDefaulted, it.tierConfirmed = 0, 0, false, false
		for _, unrelated := range []Flag{
			{ID: "manual", Subject: f.Subject, Ask: AskApprove, Owner: "pat"},
			{ID: "notice", Subject: f.Subject, Ask: AskDecide, Owner: "pat"},
			{ID: "slice", Subject: Subject{Kind: SubjectSlice, ID: "I1.1"}, Ask: AskApprove, Owner: "pat"},
		} {
			it.AutoApproval = &AutoApproval{NoticeID: "notice"}
			eng.state.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: it.ID, Workstream: DefaultWorkstream, Status: SliceQueued}
			view := SlackAsk{SlackAskSpan: SlackAskSpan{Person: "pat"}, Op: SlackAskPost}
			eng.slackAskAction(&view, &unrelated, eng.clock())
			if view.Action != "" {
				t.Fatalf("amend=%t unrelated flag %s exposed approval", amend, unrelated.ID)
			}
		}

		for _, tier := range []int{-1, 0, 1, 2, 3, 4} {
			for _, defaulted := range []bool{false, true} {
				for _, confirmed := range []bool{false, true} {
					it.PredictedTier, it.ConfirmedTier, it.TierDefaulted, it.tierConfirmed = tier, 0, defaulted, confirmed
					view := SlackAsk{SlackAskSpan: SlackAskSpan{Person: "pat"}, Op: SlackAskPost}
					eng.slackAskAction(&view, f, eng.clock())
					want := tier >= 0 && tier < 3 && (!defaulted || confirmed)
					if (view.Action == "approve") != want {
						t.Fatalf("amend=%t tier=%d defaulted=%t confirmed=%t: %+v", amend, tier, defaulted, confirmed, view)
					}
				}
			}
		}
	}
}

func TestSlackApprovalCanceledWhileWaitingForEngine(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Operators = []string{"pat"}
	storage := &holdTestStore{}
	eng, err := NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	commandCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng.mu.Lock()
	entered, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(entered)
		_, err := eng.ApproveSlackPlan(commandCtx, "pat", "F1", 1, SlackDecision{})
		done <- err
	}()
	<-entered
	cancel()
	eng.mu.Unlock()
	if err := <-done; err != context.Canceled || eng.LastSeq() != 0 || len(storage.events) != 0 {
		t.Fatal("expired lock waiter wrote events", err)
	}
}

func TestSlackAskReceiptTierDecoding(t *testing.T) {
	base := `{"flag_id":"F1","person":"pat","owned_seq":1,"op":"post","recipient_id":"U1","action":"approve","plan_revision":2,"team_id":"T1","channel":"D1","ts":"1.1"`
	for _, test := range []struct {
		name, fields string
		valid        bool
		tier         *int
	}{
		{name: "legacy absent", fields: `}`, valid: true},
		{name: "explicit zero", fields: `,"tier":0}`, valid: true, tier: new(int)},
		{name: "null", fields: `,"tier":null}`},
		{name: "duplicate", fields: `,"tier":1,"tier":0}`},
		{name: "unknown", fields: `,"shown_tier":0}`},
		{name: "fraction", fields: `,"tier":0.5}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := json.RawMessage(base + test.fields)
			receipt, err := decodeSlackReceipt[SlackAskMessage](raw)
			if (err == nil) != test.valid {
				t.Fatal(receipt, err)
			}
			if test.valid && (!reflect.DeepEqual(receipt.Tier, test.tier) || !slackPayloadMatches[SlackAskMessage](raw, raw)) {
				t.Fatal("tier presence or value lost")
			}
		})
	}
}

func TestSlackAskPostedFieldPresence(t *testing.T) {
	base := `{"flag_id":"F1","person":"pat","owned_seq":1,"op":"post","team_id":"T1","channel":"D1","ts":"1.1"`
	for _, test := range []struct {
		fields string
		valid  bool
		ref    *string
	}{
		{`}`, true, nil},
		{`,"posted_ref":""}`, true, new(string)},
		{`,"posted_ref":null}`, false, nil},
		{`,"posted_ref":"` + string([]byte{0xff}) + `"}`, false, nil},
	} {
		data := json.RawMessage(base + test.fields)
		receipt, err := decodeSlackReceipt[SlackAskMessage](data)
		if (err == nil) != test.valid || (test.valid && !reflect.DeepEqual(receipt.PostedRef, test.ref)) {
			t.Fatalf("%q: %+v %v", data, receipt, err)
		}
	}
}

func TestSlackAskCloseOutcomeWording(t *testing.T) {
	for _, reason := range []string{"PR merged", "PR closed", "PR closed without merging", "PR approved", "PR changes requested", "review rework requested", "PR checks failed"} {
		for _, kind := range []AskType{AskReview, AskMerge, AskAnswer, AskApprove} {
			for _, resolution := range []flagResolution{flagClosedWithoutAnswer, flagAnswered} {
				s := NewState()
				flag := &Flag{ID: "F1", Ask: kind, Closed: true, Answer: reason, AnsweredBy: "github", resolution: resolution}
				s.slackAskOwners[flag.ID] = []slackAskOwner{{person: "pat", seq: 1, post: SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}}
				want, resolver := "Closed without answer", "github"
				if resolution == flagAnswered {
					want = "Answered"
				} else if kind == AskReview || kind == AskMerge {
					switch reason {
					case "PR merged":
						want, resolver = "Closed: PR merged", ""
					case "PR closed", "PR closed without merging":
						want, resolver = "Closed: PR closed", ""
					case "PR approved", "PR changes requested", "review rework requested":
						if kind == AskReview {
							want, resolver = "Closed: review submitted", ""
						}
					}
				}
				view, ok := s.slackAsk(flag, 0, time.Now())
				if !ok || view.Resolution != want || view.Resolver != resolver || view.Question != "" {
					t.Fatalf("%s %s %s: %+v", reason, kind, resolution, view)
				}
				flag.Outcome = "timed_out"
				view, ok = s.slackAsk(flag, 0, time.Now())
				if !ok || view.Resolution != "Timed out" || view.Resolver != "" {
					t.Fatal(view)
				}
			}
		}
	}
}
