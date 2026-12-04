package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var amendSpecs = []flow.SliceSpec{
	{Title: "Export", Repo: "acme/app", Criteria: []string{"records are exported"}, Notes: "baseline notes", Approvers: []string{"rev"}},
	{Title: "Guide", Repo: "acme/docs", Criteria: []string{"usage is documented"}},
}

func amendHarness(t *testing.T, automatic, withOverride bool) *harness {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Plan = 1 })
	h.backlog(2)
	if automatic {
		h.ok(h.eng.SetPlanGate(ctx(), "operator", "", "default", flow.PlanGate{Approval: "never"}))
		claim := claimGatePlan(h)
		grant, err := h.eng.RunGrant(claim.RunToken)
		if err != nil {
			t.Fatal(err)
		}
		h.ok(h.eng.ProposeRunPlan(flow.WithRunGrant(ctx(), grant), grant.Actor, "", claim.RunID, "I1", amendSpecs, exampleDecisions()))
		if h.item("I1").AutoApproval == nil {
			t.Fatal("baseline was not automatically approved")
		}
		return h
	}
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", amendSpecs, exampleDecisions(), ""))
	revision := h.item("I1").ProposalRevision
	var overrides []flow.DecisionOverride
	if withOverride {
		overrides = amendAnswer(2, "JSON")
	}
	h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", nil, &revision, overrides))
	return h
}

func amendAnswer(number int, answer string) []flow.DecisionOverride {
	return []flow.DecisionOverride{{Decision: number, Answer: answer}}
}

func decideAmend(h *harness, key string, number int, answer string) flow.Result {
	h.t.Helper()
	revision := h.item("I1").DecisionRevision
	return h.ok(h.eng.DecidePlan(ctx(), "pat", key, "I1", &revision, amendAnswer(number, answer)))
}

func claimAmend(h *harness, actor, key, item string) (flow.PlanClaim, flow.Result) {
	h.t.Helper()
	result := h.ok(h.eng.ClaimPlan(flow.WithAuth(ctx(), "https://example.com", actor), actor, key, "laptop", "", item))
	claim, ok := flow.PlanClaimFrom(result)
	if !ok || claim.ItemID != "I1" {
		h.t.Fatal(claim, result)
	}
	return claim, result
}

func amendToken(h *harness, result flow.Result) context.Context {
	h.t.Helper()
	grant, err := h.eng.RunGrant(result.RunToken)
	if err != nil {
		h.t.Fatal(err)
	}
	return flow.WithRunGrant(ctx(), grant)
}

func amendPatch() []flow.SliceSpec {
	return []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}, {Title: "Validate JSON", Repo: "acme/app"}}
}

func TestPlanDecide(t *testing.T) {
	t.Run("fencing and retry", func(t *testing.T) {
		h := amendHarness(t, false, false)
		baseline := h.item("I1").DecisionRevision
		answers := amendAnswer(2, "JSON")
		_, err := h.eng.DecidePlan(ctx(), "planner", "", "I1", &baseline, answers)
		wantCode(t, err, flow.CodeForbidden)
		_, err = h.eng.DecidePlan(ctx(), "pat", "", "I1", nil, answers)
		wantCode(t, err, flow.CodeInvalid)
		decideAmend(h, "same", 2, "CSV")
		if it := h.item("I1"); it.Amend != nil || it.DecisionRevision != baseline {
			t.Fatal(it)
		}
		decideAmend(h, "change", 2, "JSON")
		it := h.item("I1")
		if it.Amend == nil || it.HoldsPlan || !h.slice("I1.1").AmendHold || h.slice("I1.2").AmendHold || it.DecisionRevision == baseline {
			t.Fatal(it)
		}
		_, err = h.eng.DecidePlan(ctx(), "pat", "", "I1", &baseline, answers)
		wantCode(t, err, flow.CodeConflict)
		if result := h.ok(h.eng.DecidePlan(ctx(), "pat", "change", "I1", &baseline, answers)); !result.Duplicate {
			t.Fatal(result)
		}
		_, err = h.eng.DecidePlan(ctx(), "pat", "change", "I1", &baseline, amendAnswer(2, "XML"))
		wantCode(t, err, flow.CodeConflict)
		_, result := claimAmend(h, "pat", "", "I1")
		_, err = h.eng.DecidePlan(amendToken(h, result), "pat", "change", "I1", &baseline, answers)
		wantCode(t, err, flow.CodeForbidden)
		before, seq := h.item("I1"), h.eng.LastSeq()
		_, err = h.eng.DecidePlan(ctx(), "pat", "", "I1", &before.DecisionRevision, append(amendAnswer(1, "Download"), amendAnswer(2, "XML")...))
		wantCode(t, err, flow.CodeConflict)
		if !reflect.DeepEqual(before, h.item("I1")) || seq != h.eng.LastSeq() {
			t.Fatal("conflicting change mutated item")
		}
		decideAmend(h, "label", 1, "Download")
		if h.item("I1").Decisions[0].Answer != "Download" {
			t.Fatal(h.item("I1"))
		}
	})
	t.Run("dropped claim fences the patch, not the answer", func(t *testing.T) {
		h := amendHarness(t, false, false)
		claim := h.claim("laptop")
		h.ok(h.eng.ReleaseRun(ctx(), "laptop", "", claim.RunID))
		decideAmend(h, "", 2, "JSON")
		if h.item("I1").Amend != nil {
			t.Fatal(h.item("I1"))
		}
		later := h.claim("laptop")
		h.eng = h.reload()
		if old, next := handoffRun(h, claim.RunID), handoffRun(h, later.RunID); old.History.Decisions[1].Answer != "CSV" || next.History.Decisions[1].Answer != "JSON" {
			t.Fatal(old.History, next.History)
		}
	})
	t.Run("PR on an unclaimed slice fences the patch, not the answer", func(t *testing.T) {
		h := amendHarness(t, false, false)
		h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 1, "head"))
		before := h.slice("I1.1")
		if before.LastRunID != "" || before.Status != flow.SliceQueued || before.PR == nil {
			t.Fatal(before)
		}
		decideAmend(h, "", 2, "JSON")
		if it := h.item("I1"); it.Amend != nil || it.Decisions[1].Answer != "JSON" || !reflect.DeepEqual(before, h.slice("I1.1")) {
			t.Fatal(it, h.slice("I1.1"))
		}
	})
}

func TestApproveWithAffectingOverride(t *testing.T) {
	h := amendHarness(t, false, true)
	h.eng = h.reload()
	it := h.item("I1")
	if it.Status != flow.ItemExecuting || !it.HoldsPlan || it.Amend == nil || !slices.Equal(it.Amend.Affected, []int{1}) ||
		!slices.Equal(it.Slices, []string{"I1.1", "I1.2"}) || it.Decisions[1].Answer != "JSON" || !h.slice("I1.1").AmendHold || h.slice("I1.2").AmendHold {
		t.Fatal(it)
	}
	h.ok(h.eng.Claim(ctx(), "laptop", "", "laptop", "", "I1.2"))
}

func TestAmendHolds(t *testing.T) {
	h := amendHarness(t, false, true)
	_, err := h.eng.Claim(ctx(), "laptop", "", "laptop", "", "I1.1")
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "held for a plan amend") {
		t.Fatal(err)
	}
	if claim := h.claim("laptop"); claim.SliceID != "I1.2" {
		t.Fatal(claim)
	}
}

func TestAmendClaimAndBrief(t *testing.T) {
	t.Run("held slot first and exact replay", func(t *testing.T) {
		h := amendHarness(t, false, true)
		claim, original := claimAmend(h, "planner", "claim", "")
		retry, replay := claimAmend(h, "planner", "claim", "")
		if claim != retry || replay.RunToken == "" || replay.RunToken == original.RunToken || !replay.Duplicate {
			t.Fatal(claim, retry, replay)
		}
		history := handoffRun(h, claim.RunID).PlanHistory
		if history.Reason != "amend" || len(history.Baseline) != 2 || history.Baseline[0].ID != "I1.1" || !reflect.DeepEqual(history.Baseline[0].SliceSpec, amendSpecs[0]) ||
			!slices.Equal(history.Affected, []int{1}) || history.Decisions[1].Answer != "JSON" || !reflect.DeepEqual(history.Changes, []flow.DecisionChange{{Decision: 2, Previous: "CSV", Answer: "JSON"}}) {
			t.Fatal(history)
		}
		decideAmend(h, "", 1, "Download")
		h.eng = h.reload()
		if !reflect.DeepEqual(history, handoffRun(h, claim.RunID).PlanHistory) {
			t.Fatal("amend history changed")
		}
	})
	t.Run("slotless and real verify notice", func(t *testing.T) {
		h := amendHarness(t, true, false)
		decideAmend(h, "", 2, "JSON")
		h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I2"))
		_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
		wantCode(t, err, flow.CodeNoCapacity)
		h.ok(h.eng.DropPlan(ctx(), "planner", "", "I2"))
		claimAmend(h, "planner", "", "")
	})
}

func TestAmendPropose(t *testing.T) {
	h := amendHarness(t, false, true)
	claim := h.claim("laptop")
	h.ok(h.eng.Submit(ctx(), "laptop", "", claim.RunID, "agent/example"))
	h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/docs", 10, "example"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "pat"))
	before, _ := json.Marshal(h.slice("I1.2"))
	plan, result := claimAmend(h, "planner", "", "I1")
	scoped := amendToken(h, result)
	patch := amendPatch()
	beforeItem, beforeSeq := h.item("I1"), h.eng.LastSeq()
	for _, invalid := range [][]flow.SliceSpec{patch[1:], {patch[0], patch[0]}, {{Replaces: 2, Title: "Wrong target", Repo: "acme/app"}},
		{patch[0], patch[1], {Replaces: 2, Title: "Guide", Repo: "acme/docs", After: []int{3}}},
		{{Replaces: 1, Title: "Cycle", Repo: "acme/app", After: []int{3}}, {Title: "Append", Repo: "acme/app", After: []int{1}}}} {
		_, err := h.eng.ProposePlanForRun(scoped, "planner", "", plan.RunID, "I1", invalid)
		wantCode(t, err, flow.CodeInvalid)
	}
	_, err := h.eng.ProposeRunPlan(scoped, "planner", "", plan.RunID, "I1", patch, exampleDecisions())
	wantCode(t, err, flow.CodeInvalid)
	if handoffRun(h, plan.RunID).Closed || h.eng.LastSeq() != beforeSeq || !reflect.DeepEqual(h.item("I1"), beforeItem) {
		t.Fatal("invalid patch changed state")
	}
	patch[0].After, patch[1].After = []int{2}, []int{2}
	h.ok(h.eng.ProposePlanForRun(scoped, "planner", "", plan.RunID, "I1", patch))
	if len(h.item("I1").Slices) != 2 {
		t.Fatal("proposing a patch appended a slice")
	}
	revision := h.item("I1").Amend.Revision
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve", "I1", nil, &revision))
	h.eng = h.reload()
	if replay := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve", "I1", nil, &revision)); !replay.Duplicate {
		t.Fatal(replay)
	}
	seq := h.eng.LastSeq()
	baseline := h.item("I1").ProposalRevision
	for _, stale := range []*int64{nil, &baseline} {
		_, err := h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve", "I1", nil, stale)
		wantCode(t, err, flow.CodeConflict)
	}
	if h.eng.LastSeq() != seq {
		t.Fatal("stale amend approval replay wrote events")
	}
	after, _ := json.Marshal(h.slice("I1.2"))
	if string(before) != string(after) || !slices.Equal(h.item("I1").Slices, []string{"I1.1", "I1.2", "I1.3"}) ||
		h.slice("I1.1").Title != patch[0].Title || h.slice("I1.3").Title != patch[1].Title || len(h.slice("I1.1").WaitsOn) != 0 || len(h.slice("I1.3").WaitsOn) != 0 {
		t.Fatal(string(before), string(after), h.item("I1"))
	}
	appended, _ := json.Marshal(h.slice("I1.3"))
	firstRevision := revision
	decideAmend(h, "", 2, "XML")
	plan, result = claimAmend(h, "planner", "", "I1")
	if history := handoffRun(h, plan.RunID).PlanHistory; len(history.Baseline) != 3 || !slices.Equal(history.Baseline[0].After, []int{2}) {
		t.Fatal(history)
	}
	patch[1].Title = "Validate XML"
	h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", plan.RunID, "I1", patch))
	revision = h.item("I1").Amend.Revision
	seq = h.eng.LastSeq()
	for _, stale := range []*int64{&baseline, &firstRevision} {
		_, err := h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, stale)
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "Stale decline", stale)
		wantCode(t, err, flow.CodeConflict)
	}
	if h.eng.LastSeq() != seq || len(h.item("I1").Slices) != 3 {
		t.Fatal("stale amend action changed state or appended a slice")
	}
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve-next", "I1", nil, &revision))
	h.eng = h.reload()
	if replay := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "approve-next", "I1", nil, &revision)); !replay.Duplicate {
		t.Fatal(replay)
	}
	finalSibling, _ := json.Marshal(h.slice("I1.2"))
	finalAppended, _ := json.Marshal(h.slice("I1.3"))
	if string(finalSibling) != string(before) || string(finalAppended) != string(appended) ||
		!slices.Equal(h.item("I1").Slices, []string{"I1.1", "I1.2", "I1.3", "I1.4"}) || h.slice("I1.4").Title != "Validate XML" {
		t.Fatal(h.item("I1"))
	}
}

func TestAmendApproval(t *testing.T) {
	h := amendHarness(t, false, true)
	baseline := h.item("I1").ProposalRevision
	claim, _ := claimAmend(h, "pat", "", "I1")
	h.ok(h.eng.ProposePlanForRun(ctx(), "pat", "", claim.RunID, "I1", amendPatch()))
	first := h.item("I1").Amend.Revision
	_, err := h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &first)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "Revise", &first)
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", amendPatch(), "sam"))
	current := h.item("I1").Amend.Revision
	for _, revision := range []*int64{nil, &baseline, &first} {
		_, err := h.eng.ApprovePlanAtRevision(ctx(), "sam", "", "I1", nil, revision)
		wantCode(t, err, flow.CodeConflict)
		_, err = h.eng.SendBackPlanAtRevision(ctx(), "sam", "", "I1", "Revise", revision)
		wantCode(t, err, flow.CodeConflict)
	}
	_, err = h.eng.ApprovePlanAtRevision(ctx(), "rev", "", "I1", nil, &current)
	wantCode(t, err, flow.CodeForbidden)
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "sam", "amend-approval", "I1", nil, &current))
	h.eng = h.reload()
	if replay := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "sam", "amend-approval", "I1", nil, &current)); !replay.Duplicate {
		t.Fatal(replay)
	}
	_, err = h.eng.ApprovePlanAtRevision(ctx(), "sam", "another-key", "I1", nil, &current)
	wantCode(t, err, flow.CodeConflict)
	if it := h.item("I1"); len(it.Slices) != 3 || it.HoldsPlan || it.Amend != nil || it.PlanApprovedBy != "pat" || it.ApprovedRevision != baseline {
		t.Fatal(it)
	}
	decideAmend(h, "", 2, "XML")
	claim, result := claimAmend(h, "planner", "", "I1")
	h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", claim.RunID, "I1", amendPatch()))
	current = h.item("I1").Amend.Revision
	_, err = h.eng.ApprovePlanAtRevision(ctx(), "sam", "", "I1", nil, &current)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &current))
}

func TestAmendApprovalAfterOwnerChange(t *testing.T) {
	for _, action := range []string{"approve", "decline"} {
		t.Run(action, func(t *testing.T) {
			h := amendHarness(t, false, true)
			claim, result := claimAmend(h, "planner", "", "I1")
			h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", claim.RunID, "I1", amendPatch()))
			revision := h.item("I1").Amend.Revision
			h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "lee"))
			h.eng = h.reload()
			before := h.eng.LastSeq()
			_, err := h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "Revise", &revision)
			wantCode(t, err, flow.CodeForbidden)
			if h.eng.LastSeq() != before {
				t.Fatal("former owner's requests changed state")
			}
			if amend := h.item("I1").Amend; amend.Approver != "lee" || amend.Revision != revision {
				t.Fatal(amend)
			}
			if action == "approve" {
				h.ok(h.eng.ApprovePlanAtRevision(ctx(), "lee", "", "I1", nil, &revision))
			} else {
				h.ok(h.eng.SendBackPlanAtRevision(ctx(), "lee", "", "I1", "Revise", &revision))
			}
		})
	}
	t.Run("hand proposal keeps named approver", func(t *testing.T) {
		h := amendHarness(t, false, true)
		claim, _ := claimAmend(h, "pat", "", "I1")
		h.ok(h.eng.ProposePlanForRun(ctx(), "pat", "", claim.RunID, "I1", amendPatch()))
		h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", amendPatch(), "sam"))
		h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
		h.ok(h.eng.SetOwner(ctx(), "sam", "", "I1", "lee"))
		assertInbox := func() {
			t.Helper()
			h.eng.View(func(state *flow.State) {
				isAmendApproval := func(flag *flow.Flag) bool {
					return flag.Subject == (flow.Subject{Kind: flow.SubjectItem, ID: "I1"}) && flag.Ask == flow.AskApprove
				}
				if !slices.ContainsFunc(state.Inbox("sam"), isAmendApproval) || slices.ContainsFunc(state.Inbox("lee"), isAmendApproval) {
					t.Fatal("the hand amend approval ask must stay in the named approver's inbox")
				}
			})
		}
		assertInbox()
		h.eng = h.reload()
		assertInbox()
		amend := h.item("I1").Amend
		if amend.Approver != "sam" {
			t.Fatal(amend)
		}
		_, err := h.eng.ApprovePlanAtRevision(ctx(), "lee", "", "I1", nil, &amend.Revision)
		wantCode(t, err, flow.CodeForbidden)
		h.ok(h.eng.ApprovePlanAtRevision(ctx(), "sam", "", "I1", nil, &amend.Revision))
	})
}

func TestAmendLifecycle(t *testing.T) {
	for _, path := range []string{"lease then later tick", "late first tick", "ask timeout", "answered ask"} {
		t.Run(path, func(t *testing.T) {
			h := amendHarness(t, true, false)
			notice := h.item("I1").AutoApproval.NoticeID
			decideAmend(h, "", 2, "JSON")
			claim, result := claimAmend(h, "planner", "", "I1")
			h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", claim.RunID, "I1", amendPatch()))
			revision := h.item("I1").Amend.Revision
			h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "decline", "I1", "Refine the change", &revision))
			if !h.item("I1").HoldsPlan || h.item("I1").Amend.Phase != "queued" || !h.slice("I1.1").AmendHold || h.slice("I1.2").AmendHold {
				t.Fatal(h.item("I1"))
			}
			claim, _ = claimAmend(h, "planner", "", "")
			if history := handoffRun(h, claim.RunID).PlanHistory; history.AmendReason != "Refine the change" {
				t.Fatal(history)
			}
			switch path {
			case "lease then later tick":
				h.clock.advance(h.cfg.Lease)
				h.ok(h.eng.Tick(ctx()))
				if !h.item("I1").HoldsPlan || !handoffRun(h, claim.RunID).Closed {
					t.Fatal(h.item("I1"))
				}
				h.clock.advance(h.cfg.StallTimeout)
			case "late first tick":
				h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
			case "ask timeout", "answered ask":
				h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which example?", "pat"))
				if path == "ask timeout" {
					h.clock.advance(h.cfg.AskTimeout)
				} else {
					h.clock.advance(h.cfg.StallTimeout - time.Second)
					var ask string
					h.eng.View(func(st *flow.State) {
						for _, flag := range st.Inbox("pat") {
							if flag.Ask == flow.AskAnswer {
								ask = flag.ID
							}
						}
					})
					h.ok(h.eng.ResolveFlag(ctx(), "pat", "", ask, "Use an example record"))
					h.clock.advance(time.Second)
					h.ok(h.eng.Tick(ctx()))
					if !h.item("I1").HoldsPlan {
						t.Fatal("answer did not restart the stall clock")
					}
					h.clock.advance(h.cfg.StallTimeout - time.Second)
				}
			}
			parked := h.ok(h.eng.Tick(ctx()))
			if !slices.ContainsFunc(parked.Events, func(event flow.Event) bool { return event.Type == flow.EvAmendParked }) {
				t.Fatal(parked)
			}
			if it := h.item("I1"); it.HoldsPlan || it.Status != flow.ItemExecuting || !it.Amend.Front || !h.slice("I1.1").AmendHold {
				t.Fatal(it)
			}
			if again := h.ok(h.eng.Tick(ctx())); slices.ContainsFunc(again.Events, func(event flow.Event) bool { return event.Type == flow.EvAmendParked }) {
				t.Fatal("parked twice", again)
			}
			h.eng.View(func(st *flow.State) {
				if st.Flags[notice].Closed {
					t.Fatal("parking closed automatic approval notice")
				}
			})
			claimAmend(h, "planner", "", "")
		})
	}
	for _, phase := range []string{"queued", "running", "parked"} {
		t.Run("withdraw "+phase, func(t *testing.T) {
			h := amendHarness(t, true, false)
			notice := h.item("I1").AutoApproval.NoticeID
			decideAmend(h, "", 2, "JSON")
			var claim flow.PlanClaim
			if phase != "queued" {
				claim, _ = claimAmend(h, "planner", "", "I1")
			}
			if phase == "parked" {
				h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
				h.ok(h.eng.Tick(ctx()))
				h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I2"))
			}
			h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "Revisit the baseline"))
			if it := h.item("I1"); it.Amend != nil || len(it.Slices) != 0 || len(it.Decisions) != 0 || it.DecisionRevision != 0 || it.HoldsPlan != (phase != "parked") || (phase == "parked" && !it.Front) {
				t.Fatal(it)
			}
			if claim.RunID != "" && !handoffRun(h, claim.RunID).Closed {
				t.Fatal("withdrawal did not close run")
			}
			h.eng.View(func(st *flow.State) {
				if !st.Flags[notice].Closed || st.Slices["I1.1"] != nil || st.Slices["I1.2"] != nil {
					t.Fatal("withdrawal left the notice or materialised slices")
				}
			})
			if phase == "parked" {
				h.eng = h.reload()
				_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
				wantCode(t, err, flow.CodeNoCapacity)
				h.ok(h.eng.DropPlan(ctx(), "planner", "", "I2"))
			}
			next, _ := claimAmend(h, "planner", "", "I1")
			history := handoffRun(h, next.RunID).PlanHistory
			if history.Reason != flow.ResumeSentBack || len(history.Decisions) != 2 || history.Decisions[1].Answer != "JSON" {
				t.Fatal(history)
			}
			h.eng = h.reload()
			if replayed := handoffRun(h, next.RunID).PlanHistory; !reflect.DeepEqual(history, replayed) {
				t.Fatal(replayed)
			}
		})
	}
}
