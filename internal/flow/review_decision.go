package flow

import (
	"context"
	"slices"
	"strings"
)

func decisionAllowsApproval(decisions []*string) bool {
	return len(decisions) == 0 || decisions[0] == nil || *decisions[0] == "" || *decisions[0] == "APPROVED"
}

type PRApprovals struct {
	SliceID        string   `json:"slice_id"`
	Repo           string   `json:"repo"`
	Number         int      `json:"number"`
	HeadSHA        string   `json:"head_sha"`
	Approvals      []string `json:"approvals"`
	ReviewDecision string   `json:"review_decision"`
}

func (e *Engine) PRApprovalsRecorded(ctx context.Context, actor, requestID string, req PRApprovals) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.sliceWithPR(req.SliceID)
		if err != nil {
			return err
		}
		req.Repo = d.s.CanonicalRepo(req.Repo)
		if sl.Status != SliceInReview || !sl.MatchesPR(req.Repo, req.Number) || sl.PR.HeadSHA != req.HeadSHA {
			return fail(CodeConflict, "partial approvals are not for the current PR in review")
		}
		if req.ReviewDecision != "REVIEW_REQUIRED" && req.ReviewDecision != "CHANGES_REQUESTED" {
			return fail(CodeInvalid, "partial approvals require an unsatisfied GitHub review decision")
		}
		req.Approvals = slices.Clone(req.Approvals)
		for i, login := range req.Approvals {
			req.Approvals[i] = strings.ToLower(strings.TrimSpace(login))
		}
		slices.Sort(req.Approvals)
		req.Approvals = slices.Compact(req.Approvals)
		req.Approvals = slices.DeleteFunc(req.Approvals, func(s string) bool { return s == "" })
		if (len(req.Approvals) == 0 && len(sl.PR.Approvals) == 0 && sl.PR.ReviewDecision == "") ||
			(slices.Equal(req.Approvals, sl.PR.Approvals) && req.ReviewDecision == sl.PR.ReviewDecision) {
			return nil
		}
		d.emit(EvPRApprovalsRecorded, req)
		return nil
	})
}

func (e *Engine) PRApprovalWithdrawn(ctx context.Context, actor, requestID, sliceID, repo string, number int, head string, version int, decision *string) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		repo = d.s.CanonicalRepo(repo)
		if sl.Status != SliceApproved || sl.Version != version || !sl.MatchesPR(repo, number) || sl.PR.HeadSHA != head {
			return fail(CodeConflict, "approval withdrawal is not for the current approved PR")
		}
		if decision == nil || *decision != "REVIEW_REQUIRED" {
			return fail(CodeInvalid, "approval withdrawal requires REVIEW_REQUIRED")
		}
		it := d.s.Items[sl.ItemID]
		releasing := it.HoldsRelease && !d.s.keepsReleaseSlot(it, sl.ID)
		d.closeTriageAsk(sl, "GitHub requires further review")
		d.closeItemMergeAsks(it, "GitHub requires further review")
		d.emit(EvApprovalWithdrawn, approvalWithdrawn{SliceID: sl.ID, WithdrawnSHA: sl.PR.ApprovedSHA, HeadSHA: head, ClearApproved: true})
		if sl.PR.ChecksRecorded && sl.PR.ChecksGreen {
			d.emit(EvPRReadyForReview, prReadyForReview{SliceID: sl.ID})
		}
		if releasing {
			d.fillReleaseSlot(sl.Workstream)
		}
		return nil
	})
}
