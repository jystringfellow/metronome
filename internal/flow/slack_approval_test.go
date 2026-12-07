package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

var askPrincipal = flow.SlackDecision{Team: "T1", User: "U1", Channel: "D1", TS: "123.0001"}

func slackPlanHarness(t *testing.T, amend bool) *harness {
	t.Helper()
	var h *harness
	if amend {
		h = amendHarness(t, false, true)
		claim, result := claimAmend(h, "planner", "", "I1")
		h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", claim.RunID, "I1", amendPatch()))
	} else {
		h = newHarness(t, nil)
		h.backlog(1)
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
		h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", amendSpecs, exampleDecisions(), ""))
	}
	h.cfg.Operators = append(h.cfg.Operators, "pat", "sam")
	h.eng = h.reload()
	return h
}

func postSlackApproval(h *harness, actionable bool) flow.SlackAskMessage {
	h.t.Helper()
	for _, ask := range h.eng.SlackAsks() {
		if ask.Action != "approve" {
			continue
		}
		m := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}, Recipient: askPrincipal.User, Action: ask.Action, PlanRevision: ask.PlanRevision, AmendRevision: ask.AmendRevision}
		if !actionable {
			m.Recipient, m.Action, m.PlanRevision, m.AmendRevision = "", "", 0, 0
		}
		h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
		return m
	}
	h.t.Fatal("no eligible approval")
	return flow.SlackAskMessage{}
}

func TestSlackApprovalParityAndReplay(t *testing.T) {
	for _, amend := range []bool{false, true} {
		t.Run(map[bool]string{false: "plan", true: "amend"}[amend], func(t *testing.T) {
			h := slackPlanHarness(t, amend)
			m := postSlackApproval(h, true)
			events, _ := h.store.Load(ctx())
			boardStore := store.NewMemory()
			if _, err := boardStore.Append(ctx(), events); err != nil {
				t.Fatal(err)
			}
			board, err := flow.NewEngine(ctx(), h.cfg, boardStore, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			revision := m.PlanRevision
			if amend {
				revision = m.AmendRevision
			}
			want := h.ok(board.ApprovePlanDecisions(ctx(), m.Person, "board", "I1", nil, &revision, nil))

			result := h.ok(h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			if len(result.Events) != len(want.Events) {
				t.Fatalf("events: %+v / %+v", result, want)
			}
			for i, ev := range result.Events {
				if ev.Type != want.Events[i].Type || ev.Actor != want.Events[i].Actor {
					t.Fatal("command event mismatch")
				}
				var gotData, wantData map[string]any
				json.Unmarshal(ev.Data, &gotData)
				json.Unmarshal(want.Events[i].Data, &wantData)
				if ev.Type == flow.EvPlanApproved || ev.Type == flow.EvAmendApproved {
					if gotData["via"] != "slack" || gotData["slack_team_id"] != "T1" || gotData["slack_user_id"] != "U1" {
						t.Fatal(gotData)
					}
					delete(gotData, "via")
					delete(gotData, "slack_team_id")
					delete(gotData, "slack_user_id")
				}
				if !reflect.DeepEqual(gotData, wantData) {
					t.Fatalf("payload mismatch: %v / %v", gotData, wantData)
				}
			}
			before := h.eng.LastSeq()
			for _, engine := range []*flow.Engine{h.eng, h.reload()} {
				replay := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
				if !replay.Duplicate || engine.LastSeq() != before {
					t.Fatal("replay wrote events")
				}
				wrong := askPrincipal
				wrong.User = "U2"
				if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, wrong); err == nil {
					t.Fatal("mismatched replay accepted")
				}
				if receipt, ok := engine.SlackAskReceipt(m.FlagID, m.OwnedSeq); !ok || receipt != m {
					t.Fatal("lost historical receipt")
				}
			}
		})
	}
}

func TestSlackApprovalRefusalsWriteNothing(t *testing.T) {
	for _, amend := range []bool{false, true} {
		for _, change := range []string{"tier three", "unknown", "defaulted", "non board", "wrong owner", "moved back", "closed", "superseded", "buttonless", "self proposed hand", "self proposed claimant", "canceled", "timed out"} {
			if amend && change == "defaulted" {
				continue
			}
			t.Run(map[bool]string{false: "plan/", true: "amend/"}[amend]+change, func(t *testing.T) {
				h := slackPlanHarness(t, amend)
				m := postSlackApproval(h, change != "buttonless")
				decisionCtx := ctx()
				switch change {
				case "tier three", "unknown", "defaulted", "self proposed hand", "self proposed claimant":
					h.eng.View(func(s *flow.State) {
						it := s.Items["I1"]
						switch change {
						case "tier three":
							it.ConfirmedTier = 3
						case "unknown":
							it.PredictedTier = 9
						case "defaulted":
							it.TierDefaulted = true
							it.PlanConfirmedTier = false
						case "self proposed hand", "self proposed claimant":
							source := "hand"
							if change == "self proposed claimant" {
								source = "claimant"
							}
							if amend {
								it.Amend.Source = source
								it.Amend.ProposedBy = "pat"
							} else {
								it.ProposalSource = source
								it.ProposedBy = "pat"
								it.HandProposer = "pat"
							}
						}
					})
				case "non board":
					h.cfg.Operators = []string{"operator"}
					h.eng = h.reload()
				case "wrong owner":
					m.Person = "sam"
				case "moved back":
					h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
					h.ok(h.eng.SetOwner(ctx(), "sam", "", "I1", "pat"))
				case "closed":
					h.eng.View(func(s *flow.State) { s.Flags[m.FlagID].Closed = true })
				case "superseded":
					if amend {
						rev := h.item("I1").Amend.Revision
						h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "revise", &rev))
						claim, result := claimAmend(h, "planner", "", "I1")
						h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", claim.RunID, "I1", amendPatch()))
					} else {
						h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", amendSpecs, ""))
					}
				case "buttonless": // The durable receipt contains no action evidence.
				case "canceled":
					var cancel context.CancelFunc
					decisionCtx, cancel = context.WithCancel(ctx())
					cancel()
				case "timed out":
					h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "blocking", "pat"))
					h.clock.advance(h.cfg.AskTimeout + 1)
				}
				before := h.eng.LastSeq()
				stored, _ := h.store.Load(ctx())
				_, err := h.eng.ApproveSlackPlan(decisionCtx, m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
				// A pending amend is deliberately not parked by an unrelated answer timeout.
				if amend && change == "timed out" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil {
					t.Fatal("accepted unsafe approval")
				}
				after, _ := h.store.Load(ctx())
				if h.eng.LastSeq() != before || !reflect.DeepEqual(stored, after) {
					t.Fatal("refusal wrote events")
				}
			})
		}
	}
}

type lostApprovalStore struct {
	flow.Store
	lost       bool
	cancel     context.CancelFunc
	loads      int
	loadErr    error
	skipCommit bool
}

func (s *lostApprovalStore) Load(ctx context.Context) ([]flow.Event, error) {
	s.loads++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.Store.Load(ctx)
}

func (s *lostApprovalStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	approval := false
	for _, ev := range events {
		if ev.Type == flow.EvPlanApproved {
			approval = true
		}
	}
	if approval && !s.lost {
		s.lost = true
		if s.skipCommit {
			return nil, errors.New("append failed before commit")
		}
		if s.cancel != nil {
			s.cancel()
			if ctx.Err() != nil {
				return nil, errors.New("commit context canceled")
			}
		}
		_, err := s.Store.Append(ctx, events)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("acknowledgement lost")
	}
	return s.Store.Append(ctx, events)
}
func TestSlackApprovalLostAcknowledgement(t *testing.T) {
	h := slackPlanHarness(t, false)
	m := postSlackApproval(h, true)
	commandCtx, cancel := context.WithCancel(ctx())
	defer cancel()
	wrapped := &lostApprovalStore{Store: h.store, cancel: cancel}
	engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = engine.ApproveSlackPlan(commandCtx, m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
		t.Fatal(err)
	}
	before, _ := h.store.Load(ctx())
	result := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
	after, _ := h.store.Load(ctx())
	if !result.Duplicate || !reflect.DeepEqual(before, after) {
		t.Fatal("retry did not recover exactly once")
	}
}

func TestSlackApprovalReceiptValidationAndLatePost(t *testing.T) {
	for _, change := range []string{"recipient only", "action only", "missing revision", "two revisions", "negative revision", "move metadata", "close metadata", "invalid recipient", "valid late post"} {
		t.Run(change, func(t *testing.T) {
			h := slackPlanHarness(t, false)
			var ask flow.SlackAsk
			for _, candidate := range h.eng.SlackAsks() {
				if candidate.Action == "approve" {
					ask = candidate
				}
			}
			m := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "123.0001"}, Recipient: "U1", Action: "approve", PlanRevision: ask.PlanRevision}
			switch change {
			case "recipient only":
				m.Action, m.PlanRevision = "", 0
			case "action only":
				m.Recipient, m.PlanRevision = "", 0
			case "missing revision":
				m.PlanRevision = 0
			case "two revisions":
				m.AmendRevision = 1
			case "negative revision":
				m.PlanRevision = -1
			case "move metadata":
				m.Op = flow.SlackAskMove
			case "close metadata":
				m.Op = flow.SlackAskClose
			case "invalid recipient":
				m.Recipient = "invalid"
			case "valid late post":
				h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", nil, &ask.PlanRevision, nil))
			}
			before := h.eng.LastSeq()
			stored, _ := h.store.Load(ctx())
			_, err := h.eng.RecordSlackAskMessage(ctx(), m)
			if change == "valid late post" {
				if err != nil {
					t.Fatal(err)
				}
				replayed := h.reload()
				receipt, ok := replayed.SlackAskReceipt(m.FlagID, m.OwnedSeq)
				if !ok || receipt != m {
					t.Fatal("late receipt lost", receipt)
				}
				before = replayed.LastSeq()
				if _, err := replayed.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); err == nil || replayed.LastSeq() != before {
					t.Fatal("late receipt authorized closed work")
				}
			} else {
				after, _ := h.store.Load(ctx())
				if err == nil || h.eng.LastSeq() != before || !reflect.DeepEqual(stored, after) {
					t.Fatal("malformed receipt accepted", err)
				}
			}
		})
	}
}

func TestSlackApprovalNormalClicksDoNotLoad(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "approve", true: "stale"}[stale], func(t *testing.T) {
			h := slackPlanHarness(t, false)
			m := postSlackApproval(h, true)
			wrapped := &lostApprovalStore{Store: h.store, lost: true}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			wrapped.loadErr = errors.New("history read unavailable")
			if stale {
				h.ok(engine.ApprovePlanDecisions(ctx(), "pat", "board", "I1", nil, &m.PlanRevision, nil))
			}
			before := engine.LastSeq()
			result, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
			if wrapped.loads != 1 {
				t.Fatalf("click reloaded history %d times", wrapped.loads-1)
			}
			if stale {
				if err == nil || errors.Is(err, flow.ErrSlackCommitUncertain) || engine.LastSeq() != before {
					t.Fatal("stale click not refused before commit", err)
				}
			} else {
				if err != nil || result.Duplicate {
					t.Fatal("normal approval depended on history read", err)
				}
				h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
				if wrapped.loads != 1 {
					t.Fatal("verified replay reloaded history")
				}
			}
		})
	}
}

func TestSlackApprovalUncertaintyIsClearedAfterRecovery(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(map[bool]string{false: "committed", true: "absent"}[absent], func(t *testing.T) {
			h := slackPlanHarness(t, false)
			m := postSlackApproval(h, true)
			wrapped := &lostApprovalStore{Store: h.store, skipCommit: absent}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			if wrapped.loads != 1 {
				t.Fatal("first attempt reloaded history")
			}
			before, _ := h.store.Load(ctx())
			wrapped.loadErr = errors.New("recovery read unavailable")
			if _, err = engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal("lost uncertainty on failed recovery", err)
			}
			after, _ := h.store.Load(ctx())
			if !reflect.DeepEqual(before, after) {
				t.Fatal("failed recovery wrote events")
			}
			wrapped.loadErr = nil
			result := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			if result.Duplicate == absent {
				t.Fatal("incorrect recovered outcome")
			}
			if wrapped.loads != 3 {
				t.Fatal("recovery did not load exactly once per retry", wrapped.loads)
			}
			wrapped.loadErr = errors.New("read should not be attempted after recovery")
			replay := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			if !replay.Duplicate || wrapped.loads != 3 {
				t.Fatal("uncertainty was not cleared")
			}
		})
	}
}

func TestPlanProposalConfirmationKeepsEffectPayload(t *testing.T) {
	for _, slack := range []bool{false, true} {
		t.Run(map[bool]string{false: "board", true: "slack"}[slack], func(t *testing.T) {
			h := slackPlanHarness(t, false)
			proposal := h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{"tier":2}`)))
			decisionCtx, key := proposalAuth("pat"), "board-confirm"
			if slack {
				view, ok := h.eng.SlackProposal(proposal.ProposalID)
				if !ok {
					t.Fatal("missing proposal")
				}
				h.ok(h.eng.RecordSlackDelivery(ctx(), proposal.ProposalID, false, flow.SlackReceipt{Team: askPrincipal.Team, Recipient: askPrincipal.User, Channel: askPrincipal.Channel, TS: askPrincipal.TS, Buttons: true, Revision: view.Revision}))
				decisionCtx, key = flow.WithSlackDecision(ctx(), askPrincipal), "slack:"+proposal.ProposalID+":confirm"
			}
			result := h.ok(h.eng.ConfirmAction(decisionCtx, "pat", key, proposal.ProposalID))
			effect, decision := false, false
			for _, ev := range result.Events {
				data := proposalData(t, ev)
				if ev.Type == flow.EvPlanApproved {
					effect = true
					for _, field := range []string{"via", "slack_team_id", "slack_user_id"} {
						if _, ok := data[field]; ok {
							t.Fatalf("proposal effect acquired direct audit %s: %s", field, ev.Data)
						}
					}
				}
				if slack && ev.Type == flow.EvActionConfirmed {
					decision = true
					if data["via"] != "slack" || data["slack_team_id"] != askPrincipal.Team || data["slack_user_id"] != askPrincipal.User {
						t.Fatal("missing proposal decision audit", data)
					}
				}
			}
			if !effect || (slack && !decision) {
				t.Fatal("missing proposal effect/decision")
			}
		})
	}
}

func TestSlackApprovalUsesOneTimeSnapshot(t *testing.T) {
	for _, amend := range []bool{false, true} {
		t.Run(map[bool]string{false: "plan", true: "amend"}[amend], func(t *testing.T) {
			h := slackPlanHarness(t, amend)
			h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "blocking", "pat"))
			m := postSlackApproval(h, true)
			now, calls := h.clock.Now(), 0
			engine, err := flow.NewEngine(ctx(), h.cfg, h.store, func() time.Time {
				calls++
				if calls == 1 {
					return now
				}
				return now.Add(h.cfg.AskTimeout + time.Second)
			})
			if err != nil {
				t.Fatal(err)
			}
			calls = 0
			view, ok := engine.SlackAsk(m.SlackAskSpan)
			if !ok || view.Action != "approve" || calls != 1 {
				t.Fatal("projection crossed clock snapshots", view, calls)
			}
			calls = 0
			result := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			if calls != 1 {
				t.Fatal("approval read multiple timestamps", calls)
			}
			for _, event := range result.Events {
				if !event.At.Equal(now) {
					t.Fatal("event time differs from admission snapshot", event)
				}
			}
		})
	}
}
