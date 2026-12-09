package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMergeSnapshot(t *testing.T) {
	data := `{"number":7,"headRefOid":"aaa","state":"OPEN","mergeable":"MERGEABLE","mergeStateStatus":"BEHIND","statusCheckRollup":[
	{"__typename":"CheckRun","name":"test","workflowName":"CI","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-11-29T01:00:00Z"},
	{"__typename":"CheckRun","name":"external","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-11-29T02:00:00Z"},
	{"__typename":"StatusContext","context":"policy","state":"FAILURE"},
	{"__typename":"CheckRun","name":"old","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-11-29T01:00:00Z"},
	{"__typename":"CheckRun","name":"old","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-11-29T03:00:00Z"}]}`
	snap, err := ParsePRList("acme/app", []byte("["+data+"]"))
	if err != nil {
		t.Fatal(err)
	}
	if !snap.behind() || snap.HeadChecks != ChecksFailure || !snap.FailedAt.Equal(time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)) || !slices.Equal(snap.Unrerunnable, []string{"external", "policy"}) {
		t.Fatal(snap)
	}
	pr, err := ParsePR("acme/app", []byte(data))
	if err != nil || !pr.Snapshot.behind() {
		t.Fatal(pr, err)
	}
}

func TestMergeReadinessMatrix(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*Snapshot)
		want Readiness
	}{
		{"unknown mergeability", func(snap *Snapshot) { snap.Mergeable = "UNKNOWN" }, ReadinessUnknown},
		{"unknown with failed checks", func(snap *Snapshot) { snap.Mergeable, snap.HeadChecks = "UNKNOWN", ChecksFailure }, ReadinessNotReady},
		{"unknown with pending checks", func(snap *Snapshot) { snap.Mergeable, snap.HeadChecks = "UNKNOWN", ChecksPending }, ReadinessNotReady},
		{"unknown draft", func(snap *Snapshot) { snap.Mergeable, snap.Draft = "UNKNOWN", true }, ReadinessNotReady},
		{"unknown conflict", func(snap *Snapshot) { snap.Mergeable, snap.MergeState = "UNKNOWN", "DIRTY" }, ReadinessNotReady},
		{"unknown blocked", func(snap *Snapshot) { snap.Mergeable, snap.MergeState = "UNKNOWN", "BLOCKED" }, ReadinessNotReady},
		{"unknown with changes", func(snap *Snapshot) { snap.Mergeable, snap.Reviews[0].State = "UNKNOWN", ReviewChangesRequested }, ReadinessNotReady},
		{"unknown with stale approval", func(snap *Snapshot) { snap.Mergeable, snap.Reviews[0].CommitSHA = "UNKNOWN", "stale" }, ReadinessNotReady},
		{"incomplete", func(snap *Snapshot) { snap.ReviewsIncomplete = true }, ReadinessUnknown},
		{"missing decision", func(snap *Snapshot) { snap.ReviewDecisionUnknown = true }, ReadinessUnknown},
		{"review required", func(snap *Snapshot) { snap.ReviewDecision = "REVIEW_REQUIRED" }, ReadinessNotReady},
		{"changes requested decision", func(snap *Snapshot) { snap.ReviewDecision = "CHANGES_REQUESTED" }, ReadinessNotReady},
		{"incomplete with checks failure", func(snap *Snapshot) { snap.ReviewsIncomplete, snap.HeadChecks = true, ChecksFailure }, ReadinessNotReady},
		{"unavailable merge state", func(snap *Snapshot) { snap.MergeState = "" }, ReadinessNotReady},
		{"not mergeable", func(snap *Snapshot) { snap.Mergeable = "" }, ReadinessNotReady},
		{"clean", func(*Snapshot) {}, ReadinessReady},
		{"hooks", func(snap *Snapshot) { snap.MergeState = "HAS_HOOKS" }, ReadinessReady},
		{"unstable", func(snap *Snapshot) { snap.MergeState = "UNSTABLE" }, ReadinessReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := Snapshot{State: PROpen, HeadSHA: "head", HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN",
				Reviews: []Review{{Author: "pat", State: ReviewApproved, CommitSHA: "head"}}}
			test.edit(&snap)
			result := snap.mergeReadiness(nil)
			if result.Readiness != test.want || snap.readyToMerge(nil) != (test.want == ReadinessReady) {
				t.Fatal(result, test.want)
			}
		})
	}
}

func TestMergeReconcile(t *testing.T) {
	for _, test := range []struct {
		name                                    string
		status                                  flow.SliceStatus
		mergeable, state, conflict, behind, red string
		checks                                  Checks
		draft                                   bool
		want                                    []string
		reason                                  string
	}{
		{"conflict", flow.SliceInReview, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksFailure, false, []string{"pr-rework"}, flow.ResumeConflictsWithBase},
		{"submitted conflict", flow.SliceSubmitted, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksNone, false, []string{"pr-opened", "pr-rework"}, flow.ResumeConflictsWithBase},
		{"open conflict without checks", flow.SlicePROpen, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksNone, false, []string{"pr-rework"}, flow.ResumeConflictsWithBase},
		{"queued conflict", flow.SliceQueued, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksNone, false, nil, ""},
		{"running conflict", flow.SliceRunning, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksNone, false, nil, ""},
		{"conflict after approval", flow.SliceApproved, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksSuccess, false, []string{"pr-rework"}, flow.ResumeConflictsWithBase},
		{"ignore", flow.SliceApproved, "CONFLICTING", "DIRTY", "ignore", "update", "rerun_then_rework", ChecksSuccess, false, nil, ""},
		{"draft", flow.SliceApproved, "CONFLICTING", "DIRTY", "rework", "update", "rerun_then_rework", ChecksSuccess, true, nil, ""},
		{"behind rework", flow.SliceInReview, "MERGEABLE", "BEHIND", "rework", "rework", "rerun_then_rework", ChecksSuccess, false, []string{"pr-rework"}, flow.ResumeBehindBase},
		{"behind update", flow.SliceApproved, "MERGEABLE", "BEHIND", "rework", "update", "rerun_then_rework", ChecksSuccess, false, nil, ""},
		{"red", flow.SliceApproved, "MERGEABLE", "UNSTABLE", "rework", "update", "rerun_then_rework", ChecksFailure, false, []string{"checks"}, ""},
		{"red rework", flow.SliceApproved, "MERGEABLE", "UNSTABLE", "rework", "update", "rework", ChecksFailure, false, []string{"checks", "pr-rework"}, flow.ResumeChecksFailedAfterApproval},
		{"unknown", flow.SliceApproved, "UNKNOWN", "BEHIND", "rework", "rework", "rework", ChecksFailure, false, []string{"checks"}, ""},
		{"blocked", flow.SliceApproved, "MERGEABLE", "BLOCKED", "rework", "rework", "rework", ChecksSuccess, false, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			sl := inReview("aaa")
			sl.Status = test.status
			if sl.Status == flow.SliceSubmitted {
				sl.PR = nil
			} else if sl.Status == flow.SlicePROpen {
				sl.PR.ChecksRecorded, sl.PR.ChecksGreen = false, false
			}
			if sl.Status == flow.SliceApproved {
				sl.PR.ApprovedSHA = "aaa"
			}
			snap := open("aaa", test.checks)
			snap.Mergeable, snap.MergeState, snap.Draft = test.mergeable, test.state, test.draft
			settings := flow.MergeSettings{OnConflict: test.conflict, OnBehind: test.behind, OnRedAfterApproval: test.red}
			actions, notes := ReconcileWith(sl, snap, settings)
			if !slices.Equal(events(actions), test.want) {
				t.Fatal(actions, notes)
			}
			if test.reason != "" {
				last := actions[len(actions)-1]
				if last.Request.Reason != test.reason {
					t.Fatal(last)
				}
				sl.Version++
				again, _ := ReconcileWith(sl, snap, settings)
				versioned := again[len(again)-1].RequestID != last.RequestID
				if versioned != (test.reason == flow.ResumeChecksFailedAfterApproval) {
					t.Fatalf("unexpected request ID behavior for %s: %q then %q", test.reason, last.RequestID, again[len(again)-1].RequestID)
				}
			}
			if test.mergeable == "UNKNOWN" && !strings.Contains(strings.Join(notes, " "), "still computing") {
				t.Fatal(notes)
			}
		})
	}
}

func TestMergeReconcileApprovedChecksRecovery(t *testing.T) {
	sl := inReview("aaa")
	sl.Status, sl.PR.ApprovedSHA = flow.SliceApproved, "aaa"
	sl.PR.ChecksGreen = false
	snap := open("aaa", ChecksFailure)
	for _, test := range []struct {
		name   string
		checks Checks
		want   []string
	}{
		{"unchanged failure", ChecksFailure, nil},
		{"recovered checks", ChecksSuccess, []string{"checks"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap.HeadChecks = test.checks
			actions, notes := Reconcile(sl, snap)
			if !slices.Equal(events(actions), test.want) || len(notes) != 0 {
				t.Fatal(actions, notes)
			}
			if len(actions) > 0 && !actions[0].Request.Success {
				t.Fatal(actions)
			}
		})
	}
}

func TestGHMergeActions(t *testing.T) {
	var calls []string
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[2] == "GET" {
			return []byte(`{"total_count":2,"workflow_runs":[{"id":12,"status":"completed","conclusion":"failure"},{"id":13,"status":"completed","conclusion":"success"}]}`), nil
		}
		return nil, nil
	}}
	head := strings.Repeat("a", 40)
	if outcome, err := gh.UpdateBranch(t.Context(), "acme/app", 7, head); err != nil || outcome.Status != "accepted" {
		t.Fatal(outcome, err)
	}
	if err := gh.RerunFailedChecks(t.Context(), "acme/app", "aaa", RerunScope{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"api -X PUT repos/acme/app/pulls/7/update-branch -f expected_head_sha=" + head, "api -X GET repos/acme/app/actions/runs -f head_sha=aaa -f per_page=100", "api -X POST repos/acme/app/actions/runs/12/rerun-failed-jobs"}
	if !slices.Equal(calls, want) {
		t.Fatal(calls)
	}
}

func TestGHUpdateBranchOutcomes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nif [ -z \"$GH_FIXTURE_ERROR\" ]; then printf '{\"message\":\"Updating pull request branch.\"}'; exit 0; fi\nprintf '%s\\n' \"$GH_FIXTURE_ERROR\" >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, stderr, want string }{
		{"202", "", "accepted"},
		{"422", "gh: Head sha was modified (HTTP 422)", "refused"},
		{"403 permission", "gh: Resource not accessible by integration (HTTP 403)", "forbidden"},
		{"403 primary limit", "gh: API rate limit exceeded (HTTP 403)", "unknown"},
		{"403 secondary limit", "gh: You have exceeded a secondary rate limit (HTTP 403)", "unknown"},
		{"429", "gh: Too many requests (HTTP 429)", "unknown"},
		{"503", "gh: Service unavailable (HTTP 503)", "unknown"},
		{"transport", "connection reset by peer", "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GH_FIXTURE_ERROR", test.stderr)
			outcome, err := (GH{}).UpdateBranch(t.Context(), "acme/app", 7, strings.Repeat("a", 40))
			if err != nil || outcome.Status != test.want || !strings.Contains(outcome.Message, test.stderr) {
				t.Fatal(outcome, err)
			}
		})
	}
}

func TestGHBaseHead(t *testing.T) {
	const pulls = "repos/acme/app/pulls/7"
	const refs = "repos/acme/app/git/ref/heads/"
	stale, live := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := func(ref string) string { return fmt.Sprintf(`{"base":{"ref":%q,"sha":%q}}`, ref, stale) }
	tip := fmt.Sprintf(`{"object":{"sha":%q}}`, live)
	failure := errors.New("GitHub API unavailable")
	for _, test := range []struct {
		name, pr, path, ref, want string
		prErr, refErr             error
	}{
		{name: "live tip", pr: pr("main"), path: "main", ref: tip, want: live},
		{name: "escaped branch", pr: pr("release/a#%"), path: "release/a%23%25", ref: tip, want: live},
		{name: "PR error", pr: pr("main"), prErr: failure},
		{name: "malformed PR", pr: `{`},
		{name: "missing ref", pr: fmt.Sprintf(`{"base":{"sha":%q}}`, stale)},
		{name: "ref error", pr: pr("main"), path: "main", ref: tip, refErr: failure},
		{name: "malformed ref", pr: pr("main"), path: "main", ref: `{`},
		{name: "null ref", pr: pr("main"), path: "main", ref: `null`},
		{name: "ref array", pr: pr("main"), path: "main", ref: `[` + tip + `]`},
		{name: "missing SHA", pr: pr("main"), path: "main", ref: `{"object":{}}`},
		{name: "short SHA", pr: pr("main"), path: "main", ref: `{"object":{"sha":"1234"}}`},
		{name: "non-hex SHA", pr: pr("main"), path: "main", ref: fmt.Sprintf(`{"object":{"sha":%q}}`, strings.Repeat("z", 40))},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls [][]string
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls = append(calls, args)
				if len(calls) == 1 {
					return []byte(test.pr), test.prErr
				}
				return []byte(test.ref), test.refErr
			}}
			got, err := gh.BaseHead(t.Context(), "acme/app", 7)
			if got != test.want || (err != nil) != (test.want == "") {
				t.Fatalf("BaseHead = %q, %v; want %q", got, err, test.want)
			}
			wantCalls := [][]string{{"api", pulls}}
			if test.path != "" {
				wantCalls = append(wantCalls, []string{"api", refs + test.path})
			}
			if !slices.EqualFunc(calls, wantCalls, slices.Equal[[]string]) {
				t.Fatalf("calls = %v, want %v", calls, wantCalls)
			}
		})
	}
	for _, invalid := range []string{"", " main", "main\t", "release/\u00a0main", "main\u007f", "/main", "main/", "release//main", ".", "..", "release/./main", "release/../main"} {
		t.Run(fmt.Sprintf("invalid %q", invalid), func(t *testing.T) {
			calls := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if !slices.Equal(args, []string{"api", pulls}) {
					t.Fatalf("unexpected call: %v", args)
				}
				data, err := json.Marshal(map[string]any{"base": map[string]string{"ref": invalid, "sha": stale}})
				return data, err
			}}
			if got, err := gh.BaseHead(t.Context(), "acme/app", 7); got != "" || err == nil || calls != 1 {
				t.Fatalf("BaseHead = %q, %v after %d calls", got, err, calls)
			}
		})
	}
}

func TestMergeStepResolvedBranchUpdate(t *testing.T) {
	sl := inReview("aaa")
	sl.Status, sl.PR.ApprovedSHA = flow.SliceApproved, "aaa"
	sl.BranchUpdates = 1
	sl.BranchUpdate = &flow.HeadAttempt{HeadSHA: "aaa", BaseSHA: "base-1", Seq: 1, At: t0, Resolved: true}
	snap := open("aaa", ChecksSuccess)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	for _, base := range []string{"", "base-1", "base-2"} {
		step := MergeStep(sl, snap, flow.DefaultMergeSettings(), t0.Add(AttemptGrace), func() string { return base })
		if base == "base-2" {
			if step.Kind != "update" || step.Base != base || step.Attempt != 2 {
				t.Fatal(step)
			}
		} else if step.Kind != "wait" || !strings.Contains(step.Detail, "already failed") {
			t.Fatal(step)
		}
	}
}

func TestGHBaseWorkflowChanges(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	type file struct {
		Name     string `json:"filename"`
		Previous string `json:"previous_filename,omitempty"`
	}
	for _, test := range []struct {
		name              string
		files             []file
		changed, complete bool
	}{
		{"workflow", []file{{Name: ".github/workflows/checks.yml"}}, true, true},
		{"renamed from workflows", []file{{Name: "checks.yml", Previous: ".github/workflows/checks.yml"}}, true, true},
		{"no workflow", []file{{Name: ".github/config.yml"}}, false, true},
		{"capped", slices.Repeat([]file{{Name: "README.md"}}, 300), false, false},
		{"missing files", nil, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if !slices.Equal(args, []string{"api", "repos/acme/app/compare/" + head + "..." + base}) {
					t.Fatal(args)
				}
				return json.Marshal(map[string]any{"files": test.files})
			}}
			changed, complete, err := gh.BaseWorkflowChanges(t.Context(), "acme/app", head, base)
			if err != nil || changed != test.changed || complete != test.complete {
				t.Fatal(changed, complete, err)
			}
		})
	}
}

func TestGHRerunFailedChecksErrors(t *testing.T) {
	for _, test := range []struct {
		name, response, wantError string
		wantPosts                 int
	}{
		{"incomplete", `{"total_count":2,"workflow_runs":[{"id":12,"status":"completed","conclusion":"failure"}]}`, "incomplete GitHub Actions run list", 0},
		{"no failures", `{"total_count":4,"workflow_runs":[{"id":12,"status":"completed","conclusion":"success"},{"id":13,"status":"completed","conclusion":"neutral"},{"id":14,"status":"completed","conclusion":"skipped"},{"id":15,"status":"in_progress","conclusion":""}]}`, "no failed GitHub Actions run on aaa to re-run", 0},
		{"post fails", `{"total_count":2,"workflow_runs":[{"id":12,"status":"completed","conclusion":"failure"},{"id":13,"status":"completed","conclusion":"failure"}]}`, "permission denied", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			posts := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if args[2] == "GET" {
					return []byte(test.response), nil
				}
				posts++
				if !slices.Equal(args, []string{"api", "-X", "POST", "repos/acme/app/actions/runs/12/rerun-failed-jobs"}) {
					t.Fatal(args)
				}
				return nil, errors.New("permission denied")
			}}
			if err := gh.RerunFailedChecks(t.Context(), "acme/app", "aaa", RerunScope{}); err == nil || err.Error() != test.wantError || posts != test.wantPosts {
				t.Fatal(err, posts)
			}
		})
	}
}

func TestMergeStepGraceAndPrecedence(t *testing.T) {
	settings := flow.DefaultMergeSettings()
	resolveBase := func() string { return "" }
	sl := inReview("aaa")
	sl.Status, sl.PR.ApprovedSHA = flow.SliceApproved, "aaa"
	snap := open("aaa", ChecksSuccess)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "update" {
		t.Fatal(step)
	}
	sl.BranchUpdate = &flow.HeadAttempt{HeadSHA: "aaa", At: t0}
	if step := MergeStep(sl, snap, settings, t0.Add(AttemptGrace-time.Second), resolveBase); step.Kind != "wait" {
		t.Fatal(step)
	}
	if step := MergeStep(sl, snap, settings, t0.Add(AttemptGrace), resolveBase); step.Reason != flow.ResumeBranchUpdateFailed {
		t.Fatal(step)
	}
	snap.HeadChecks, snap.FailedAt = ChecksFailure, t0
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "rerun" {
		t.Fatal(step)
	}
	snap.Unrerunnable = []string{"policy"}
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "rework" || !step.RecordRerun {
		t.Fatal(step)
	}
	snap.Unrerunnable = nil
	sl.ChecksRerun = &flow.HeadAttempt{HeadSHA: "aaa", At: t0, FailedAt: t0}
	if step := MergeStep(sl, snap, settings, t0.Add(AttemptGrace-time.Second), resolveBase); step.Kind != "wait" {
		t.Fatal(step)
	}
	if step := MergeStep(sl, snap, settings, t0.Add(AttemptGrace), resolveBase); step.Reason != flow.ResumeChecksFailedAfterApproval || step.RecordRerun {
		t.Fatal(step)
	}
	snap.FailedAt = t0.Add(time.Second)
	if step := MergeStep(sl, snap, settings, t0.Add(time.Second), resolveBase); step.Reason != flow.ResumeChecksFailedAfterApproval {
		t.Fatal(step)
	}
	snap.Mergeable = "CONFLICTING"
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "" {
		t.Fatal(step)
	}
	settings.OnConflict = "ignore"
	sl.ChecksRerun = nil
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "rerun" {
		t.Fatal(step)
	}
	settings.OnConflict = "rework"
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	snap.HeadSHA, sl.PR.HeadSHA, sl.PR.ApprovedSHA = "bbb", "bbb", "bbb"
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "rerun" {
		t.Fatal(step)
	}
	snap.HeadChecks = ChecksSuccess
	if step := MergeStep(sl, snap, settings, t0, resolveBase); step.Kind != "update" {
		t.Fatal(step)
	}
}

func TestConflictClearingAppliesBehindPolicyAndLifecyclePhase(t *testing.T) {
	sl := inReview("A")
	sl.Status, sl.Rework, sl.ReworkReason, sl.FailedHead = flow.SliceStalled, true, flow.ResumeConflictsWithBase, "A"
	snap := open("B", ChecksSuccess)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	settings := flow.DefaultMergeSettings()
	settings.OnBehind = "rework"
	actions, _ := reconcileInPhase(sl, snap, settings, flow.DefaultReviewSettings(), false, phaseLifecycle)
	if len(actions) != 2 || actions[0].Event != "rework-cleared" || actions[1].Event != "pr-rework" || actions[1].Request.Reason != flow.ResumeBehindBase {
		t.Fatal(actions)
	}
	verdicts, _ := reconcileInPhase(sl, snap, settings, flow.DefaultReviewSettings(), false, phaseVerdicts)
	if len(verdicts) != 0 {
		t.Fatal(verdicts)
	}
}
