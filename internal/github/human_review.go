package github

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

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

type HumanReviewEvaluation struct {
	HumanReviewResult
	ReachAt     time.Time
	AskEligible bool
	Approvals   *Action
	Verdict     *Action
	Notes       []string
	Skipped     []SkippedCommand
	Err         error
}

func EvaluateHumanReview(sl flow.Slice, settings flow.ReviewSettings, merge flow.MergeSettings, snap *Snapshot, read *ActivityRead, now time.Time, canWrite func(string) (bool, error), items ...flow.Item) HumanReviewEvaluation {
	var result HumanReviewEvaluation
	if snap == nil || snap.State != PROpen || (sl.Status != flow.SliceInReview && sl.Status != flow.SliceApproved) ||
		!sl.MatchesPR(snap.Repo, snap.Number) || snap.HeadSHA == "" || sl.PR.HeadSHA != snap.HeadSHA {
		result.HumanReviewResult = reviewNotReady("PR head is not in review")
		return result
	}

	var observed *ActivityRead
	if read != nil && read.Activity != nil && read.Activity.HeadSHA == snap.HeadSHA {
		copy := *read
		copy.capturedStage, copy.captured = readNone, false
		copy.Truncated = copy.Truncated || copy.Activity.Viewer == "" || len(copy.Activity.Gaps) > 0
		observed = &copy
	}
	result.HumanReviewResult = HumanReviewReadiness(settings, merge, snap, observed)
	if len(settings.RequiredAIReviewers) == 0 {
		result.HumanReviewResult = reviewNotReady("no required AI reviewers configured")
	}
	complete, err := ReviewActivityComplete(snap, read)
	if complete.Readiness != ReadinessReady || snap.ReviewsIncomplete {
		if result.Readiness != ReadinessNotReady {
			result.HumanReviewResult, result.Err = unknown("review evidence incomplete"), err
			if complete.Readiness != ReadinessReady {
				result.HumanReviewResult = complete
			}
		}
		if snap.ReviewsIncomplete {
			result.Notes = []string{fmt.Sprintf("%s %s#%d: %s", sl.ID, snap.Repo, snap.Number, reviewListHold)}
		}
		if snap.ReviewDecisionUnknown || (read != nil && read.Activity != nil && (read.Activity.ReviewDecisionUnknown || read.Activity.ReviewDecision != snap.ReviewDecision)) || snap.ReviewsIncomplete || read == nil || read.Err != nil || read.stage != readFull || read.Truncated ||
			read.Activity == nil || read.Activity.Truncated || len(read.Activity.Gaps) > 0 ||
			(read.Activity.HeadSHA != "" && read.Activity.HeadSHA != snap.HeadSHA) {
			return result
		}
	}

	if sl.Status == flow.SliceApproved {
		result.Verdict, result.Notes, result.Skipped, result.Err = ReviewTrigger(sl, settings, read.Activity, snap, now, canWrite)
		if result.Verdict != nil && result.Verdict.Event != "changes-requested" {
			result.Verdict = nil
		}
		result.HumanReviewResult = reviewNotReady("PR head is already approved")
		return result
	}

	if !read.captured && sl.TracksReviewCommands(snap.Repo, snap.Number) && sl.CommandTracking != nil &&
		sl.CommandTracking.Repo == snap.Repo && sl.CommandTracking.Number == snap.Number {
		var commands []flow.RecordedCommand
		commands, err = commandsToRecord(sl, settings, read.Activity, false, canWrite)
		if err == nil && len(commands) > 0 {
			sl.ReviewCommands = append(slices.Clone(sl.ReviewCommands), commands...)
		}
	}
	var item flow.Item
	if len(items) > 0 {
		item = items[0]
	}
	policy := approvalPolicy{item: item, merge: merge, review: settings, canWrite: canWrite,
		requiredReviewReady: HumanReviewReadiness(settings, merge, snap, observed).Readiness == ReadinessReady}
	if err == nil && complete.Readiness == ReadinessReady && !snap.ReviewsIncomplete {
		enrichReviewAuthors(snap, read.Activity)
		result.Approvals = partialApprovals(sl, snap, policy)
	}
	if err == nil {
		result.Verdict, result.Notes, result.Skipped, err = reviewVerdict(sl, settings, merge, snap, read.Activity, now, canWrite, coverFor(sl, snap, read.Activity, policy), items...)
	}
	if err != nil {
		result.Err = err
		if result.Readiness != ReadinessNotReady {
			result.HumanReviewResult = unknown("review permission unavailable")
		}
	} else if result.Verdict != nil {
		result.HumanReviewResult = reviewNotReady("a review verdict is actionable")
	} else if result.Readiness == ReadinessReady {
		result.ReachAt = humanReviewReach(settings, snap, read.Activity)
		result.AskEligible = read.captured && read.stage == readFull && len(sl.ReviewAsks) == 0
	}
	return result
}

func reviewVerdict(sl flow.Slice, settings flow.ReviewSettings, merge flow.MergeSettings, snap *Snapshot, activity *Activity, now time.Time, canWrite func(string) (bool, error), cover approvalCover, items ...flow.Item) (*Action, []string, []SkippedCommand, error) {
	owner := ""
	if len(items) > 0 {
		owner = items[0].Owner
	}
	action, notes, skipped, err := reviewTrigger(sl, settings, activity, snap, now, canWrite, owner, cover)
	if action != nil || err != nil {
		return action, notes, skipped, err
	}
	var item flow.Item
	if len(items) > 0 {
		item = items[0]
	}
	enrichReviewAuthors(snap, activity)
	actions, verdictNotes := reconcileInPhase(sl, snap, merge, settings, false, phaseVerdicts, approvalPolicy{
		item: item, merge: merge, review: settings, canWrite: canWrite,
		requiredReviewReady: HumanReviewReadiness(settings, merge, snap, &ActivityRead{Activity: activity, stage: readFull}).Readiness == ReadinessReady,
	})
	notes = append(notes, verdictNotes...)
	for _, verdict := range actions {
		if verdict.Event == "approved" {
			return &verdict, notes, skipped, nil
		}
	}
	return nil, notes, skipped, nil
}

func unknown(reason string) HumanReviewResult {
	return HumanReviewResult{Readiness: ReadinessUnknown, Reason: reason}
}

func qualifyingAIReview(review ReviewBody, logins []string, head string) bool {
	return slices.Contains(logins, flow.NormalizeBotLogin(review.Author.Login)) && review.CommitSHA == head &&
		(review.State == ReviewApproved || review.State == ReviewChangesRequested || review.State == ReviewCommented)
}

func humanReviewReach(settings flow.ReviewSettings, snap *Snapshot, activity *Activity) time.Time {
	reach := snap.ChecksGreenAt
	include := func(at time.Time) bool {
		if at.IsZero() {
			return false
		}
		if at.After(reach) {
			reach = at
		}
		return true
	}
	if reach.IsZero() {
		return time.Time{}
	}
	for _, review := range activity.ReviewBodies {
		if slices.ContainsFunc(settings.RequiredAIReviewers, func(login string) bool {
			return qualifyingAIReview(review, settings.RequiredAIReviewerLogins(login), snap.HeadSHA)
		}) && !include(review.CreatedAt) {
			return time.Time{}
		}
	}
	for _, thread := range activity.Threads {
		for _, comment := range thread.Comments {
			if !include(comment.CreatedAt) {
				return time.Time{}
			}
		}
	}
	return reach
}

func ReadReviewActivity(ctx context.Context, reviews ReviewSource, snap *Snapshot) *ActivityRead {
	poller := Poller{Reviews: reviews}
	var read ActivityRead
	poller.readActivity(ctx, snap, &read, readFull)
	return &read
}

func CompleteReviewSnapshot(ctx context.Context, source Source, snap *Snapshot, read *ActivityRead) {
	Poller{Source: source}.completeReviews(ctx, snap, read, &reviewCoverage{})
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
	if activity != nil && activity.HeadSHA == snap.HeadSHA && (snap.ReviewDecisionUnknown || activity.ReviewDecisionUnknown || snap.ReviewDecision != activity.ReviewDecision) {
		copy := *activity
		copy.ReviewDecisionUnknown = true
		copy.Gaps = activityGaps(activity, "review decision omitted or differs from snapshot")
		copy.Truncated = true
		activity = &copy
	}
	read.stage = readFull
	if paged && err == nil && activity != nil && activity.HeadSHA == snap.HeadSHA && activity.Truncated && !activity.ReviewDecisionUnknown {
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

func (p Poller) raiseHumanReview(ctx context.Context, sl flow.Slice, snap *Snapshot, settings flow.ReviewSettings, res *PollResult) {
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
	holdGen            int
	captureWriteFailed bool
	Activity           *Activity
	Err                error
	Truncated          bool
	stage              readStage
	capturedStage      readStage
	captured           bool
	heldCaptured       bool
	reported           bool
	coverage           *reviewCoverage
}

func (read *ActivityRead) pinHold(sl flow.Slice) {
	if read.stage == readNone {
		read.holdGen = sl.ReviewHoldGen
	}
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
	case snap.MergeState == "BLOCKED" && snap.ReviewDecisionUnknown:
		return unknown("review decision unavailable")
	case snap.MergeState == "BLOCKED" && len(snap.ApprovalWaiting) == 0 && snap.ReviewDecision != "REVIEW_REQUIRED" && snap.ReviewDecision != "CHANGES_REQUESTED":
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
			if _, required := settings.RequiredAIReviewerFor(comment.Author.Login); comment.CreatedAt.Equal(first) && required {
				return reviewNotReady("a required reviewer's thread is unresolved")
			}
		}
	}
	if snap.MergeState == "BLOCKED" && len(snap.ApprovalWaiting) > 0 && snap.ReviewDecision != "REVIEW_REQUIRED" && snap.ReviewDecision != "CHANGES_REQUESTED" &&
		slices.ContainsFunc(activity.Threads, func(thread Thread) bool { return !thread.Resolved }) {
		return reviewNotReady("PR is blocked for a reason other than required review")
	}
	if snap.ReviewDecisionUnknown || activity.ReviewDecisionUnknown || activity.ReviewDecision != snap.ReviewDecision || snap.ReviewsIncomplete || read.stage == readFirst || read.Err != nil || read.Truncated || activity.Truncated {
		return HumanReviewResult{Readiness: ReadinessUnknown}
	}
	for _, login := range settings.RequiredAIReviewers {
		if !slices.ContainsFunc(activity.ReviewBodies, func(review ReviewBody) bool {
			return qualifyingAIReview(review, settings.RequiredAIReviewerLogins(login), snap.HeadSHA)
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

// Only head-matched activity can supply account type for snapshot verdicts.
func enrichReviewAuthors(snap *Snapshot, activity *Activity) {
	if activity == nil || activity.HeadSHA != snap.HeadSHA {
		return
	}
	snap.Reviews = slices.Clone(snap.Reviews)
	for i := range snap.Reviews {
		for _, body := range activity.ReviewBodies {
			if body.ID == snap.Reviews[i].ID && body.Author.Login == snap.Reviews[i].Author && body.CommitSHA == snap.Reviews[i].CommitSHA {
				snap.Reviews[i].AuthorPerson, snap.Reviews[i].AuthorBot = body.Author.Person, body.Author.Bot
			}
		}
	}
}
