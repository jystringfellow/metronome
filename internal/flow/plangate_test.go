package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPlanGateSettingPermissionsValidationAndReplay(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator"} })
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	h.eng.View(func(state *flow.State) {
		for _, ws := range state.WorkstreamViews() {
			if ws.PlanGate != flow.DefaultPlanGate() {
				t.Fatal(ws)
			}
		}
	})
	for _, value := range []string{"always", "never", "human-from-tier:1", "human-from-tier:2", "human-from-tier:3"} {
		gate, err := flow.ParsePlanGate(value)
		if err != nil || gate.String() != value {
			t.Fatal(value, gate, err)
		}
	}
	for _, gate := range []flow.PlanGate{{Approval: "sometimes"}, {Approval: "human_from_tier"}, {Approval: "human_from_tier", HumanFromTier: 4}, {Approval: "never", HumanFromTier: 2}} {
		_, err := h.eng.SetPlanGate(ctx(), "pat", "", "example", gate)
		wantCode(t, err, flow.CodeInvalid)
	}
	never := flow.PlanGate{Approval: "never"}
	_, err := h.eng.SetPlanGate(ctx(), "other", "", "example", never)
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.SetPlanGate(flow.WithRunGrant(ctx(), flow.RunGrant{RunID: "R1"}), "pat", "", "example", never)
	wantCode(t, err, flow.CodeForbidden)
	wantEventTypes(t, h.ok(h.eng.SetPlanGate(ctx(), "pat", "set", "example", never)), flow.EvWorkstreamPlanGateSet)
	_, err = h.eng.StartPlan(ctx(), "other", "set", "", "")
	wantCode(t, err, flow.CodeForbidden)
	gate := flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}
	wantEventTypes(t, h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "example", gate)), flow.EvWorkstreamPlanGateSet)
	wantEventTypes(t, h.ok(h.eng.SetPlanGate(ctx(), "pat", "", "example", gate)))
	h.reload().View(func(state *flow.State) {
		if got := state.WorkstreamViews()[1].PlanGate; got != gate {
			t.Fatal(got)
		}
	})
}

func planGateHarness(t *testing.T, gate flow.PlanGate, tier *int) *harness {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator"} })
	h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", gate))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: tier}}))
	return h
}

type gatePlanClaim struct {
	flow.PlanClaim
	RunToken string
}

func claimGatePlan(h *harness) gatePlanClaim {
	return claimGatePlanAs(h, "planner")
}

func claimGatePlanAs(h *harness, actor string) gatePlanClaim {
	h.t.Helper()
	result := h.ok(h.eng.ClaimPlan(flow.WithAuth(ctx(), "https://example.com", actor), actor, "", "laptop", "", "I1"))
	claim, ok := flow.PlanClaimFrom(result)
	if !ok {
		h.t.Fatal("no planning claim")
	}
	return gatePlanClaim{PlanClaim: claim, RunToken: result.RunToken}
}

var gateTestSlices = []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}

func proposeWithToken(h *harness, claim gatePlanClaim) flow.Result {
	h.t.Helper()
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), grant), grant.Actor, "", claim.RunID, claim.ItemID, gateTestSlices))
}

func wantPlanProposalSource(t *testing.T, event flow.Event, source, runner string) {
	t.Helper()
	var proposal struct {
		Source   string `json:"source"`
		RunnerID string `json:"runner_id"`
	}
	if err := json.Unmarshal(event.Data, &proposal); err != nil || proposal.Source != source || proposal.RunnerID != runner {
		t.Fatalf("proposal provenance = %+v, error = %v; want source %q, runner %q", proposal, err, source, runner)
	}
}

func TestPlanGateApprovesRunBackedPlansByTier(t *testing.T) {
	for _, value := range []string{"always", "never", "human-from-tier:1", "human-from-tier:2", "human-from-tier:3"} {
		for tier := range 4 {
			t.Run(fmt.Sprintf("%s/tier%d", value, tier), func(t *testing.T) {
				gate, err := flow.ParsePlanGate(value)
				if err != nil {
					t.Fatal(err)
				}
				h := planGateHarness(t, gate, &tier)
				claim := claimGatePlan(h)
				grant, err := h.eng.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				scoped := flow.WithRunGrant(ctx(), grant)
				result := h.ok(h.eng.ProposePlanForRun(scoped, "planner", "propose", claim.RunID, "I1", gateTestSlices))
				automatic := value == "never" || tier < gate.HumanFromTier
				want := []string{flow.EvRunClosed, flow.EvPlanProposed, flow.EvFlagRaised}
				if automatic {
					want = append(want, flow.EvFlagResolved, flow.EvPlanApproved, flow.EvFlagRaised, flow.EvPlanAutoApproved)
				}
				wantEventTypes(t, result, want...)
				wantPlanProposalSource(t, result.Events[1], "run", "laptop")
				if automatic {
					approval := result.Events[4]
					var payload struct {
						Tier int `json:"confirmed_tier"`
					}
					if err := json.Unmarshal(approval.Data, &payload); err != nil || payload.Tier != tier || approval.Actor != "metronome" {
						t.Fatal(approval, payload, err)
					}
				}
				for _, event := range result.Events[:3] {
					if event.Auth == nil || *event.Auth != grant.Auth || event.Actor != "planner" {
						t.Fatal(event)
					}
				}
				for _, event := range result.Events[3:] {
					if event.Auth != nil || event.Actor != "metronome" {
						t.Fatal(event)
					}
				}
				retryGrant, err := h.eng.RunGrantForCommand(claim.RunToken, claim.RunID, "propose")
				if err != nil {
					t.Fatal(err)
				}
				retry := h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), retryGrant), "planner", "propose", claim.RunID, "I1", gateTestSlices))
				if !retry.Duplicate || !reflect.DeepEqual(result.Events, retry.Events) {
					t.Fatal(retry)
				}
				h.eng = h.reload()
				replayed := h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), retryGrant), "planner", "propose", claim.RunID, "I1", gateTestSlices))
				if !replayed.Duplicate || !reflect.DeepEqual(result.Events, replayed.Events) {
					t.Fatal(replayed)
				}
				h.eng.View(func(state *flow.State) {
					item, inbox := state.Items["I1"], state.Inbox("pat")
					if len(inbox) != 1 {
						t.Fatal(inbox)
					}
					if automatic {
						approval := item.AutoApproval
						if approval == nil || approval.Tier != tier || approval.Gate != gate || approval.RunID != claim.RunID || approval.NoticeID != inbox[0].ID ||
							item.Status != flow.ItemExecuting || item.HoldsPlan || item.ConfirmedTier != tier || len(state.Slices) != 1 || state.Slices["I1.1"].Status != flow.SliceQueued || inbox[0].Ask != flow.AskVerify {
							t.Fatal(item, approval, inbox[0])
						}
					} else if item.AutoApproval != nil || item.Status != flow.ItemPlanning || len(state.Slices) != 0 || inbox[0].Ask != flow.AskApprove {
						t.Fatal(item, inbox[0])
					}
				})
			})
		}
	}
}

func TestPlanGateNeverApprovesAutomatically(t *testing.T) {
	for _, scenario := range []string{
		"hand proposal", "tokenless own run", "another person through the run", "defaulted tier", "open question",
		"timed out", "tracker closed", "legacy tracker closed", "human answered", "planner answered itself", "earlier planner answered",
	} {
		t.Run(scenario, func(t *testing.T) {
			tier := intp(1)
			if scenario == "defaulted tier" {
				tier = nil
			}
			h := planGateHarness(t, flow.PlanGate{Approval: "never"}, tier)
			claim := claimGatePlan(h)
			var result flow.Result
			switch scenario {
			case "hand proposal":
				result = h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", gateTestSlices, ""))
			case "tokenless own run":
				result = h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", gateTestSlices))
			case "another person through the run":
				result, err := h.eng.ProposePlanForRun(ctx(), "other", "", claim.RunID, "I1", gateTestSlices)
				wantCode(t, err, flow.CodeForbidden)
				wantEventTypes(t, result)
				if item := h.item("I1"); item.Status != flow.ItemPlanning || item.AutoApproval != nil || item.PlanRunID != claim.RunID || len(item.Proposal) != 0 {
					t.Fatal(item)
				}
				return
			case "open question", "tracker closed", "legacy tracker closed":
				_, err := h.store.Append(ctx(), []flow.Event{{ID: "ask", Type: flow.EvFlagRaised, At: h.clock.Now(), Actor: "planner", Data: json.RawMessage(`{"flag_id":"F1","subject":{"kind":"item","id":"I1"},"ask":"decide","question":"Which format?","owner":"pat"}`)}})
				if err != nil {
					t.Fatal(err)
				}
				h.eng = h.reload()
				if scenario != "open question" {
					h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
					if scenario == "legacy tracker closed" {
						_, err := h.store.Append(ctx(), []flow.Event{
							{ID: "closed", Type: flow.EvRunClosed, At: h.clock.Now(), Actor: "metronome", Data: json.RawMessage(`{"run_id":"R1","reason":"lease_expired"}`)},
							{ID: "resolved", Type: flow.EvFlagResolved, At: h.clock.Now(), Actor: "metronome", Data: json.RawMessage(`{"flag_id":"F1","answer":"item parked"}`)},
							{ID: "parked", Type: flow.EvItemParked, At: h.clock.Now(), Actor: "metronome", Data: json.RawMessage(`{"item_id":"I1"}`)},
						})
						if err != nil {
							t.Fatal(err)
						}
						h.eng = h.reload()
					} else {
						h.ok(h.eng.Tick(ctx()))
					}
					claim = claimGatePlan(h)
				}
			case "timed out", "human answered", "planner answered itself", "earlier planner answered":
				h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
				switch scenario {
				case "human answered":
					h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "CSV", ""))
				case "planner answered itself", "earlier planner answered":
					h.ok(h.eng.ResolveFlag(ctx(), "planner", "", "F1", "CSV", ""))
				default:
					h.clock.advance(h.cfg.AskTimeout)
					h.ok(h.eng.Tick(ctx()))
				}
				actor := "planner"
				if scenario == "earlier planner answered" {
					actor = "second"
				}
				claim = claimGatePlanAs(h, actor)
			}
			if len(result.Events) == 0 {
				result = proposeWithToken(h, claim)
			}
			if scenario == "human answered" {
				if item := h.item("I1"); item.AutoApproval == nil {
					t.Fatal(item)
				}
				return
			}
			wantEventTypes(t, result, flow.EvRunClosed, flow.EvPlanProposed, flow.EvFlagRaised)
			h.eng.View(func(state *flow.State) {
				item, inbox := state.Items["I1"], state.Inbox("pat")
				approveAsk := slices.ContainsFunc(inbox, func(flag *flow.Flag) bool {
					return flag.Ask == flow.AskApprove && flag.Subject == (flow.Subject{Kind: flow.SubjectItem, ID: "I1"})
				})
				if item.AutoApproval != nil || item.Status != flow.ItemPlanning || !approveAsk {
					t.Fatal(item, inbox)
				}
			})
			if scenario == "tokenless own run" {
				wantPlanProposalSource(t, result.Events[1], "claimant", "")
				approval := h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
				wantEventTypes(t, approval, flow.EvFlagResolved, flow.EvPlanApproved)
			}
		})
	}
}

func TestPlanGateOwnerNamedMetronomeAnswersQuestion(t *testing.T) {
	for _, answer := range []string{"CSV", "item parked"} {
		t.Run(answer, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator"} })
			h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 3}))
			h.ok(h.eng.SyncBacklog(ctx(), "operator", "", "", []flow.BacklogItem{
				{Ref: "ACME-1", Title: "Export", Owner: "metronome", PredictedTier: intp(1)},
			}))
			claim := claimGatePlan(h)
			h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
			h.ok(h.eng.ResolveFlag(ctx(), "metronome", "", "F1", answer, ""))
			h.eng = h.reload()
			claim = claimGatePlan(h)
			h.eng.View(func(state *flow.State) {
				history, ok := state.PlanHistoryOf(claim.RunID)
				if !ok || len(history.Asks) != 1 || history.Asks[0].Answer != answer || history.Asks[0].AnsweredBy != "metronome" {
					t.Fatal(history)
				}
			})
			proposeWithToken(h, claim)
			if item := h.item("I1"); item.AutoApproval == nil || item.ConfirmedTier != 1 {
				t.Fatalf("answered plan did not auto-approve: %+v", item)
			}
		})
	}
}

func TestPlanGateSendBack(t *testing.T) {
	for _, scenario := range []string{"before claim", "after claim", "after acknowledgement", "human approval", "open slice ask", "plan full"} {
		t.Run(scenario, func(t *testing.T) {
			h := planGateHarness(t, flow.PlanGate{Approval: "never"}, intp(1))
			if scenario == "human approval" {
				h.approvedItem("I1", 1)
				_, err := h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Split the export", nil)
				wantCode(t, err, flow.CodeConflict)
				return
			}
			claim := claimGatePlan(h)
			grant, err := h.eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.eng.SendBackPlan(flow.WithRunGrant(ctx(), grant), "planner", "", "I1", "Split the export", nil)
			wantCode(t, err, flow.CodeForbidden)
			proposeWithToken(h, claim)
			noticeID := h.item("I1").AutoApproval.NoticeID
			const reason = "Split the export"
			if scenario == "after claim" {
				h.claim("example")
				_, err := h.eng.SendBackPlan(ctx(), "pat", "", "I1", reason, nil)
				wantCode(t, err, flow.CodeConflict)
				h.eng.View(func(state *flow.State) {
					if flag := state.Flags[noticeID]; !flag.Closed || !strings.Contains(flag.Answer, "a slice was claimed") {
						t.Fatal(flag)
					}
				})
				return
			}
			_, err = h.eng.SendBackPlan(ctx(), "operator", "", "I1", reason, nil)
			wantCode(t, err, flow.CodeForbidden)
			for _, invalid := range []string{" ", "first\nsecond", strings.Repeat("x", 501)} {
				_, err = h.eng.SendBackPlan(ctx(), "pat", "", "I1", invalid, nil)
				wantCode(t, err, flow.CodeInvalid)
			}
			answer := reason
			if scenario == "after acknowledgement" {
				answer = "Acknowledged"
				h.ok(h.eng.ResolveFlag(ctx(), "pat", "", noticeID, answer, ""))
			}
			if scenario == "open slice ask" {
				h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskAnswer, "Which format?", ""))
			}
			full := scenario == "plan full"
			if full {
				h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(1)}))
				h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-2", Title: "Import", Owner: "pat"}}))
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I2"))
			}
			result := h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", reason, nil))
			switch scenario {
			case "before claim", "plan full":
				wantEventTypes(t, result, flow.EvFlagResolved, flow.EvPlanSentBack)
			case "open slice ask":
				wantEventTypes(t, result, flow.EvFlagResolved, flow.EvFlagResolved, flow.EvPlanSentBack)
			}
			status := flow.ItemPlanning
			if full {
				status = flow.ItemReady
			}
			check := func(state *flow.State) {
				item, flag := state.Items["I1"], state.Flags[noticeID]
				if len(state.Slices) != 0 || len(item.Slices) != 0 || item.AutoApproval != nil || !item.PlanSentBack || item.SendBackReason != reason || item.Status != status || item.HoldsPlan == full || item.ConfirmedTier != 0 || !flag.Closed || flag.Answer != answer {
					t.Fatal(item, flag)
				}
				if full && (!item.Front || !item.PlanStalledAt.IsZero() || state.StageUsage("default").Plan != 1) {
					t.Fatal(item, state.StageUsage("default"))
				}
				if scenario == "open slice ask" {
					if flag := state.Flags["F3"]; !flag.Closed || flag.Answer != "closed: the plan was sent back" || len(state.Inbox("pat")) != 0 {
						t.Fatal(flag, state.Inbox("pat"))
					}
				}
			}
			h.eng.View(check)
			transitions, _ := h.eng.Transitions("default", 0, 100)
			if last := transitions[len(transitions)-1]; last.From != "executing" || last.Transition != string(status) {
				t.Fatal(last)
			}
			h.eng = h.reload()
			h.eng.View(check)
			if replayed, _ := h.eng.Transitions("default", 0, 100); !reflect.DeepEqual(transitions, replayed) {
				t.Fatal(replayed)
			}
			if full {
				_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
				wantCode(t, err, flow.CodeNoCapacity)
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I2"))
				result := h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", ""))
				selected, ok := flow.PlanClaimFrom(result)
				if !ok || selected.ItemID != "I1" {
					t.Fatal(selected)
				}
				claim = gatePlanClaim{PlanClaim: selected, RunToken: result.RunToken}
			} else {
				claim = claimGatePlan(h)
			}
			h.eng.View(func(state *flow.State) {
				history, ok := state.PlanHistoryOf(claim.RunID)
				if !ok || history.Reason != flow.ResumeSentBack || history.SendBackReason != reason {
					t.Fatal(history)
				}
			})
			wantEventTypes(t, proposeWithToken(h, claim), flow.EvRunClosed, flow.EvPlanProposed, flow.EvFlagRaised)
			h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
			if item := h.item("I1"); !reflect.DeepEqual(item.Slices, []string{"I1.1"}) || item.AutoApproval != nil {
				t.Fatal(item)
			}
			if scenario == "open slice ask" {
				run := h.claim("example")
				checkHistory := func(state *flow.State) {
					if history := state.Runs[run.RunID].History; run.SliceID != "I1.1" || len(history.Asks) != 0 {
						t.Fatal(run, history)
					}
				}
				h.eng.View(checkHistory)
				h.reload().View(checkHistory)
			}
		})
	}
}

func TestPlanGateLegacyLogReplaysUnchanged(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	claim := claimGatePlan(h)
	wantEventTypes(t, h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", gateTestSlices)), flow.EvRunClosed, flow.EvPlanProposed, flow.EvFlagRaised)
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
	transitions, _ := h.eng.Transitions("default", 0, 100)
	h.eng = h.reload()
	if replayed, _ := h.eng.Transitions("default", 0, 100); !reflect.DeepEqual(replayed, transitions) {
		t.Fatal(replayed)
	}
	h.eng.View(func(state *flow.State) {
		item := state.Items["I1"]
		if item.AutoApproval != nil || item.PlanSentBack || state.WorkstreamViews()[0].PlanGate != flow.DefaultPlanGate() {
			t.Fatal(item, state.WorkstreamViews())
		}
		data, err := json.Marshal(item)
		if err != nil || strings.Contains(string(data), `"auto_approval"`) || strings.Contains(string(data), `"plan_sent_back"`) || strings.Contains(string(data), `"send_back_reason"`) {
			t.Fatal(string(data), err)
		}
	})
}
