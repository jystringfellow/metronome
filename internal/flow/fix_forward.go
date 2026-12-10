package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	EvReleaseFixForward = "release_fix_forward"
	proposalFixForward  = "fix_forward"
)

const (
	ReleaseChoiceRunAgain    = "run-again"
	ReleaseChoiceFixForward  = "fix-forward"
	ReleaseChoiceReleaseDone = "release-done"
	ReleaseChoiceDrop        = "drop"
)

var ReleaseChoices = []string{ReleaseChoiceRunAgain, ReleaseChoiceFixForward, ReleaseChoiceReleaseDone, ReleaseChoiceDrop}

var SliceReleaseChoices = []string{ReleaseChoiceRunAgain, ReleaseChoiceReleaseDone, ReleaseChoiceDrop}

const fixForwardTextLimit = 2000

func releaseFailureQuestion(it *Item, reason string) string {
	return fmt.Sprintf("Release of %s failed: %s. Choose how to continue: %s. Answer with --choice CHOICE; the text is recorded in the release history, and a plain answer runs the check again.",
		it.ID, reason, strings.Join(ReleaseChoices, ", "))
}

type releaseFixForward struct {
	ItemID       string    `json:"item_id"`
	By           string    `json:"by"`
	FlagID       string    `json:"flag_id"`
	ReleaseRunID string    `json:"release_run_id,omitempty"`
	SliceID      string    `json:"slice_id,omitempty"`
	Gate         *PlanGate `json:"gate,omitempty"`
	Title        string    `json:"title"`
	Repo         string    `json:"repo"`
	Notes        string    `json:"notes"`
	Criteria     []string  `json:"criteria,omitempty"`
	Reason       string    `json:"reason"`
}

func (e *Engine) FixForward(ctx context.Context, actor, requestID, itemID, reason string) (Result, error) {
	return e.releaseFailureChoice(ctx, actor, requestID, itemID, "", ReleaseChoiceFixForward, reason)
}

func (e *Engine) ResolveReleaseFailure(ctx context.Context, actor, requestID, flagID, choice, text string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot choose how a failed release continues; requires an item owner, recorded distinct approver or operator")
	}
	switch choice {
	case "", ReleaseChoiceRunAgain:
		return e.ResolveFlag(ctx, actor, requestID, flagID, text)
	case ReleaseChoiceFixForward, ReleaseChoiceReleaseDone, ReleaseChoiceDrop:
	default:
		return Result{}, fail(CodeInvalid, "unknown release choice %q; use %s", choice, strings.Join(ReleaseChoices, ", "))
	}
	e.mu.Lock()
	f := e.state.Flags[flagID]
	if f != nil && f.Subject.Kind == SubjectSlice {
		if sl := e.state.Slices[f.Subject.ID]; sl != nil && sl.ReleaseFailure == f.ID {
			itemID, sliceID := sl.ItemID, sl.ID
			e.mu.Unlock()
			if choice == ReleaseChoiceFixForward {
				return Result{}, fail(CodeConflict, "fix-forward does not apply to the failed release of slice %s: its item is still executing, so choose %s", sliceID, strings.Join(SliceReleaseChoices, ", "))
			}
			return e.sliceReleaseFailureChoice(ctx, actor, requestID, itemID, sliceID, flagID, choice, text)
		}
	}
	if f == nil || f.Subject.Kind != SubjectItem {
		e.mu.Unlock()
		return Result{}, fail(CodeConflict, "flag %s is not a failed-release ask", flagID)
	}
	itemID := f.Subject.ID
	e.mu.Unlock()
	return e.releaseFailureChoice(ctx, actor, requestID, itemID, flagID, choice, text)
}

func (e *Engine) releaseFailureChoice(ctx context.Context, actor, requestID, itemID, flagID, choice, text string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot choose how a failed release continues")
	}
	ctx = e.requirePermission(ctx, "release-choice", Subject{Kind: SubjectItem, ID: itemID}, "")
	eventTypes := map[string]string{ReleaseChoiceFixForward: EvReleaseFixForward, ReleaseChoiceReleaseDone: EvReleaseDone, ReleaseChoiceDrop: EvItemDropped}
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			it := s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if canChooseReleaseFailure(s, e.cfg, it, actor) {
				return nil
			}
			return fail(CodeForbidden, "failed-release choices require an item owner with an active workstream role, a distinct recorded approver or an instance operator")
		},
		matchRetry: func(events []Event, actor string) bool {
			for _, event := range events {
				if event.Actor == actor && event.Type == eventTypes[choice] && strings.Contains(string(event.Data), `"`+itemID+`"`) {
					return true
				}
			}
			return false
		},
	}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		it := d.s.Items[itemID]
		f := d.s.Flags[it.ReleaseFailure]
		if it.Status != ItemReleasing || f == nil || f.Closed || (flagID != "" && f.ID != flagID) {
			return fail(CodeConflict, "item %s has no failed release waiting for a decision", itemID)
		}
		if err := checkReleaseChoiceText(choice, text); err != nil {
			return err
		}
		return d.applyReleaseChoice(it, f, choice, text, "", nil)
	})
}

func (e *Engine) sliceReleaseFailureChoice(ctx context.Context, actor, requestID, itemID, sliceID, flagID, choice, text string) (Result, error) {
	ctx = e.requirePermission(ctx, "release-choice", Subject{Kind: SubjectItem, ID: itemID}, "")
	eventTypes := map[string]string{ReleaseChoiceReleaseDone: EvSliceReleaseDone, ReleaseChoiceDrop: EvItemDropped}
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			if canChooseReleaseFailure(s, e.cfg, s.Items[itemID], actor) {
				return nil
			}
			return fail(CodeForbidden, "failed-release choices require an item owner with an active workstream role, a distinct recorded approver or an instance operator")
		},
		matchRetry: func(events []Event, actor string) bool {
			for _, event := range events {
				if event.Actor == actor && event.Type == eventTypes[choice] && strings.Contains(string(event.Data), `"`+itemID+`"`) {
					return true
				}
			}
			return false
		},
	}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		it, sl := d.s.Items[itemID], d.s.Slices[sliceID]
		f := d.s.Flags[sl.ReleaseFailure]
		if f == nil || f.Closed || f.ID != flagID || !sl.ReleasePending {
			return fail(CodeConflict, "slice %s has no failed release waiting for a decision", sliceID)
		}
		if err := checkReleaseChoiceText(choice, text); err != nil {
			return err
		}
		if choice == ReleaseChoiceDrop {
			for _, sib := range d.s.itemSlices(it.ID) {
				if autoMergeInFlight(sib) {
					return fail(CodeConflict, "slice %s has auto-merge attempt %s in flight; wait for its result or recovery before dropping the item", sib.ID, sib.AutoMergeHold.AttemptID)
				}
			}
		}
		d.markClosed(f.ID)
		d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: releaseChoiceAnswer(choice, text), Resolution: flagAnswered})
		if choice == ReleaseChoiceReleaseDone {
			d.emit(EvSliceReleaseDone, sliceReleaseDone{ItemID: it.ID, SliceID: sl.ID, By: d.actor, FlagID: f.ID})
			d.finishSliceRelease(it, sl)
			return nil
		}
		var dropping []string
		for _, sib := range d.s.itemSlices(it.ID) {
			if sib.Status == SliceDropped {
				dropping = append(dropping, sib.ID)
			}
			if sib.Status == SliceMerged || sib.Status == SliceDropped {
				continue
			}
			d.cancelAutoMergeHold(sib, "item dropped")
			if sib.RunID != "" {
				if run := d.s.Runs[sib.RunID]; run != nil && !run.Closed {
					d.emit(EvRunClosed, runClosed{RunID: sib.RunID, Reason: CloseSliceDropped})
				}
			}
			d.closeTriageAsk(sib, "item dropped")
			d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sib.ID}, "", "item dropped")
			d.emit(EvSliceDropped, sliceDropped{SliceID: sib.ID, Reason: "item dropped after a failed slice release", RetainedPR: sib.PR})
			dropping = append(dropping, sib.ID)
		}
		d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "item dropped")
		d.emit(EvItemDropped, itemDone{ItemID: it.ID, DroppedSlices: dropping})
		if it.HoldsRelease {
			d.fillReleaseSlot(it.Workstream)
		}
		return nil
	})
}

func checkReleaseChoiceText(choice, text string) error {
	if !validNoteText(text) || utf8.RuneCountInString(text) > fixForwardTextLimit || HoldsRunToken(text) {
		return fail(CodeInvalid, "the text must be valid, at most %d characters and free of run credentials", fixForwardTextLimit)
	}
	if choice == ReleaseChoiceFixForward && strings.TrimSpace(text) == "" {
		return fail(CodeInvalid, "fix forward needs a reason")
	}
	return nil
}

func releaseChoiceAnswer(choice, text string) string { return choice + ": " + text }

func (d *decider) applyReleaseChoice(it *Item, f *Flag, choice, text, owner string, audit *SlackDecisionAudit) error {
	d.markClosed(f.ID)
	d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Owner: owner, Answer: releaseChoiceAnswer(choice, text), Resolution: flagAnswered, SlackDecisionAudit: audit})
	switch choice {
	case ReleaseChoiceFixForward:
		return d.fixForward(it, f, text)
	case ReleaseChoiceReleaseDone:
		d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "release finished by hand")
		d.finishRelease(it, "", "", nil)
	default:
		d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "item dropped")
		d.emit(EvItemDropped, itemDone{ItemID: it.ID, DroppedSlices: d.s.droppedSlices(it, "")})
		d.fillReleaseSlot(it.Workstream)
	}
	return nil
}

func (d *decider) fixForward(it *Item, failure *Flag, text string) error {
	if it.Amend != nil {
		return fail(CodeConflict, "item %s has an amend in progress; finish or decline it before fixing forward", it.ID)
	}
	for _, id := range it.Slices {
		if sl := d.s.Slices[id]; sl.AutoMergeHold != nil || sl.Status == SliceRunning {
			return fail(CodeConflict, "slice %s of item %s has an auto-merge hold or a running attempt; wait for it to end before fixing forward", id, it.ID)
		}
	}
	for _, flag := range d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}) {
		if flag.ID != failure.ID {
			return fail(CodeConflict, "item %s waits on ask %s; resolve it before fixing forward", it.ID, flag.ID)
		}
	}
	repo := ""
	for _, id := range it.Slices {
		if sl := d.s.Slices[id]; sl.Status == SliceMerged {
			repo = sl.Repo
		}
	}
	if repo == "" {
		return fail(CodeConflict, "item %s has no merged slice to take a repository from", it.ID)
	}
	var failed ReleaseReport
	runID := it.LastReleaseRun
	if it.LastRelease != nil {
		failed = it.LastRelease.ReleaseReport
	}
	reason := failed.Reason
	title := "Fix forward: " + reason
	if utf8.RuneCountInString(title) > 100 {
		title = string([]rune(title)[:97]) + "..."
	}
	var notes strings.Builder
	fmt.Fprintf(&notes, "Fix forward from the failed release of %s (release run %s).\n", it.Title, runID)
	fmt.Fprintf(&notes, "Failure reason: %s\n", reason)
	if failed.Evidence != "" {
		fmt.Fprintf(&notes, "Runner evidence: %s\n", failed.Evidence)
	}
	fmt.Fprintf(&notes, "Owner's text (%s): %s\n", d.actor, text)
	notes.WriteString("Every earlier slice of this item has merged. Fix the failure on top of them; the item returns to Release when this slice merges.")
	spec := SliceSpec{Title: title, Repo: repo, Notes: notes.String(), Criteria: []string{"The failure recorded in the slice notes no longer occurs."}}
	event := releaseFixForward{
		ItemID: it.ID, By: d.actor, FlagID: failure.ID, ReleaseRunID: runID,
		Title: spec.Title, Repo: spec.Repo, Notes: spec.Notes, Criteria: spec.Criteria, Reason: text,
	}
	gate := d.s.Workstreams[it.Workstream].PlanGateSetting()
	if !gate.needsHuman(it.ConfirmedTier) {
		event.Gate, event.SliceID = &gate, fmt.Sprintf("%s.%d", it.ID, len(it.Slices)+1)
	}
	d.emit(EvReleaseFixForward, event)
	if event.Gate == nil {
		actor := d.actor
		d.actor = SystemActor
		d.emit(EvAmendQueued, amendQueued{ItemID: it.ID})
		d.emit(EvAmendProposed, planProposed{ItemID: it.ID, Slices: []SliceSpec{spec}, Approver: it.Owner, Source: proposalFixForward})
		d.raiseFlag(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, it.Owner, fmt.Sprintf(
			"Approve the fix-forward slice for %s? The workstream's plan gate (%s) needs a person to approve it at tier %d before it runs. Use the amend revision from the board or my_inbox to approve or decline: metronome plan approve %s --revision N.",
			it.Title, gate, it.ConfirmedTier, it.ID))
		d.actor = actor
	}
	d.fillReleaseSlot(it.Workstream)
	return nil
}

func (s *State) applyReleaseFixForward(e Event) error {
	var p releaseFixForward
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return err
	}
	it := s.Items[p.ItemID]
	if it == nil {
		return errUnknown("item", p.ItemID)
	}
	if p.Gate != nil {
		it.Slices = append(it.Slices, p.SliceID)
		sl := &Slice{ID: p.SliceID, ItemID: it.ID, Workstream: it.Workstream, Seq: len(it.Slices), Status: SliceQueued, Title: p.Title, Repo: p.Repo, Notes: p.Notes, Criteria: p.Criteria, planGen: it.planGen, createdSeq: e.Seq}
		s.restoreCriteriaGeneration(it, sl, e)
		s.Slices[sl.ID] = sl
	}
	it.Status, it.HoldsRelease, it.SliceReleaseSlot = ItemExecuting, false, false
	it.ReleaseSignoff, it.ReleaseFailure, it.ReleaseVerified = "", "", false
	it.FixForwards++
	return nil
}
