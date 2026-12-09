package github

import (
	"context"
	"errors"
	"fmt"

	"github.com/jystringfellow/metronome/internal/flow"
)

var ErrIncompleteActivity = errors.New("incomplete GitHub review activity")

type LiveReviews struct {
	Source ReviewSource
}

func (l LiveReviews) LiveReviewEntries(ctx context.Context, scope flow.ReviewScope) ([]flow.ReviewComment, error) {
	activity, err := l.Source.Activity(ctx, scope.Repo, scope.Number)
	if err != nil {
		return nil, fmt.Errorf("read GitHub review activity: %w", err)
	}
	if activity == nil || activity.Truncated {
		return nil, ErrIncompleteActivity
	}
	sl := flow.Slice{RunWindows: scope.RunWindows, ID: scope.SliceID, Approvers: scope.Approvers, ReviewReplies: scope.Replies, ReviewHandled: scope.Handled,
		PR: &flow.PR{Repo: scope.Repo, Number: scope.Number, FirstSeenAt: scope.FirstSeenAt}}
	owned := make(map[string]bool, len(scope.Owned))
	for _, id := range scope.Owned {
		owned[id] = true
	}
	canWrite := CachedReviewPermission(ctx, l.Source, scope.Repo, map[string]bool{})
	entries, _, err := collectReviewEntries(sl, scope.Settings, activity, canWrite, reviewEntryScope{
		owned: owned, head: scope.HeadSHA, cutoff: scope.Cutoff,
	})
	if err != nil {
		return nil, fmt.Errorf("check GitHub review permissions: %w", err)
	}
	rankReviewEntries(entries)
	seen := make(map[string]bool, len(scope.Stored)+len(entries))
	for _, id := range scope.Stored {
		seen[id] = true
	}
	var live []flow.ReviewComment
	for _, entry := range entries {
		if entry.gap || seen[entry.comment.ID] {
			continue
		}
		seen[entry.comment.ID] = true
		live = append(live, entry.comment)
	}
	return live, nil
}
