package github

import (
	"context"
	"errors"
	"net/http"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type HeldReview struct {
	Kind, Reason string
	Ownerless    bool
}

func (res *PollResult) reviewHeld(sl flow.Slice) {
	if hold := sl.ReviewHold; hold != nil {
		res.Held[sl.ID] = HeldReview{Kind: hold.Kind, Reason: hold.Reason}
	} else {
		delete(res.Held, sl.ID)
	}
}

func matchesReviewHoldPR(sl flow.Slice, snap *Snapshot) bool {
	return sl.Status == flow.SlicePROpen && sl.MatchesPR(snap.Repo, snap.Number) && sl.PR.HeadSHA == snap.HeadSHA
}

func (p Poller) observeReviewHold(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, res *PollResult) {
	current, board, err := p.cachedSliceBoard(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	if !matchesReviewHoldPR(current, snap) || !current.PR.ChecksRecorded || !current.PR.ChecksGreen {
		return
	}
	if p.Reviews == nil {
		p.writeReviewHold(ctx, current, current.ReviewHoldGen, "", flow.ReviewHoldUnknown, "no review source", nil, res)
		return
	}
	read.pinHold(current)
	p.readActivity(ctx, snap, read, readFull)
	owner := board.ItemOwner(current.ItemID)
	verdict, err := ReviewEntrySettled(settings, current, owner, snap, read, p.canWrite(ctx, snap.Repo, res))
	p.reportHoldScanError(current, snap, read, err, res)
	if verdict.Readiness != ReadinessReady {
		p.recordReviewBlocker(ctx, current, owner, snap, settings, read, verdict, res)
	}
}

func (p Poller) reportHoldScanError(sl flow.Slice, snap *Snapshot, read *ActivityRead, err error, res *PollResult) {
	if err != nil && read.Err == nil && !read.reported {
		res.repoError(snap.Repo, sl.ID, err)
		read.reported = true
	}
}

func (p Poller) recordReviewBlocker(ctx context.Context, sl flow.Slice, owner string, snap *Snapshot, settings flow.ReviewSettings, read *ActivityRead, verdict HumanReviewResult, res *PollResult) {
	if read.captureWriteFailed || read.stage == readNone {
		return
	}
	kind, reason := flow.ReviewHoldUnknown, verdict.Reason
	var threads []flow.HeldThread
	var activityHead string
	if flow.IsReviewThreadsReason(reason) || reason == flow.ReviewPendingReason {
		var err error
		threads, err = UnansweredThreads(settings, sl, owner, snap, read, p.canWrite(ctx, snap.Repo, res))
		if err != nil {
			p.reportHoldScanError(sl, snap, read, err, res)
			reason = "review permission unavailable"
			if errors.Is(err, errThreadTimestamp) {
				reason = "review activity incomplete"
			}
		} else {
			activityHead = read.Activity.HeadSHA
			kind = flow.ReviewHoldThreads
			if reason == flow.ReviewPendingReason {
				kind = flow.ReviewHoldPending
			}
		}
	}
	p.writeReviewHold(ctx, sl, read.holdGen, activityHead, kind, reason, threads, res)
}

func (p Poller) writeReviewHold(ctx context.Context, sl flow.Slice, gen int, activityHead, kind, reason string, threads []flow.HeldThread, res *PollResult) {
	req := flow.RecordReviewHoldRequest{
		ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA, Gen: gen},
		ActivityHead:     activityHead, Kind: kind, Reason: reason, Threads: threads,
	}
	if req.Matches(sl.ReviewHold) {
		res.reviewHeld(sl)
	} else {
		current, ok := p.preflight(ctx, sl, res)
		if !ok {
			return
		}
		if req.Matches(current.ReviewHold) {
			res.reviewHeld(current)
			return
		}
		out, ok := p.postReviewHold(ctx, sl.ID, "review-hold", req.RequestID(), req, res)
		if !ok {
			return
		}
		res.Held[sl.ID] = HeldReview{Kind: kind, Reason: reason}
		for _, event := range out.Events {
			if event.Type == flow.EvReviewHoldRecorded {
				req.Gen++
			}
		}
	}
	if kind != flow.ReviewHoldThreads {
		return
	}
	current, board, err := p.cachedSliceBoard(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return
	}
	res.readItemOwners(board)
	res.reviewHeld(current)
	if current.ReviewHoldGen != req.Gen || !req.Matches(current.ReviewHold) {
		res.Notes = append(res.Notes, sl.ID+": hold-ask: "+flow.ReviewHoldGenerationConflict)
		return
	}
	if len(current.ReplyAsks) != 0 {
		return
	}
	if owner, known := res.itemOwners[current.ItemID]; known && owner == "" {
		return
	}
	ask := flow.HoldAskRequest{ReviewHoldTarget: req.ReviewHoldTarget, AfterAskID: current.LastReplyAskID}
	fresh, ok := p.preflight(ctx, current, res)
	if !ok || fresh.ReviewHoldGen != req.Gen || !req.Matches(fresh.ReviewHold) || len(fresh.ReplyAsks) != 0 || fresh.LastReplyAskID != current.LastReplyAskID {
		return
	}
	p.postReviewHold(ctx, sl.ID, "hold-ask", ask.RequestID(), ask, res)
}

func (p Poller) endReviewHold(ctx context.Context, sl flow.Slice, snap *Snapshot, res *PollResult) bool {
	hold := sl.ReviewHold
	current, err := p.cachedSlice(ctx, res, sl.ID)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return false
	}
	res.reviewHeld(current)
	if current.ReviewHold == nil || current.ReviewHoldGen != sl.ReviewHoldGen {
		return true
	}
	if snap == nil || snap.Repo != hold.Repo || snap.Number != hold.Number {
		if p.Adopt == nil {
			return true
		}
		pr, err := p.Adopt.PR(ctx, hold.Repo, hold.Number)
		if err != nil {
			res.repoError(hold.Repo, sl.ID, err)
			return false
		}
		snap = nil
		if pr != nil {
			snap = &pr.Snapshot
			if snap.Repo != hold.Repo || snap.Number != hold.Number {
				return true
			}
		}
	}
	var state string
	switch {
	case snap == nil:
		state = "missing"
	case snap.State == PRMerged:
		state = "merged"
	case snap.State == PRClosed:
		state = "closed"
	case snap.State == PROpen && snap.Draft:
		state = "draft"
	default:
		return true
	}
	req := flow.ClearReviewHoldRequest{
		ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: sl.ID, Repo: hold.Repo, Number: hold.Number, Head: hold.Head, Gen: sl.ReviewHoldGen},
		ObservedState:    state, Reason: flow.ReviewHoldClearReason(state),
	}
	if _, ok := p.postReviewHold(ctx, sl.ID, "review-hold-cleared", req.RequestID(), req, res); ok {
		delete(res.Held, sl.ID)
	}
	return true
}

func (p Poller) postReviewHold(ctx context.Context, sliceID, command, requestID string, req any, res *PollResult) (flow.Result, bool) {
	var out flow.Result
	if err := p.trackerPost(ctx, "/v1/github/"+command, requestID, req, &out, res); err != nil {
		message := sliceID + ": " + command + ": " + err.Error()
		var status *api.StatusError
		if errors.As(err, &status) && status.Code == http.StatusConflict {
			res.Notes = append(res.Notes, message)
		} else {
			res.Errors = append(res.Errors, message)
		}
		return out, false
	}
	if !out.Duplicate {
		res.Holds = append(res.Holds, out.Events...)
	}
	return out, true
}
