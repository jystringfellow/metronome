package github

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPollApprovedSummaryOutsiderApprovalGivesNoCover(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	settings := flow.DefaultReviewSettings()
	settings.ApprovalCoversBotSummaries = true
	sl := flow.Slice{ID: "I1.1", Status: flow.SliceInReview, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head-a"}}
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head-a", Reviews: []Review{{ID: "A1", Author: "outsider", AuthorPerson: true, State: ReviewApproved, CommitSHA: "head-a", SubmittedAt: at}}}
	for _, write := range []bool{false, true} {
		policy := approvalPolicy{review: settings, canWrite: func(string) (bool, error) { return write, nil }}
		if !countedApproval(sl, snap, snap.Reviews[0], policy) {
			t.Fatal("approval is not counted by partialApprovals' predicate")
		}
		cover := coverFor(sl, snap, nil, policy)
		if write != cover.at.Equal(at) {
			t.Fatalf("write=%t: cover = %+v", write, cover)
		}
	}
}
