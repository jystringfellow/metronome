package flow

import (
	"context"
	"time"
)

const (
	EvWorkstreamMergeSet            = "workstream_merge_set"
	EvBranchUpdateRequested         = "branch_update_requested"
	EvChecksRerunRequested          = "checks_rerun_requested"
	EvPRReworkRequested             = "pr_rework_requested"
	ResumeConflictsWithBase         = "conflicts_with_base"
	ResumeBehindBase                = "behind_base"
	ResumeBranchUpdateFailed        = "branch_update_failed"
	ResumeChecksFailedAfterApproval = "checks_failed_after_approval"
)

type MergeSettings struct {
	OnConflict         string `json:"on_conflict"`
	OnBehind           string `json:"on_behind"`
	OnRedAfterApproval string `json:"on_red_after_approval"`
}

func DefaultMergeSettings() MergeSettings {
	return MergeSettings{"rework", "update", "rerun_then_rework"}
}

func (ws Workstream) MergeSettings() MergeSettings {
	if ws.Merge == nil {
		return DefaultMergeSettings()
	}
	return *ws.Merge
}

type PartialMergeSettings struct {
	OnConflict         *string `json:"on_conflict,omitempty"`
	OnBehind           *string `json:"on_behind,omitempty"`
	OnRedAfterApproval *string `json:"on_red_after_approval,omitempty"`
}

func (p PartialMergeSettings) Merge(settings MergeSettings) (MergeSettings, error) {
	if p.OnConflict != nil {
		settings.OnConflict = *p.OnConflict
	}
	if p.OnBehind != nil {
		settings.OnBehind = *p.OnBehind
	}
	if p.OnRedAfterApproval != nil {
		settings.OnRedAfterApproval = *p.OnRedAfterApproval
	}
	if settings.OnConflict != "rework" && settings.OnConflict != "ignore" {
		return settings, fail(CodeInvalid, "invalid on_conflict")
	}
	if settings.OnBehind != "update" && settings.OnBehind != "rework" && settings.OnBehind != "ignore" {
		return settings, fail(CodeInvalid, "invalid on_behind")
	}
	if settings.OnRedAfterApproval != "rerun_then_rework" && settings.OnRedAfterApproval != "rework" {
		return settings, fail(CodeInvalid, "invalid on_red_after_approval")
	}
	return settings, nil
}

type mergeSettingsSet struct {
	Workstream string        `json:"workstream"`
	Settings   MergeSettings `json:"settings"`
}

func (e *Engine) SetMergeSettings(ctx context.Context, actor, requestID, workstream string, partial PartialMergeSettings) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		settings, err := partial.Merge(ws.MergeSettings())
		if err != nil {
			return err
		}
		if settings != ws.MergeSettings() {
			d.emit(EvWorkstreamMergeSet, mergeSettingsSet{workstream, settings})
		}
		return nil
	})
}

type HeadAttempt struct {
	HeadSHA  string    `json:"head_sha"`
	At       time.Time `json:"at"`
	FailedAt time.Time `json:"failed_at,omitzero"`
}

type mergeRequest struct {
	SliceID  string    `json:"slice_id"`
	HeadSHA  string    `json:"head_sha"`
	FailedAt time.Time `json:"failed_at,omitzero"`
	Reason   string    `json:"reason,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

func (d *decider) mergeHead(sliceID, headSHA string) (*Slice, error) {
	sl, err := d.sliceWithPR(sliceID)
	if err != nil {
		return nil, err
	}
	if headSHA == "" || sl.PR.HeadSHA != headSHA || (sl.Status != SlicePROpen && sl.Status != SliceInReview && sl.Status != SliceApproved) {
		return nil, fail(CodeConflict, "slice %s is not following active head %s", sliceID, headSHA)
	}
	return sl, nil
}

func (e *Engine) BranchUpdateRequested(ctx context.Context, actor, requestID, sliceID, headSHA string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if sl.BranchUpdate != nil && sl.BranchUpdate.HeadSHA == headSHA {
			return fail(CodeConflict, "already attempted at this head")
		}
		d.emit(EvBranchUpdateRequested, mergeRequest{SliceID: sliceID, HeadSHA: headSHA})
		return nil
	})
}

func approvedFailure(sl *Slice) bool {
	return sl.Status == SliceApproved && sl.PR.HeadSHA == sl.PR.ApprovedSHA && sl.PR.ChecksRecorded && !sl.PR.ChecksGreen
}

func (e *Engine) ChecksRerunRequested(ctx context.Context, actor, requestID, sliceID, headSHA string, failedAt time.Time) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if !approvedFailure(sl) {
			return fail(CodeConflict, "head is not approved with failing checks")
		}
		if sl.ChecksRerun != nil && sl.ChecksRerun.HeadSHA == headSHA {
			return fail(CodeConflict, "already attempted at this head")
		}
		d.emit(EvChecksRerunRequested, mergeRequest{SliceID: sliceID, HeadSHA: headSHA, FailedAt: failedAt})
		return nil
	})
}

func baseRework(reason string) bool {
	return reason == ResumeConflictsWithBase || reason == ResumeBehindBase || reason == ResumeBranchUpdateFailed
}

func (e *Engine) PRRework(ctx context.Context, actor, requestID, sliceID, headSHA, reason, detail string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.mergeHead(sliceID, headSHA)
		if err != nil {
			return err
		}
		if !baseRework(reason) && reason != ResumeChecksFailedAfterApproval {
			return fail(CodeInvalid, "invalid PR rework reason")
		}
		if reason == ResumeChecksFailedAfterApproval && !approvedFailure(sl) {
			return fail(CodeConflict, "head is not approved with failing checks")
		}
		if err := ValidateReplyNotes([]ReviewReply{{Note: detail}}); err != nil {
			return err
		}
		if sl.Status == SliceApproved {
			d.withdrawApproval(sl, headSHA)
		}
		d.emit(EvPRReworkRequested, mergeRequest{SliceID: sliceID, HeadSHA: headSHA, Reason: reason, Detail: detail})
		return nil
	})
}

func (d *decider) withdrawApproval(sl *Slice, headSHA string) {
	releasing := d.s.Items[sl.ItemID].Status == ItemReleasing
	d.emit(EvApprovalWithdrawn, approvalWithdrawn{SliceID: sl.ID, WithdrawnSHA: sl.PR.ApprovedSHA, HeadSHA: headSHA})
	if releasing {
		d.fillReleaseSlot(sl.Workstream)
	}
}
