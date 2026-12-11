package flow

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const TransitionHumanReviewNeeded = "human_review_needed"

func HumanReviewRaiseID(sliceID, repo string, number int, head string, reviewers []string, afterAskID string) string {
	if afterAskID == "" {
		afterAskID = "none"
	}
	return fmt.Sprintf("github:%s:%s#%d:human-review:%s:reviewers:%s:after:%s", sliceID, repo, number, head, strings.Join(reviewers, ","), afterAskID)
}

func HumanReviewWithdrawID(sliceID string, askIDs []string, targetRepo string, targetNumber int, targetHead, observed, repo string, number int, head, activityHead, pollID string) string {
	if activityHead == "" {
		activityHead = "-"
	}
	ids := slices.Clone(askIDs)
	sort.Slice(ids, func(left, right int) bool { return flagIDLess(ids[left], ids[right]) })
	return fmt.Sprintf("github:%s:human-review-unready:%s:target:%s#%d@%s:obs:%s:%s#%d@%s:%s:%s",
		sliceID, strings.Join(ids, ","), targetRepo, targetNumber, targetHead, observed, repo, number, head, activityHead, pollID)
}

type HumanReviewRaise struct {
	SliceID, Repo, HeadSHA, URL, AfterAskID string
	Number                                  int
	Reviewers                               []string
}

type HumanReviewWithdraw struct {
	SliceID, TargetRepo, TargetHead, Reason string
	TargetNumber                            int
	AskIDs                                  []string
}

func matchesReviewPR(pr *PR, repo string, number int, head string) bool {
	return pr != nil && pr.Repo == repo && pr.Number == number && pr.HeadSHA == head
}

func (e *Engine) HumanReviewNeeded(ctx context.Context, actor, requestID string, req HumanReviewRaise) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		req.Repo = d.s.CanonicalRepo(req.Repo)

		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		if sl.Status != SliceInReview || !matchesReviewPR(sl.PR, req.Repo, req.Number, req.HeadSHA) || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
			return fail(CodeConflict, "slice %s is not in review for this PR head with green checks", sl.ID)
		}
		settings := d.s.Workstreams[sl.Workstream].ReviewSettings()
		if len(settings.RequiredAIReviewers) == 0 || !slices.Equal(req.Reviewers, settings.RequiredAIReviewers) {
			return fail(CodeConflict, "required AI reviewers no longer match")
		}
		var lastID string
		if last := d.s.lastAsk(sl.ID, AskReview); last != nil {
			lastID = last.ID
		}
		sub := Subject{Kind: SubjectSlice, ID: sl.ID}
		if lastID != req.AfterAskID || slices.ContainsFunc(d.s.openFlagsFor(sub), func(flag *Flag) bool { return flag.Ask == AskReview }) {
			return fail(CodeConflict, "review asks have changed")
		}
		owners := settings.FallbackApprovers
		if owner := d.s.Items[sl.ItemID].Owner; owner != "" {
			owners = []string{owner}
		}
		if len(owners) == 0 {
			d.note("slice %s is ready for human review but has no item owner or fallback approvers", sl.ID)
		}
		link := mergePRLink(req.URL, d.cfg.GitHubWebURL, req.Repo, req.Number)
		for _, owner := range owners {
			d.raiseFlag(sub, AskReview, owner, fmt.Sprintf("Review %s#%d on GitHub: %s", req.Repo, req.Number, link))
		}
		return nil
	})
}

func (e *Engine) HumanReviewUnready(ctx context.Context, actor, requestID string, req HumanReviewWithdraw) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		req.TargetRepo = d.s.CanonicalRepo(req.TargetRepo)

		sl := d.s.Slices[req.SliceID]
		if sl == nil || !matchesReviewPR(sl.PR, req.TargetRepo, req.TargetNumber, req.TargetHead) {
			return nil
		}
		reason := req.Reason
		if reason == "" {
			reason = "PR no longer ready for human review"
		}
		sub := Subject{Kind: SubjectSlice, ID: sl.ID}
		for _, flag := range d.s.openFlagsFor(sub) {
			if flag.Ask == AskReview && slices.Contains(req.AskIDs, flag.ID) {
				d.emit(EvFlagResolved, flagResolved{FlagID: flag.ID, Answer: reason, Resolution: flagClosedWithoutAnswer})
			}
		}
		return nil
	})
}

func (d *decider) closeReviewAsks(sliceID, reason string) {
	d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sliceID}, AskReview, reason)
}

func reviewAskSettingsChanged(before, after ReviewSettings) bool {
	return !slices.Equal(before.RequiredAIReviewers, after.RequiredAIReviewers) ||
		!AIReviewerAliasesEqual(before.AIReviewerAliases, after.AIReviewerAliases) ||
		!slices.Equal(before.FallbackApprovers, after.FallbackApprovers)
}

func (d *decider) closeWorkstreamReviewAsks(workstream, reason string) {
	for _, sl := range sortedSlices(d.s) {
		if sl.Workstream == workstream {
			d.closeReviewAsks(sl.ID, reason)
		}
	}
}
