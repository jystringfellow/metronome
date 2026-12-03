package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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

func (p Poller) completeReviews(ctx context.Context, snap *Snapshot, read *ActivityRead, coverage *reviewCoverage) {
	if !snap.ReviewsIncomplete {
		return
	}
	if read.stage == readFull && !read.Truncated && read.Activity != nil && read.Activity.HeadSHA == snap.HeadSHA {
		snap.Reviews = make([]Review, 0, len(read.Activity.ReviewBodies))
		for _, body := range read.Activity.ReviewBodies {
			snap.Reviews = append(snap.Reviews, body.verdict())
		}
		snap.ReviewsIncomplete, snap.ReviewsGap = false, Gap{}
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
	coverage.snapshotErr = err
	switch {
	case err == nil && len(gaps) == 0:
		snap.Reviews, snap.ReviewsIncomplete, snap.ReviewsGap = reviews, false, Gap{}
		coverage.snapshot = nil
	case len(gaps) > 0:
		coverage.snapshot = gaps
	case err != nil:
		gap.Reason = (GH{}).reviewError(err)
		coverage.snapshot = []Gap{gap}
	}
}
