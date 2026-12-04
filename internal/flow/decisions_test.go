package flow_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

var updatePlanGolden = flag.Bool("update", false, "update the decisionless plan fixture")

func TestPlanDecisions(t *testing.T) {
	t.Run("decisionless golden", func(t *testing.T) {
		h := newHarness(t, nil)
		h.backlog(2)
		specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}}
		events := h.ok(h.eng.StartPlan(ctx(), "planner", "start", "", "I1")).Events
		events = append(events, h.ok(h.eng.ProposePlan(ctx(), "planner", "hand", "I1", specs, "")).Events...)
		claimed := h.ok(h.eng.ClaimPlan(ctx(), "planner", "claim", "laptop", "", "I2"))
		claim, ok := flow.PlanClaimFrom(claimed)
		if !ok {
			t.Fatal("missing plan claim")
		}
		grant, err := h.eng.RunGrant(claimed.RunToken)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), grant), "planner", "run", claim.RunID, "I2", specs)).Events...)
		pending := h.item("I2")
		events = append(events, h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve", "I2", nil, &pending.ProposalRevision)).Events...)
		const baselineRunFingerprint = "61591177e5652331"
		for index := range events {
			if auth := events[index].Auth; auth != nil && auth.RunToken != "" {
				fixedAuth := *auth
				fixedAuth.RunToken = baselineRunFingerprint
				events[index].Auth = &fixedAuth
			}
		}
		got, err := json.MarshalIndent([]any{events, h.item("I1"), pending, h.item("I2"), h.slice("I2.1")}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		const path = "testdata/plan_decisionless.golden.json"
		if *updatePlanGolden {
			if err := os.WriteFile(path, got, 0644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("decisionless JSON changed:\n%s", got)
		}
	})
	decisions := exampleDecisions()
	for _, path := range []string{"hand", "claimant", "run token (including MCP)"} {
		t.Run(path, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			var result flow.Result
			if path == "hand" {
				h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
				result = h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", gateTestSlices, decisions, ""))
			} else {
				claim := claimGatePlan(h)
				scoped := ctx()
				if path != "claimant" {
					grant, err := h.eng.RunGrant(claim.RunToken)
					if err != nil {
						t.Fatal(err)
					}
					scoped = flow.WithRunGrant(scoped, grant)
				}
				result = h.ok(h.eng.ProposeRunPlan(scoped, "planner", "", claim.RunID, "I1", gateTestSlices, decisions))
			}
			var recorded []flow.PlanDecision
			for _, event := range result.Events {
				if event.Type == flow.EvPlanProposed {
					var payload struct{ Decisions []flow.PlanDecision }
					if err := json.Unmarshal(event.Data, &payload); err != nil {
						t.Fatal(err)
					}
					recorded = payload.Decisions
				}
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(recorded, decisions) || !reflect.DeepEqual(h.item("I1").ProposalDecisions, decisions) {
				t.Fatal(recorded, h.item("I1"))
			}
		})
	}
	t.Run("invalid proposals", func(t *testing.T) {
		h := newHarness(t, nil)
		h.backlog(1)
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
		long := strings.Repeat("é", 2001)
		invalid := [][]flow.PlanDecision{make([]flow.PlanDecision, 11)}
		for _, decision := range []flow.PlanDecision{
			{Question: " ", Assumed: "yes"}, {Question: "How?"}, {Question: long, Assumed: "yes"}, {Question: "How?", Assumed: long},
			{Question: "How?", Assumed: "yes", Affects: []int{0}}, {Question: "How?", Assumed: "yes", Affects: []int{2}},
			{Question: "How?", Assumed: "yes", Affects: []int{1, 1}}, {Question: "How?\x1b", Assumed: "yes"},
		} {
			invalid = append(invalid, []flow.PlanDecision{decision})
		}
		seq := h.eng.LastSeq()
		for index, decisions := range invalid {
			_, err := h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", gateTestSlices, decisions, "")
			if flow.CodeOf(err) != flow.CodeInvalid {
				t.Errorf("case %d: %v", index, err)
			}
		}
		if h.eng.LastSeq() != seq {
			t.Fatal("invalid proposal appended events")
		}
	})
}

func exampleDecisions() []flow.PlanDecision {
	return []flow.PlanDecision{
		{Question: "Which label?", Options: []string{"Export", "Download"}, Assumed: "Export"},
		{Question: "Which format?", Assumed: "CSV", Affects: []int{1}},
	}
}

func TestApproveDecisions(t *testing.T) {
	setup := func(t *testing.T) (*harness, int64) {
		h := newHarness(t, nil)
		h.backlog(1)
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
		h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", gateTestSlices, exampleDecisions(), ""))
		return h, h.item("I1").ProposalRevision
	}
	for _, via := range []string{"direct", "action proposal"} {
		t.Run(via, func(t *testing.T) {
			h, _ := setup(t)
			if via == "direct" {
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
			} else {
				_, err := h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{"decisions":[{"decision":1,"answer":"Download"}]}`))
				wantCode(t, err, flow.CodeInvalid)
				proposed := h.ok(h.eng.ProposeAction(proposalAuth("bot"), "bot", "", planRequest(`{}`)))
				h.ok(h.eng.ConfirmAction(proposalAuth("pat"), "pat", "", proposed.ProposalID))
			}
			answers := h.item("I1").Decisions
			if len(answers) != 2 {
				t.Fatal(answers)
			}
			for _, answer := range answers {
				if answer.Answer != answer.Assumed || answer.AnsweredBy != "pat" || !answer.AnsweredAt.Equal(h.clock.now) {
					t.Fatal(answer)
				}
			}
		})
	}
	t.Run("validation and replay", func(t *testing.T) {
		h, revision := setup(t)
		approve := func(key string, revision *int64, overrides ...flow.DecisionOverride) (flow.Result, error) {
			return h.eng.ApprovePlanDecisions(ctx(), "pat", key, "I1", nil, revision, overrides)
		}
		label := flow.DecisionOverride{Decision: 1, Answer: "Download"}
		format := flow.DecisionOverride{Decision: 2, Answer: "CSV"}
		stale := revision
		h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "replacement", "I1", gateTestSlices, exampleDecisions(), ""))
		revision = h.item("I1").ProposalRevision
		seq, pending := h.eng.LastSeq(), h.item("I1")
		for _, test := range []struct {
			rev       *int64
			overrides []flow.DecisionOverride
			code      flow.ErrorCode
		}{
			{nil, []flow.DecisionOverride{label}, flow.CodeInvalid},
			{&stale, []flow.DecisionOverride{label}, flow.CodeConflict},
			{&revision, []flow.DecisionOverride{{Decision: 3, Answer: "unknown"}}, flow.CodeInvalid},
			{&revision, []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}}, flow.CodeConflict},
		} {
			_, err := approve("refused", test.rev, test.overrides...)
			wantCode(t, err, test.code)
		}
		if h.eng.LastSeq() != seq || !reflect.DeepEqual(pending, h.item("I1")) {
			t.Fatal("refused approval changed the proposal")
		}
		h.ok(approve("approval", &revision, label))
		h.eng = h.reload()
		item := h.item("I1")
		if len(item.ProposalDecisions) != 0 || len(item.Decisions) != 2 || item.Decisions[0].Answer != "Download" || item.Decisions[1].Answer != "CSV" || item.Decisions[0].AnsweredBy != "pat" {
			t.Fatal(item)
		}
		seq = h.eng.LastSeq()
		for _, overrides := range [][]flow.DecisionOverride{{{Decision: 1, Answer: "Other"}}, {label, format}, nil} {
			_, err := approve("approval", &revision, overrides...)
			wantCode(t, err, flow.CodeConflict)
		}
		_, err := approve("approval", nil)
		wantCode(t, err, flow.CodeConflict)
		_, err = approve("different request", &revision, label, format)
		wantCode(t, err, flow.CodeConflict)
		if result := h.ok(approve("approval", &revision, label)); !result.Duplicate || h.eng.LastSeq() != seq {
			t.Fatal(result)
		}
	})
	t.Run("explicit assumption is not omission", func(t *testing.T) {
		h, revision := setup(t)
		assumption := []flow.DecisionOverride{{Decision: 2, Answer: "CSV"}}
		h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "assumptions", "I1", nil, &revision))
		seq := h.eng.LastSeq()
		_, err := h.eng.ApprovePlanDecisions(ctx(), "pat", "assumptions", "I1", nil, &revision, assumption)
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.ApprovePlanDecisions(ctx(), "pat", "new request", "I1", nil, &revision, assumption)
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.ApprovePlan(ctx(), "pat", "assumptions", "I1", nil)
		wantCode(t, err, flow.CodeConflict)
		if h.eng.LastSeq() != seq {
			t.Fatal("refused retries appended events")
		}
	})
}

func TestPlanGateDecisions(t *testing.T) {
	h := planGateHarness(t, flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 3}, intp(2))
	claim := claimGatePlan(h)
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.ProposeRunPlan(flow.WithRunGrant(ctx(), grant), "planner", "gate-propose", claim.RunID, "I1", gateTestSlices, exampleDecisions()))
	h.eng = h.reload()
	item := h.item("I1")
	if item.Status != flow.ItemExecuting || item.AutoApproval == nil || len(item.Decisions) != 2 {
		t.Fatal(item)
	}
	h.eng.View(func(state *flow.State) {
		notice := state.Flags[item.AutoApproval.NoticeID]
		if notice == nil || notice.Ask != flow.AskVerify || notice.Closed {
			t.Fatal(notice)
		}
		for _, answer := range item.Decisions {
			if answer.AnsweredBy != "metronome" || answer.Answer != answer.Assumed || !strings.Contains(notice.Question, answer.Question+"\n   Answer: "+answer.Answer) {
				t.Fatal(answer, notice)
			}
		}
	})
	execution := h.claim("builder")
	if !reflect.DeepEqual(h.history(execution.RunID).Decisions, item.Decisions) {
		t.Fatal("automatic approval answers did not reach the slice claim")
	}
	h.eng.View(func(state *flow.State) {
		if notice := state.Flags[item.AutoApproval.NoticeID]; !notice.Closed {
			t.Fatal(notice)
		}
	})
	_, err = h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Too late")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.FlagRun(ctx(), "builder", "", execution.RunID, flow.AskAnswer, "Which endpoint?", ""))
	_, err = h.eng.Claim(ctx(), "another", "", "remote", "", execution.SliceID)
	wantCode(t, err, flow.CodeConflict)
	var askID string
	h.eng.View(func(state *flow.State) {
		inbox := state.Inbox("pat")
		if len(inbox) != 1 || inbox[0].Question != "Which endpoint?" {
			t.Fatal(inbox)
		}
		askID = inbox[0].ID
	})
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", askID, "Use v2"))
	resumed := h.claim("another")
	if history := h.history(resumed.RunID); resumed.SliceID != execution.SliceID || history.Reason != flow.ResumeAnswered || len(history.Asks) != 1 || history.Asks[0].Answer != "Use v2" {
		t.Fatal(resumed, history)
	}
	h.clock.advance(h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	if slice := h.slice(execution.SliceID); slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview {
		t.Fatal(slice)
	}
	reclaimed := h.claim("builder")
	h.eng = h.reload()
	if history := h.history(reclaimed.RunID); reclaimed.SliceID != execution.SliceID || history.Reason != flow.ResumeLeaseExpired || history.PreviousRun != resumed.RunID || !reflect.DeepEqual(history.Decisions, item.Decisions) {
		t.Fatal(reclaimed, history)
	}
}
