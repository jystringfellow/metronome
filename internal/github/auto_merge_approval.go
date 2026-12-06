package github

import (
	"context"
	"fmt"

	"github.com/jystringfellow/metronome/internal/flow"
)

// VerifyApproval binds the saved classification to a real, latest GitHub review
// and independently checks that review author's permission on the current head.
func (l LiveReviews) VerifyApproval(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	var none flow.ApprovalEvidence
	if l.Source == nil || scope.Slice.PR == nil {
		return none, fmt.Errorf("GitHub approval source unavailable")
	}
	sl := scope.Slice
	pr := sl.PR
	activity, err := l.Source.Activity(ctx, pr.Repo, pr.Number)
	if err != nil {
		return none, err
	}
	if activity == nil || activity.Truncated || len(activity.Gaps) != 0 || activity.HeadSHA != pr.HeadSHA {
		return none, ErrIncompleteActivity
	}
	var reviews []Review
	for _, body := range activity.ReviewBodies {
		reviews = append(reviews, Review{ID: body.ID, Author: body.Author.Login, AuthorPerson: body.Author.Person, AuthorBot: body.Author.Bot, State: body.State, CommitSHA: body.CommitSHA, SubmittedAt: body.CreatedAt})
	}
	latest := latestVerdicts(reviews, sl.Approvers)
	for _, review := range latest {
		if review.State == ReviewChangesRequested {
			return none, fmt.Errorf("changes requested")
		}
	}
	for _, review := range latest {
		if review.Author != scope.By || review.ID == "" || review.State != ReviewApproved || review.CommitSHA != pr.HeadSHA {
			continue
		}
		authorType := reviewAuthorType(review)
		if authorType != "User" && authorType != "Bot" {
			return none, fmt.Errorf("unknown review author type")
		}
		write := false
		if authorType == "User" {
			write, err = l.Source.CanWrite(ctx, pr.Repo, review.Author)
			if err != nil {
				return none, err
			}
		}
		kind, allowed := scope.Merge.ApprovalKind(scope.Item, scope.Review, sl.Approvers, review.Author, authorType, write)
		if !allowed || kind == "" {
			return none, fmt.Errorf("review author is not eligible")
		}
		snap := &Snapshot{Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.HeadSHA, State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: reviews}
		read := &ActivityRead{Activity: activity, stage: readFull}
		permission := func(login string) (bool, error) { return l.Source.CanWrite(ctx, pr.Repo, login) }
		if scope.RequireSettled {
			settled, err := ReviewSettled(scope.Review, sl, scope.Item.Owner, snap, read, permission)
			if err != nil {
				return none, err
			}
			if settled.Readiness != ReadinessReady {
				return none, fmt.Errorf("review activity not settled")
			}
		}
		// Every automatic hold needs the required reviews, even when a human
		// supplied its approval. A human veto override only clears the veto;
		// ordinary readiness still gates the subsequent manual merge.
		if (scope.RequireSettled || kind == "delegate") && len(scope.Review.RequiredAIReviewers) > 0 {
			ready := HumanReviewReadiness(scope.Review, scope.Merge, snap, read)
			if ready.Readiness != ReadinessReady {
				return none, fmt.Errorf("required reviews not ready")
			}
		}
		return flow.ApprovalEvidence{SliceID: sl.ID, ReviewID: review.ID, HeadSHA: pr.HeadSHA, By: review.Author, AuthorType: authorType, CanWrite: write, Kind: kind}, nil
	}
	return none, fmt.Errorf("no matching GitHub approval")
}
