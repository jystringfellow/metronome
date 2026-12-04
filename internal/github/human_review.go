package github

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type Readiness int

const (
	ReadinessUnknown Readiness = iota
	ReadinessNotReady
	ReadinessReady
)

type HumanReviewResult struct {
	Readiness Readiness
	Reason    string
}

type readStage int

const (
	readNone readStage = iota
	readFirst
	readFull
)

func (p Poller) readActivity(ctx context.Context, snap *Snapshot, read *ActivityRead, want readStage) {
	if read.stage >= want || p.Reviews == nil {
		return
	}
	pager, paged := p.Reviews.(ActivityPager)
	activity, err := read.Activity, read.Err
	if read.stage == readNone {
		if paged {
			activity, err = pager.ActivityPage(ctx, snap.Repo, snap.Number)
		} else {
			activity, err = p.Reviews.Activity(ctx, snap.Repo, snap.Number)
		}
	}
	read.stage = readFull
	if paged && err == nil && activity != nil && activity.HeadSHA == snap.HeadSHA && activity.Truncated {
		if want == readFirst {
			read.stage = readFirst
		} else {
			activity, err = pager.ActivityRest(ctx, snap.Repo, snap.Number, snap.HeadSHA, activity)
		}
	}
	var gaps []Gap
	switch {
	case activity == nil:
		reason := "error: no activity returned"
		if err != nil {
			reason = (GH{}).reviewError(err)
		}
		gaps = activityGaps(nil, reason)
	case (paged || activity.HeadSHA != "") && activity.HeadSHA != snap.HeadSHA:
		gaps = activityGaps(activity, fmt.Sprintf("head %s differs from snapshot %s", short(activity.HeadSHA), short(snap.HeadSHA)))
	case activity.Truncated && len(activity.Gaps) > 0:
		gaps = activity.Gaps
	case err != nil:
		gaps = activityGaps(activity, (GH{}).reviewError(err))
	case activity.Truncated:
		gaps = []Gap{{"activity", 0, -1, "truncated"}}
	}
	read.Activity = nil
	if activity != nil {
		copy := *activity
		copy.Threads = slices.Clone(activity.Threads)
		read.Activity = &copy
	}
	read.Err = err
	read.Truncated = len(gaps) > 0 || err != nil
	if read.coverage != nil {
		read.coverage.activity, read.coverage.activityErr = gaps, err
		read.coverage.activityAt = p.now()
	}
}

func (p Poller) raiseHumanReview(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, merge flow.MergeSettings, read *ActivityRead, res *PollResult) {
	if len(settings.RequiredAIReviewers) == 0 || snap.ReviewsIncomplete || read.Truncated || read.stage != readFull || HumanReviewReadiness(settings, merge, snap, read).Readiness != ReadinessReady {
		return
	}
	req := api.GitHubRequest{SliceID: sl.ID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, URL: snap.WebURL,
		Reviewers: settings.RequiredAIReviewers, AfterAskID: sl.LastReviewAskID}
	id := flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID)
	p.recordActions(ctx, []Action{{Event: "human-review", RequestID: id, Request: req}}, res)
}

func (p Poller) withdrawHumanReview(ctx context.Context, req api.GitHubRequest, snap *Snapshot, settings flow.ReviewSettings, merge flow.MergeSettings, read *ActivityRead, res *PollResult) {
	if snap == nil {
		req.ObservedState, req.Reason = "missing", "PR not found"
	} else {
		req.Repo, req.Number, req.HeadSHA = snap.Repo, snap.Number, snap.HeadSHA
		req.ObservedState = strings.ToLower(string(snap.State))
		switch {
		case snap.State != PROpen:
			req.Reason = "PR " + req.ObservedState
		case snap.Repo != req.TargetRepo || snap.Number != req.TargetNumber:
			req.Reason = fmt.Sprintf("PR replaced by %s#%d", snap.Repo, snap.Number)
		case snap.HeadSHA != req.TargetHead:
			req.Reason = "PR head moved to " + short(snap.HeadSHA)
		default:
			result := HumanReviewReadiness(settings, merge, snap, read)
			if result.Readiness == ReadinessUnknown && read.stage < readFull && !snap.ReviewsIncomplete {
				p.readActivity(ctx, snap, read, readFull)
				result = HumanReviewReadiness(settings, merge, snap, read)
			}
			if result.Readiness != ReadinessNotReady {
				return
			}
			req.Reason = result.Reason
		}
	}
	if read.Activity != nil && (read.capturedStage == readNone || read.captured) {
		req.ActivityHead = read.Activity.HeadSHA
	}
	id := flow.HumanReviewWithdrawID(req.SliceID, req.AskIDs, req.TargetRepo, req.TargetNumber, req.TargetHead,
		req.ObservedState, req.Repo, req.Number, req.HeadSHA, req.ActivityHead, req.PollID)
	p.recordActions(ctx, []Action{{Event: "human-review-unready", RequestID: id, Request: req}}, res)
}

type ActivityRead struct {
	Activity      *Activity
	Err           error
	Truncated     bool
	stage         readStage
	capturedStage readStage
	captured      bool
	heldCaptured  bool
	reported      bool
	coverage      *reviewCoverage
}

func reviewNotReady(reason string) HumanReviewResult {
	return HumanReviewResult{Readiness: ReadinessNotReady, Reason: reason}
}

func HumanReviewReadiness(settings flow.ReviewSettings, merge flow.MergeSettings, snap *Snapshot, read *ActivityRead) HumanReviewResult {
	reviewableBehind := snap != nil && snap.behind() && merge.OnBehind == "update" && merge.UpdateBehind == "approved"
	switch {
	case snap == nil || snap.State != PROpen:
		return reviewNotReady("PR is not open")
	case snap.HeadChecks != ChecksSuccess:
		return reviewNotReady("checks are not green")
	case snap.Draft:
		return reviewNotReady("PR is a draft")
	case snap.Mergeable == "CONFLICTING" || snap.MergeState == "DIRTY":
		return reviewNotReady("PR conflicts with its base")
	case snap.MergeState == "BEHIND" && !reviewableBehind:
		return reviewNotReady("PR is behind its base")
	case snap.MergeState == "BLOCKED" && snap.ReviewDecision != "REVIEW_REQUIRED":
		return reviewNotReady("PR is blocked for a reason other than required review")
	}
	if read == nil || read.Activity == nil || (read.capturedStage != readNone && !read.captured) {
		return HumanReviewResult{Readiness: ReadinessUnknown}
	}
	activity := read.Activity
	if activity.HeadSHA != "" && activity.HeadSHA != snap.HeadSHA {
		return reviewNotReady("review activity is for another head")
	}
	for _, thread := range activity.Threads {
		if thread.Resolved || len(thread.Comments) == 0 {
			continue
		}
		first := thread.Comments[0].CreatedAt
		for _, comment := range thread.Comments {
			if comment.CreatedAt.Before(first) {
				first = comment.CreatedAt
			}
		}
		for _, comment := range thread.Comments {
			if comment.CreatedAt.Equal(first) && slices.Contains(settings.RequiredAIReviewers, flow.NormalizeBotLogin(comment.Author.Login)) {
				return reviewNotReady("a required reviewer's thread is unresolved")
			}
		}
	}
	if snap.ReviewsIncomplete || read.stage == readFirst || read.Err != nil || read.Truncated || activity.Truncated {
		return HumanReviewResult{Readiness: ReadinessUnknown}
	}
	for _, login := range settings.RequiredAIReviewers {
		if !slices.ContainsFunc(activity.ReviewBodies, func(review ReviewBody) bool {
			return flow.NormalizeBotLogin(review.Author.Login) == login && review.CommitSHA == snap.HeadSHA &&
				(review.State == ReviewApproved || review.State == ReviewChangesRequested || review.State == ReviewCommented)
		}) {
			return reviewNotReady(fmt.Sprintf("waiting for %s to review the current head", login))
		}
	}
	if snap.Mergeable == "" || snap.Mergeable == "UNKNOWN" || snap.MergeState == "" || snap.MergeState == "UNKNOWN" {
		return HumanReviewResult{Readiness: ReadinessUnknown}
	}
	if snap.Mergeable != "MERGEABLE" || (snap.MergeState != "CLEAN" && snap.MergeState != "HAS_HOOKS" && snap.MergeState != "BLOCKED" &&
		!reviewableBehind && !(snap.MergeState == "UNSTABLE" && snap.requiredOnlyUnstable())) {
		return reviewNotReady("PR is not ready for review alone")
	}
	return HumanReviewResult{Readiness: ReadinessReady}
}
