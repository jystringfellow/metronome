package flow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func slackAnswerHarness(t *testing.T, ask flow.AskType, slice bool) (*harness, flow.SlackAskMessage) {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator", "pat", "sam"} })
	h.backlog(1)
	subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	if slice {
		h.approvedItem("I1", 1)
		subject = flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}
	}
	result := h.ok(h.eng.RaiseFlag(ctx(), "planner", "", subject, ask, "Proceed?", "pat"))
	var flagID string
	for _, ev := range result.Events {
		if ev.Type == flow.EvFlagRaised {
			var data struct {
				FlagID string `json:"flag_id"`
			}
			json.Unmarshal(ev.Data, &data)
			flagID = data.FlagID
		}
	}
	for _, view := range h.eng.SlackAsks() {
		if view.FlagID == flagID {
			m := flow.SlackAskMessage{SlackAskSpan: view.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: askPrincipal.User, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}}
			h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
			return h, m
		}
	}
	t.Fatal("missing ask")
	return nil, flow.SlackAskMessage{}
}

func TestSlackAnswerParityValidationReplay(t *testing.T) {
	for _, slice := range []bool{false, true} {
		for _, ask := range []flow.AskType{flow.AskDecide, flow.AskAnswer, flow.AskVerify, flow.AskApprove} {
			if !slice && ask == flow.AskApprove {
				continue
			}
			t.Run(fmt.Sprintf("%s/slice=%t", ask, slice), func(t *testing.T) {
				h, m := slackAnswerHarness(t, ask, slice)
				answer := " \tUse <!channel> <https://example.com|literal>\nunchanged "
				if _, err := h.eng.CanAnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, askPrincipal); err != nil {
					t.Fatal(err)
				}
				history, _ := h.store.Load(ctx())
				boardStore := store.NewMemory()
				boardStore.Append(ctx(), history)
				board, err := flow.NewEngine(ctx(), h.cfg, boardStore, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				want := h.ok(board.ResolveFlagAsOwner(ctx(), m.Person, "board", m.FlagID, answer, m.Person))
				got := h.ok(h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, answer, askPrincipal))
				if len(got.Events) != 1 || len(want.Events) != 1 {
					t.Fatal("unexpected events")
				}
				var gd, wd map[string]any
				json.Unmarshal(got.Events[0].Data, &gd)
				json.Unmarshal(want.Events[0].Data, &wd)
				if gd["via"] != "slack" || gd["slack_team_id"] != "T1" || gd["slack_user_id"] != "U1" {
					t.Fatal(gd)
				}
				for _, k := range []string{"via", "slack_team_id", "slack_user_id"} {
					delete(gd, k)
				}
				if !reflect.DeepEqual(gd, wd) {
					t.Fatalf("payload mismatch %v / %v", gd, wd)
				}
				var actual, wanted *flow.Flag
				h.eng.View(func(s *flow.State) { actual = s.Flags[m.FlagID] })
				board.View(func(s *flow.State) { wanted = s.Flags[m.FlagID] })
				if !reflect.DeepEqual(actual, wanted) {
					t.Fatal("projection differs")
				}
				before := h.eng.LastSeq()
				for _, engine := range []*flow.Engine{h.eng, h.reload()} {
					replay := h.ok(engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, answer, askPrincipal))
					if !replay.Duplicate || engine.LastSeq() != before {
						t.Fatal("replay appended")
					}
					if _, err := engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, answer+"different", askPrincipal); err == nil || engine.LastSeq() != before {
						t.Fatal("mismatched replay accepted")
					}
				}
			})
		}
	}
	for _, answer := range []string{"", " \t\n", "\u2003\u00a0", strings.Repeat("x", 8193), strings.Repeat("界", 3000), "control\x00", "carriage\rreturn", "delete\x7f", string([]byte{0xff})} {
		t.Run(fmt.Sprintf("invalid/%x", []byte(answer)[:min(len(answer), 8)]), func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskAnswer, false)
			before := h.eng.LastSeq()
			if _, err := h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, answer, askPrincipal); err == nil || h.eng.LastSeq() != before {
				t.Fatal("invalid answer appended")
			}
		})
	}
	h, m := slackAnswerHarness(t, flow.AskAnswer, false)
	h.ok(h.eng.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, strings.Repeat("x", 8192), askPrincipal))
}

func TestSlackAnswerRefusals(t *testing.T) {
	for _, slice := range []bool{false, true} {
		for _, change := range []string{"tier3", "unknown", "defaulted", "nonboard", "wrong owner", "moved", "closed", "timeout", "canceled", "auth", "receipt user", "receipt team", "receipt channel", "receipt ts", "run token", "buttonless", "wrong action", "approve", "review", "merge", "reply"} {
			if slice && change == "defaulted" {
				continue
			}
			t.Run(fmt.Sprintf("%t/%s", slice, change), func(t *testing.T) {
				h, m := slackAnswerHarness(t, flow.AskVerify, slice)
				principal := askPrincipal
				commandCtx := ctx()
				switch change {
				case "tier3", "unknown", "defaulted", "approve", "review", "merge", "reply":
					rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
						if ev.Type == flow.EvItemAdded {
							switch change {
							case "tier3":
								data["predicted_tier"] = 3
							case "unknown":
								data["predicted_tier"] = 9
							case "defaulted":
								data["tier_defaulted"] = true
							}
						}
						if ev.Type == flow.EvPlanApproved {
							if change == "tier3" {
								data["confirmed_tier"] = 3
							}
							if change == "unknown" {
								data["confirmed_tier"] = 9
							}
						}
						if ev.Type == flow.EvFlagRaised && data["flag_id"] == m.FlagID {
							switch change {
							case "approve":
								if !slice {
									data["ask"] = "approve"
								} else {
									data["ask"] = "merge"
								}
							case "review", "merge", "reply":
								data["ask"] = change
							}
						}
					})
				case "nonboard":
					h.cfg.Operators = []string{"operator"}
					h.eng = h.reload()
				case "wrong owner":
					m.Person = "sam"
				case "moved":
					h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
					h.ok(h.eng.SetOwner(ctx(), "sam", "", "I1", "pat"))
				case "closed":
					h.ok(h.eng.ResolveFlagAsOwner(ctx(), "pat", "", m.FlagID, "board", "pat"))
				case "timeout":
					rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
						if ev.Type == flow.EvFlagRaised && data["flag_id"] == m.FlagID {
							data["ask"] = "answer"
						}
					})
					h.clock.advance(h.cfg.AskTimeout + 1)
				case "canceled":
					var cancel context.CancelFunc
					commandCtx, cancel = context.WithCancel(ctx())
					cancel()
				case "run token":
					commandCtx = flow.WithRunGrant(ctx(), flow.RunGrant{})
				case "buttonless", "wrong action":
					rewriteSlackHistory(h, func(ev *flow.Event, data map[string]any) {
						if ev.Type == flow.EvSlackAskMessage {
							if change == "buttonless" {
								delete(data, "action")
								delete(data, "recipient_id")
							} else {
								data["action"] = "approve"
								data["plan_revision"] = 1
							}
						}
					})
				case "auth":
					commandCtx = flow.WithAuth(ctx(), "https://issuer.example.com", "pat")
				case "receipt user":
					principal.User = "U2"
				case "receipt team":
					principal.Team = "T2"
				case "receipt channel":
					principal.Channel = "D2"
				case "receipt ts":
					principal.TS = "123.0002"
				}
				before := h.eng.LastSeq()
				stored, _ := h.store.Load(ctx())
				if _, err := h.eng.CanAnswerSlackAsk(commandCtx, m.Person, m.FlagID, m.OwnedSeq, principal); err == nil {
					t.Fatal("precheck accepted")
				}
				if _, err := h.eng.AnswerSlackAsk(commandCtx, m.Person, m.FlagID, m.OwnedSeq, "answer", principal); err == nil {
					t.Fatal("answer accepted")
				}
				after, _ := h.store.Load(ctx())
				if before != h.eng.LastSeq() || !reflect.DeepEqual(stored, after) {
					t.Fatal("refusal appended")
				}
			})
		}
	}
}

type lostAnswerStore struct {
	flow.Store
	absent, lost bool
	loads        int
	loadErr      error
	before       func(context.Context)
}

func (s *lostAnswerStore) Load(ctx context.Context) ([]flow.Event, error) {
	s.loads++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.Store.Load(ctx)
}
func (s *lostAnswerStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if strings.HasPrefix(events[0].ID, "slack-ask:answer:") && !s.lost {
		s.lost = true
		if s.before != nil {
			s.before(ctx)
		}
		if !s.absent {
			if _, err := s.Store.Append(ctx, events); err != nil {
				return nil, err
			}
		}
		return nil, errors.New("acknowledgement lost")
	}
	return s.Store.Append(ctx, events)
}
func TestSlackAnswerCommitRecovery(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(fmt.Sprint(absent), func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskDecide, false)
			commandCtx, cancel := context.WithCancel(ctx())
			defer cancel()
			wrapped := &lostAnswerStore{Store: h.store, absent: absent, before: func(commitCtx context.Context) {
				cancel()
				if commitCtx.Err() != nil {
					t.Error("append inherited cancellation")
				}
			}}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = engine.AnswerSlackAsk(commandCtx, m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			before, _ := h.store.Load(ctx())
			wrapped.loadErr = errors.New("unavailable")
			if _, err = engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			after, _ := h.store.Load(ctx())
			if !reflect.DeepEqual(before, after) {
				t.Fatal("recovery failure appended")
			}
			wrapped.loadErr = nil
			result := h.ok(engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal))
			if result.Duplicate == absent {
				t.Fatal("incorrect recovered outcome")
			}
			before, _ = h.store.Load(ctx())
			h.ok(engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal))
			after, _ = h.store.Load(ctx())
			if !reflect.DeepEqual(before, after) {
				t.Fatal("retry appended")
			}
		})
	}
}

func TestAnswerProposalConfirmationKeepsEffectPayload(t *testing.T) {
	for _, slack := range []bool{false, true} {
		t.Run(fmt.Sprint(slack), func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskAnswer, false)
			proposal := proposeAnswer(h, "", m.FlagID)
			decisionCtx, key := proposalAuth("pat"), "board-confirm"
			if slack {
				view, ok := h.eng.SlackProposal(proposal.ProposalID)
				if !ok {
					t.Fatal("proposal missing")
				}
				h.ok(h.eng.RecordSlackDelivery(ctx(), proposal.ProposalID, false, flow.SlackReceipt{Team: askPrincipal.Team, Recipient: askPrincipal.User, Channel: askPrincipal.Channel, TS: askPrincipal.TS, Buttons: true, Revision: view.Revision}))
				decisionCtx, key = flow.WithSlackDecision(ctx(), askPrincipal), "slack:"+proposal.ProposalID+":confirm"
			}
			result := h.ok(h.eng.ConfirmAction(decisionCtx, "pat", key, proposal.ProposalID))
			found := false
			for _, ev := range result.Events {
				if ev.Type == flow.EvFlagResolved {
					found = true
					data := proposalData(t, ev)
					for _, field := range []string{"via", "slack_team_id", "slack_user_id"} {
						if _, exists := data[field]; exists {
							t.Fatal("proposal effect acquired direct audit", field)
						}
					}
				}
			}
			if !found {
				t.Fatal("no effect")
			}
		})
	}
}

func TestSlackAnswerReceiptRevisions(t *testing.T) {
	for _, change := range []string{"plan revision", "amend revision", "both", "negative", "missing recipient", "unknown action", "tier"} {
		t.Run(change, func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskAnswer, false)
			// Remove only the test delivery and replay so the malformed receipt is a fresh write.
			history, _ := h.store.Load(ctx())
			h.store = store.NewMemory()
			h.store.Append(ctx(), history[:len(history)-1])
			h.eng = h.reload()
			switch change {
			case "plan revision":
				m.PlanRevision = 1
			case "amend revision":
				m.AmendRevision = 1
			case "both":
				m.PlanRevision, m.AmendRevision = 1, 1
			case "negative":
				m.PlanRevision = -1
			case "missing recipient":
				m.Recipient = ""
			case "unknown action":
				m.Action = "other"
			case "tier":
				m.Tier = intp(0)
			}
			before := h.eng.LastSeq()
			if _, err := h.eng.RecordSlackAskMessage(ctx(), m); err == nil || h.eng.LastSeq() != before {
				t.Fatal("invalid receipt accepted")
			}
		})
	}
}

func TestSlackAnswerRunWaitTransitionsMatchBoard(t *testing.T) {
	for _, stage := range []string{"execute", "plan", "amend"} {
		t.Run(stage, func(t *testing.T) {
			var h *harness
			if stage == "amend" {
				h = amendHarness(t, false, false)
				decideAmend(h, "", 2, "JSON")
			} else {
				h = newHarness(t, nil)
				h.backlog(1)
			}
			var runID string
			if stage == "execute" {
				h.approvedItem("I1", 1)
				runID = h.claim("runner").RunID
			} else {
				claim, _ := claimAmend(h, "runner", "", "I1")
				runID = claim.RunID
			}
			h.ok(h.eng.FlagRun(ctx(), "runner", "", runID, flow.AskAnswer, "Which format?", "pat"))
			h.cfg.Operators = append(h.cfg.Operators, "pat")
			h.eng = h.reload()
			var ask flow.SlackAsk
			for _, candidate := range h.eng.SlackAsks() {
				if candidate.Action == "answer" && candidate.Ask == flow.AskAnswer {
					ask = candidate
				}
			}
			if ask.FlagID == "" {
				t.Fatal("no answerable run ask")
			}
			m := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: askPrincipal.User, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}}
			h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
			h.clock.advance(h.cfg.StallTimeout / 2)
			events, _ := h.store.Load(ctx())
			boardStore := store.NewMemory()
			boardStore.Append(ctx(), events)
			board, err := flow.NewEngine(ctx(), h.cfg, boardStore, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h.ok(board.ResolveFlagAsOwner(ctx(), "pat", "board", ask.FlagID, "JSON", "pat"))
			h.ok(h.eng.AnswerSlackAsk(ctx(), "pat", ask.FlagID, ask.OwnedSeq, "JSON", askPrincipal))
			snapshot := func(engine *flow.Engine) string {
				var data []byte
				engine.View(func(s *flow.State) { data, _ = json.Marshal(s) })
				return string(data)
			}
			if snapshot(h.eng) != snapshot(board) {
				t.Fatal("public wait state differs from board")
			}
			if stage == "execute" {
				sl := h.slice("I1.1")
				if sl.Status != flow.SliceStalled || sl.Resume != flow.ResumeAnswered || !sl.HoldsExecute {
					t.Fatal(sl)
				}
			} else {
				it := h.item("I1")
				if !it.PlanStalledAt.Equal(h.clock.Now()) {
					t.Fatal("answer did not restart plan stall clock", it)
				}
			}
		})
	}
}

func TestSlackAnswerRejectsAuthBeforeRecovery(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(fmt.Sprint(unavailable), func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskAnswer, false)
			wrapped := &lostAnswerStore{Store: h.store}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			if unavailable {
				wrapped.loadErr = errors.New("recovery unavailable")
			}
			loads, before := wrapped.loads, engine.LastSeq()
			stored, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			for _, commandCtx := range []context.Context{flow.WithAuth(ctx(), "https://issuer.example.com", "pat"), flow.WithRunGrant(ctx(), flow.RunGrant{})} {
				if _, err := engine.AnswerSlackAsk(commandCtx, m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal); flow.CodeOf(err) != flow.CodeForbidden {
					t.Fatalf("expected forbidden before reconciliation: %v", err)
				}
				if wrapped.loads != loads || engine.LastSeq() != before {
					t.Fatal("unauthorized request reconciled history")
				}
			}
			after, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(stored, after) {
				t.Fatal("unauthorized request wrote events")
			}
			wrapped.loadErr = nil
			result := h.ok(engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, "answer", askPrincipal))
			if !result.Duplicate || wrapped.loads != loads+1 {
				t.Fatal("authorized retry did not recover pending answer")
			}
		})
	}
}

func TestSlackAnswerFencesBoardAnswersUntilRecovery(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(fmt.Sprintf("absent=%t", absent), func(t *testing.T) {
			h, m := slackAnswerHarness(t, flow.AskDecide, false)
			raised := h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskDecide, "Another question?", m.Person))
			var other string
			for _, ev := range raised.Events {
				if ev.Type == flow.EvFlagRaised {
					other, _ = proposalData(t, ev)["flag_id"].(string)
				}
			}
			if other == "" || other == m.FlagID {
				t.Fatal("missing independent ask")
			}
			wrapped := &lostAnswerStore{Store: h.store, absent: absent}
			engine, err := flow.NewEngine(ctx(), h.cfg, wrapped, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			snapshot := func() string {
				var data []byte
				engine.View(func(s *flow.State) { data, _ = json.Marshal(s) })
				return string(data)
			}
			projection, seq := snapshot(), engine.LastSeq()
			slackAnswer := " \tLiteral <!channel>\nanswer "
			if _, err := engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, slackAnswer, askPrincipal); !errors.Is(err, flow.ErrSlackCommitUncertain) {
				t.Fatal(err)
			}
			before, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			wrapped.loadErr = errors.New("recovery read unavailable")
			for _, flagID := range []string{m.FlagID, other} {
				if _, err := engine.ResolveFlagAsOwner(ctx(), m.Person, "board-"+flagID, flagID, "Board answer", m.Person); !errors.Is(err, flow.ErrSlackCommitUncertain) {
					t.Fatal("board bypassed answer fence", err)
				}
			}
			after, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) || engine.LastSeq() != seq || snapshot() != projection {
				t.Fatal("fenced board attempts changed history or projection")
			}

			// A board retry reconciles without any Slack redelivery.
			wrapped.loadErr = nil
			result, err := engine.ResolveFlagAsOwner(ctx(), m.Person, "board-"+m.FlagID, m.FlagID, "Board answer", m.Person)
			recovered, loadErr := h.store.Load(ctx())
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if absent {
				if err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvFlagResolved {
					t.Fatal("board did not resolve absent Slack batch", result, err)
				}
				data := proposalData(t, result.Events[0])
				if data["answer"] != "Board answer" || data["owner"] != m.Person {
					t.Fatal("incorrect board payload", data)
				}
				for _, field := range []string{"via", "slack_team_id", "slack_user_id"} {
					if _, exists := data[field]; exists {
						t.Fatal("board answer acquired Slack audit", field)
					}
				}
				replay := h.ok(engine.ResolveFlagAsOwner(ctx(), m.Person, "board-"+m.FlagID, m.FlagID, "Board answer", m.Person))
				if !replay.Duplicate {
					t.Fatal("board retry was not replayed")
				}
			} else {
				wantCode(t, err, flow.CodeConflict)
				if !reflect.DeepEqual(before, recovered) || len(result.Events) != 0 {
					t.Fatal("board wrote a second answer after Slack recovery")
				}
				var flag *flow.Flag
				engine.View(func(s *flow.State) { flag = s.Flags[m.FlagID] })
				if !flag.Closed || flag.Answer != slackAnswer {
					t.Fatal("recovery changed literal Slack answer", flag)
				}
				event := recovered[len(recovered)-1]
				data := proposalData(t, event)
				if event.Actor != m.Person || data["flag_id"] != m.FlagID || data["via"] != "slack" || data["slack_team_id"] != askPrincipal.Team || data["slack_user_id"] != askPrincipal.User {
					t.Fatal("recovery changed Slack audit", event)
				}
			}
			if engine.LastSeq() != int64(len(recovered)) {
				t.Fatal("recovery did not project durable history")
			}
			// An unrelated board resolution resumes normally after reconciliation.
			h.ok(engine.ResolveFlagAsOwner(ctx(), m.Person, "board-"+other, other, "Other answer", m.Person))
			beforeRetry, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			replay, err := engine.AnswerSlackAsk(ctx(), m.Person, m.FlagID, m.OwnedSeq, slackAnswer, askPrincipal)
			if absent {
				wantCode(t, err, flow.CodeConflict)
			} else if err != nil || !replay.Duplicate {
				t.Fatal("verified Slack replay failed", replay, err)
			}
			h.ok(engine.ResolveFlagAsOwner(ctx(), m.Person, "board-"+other, other, "Other answer", m.Person))
			afterRetry, err := h.store.Load(ctx())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(beforeRetry, afterRetry) {
				t.Fatal("late retries wrote events")
			}
			counts := map[string]int{}
			for _, ev := range afterRetry {
				if ev.Type == flow.EvFlagResolved {
					flagID, _ := proposalData(t, ev)["flag_id"].(string)
					counts[flagID]++
				}
			}
			if counts[m.FlagID] != 1 || counts[other] != 1 {
				t.Fatal("expected exactly one resolution per target", counts)
			}
		})
	}
}
