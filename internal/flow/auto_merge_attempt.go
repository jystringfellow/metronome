package flow

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

const (
	EvAutoMergeAttempted = "auto_merge_attempted"
	EvAutoMergeSucceeded = "auto_merge_succeeded"
	EvAutoMergeFailed    = "auto_merge_failed"
	EvAutoMergeUnknown   = "auto_merge_unknown"
)

// AutoMergeRecoveryDelay bounds orphaned attempt recovery using the tracker clock.
const AutoMergeRecoveryDelay = 5 * time.Minute

// AutoMergeRecord is immutable decision-time provenance, independent of current settings.
type AutoMergeRecord struct {
	ApprovedBy   string             `json:"approved_by"`
	ApprovedKind string             `json:"approved_kind"`
	Tier         int                `json:"tier"`
	Policy       MergeSettings      `json:"policy"`
	Approvals    []ApprovalEvidence `json:"approvals"`
}
type AutoMergeAttempt struct {
	AutoMergeStart
	StartedAt time.Time       `json:"started_at"`
	Record    AutoMergeRecord `json:"record"`
	Outcome   string          `json:"outcome,omitempty"`
}
type AutoMergeStart struct {
	SliceID    string `json:"slice_id"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	HoldID     string `json:"hold_id"`
	Generation int    `json:"generation"`
	HeadSHA    string `json:"head_sha"`
	AttemptID  string `json:"attempt_id"`
	Method     string `json:"method"`
}
type AutoMergeResult struct {
	AutoMergeStart
	Outcome string `json:"outcome"`
	Recover bool   `json:"recover,omitempty"`
	MergeDetails
}

func autoMergeInFlight(sl *Slice) bool {
	return sl.AutoMergeHold != nil && sl.AutoMergeHold.AttemptID != ""
}

func (e *Engine) StartAutoMerge(ctx context.Context, actor, requestID string, req AutoMergeStart) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run tokens cannot start auto-merge")
	}
	var fence string
	var evidence []ApprovalEvidence
	var verifyErr error
	if !e.Seen(requestID) {
		fence, evidence, verifyErr = e.liveApprovals(ctx, req.SliceID, "")
	}
	check := commandCheck{precheck: func(*State, string) error { return nil }, matchRetry: func(events []Event, who string) bool {
		return matchesCommandEvent(events, who, []string{EvAutoMergeAttempted}, func(a AutoMergeAttempt) bool { return a.AutoMergeStart == req })
	}}
	return e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		hold := sl.AutoMergeHold
		ask := d.s.lastAsk(sl.ID, AskAutoMergeHold)
		holdMatches := hold != nil && hold.AttemptID == "" && req.Repo == hold.Repo &&
			req.Number == hold.Number && req.HeadSHA == hold.HeadSHA && req.Generation == hold.Generation &&
			hold.Generation == sl.AutoMergeHoldGen
		askMatches := ask != nil && !ask.Closed && ask.ID == req.HoldID
		evidenceMatches := verifyErr == nil && fence != "" && fence == string(approvalSnapshotJSON(d.s, sl.ID))
		if !holdMatches || !askMatches || req.AttemptID == "" ||
			!slices.Contains([]string{"merge", "squash", "rebase"}, req.Method) ||
			d.now.Before(hold.ExpiresAt) || !evidenceMatches || !d.autoMergeEligible(sl, d.s.Items[sl.ItemID], evidence) {
			return fail(CodeConflict, "auto-merge hold or live eligibility changed")
		}
		record := AutoMergeRecord{ApprovedBy: sl.PR.ApprovedBy, ApprovedKind: sl.PR.ApprovedKind, Tier: d.s.Items[sl.ItemID].ConfirmedTier, Policy: d.s.Workstreams[sl.Workstream].MergeSettings(), Approvals: evidence}
		d.emit(EvAutoMergeAttempted, AutoMergeAttempt{AutoMergeStart: req, StartedAt: d.now, Record: record})
		return nil
	})
}

func (d *decider) finishAutoMergeHold(sl *Slice, reason string) {
	if sl.AutoMergeHold == nil {
		return
	}
	d.emit(EvAutoMergeHoldCancelled, autoMergeEvent{SliceID: sl.ID, HeadSHA: sl.AutoMergeHold.HeadSHA, Reason: reason})
	d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskAutoMergeHold, reason)
}
func (e *Engine) RecordAutoMergeResult(ctx context.Context, actor, requestID string, req AutoMergeResult) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run tokens cannot record auto-merge results")
	}
	return e.executeChecked(ctx, actor, requestID, commandCheck{precheck: func(*State, string) error { return nil }, matchRetry: func(events []Event, who string) bool {
		return matchesCommandEvent(events, who, []string{EvAutoMergeSucceeded, EvAutoMergeFailed, EvAutoMergeUnknown}, func(p AutoMergeResult) bool {
			return p.AutoMergeStart == req.AutoMergeStart && p.Recover == req.Recover && p.Outcome == req.Outcome && p.MergeCommit == req.MergeCommit && p.MergedAt.Equal(req.MergedAt)
		})
	}}, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		a := sl.LastAutoMergeAttempt
		if a == nil || a.AutoMergeStart != req.AutoMergeStart || a.Outcome != "" || sl.PR == nil || sl.PR.HeadSHA != a.HeadSHA || sl.PR.Repo != a.Repo || sl.PR.Number != a.Number {
			return fail(CodeConflict, "auto-merge attempt superseded")
		}
		if req.Recover && (req.Outcome != "unknown" || a.StartedAt.IsZero() || d.now.Before(a.StartedAt.Add(AutoMergeRecoveryDelay))) {
			return fail(CodeConflict, "auto-merge recovery is not due")
		}
		if !slices.Contains([]string{"succeeded", "failed", "unknown"}, req.Outcome) {
			return fail(CodeInvalid, "invalid auto-merge outcome")
		}
		if req.MergeCommit != "" && !mergeCommitSHA.MatchString(req.MergeCommit) {
			return fail(CodeInvalid, "invalid merge commit")
		}
		kind := EvAutoMergeFailed
		if req.Outcome == "succeeded" {
			kind = EvAutoMergeSucceeded
		}
		if req.Outcome == "unknown" {
			kind = EvAutoMergeUnknown
		}
		req.AutoMerge = &a.Record
		d.emit(kind, req)
		if req.Outcome == "succeeded" {
			// GitHub has already merged: later policy or status changes cannot erase provenance.
			return d.recordPRMerged(sl.ID, a.Record.ApprovedBy, MergedPR{Repo: a.Repo, Number: a.Number, HeadSHA: a.HeadSHA}, MergeDetails{MergeCommit: req.MergeCommit, MergedAt: req.MergedAt, AutoMerge: &a.Record}, true)
		}
		d.finishAutoMergeHold(sl, "auto-merge "+req.Outcome+"; merge manually")
		settings := d.s.Workstreams[sl.Workstream].MergeSettings()
		if sl.Status == SliceApproved && sl.PR.ApprovedKind == "delegate" && (!settings.ApproverMatches(sl.PR.ApprovedBy) || !settings.AutoTierAllowed(d.s.Items[sl.ItemID].ConfirmedTier)) {
			d.withdrawApproval(sl, sl.PR.HeadSHA)
			return nil
		}
		if d.mergeReadinessBlocker(sl, d.s.Items[sl.ItemID], a.HeadSHA) == "" {
			d.raiseFlag(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, d.mergeAskOwner(sl), "Automatic merge "+req.Outcome+"; inspect GitHub and merge manually. No automatic retry.")
		}
		return nil
	})
}
func (s *State) applyAutoMergeAttempt(e Event) error {
	if e.Type == EvAutoMergeAttempted {
		var a AutoMergeAttempt
		if err := json.Unmarshal(e.Data, &a); err != nil {
			return err
		}
		sl := s.Slices[a.SliceID]
		if sl == nil || sl.AutoMergeHold == nil {
			return errUnknown("auto-merge hold", a.SliceID)
		}
		sl.AutoMergeHold.AttemptID = a.AttemptID
		sl.AutoMergeManualHead = a.HeadSHA
		sl.LastAutoMergeAttempt = &a
	} else {
		var r AutoMergeResult
		if err := json.Unmarshal(e.Data, &r); err != nil {
			return err
		}
		sl := s.Slices[r.SliceID]
		if sl == nil || sl.LastAutoMergeAttempt == nil {
			return errUnknown("auto-merge attempt", r.SliceID)
		}
		sl.LastAutoMergeAttempt.Outcome = r.Outcome
	}
	return nil
}
