package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const EvReleaseFixForward = "release_fix_forward"

// The four choices on a failed-release decide ask. An empty choice means run-again, which is what any answer to
// the ask meant before the choices existed.
const (
	ReleaseChoiceRunAgain    = "run-again"
	ReleaseChoiceFixForward  = "fix-forward"
	ReleaseChoiceReleaseDone = "release-done"
	ReleaseChoiceDrop        = "drop"
)

// ReleaseChoices lists the choices in the order the ask offers them.
var ReleaseChoices = []string{ReleaseChoiceRunAgain, ReleaseChoiceFixForward, ReleaseChoiceReleaseDone, ReleaseChoiceDrop}

const fixForwardTextLimit = 2000

// releaseFailureQuestion is the question of a failed-release decide ask. It names the choices so every surface that
// shows the ask text offers them.
func releaseFailureQuestion(it *Item, reason string) string {
	return fmt.Sprintf("Release of %s failed: %s. Choose how to continue: %s. Answer with --choice CHOICE; the text is recorded in the release history, and a plain answer runs the check again.",
		it.ID, reason, strings.Join(ReleaseChoices, ", "))
}

type releaseFixForward struct {
	ItemID       string   `json:"item_id"`
	By           string   `json:"by"`
	FlagID       string   `json:"flag_id"`
	ReleaseRunID string   `json:"release_run_id,omitempty"`
	SliceID      string   `json:"slice_id"`
	Title        string   `json:"title"`
	Repo         string   `json:"repo"`
	Notes        string   `json:"notes"`
	Criteria     []string `json:"criteria,omitempty"`
	Reason       string   `json:"reason"`
}

// FixForward adds a follow-up slice to an item whose release failed. It is the fix-forward choice on the
// failed-release ask, addressed by item.
func (e *Engine) FixForward(ctx context.Context, actor, requestID, itemID, reason string) (Result, error) {
	return e.releaseFailureChoice(ctx, actor, requestID, itemID, "", ReleaseChoiceFixForward, reason)
}

// ResolveReleaseFailure answers a failed-release decide ask with one of ReleaseChoices. An empty choice or
// run-again resolves the ask exactly like ResolveFlag.
func (e *Engine) ResolveReleaseFailure(ctx context.Context, actor, requestID, flagID, choice, text string) (Result, error) {
	switch choice {
	case "", ReleaseChoiceRunAgain:
		return e.ResolveFlag(ctx, actor, requestID, flagID, text)
	case ReleaseChoiceFixForward, ReleaseChoiceReleaseDone, ReleaseChoiceDrop:
	default:
		return Result{}, fail(CodeInvalid, "unknown release choice %q; use %s", choice, strings.Join(ReleaseChoices, ", "))
	}
	e.mu.Lock()
	f := e.state.Flags[flagID]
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
	eventTypes := map[string]string{ReleaseChoiceFixForward: EvReleaseFixForward, ReleaseChoiceReleaseDone: EvReleaseDone, ReleaseChoiceDrop: EvItemDropped}
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			it := s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if e.cfg.isOperator(actor) || (actor != "" && (actor == it.Owner || actor == it.Approver)) {
				return nil
			}
			if f := s.Flags[it.ReleaseFailure]; f != nil && actor != "" && actor == f.Owner {
				return nil
			}
			return fail(CodeForbidden, "only the item owner, named approver or an instance operator can choose %s for the failed release of %s", choice, itemID)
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

// checkReleaseChoiceText validates the text that goes with a fix-forward, release-done or drop choice.
func checkReleaseChoiceText(choice, text string) error {
	if !validNoteText(text) || utf8.RuneCountInString(text) > fixForwardTextLimit || HoldsRunToken(text) {
		return fail(CodeInvalid, "the text must be valid, at most %d characters and free of run credentials", fixForwardTextLimit)
	}
	if choice == ReleaseChoiceFixForward && strings.TrimSpace(text) == "" {
		return fail(CodeInvalid, "fix forward needs a reason")
	}
	return nil
}

// releaseChoiceAnswer is the answer stored on the failed-release ask for a choice other than run-again.
func releaseChoiceAnswer(choice, text string) string { return choice + ": " + text }

// applyReleaseChoice answers the failed-release ask f of item it with fix-forward, release-done or drop and carries
// the choice out. owner and audit are recorded on the answer; the board and API paths pass neither.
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

// fixForward appends one follow-up slice and moves the item back to Executing. The item gives up its Release slot
// at once (so another item can release while the fix is written) and takes one again the usual way, when the new
// slice is approved. The failed ask must already be the only open ask on the item.
func (d *decider) fixForward(it *Item, failure *Flag, text string) error {
	if it.Amend != nil {
		return fail(CodeConflict, "item %s has an amend in progress; finish or decline it before fixing forward", it.ID)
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
	d.emit(EvReleaseFixForward, releaseFixForward{
		ItemID: it.ID, By: d.actor, FlagID: failure.ID, ReleaseRunID: runID,
		SliceID: fmt.Sprintf("%s.%d", it.ID, len(it.Slices)+1), Title: title, Repo: repo, Notes: notes.String(),
		Criteria: []string{"The failure recorded in the slice notes no longer occurs."}, Reason: text,
	})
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
	it.Slices = append(it.Slices, p.SliceID)
	sl := &Slice{ID: p.SliceID, ItemID: it.ID, Workstream: it.Workstream, Seq: len(it.Slices), Status: SliceQueued, Title: p.Title, Repo: p.Repo, Notes: p.Notes, Criteria: p.Criteria, planGen: it.planGen, createdSeq: e.Seq}
	s.restoreCriteriaGeneration(it, sl, e)
	s.Slices[sl.ID] = sl
	it.Status, it.HoldsRelease = ItemExecuting, false
	it.ReleaseSignoff, it.ReleaseFailure, it.ReleaseVerified = "", "", false
	it.FixForwards++
	return nil
}
