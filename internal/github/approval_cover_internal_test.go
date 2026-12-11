package github

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRecordedDelegateApprovalKeepsCoverWhileHeadNotReady(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	merge := flow.DefaultMergeSettings()
	merge.AutoTiers, merge.Approvers = []int{1}, []string{"rev"}
	review := flow.DefaultReviewSettings()
	review.TrustedBots, review.RequiredAIReviewers, review.ApprovalCoversBotSummaries = []string{"reviewer-bot"}, []string{"reviewer"}, true
	item := flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}
	canWrite := func(string) (bool, error) { return false, nil }
	snap := &Snapshot{HeadSHA: "abc", Reviews: []Review{{ID: "A1", Author: "rev", AuthorPerson: true, State: ReviewApproved, CommitSHA: "abc", SubmittedAt: start.Add(time.Minute)}}}
	summary := Comment{ID: "S1", Author: Author{Login: "reviewer-bot[bot]", Bot: true}, Body: "Summary: looks correct.", CreatedAt: start}
	policy := func(ready bool) approvalPolicy {
		return approvalPolicy{item: item, merge: merge, review: review, canWrite: canWrite, requiredReviewReady: ready}
	}
	approved := func(by string) flow.Slice {
		return flow.Slice{ID: "I1.1", Status: flow.SliceApproved, PR: &flow.PR{HeadSHA: "abc", ApprovedSHA: "abc", ApprovedKind: "delegate", ApprovedBy: by}}
	}

	sl := approved("rev")
	if !coverFor(sl, snap, nil, policy(true)).coversConversation(summary, review) {
		t.Fatal("delegate approval at a ready head does not cover the earlier summary")
	}
	if countedApproval(sl, snap, snap.Reviews[0], policy(false)) {
		t.Fatal("delegate approval counted toward merge while the head is not ready")
	}
	if !coverFor(sl, snap, nil, policy(false)).coversConversation(summary, review) {
		t.Fatal("recorded delegate approval dropped its cover while the head was briefly not ready")
	}
	if !feedbackCover(sl, snap, nil, item, merge, review, canWrite).coversConversation(summary, review) {
		t.Fatal("feedbackCover dropped the recorded delegate cover while readiness was unknown")
	}

	for name, sl := range map[string]flow.Slice{
		"unrecorded approver": approved("someone-else"),
		"recorded elsewhere":  {ID: "I1.1", Status: flow.SliceApproved, PR: &flow.PR{HeadSHA: "abc", ApprovedSHA: "old", ApprovedKind: "delegate", ApprovedBy: "rev"}},
		"not yet approved":    {ID: "I1.1", Status: flow.SliceInReview, PR: &flow.PR{HeadSHA: "abc"}},
	} {
		if coverFor(sl, snap, nil, policy(false)).coversConversation(summary, review) {
			t.Fatalf("%s: delegate approval covered at a head that is not ready", name)
		}
	}

	off := review
	off.ApprovalCoversBotSummaries = false
	if feedbackCover(sl, snap, nil, item, merge, off, canWrite).coversConversation(summary, off) {
		t.Fatal("switch off still covered the summary")
	}
}
