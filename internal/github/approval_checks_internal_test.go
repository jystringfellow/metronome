package github

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	requiredBuildGreen  = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-01T09:00:00Z","isRequired":true,"checkSuite":{"workflowRun":{"databaseId":1,"workflow":{"name":"CI"}}}}`
	approvalCountStatus = `{"__typename":"StatusContext","context":"Approval count","state":"PENDING","createdAt":"2026-12-01T09:00:00Z","isRequired":true}`
	requiredReviewState = `{"__typename":"StatusContext","context":"Required review","state":"PENDING","createdAt":"2026-12-01T09:00:00Z","isRequired":true}`
)

var foundationApprovalChecks = []string{"Approval count", "Required review"}

func readApprovalSnapshot(t *testing.T, approvalChecks []string, checks ...string) *Snapshot {
	t.Helper()
	gh := GH{Run: func(context.Context, ...string) ([]byte, error) {
		return []byte(checkPage("aaa", false, checks...)), nil
	}}
	snap := open("aaa", ChecksPending)
	snap.Mergeable, snap.MergeState, snap.ReviewDecision = "MERGEABLE", "BLOCKED", "APPROVED"
	snap.Reviews = []Review{{ID: "review-1", Author: "rev", State: ReviewApproved, CommitSHA: "aaa"}}
	snap.ApprovalChecks = approvalChecks
	if err := gh.RequiredChecks(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestApprovalChecksLeftOutOfGreenChecks(t *testing.T) {
	approvalCountGreen := strings.Replace(approvalCountStatus, `"PENDING"`, `"SUCCESS"`, 1)
	for _, test := range []struct {
		name           string
		approvalChecks []string
		checks         []string
		want           Checks
		waiting        []string
	}{
		{name: "unset counts approval gates", checks: []string{requiredBuildGreen, approvalCountStatus, requiredReviewState}, want: ChecksPending},
		{name: "listed gates pending", approvalChecks: foundationApprovalChecks, checks: []string{requiredBuildGreen, approvalCountStatus, requiredReviewState}, want: ChecksSuccess, waiting: foundationApprovalChecks},
		{name: "unlisted failure stays red", approvalChecks: foundationApprovalChecks, checks: []string{strings.Replace(requiredBuildGreen, `"SUCCESS"`, `"FAILURE"`, 1), approvalCountStatus, requiredReviewState}, want: ChecksFailure, waiting: foundationApprovalChecks},
		{name: "unlisted pending stays pending", approvalChecks: []string{"Approval count"}, checks: []string{requiredBuildGreen, approvalCountStatus, requiredReviewState}, want: ChecksPending, waiting: []string{"Approval count"}},
		{name: "listed gate green", approvalChecks: foundationApprovalChecks, checks: []string{requiredBuildGreen, approvalCountGreen, requiredReviewState}, want: ChecksSuccess, waiting: []string{"Required review"}},
		{name: "optional listed gate does not wait", approvalChecks: foundationApprovalChecks, checks: []string{requiredBuildGreen, strings.Replace(approvalCountStatus, `"isRequired":true`, `"isRequired":false`, 1)}, want: ChecksSuccess},
		{name: "only gates required counts the rest", approvalChecks: foundationApprovalChecks, checks: []string{optionalFailure, approvalCountStatus}, want: ChecksFailure, waiting: []string{"Approval count"}},
		{name: "only listed gates is green", approvalChecks: foundationApprovalChecks, checks: []string{approvalCountStatus, requiredReviewState}, want: ChecksSuccess, waiting: foundationApprovalChecks},
		{name: "only listed gates failing is green", approvalChecks: foundationApprovalChecks, checks: []string{strings.Replace(approvalCountStatus, `"PENDING"`, `"FAILURE"`, 1)}, want: ChecksSuccess, waiting: []string{"Approval count"}},
		{name: "unset counts only gates", checks: []string{approvalCountStatus, requiredReviewState}, want: ChecksPending},
		{name: "no checks stays none", approvalChecks: foundationApprovalChecks, want: ChecksNone},
		{name: "unset no checks stays none", want: ChecksNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := readApprovalSnapshot(t, test.approvalChecks, test.checks...)
			if snap.HeadChecks != test.want || !slices.Equal(snap.ApprovalWaiting, test.waiting) {
				t.Fatalf("head checks %s, waiting %q", snap.HeadChecks, snap.ApprovalWaiting)
			}
		})
	}
}

func TestApprovalChecksRecordGreenAndMoveToReview(t *testing.T) {
	for _, approvalChecks := range [][]string{nil, foundationApprovalChecks} {
		snap := readApprovalSnapshot(t, approvalChecks, requiredBuildGreen, approvalCountStatus, requiredReviewState)
		sl := inReview("aaa")
		sl.Status = flow.SlicePROpen
		sl.PR.ChecksRecorded, sl.PR.ChecksGreen = false, false
		actions, _ := Reconcile(sl, snap)
		if approvalChecks == nil {
			if len(actions) != 0 {
				t.Fatal("pending approval gates recorded checks without approval_checks", actions)
			}
			continue
		}
		if got := events(actions); len(got) < 2 || got[0] != "checks" || got[1] != "ready-for-review" || !actions[0].Request.Success {
			t.Fatal(actions)
		}
	}
	onlyGates := readApprovalSnapshot(t, foundationApprovalChecks, approvalCountStatus, requiredReviewState)
	if onlyGates.AnyRequired || onlyGates.RerunScope.Scoped || onlyGates.NonRequiredFailing != nil || onlyGates.NonRequiredPending != nil || !onlyGates.ChecksRead {
		t.Fatalf("only-gates head is not read as a green head without required checks: %+v", onlyGates)
	}
	sl := inReview("aaa")
	sl.Status = flow.SlicePROpen
	sl.PR.ChecksRecorded, sl.PR.ChecksGreen = false, false
	if actions, _ := Reconcile(sl, onlyGates); len(events(actions)) < 2 || events(actions)[0] != "checks" || events(actions)[1] != "ready-for-review" || !actions[0].Request.Success {
		t.Fatal("only-gates head did not move to review", actions)
	}
	failing := readApprovalSnapshot(t, foundationApprovalChecks, strings.Replace(requiredBuildGreen, `"SUCCESS"`, `"FAILURE"`, 1), approvalCountStatus, requiredReviewState)
	sl = inReview("aaa")
	sl.Status = flow.SlicePROpen
	sl.PR.ChecksRecorded, sl.PR.ChecksGreen = false, false
	if actions, _ := Reconcile(sl, failing); !slices.Equal(events(actions), []string{"checks"}) || actions[0].Request.Success {
		t.Fatal(actions)
	}
}

func TestApprovalChecksStillGateMergeReadiness(t *testing.T) {
	snap := readApprovalSnapshot(t, foundationApprovalChecks, requiredBuildGreen, approvalCountStatus, requiredReviewState)
	ready := snap.mergeReadiness([]string{"rev"})
	if ready.Readiness != ReadinessNotReady || ready.Reason != "no longer ready: waiting on approval checks: Approval count, Required review" || snap.readyToMerge([]string{"rev"}) {
		t.Fatal(ready)
	}
	approved := readApprovalSnapshot(t, foundationApprovalChecks, requiredBuildGreen,
		strings.Replace(approvalCountStatus, `"PENDING"`, `"SUCCESS"`, 1), strings.Replace(requiredReviewState, `"PENDING"`, `"SUCCESS"`, 1))
	approved.MergeState = "CLEAN"
	if ready := approved.mergeReadiness([]string{"rev"}); ready.Readiness != ReadinessReady {
		t.Fatal(ready)
	}
}

func TestApprovalChecksExplainBlockedHumanReview(t *testing.T) {
	settings := flow.DefaultReviewSettings()
	read := &ActivityRead{Activity: &Activity{HeadSHA: "aaa", ReviewDecision: "APPROVED"}}
	unset := readApprovalSnapshot(t, nil, requiredBuildGreen, approvalCountStatus, requiredReviewState)
	if got := HumanReviewReadiness(settings, flow.MergeSettings{}, unset, read); got.Reason != "checks are not green" {
		t.Fatal(got)
	}
	gated := readApprovalSnapshot(t, foundationApprovalChecks, requiredBuildGreen, approvalCountStatus, requiredReviewState)
	if got := HumanReviewReadiness(settings, flow.MergeSettings{}, gated, read); got.Reason == "PR is blocked for a reason other than required review" || got.Reason == "checks are not green" {
		t.Fatal(got)
	}
	gated.ApprovalWaiting = nil
	if got := HumanReviewReadiness(settings, flow.MergeSettings{}, gated, read); got.Reason != "PR is blocked for a reason other than required review" {
		t.Fatal(got)
	}
}

func TestApprovalChecksGreenAtFromNonGateChecks(t *testing.T) {
	buildDone := strings.Replace(requiredBuildGreen, `"startedAt":"2026-12-01T09:00:00Z"`, `"startedAt":"2026-12-01T09:00:00Z","completedAt":"2026-12-01T09:05:00Z"`, 1)
	lintPending := `{"__typename":"CheckRun","name":"lint","status":"IN_PROGRESS","conclusion":"","startedAt":"2026-12-01T09:01:00Z","isRequired":false,"checkSuite":{"workflowRun":{"databaseId":2,"workflow":{"name":"CI"}}}}`
	verifyStatus := `{"__typename":"StatusContext","context":"verify","state":"SUCCESS","createdAt":"2026-12-01T09:07:00Z","isRequired":true}`
	approvalCountLate := strings.Replace(strings.Replace(approvalCountStatus, `"PENDING"`, `"SUCCESS"`, 1), "09:00:00Z", "10:00:00Z", 1)
	greenAt := func(minute int) time.Time { return time.Date(2026, 12, 1, 9, minute, 0, 0, time.UTC) }
	for _, test := range []struct {
		name           string
		approvalChecks []string
		checks         []string
		want           time.Time
	}{
		{name: "gates pending", approvalChecks: foundationApprovalChecks, checks: []string{buildDone, approvalCountStatus, requiredReviewState}, want: greenAt(5)},
		{name: "latest non-gate completion", approvalChecks: foundationApprovalChecks, checks: []string{buildDone, verifyStatus, approvalCountStatus}, want: greenAt(7)},
		{name: "optional pending ignored when required checks exist", approvalChecks: foundationApprovalChecks, checks: []string{buildDone, lintPending, approvalCountStatus}, want: greenAt(5)},
		{name: "gate completion ignored", approvalChecks: foundationApprovalChecks, checks: []string{buildDone, approvalCountLate, requiredReviewState}, want: greenAt(5)},
		{name: "non-gate pending", approvalChecks: foundationApprovalChecks, checks: []string{strings.Replace(buildDone, `"COMPLETED"`, `"IN_PROGRESS"`, 1), approvalCountStatus}},
		{name: "unset leaves green time alone", checks: []string{buildDone, approvalCountStatus, requiredReviewState}},
		{name: "unset all green leaves green time alone", checks: []string{buildDone}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := readApprovalSnapshot(t, test.approvalChecks, test.checks...)
			if !snap.ChecksGreenAt.Equal(test.want) {
				t.Fatalf("checks green at %s, want %s", snap.ChecksGreenAt, test.want)
			}
		})
	}
	snap := readApprovalSnapshot(t, foundationApprovalChecks, buildDone, approvalCountStatus, requiredReviewState)
	if reach := humanReviewReach(flow.DefaultReviewSettings(), snap, &Activity{HeadSHA: "aaa"}); !reach.Equal(greenAt(5)) {
		t.Fatalf("human review reach %s, want the non-gate green time", reach)
	}
}

func TestApprovalChecksRefuseConversationBlockedHumanReview(t *testing.T) {
	settings := flow.DefaultReviewSettings()
	const blocked = "PR is blocked for a reason other than required review"
	thread := func(resolved bool) []Thread {
		return []Thread{{ID: "thread", Resolved: resolved, Comments: []Comment{{ID: "c", Author: Author{Login: "rev"}, CreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}}}}
	}
	for _, test := range []struct {
		name     string
		decision string
		threads  []Thread
		refused  bool
	}{
		{name: "unresolved conversation", decision: "APPROVED", threads: thread(false), refused: true},
		{name: "unresolved conversation without a review decision", threads: thread(false), refused: true},
		{name: "resolved conversation", decision: "APPROVED", threads: thread(true)},
		{name: "no conversations", decision: "APPROVED"},
		{name: "review required explains the block", decision: "REVIEW_REQUIRED", threads: thread(false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := readApprovalSnapshot(t, foundationApprovalChecks, requiredBuildGreen, approvalCountStatus, requiredReviewState)
			snap.ReviewDecision = test.decision
			read := &ActivityRead{Activity: &Activity{HeadSHA: "aaa", ReviewDecision: test.decision, Threads: test.threads}}
			got := HumanReviewReadiness(settings, flow.MergeSettings{}, snap, read)
			if refused := got.Readiness == ReadinessNotReady && got.Reason == blocked; refused != test.refused {
				t.Fatalf("readiness %v %q, refused want %t", got.Readiness, got.Reason, test.refused)
			}
		})
	}
}
