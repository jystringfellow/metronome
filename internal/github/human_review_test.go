package github

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestHumanReviewReadiness(t *testing.T) {
	first := time.Unix(10, 0)
	bot := Comment{Author: Author{Login: "AI[bot]"}, CreatedAt: first}
	person := Comment{Author: Author{Login: "person"}, CreatedAt: first.Add(time.Second)}
	thread := Thread{Outdated: true, Comments: []Comment{person, bot}}
	for _, test := range []struct {
		name string
		edit func(*Snapshot, *ActivityRead)
		want Readiness
	}{
		{"clean", func(*Snapshot, *ActivityRead) {}, ReadinessReady},
		{"incomplete reviews", func(snap *Snapshot, _ *ActivityRead) { snap.ReviewsIncomplete = true }, ReadinessUnknown},
		{"incomplete reviews with a blocker", func(snap *Snapshot, _ *ActivityRead) { snap.ReviewsIncomplete, snap.Draft = true, true }, ReadinessNotReady},
		{"closed", func(snap *Snapshot, _ *ActivityRead) { snap.State = PRClosed }, ReadinessNotReady},
		{"no checks", func(snap *Snapshot, _ *ActivityRead) { snap.HeadChecks = ChecksNone }, ReadinessNotReady},
		{"pending checks", func(snap *Snapshot, _ *ActivityRead) { snap.HeadChecks = ChecksPending }, ReadinessNotReady},
		{"failed checks", func(snap *Snapshot, _ *ActivityRead) { snap.HeadChecks = ChecksFailure }, ReadinessNotReady},
		{"draft with error", func(snap *Snapshot, read *ActivityRead) { snap.Draft, read.Err = true, errors.New("unavailable") }, ReadinessNotReady},
		{"conflicting", func(snap *Snapshot, _ *ActivityRead) { snap.Mergeable = "CONFLICTING" }, ReadinessNotReady},
		{"dirty", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "DIRTY" }, ReadinessNotReady},
		{"behind", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "BEHIND" }, ReadinessReady},
		{"behind unknown", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState, snap.Mergeable = "BEHIND", "UNKNOWN" }, ReadinessNotReady},
		{"blocked approved", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState, snap.ReviewDecision = "BLOCKED", "APPROVED" }, ReadinessNotReady},
		{"blocked changes", func(snap *Snapshot, _ *ActivityRead) {
			snap.MergeState, snap.ReviewDecision = "BLOCKED", "CHANGES_REQUESTED"
		}, ReadinessNotReady},
		{"blocked no decision", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "BLOCKED" }, ReadinessNotReady},
		{"blocked required", func(snap *Snapshot, _ *ActivityRead) {
			snap.MergeState, snap.ReviewDecision = "BLOCKED", "REVIEW_REQUIRED"
		}, ReadinessReady},
		{"hooks", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "HAS_HOOKS" }, ReadinessReady},
		{"unstable", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "UNSTABLE" }, ReadinessNotReady},
		{"head mismatch", func(_ *Snapshot, read *ActivityRead) { read.Activity.HeadSHA = "other" }, ReadinessNotReady},
		{"truncated head mismatch", func(_ *Snapshot, read *ActivityRead) { read.Truncated, read.Activity.HeadSHA = true, "other" }, ReadinessNotReady},
		{"truncated matching", func(_ *Snapshot, read *ActivityRead) { read.Activity.Truncated = true }, ReadinessUnknown},
		{"activity error", func(_ *Snapshot, read *ActivityRead) { read.Activity, read.Err = nil, errors.New("unavailable") }, ReadinessUnknown},
		{"earliest comment not first, outdated", func(_ *Snapshot, read *ActivityRead) { read.Activity.Threads = []Thread{thread} }, ReadinessNotReady},
		{"truncated with blocker", func(_ *Snapshot, read *ActivityRead) { read.Truncated, read.Activity.Threads = true, []Thread{thread} }, ReadinessNotReady},
		{"resolved", func(_ *Snapshot, read *ActivityRead) {
			resolved := thread
			resolved.Resolved = true
			read.Activity.Threads = []Thread{resolved}
		}, ReadinessReady},
		{"earliest tie", func(_ *Snapshot, read *ActivityRead) {
			opener := person
			opener.CreatedAt = first
			read.Activity.Threads = []Thread{{Comments: []Comment{opener, bot}}}
		}, ReadinessNotReady},
		{"opened by someone else", func(_ *Snapshot, read *ActivityRead) {
			opener := person
			opener.CreatedAt = first.Add(-time.Second)
			read.Activity.Threads = []Thread{{Comments: []Comment{bot, opener}}}
		}, ReadinessReady},
		{"top-level comment", func(_ *Snapshot, read *ActivityRead) { read.Activity.Conversation = []Comment{bot} }, ReadinessReady},
		{"review missing", func(_ *Snapshot, read *ActivityRead) { read.Activity.ReviewBodies = nil }, ReadinessNotReady},
		{"review older", func(_ *Snapshot, read *ActivityRead) { read.Activity.ReviewBodies[0].CommitSHA = "old" }, ReadinessNotReady},
		{"review dismissed", func(_ *Snapshot, read *ActivityRead) { read.Activity.ReviewBodies[0].State = ReviewDismissed }, ReadinessNotReady},
		{"review changes", func(_ *Snapshot, read *ActivityRead) { read.Activity.ReviewBodies[0].State = ReviewChangesRequested }, ReadinessReady},
		{"review commented", func(_ *Snapshot, read *ActivityRead) { read.Activity.ReviewBodies[0].State = ReviewCommented }, ReadinessReady},
		{"unknown mergeable", func(snap *Snapshot, _ *ActivityRead) { snap.Mergeable = "UNKNOWN" }, ReadinessUnknown},
		{"review missing before unknown mergeable", func(snap *Snapshot, read *ActivityRead) { snap.Mergeable, read.Activity.ReviewBodies = "UNKNOWN", nil }, ReadinessNotReady},
		{"unknown merge state", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState = "UNKNOWN" }, ReadinessUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := Snapshot{State: PROpen, HeadSHA: "head", HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
			read := ActivityRead{Activity: &Activity{HeadSHA: "head", ReviewBodies: []ReviewBody{{Comment: bot, State: ReviewApproved, CommitSHA: "head"}}}}
			test.edit(&snap, &read)
			result := HumanReviewReadiness(flow.ReviewSettings{RequiredAIReviewers: []string{"ai"}}, flow.DefaultMergeSettings(), &snap, &read)
			if result.Readiness != test.want || (test.want == ReadinessNotReady && result.Reason == "") {
				t.Fatalf("got %+v, want readiness %v", result, test.want)
			}
		})
	}
}

func TestBehindHumanReviewRequiresUpdatesAfterApproval(t *testing.T) {
	snap := open("aaa", ChecksSuccess)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	for _, policy := range []flow.MergeSettings{
		{OnBehind: "rework", UpdateBehind: "approved"},
		{OnBehind: "update", UpdateBehind: "always"},
	} {
		result := HumanReviewReadiness(flow.DefaultReviewSettings(), policy, snap, &ActivityRead{Activity: &Activity{HeadSHA: "aaa"}})
		if result.Readiness != ReadinessNotReady || result.Reason != "PR is behind its base" {
			t.Fatal(result)
		}
	}
	if result := snap.mergeReadiness(nil); result.Readiness != ReadinessNotReady || !strings.Contains(result.Reason, "behind its base") {
		t.Fatal(result)
	}
}
