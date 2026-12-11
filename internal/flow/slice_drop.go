package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

type SliceDropPreconditions struct {
	ExpectedStatus *SliceStatus `json:"expected_status,omitempty"`
	ExpectedRun    *string      `json:"expected_run,omitempty"`
}

type sliceDropped struct {
	SliceID         string `json:"slice_id"`
	Reason          string `json:"reason,omitempty"`
	RetainedPR      *PR    `json:"retained_pr,omitempty"`
	SubmittedBranch string `json:"submitted_branch,omitempty"`
	SliceDropPreconditions
}

type itemDone struct {
	ItemID        string   `json:"item_id"`
	DroppedSlices []string `json:"dropped_slices,omitempty"`
}

func (s *State) droppedSlices(it *Item, dropping string) []string {
	var ids []string
	for _, sl := range s.itemSlices(it.ID) {
		if sl.Status == SliceDropped || sl.ID == dropping {
			ids = append(ids, sl.ID)
		}
	}
	return ids
}

func (e *Engine) DropSlice(ctx context.Context, actor, requestID, sliceID, reason string) (Result, error) {
	return e.DropSliceExpected(ctx, actor, requestID, sliceID, reason, SliceDropPreconditions{})
}

func (e *Engine) DropSliceExpected(ctx context.Context, actor, requestID, sliceID, reason string, pre SliceDropPreconditions) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run tokens cannot drop slices")
	}
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			if HoldsRunToken(actor) {
				return fail(CodeForbidden, "run tokens cannot drop slices")
			}
			if actor == "" || !ValidIdentity(actor) || strings.ContainsAny(actor, "\u2028\u2029") {
				return fail(CodeInvalid, "invalid drop actor")
			}
			sl := s.Slices[sliceID]
			if sl == nil {
				return errUnknown("slice", sliceID)
			}
			if !canActAsItemOwner(s, e.cfg, s.Items[sl.ItemID], actor) && !e.canManage(s.Workstreams[sl.Workstream], actor) {
				return fail(CodeForbidden, "only an item owner, workstream owner or operator can drop a slice")
			}
			if len(reason) > 500 || !utf8.ValidString(reason) || HoldsRunToken(reason) || strings.ContainsFunc(reason, func(char rune) bool { return unicode.IsControl(char) || char == '\u2028' || char == '\u2029' }) {
				return fail(CodeInvalid, "invalid drop reason")
			}
			return nil
		},
		matchRetry: func(events []Event, actor string) bool {
			return matchesCommandEvent(events, actor, []string{EvSliceDropped}, func(p sliceDropped) bool {
				return p.SliceID == sliceID && p.Reason == reason && equalOptional(pre.ExpectedStatus, p.ExpectedStatus) && equalOptional(pre.ExpectedRun, p.ExpectedRun)
			})
		},
	}
	result, err := e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		sl := d.s.Slices[sliceID]
		if sl.Status == SliceMerged || sl.Status == SliceDropped || sl.AmendHold {
			return fail(CodeConflict, "slice %s is terminal or held for amendment", sliceID)
		}
		if pre.ExpectedStatus != nil && *pre.ExpectedStatus != sl.Status || pre.ExpectedRun != nil && *pre.ExpectedRun != sl.RunID {
			return fail(CodeConflict, "slice %s changed", sliceID)
		}
		it := d.s.Items[sl.ItemID]
		for _, sibling := range d.s.itemSlices(it.ID) {
			if autoMergeInFlight(sibling) {
				return fail(CodeConflict, "slice %s has auto-merge attempt %s in flight; wait for its result or recovery before dropping a slice", sibling.ID, sibling.AutoMergeHold.AttemptID)
			}
		}
		for _, id := range it.Slices {
			d.cancelAutoMergeHold(d.s.Slices[id], "slice dropped")
		}
		if sl.RunID != "" {
			d.emit(EvRunClosed, runClosed{RunID: sl.RunID, Reason: CloseSliceDropped})
		}
		d.closeTriageAsk(sl, "slice dropped")
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sliceID}, "", "slice dropped")
		for _, waiting := range sortedSlices(d.s) {
			hold := waiting.MergeHold
			if hold == nil {
				hold = waiting.mergeHoldHandoff
			}
			if hold != nil && (waiting.ID == sliceID || hold.WaitsOnSlice == sliceID) {
				d.liftMergeHold(waiting, false, "slice dropped")
			}
		}
		payload := sliceDropped{SliceID: sliceID, Reason: reason, RetainedPR: sl.PR, SliceDropPreconditions: pre}
		if sl.Status == SliceSubmitted && sl.PR == nil {
			payload.SubmittedBranch = sl.Branch
		}
		d.emit(EvSliceDropped, payload)
		dropped := d.s.droppedSlices(it, sliceID)
		if len(dropped) == len(it.Slices) {
			for _, run := range []string{it.PlanRunID, it.ReleaseRunID} {
				if run != "" {
					d.emit(EvRunClosed, runClosed{RunID: run, Reason: CloseSuperseded})
				}
			}
			d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "item dropped")
			d.emit(EvItemDropped, itemDone{ItemID: it.ID, DroppedSlices: dropped})
			if it.HoldsRelease {
				d.fillReleaseSlot(it.Workstream)
			}
			return nil
		}
		allApproved, allMerged := true, true
		for _, sib := range d.s.itemSlices(it.ID) {
			if sib.ID == sliceID || sib.Status == SliceDropped {
				continue
			}
			if sib.Status != SliceMerged {
				allMerged = false
				if sib.Status != SliceApproved {
					allApproved = false
				}
			}
		}
		if it.Status == ItemExecuting {
			if d.releaseRequired(it) && allApproved {
				if it.HoldsRelease || d.s.StageUsage(it.Workstream).Release < d.s.Workstreams[it.Workstream].Limits().Release {
					d.emit(EvReleaseSlotTaken, itemRef{ItemID: it.ID})
				} else {
					d.emit(EvItemAwaitsRelease, itemRef{ItemID: it.ID})
				}
			} else if !d.releaseRequired(it) && allMerged && len(d.s.pendingSliceReleases(it)) == 0 {
				d.emit(EvItemDone, itemDone{ItemID: it.ID, DroppedSlices: dropped})
				if it.HoldsRelease {
					d.fillReleaseSlot(it.Workstream)
				}
			} else if d.releaseSlotIdle(it, sliceID) {
				d.freeReleaseSlot(it)
			}
		}
		return nil
	})
	if err == nil {
		for _, event := range result.Events {
			if event.Type != EvSliceDropped {
				continue
			}
			var dropped sliceDropped
			if json.Unmarshal(event.Data, &dropped) == nil {
				if note := RetainedPRWarning(dropped.SliceID, dropped.RetainedPR); note != "" {
					result.Notes = append(result.Notes, note)
				} else if dropped.SubmittedBranch != "" {
					result.Notes = append(result.Notes, SubmittedWithoutPRWarning(dropped.SliceID, dropped.SubmittedBranch))
				}
			}
		}
	}
	return result, err
}

func RetainedPRWarning(sliceID string, pr *PR) string {
	if pr == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s#%d remains recorded as open on GitHub; close it or it can still be merged. Live GitHub state is not checked by this operation.", sliceID, pr.Repo, pr.Number)
}

func SubmittedWithoutPRWarning(sliceID, branch string) string {
	if branch == "" {
		return ""
	}
	return fmt.Sprintf("%s: submitted branch %s has no recorded PR; any PR opened from it is not tracked. Inspect GitHub and close it if it should not ship.", sliceID, branch)
}
