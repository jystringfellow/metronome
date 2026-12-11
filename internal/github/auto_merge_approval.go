package github

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var (
	ErrApprovalPermission    = errors.New("live approval permission unavailable")
	ErrApprovalReviewMissing = fmt.Errorf("%w: no matching GitHub approval", flow.ErrApprovalDenied)
)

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
	if activity == nil || activity.ReviewDecisionUnknown || activity.Truncated || len(activity.Gaps) != 0 || activity.HeadSHA != pr.HeadSHA {
		return none, ErrIncompleteActivity
	}
	if activity.ReviewDecision != "" && activity.ReviewDecision != "APPROVED" {
		return none, fmt.Errorf("%w: GitHub review decision is %s", flow.ErrApprovalDenied, activity.ReviewDecision)
	}
	var reviews []Review
	for _, body := range activity.ReviewBodies {
		reviews = append(reviews, Review{ID: body.ID, Author: body.Author.Login, AuthorPerson: body.Author.Person, AuthorBot: body.Author.Bot, State: body.State, CommitSHA: body.CommitSHA, SubmittedAt: body.CreatedAt})
	}
	latest := latestVerdicts(reviews, sl.Approvers)
	for _, review := range latest {
		if review.State == ReviewChangesRequested {
			return none, fmt.Errorf("%w: changes requested", flow.ErrApprovalDenied)
		}
	}
	for _, review := range latest {
		if review.Author != scope.By || review.ID == "" || review.State != ReviewApproved || review.CommitSHA != pr.HeadSHA {
			continue
		}
		authorType := reviewAuthorType(review)
		if authorType != "User" && authorType != "Bot" {
			return none, fmt.Errorf("%w: unknown review author type", flow.ErrApprovalDenied)
		}
		write := false
		if authorType == "User" {
			write, err = l.Source.CanWrite(ctx, pr.Repo, review.Author)
			if err != nil {
				return none, fmt.Errorf("%w: %v", ErrApprovalPermission, err)
			}
		}
		kind, allowed := scope.Merge.ApprovalKind(scope.Item, scope.Review, sl.Approvers, review.Author, authorType, write)
		if !allowed || kind == "" {
			return none, fmt.Errorf("%w: review author is not eligible", flow.ErrApprovalDenied)
		}
		snap := &Snapshot{ReviewDecision: activity.ReviewDecision, ReviewDecisionUnknown: activity.ReviewDecisionUnknown, Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.HeadSHA, State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: reviews}
		read := &ActivityRead{Activity: activity, stage: readFull}
		permission := func(login string) (bool, error) { return l.Source.CanWrite(ctx, pr.Repo, login) }
		if scope.RequireSettled {
			cover := feedbackCover(sl, snap, read, scope.Item, scope.Merge, scope.Review, permission)
			feedback, err := assessFeedback(sl, scope.Review, scope.Item.Owner, snap, read, time.Now(), permission, cover)
			if err != nil {
				return none, err
			}
			if !feedback.Known {
				return none, ErrIncompleteActivity
			}
			if feedback.pending() || feedback.Command != nil || sl.KeptApprovalHead != "" || (sl.TriageAsk != nil && !sl.TriageAsk.Closed) {
				return none, fmt.Errorf("%w: review triage pending", flow.ErrApprovalDenied)
			}
			settled, err := ReviewSettled(scope.Review, sl, scope.Item.Owner, snap, read, permission)
			if err != nil {
				return none, err
			}
			if settled.Readiness == ReadinessUnknown {
				return none, ErrIncompleteActivity
			}
			if settled.Readiness != ReadinessReady {
				return none, fmt.Errorf("%w: review activity not settled", flow.ErrApprovalDenied)
			}
		}
		if (scope.RequireSettled || kind == "delegate") && len(scope.Review.RequiredAIReviewers) > 0 {
			ready := HumanReviewReadiness(scope.Review, scope.Merge, snap, read)
			if ready.Readiness == ReadinessUnknown {
				return none, ErrIncompleteActivity
			}
			if ready.Readiness != ReadinessReady {
				if ready.Reason != "" {
					return none, fmt.Errorf("%w: required reviews not ready: %s", flow.ErrApprovalDenied, ready.Reason)
				}
				return none, fmt.Errorf("%w: required reviews not ready", flow.ErrApprovalDenied)
			}
		}
		return flow.ApprovalEvidence{SliceID: sl.ID, ReviewID: review.ID, HeadSHA: pr.HeadSHA, By: review.Author, AuthorType: authorType, CanWrite: write, Kind: kind}, nil
	}
	return none, ErrApprovalReviewMissing
}
