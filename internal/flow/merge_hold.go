package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const (
	EvMergeHoldSet    = "merge_hold_set"
	EvMergeHoldLifted = "merge_hold_lifted"
	MergeHoldBypassed = "merge hold bypassed at this head"
)

type MergeHold struct {
	Repo         string    `json:"repo"`
	PRNumber     int       `json:"pr_number"`
	HeadSHA      string    `json:"head_sha"`
	WaitsOnPR    int       `json:"waits_on_pr"`
	WaitsOnSlice string    `json:"waits_on_slice"`
	Reason       string    `json:"reason"`
	HeldAt       time.Time `json:"held_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (hold MergeHold) Status() string {
	return fmt.Sprintf("merge held: waits on #%d", hold.WaitsOnPR)
}

type mergeHoldSet struct {
	SliceID string    `json:"slice_id"`
	Hold    MergeHold `json:"hold"`
}

type mergeHoldLifted struct {
	SliceID      string     `json:"slice_id"`
	BypassHead   string     `json:"bypass_head,omitempty"`
	KeepLifetime bool       `json:"keep_lifetime,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Reason       string     `json:"reason"`
}

func (e *Engine) SetMergeHold(ctx context.Context, actor, requestID, sliceID string, hold MergeHold) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		hold.Repo = d.s.CanonicalRepo(hold.Repo)

		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		settings := d.s.Workstreams[sl.Workstream].MergeSettings()
		if hold.HeadSHA == "" || sl.PR.HeadSHA != hold.HeadSHA || sl.PR.Repo != hold.Repo || sl.PR.Number != hold.PRNumber ||
			!settings.LandOlderFirst || sl.Status == SliceMerged || d.s.Items[sl.ItemID].Status == ItemDropped ||
			(sl.Status == SliceQueued && sl.Front && !sl.Rework) {
			return fail(CodeConflict, "merge hold does not match the current PR or settings")
		}
		if sl.MergeHoldBypassHead == hold.HeadSHA {
			d.note(MergeHoldBypassed)
			return nil
		}
		blocker := d.s.Slices[hold.WaitsOnSlice]
		if blocker == nil || blocker.ID == sl.ID || blocker.Workstream != sl.Workstream || blocker.PR == nil ||
			blocker.PR.Repo != hold.Repo || blocker.PR.Number == hold.PRNumber || blocker.PR.Number != hold.WaitsOnPR ||
			blocker.Status == SliceMerged || blocker.Status == SliceDropped || d.s.Items[blocker.ItemID].Status == ItemDone || d.s.Items[blocker.ItemID].Status == ItemDropped ||
			!OlderPR(blocker, sl) {
			return fail(CodeConflict, "merge hold blocker is not an older PR in this workstream and repo")
		}
		prior := sl.MergeHold
		if prior == nil {
			prior = sl.mergeHoldHandoff
		}
		hold.HeldAt = d.now
		if prior != nil {
			hold.HeldAt = prior.HeldAt
		}
		hold.ExpiresAt = hold.HeldAt.Add(settings.HoldTimeoutDuration())
		if prior != nil && prior.ExpiresAt.Before(hold.ExpiresAt) {
			hold.ExpiresAt = prior.ExpiresAt
		}
		if !d.now.Before(hold.ExpiresAt) {
			d.liftMergeHold(sl, true, "merge hold timed out")
			d.note(MergeHoldBypassed)
			return nil
		}
		if prior := sl.MergeHold; prior == nil || *prior != hold {
			d.emit(EvMergeHoldSet, mergeHoldSet{SliceID: sliceID, Hold: hold})
		}
		d.cancelAutoMergeHold(sl, hold.Status())
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sliceID}, AskMerge, hold.Status())
		return nil
	})
}

func OlderPR(left, right *Slice) bool {
	if order := comparePRAge(left.PR, right.PR); order != 0 {
		return order < 0
	}
	if left.PR.Number != right.PR.Number {
		return left.PR.Number < right.PR.Number
	}
	return left.ID < right.ID
}

func (sl *Slice) mergeHoldPending() bool {
	return sl.mergeHoldHandoff != nil && sl.PR != nil && sl.MergeHoldBypassHead != sl.PR.HeadSHA
}

func (e *Engine) LiftMergeHold(ctx context.Context, actor, requestID, sliceID, repo string, number int, head string, version int, reason string) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl := d.s.Slices[sliceID]
		if sl == nil {
			return errUnknown("slice", sliceID)
		}
		if sl.PR == nil || sl.PR.Repo != repo || sl.PR.Number != number || sl.PR.HeadSHA != head {
			return fail(CodeConflict, "merge hold lift does not match the current PR")
		}
		if sl.MergeHold != nil || sl.mergeHoldPending() {
			if sl.Version != version {
				return fail(CodeConflict, "merge hold observation is superseded")
			}
			d.liftMergeHold(sl, false, reason)
		}
		return nil
	})
}

func (e *Engine) ReleaseMergeHold(ctx context.Context, actor, requestID, sliceID string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run tokens cannot release merge holds")
	}
	const reason = "operator released merge hold"
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			sl := s.Slices[sliceID]
			if sl == nil {
				return errUnknown("slice", sliceID)
			}
			if !e.canManage(s.Workstreams[sl.Workstream], actor) {
				return fail(CodeForbidden, "only a workstream owner or operator can release merge holds")
			}
			return nil
		},
		matchRetry: func(events []Event, actor string) bool {
			if len(events) != 1 || events[0].Type != EvMergeHoldLifted || events[0].Actor != actor {
				return false
			}
			var fact mergeHoldLifted
			return json.Unmarshal(events[0].Data, &fact) == nil && fact.SliceID == sliceID && fact.Reason == reason
		},
	}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		if sl := d.s.Slices[sliceID]; sl.MergeHold != nil {
			d.liftMergeHold(sl, true, reason)
		}
		return nil
	})
}

func (d *decider) liftMergeHold(sl *Slice, bypass bool, reason string) {
	fact := mergeHoldLifted{SliceID: sl.ID, Reason: reason}
	if bypass {
		fact.BypassHead = sl.PR.HeadSHA
		fact.KeepLifetime = true
		prior := sl.MergeHold
		if prior == nil {
			prior = sl.mergeHoldHandoff
		}
		if prior != nil {
			cap := prior.HeldAt.Add(d.s.Workstreams[sl.Workstream].MergeSettings().HoldTimeoutDuration())
			if cap.Before(prior.ExpiresAt) {
				fact.ExpiresAt = &cap
			}
		}
	}
	d.emit(EvMergeHoldLifted, fact)
}

func (d *decider) liftWorkstreamMergeHolds(workstream string) {
	for _, sl := range sortedSlices(d.s) {
		if sl.Workstream == workstream && (sl.MergeHold != nil || sl.mergeHoldHandoff != nil) {
			d.liftMergeHold(sl, false, "older-first merge setting disabled")
		}
	}
}
