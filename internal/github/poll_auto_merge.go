package github

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

var errAutoMergeUnready = errors.New("live merge readiness lost")

func (p Poller) autoMergePass(ctx context.Context, sl flow.Slice, board api.Board) (MergeTarget, MergePreview, error) {
	var target MergeTarget
	var preview MergePreview
	var item flow.Item
	var policy flow.MergeSettings
	var review flow.ReviewSettings
	for _, it := range board.Items {
		if it.ID == sl.ItemID {
			item = it
		}
	}
	for _, ws := range board.Workstreams {
		if ws.Name == sl.Workstream {
			policy, review = ws.Merge, ws.Review
		}
	}
	if sl.PR == nil || sl.AutoMergeHold == nil || sl.AutoMergeVeto != nil || sl.MergeHold != nil || sl.MergeHoldRecheck || !item.PlanConfirmedTier || !policy.AutoTierAllowed(item.ConfirmedTier) || item.Status == flow.ItemDropped || item.Status == flow.ItemDone {
		return target, preview, flow.ErrApprovalDenied
	}
	host := p.MergeHost
	if host == "" {
		host = MergeHost()
	}
	for _, id := range item.Slices {
		sibling, _, err := boardSlice(board, id)
		if err != nil {
			return target, preview, err
		}
		if sibling.Status == flow.SliceMerged || sibling.Status == flow.SliceDropped || heldBehind(board, policy, sl, sibling) {
			continue
		}
		pr := sibling.PR
		if pr == nil || sibling.Status != flow.SliceApproved || sibling.AutoMergeVeto != nil || sibling.MergeHold != nil || sibling.MergeHoldRecheck || pr.Repo != sl.PR.Repo || pr.ApprovedSHA != pr.HeadSHA {
			return target, preview, flow.ErrApprovalDenied
		}
		fresh, err := p.liveMergeSnapshot(ctx, sibling)
		if err != nil {
			return target, preview, err
		}
		if reader, ok := p.Source.(RequiredCheckReader); ok {
			if err := reader.RequiredChecks(ctx, fresh); err != nil {
				return target, preview, fmt.Errorf("live required checks unavailable: %w", err)
			}
		}
		if len(fresh.Reviews) >= 100 {
			return target, preview, mergeRefusal("PR snapshot reviews may be truncated")
		}
		if fresh.HeadChecks != ChecksSuccess || fresh.Mergeable != "MERGEABLE" || fresh.MergeState != "CLEAN" {
			return target, preview, errAutoMergeUnready
		}
		if err := p.liveMergeReviewReadiness(ctx, sibling, item, policy, review, fresh); err != nil {
			return target, preview, err
		}
		evidence, err := (LiveReviews{Source: p.Reviews}).VerifyApproval(ctx, flow.ApprovalScope{Item: item, Slice: sibling, Merge: policy, Review: review, By: pr.ApprovedBy, RequireSettled: true})
		if errors.Is(err, ErrApprovalReviewMissing) {
			return target, preview, fmt.Errorf("%w: %w", errAutoMergeUnready, err)
		}
		if err != nil {
			return target, preview, err
		}
		if evidence.Kind != pr.ApprovedKind {
			return target, preview, flow.ErrApprovalDenied
		}
		candidate := MergeTarget{Host: host, Repo: pr.Repo, Number: pr.Number, Head: pr.HeadSHA, Approvers: sibling.Approvers, Delegates: policy.Approvers, RequiredAI: review.RequiredAIReviewers, RequiredAIAliases: review.AIReviewerAliases, ClassicProtection: policy.ClassicProtection, RequireChecksRead: true}
		checked, err := p.Merger.MergePreview(ctx, candidate)
		if err != nil {
			return target, preview, err
		}
		if checked.Head != pr.HeadSHA || checked.Repo != pr.Repo || checked.Number != pr.Number {
			return target, preview, flow.ErrApprovalDenied
		}
		if id == sl.ID {
			target, preview = candidate, checked
		}
	}
	if target.Repo == "" {
		return target, preview, flow.ErrApprovalDenied
	}
	return target, preview, nil
}
func (p Poller) executeAutoMerge(ctx context.Context, original flow.Slice, res *PollResult) {
	sl, board, err := p.freshSlice(ctx, res, original.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	hold := sl.AutoMergeHold
	if hold != nil && hold.AttemptID != "" {
		a := sl.LastAutoMergeAttempt
		if a != nil && !p.now().Before(a.StartedAt.Add(flow.AutoMergeRecoveryDelay)) {
			var out flow.Result
			err := p.trackerPost(ctx, "/v1/github/auto-merge-result", "github:auto-merge-recover:"+a.AttemptID, flow.AutoMergeResult{AutoMergeStart: a.AutoMergeStart, Outcome: "unknown", Recover: true}, &out, res)
			if err != nil {
				res.Errors = append(res.Errors, err.Error())
			}
		}
		return
	}
	if hold == nil || sl.AutoMergeHoldAsk == nil || p.now().Before(hold.ExpiresAt) {
		return
	}
	target, preview, err := p.autoMergePass(ctx, sl, board)
	if err != nil {
		if errors.Is(err, errAutoMergeUnready) {
			p.cancelUnreadyAutoMerge(ctx, sl, res)
		} else if errors.Is(err, flow.ErrApprovalDenied) || errors.Is(err, ErrApprovalPermission) || errors.Is(err, ErrMergeRefused) {
			p.recordActions(ctx, []Action{{Event: "auto-merge-hold-expire", RequestID: fmt.Sprintf("github:%s:hold-expire:%d", sl.ID, hold.Generation), Request: api.GitHubRequest{SliceID: sl.ID, Repo: hold.Repo, Number: hold.Number, HeadSHA: hold.HeadSHA, AutoMergeHoldGen: hold.Generation}}}, res)
		} else {
			res.Errors = append(res.Errors, sl.ID+": live auto-merge check: "+err.Error())
		}
		return
	}
	var nonce [24]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	req := flow.AutoMergeStart{SliceID: sl.ID, Repo: hold.Repo, Number: hold.Number, HeadSHA: hold.HeadSHA, HoldID: sl.AutoMergeHoldAsk.ID, Generation: hold.Generation, AttemptID: hex.EncodeToString(nonce[:]), Method: preview.Method}
	var out flow.Result
	if err = p.trackerPost(ctx, "/v1/github/auto-merge-start", "github:auto-merge-start:"+req.AttemptID, req, &out, res); err != nil {
		res.Notes = append(res.Notes, err.Error())
		return
	}
	if out.Duplicate {
		return
	}
	authorized := false
	for _, event := range out.Events {
		if event.Type != flow.EvAutoMergeAttempted {
			continue
		}
		var a flow.AutoMergeAttempt
		if json.Unmarshal(event.Data, &a) == nil && a.AutoMergeStart == req {
			authorized = true
		}
	}
	if !authorized {
		return
	}
	result := flow.AutoMergeResult{AutoMergeStart: req, Outcome: "failed"}
	current, board, err := p.freshSlice(ctx, res, sl.ID)
	if err == nil && (current.AutoMergeHold == nil || current.AutoMergeHold.AttemptID != req.AttemptID || current.PR == nil || current.PR.HeadSHA != req.HeadSHA) {
		err = flow.ErrApprovalDenied
	}
	if err == nil {
		var final MergePreview
		target, final, err = p.autoMergePass(ctx, current, board)
		if err == nil && final != preview {
			err = flow.ErrApprovalDenied
		}
	}
	if err == nil {
		_, latest, readErr := p.freshSlice(ctx, res, sl.ID)
		if readErr != nil || autoMergeDecisionState(board, sl.ItemID, sl.Workstream) != autoMergeDecisionState(latest, sl.ItemID, sl.Workstream) {
			err = flow.ErrApprovalDenied
		}
	}
	if err == nil {
		outcome, putErr := p.Merger.PutMerge(ctx, target, req.Method)
		if putErr != nil || outcome.Unknown {
			result.Outcome = "unknown"
		} else if outcome.Merged {
			result.Outcome = "succeeded"
			result.MergeCommit = outcome.SHA
			result.MergedAt = p.now()
		}
	}
	unready := errors.Is(err, errAutoMergeUnready)
	var recorded flow.Result
	if err = p.trackerPost(ctx, "/v1/github/auto-merge-result", "github:auto-merge-result:"+req.AttemptID, result, &recorded, res); err != nil {
		res.Errors = append(res.Errors, err.Error())
	} else if unready {
		completed, _, readErr := p.freshSlice(ctx, res, sl.ID)
		if readErr != nil {
			res.Errors = append(res.Errors, readErr.Error())
		} else if completed.PR != nil && completed.PR.HeadSHA == req.HeadSHA {
			p.cancelUnreadyAutoMerge(ctx, completed, res)
		}
	}
}

func (p Poller) cancelUnreadyAutoMerge(ctx context.Context, sl flow.Slice, res *PollResult) {
	current, _, err := p.freshSlice(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	if current.PR == nil || current.PR.HeadSHA != sl.PR.HeadSHA || current.AutoMergeHoldGen != sl.AutoMergeHoldGen {
		return
	}
	askID := ""
	if current.AutoMergeHoldAsk != nil {
		askID = current.AutoMergeHoldAsk.ID
	} else if current.MergeAsk != nil {
		askID = current.MergeAsk.ID
	}
	if askID == "" {
		return
	}
	p.recordActions(ctx, []Action{{Event: "merge-ready", RequestID: fmt.Sprintf("github:%s:auto-unready:%d", sl.ID, sl.AutoMergeHoldGen), Request: api.GitHubRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, AfterAskID: askID, Success: false, Reason: "live merge readiness lost"}}}, res)
}

func autoMergeDecisionState(board api.Board, itemID, workstream string) string {
	var scope struct {
		Item   flow.Item
		Slices []flow.Slice
		Merge  flow.MergeSettings
		Review flow.ReviewSettings
	}
	for _, item := range board.Items {
		if item.ID == itemID {
			scope.Item = item
		}
	}
	for _, sl := range board.Slices {
		if sl.ItemID == itemID {
			scope.Slices = append(scope.Slices, sl)
		}
	}
	for _, ws := range board.Workstreams {
		if ws.Name == workstream {
			scope.Merge, scope.Review = ws.Merge, ws.Review
		}
	}
	data, _ := json.Marshal(scope)
	return string(data)
}

func (p Poller) liveMergeSnapshot(ctx context.Context, sibling flow.Slice) (*Snapshot, error) {
	pr := sibling.PR
	if p.Source == nil || p.Reviews == nil {
		return nil, errors.New("live GitHub sources unavailable")
	}
	var fresh *Snapshot
	var err error
	if p.Adopt != nil {
		var recorded *PullRequest
		recorded, err = p.Adopt.PR(ctx, pr.Repo, pr.Number)
		if recorded != nil {
			fresh = &recorded.Snapshot
		}
	} else {
		fresh, err = p.Source.PRForBranch(ctx, sibling.Repo, sibling.Branch)
	}
	if err != nil {
		return nil, err
	}
	if fresh == nil || fresh.Repo != pr.Repo || fresh.Number != pr.Number || fresh.HeadSHA != pr.HeadSHA || fresh.State != PROpen || fresh.Draft {
		return nil, errAutoMergeUnready
	}
	if fresh.ApprovalChecks != nil || fresh.ApprovalWaiting != nil {
		unexcluded := *fresh
		unexcluded.ApprovalChecks, unexcluded.ApprovalWaiting = nil, nil
		fresh = &unexcluded
	}
	return fresh, nil
}

func (p Poller) liveMergeReviewReadiness(ctx context.Context, sibling flow.Slice, item flow.Item, policy flow.MergeSettings, review flow.ReviewSettings, fresh *Snapshot) error {
	pr := sibling.PR
	read := ReadReviewActivity(ctx, p.Reviews, fresh)
	permission := func(login string) (bool, error) { return p.Reviews.CanWrite(ctx, pr.Repo, login) }
	settled, err := ReviewSettled(review, sibling, item.Owner, fresh, read, permission)
	if err != nil {
		return err
	}
	feedback, err := assessFeedback(sibling, review, item.Owner, fresh, read, p.now(), permission, feedbackCover(sibling, fresh, read, item, policy, review, permission))
	if err != nil {
		return err
	}
	if settled.Readiness == ReadinessNotReady || feedback.pending() || feedback.Command != nil || sibling.KeptApprovalHead != "" || (sibling.TriageAsk != nil && !sibling.TriageAsk.Closed) {
		return errAutoMergeUnready
	}
	if settled.Readiness == ReadinessUnknown || !feedback.Known {
		return ErrIncompleteActivity
	}
	if fresh.ReviewDecision != "" && fresh.ReviewDecision != "APPROVED" {
		return errAutoMergeUnready
	}
	var verdicts []Review
	for _, body := range read.Activity.ReviewBodies {
		verdicts = append(verdicts, body.verdict())
	}
	approved := false
	for _, verdict := range latestVerdicts(verdicts, sibling.Approvers) {
		if verdict.State == ReviewChangesRequested {
			return errAutoMergeUnready
		}
		approved = approved || (verdict.Author == pr.ApprovedBy && verdict.State == ReviewApproved && verdict.CommitSHA == pr.HeadSHA)
	}
	if len(review.RequiredAIReviewers) > 0 {
		ready := HumanReviewReadiness(review, policy, fresh, read)
		if ready.Readiness == ReadinessUnknown {
			return ErrIncompleteActivity
		}
		if ready.Readiness != ReadinessReady {
			return errAutoMergeUnready
		}
	}
	if !approved {
		return errAutoMergeUnready
	}
	return nil
}

// heldBehind skips siblings that wait on sl; the tracker still refuses release-gated items itself.
func heldBehind(board api.Board, policy flow.MergeSettings, sl, sibling flow.Slice) bool {
	return policy.LandBeforeDependents && sibling.Status != flow.SliceApproved && flow.WaitsBehind(&sibling, sl.ID, func(id string) *flow.Slice {
		found, _, err := boardSlice(board, id)
		if err != nil {
			return nil
		}
		return &found
	})
}

func (p Poller) itemLiveMergeReadiness(ctx context.Context, sl flow.Slice, item flow.Item, board api.Board, policy flow.MergeSettings, review flow.ReviewSettings) error {
	for _, id := range item.Slices {
		sibling, _, err := boardSlice(board, id)
		if err != nil {
			return err
		}
		if sibling.Status == flow.SliceMerged || sibling.Status == flow.SliceDropped || heldBehind(board, policy, sl, sibling) {
			continue
		}
		if sibling.PR == nil || sibling.Status != flow.SliceApproved || sibling.PR.HeadSHA != sibling.PR.ApprovedSHA {
			return errAutoMergeUnready
		}
		fresh, err := p.liveMergeSnapshot(ctx, sibling)
		if err != nil {
			return err
		}
		if reader, ok := p.Source.(RequiredCheckReader); ok {
			if err := reader.RequiredChecks(ctx, fresh); err != nil {
				return err
			}
		}
		ready := fresh.mergeReadiness(sibling.Approvers)
		if ready.Readiness == ReadinessUnknown {
			return ErrIncompleteActivity
		}
		if ready.Readiness != ReadinessReady {
			return errAutoMergeUnready
		}
		if err := p.liveMergeReviewReadiness(ctx, sibling, item, policy, review, fresh); err != nil {
			return err
		}
	}
	return nil
}
