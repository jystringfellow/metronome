package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type Coverage struct {
	SliceID, Repo string
	Number        int
	HeadSHA       string
	Gaps          []Gap
}

type reviewCoverage struct {
	activity, snapshot       []Gap
	activityErr, snapshotErr error
	activityAt, snapshotAt   time.Time
}

func (coverage *reviewCoverage) report(sliceID string, snap *Snapshot, res *PollResult) {
	for _, err := range []error{coverage.activityErr, coverage.snapshotErr} {
		if errors.Is(err, githubapp.ErrNotInstalled) {
			res.repoError(snap.Repo, sliceID, err)
			return
		}
	}
	gaps := slices.Concat(coverage.activity, coverage.snapshot)
	if len(gaps) == 0 {
		return
	}
	order := func(gap Gap) int {
		switch gap.Part {
		case "reviewThreads":
			return 0
		case "comments":
			return 2
		case "reviews":
			return 3
		case "snapshot.reviews":
			return 4
		default:
			return 1
		}
	}
	slices.SortStableFunc(gaps, func(left, right Gap) int { return order(left) - order(right) })
	res.Coverage = append(res.Coverage, Coverage{sliceID, snap.Repo, snap.Number, snap.HeadSHA, gaps})
	var text []string
	for _, gap := range gaps {
		text = append(text, gap.String())
	}
	res.repoError(snap.Repo, fmt.Sprintf("%s: %s", sliceID, FormatPRRef(snap.Repo, snap.Number)),
		fmt.Errorf("incomplete GitHub review data: %s", strings.Join(text, "; ")))
}

func sameHeadRecovery(sl flow.Slice, snap *Snapshot) bool {
	return (sl.Status == flow.SliceQueued || sl.Status == flow.SliceStalled) && sl.Rework &&
		sl.ReworkReason == flow.ResumeChecksFailedAfterApproval && sl.ReworkEvent != "" &&
		snap.HeadSHA == sl.FailedHead && !snap.Draft && snap.HeadChecks == ChecksSuccess
}

func (coverage *reviewCoverage) parts() []api.ReviewReadPart {
	var parts []api.ReviewReadPart
	if !coverage.snapshotAt.IsZero() {
		parts = append(parts, reviewReadPart("snapshot.reviews", coverage.snapshotAt, coverage.snapshot, 0))
	}
	if coverage.activityAt.IsZero() {
		return parts
	}
	var fallback, reviewThreads, threadComments, comments, reviews []Gap
	var threads int
	for _, gap := range coverage.activity {
		switch gap.Part {
		case "activity":
			fallback = append(fallback, gap)
		case "reviewThreads":
			reviewThreads = append(reviewThreads, gap)
		case "comments":
			comments = append(comments, gap)
		case "reviews":
			reviews = append(reviews, gap)
		case "thread comments":
			threadComments = append(threadComments, gap)
		default:
			if strings.HasPrefix(gap.Part, "thread ") && strings.HasSuffix(gap.Part, " comments") {
				threadComments = append(threadComments, gap)
				threads++
			}
		}
	}
	for _, part := range []struct {
		name    string
		gaps    []Gap
		threads int
	}{
		{"activity.review_threads", reviewThreads, 0},
		{"activity.thread_comments", threadComments, threads},
		{"activity.comments", comments, 0},
		{"activity.reviews", reviews, 0},
	} {
		if len(part.gaps) == 0 {
			part.gaps = fallback
		}
		parts = append(parts, reviewReadPart(part.name, coverage.activityAt, part.gaps, part.threads))
	}
	return parts
}

func reviewReadPart(name string, at time.Time, gaps []Gap, threads int) api.ReviewReadPart {
	part := api.ReviewReadPart{Part: name, ObservedAt: at, Complete: len(gaps) == 0, Threads: threads}
	var reasons []string
	for _, gap := range gaps {
		part.Read += gap.Read
		if gap.Total < 0 {
			part.Total = -1
		} else if part.Total >= 0 {
			part.Total += gap.Total
		}
		reason := flow.RedactRunTokens(githubapp.Redact(gap.Reason))
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	reason := []rune(strings.Join(reasons, "; "))
	part.Reason = string(reason[:min(len(reason), 300)])
	return part
}

func (p Poller) reportCoverage(ctx context.Context, observed flow.Slice, snap *Snapshot, coverage *reviewCoverage, res *PollResult) {
	sliceID := observed.ID
	coverage.report(sliceID, snap, res)
	if errors.Is(coverage.activityErr, githubapp.ErrNotInstalled) || errors.Is(coverage.snapshotErr, githubapp.ErrNotInstalled) {
		return
	}
	parts := coverage.parts()
	if len(parts) == 0 {
		return
	}
	if res.round.board.ReviewReads == nil {
		return
	}
	matches := func(pr *flow.PR) bool {
		return pr != nil && pr.Repo == snap.Repo && pr.Number == snap.Number && pr.HeadSHA == snap.HeadSHA
	}
	if matches(observed.PR) {
		if !coverageChanged(parts, res.round.board.ReviewReads[sliceID], snap) {
			return
		}
	} else if !slices.ContainsFunc(parts, func(part api.ReviewReadPart) bool { return !part.Complete }) {
		return
	}
	sl, board, err := p.freshSlice(ctx, res, sliceID)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("%s: review-read: %s", sliceID, err))
		return
	}
	if board.ReviewReads == nil || sl.Status == flow.SliceMerged || sl.Status == flow.SliceDropped || !matches(sl.PR) ||
		(matches(observed.PR) && !observed.PR.HeadSeenAt.Equal(sl.PR.HeadSeenAt)) {
		return
	}
	if slices.ContainsFunc(board.Items, func(item flow.Item) bool {
		return item.ID == sl.ItemID && (item.Status == flow.ItemDone || item.Status == flow.ItemDropped)
	}) {
		return
	}
	if !coverageChanged(parts, board.ReviewReads[sliceID], snap) {
		return
	}
	req := api.ReviewReadRequest{SliceID: sliceID, Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, HeadSeenAt: sl.PR.HeadSeenAt, Parts: parts}
	id := fmt.Sprintf("github:%s:%s:review-read:%s:%s", sliceID, FormatPRRef(snap.Repo, snap.Number), snap.HeadSHA, res.pollID)
	if err := p.Client.Post(ctx, "/v1/github/review-read", id, req, nil); err != nil {
		var status *api.StatusError
		if errors.As(err, &status) && status.Code == http.StatusConflict {
			res.Notes = append(res.Notes, fmt.Sprintf("%s: review-read note not recorded: %s", sliceID, err))
		} else {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: review-read: %s", sliceID, err))
		}
	}
}

func (p Poller) completeReviews(ctx context.Context, snap *Snapshot, read *ActivityRead, coverage *reviewCoverage) {
	if read.Activity != nil && read.stage == readFull && read.Activity.HeadSHA == snap.HeadSHA &&
		(snap.ReviewDecisionUnknown || read.Activity.ReviewDecisionUnknown || snap.ReviewDecision != read.Activity.ReviewDecision) {
		snap.ReviewDecisionUnknown = true
		coverage.snapshot = []Gap{{"snapshot.reviews", len(snap.Reviews), -1, "review decision omitted or differs from activity"}}
		coverage.snapshotAt = p.now()
		return
	}
	if !snap.ReviewsIncomplete {
		return
	}
	if read.stage == readFull && !read.Truncated && read.Activity != nil && read.Activity.HeadSHA == snap.HeadSHA {
		snap.Reviews = make([]Review, 0, len(read.Activity.ReviewBodies))
		for _, body := range read.Activity.ReviewBodies {
			snap.Reviews = append(snap.Reviews, body.verdict())
		}
		snap.ReviewsIncomplete, snap.ReviewsGap = false, Gap{}
		coverage.snapshotAt = p.now()
		return
	}
	gap := snap.ReviewsGap
	if gap.Part == "" {
		gap = Gap{"snapshot.reviews", len(snap.Reviews), -1, "unread"}
	}
	coverage.snapshot = []Gap{gap}
	if read.Truncated || strings.HasPrefix(gap.Reason, "unread:") {
		return
	}
	lister, ok := p.Source.(ReviewLister)
	if !ok {
		return
	}
	reviews, gaps, err := lister.Reviews(ctx, snap.Repo, snap.Number, snap.HeadSHA)
	coverage.snapshotAt = p.now()
	coverage.snapshotErr = err
	switch {
	case err == nil && len(gaps) == 0:
		if snap.ReviewDecisionUnknown || reviews.ReviewDecisionUnknown || reviews.ReviewDecision != snap.ReviewDecision {
			snap.ReviewDecisionUnknown = true
			coverage.snapshot = []Gap{{"snapshot.reviews", len(snap.Reviews), -1, "review decision omitted or differs from snapshot"}}
			return
		}
		snap.Reviews, snap.ReviewsIncomplete, snap.ReviewsGap = reviews.Reviews, false, Gap{}
		coverage.snapshot = nil
	case len(gaps) > 0:
		coverage.snapshot = gaps
	case err != nil:
		gap.Reason = (GH{}).reviewError(err)
		coverage.snapshot = []Gap{gap}
	}
}

func coverageChanged(parts []api.ReviewReadPart, note api.BoardReviewRead, snap *Snapshot) bool {
	if note.Repo != snap.Repo || note.Number != snap.Number || note.HeadSHA != snap.HeadSHA {
		note.Parts = nil
	}
	for _, part := range parts {
		index := slices.IndexFunc(note.Parts, func(old api.ReviewReadPart) bool { return old.Part == part.Part })
		if part.Complete {
			if index >= 0 {
				return true
			}
			continue
		}
		if index < 0 {
			return true
		}
		old := note.Parts[index]
		if old.Read != part.Read || old.Total != part.Total || old.Threads != part.Threads || old.Reason != part.Reason {
			return true
		}
	}
	return false
}
