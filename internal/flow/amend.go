package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	EvPlanDecided    = "plan_decided"
	EvAmendQueued    = "amend_queued"
	EvAmendStarted   = "amend_started"
	EvAmendProposed  = "amend_proposed"
	EvAmendApproved  = "amend_approved"
	EvAmendDeclined  = "amend_declined"
	EvAmendParked    = "amend_parked"
	EvAmendCancelled = "amend_cancelled"
)

type DecisionChange struct {
	Decision int    `json:"decision"`
	Previous string `json:"previous"`
	Answer   string `json:"answer"`
}

type PlanAmend struct {
	Skill      *SkillPin        `json:"skill_pin,omitempty"`
	Flag       string           `json:"-"`
	Affected   []int            `json:"affected"`
	Changes    []DecisionChange `json:"changes"`
	Phase      string           `json:"phase"`
	Front      bool             `json:"front,omitempty"`
	Revision   int64            `json:"revision,omitempty"`
	Patch      []SliceSpec      `json:"patch,omitempty"`
	ProposedBy string           `json:"proposed_by,omitempty"`
	Source     string           `json:"source,omitempty"`
	RunID      string           `json:"run_id,omitempty"`
	Approver   string           `json:"approver,omitempty"`
	Reason     string           `json:"reason,omitempty"`
}

func (it *Item) AmendPending() bool { return it.Amend != nil && it.Amend.Revision > 0 }

func (it *Item) IsHandAmendApprovalAsk(subject Subject, ask AskType) bool {
	return it.AmendPending() && it.Amend.Source == proposalHand && subject.Kind == SubjectItem && subject.ID == it.ID && ask == AskApprove
}

func (it *Item) ActionPlanRevision() int64 {
	if it.AmendPending() {
		return it.Amend.Revision
	}
	return it.ProposalRevision
}

func (s *State) FlagView(flag *Flag) Flag {
	view := *flag
	if flag.UnconfirmedRemote != nil {
		copy := *flag.UnconfirmedRemote
		view.UnconfirmedRemote = &copy
	}
	if flag.DroppedPR != nil {
		observation := *flag.DroppedPR
		view.DroppedPR = &observation
	}
	if flag.Ask == AskMerge || flag.Ask == AskVerify {
		if _, _, meta, err := s.criteriaTarget(flag.Subject); err == nil {
			view.CurrentCriteriaRevision = meta.CriteriaRevision
		}
	}
	view.CriteriaOutOfDate = view.CurrentCriteriaRevision != view.CriteriaRevision
	if flag.Subject.Kind == SubjectItem {
		it := s.Items[flag.Subject.ID]
		if it != nil && it.AmendPending() && it.AutoApproval != nil && it.AutoApproval.NoticeID == flag.ID {
			view.Question = strings.Replace(view.Question, fmt.Sprintf("Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back %s --reason TEXT.", it.ID), "Answer to acknowledge.", 1)
		}
	}
	return view
}

type amendQueued struct {
	ItemID   string           `json:"item_id"`
	Affected []int            `json:"affected"`
	Changes  []DecisionChange `json:"changes"`
	KeepSlot bool             `json:"keep_slot,omitempty"`
}

type amendConfirmation struct {
	*SlackDecisionAudit `json:",omitempty"`
	ItemID              string `json:"item_id"`
	Revision            int64  `json:"revision"`
	Reason              string `json:"reason,omitempty"`
	Tier                *int   `json:"tier,omitempty"`
}

type planDecided struct {
	ItemID    string             `json:"item_id"`
	Revision  int64              `json:"revision"`
	Overrides []DecisionOverride `json:"overrides"`
	Changes   []DecisionChange   `json:"changes,omitempty"`
}

func replayHas(res Result, typ string) bool {
	return res.Duplicate && slices.ContainsFunc(res.Events, func(event Event) bool { return event.Type == typ })
}

func equalTier(left, right *int) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

type decisionEdits struct {
	changes   []DecisionChange
	triggers  []DecisionChange
	affected  []int
	affecting bool
}

func (sl *Slice) amendReplaceable() bool {
	return sl.LastRunID == "" && sl.Status == SliceQueued && sl.PR == nil && sl.Adopted == nil
}

func (d *decider) decisionChanges(it *Item, answers []DecisionAnswer, overrides []DecisionOverride) decisionEdits {
	var edits decisionEdits
	for _, override := range overrides {
		answer := answers[override.Decision-1]
		if answer.Answer == override.Answer {
			continue
		}
		change := DecisionChange{Decision: override.Decision, Previous: answer.Answer, Answer: override.Answer}
		edits.changes = append(edits.changes, change)
		if len(answer.Affects) == 0 {
			continue
		}
		edits.affecting = true
		if slices.ContainsFunc(answer.Affects, func(position int) bool {
			return position <= len(it.Slices) && !d.s.Slices[it.Slices[position-1]].amendReplaceable()
		}) {
			continue
		}
		edits.triggers = append(edits.triggers, change)
		edits.affected = append(edits.affected, answer.Affects...)
	}
	slices.Sort(edits.affected)
	edits.affected = slices.Compact(edits.affected)
	return edits
}

func (d *decider) queueAmend(it *Item, edits decisionEdits, keepSlot bool) {
	if len(edits.affected) != 0 {
		d.emit(EvAmendQueued, amendQueued{ItemID: it.ID, Changes: edits.triggers, Affected: edits.affected, KeepSlot: keepSlot})
	}
}

func (e *Engine) DecidePlan(ctx context.Context, actor, requestID, itemID string, revision *int64, overrides []DecisionOverride) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot decide plan answers")
	}
	if revision == nil || *revision <= 0 || len(overrides) == 0 {
		return Result{}, fail(CodeInvalid, "plan decide needs a positive decision revision and at least one answer")
	}
	overrides = sortDecisionOverrides(overrides)
	e.mu.Lock()
	defer e.mu.Unlock()
	it := e.state.Items[itemID]
	if it == nil {
		return Result{}, errUnknown("item", itemID)
	}
	if !canActAsItemOwner(e.state, e.cfg, it, actor) {
		return Result{}, fail(CodeForbidden, "only the item owner with an active workstream role can decide plan answers")
	}
	res, err := e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		if it.Status != ItemExecuting || it.ApprovedRevision == 0 || it.DecisionRevision != *revision {
			return fail(CodeConflict, "the answers for %s changed or are not editable: revision %d, you confirmed %d", it.ID, it.DecisionRevision, *revision)
		}
		if err := validateDecisionOverrides(len(it.Decisions), overrides); err != nil {
			return err
		}
		edits := d.decisionChanges(it, it.Decisions, overrides)
		if edits.affecting && it.Amend != nil {
			return fail(CodeConflict, "item %s already has an amend", it.ID)
		}
		d.emit(EvPlanDecided, planDecided{ItemID: it.ID, Revision: *revision, Overrides: overrides, Changes: edits.changes})
		d.queueAmend(it, edits, false)
		return nil
	})
	return checkConditionReplay(res, err, actor, requestID, []string{EvPlanDecided}, func(payload planDecided) bool {
		return payload.ItemID == itemID && payload.Revision == *revision && slices.Equal(payload.Overrides, overrides)
	})
}

type BaselineSlice struct {
	Position int    `json:"position"`
	ID       string `json:"id"`
	SliceSpec
}

func (s *State) amendBaseline(it *Item) []BaselineSlice {
	positions := make(map[string]int, len(it.Slices))
	for index, id := range it.Slices {
		positions[id] = index + 1
	}
	baseline := make([]BaselineSlice, 0, len(it.Slices))
	for index, id := range it.Slices {
		slice := s.Slices[id]
		spec := SliceSpec{Title: slice.Title, Repo: slice.Repo, Notes: slice.Notes, Criteria: slices.Clone(slice.Criteria), Approvers: slices.Clone(slice.Approvers), AfterItems: slices.Clone(slice.AfterItems), SourceRef: slice.SourceRef, PRs: slices.Clone(slice.SourcePRs), Release: slice.Release}
		for _, after := range slice.After {
			spec.After = append(spec.After, positions[after])
		}
		baseline = append(baseline, BaselineSlice{Position: index + 1, ID: id, SliceSpec: spec})
	}
	return baseline
}

func (s *State) amendAsks(it *Item) []*Flag {
	flags := s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})
	return slices.DeleteFunc(flags, func(flag *Flag) bool { return it.AutoApproval != nil && flag.ID == it.AutoApproval.NoticeID })
}

func (d *decider) closeAmendAsks(it *Item, why string) {
	for _, flag := range d.s.amendAsks(it) {
		if flag.UnconfirmedRemote == nil && flag.DroppedPR == nil && !d.closedFlags[flag.ID] {
			d.markClosed(flag.ID)
			d.emit(EvFlagResolved, flagResolved{FlagID: flag.ID, Answer: why, Resolution: flagClosedWithoutAnswer})
		}
	}
}

func (d *decider) validateAmend(it *Item, patch []SliceSpec) error {
	baseline := d.s.amendBaseline(it)
	full := make([]SliceSpec, len(baseline))
	for index, slice := range baseline {
		full[index] = slice.SliceSpec
	}
	seen := map[int]bool{}
	allowed := d.s.Workstreams[it.Workstream].Repos
	for _, spec := range patch {
		position := spec.Replaces
		spec.Replaces = 0
		if spec.Title == "" || !validNoteText(spec.Notes) || !planRepoPattern.MatchString(spec.Repo) || (len(allowed) > 0 && !slices.Contains(allowed, strings.ToLower(spec.Repo))) {
			return fail(CodeInvalid, "amend slices need a title, valid notes and an allowed repo")
		}
		if err := validateItemRefs(it.Ref, spec.AfterItems); err != nil {
			return err
		}
		for _, ref := range spec.AfterItems {
			if target := d.s.itemByRef(ref); target == nil || target.Workstream != it.Workstream {
				return fail(CodeInvalid, "item %s lists after %s, which is not in this workstream", it.Ref, ref)
			}
		}
		if len(it.PRs) > 0 && len(spec.AfterItems) > 0 && !it.hasEarlierWork() {
			return fail(CodeInvalid, "item %s names PRs and dependencies", it.Ref)
		}
		if position == 0 {
			if spec.SourceRef != "" || len(spec.PRs) > 0 {
				return fail(CodeInvalid, "an appended amend slice cannot name source_ref or prs; they come only from the source item's child work items")
			}
			full = append(full, spec)
			continue
		}
		if seen[position] || !slices.Contains(it.Amend.Affected, position) {
			return fail(CodeInvalid, "amend replacement %d is repeated or not affected", position)
		}
		if replaced := d.s.Slices[it.Slices[position-1]]; (spec.SourceRef != "" && spec.SourceRef != replaced.SourceRef) || (len(spec.PRs) > 0 && !slices.Equal(spec.PRs, replaced.SourcePRs)) {
			return fail(CodeInvalid, "amend replacement %d cannot change source_ref or prs; the slice stays bound to its source child work item", position)
		}
		seen[position] = true
		slice := d.s.Slices[it.Slices[position-1]]
		if !slice.AmendHold || !slice.amendReplaceable() {
			return fail(CodeConflict, "slice %s is no longer replaceable", slice.ID)
		}
		full[position-1] = spec
	}
	if len(seen) != len(it.Amend.Affected) {
		return fail(CodeInvalid, "amend must replace all affected positions %v", it.Amend.Affected)
	}
	if err := validateAfter(full); err != nil {
		return err
	}
	graph := d.s.itemGraph(it.Workstream)
	graph[it.Ref] = allItemRefs(BacklogItem{After: it.After, Slices: full})
	return validateItemGraph(graph)
}

func (d *decider) proposeAmend(it *Item, patch []SliceSpec, decisions []PlanDecision, approver, source, runID string, remoteTerminated bool) error {
	patch = d.s.canonicalSpecs(patch)
	if len(decisions) != 0 {
		return fail(CodeInvalid, "an amend cannot propose new decisions")
	}
	if err := d.validateAmend(it, patch); err != nil {
		return err
	}
	if runID != "" {
		d.emit(EvRunClosed, runClosed{RunID: runID, Reason: CloseProposed, RemoteTerminated: remoteTerminated})
	}
	d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, "superseded by an amend proposal")
	d.emit(EvAmendProposed, planProposed{Skill: d.runSkill(runID), ItemID: it.ID, Slices: patch, Approver: approver, Source: source, RunID: runID})
	question := fmt.Sprintf("Approve the amend for %s (affected positions %v)? Use the amend revision from the board or my_inbox to approve or decline.", it.Title, it.Amend.Affected)
	for _, spec := range patch {
		if spec.Replaces > 0 {
			question += d.s.Slices[it.Slices[spec.Replaces-1]].CriteriaReplacementWarning(spec.Criteria)
		}
	}
	if source == proposalClaimant && d.actor == it.Owner {
		question += " The owner proposed without a run token and cannot approve or decline it. To name another approver, submit it with plan propose --approver."
	}
	d.raiseFlag(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, approver, question)
	return nil
}

func amendRevision(it *Item, revision *int64) error {
	if revision == nil || *revision <= 0 || *revision != it.Amend.Revision {
		return fail(CodeConflict, "item %s needs the exact amend revision %d", it.ID, it.Amend.Revision)
	}
	return nil
}

func (it *Item) AmendApprovalRefusal(actor string) error {
	if !it.AmendPending() {
		return fail(CodeConflict, "item %s has no pending amend", it.ID)
	}
	amend := it.Amend
	if amend.Source != proposalRun && actor == amend.ProposedBy {
		return fail(CodeConflict, "an amend proposed without a run token needs a different actor to approve it")
	}
	if amend.Source == proposalHand {
		if actor != amend.Approver {
			return fail(CodeForbidden, "only the named approver can approve this amend")
		}
	} else if actor != it.Owner {
		return fail(CodeConflict, "only the item owner can approve an amend proposed through a run")
	}
	return nil
}

func (d *decider) approveAmend(it *Item, revision *int64, tier *int, overrides []DecisionOverride) error {
	if d.cfg.SignIn && !canApprovePlan(d.s, d.cfg, it, d.actor) {
		return fail(CodeForbidden, "amend approval requires an item owner with an active workstream role or distinct named approver")
	}
	if err := amendRevision(it, revision); err != nil {
		return err
	}
	if len(overrides) != 0 || (tier != nil && *tier != it.ConfirmedTier) {
		return fail(CodeInvalid, "amend approval does not change decisions or tier")
	}
	if err := it.AmendApprovalRefusal(d.actor); err != nil {
		return err
	}
	amend := it.Amend
	if err := d.validateAmend(it, amend.Patch); err != nil {
		return err
	}
	d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, "amend approved")
	for _, spec := range amend.Patch {
		if spec.Replaces == 0 {
			d.closeItemMergeAsks(it, "unapproved sibling appended")
			break
		}
	}
	d.emit(EvAmendApproved, amendConfirmation{ItemID: it.ID, Revision: *revision, Tier: tier})
	return nil
}

func (it *Item) CanDeclineAmend(actor string) bool {
	amend := it.Amend
	return it.AmendPending() && (actor == it.Owner || (amend.Source == proposalHand && actor == amend.Approver)) &&
		(amend.Source == proposalRun || actor != amend.ProposedBy)
}

func (d *decider) declineAmend(it *Item, revision *int64, reason string) error {
	if err := amendRevision(it, revision); err != nil {
		return err
	}
	if !it.CanDeclineAmend(d.actor) || (d.cfg.SignIn && !canSendBackPlan(d.s, d.cfg, it, d.actor)) {
		return fail(CodeForbidden, "only the owner or named approver who did not propose the amend by hand can decline it")
	}
	d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, "amend declined")
	d.emit(EvAmendDeclined, amendConfirmation{ItemID: it.ID, Revision: *revision, Reason: reason})
	return nil
}

func (s *State) applyAmend(e Event) error {
	it, err := s.itemFor(e.Data)
	if err != nil {
		return err
	}
	switch e.Type {
	case EvPlanDecided:
		var payload planDecided
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			return err
		}
		if len(payload.Changes) != 0 {
			it.Decisions = slices.Clone(it.Decisions)
			for _, change := range payload.Changes {
				answer := &it.Decisions[change.Decision-1]
				answer.Answer, answer.AnsweredBy, answer.AnsweredAt = change.Answer, e.Actor, e.At
			}
			it.DecisionRevision = e.Seq
		}
	case EvAmendQueued:
		var payload amendQueued
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			return err
		}
		it.Amend = &PlanAmend{Affected: payload.Affected, Changes: payload.Changes, Phase: "queued"}
		it.HoldsPlan = it.HoldsPlan || payload.KeepSlot
		for _, position := range payload.Affected {
			s.Slices[it.Slices[position-1]].AmendHold = true
		}
	case EvAmendStarted:
		it.HoldsPlan, it.Amend.Phase, it.Amend.Front = true, "running", false
	case EvAmendProposed:
		var payload planProposed
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			return err
		}
		it.Amend.Skill = payload.Skill
		it.Amend.Flag = ""
		it.Amend.Phase, it.Amend.Revision, it.Amend.Patch = "proposed", e.Seq, payload.Slices
		it.Amend.ProposedBy, it.Amend.Source, it.Amend.Approver, it.Amend.RunID = e.Actor, payload.Source, payload.Approver, payload.RunID
	case EvAmendApproved:
		s.applyAmendPatch(it, e)
		it.Amend, it.HoldsPlan = nil, false
	case EvAmendCancelled:
		it.withdrawnDecisions = it.Decisions
		for _, position := range it.Amend.Affected {
			s.Slices[it.Slices[position-1]].AmendHold = false
		}
		it.Amend = nil
	case EvAmendDeclined, EvAmendParked:
		var payload amendConfirmation
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			return err
		}
		amend := it.Amend
		it.Amend = &PlanAmend{Affected: amend.Affected, Changes: amend.Changes, Phase: "queued", Reason: payload.Reason, Front: e.Type == EvAmendParked}
		it.PlanStalledAt = time.Time{}
		if e.Type == EvAmendParked {
			it.HoldsPlan = false
		}
	}
	return nil
}

func (s *State) applyAmendPatch(it *Item, e Event) {
	firstAppend := len(it.Slices) + 1
	for _, spec := range it.Amend.Patch {
		if spec.Replaces == 0 {
			it.Slices = append(it.Slices, fmt.Sprintf("%s.%d", it.ID, len(it.Slices)+1))
		}
	}
	next := firstAppend
	for _, spec := range it.Amend.Patch {
		position := spec.Replaces
		if position == 0 {
			position = next
			next++
		}
		id := it.Slices[position-1]
		slice := s.Slices[id]
		if slice == nil {
			slice = &Slice{ID: id, ItemID: it.ID, Workstream: it.Workstream, Seq: position, Status: SliceQueued, Criteria: slices.Clone(spec.Criteria), planGen: it.planGen, createdSeq: e.Seq}
			s.restoreCriteriaGeneration(it, slice, e)
			s.Slices[id] = slice
		}
		slice.Title, slice.Repo, slice.Notes = spec.Title, spec.Repo, spec.Notes
		if spec.Replaces != 0 && !slices.Equal(slice.Criteria, spec.Criteria) {
			slice.CriteriaMetadata.record(CriteriaChange{Target: Subject{Kind: SubjectSlice, ID: id}, PreviousCriteria: slices.Clone(slice.Criteria), Criteria: slices.Clone(spec.Criteria), PreviousRevision: slice.CriteriaRevision, Revision: slice.CriteriaRevision + 1, Origin: EvAmendApproved, Actor: e.Actor, EventID: e.ID, At: e.At})
		}
		slice.Criteria, slice.Approvers, slice.AfterItems, slice.Release = spec.Criteria, spec.Approvers, spec.AfterItems, spec.Release
		slice.AmendHold, slice.After, slice.WaitsOn = false, nil, nil
		for _, after := range spec.After {
			target := it.Slices[after-1]
			slice.After = append(slice.After, target)
			if sibling := s.Slices[target]; sibling == nil || sibling.Status != SliceMerged || sibling.ReleasePending {
				slice.WaitsOn = append(slice.WaitsOn, target)
			}
		}
	}
}

// CriteriaReplacementWarning makes intentional replacement of owner edits visible
// in both the persisted amend approval ask and interactive confirmations.
func (sl *Slice) CriteriaReplacementWarning(criteria []string) string {
	if sl.CriteriaRevisedBy == "" || slices.Equal(sl.Criteria, criteria) {
		return ""
	}
	return fmt.Sprintf("\nWarning: amend replaces %s criteria revision %d, revised by %q (reason: %q). Current criteria: %q. Proposed criteria: %q.",
		sl.ID, sl.CriteriaRevision, sl.CriteriaRevisedBy, sl.CriteriaRevisedReason, sl.Criteria, criteria)
}
