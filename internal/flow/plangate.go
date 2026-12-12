package flow

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	EvWorkstreamPlanGateSet = "workstream_plan_gate_set"
	EvPlanAutoApproved      = "plan_auto_approved"
	EvPlanDeclined          = "plan_declined"
	EvPlanSentBack          = "plan_sent_back"
	ResumeSentBack          = "sent_back"
)

type PlanGate struct {
	Approval      string `json:"approval"`
	HumanFromTier int    `json:"human_from_tier,omitempty"`
}

func DefaultPlanGate() PlanGate { return PlanGate{Approval: "always"} }

func (ws Workstream) PlanGateSetting() PlanGate {
	return resolveSettings(planGateFields, DefaultPlanGate(), ws.settingDefaults().PlanGate, ws.OwnPlanGate)
}

func (g PlanGate) Validate() error {
	issues := &validation.Issues{}
	g.Check(issues)
	return issues.First()
}

func (g PlanGate) Check(issues *validation.Issues) {
	switch g.Approval {
	case "always", "never":
		if g.HumanFromTier != 0 {
			issues.Add("human_from_tier", fail(CodeInvalid, "human_from_tier is only valid with human_from_tier approval"))
		}
	case "human_from_tier":
		if g.HumanFromTier < 1 || g.HumanFromTier > 3 {
			issues.Add("human_from_tier", fail(CodeInvalid, "human_from_tier must be between 1 and 3"))
		}
	default:
		issues.Add("approval", fail(CodeInvalid, "invalid plan approval %q; use always, never, or human-from-tier:N", g.Approval), "use always, never, or human_from_tier")
	}
}

func (g PlanGate) String() string {
	switch g.Approval {
	case "human_from_tier":
		return fmt.Sprintf("human-from-tier:%d", g.HumanFromTier)
	case "never":
		return "never"
	default:
		return "always"
	}
}

func ParsePlanGate(value string) (PlanGate, error) {
	gate := PlanGate{Approval: value}
	if tier, ok := strings.CutPrefix(value, "human-from-tier:"); ok {
		number, err := strconv.Atoi(tier)
		if err != nil {
			return PlanGate{}, fail(CodeInvalid, "invalid plan approval tier %q", tier)
		}
		gate = PlanGate{Approval: "human_from_tier", HumanFromTier: number}
	}
	return gate, gate.Validate()
}

func (g PlanGate) needsHuman(tier int) bool {
	switch g.Approval {
	case "never":
		return false
	case "human_from_tier":
		return tier >= g.HumanFromTier
	default:
		return true
	}
}

type planGateSet struct {
	Own        *[]string `json:"own,omitempty"`
	Workstream string    `json:"workstream"`
	Gate       PlanGate  `json:"gate"`
}

type planAutoApproved struct {
	ItemID   string   `json:"item_id"`
	RunID    string   `json:"run_id"`
	Gate     PlanGate `json:"gate"`
	Tier     int      `json:"tier"`
	NoticeID string   `json:"notice_id"`
}

type AutoApproval struct {
	RunID    string    `json:"run_id"`
	Gate     PlanGate  `json:"gate"`
	Tier     int       `json:"tier"`
	NoticeID string    `json:"notice_id"`
	At       time.Time `json:"at"`
}

type planDeclined struct {
	ItemID   string `json:"item_id"`
	Reason   string `json:"reason"`
	Revision int64  `json:"revision,omitempty"`
}

type planSentBack struct {
	Revision int64    `json:"revision,omitempty"`
	ItemID   string   `json:"item_id"`
	Reason   string   `json:"reason"`
	SliceIDs []string `json:"slice_ids"`
	Queued   bool     `json:"queued,omitempty"`
}

func (e *Engine) SetPlanGate(ctx context.Context, actor, requestID, workstream string, gate PlanGate) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		if err := gate.Validate(); err != nil {
			return err
		}
		if own, changed := settingsUpdate(planGateFields, ws.OwnPlanGate, &gate, ws.PlanGateSetting(), gate); changed {
			d.emit(EvWorkstreamPlanGateSet, planGateSet{Workstream: workstream, Gate: gate, Own: own})
		}
		return nil
	})
}

func (d *decider) planningClaimants(itemID string) map[string]bool {
	claimants := make(map[string]bool)
	for _, run := range d.s.Runs {
		if run.Stage == "plan" && run.ItemID == itemID {
			claimants[run.Claimant] = true
		}
	}
	return claimants
}

func (d *decider) planGateAllows(it *Item, source string) (PlanGate, bool) {
	gate := d.s.Workstreams[it.Workstream].PlanGateSetting()
	if (source != proposalRun && source != proposalBacklog) || gate.needsHuman(it.PredictedTier) || it.TierDefaulted || it.PlanSentBack {
		return gate, false
	}
	claimants := d.planningClaimants(it.ID)
	subject := Subject{Kind: SubjectItem, ID: it.ID}
	for _, flag := range d.s.Flags {
		if flag.Subject != subject {
			continue
		}
		switch flag.Ask {
		case AskDecide, AskAnswer, AskVerify:
			if !flag.Closed || flag.Outcome == "timed_out" || flag.resolution == flagClosedWithoutAnswer ||
				flag.AnsweredBy == d.actor || claimants[flag.AnsweredBy] {
				return gate, false
			}
		}
	}
	return gate, true
}

func (d *decider) applyPlanGate(it *Item, owner string, sliceCount int, decisions []PlanDecision, runID, source string) {
	gate, allowed := d.planGateAllows(it, source)
	if !allowed {
		return
	}
	actor := d.actor
	d.actor = SystemActor
	defer func() { d.actor = actor }()
	first := len(d.events)
	tier := it.PredictedTier
	evidence := fmt.Sprintf("approved automatically by the workstream's plan gate (%s) at tier %d", gate, tier)
	d.emit(EvFlagResolved, flagResolved{FlagID: d.lastFlagID(), Answer: evidence, Resolution: flagClosedWithoutAnswer})
	ids := make([]string, sliceCount)
	for index := range ids {
		ids[index] = fmt.Sprintf("%s.%d", it.ID, index+1)
	}
	d.emit(EvPlanApproved, planApproved{ItemID: it.ID, ConfirmedTier: tier, SliceIDs: ids})
	notice := fmt.Sprintf("The plan for %s (%d slices) was %s; the slices came from the backlog. Answer to acknowledge; to change the plan, edit the backlog item.", it.Title, sliceCount, evidence)
	if source == proposalRun {
		notice = fmt.Sprintf("The plan for %s (%d slices) was %s; runner %s proposed it under run %s. Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back %s --reason TEXT.",
			it.Title, sliceCount, evidence, d.s.Runs[runID].RunnerID, runID, it.ID)
	}
	d.raiseFlag(Subject{Kind: SubjectItem, ID: it.ID}, AskVerify, owner, notice+planDecisionText(decisions, true))
	d.emit(EvPlanAutoApproved, planAutoApproved{ItemID: it.ID, RunID: runID, Gate: gate, Tier: tier, NoticeID: d.lastFlagID()})
	d.gateEvents = make(map[int]bool, len(d.events)-first)
	for index := first; index < len(d.events); index++ {
		d.gateEvents[index] = true
	}
}

func (d *decider) lastFlagID() string {
	return fmt.Sprintf("F%d", len(d.s.Flags)+d.newFlags)
}

func (d *decider) closePlanGateNotice(it *Item, answer string) {
	if it.AutoApproval == nil {
		return
	}
	if flag := d.s.Flags[it.AutoApproval.NoticeID]; flag != nil && !flag.Closed {
		d.markClosed(flag.ID)
		d.emit(EvFlagResolved, flagResolved{FlagID: flag.ID, Answer: answer, Resolution: flagClosedWithoutAnswer})
	}
}

func (s *State) checkPlanSendBack(it *Item) error {
	if it.Status != ItemExecuting {
		return fail(CodeConflict, "the plan for %s is no longer executing", it.ID)
	}
	for _, id := range it.Slices {
		slice := s.Slices[id]
		if slice == nil || slice.Status != SliceQueued || slice.LastRunID != "" {
			return fail(CodeConflict, "slice %s has been claimed or dropped; the plan can no longer be sent back", id)
		}
	}
	return nil
}

func (s *State) checkNoSlicePR(it *Item) error {
	for _, id := range it.Slices {
		if slice := s.Slices[id]; slice.PR != nil || slice.Adopted != nil {
			return fail(CodeConflict, "slice %s has a PR; the plan can no longer be sent back", id)
		}
	}
	return nil
}

func (e *Engine) SendBackPlan(ctx context.Context, actor, requestID, itemID, reason string) (Result, error) {
	return e.SendBackPlanAtRevision(ctx, actor, requestID, itemID, reason, nil)
}

func (e *Engine) SendBackPlanAtRevision(ctx context.Context, actor, requestID, itemID, reason string, revision *int64) (Result, error) {
	ctx = e.requirePermission(ctx, "send-back", Subject{Kind: SubjectItem, ID: itemID}, "")
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot send back a plan")
	}
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if it.AmendPending() {
			if err := amendRevision(it, revision); err != nil {
				return err
			}
		}
		if strings.TrimSpace(reason) == "" {
			return fail(CodeInvalid, "a send-back reason is required")
		}
		if err := ValidateReplyNotes([]ReviewReply{{Note: reason}}); err != nil {
			return err
		}
		if it.AmendPending() {
			return d.declineAmend(it, revision, reason)
		}
		rev, err := proposalPrecondition(it, revision)
		if err != nil {
			return err
		}
		if it.backlogAuthored() || it.ProposalSource == proposalBacklog {
			return fail(CodeConflict, "the plan for %s is the slices authored in its backlog item, so it cannot be declined or withdrawn; to change the plan, edit the backlog item", it.ID)
		}
		if it.Status == ItemPlanning && len(it.Proposal) > 0 {
			if (it.ProposalSource == proposalHand && actor == it.HandProposer) ||
				(it.ProposalSource == proposalClaimant && actor == it.ProposedBy) {
				return fail(CodeForbidden, "%s proposed this plan and cannot decline it; ask another approver to decline it, or replace it with plan propose naming another approver", actor)
			}
			if actor != it.Owner && (it.Approver == "" || actor != it.Approver) {
				return fail(CodeForbidden, "only the item owner or the plan's named approver can decline it")
			}
			if it.PlanRunID != "" {
				d.emit(EvRunClosed, runClosed{RunID: it.PlanRunID, Reason: CloseSuperseded})
			}
			d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, "closed: the plan was declined")
			d.emit(EvPlanDeclined, planDeclined{ItemID: it.ID, Reason: reason, Revision: rev})
			return nil
		}
		switch {
		case it.AutoApproval != nil:
			if actor != it.Owner {
				return fail(CodeForbidden, "only the item owner can send back an automatically approved plan")
			}
		case it.PlanApprovedBy != "":
			if actor != it.Owner && actor != it.PlanApprovedBy {
				return fail(CodeForbidden, "only the item owner or the person who approved the plan can withdraw it")
			}
		default:
			return fail(CodeConflict, "the plan for %s has no recorded approval to withdraw", it.ID)
		}
		if err := d.s.checkPlanSendBack(it); err != nil {
			return err
		}
		if err := d.s.checkNoSlicePR(it); err != nil {
			return err
		}
		d.closePlanGateNotice(it, reason)
		if it.Amend != nil {
			if it.PlanRunID != "" {
				d.emit(EvRunClosed, runClosed{RunID: it.PlanRunID, Reason: CloseSuperseded})
			}
			d.closeAmendAsks(it, "closed: the plan was withdrawn")
			d.emit(EvAmendCancelled, itemRef{ItemID: it.ID})
		}
		for _, id := range it.Slices {
			d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: id}, "", "closed: the plan was sent back")
		}
		full := !it.HoldsPlan && d.s.StageUsage(it.Workstream).Plan >= d.s.Workstreams[it.Workstream].Limits().Plan
		d.emit(EvPlanSentBack, planSentBack{ItemID: itemID, Reason: reason, SliceIDs: it.Slices, Queued: full, Revision: rev})
		return nil
	})
	return checkConditionReplay(res, err, actor, requestID, []string{EvPlanSentBack, EvPlanDeclined, EvAmendDeclined}, func(payload amendConfirmation) bool {
		return matchPlanPin(payload.Revision, revision) && payload.ItemID == itemID && payload.Reason == reason
	})
}

func matchPlanPin(recorded int64, submitted *int64) bool {
	return (submitted == nil && recorded == 0) || (submitted != nil && *submitted > 0 && recorded == *submitted)
}
