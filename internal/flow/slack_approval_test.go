package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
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
		m := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}, Recipient: askPrincipal.User, Action: ask.Action, PlanRevision: ask.PlanRevision, AmendRevision: ask.AmendRevision, Tier: &ask.Tier}
		if !actionable {
			m.Recipient, m.Action, m.PlanRevision, m.AmendRevision = "", "", 0, 0
			m.Tier = nil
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
				if receipt, ok := engine.SlackAskReceipt(m.FlagID, m.OwnedSeq); !ok || !reflect.DeepEqual(receipt, m) {
					t.Fatal("lost historical receipt")
				}
			}
		})
	}
}

func TestSlackApprovalRefusalsWriteNothing(t *testing.T) {
	for _, amend := range []bool{false, true} {
		for _, change := range []string{"tier three", "unknown", "defaulted", "non board", "wrong owner", "moved back", "closed", "superseded", "buttonless", "canceled", "timed out"} {
			if amend && (change == "defaulted" || change == "timed out") {
				continue
			}
			t.Run(map[bool]string{false: "plan/", true: "amend/"}[amend]+change, func(t *testing.T) {
				h := slackPlanHarness(t, amend)
				m := postSlackApproval(h, change != "buttonless")
				decisionCtx := ctx()
				switch change {
				case "tier three", "unknown", "defaulted":
					// These include historical states the current intake deliberately
					// will not overwrite. Replay the corresponding event fixture.
					rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
						if ev.Type == flow.EvItemAdded && data["item_id"] == "I1" {
							switch change {
							case "tier three":
								data["predicted_tier"] = 3
							case "unknown":
								data["predicted_tier"] = 9
							case "defaulted":
								data["tier_defaulted"] = true
							}
						}
						if amend && change == "tier three" && ev.Type == flow.EvPlanApproved {
							data["confirmed_tier"] = 3
						}
						if amend && change == "unknown" && ev.Type == flow.EvPlanApproved {
							data["confirmed_tier"] = 9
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
					revision := m.PlanRevision
					if amend {
						revision = m.AmendRevision
					}
					h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "board-close", "I1", nil, &revision, nil))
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
	lost              bool
	cancel            context.CancelFunc
	loads             int
	loadErr           error
	skipCommit        bool
	partialProjection bool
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
		if ev.Type == flow.EvPlanApproved || ev.Type == flow.EvAmendApproved {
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
		stored, err := s.Store.Append(ctx, events)
		if err != nil {
			return nil, err
		}
		if s.partialProjection {
			broken := append([]flow.Event{}, stored...)
			broken[len(broken)-1].Type = "unrecognized_event"
			return broken, nil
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
	for _, change := range []string{"recipient only", "action only", "missing revision", "two revisions", "negative revision", "move metadata", "close metadata", "invalid recipient", "tier three", "negative tier", "tier only", "valid late post", "buttonless revision", "buttonless amend revision", "buttonless tier", "buttonless two revisions", "invalid posted ref", "invalid posted title", "posted control", "posted format", "posted edit"} {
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
			case "tier three":
				m.Tier = intp(3)
			case "negative tier":
				m.Tier = intp(-1)
			case "tier only":
				m.Tier = intp(0)
				m.Recipient, m.Action, m.PlanRevision = "", "", 0
			case "invalid recipient":
				m.Recipient = "invalid"
			case "valid late post":
				h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", nil, &ask.PlanRevision, nil))
			case "buttonless revision", "buttonless amend revision", "buttonless tier", "buttonless two revisions":
				m.Recipient, m.Action = "", ""
				if change == "buttonless amend revision" {
					m.PlanRevision, m.AmendRevision = 0, 1
				}
				if change == "buttonless tier" {
					m.Tier = intp(0)
				}
				if change == "buttonless two revisions" {
					m.AmendRevision = 1
				}
			case "invalid posted ref":
				value := string([]byte{0xff})
				m.PostedRef = &value
			case "invalid posted title":
				value := strings.Repeat("界", 161)
				m.PostedTitle = &value
			case "posted control":
				value := "title\n"
				m.PostedTitle = &value
			case "posted format":
				value := "title\u200b"
				m.PostedTitle = &value
			case "posted edit":
				m.Op, m.Action, m.Recipient, m.PlanRevision = flow.SlackAskClose, "", "", 0
				m.PostedRef = new(string)
			}
			before := h.eng.LastSeq()
			stored, _ := h.store.Load(ctx())
			_, err := h.eng.RecordSlackAskMessage(ctx(), m)
			if change == "valid late post" || change == "buttonless revision" || change == "buttonless amend revision" {
				if err != nil {
					t.Fatal(err)
				}
				replayed := h.reload()
				receipt, ok := replayed.SlackAskReceipt(m.FlagID, m.OwnedSeq)
				if !ok || !reflect.DeepEqual(receipt, m) {
					t.Fatal("late receipt lost", receipt)
				}
				before = replayed.LastSeq()
				if _, err := replayed.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); err == nil || replayed.LastSeq() != before {
					t.Fatal("late receipt authorized closed work")
				}
				if change != "valid late post" {
					disable := flow.SlackAskMessage{SlackAskSpan: m.SlackAskSpan, SlackAskCoordinates: m.SlackAskCoordinates, Op: flow.SlackAskDisable}
					if _, err := replayed.RecordSlackAskMessage(ctx(), disable); err == nil || replayed.LastSeq() != before {
						t.Fatal("buttonless receipt permitted disable")
					}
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

// Rewrite only explicit historical event fixtures, then replay through NewEngine.
// Intake keeps tiers fixed after creation, so current commands cannot produce
// every legacy or future tier state that Slack must nevertheless refuse.
func rewriteSlackHistory(h *harness, change func(*flow.Event, map[string]any)) {
	h.t.Helper()
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range events {
		var data map[string]any
		if err := json.Unmarshal(events[i].Data, &data); err != nil {
			h.t.Fatal(err)
		}
		change(&events[i], data)
		events[i].Data, err = json.Marshal(data)
		if err != nil {
			h.t.Fatal(err)
		}
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
}

func TestSlackAmendApprovalSurvivesUnrelatedAnswerTimeout(t *testing.T) {
	h := slackPlanHarness(t, true)
	m := postSlackApproval(h, true)
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "blocking", "pat"))
	h.clock.advance(h.cfg.AskTimeout + 1)
	h.ok(h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
}

func TestSlackApprovalFencesOtherWritesUntilRecovery(t *testing.T) {
	for _, amend := range []bool{false, true} {
		for _, absent := range []bool{false, true} {
			t.Run(fmt.Sprintf("amend=%t/absent=%t", amend, absent), func(t *testing.T) {
				h := slackPlanHarness(t, amend)
				// A later tick has real work to commit.
				h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "blocking", "pat"))
				m := postSlackApproval(h, true)
				wrapped := &lostApprovalStore{Store: h.store, skipCommit: absent}
				engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal(err)
				}
				before, _ := h.store.Load(ctx())
				wrapped.loadErr = errors.New("recovery read unavailable")
				revision := m.PlanRevision
				if amend {
					revision = m.AmendRevision
				}
				if _, err := engine.ApprovePlanDecisions(ctx(), m.Person, "board-after-loss", "I1", nil, &revision, nil); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal("board bypassed approval fence", err)
				}
				// Receipt retries must not create receipt uncertainty that blocks recovery.
				edit := flow.SlackAskMessage{SlackAskSpan: m.SlackAskSpan, Op: flow.SlackAskDisable, SlackAskCoordinates: m.SlackAskCoordinates}
				if _, err := engine.RecordSlackAskMessage(ctx(), edit); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal("receipt bypassed fence", err)
				}
				if _, err := engine.ApproveSlackPlan(ctx(), "pat", "F999", 1, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal("other approval bypassed fence", err)
				}
				h.clock.advance(h.cfg.AskTimeout + 1)
				if _, err := engine.Tick(ctx()); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal("tick bypassed approval fence", err)
				}
				after, _ := h.store.Load(ctx())
				if !reflect.DeepEqual(before, after) {
					t.Fatal("fenced attempts changed durable history")
				}
				// No Slack redelivery is needed: the next board write recovers.
				h.clock.advance(-(h.cfg.AskTimeout + 1))
				wrapped.loadErr = nil
				result, err := engine.ApprovePlanDecisions(ctx(), m.Person, "board-after-loss", "I1", nil, &revision, nil)
				if !absent && amend {
					// The recovered amend is no longer pending. Preserve the
					// board's existing stale-revision refusal.
					wantCode(t, err, flow.CodeConflict)
				} else if err != nil {
					t.Fatal("board did not recover automatically", err)
				}
				recovered, _ := h.store.Load(ctx())
				if !absent && (!reflect.DeepEqual(before, recovered) || len(result.Events) != 0) {
					t.Fatal("board wrote a second approval after recovering committed Slack approval")
				}
				if absent && len(result.Events) == 0 {
					t.Fatal("board did not approve absent batch")
				}
				if engine.LastSeq() != int64(len(recovered)) {
					t.Fatal("recovery did not project durable history")
				}
				// A tick must be able to append again even if housekeeping is idle.
				beforeTick := engine.LastSeq()
				h.ok(engine.TickRequest(ctx(), "tick-after-recovery"))
				if engine.LastSeq() <= beforeTick {
					t.Fatal("tick remained fenced")
				}
				edit.Op = flow.SlackAskClose
				h.ok(engine.RecordSlackAskMessage(ctx(), edit))
				beforeRetry, _ := h.store.Load(ctx())
				replay, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
				if absent {
					if err == nil || errors.Is(err, flow.ErrSlackCommitUncertain) {
						t.Fatal("Slack retry after board approval must be refused", err)
					}
				} else if err != nil || !replay.Duplicate {
					t.Fatal("verified Slack replay failed", replay, err)
				}
				afterRetry, _ := h.store.Load(ctx())
				if !reflect.DeepEqual(beforeRetry, afterRetry) {
					t.Fatal("late Slack retry wrote events")
				}
				h.eng = h.reload()

				count := 0
				for _, ev := range h.eng.EventsAfter(0, 0) {
					if (ev.Type == flow.EvPlanApproved && !amend) || (ev.Type == flow.EvAmendApproved && amend) {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("got %d approvals", count)
				}
			})
		}
	}
}

func TestSlackApprovalPinsDisplayedTier(t *testing.T) {
	for _, amend := range []bool{false, true} {
		for _, tiers := range [][2]int{{0, 0}, {1, 2}, {2, 1}, {2, 3}} {
			t.Run(fmt.Sprintf("amend=%t/%d-to-%d", amend, tiers[0], tiers[1]), func(t *testing.T) {
				h := slackPlanHarness(t, amend)
				rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
					if ev.Type == flow.EvItemAdded {
						data["predicted_tier"] = tiers[0]
					}
					if ev.Type == flow.EvPlanApproved {
						data["confirmed_tier"] = tiers[0]
					}
				})
				m := postSlackApproval(h, true)
				if m.Tier == nil || *m.Tier != tiers[0] {
					t.Fatal("shown tier not recorded", m)
				}
				if result := h.ok(h.eng.RecordSlackAskMessage(ctx(), m)); !result.Duplicate {
					t.Fatal("receipt value equality failed")
				}
				rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
					if ev.Type == flow.EvItemAdded {
						data["predicted_tier"] = tiers[1]
					}
					if ev.Type == flow.EvPlanApproved {
						data["confirmed_tier"] = tiers[1]
					}
				})
				before, _ := h.store.Load(ctx())
				_, err := h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
				if tiers[0] == tiers[1] {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				after, _ := h.store.Load(ctx())
				if err == nil || !reflect.DeepEqual(before, after) {
					t.Fatal("tier drift accepted or wrote events", err)
				}
			})
		}
	}
}

func TestSlackApprovalLegacyReceiptTier(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprint(approved), func(t *testing.T) {
			h := slackPlanHarness(t, false)
			m := postSlackApproval(h, true)
			if approved {
				h.ok(h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			}
			rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
				if ev.Type == flow.EvSlackAskMessage {
					delete(data, "tier")
				}
			})
			before, _ := h.store.Load(ctx())
			result, err := h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal)
			if approved {
				if err != nil || !result.Duplicate {
					t.Fatal(result, err)
				}
			} else if err == nil {
				t.Fatal("missing tier authorized fresh approval")
			}
			after, _ := h.store.Load(ctx())
			if !reflect.DeepEqual(before, after) {
				t.Fatal("legacy retry wrote events")
			}
		})
	}
}

func TestSlackApprovalSelfProposalsWriteNothing(t *testing.T) {
	for _, amend := range []bool{false, true} {
		for _, source := range []string{"hand", "claimant"} {
			t.Run(fmt.Sprintf("amend=%t/%s", amend, source), func(t *testing.T) {
				h := newHarness(t, nil)
				if amend {
					h = amendHarness(t, false, true)
				} else {
					h.backlog(1)
				}
				h.cfg.Operators = append(h.cfg.Operators, "pat")
				h.eng = h.reload()
				specs := amendSpecs
				if amend {
					specs = amendPatch()
				}
				if source == "claimant" || amend {
					claim, _ := claimAmend(h, "pat", "", "I1")
					h.ok(h.eng.ProposePlanForRun(ctx(), "pat", "", claim.RunID, "I1", specs))
					if source == "hand" {
						// Current commands require a distinct named hand-amend
						// approver. Historical self-proposals must also fail closed.
						rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
							if ev.Type == flow.EvAmendProposed {
								data["source"], data["run_id"] = "hand", ""
							}
						})
					}
				} else {
					if !amend {
						h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
					}
					h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, ""))
				}
				it := h.item("I1")
				flagID, revision := it.ProposalFlag, it.ProposalRevision
				if amend {
					flagID, revision = it.Amend.Flag, it.Amend.Revision
				}
				for _, ask := range h.eng.SlackAsks() {
					if ask.FlagID != flagID {
						continue
					}
					if ask.Action != "" {
						t.Fatal("self proposal exposed approval")
					}
					m := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}, Recipient: askPrincipal.User, Action: "approve", Tier: intp(2)}
					if amend {
						m.AmendRevision = revision
					} else {
						m.PlanRevision = revision
					}
					// Simulate a late receipt for a formerly actionable message at this span.
					h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
					before, _ := h.store.Load(ctx())
					if _, err := h.eng.ApproveSlackPlan(ctx(), "pat", flagID, m.OwnedSeq, askPrincipal); err == nil {
						t.Fatal("self approval accepted")
					}
					after, _ := h.store.Load(ctx())
					if !reflect.DeepEqual(before, after) {
						t.Fatal("self refusal wrote events")
					}
					h.eng = h.reload()
					return
				}
				t.Fatal("no self proposal ask")
			})
		}
	}
}

func TestSlackApprovalDisableLifecycle(t *testing.T) {
	for _, terminal := range []string{flow.SlackAskClose, flow.SlackAskMove} {
		t.Run(terminal, func(t *testing.T) {
			h := slackPlanHarness(t, false)
			m := postSlackApproval(h, true)
			rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
				if ev.Type == flow.EvItemAdded {
					data["predicted_tier"] = 3
				}
			})
			ask, ok := h.eng.SlackAsk(m.SlackAskSpan)
			if !ok || ask.Op != flow.SlackAskDisable || ask.Action != "" {
				t.Fatal("stale button not disabled", ask)
			}
			disabled := flow.SlackAskMessage{SlackAskSpan: m.SlackAskSpan, Op: flow.SlackAskDisable, SlackAskCoordinates: m.SlackAskCoordinates}
			h.ok(h.eng.RecordSlackAskMessage(ctx(), disabled))
			h.eng = h.reload()
			if result := h.ok(h.eng.RecordSlackAskMessage(ctx(), disabled)); !result.Duplicate {
				t.Fatal("disable not idempotent")
			}
			rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
				if ev.Type == flow.EvItemAdded {
					data["predicted_tier"] = 2
				}
			})
			ask, ok = h.eng.SlackAsk(m.SlackAskSpan)
			if !ok || ask.Op != flow.SlackAskPost || ask.Action != "" {
				t.Fatal("disabled button revived", ask)
			}
			before := h.eng.LastSeq()
			if _, err := h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); err == nil || h.eng.LastSeq() != before {
				t.Fatal("disabled approval accepted")
			}
			if terminal == flow.SlackAskClose {
				h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &m.PlanRevision))
			} else {
				h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
			}
			ask, ok = h.eng.SlackAsk(m.SlackAskSpan)
			if !ok || ask.Op != terminal {
				t.Fatal("disable swallowed terminal edit", ask)
			}
			disabled.Op = terminal
			h.ok(h.eng.RecordSlackAskMessage(ctx(), disabled))
			h.eng = h.reload()
			if _, ok := h.eng.SlackAsk(m.SlackAskSpan); ok {
				t.Fatal("terminal edit repeated")
			}
			receipt, ok := h.eng.SlackAskReceipt(m.FlagID, m.OwnedSeq)
			if !ok || !reflect.DeepEqual(receipt, m) {
				t.Fatal("disable overwrote original pins")
			}
		})
	}
}

func TestSlackApprovalRecoveryAfterPartialProjection(t *testing.T) {
	for _, amend := range []bool{false, true} {
		t.Run(fmt.Sprint(amend), func(t *testing.T) {
			h := slackPlanHarness(t, amend)
			m := postSlackApproval(h, true)
			wrapped := &lostApprovalStore{Store: h.store, partialProjection: true}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			before := engine.LastSeq()
			if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			durable, _ := h.store.Load(ctx())
			if engine.LastSeq() <= before || engine.LastSeq() >= int64(len(durable)) {
				t.Fatal("fixture did not partially project")
			}
			wrapped.loadErr = errors.New("recovery unavailable")
			if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal("partial failure cleared uncertainty", err)
			}
			if _, err := engine.SetOwner(ctx(), "pat", "blocked-owner", "I1", "sam"); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal("partial projection unfenced writes", err)
			}
			wrapped.loadErr = nil
			result := h.ok(engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal))
			after, _ := h.store.Load(ctx())
			if !result.Duplicate || engine.LastSeq() != int64(len(durable)) || !reflect.DeepEqual(after, durable) {
				t.Fatal("partial recovery did not project exact suffix")
			}
			h.ok(engine.SetOwner(ctx(), "pat", "recovered-owner", "I1", "sam"))
		})
	}
}

func TestSlackApprovalLateDisableAfterTerminalReceipt(t *testing.T) {
	h := slackPlanHarness(t, false)
	m := postSlackApproval(h, true)
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "board", "I1", nil, &m.PlanRevision))
	edit := flow.SlackAskMessage{SlackAskSpan: m.SlackAskSpan, Op: flow.SlackAskClose, SlackAskCoordinates: m.SlackAskCoordinates}
	h.ok(h.eng.RecordSlackAskMessage(ctx(), edit))
	// A delayed acknowledgement of an earlier disable must not poison receipt retries.
	edit.Op = flow.SlackAskDisable
	h.ok(h.eng.RecordSlackAskMessage(ctx(), edit))
	h.eng = h.reload()
	if _, ok := h.eng.SlackAsk(m.SlackAskSpan); ok {
		t.Fatal("late disable revived terminal edit")
	}
	before := h.eng.LastSeq()
	if _, err := h.eng.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); err == nil || h.eng.LastSeq() != before {
		t.Fatal("late disable authorized closed ask")
	}
}

func TestSlackApprovalRecoveryFromOtherWriteEntryPoints(t *testing.T) {
	for _, entry := range []string{"tick", "receipt", "other Slack approval"} {
		for _, absent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/absent=%t", entry, absent), func(t *testing.T) {
				h := slackPlanHarness(t, false)
				m := postSlackApproval(h, true)
				wrapped := &lostApprovalStore{Store: h.store, skipCommit: absent}
				engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal(err)
				}
				before, _ := h.store.Load(ctx())
				switch entry {
				case "tick":
					h.ok(engine.TickRequest(ctx(), "recover-with-tick"))
				case "receipt":
					h.ok(engine.RecordSlackAskMessage(ctx(), flow.SlackAskMessage{SlackAskSpan: m.SlackAskSpan, Op: flow.SlackAskDisable, SlackAskCoordinates: m.SlackAskCoordinates}))
				case "other Slack approval":
					// Recovering stored events needs no matching receipt for this
					// new action, which must still fail its own authorization.
					if _, err := engine.ApproveSlackPlan(ctx(), "pat", "F999", 1, askPrincipal); err == nil || errors.Is(err, flow.ErrSlackCommitUncertain) {
						t.Fatal("other click did not recover before refusing", err)
					}
				}
				after, _ := h.store.Load(ctx())
				if engine.LastSeq() != int64(len(after)) || !reflect.DeepEqual(before, after[:len(before)]) {
					t.Fatal("entry point did not reconcile durable history")
				}
				wrapped.loadErr = errors.New("recovery should already be complete")
				h.ok(engine.SetOwner(ctx(), "pat", "owner-after-recovery", "I1", "sam"))
			})
		}
	}
}

func TestSlackApprovalRecoveryKeepsFenceOnUnexpectedHistory(t *testing.T) {
	for _, mismatch := range []string{"prefix", "tail"} {
		t.Run(mismatch, func(t *testing.T) {
			h := slackPlanHarness(t, false)
			m := postSlackApproval(h, true)
			wrapped := &lostApprovalStore{Store: h.store}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.ApproveSlackPlan(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			events, _ := h.store.Load(ctx())
			// Simulate a store returning history inconsistent with the writer.
			if mismatch == "prefix" {
				events[0].Actor = "other"
			} else {
				events[len(events)-1].ID = "other-command/0"
			}
			unexpected := store.NewMemory()
			if _, err := unexpected.Append(ctx(), events); err != nil {
				t.Fatal(err)
			}
			wrapped.Store = unexpected
			before, _ := unexpected.Load(ctx())
			seq := engine.LastSeq()
			if _, err := engine.TickRequest(ctx(), "mismatched-recovery"); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal("unexpected history was trusted", err)
			}
			if _, err := engine.SetOwner(ctx(), "pat", "still-fenced", "I1", "sam"); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal("unexpected history cleared fence", err)
			}
			after, _ := unexpected.Load(ctx())
			if engine.LastSeq() != seq || !reflect.DeepEqual(before, after) {
				t.Fatal("unexpected history changed projection or storage")
			}
		})
	}
}
