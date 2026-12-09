package github

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestApprovedChangeRequestRequiresTrustedCurrentCompleteReview(t *testing.T) {
	for _, mode := range []string{"trusted", "stale review", "disabled", "untrusted bot", "read only", "permission unavailable", "incomplete activity", "incomplete reviews", "dismissed", "approval", "command"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			sl := flow.Slice{ID: "I1.1", Status: flow.SliceApproved, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "head", HeadSeenAt: now.Add(-time.Minute)}}
			verdict := Review{ID: "changes", Author: "sam", AuthorPerson: true, State: ReviewChangesRequested, CommitSHA: "head", SubmittedAt: now}
			activity := &Activity{HeadSHA: "head", Viewer: "poller", Visibility: "PRIVATE", ReviewBodies: []ReviewBody{{Comment: Comment{ID: verdict.ID, Author: Author{Login: "sam", Person: true}, CreatedAt: now, Body: "Please handle the error"}, State: verdict.State, CommitSHA: verdict.CommitSHA}}}
			settings := flow.DefaultReviewSettings()
			read := &ActivityRead{Activity: activity, stage: readFull}
			snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []Review{verdict}}
			permissionErr := error(nil)
			switch mode {
			case "stale review":
				snap.Reviews[0].CommitSHA, activity.ReviewBodies[0].CommitSHA = "old", "old"
			case "disabled":
				settings.ChangesRequested = false
			case "untrusted bot":
				activity.ReviewBodies[0].Author = Author{Login: "sam", Bot: true}
			case "read only", "permission unavailable":
				activity.Visibility = "PUBLIC"
				if mode == "permission unavailable" {
					permissionErr = errors.New("permission unavailable")
				}
			case "incomplete activity":
				activity.Truncated, read.Truncated = true, true
			case "incomplete reviews":
				snap.ReviewsIncomplete = true
			case "dismissed":
				snap.Reviews[0].State, activity.ReviewBodies[0].State = ReviewDismissed, ReviewDismissed
			case "approval":
				snap.Reviews[0].State, activity.ReviewBodies[0].State = ReviewApproved, ReviewApproved
			case "command":
				snap.Reviews[0].State, activity.ReviewBodies[0].State = ReviewCommented, ReviewCommented
				activity.ReviewBodies[0].Body = "/metronome fix\nPlease handle the error"
			}
			got := EvaluateHumanReview(sl, settings, flow.DefaultMergeSettings(), snap, read, now, func(string) (bool, error) { return false, permissionErr })
			if (got.Verdict != nil) != (mode == "trusted") || got.AskEligible || (got.Verdict != nil && got.Verdict.Event != "changes-requested") || (got.Err != nil) != (permissionErr != nil) {
				t.Fatalf("approved-head change-request evaluation: %+v", got)
			}
		})
	}
}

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
		}, ReadinessReady},
		{"blocked unknown decision", func(snap *Snapshot, _ *ActivityRead) { snap.MergeState, snap.ReviewDecisionUnknown = "BLOCKED", true }, ReadinessUnknown},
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
			if read.Activity != nil {
				read.Activity.ReviewDecision = snap.ReviewDecision
			}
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

func TestEvaluateHumanReviewIncompleteActivityParity(t *testing.T) {
	failure := errors.New("activity unavailable")
	for _, test := range []struct {
		name        string
		change      func(*ActivityRead)
		approval    bool
		wantVerdict bool
		want        Readiness
		wantReason  string
		wantErr     error
	}{
		{"missing viewer", func(read *ActivityRead) { read.Activity.Viewer = "" }, false, false, ReadinessUnknown, "viewer unknown", nil},
		{"missing viewer with approval", func(read *ActivityRead) { read.Activity.Viewer = "" }, true, true, ReadinessNotReady, "a review verdict is actionable", nil},
		{"missing head with approval", func(read *ActivityRead) { read.Activity.HeadSHA = "" }, true, true, ReadinessNotReady, "a review verdict is actionable", nil},
		{"read error", func(read *ActivityRead) { read.Err = failure }, true, false, ReadinessUnknown, "review activity unavailable", failure},
		{"activity truncation", func(read *ActivityRead) { read.Activity.Truncated = true }, true, false, ReadinessUnknown, "review activity incomplete", nil},
		{"activity gaps", func(read *ActivityRead) { read.Activity.Gaps = []Gap{{Part: "reviews"}} }, true, false, ReadinessUnknown, "review activity incomplete", nil},
		{"stale activity", func(read *ActivityRead) { read.Activity.HeadSHA = "def" }, true, false, ReadinessUnknown, "review activity is not for the current head", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl := inReview("abc")
			snap := open("abc", ChecksSuccess)
			if test.approval {
				snap.Reviews = []Review{review("human", "rev", ReviewApproved, "abc", 1)}
			}
			settings := flow.DefaultReviewSettings()
			settings.RequiredAIReviewers = []string{"ai"}
			read := ActivityRead{stage: readFull, Activity: &Activity{HeadSHA: "abc", Viewer: "viewer",
				ReviewBodies: []ReviewBody{{Comment: Comment{Author: Author{Login: "ai", Bot: true}, CreatedAt: t0}, State: ReviewCommented, CommitSHA: "abc"}},
			}}
			test.change(&read)
			for _, captured := range []bool{false, true} {
				read.captured = captured
				if captured {
					read.capturedStage = readFull
				}
				got := EvaluateHumanReview(sl, settings, flow.DefaultMergeSettings(), snap, &read, t0.Add(time.Minute), nil)
				if got.Readiness != test.want || got.Reason != test.wantReason || got.AskEligible || !got.ReachAt.IsZero() ||
					!errors.Is(got.Err, test.wantErr) || (got.Verdict != nil) != test.wantVerdict ||
					(got.Verdict != nil && got.Verdict.Event != "approved") {
					t.Fatalf("captured=%t: unexpected evaluation %+v", captured, got)
				}
			}
		})
	}
}

func TestHumanReviewBlockedDecisionEvidence(t *testing.T) {
	for _, decision := range []string{"REVIEW_REQUIRED", "CHANGES_REQUESTED"} {
		for _, evidence := range []string{"coherent", "snapshot unknown", "activity unknown", "mismatch"} {
			t.Run(decision+"/"+evidence, func(t *testing.T) {
				snap := &Snapshot{State: PROpen, HeadSHA: "head", HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "BLOCKED", ReviewDecision: decision}
				read := &ActivityRead{stage: readFull, Activity: &Activity{HeadSHA: "head", ReviewDecision: decision,
					ReviewBodies: []ReviewBody{{Comment: Comment{Author: Author{Login: "ai", Bot: true}}, State: ReviewCommented, CommitSHA: "head"}},
				}}
				switch evidence {
				case "snapshot unknown":
					snap.ReviewDecisionUnknown = true
				case "activity unknown":
					read.Activity.ReviewDecisionUnknown = true
				case "mismatch":
					read.Activity.ReviewDecision = "APPROVED"
				}
				want := ReadinessUnknown
				if evidence == "coherent" {
					want = ReadinessReady
				}
				got := HumanReviewReadiness(flow.ReviewSettings{RequiredAIReviewers: []string{"ai"}}, flow.DefaultMergeSettings(), snap, read)
				if got.Readiness != want {
					t.Fatalf("got %+v, want %v", got, want)
				}
			})
		}
	}
}
