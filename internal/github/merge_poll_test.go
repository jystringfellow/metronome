package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type fakeMerges struct {
	updates, reruns   int
	err               error
	calls             []string
	scopes            []github.RerunScope
	base              string
	baseErr           error
	baseReads         int
	outcome           github.UpdateOutcome
	workflowChanged   bool
	compareIncomplete bool
	compareErr        error
	compares          []string
}

func (fake *fakeMerges) UpdateBranch(_ context.Context, repo string, number int, head string) (github.UpdateOutcome, error) {
	fake.updates++
	fake.calls = append(fake.calls, fmt.Sprintf("update %s#%d %s", repo, number, head))
	if fake.outcome.Status == "" {
		return github.UpdateOutcome{Status: "accepted"}, fake.err
	}
	return fake.outcome, fake.err
}
func (fake *fakeMerges) BaseHead(context.Context, string, int) (string, error) {
	fake.baseReads++
	return fake.base, fake.baseErr
}
func (fake *fakeMerges) BaseWorkflowChanges(_ context.Context, repo, head, base string) (bool, bool, error) {
	fake.compares = append(fake.compares, repo+" "+head+"..."+base)
	return fake.workflowChanged, !fake.compareIncomplete, fake.compareErr
}
func (fake *fakeMerges) RerunFailedChecks(_ context.Context, repo, head string, scope github.RerunScope) error {
	fake.reruns++
	fake.scopes = append(fake.scopes, scope)
	fake.calls = append(fake.calls, "rerun "+repo+" "+head)
	return fake.err
}

func pollMerge(t *testing.T, poller github.Poller) github.PollResult {
	t.Helper()
	res, err := poller.Once(t.Context())
	if err != nil || len(res.Errors) > 0 {
		t.Fatal(res, err)
	}
	return res
}

func wantMergeRework(t *testing.T, eng *flow.Engine, reason, detail string) {
	t.Helper()
	current := slice(t, eng)
	if current.Status != flow.SliceQueued || current.ReworkReason != reason || current.Resume != reason || current.FailedHead != "aaa" || current.PR.ApprovedSHA != "" {
		t.Fatal(current)
	}
	count := 0
	for _, event := range eng.EventsAfter(0, 0) {
		if event.Type != flow.EvPRReworkRequested {
			continue
		}
		count++
		var data struct {
			Reason string `json:"reason"`
			Detail string `json:"detail"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Reason != reason || data.Detail != detail {
			t.Fatalf("rework event = %+v, want reason %q, detail %q", data, reason, detail)
		}
	}
	if count != 1 {
		t.Fatalf("rework events = %d, want one", count)
	}
}

func TestPollMergePolicies(t *testing.T) {
	for _, tc := range []struct {
		name, mergeable, state, policy, reason, detail string
		red, fail, external                            bool
		updates, reruns                                int
	}{
		{name: "conflict", mergeable: "CONFLICTING", state: "DIRTY", reason: flow.ResumeConflictsWithBase},
		{name: "ignore conflict", mergeable: "CONFLICTING", state: "DIRTY", policy: "ignore"},
		{name: "ignore conflict with red checks", mergeable: "CONFLICTING", state: "DIRTY", policy: "ignore", red: true, reruns: 1},
		{name: "behind update", mergeable: "MERGEABLE", state: "BEHIND", updates: 1},
		{name: "behind update failure", mergeable: "MERGEABLE", state: "BEHIND", updates: 1, fail: true, reason: flow.ResumeBranchUpdateFailed, detail: "permission denied [redacted]"},
		{name: "behind rework", mergeable: "MERGEABLE", state: "BEHIND", policy: "rework", reason: flow.ResumeBehindBase},
		{name: "behind ignore", mergeable: "MERGEABLE", state: "BEHIND", policy: "ignore"},
		{name: "red rework", mergeable: "MERGEABLE", state: "UNSTABLE", policy: "rework", red: true, reason: flow.ResumeChecksFailedAfterApproval},
		{name: "red rerun", mergeable: "MERGEABLE", state: "UNSTABLE", red: true, reruns: 1},
		{name: "red before behind", mergeable: "MERGEABLE", state: "BEHIND", red: true, reruns: 1},
		{name: "red rerun failure", mergeable: "MERGEABLE", state: "UNSTABLE", red: true, reruns: 1, fail: true, reason: flow.ResumeChecksFailedAfterApproval, detail: "permission denied [redacted]"},
		{name: "external failure", mergeable: "MERGEABLE", state: "UNSTABLE", red: true, external: true, reason: flow.ResumeChecksFailedAfterApproval, detail: "re-run not possible: policy are not GitHub Actions runs"},
		{name: "unknown", mergeable: "UNKNOWN", state: "BEHIND", red: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			if tc.policy != "" {
				var partial flow.PartialMergeSettings
				switch {
				case tc.mergeable == "CONFLICTING":
					partial.OnConflict = &tc.policy
				case tc.red:
					partial.OnRedAfterApproval = &tc.policy
				case tc.state == "BEHIND":
					partial.OnBehind = &tc.policy
				default:
					partial.OnConflict = &tc.policy
				}
				result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", partial)
				must(t, result, err)
			}
			snap.Mergeable, snap.MergeState = tc.mergeable, tc.state
			clock := time.Now()
			if tc.red {
				snap.HeadChecks = github.ChecksFailure
				snap.FailedAt = clock
			}
			if tc.external {
				snap.Unrerunnable = []string{"policy"}
			}
			merges := &fakeMerges{}
			if tc.fail {
				merges.err = errors.New("permission denied\n" + "ghs_" + strings.Repeat("a", 20))
			}
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Now: func() time.Time { return clock }, Reviews: settledReviews(snap)}
			poll := func() github.PollResult {
				return pollMerge(t, poller)
			}
			poll()
			wantRecorded(t, poll())
			if merges.updates != tc.updates || merges.reruns != tc.reruns {
				t.Fatal(merges)
			}
			if tc.red && merges.baseReads != 0 {
				t.Fatal("red-after-approval read the base", merges.baseReads)
			}
			current := slice(t, eng)
			if tc.reason != "" {
				wantMergeRework(t, eng, tc.reason, tc.detail)
				return
			}
			if current.Status != flow.SliceApproved {
				t.Fatal(current)
			}
			if tc.mergeable == "UNKNOWN" {
				snap.Mergeable, snap.MergeState = "CONFLICTING", "DIRTY"
				wantRecorded(t, poll(), "pr-rework")
				wantRecorded(t, poll())
				wantMergeRework(t, eng, flow.ResumeConflictsWithBase, "")
				if len(merges.calls) != 0 {
					t.Fatal(merges.calls)
				}
			}
			if tc.updates == 1 {
				if !slices.Equal(merges.calls, []string{"update acme/app#7 aaa"}) {
					t.Fatal(merges.calls)
				}
				snap.HeadSHA, snap.MergeState = "bbb", "CLEAN"
				poll()
				if got := slice(t, eng); got.Status != flow.SliceInReview || got.PR.ApprovedSHA != "" {
					t.Fatal(got)
				}
				snap.MergeState = "BEHIND"
				wantRecorded(t, poll())
				result, err := eng.PRApproved(t.Context(), "github", "", "I1.1", "bbb", "rev")
				must(t, result, err)
				wantRecorded(t, poll(), "branch-update")
				wantRecorded(t, poll())
				if !slices.Equal(merges.calls, []string{"update acme/app#7 aaa", "update acme/app#7 bbb"}) {
					t.Fatal(merges.calls)
				}
			}
			if tc.reruns == 1 {
				if !slices.Equal(merges.calls, []string{"rerun acme/app aaa"}) {
					t.Fatal(merges.calls)
				}
				snap.HeadChecks = github.ChecksPending
				poll()
				snap.HeadChecks = github.ChecksSuccess
				poll()
				if got := slice(t, eng); got.Status != flow.SliceApproved || !got.PR.ChecksGreen {
					t.Fatal(got)
				}
				snap.HeadChecks = github.ChecksFailure
				snap.FailedAt = clock.Add(time.Minute)
				poll()
				if got := slice(t, eng); got.Status != flow.SliceQueued || got.ReworkReason != flow.ResumeChecksFailedAfterApproval || merges.reruns != 1 {
					t.Fatal(got, merges)
				}
			}
		})
	}
}

func mergePollClient(eng *flow.Engine) *api.Client {
	return &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}
}

type checksPollFixture struct {
	now           time.Time
	rollup, nodes string
	response      []byte
	unavailable   bool
	approved      bool
	engine        *flow.Engine
	merges        *fakeMerges
	poller        github.Poller
}

const buildFailureAt = "2026-12-01T09:00:00Z"
const lintFailureAt = "2026-12-01T09:01:00Z"

func newChecksPollFixture(t *testing.T) *checksPollFixture {
	t.Helper()
	fixture := &checksPollFixture{now: time.Date(2026, 12, 1, 9, 2, 0, 0, time.UTC), merges: &fakeMerges{}}
	now := func() time.Time { return fixture.now }
	var err error
	fixture.engine, err = flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), now)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, fixture.engine)
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch args[1] {
		case "list":
			var reviews string
			if fixture.approved {
				reviews = `{"id":"review-1","author":{"login":"rev"},"state":"APPROVED","commit":{"oid":"aaa"}}`
			}
			return fmt.Appendf(nil, `[{"number":7,"reviewDecision":"","headRefOid":"aaa","state":"OPEN","mergeable":"MERGEABLE","mergeStateStatus":"UNSTABLE","statusCheckRollup":[%s],"reviews":[%s]}]`, fixture.rollup, reviews), nil
		case "graphql":
			if fixture.unavailable {
				return nil, fmt.Errorf("read failed: ghs_%s\n", strings.Repeat("x", 36))
			}
			if fixture.response != nil {
				return fixture.response, nil
			}
			return requiredNodesPage("aaa", fixture.nodes), nil
		default:
			t.Fatalf("unexpected gh args %q", args)
			return nil, nil
		}
	}}
	source := struct {
		branchOnlySource
		github.RequiredCheckReader
	}{branchOnlySource{gh}, gh}
	fixture.poller = github.Poller{Client: mergePollClient(fixture.engine), Source: source, Merges: fixture.merges, Now: now,
		Reviews: settledReviews(&github.Snapshot{HeadSHA: "aaa"})}
	return fixture
}

func (fixture *checksPollFixture) checks(buildResult, buildTime string) {
	check := func(name, result, started string, id int64, required bool) (string, string) {
		fields := fmt.Sprintf(`"__typename":"CheckRun","name":%q,"status":"COMPLETED","conclusion":%q,"startedAt":%q`, name, result, started)
		return `{` + fields + `,"workflowName":"CI"}`, fmt.Sprintf(`{%s,"isRequired":%t,"checkSuite":{"workflowRun":{"databaseId":%d,"workflow":{"name":"CI"}}}}`, fields, required, id)
	}
	build, buildNode := check("build", buildResult, buildTime, 47120291675, true)
	lint, lintNode := check("lint", "FAILURE", lintFailureAt, 2, false)
	fixture.rollup, fixture.nodes = build+","+lint, buildNode+","+lintNode
}

func (fixture *checksPollFixture) approve(t *testing.T) {
	t.Helper()
	result, err := fixture.engine.PRApproved(t.Context(), "github", "approve", "I1.1", "aaa", "rev")
	must(t, result, err)
	fixture.approved = true
}

func TestPollOptionalCheckDoesNotBlockReviewOrMerge(t *testing.T) {
	fixture := newChecksPollFixture(t)
	fixture.checks("SUCCESS", buildFailureAt)
	open := pollMerge(t, fixture.poller)
	wantRecorded(t, open, "pr-opened", "checks", "ready-for-review")
	if !open.Recorded[1].Request.Success || !strings.Contains(strings.Join(open.Notes, "\n"), "lint") || fixture.merges.reruns != 0 {
		t.Fatal(open, fixture.merges)
	}
	fixture.approve(t)
	approved := pollMerge(t, fixture.poller)
	wantRecorded(t, approved, "merge-ready")
	var current flow.Slice
	fixture.engine.View(func(state *flow.State) { current = state.SliceView("I1.1") })
	if current.MergeAsk == nil || fixture.merges.reruns != 0 {
		t.Fatal(current, fixture.merges)
	}
	wantRecorded(t, pollMerge(t, fixture.poller))
}

func TestPollRequiredCheckRerunModeSwitch(t *testing.T) {
	for _, scopedFirst := range []bool{true, false} {
		for _, fresh := range []bool{true, false} {
			t.Run(fmt.Sprintf("scopedFirst=%t/fresh=%t", scopedFirst, fresh), func(t *testing.T) {
				fixture := newChecksPollFixture(t)
				fixture.checks("SUCCESS", buildFailureAt)
				pollMerge(t, fixture.poller)
				fixture.approve(t)
				fixture.checks("FAILURE", buildFailureAt)
				fixture.unavailable = !scopedFirst
				first := pollMerge(t, fixture.poller)
				wantRecorded(t, first, "checks", "checks-rerun")
				current := slice(t, fixture.engine)
				if current.ChecksRerun == nil || current.ChecksRerun.FailedAt.Format(time.RFC3339) != lintFailureAt || len(fixture.merges.scopes) != 1 || fixture.merges.scopes[0].Scoped != scopedFirst {
					t.Fatal(current.ChecksRerun, fixture.merges.scopes)
				}
				fixture.unavailable = scopedFirst
				fixture.now = fixture.now.Add(time.Second)
				second := pollMerge(t, fixture.poller)
				wantRecorded(t, second)
				if !strings.Contains(strings.Join(second.Notes, "\n"), "waiting for re-run result") {
					t.Fatal(second)
				}
				detail := "re-run reported no new result within 15m"
				if fresh {
					fixture.checks("FAILURE", fixture.now.Format(time.RFC3339))
					detail = "failed again after re-run"
				} else {
					fixture.now = current.ChecksRerun.At.Add(github.AttemptGrace)
				}
				wantRecorded(t, pollMerge(t, fixture.poller), "pr-rework")
				wantMergeRework(t, fixture.engine, flow.ResumeChecksFailedAfterApproval, detail)
				if fixture.merges.reruns != 1 {
					t.Fatal(fixture.merges)
				}
			})
		}
	}
}

func TestPollRecoversApprovalAfterOptionalFailureInFallback(t *testing.T) {
	fixture := newChecksPollFixture(t)
	fixture.checks("SUCCESS", buildFailureAt)
	pollMerge(t, fixture.poller)
	fixture.approve(t)
	fixture.unavailable = true
	first := pollMerge(t, fixture.poller)
	wantRecorded(t, first, "checks", "checks-rerun")
	if !slices.Equal(first.RequiredChecksUnavailable, []string{"acme/app#7"}) || len(first.Notes) != 1 ||
		!strings.Contains(first.Notes[0], "required-check data unavailable") || strings.Contains(first.Notes[0], "ghs_") ||
		len(fixture.merges.scopes) != 1 || fixture.merges.scopes[0].Scoped {
		t.Fatal(first, fixture.merges)
	}
	fixture.now = fixture.now.Add(github.AttemptGrace)
	wantRecorded(t, pollMerge(t, fixture.poller), "pr-rework")
	if waiting := slice(t, fixture.engine); waiting.Resume != flow.ResumeChecksFailedAfterApproval || waiting.ReworkEvent == "" {
		t.Fatal(waiting)
	}
	fixture.unavailable = false
	recovered := pollMerge(t, fixture.poller)
	wantRecorded(t, recovered, "rework-fixed", "merge-ready")
	if !strings.Contains(recovered.Recorded[0].RequestID, "checks-recovered:aaa") {
		t.Fatal(recovered)
	}
	if approved := slice(t, fixture.engine); approved.Status != flow.SliceApproved || approved.PR.ApprovedBy != "rev" || fixture.merges.reruns != 1 {
		t.Fatal(approved, fixture.merges)
	}
}

func TestPollNonActionsFailureCountsOnlyInFallback(t *testing.T) {
	fixture := newChecksPollFixture(t)
	fixture.checks("SUCCESS", buildFailureAt)
	fixture.rollup += `,{"__typename":"StatusContext","context":"policy","state":"FAILURE"}`
	fixture.nodes += `,{"__typename":"StatusContext","context":"policy","state":"FAILURE","isRequired":false}`
	wantRecorded(t, pollMerge(t, fixture.poller), "pr-opened", "checks", "ready-for-review")
	fixture.approve(t)
	wantRecorded(t, pollMerge(t, fixture.poller), "merge-ready")
	fixture.unavailable = true
	wantRecorded(t, pollMerge(t, fixture.poller), "checks", "checks-rerun", "pr-rework")
	wantMergeRework(t, fixture.engine, flow.ResumeChecksFailedAfterApproval, "re-run not possible: policy are not GitHub Actions runs")
	if fixture.merges.reruns != 0 {
		t.Fatal(fixture.merges)
	}
}

func TestPollRerunsAllWhenNoneOfTheChecksAreRequired(t *testing.T) {
	fixture := newChecksPollFixture(t)
	fixture.checks("SUCCESS", buildFailureAt)
	pollMerge(t, fixture.poller)
	fixture.approve(t)
	fixture.nodes = strings.ReplaceAll(fixture.nodes, `"isRequired":true`, `"isRequired":false`)
	result := pollMerge(t, fixture.poller)
	wantRecorded(t, result, "checks", "checks-rerun")
	if len(fixture.merges.scopes) != 1 || fixture.merges.scopes[0].Scoped || len(result.RequiredChecksUnavailable) != 0 || len(result.Notes) != 0 {
		t.Fatal(fixture.merges, result)
	}
}

func TestPollRequiredChecksReadFailuresAreNonfatal(t *testing.T) {
	for _, name := range []string{"gh error", "GraphQL errors", "null PR", "commit mismatch", "null flag", "malformed JSON", "no reader"} {
		t.Run(name, func(t *testing.T) {
			fixture := newChecksPollFixture(t)
			fixture.checks("SUCCESS", buildFailureAt)
			pollMerge(t, fixture.poller)
			fixture.approve(t)
			switch name {
			case "gh error":
				fixture.unavailable = true
			case "GraphQL errors":
				fixture.response = []byte(`{"errors":[{}]}`)
			case "null PR":
				fixture.response = []byte(`{"data":{"repository":{"pullRequest":null}}}`)
			case "commit mismatch":
				fixture.response = []byte(strings.Replace(string(requiredNodesPage("aaa", fixture.nodes)), `"oid":"aaa"`, `"oid":"bbb"`, 1))
			case "null flag":
				fixture.response = requiredNodesPage("aaa", strings.Replace(fixture.nodes, `"isRequired":true`, `"isRequired":null`, 1))
			case "malformed JSON":
				fixture.response = []byte(`{`)
			case "no reader":
				original := fixture.poller.Source
				fixture.poller.Source = struct{ github.Source }{original}
			}
			result := pollMerge(t, fixture.poller)
			wantRecorded(t, result, "checks", "checks-rerun")
			if len(fixture.merges.scopes) != 1 || fixture.merges.scopes[0].Scoped {
				t.Fatal(fixture.merges)
			}
			if name == "no reader" {
				if len(result.Notes)+len(result.RequiredChecksUnavailable) != 0 {
					t.Fatal(result)
				}
			} else if len(result.Notes) != 1 || !slices.Equal(result.RequiredChecksUnavailable, []string{"acme/app#7"}) ||
				!strings.Contains(result.Notes[0], "required-check data unavailable") || strings.Contains(result.Notes[0], "ghs_") {
				t.Fatal(result)
			}
		})
	}
}

func TestPollUnmatchedRequiredRunQueuesReworkWithoutWidening(t *testing.T) {
	fixture := newChecksPollFixture(t)
	fixture.checks("SUCCESS", buildFailureAt)
	pollMerge(t, fixture.poller)
	fixture.approve(t)
	fixture.checks("FAILURE", buildFailureAt)
	fixture.poller.Merges = github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if args[2] != "GET" {
			t.Fatalf("unexpected mutation: %q", args)
		}
		return []byte(`{"total_count":1,"workflow_runs":[{"id":2,"status":"completed","conclusion":"failure"}]}`), nil
	}}
	wantRecorded(t, pollMerge(t, fixture.poller), "checks", "checks-rerun", "pr-rework")
	wantMergeRework(t, fixture.engine, flow.ResumeChecksFailedAfterApproval, "no failed GitHub Actions run of a required check on aaa to re-run")
}

func TestPollRestoresApprovalAcrossTwoSameHeadReruns(t *testing.T) {
	for _, policy := range []string{"rework", "rerun_then_rework"} {
		t.Run(policy, func(t *testing.T) {
			ctx := t.Context()
			frozen := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
			now := func() time.Time { return frozen }
			eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), now)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			result, err := eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{OnRedAfterApproval: &policy})
			must(t, result, err)
			snap := &github.Snapshot{
				Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess,
				Mergeable: "MERGEABLE", MergeState: "CLEAN",
				Reviews: []github.Review{{ID: "review-1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: frozen}},
			}
			merges := &fakeMerges{}
			client := mergePollClient(eng)
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Now: now, Reviews: settledReviews(snap)}
			poll := func() github.PollResult { return pollMerge(t, poller) }
			current := func() flow.Slice {
				var sl flow.Slice
				eng.View(func(s *flow.State) { sl = s.SliceView("I1.1") })
				return sl
			}
			wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review", "approved", "merge-ready")
			lastAsk := current().MergeAsk.ID
			var previousRework, previousEvent, previousRestore string
			for cycle := range 2 {
				snap.HeadChecks, snap.MergeState = github.ChecksFailure, "UNSTABLE"
				snap.FailedAt = frozen.Add(time.Duration(cycle*2) * time.Second)
				red := poll()
				if policy == "rerun_then_rework" && cycle == 0 {
					if merges.reruns != 1 || current().Status != flow.SliceApproved {
						t.Fatal(red, merges.calls)
					}
					snap.FailedAt = snap.FailedAt.Add(time.Second)
					red = poll()
				}
				waiting := current()
				if waiting.Status != flow.SliceQueued || waiting.ReworkReason != flow.ResumeChecksFailedAfterApproval || waiting.ReworkEvent == "" || waiting.MergeAsk != nil || waiting.ReworkEvent == previousEvent {
					t.Fatal(waiting, red)
				}
				var reworkID string
				for _, action := range red.Recorded {
					if action.Event == "pr-rework" {
						reworkID = action.RequestID
					}
				}
				if reworkID == "" || reworkID == previousRework {
					t.Fatal(red)
				}
				wantRecorded(t, poll())
				if cycle != 0 {
					_, err := eng.ReworkFixedWith(ctx, "github", "stale-restore", "I1.1", "acme/app", 7, "aaa", "", previousEvent)
					if flow.CodeOf(err) != flow.CodeConflict {
						t.Fatalf("stale restore: %v", err)
					}
				}
				snap.HeadChecks, snap.MergeState = github.ChecksSuccess, "CLEAN"
				green := poll()
				wantRecorded(t, green, "rework-fixed", "merge-ready")
				restore := green.Recorded[0]
				if restore.RequestID == previousRestore || restore.Request.ReworkEvent != waiting.ReworkEvent || !strings.Contains(restore.String(), "approval restored") {
					t.Fatal(restore)
				}
				approved := current()
				if approved.Status != flow.SliceApproved || approved.PR.ApprovedBy != "rev" || approved.MergeAsk == nil || approved.MergeAsk.ID == lastAsk {
					t.Fatal(approved)
				}
				count := len(eng.EventsAfter(0, 0))
				var duplicate flow.Result
				if err := client.Post(ctx, "/v1/github/rework-fixed", restore.RequestID, restore.Request, &duplicate); err != nil || !duplicate.Duplicate {
					t.Fatal(duplicate, err)
				}
				wantRecorded(t, poll())
				if len(eng.EventsAfter(0, 0)) != count {
					t.Fatal("duplicate or unchanged poll appended events")
				}
				previousRework, previousEvent, previousRestore, lastAsk = reworkID, waiting.ReworkEvent, restore.RequestID, approved.MergeAsk.ID
			}
			if want := map[string]int{"rework": 0, "rerun_then_rework": 1}[policy]; merges.reruns != want {
				t.Fatal(merges.calls)
			}
		})
	}
}

func TestPollApprovalRecoveryRespectsReadinessAndMergePolicies(t *testing.T) {
	for _, test := range []struct {
		name, mergeable, state, note string
		verdict                      github.ReviewState
	}{
		{name: "dismissed", verdict: github.ReviewDismissed},
		{name: "changes requested", verdict: github.ReviewChangesRequested},
		{name: "sibling"},
		{name: "no release slot"},
		{name: "unknown", mergeable: "UNKNOWN", note: "still computing mergeability"},
		{name: "conflict rework", mergeable: "CONFLICTING", state: "DIRTY", note: "conflicts with its base"},
		{name: "behind rework", mergeable: "MERGEABLE", state: "BEHIND", note: "behind its base"},
		{name: "conflict ignored", mergeable: "CONFLICTING", state: "DIRTY"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, operatedConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "sibling" {
				specs := []flow.SliceSpec{{Title: "API", Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "UI", Repo: "acme/web"}}
				result, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Add export", Owner: "pat"}})
				must(t, result, err)
				result, err = eng.StartPlan(ctx, "agent", "", "", "I1")
				must(t, result, err)
				result, err = eng.ProposePlan(ctx, "agent", "", "I1", specs, "")
				must(t, result, err)
				result, err = eng.ApprovePlan(ctx, "pat", "", "I1", intp(2))
				must(t, result, err)
				result, err = eng.Claim(ctx, "laptop", "", "laptop", "", "I1.1")
				must(t, result, err)
				result, err = eng.Submit(ctx, "laptop", "", "R1", "metronome/I1.1")
				must(t, result, err)
			} else {
				submittedSlice(t, eng)
			}
			rework, ignore := "rework", "ignore"
			settings := flow.PartialMergeSettings{OnRedAfterApproval: &rework, OnBehind: &rework}
			if test.name == "conflict ignored" {
				settings.OnConflict = &ignore
			}
			result, err := eng.SetMergeSettings(ctx, "operator", "", "default", settings)
			must(t, result, err)
			snap := &github.Snapshot{
				Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess,
				Mergeable: "MERGEABLE", MergeState: "CLEAN",
				Reviews: []github.Review{{ID: "review-1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: time.Now()}},
			}
			poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: &fakeMerges{}, Reviews: settledReviews(snap)}
			pollMerge(t, poller)
			snap.HeadChecks, snap.MergeState = github.ChecksFailure, "UNSTABLE"
			pollMerge(t, poller)
			wantMergeRework(t, eng, flow.ResumeChecksFailedAfterApproval, "")
			if test.name == "no release slot" {
				result, err := eng.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Release: intp(0)})
				must(t, result, err)
			}
			snap.HeadChecks, snap.MergeState = github.ChecksSuccess, "CLEAN"
			if test.mergeable != "" {
				snap.Mergeable, snap.MergeState = test.mergeable, test.state
			}
			if test.verdict != "" {
				snap.Reviews[0].State = test.verdict
			}
			count := len(eng.EventsAfter(0, 0))
			res := pollMerge(t, poller)
			if test.note != "" {
				wantRecorded(t, res)
				wantMergeRework(t, eng, flow.ResumeChecksFailedAfterApproval, "")
				if !strings.Contains(strings.Join(res.Notes, "\n"), test.note) || len(eng.EventsAfter(0, 0)) != count {
					t.Fatal(res)
				}
				return
			}
			wantRecorded(t, res, "rework-fixed")
			eng.View(func(s *flow.State) {
				if sl := s.SliceView("I1.1"); sl.Status != flow.SliceApproved || sl.PR.ApprovedBy != "rev" || sl.MergeAsk != nil {
					t.Fatal(sl)
				}
				if test.name == "no release slot" && s.Items["I1"].Status != flow.ItemAwaitingRelease {
					t.Fatal(s.Items["I1"])
				}
			})
		})
	}
}

func TestPollMergeAskLifecycle(t *testing.T) {
	eng, client, snap, _ := pollingApprovedSlice(t)
	source := fakeGitHub{"acme/app metronome/I1.1": snap}
	poller := github.Poller{Client: client, Source: source, Merges: &fakeMerges{}, Reviews: settledReviews(snap)}
	poll := func() github.PollResult { return pollMerge(t, poller) }
	mergeAsk := func() *flow.Flag {
		var ask *flow.Flag
		eng.View(func(s *flow.State) { ask = s.SliceView("I1.1").MergeAsk })
		return ask
	}
	snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
	snap.WebURL = "https://git.example.com/acme/app/pull/7"
	wantRecorded(t, poll(), "merge-ready")
	first := mergeAsk()
	if first == nil || first.Owner != "pat" || first.Ask != flow.AskMerge ||
		!strings.Contains(first.Question, "acme/app#7 is ready to merge") ||
		!strings.HasSuffix(first.Question, " "+snap.WebURL) {
		t.Fatalf("merge ask = %+v", first)
	}
	count := len(eng.EventsAfter(0, 0))
	wantRecorded(t, poll())
	requestChanges(snap) // This reviewer is not a slice approver.
	wantRecorded(t, poll())
	snap.Mergeable = "UNKNOWN"
	wantRecorded(t, poll())
	if len(eng.EventsAfter(0, 0)) != count || mergeAsk() == nil || mergeAsk().ID != first.ID {
		t.Fatal("duplicate or unknown poll changed the ask")
	}
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	wantRecorded(t, poll(), "branch-update", "merge-ready")
	eng.View(func(s *flow.State) {
		if f := s.Flags[first.ID]; !f.Closed || !strings.Contains(f.Answer, "behind") {
			t.Fatalf("behind ask = %+v", f)
		}
	})
	snap.MergeState = "CLEAN"
	wantRecorded(t, poll(), "merge-ready")
	second := mergeAsk()
	if second == nil || second.ID == first.ID {
		t.Fatalf("reopened ask = %+v", second)
	}
	snap.State, snap.MergedBy = github.PRMerged, "pat"
	wantRecorded(t, poll(), "merged")
	eng.View(func(s *flow.State) {
		if f := s.Flags[second.ID]; !f.Closed || f.Answer != "PR merged" || s.SliceView("I1.1").MergeAsk != nil {
			t.Fatalf("merged ask = %+v", f)
		}
	})
}

func TestPollMergeAskLifecycleAfterSameHeadRerun(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSliceWithApprovers(t, eng, "rev")
	const head = "aaa"
	snap := &github.Snapshot{
		Repo: "acme/app", Number: 7, HeadSHA: head, State: github.PROpen, HeadChecks: github.ChecksSuccess,
		HeadAuthor: "sam", Mergeable: "MERGEABLE", MergeState: "CLEAN",
	}
	merges := &fakeMerges{}
	poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Reviews: settledReviews(snap)}
	poll := func() github.PollResult {
		t.Helper()
		res := pollMerge(t, poller)
		if sl := slice(t, eng); snap.HeadSHA != head || sl.PR.HeadSHA != head {
			t.Fatalf("snapshot head = %s, recorded head = %s", snap.HeadSHA, sl.PR.HeadSHA)
		}
		return res
	}
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	snap.HeadChecks = github.ChecksFailure
	wantRecorded(t, poll(), "checks")
	if sl := slice(t, eng); sl.Status != flow.SliceStalled || sl.ReworkReason != flow.ResumeChecksFailed {
		t.Fatal(sl)
	}
	snap.HeadChecks = github.ChecksSuccess
	res := poll()
	wantRecorded(t, res, "rework-fixed")
	if sl := slice(t, eng); sl.Status != flow.SliceInReview || res.Recorded[0].Request.By != "" {
		t.Fatalf("slice after rerun = %+v, recorded = %+v", sl, res.Recorded)
	}
	wantRecorded(t, poll())
	eng.View(func(s *flow.State) {
		if ask := s.SliceView("I1.1").MergeAsk; ask != nil {
			t.Fatalf("merge ask before approval = %+v", ask)
		}
	})
	snap.Reviews = []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: head, SubmittedAt: time.Now()}}
	wantRecorded(t, poll(), "approved", "merge-ready")
	wantRecorded(t, poll())
	eng.View(func(s *flow.State) {
		count := 0
		for _, flag := range s.Flags {
			if flag.Ask == flow.AskMerge {
				count++
			}
		}
		if ask := s.SliceView("I1.1").MergeAsk; count != 1 || ask == nil || ask.Closed || ask.Ask != flow.AskMerge {
			t.Fatalf("merge asks = %d, open ask = %+v", count, ask)
		}
	})
	if len(merges.calls) != 0 {
		t.Fatal(merges.calls)
	}
}

func TestPollClosesMergeAskWhenPRStopsBeingReady(t *testing.T) {
	for _, tc := range []struct {
		name         string
		edit         func(*github.Snapshot)
		want         string
		sameApproval bool
	}{
		{"blocked", func(s *github.Snapshot) { s.MergeState = "BLOCKED" }, "blocks the merge", false},
		{"dirty", func(s *github.Snapshot) { s.MergeState = "DIRTY" }, "merge conflict", false},
		{"checks failed", func(s *github.Snapshot) { s.HeadChecks = github.ChecksFailure }, "checks failed", false},
		{"checks pending", func(s *github.Snapshot) { s.HeadChecks = github.ChecksPending }, "checks are not green", false},
		{"draft", func(s *github.Snapshot) { s.Draft = true }, "draft", false},
		{"closed", func(s *github.Snapshot) { s.State = github.PRClosed }, "closed without merging", false},
		{"merged without recorded head", func(s *github.Snapshot) { s.State, s.HeadSHA = github.PRMerged, "bbb" }, "PR merged", false},
		{"missing", nil, "PR not found", false},
		{"changes requested after approval", requestChanges, "changes requested by other", true},
		{"approval dismissed", func(s *github.Snapshot) { s.Reviews[0].State = github.ReviewDismissed }, "no approving review", true},
		{"approval only on earlier head", func(s *github.Snapshot) { s.Reviews[0].CommitSHA = "old" }, "no approving review", true},
		{"changes requested while mergeability unknown", func(s *github.Snapshot) {
			requestChanges(s)
			s.Mergeable = "UNKNOWN"
		}, "changes requested by other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSliceWithApprovers(t, "rev", "other")
			snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
			key := "acme/app metronome/I1.1"
			source := fakeGitHub{key: snap}
			poller := github.Poller{Client: client, Source: source, Merges: &fakeMerges{}, Reviews: settledReviews(snap)}
			wantRecorded(t, pollMerge(t, poller), "merge-ready")
			var span flow.SlackAskSpan
			for _, view := range eng.SlackAsks() {
				if view.Ask == flow.AskMerge {
					span = view.SlackAskSpan
				}
			}
			if _, err := eng.RecordSlackAskMessage(t.Context(), flow.SlackAskMessage{SlackAskSpan: span, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}); err != nil {
				t.Fatal(err)
			}
			if tc.edit == nil {
				delete(source, key)
			} else {
				tc.edit(snap)
			}
			pollMerge(t, poller)
			eng.View(func(s *flow.State) {
				sl := s.SliceView("I1.1")
				f := s.Flags[sl.LastMergeAskID]
				if sl.MergeAsk != nil || f == nil || !f.Closed || !strings.Contains(f.Answer, tc.want) {
					t.Fatalf("ask = %+v, want closed with %q", f, tc.want)
				}
				if tc.sameApproval && (sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "aaa") {
					t.Fatalf("review change withdrew approval: status = %s, PR = %+v", sl.Status, sl.PR)
				}
			})
			view, ok := eng.SlackAsk(span)
			wantResolution := "Closed without answer"
			switch tc.name {
			case "closed":
				wantResolution = "Closed: PR closed"
			case "merged without recorded head":
				wantResolution = "Closed: PR merged"
			}
			if !ok || view.Resolution != wantResolution || (wantResolution != "Closed without answer" && view.Resolver != "") {
				t.Fatal(view)
			}
			wantRecorded(t, pollMerge(t, poller))
		})
	}
}

func requestChanges(snap *github.Snapshot) {
	snap.Reviews = append(snap.Reviews, github.Review{
		ID: "PRR_2", Author: "other", State: github.ReviewChangesRequested,
		CommitSHA: "aaa", SubmittedAt: snap.Reviews[0].SubmittedAt.Add(time.Minute),
	})
}

func TestPollMergeAskWaitsForReviewVerdicts(t *testing.T) {
	eng, client, snap, _ := pollingApprovedSliceWithApprovers(t, "rev", "other")
	snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
	requestChanges(snap)
	poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: settledReviews(snap)}
	poll := func() github.PollResult { return pollMerge(t, poller) }
	mergeAsk := func() *flow.Flag {
		var ask *flow.Flag
		eng.View(func(s *flow.State) { ask = s.SliceView("I1.1").MergeAsk })
		return ask
	}
	wantRecorded(t, poll())
	wantRecorded(t, poll())
	if ask := mergeAsk(); ask != nil {
		t.Fatalf("unexpected merge ask: %+v", ask)
	}
	approval := snap.Reviews[1]
	approval.ID, approval.State = "PRR_3", github.ReviewApproved
	approval.SubmittedAt = approval.SubmittedAt.Add(time.Minute)
	snap.Reviews = append(snap.Reviews, approval)
	wantRecorded(t, poll(), "merge-ready")
	first := mergeAsk()
	if first == nil {
		t.Fatal("merge ask missing after superseding approval")
	}
	wantRecorded(t, poll())

	for i := range snap.Reviews {
		if snap.Reviews[i].State == github.ReviewApproved {
			snap.Reviews[i].State = github.ReviewDismissed
		}
	}
	wantRecorded(t, poll(), "merge-ready")
	wantRecorded(t, poll())
	if ask := mergeAsk(); ask != nil {
		t.Fatalf("merge ask still open after dismissals: %+v", ask)
	}
	approval.ID = "PRR_4"
	approval.SubmittedAt = approval.SubmittedAt.Add(time.Minute)
	snap.Reviews = append(snap.Reviews, approval)
	wantRecorded(t, poll(), "merge-ready")
	if ask := mergeAsk(); ask == nil || ask.ID == first.ID {
		t.Fatalf("expected a new merge ask after reapproval: %+v", ask)
	}
	wantRecorded(t, poll())
}

func unansweredMergeThread(snap *github.Snapshot) github.Thread {
	return github.Thread{ID: "T1", Comments: []github.Comment{{
		ID: "C1", Author: github.Author{Login: "sam", Person: true}, CreatedAt: snap.Reviews[0].SubmittedAt.Add(time.Minute),
	}}}
}

func openMergeAsk(eng *flow.Engine) *flow.Flag {
	var ask *flow.Flag
	eng.View(func(state *flow.State) { ask = state.SliceView("I1.1").MergeAsk })
	return ask
}

func TestPollMergeAskWaitsForTrustedThreads(t *testing.T) {
	for _, method := range []string{"reply", "resolve"} {
		t.Run(method, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
			reviews := settledReviews(snap)
			reviews.activity.Threads = []github.Thread{unansweredMergeThread(snap)}
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			for range 2 {
				wantRecorded(t, pollMerge(t, poller))
				if ask := openMergeAsk(eng); ask != nil {
					t.Fatalf("merge ask with unanswered thread: %+v", ask)
				}
			}
			thread := &reviews.activity.Threads[0]
			if method == "reply" {
				thread.Comments = append(thread.Comments, github.Comment{ID: "C2", Author: github.Author{Login: reviews.activity.Viewer, Bot: true}, CreatedAt: thread.Comments[0].CreatedAt.Add(time.Minute)})
			} else {
				thread.Resolved = true
			}
			wantRecorded(t, pollMerge(t, poller), "merge-ready")
			if openMergeAsk(eng) == nil {
				t.Fatalf("no merge ask after %s", method)
			}
			wantRecorded(t, pollMerge(t, poller))
		})
	}
}

func TestPollMergeAskClosesOnNewUnansweredThread(t *testing.T) {
	for _, mergeable := range []string{"MERGEABLE", "UNKNOWN"} {
		t.Run(mergeable, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
			reviews := settledReviews(snap)
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			wantRecorded(t, pollMerge(t, poller), "merge-ready")
			ask := openMergeAsk(eng)
			if ask == nil {
				t.Fatal("missing merge ask")
			}

			snap.Mergeable = mergeable
			reviews.activity.Threads = []github.Thread{unansweredMergeThread(snap)}
			res := pollMerge(t, poller)
			wantRecorded(t, res, "merge-ready")
			req := res.Recorded[0].Request
			if req.Success || req.Repo != snap.Repo || req.Number != snap.Number || req.HeadSHA != snap.HeadSHA {
				t.Fatalf("closing request has wrong result or target: %+v", req)
			}
			eng.View(func(state *flow.State) {
				sl := state.SliceView("I1.1")
				flag := state.Flags[ask.ID]
				if sl.MergeAsk != nil || flag == nil || !flag.Closed || flag.Answer != "no longer ready: a trusted review thread is unanswered" {
					t.Fatalf("expected merge ask to close for unanswered thread: %+v", flag)
				}
				if sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != snap.HeadSHA {
					t.Fatalf("review thread withdrew approval: %s, PR = %+v", sl.Status, sl.PR)
				}
			})
			calls := reviews.activityCalls
			wantRecorded(t, pollMerge(t, poller))
			if mergeable == "UNKNOWN" && reviews.activityCalls != calls {
				t.Fatal("read activity at unknown mergeability without an open ask")
			}
		})
	}
}

func TestPollMergeAskUnchangedOnFailedOrIncompleteRead(t *testing.T) {
	for _, tc := range []struct {
		name        string
		open        bool
		unknown     bool
		pending     bool
		truncated   bool
		activityErr error
		writeErr    error
		postErr     error
	}{
		{name: "activity error blocks raise", activityErr: errors.New("activity failed")},
		{name: "activity error preserves ask", open: true, activityErr: errors.New("activity failed")},
		{name: "activity error at unknown mergeability", open: true, unknown: true, activityErr: errors.New("activity failed")},
		{name: "permission error blocks raise", writeErr: errors.New("permission failed")},
		{name: "permission error preserves ask", open: true, writeErr: errors.New("permission failed")},
		{name: "truncated blocks raise", truncated: true},
		{name: "truncated preserves ask", open: true, truncated: true},
		{name: "truncated with pending replies preserves ask", open: true, pending: true, truncated: true},
		{name: "activity error shared with reply posting", open: true, pending: true, activityErr: errors.New("activity failed")},
		{name: "complete read with pending replies closes ask", open: true, pending: true, postErr: errors.New("reply post failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
			reviews := settledReviews(snap)
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			if tc.open {
				wantRecorded(t, pollMerge(t, poller), "merge-ready")
				if openMergeAsk(eng) == nil {
					t.Fatal("missing merge ask")
				}
			}
			if tc.pending {
				eng = withPendingMergeReplies(t, eng, snap)
				poller.Client = mergePollClient(eng)
			}
			if tc.unknown {
				snap.Mergeable = "UNKNOWN"
			}
			if tc.writeErr != nil {
				reviews.activity.Visibility = "PUBLIC"
				reviews.activity.Threads = []github.Thread{unansweredMergeThread(snap)}
			}
			reviews.activityErr, reviews.permissionErr, reviews.activity.Truncated = tc.activityErr, tc.writeErr, tc.truncated
			reviews.commentErr = tc.postErr
			before := openMergeAsk(eng)
			calls := reviews.activityCalls
			res, err := poller.Once(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if tc.postErr != nil {
				wantCalls = 2
			}
			if reviews.activityCalls != calls+wantCalls {
				t.Fatalf("activity reads = %d, want %d", reviews.activityCalls-calls, wantCalls)
			}
			wantErr := errors.Join(tc.activityErr, tc.writeErr, tc.postErr)
			if tc.truncated {
				wantErr = errors.New("incomplete GitHub review data")
			}
			if wantErr != nil {
				if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], wantErr.Error()) {
					t.Fatalf("poll errors = %v, want one %q", res.Errors, wantErr)
				}
			} else if len(res.Errors) != 0 {
				t.Fatalf("unexpected poll errors: %v", res.Errors)
			}
			if tc.postErr != nil {
				wantRecorded(t, res, "merge-ready")
				eng.View(func(state *flow.State) {
					flag := state.Flags[before.ID]
					if state.SliceView("I1.1").MergeAsk != nil || flag == nil || !flag.Closed || flag.Answer != "no longer ready: review replies are pending" {
						t.Fatalf("expected merge ask to close for pending replies: %+v", flag)
					}
				})
				return
			}
			wantRecorded(t, res)
			after := openMergeAsk(eng)
			if (before == nil && after != nil) || (before != nil && (after == nil || after.ID != before.ID)) {
				t.Fatalf("merge ask changed: before %+v, after %+v", before, after)
			}
		})
	}
}

func withPendingMergeReplies(t *testing.T, eng *flow.Engine, snap *github.Snapshot) *flow.Engine {
	t.Helper()
	data, err := json.Marshal(struct {
		SliceID string `json:"slice_id"`
		flow.PendingReplies
	}{"I1.1", flow.PendingReplies{
		RunID: "R1", Repo: snap.Repo, Number: snap.Number, Head: snap.HeadSHA, StartHead: "old",
		Comments: []flow.ReviewComment{{ID: "C1", Kind: "conversation"}},
		Replies:  []flow.ReviewReply{{Comment: "C1", Addressed: true}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	memory := store.NewMemory()
	if _, err := memory.Append(t.Context(), append(eng.EventsAfter(0, 0), flow.Event{
		ID: "pending-merge-reply", Type: flow.EvReviewRepliesSubmitted, At: eng.Now(), Data: data,
	})); err != nil {
		t.Fatal(err)
	}
	replayed, err := flow.NewEngine(t.Context(), eng.Config(), memory, nil)
	if err != nil {
		t.Fatal(err)
	}
	return replayed
}

func TestPollWithoutReviewSourceRaisesNoMergeAsk(t *testing.T) {
	eng, client, snap, _ := pollingApprovedSlice(t)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
	poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}}
	for range 2 {
		wantRecorded(t, pollMerge(t, poller))
		if ask := openMergeAsk(eng); ask != nil {
			t.Fatalf("merge ask without review source: %+v", ask)
		}
	}
	poller.Reviews = settledReviews(snap)
	wantRecorded(t, pollMerge(t, poller), "merge-ready")
	if openMergeAsk(eng) == nil {
		t.Fatal("missing merge ask")
	}
	poller.Reviews = nil
	ignore := "ignore"
	result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &ignore})
	must(t, result, err)
	snap.MergeState = "BEHIND"
	wantRecorded(t, pollMerge(t, poller), "merge-ready")
	if ask := openMergeAsk(eng); ask != nil {
		t.Fatalf("snapshot blocker did not close merge ask: %+v", ask)
	}
}

func TestPollUnapprovedMergePolicies(t *testing.T) {
	for _, test := range []struct {
		name             string
		initial          flow.SliceStatus
		mergeable, state string
		ignoreConflict   bool
		always           bool
		wantEvent        string
		wantStatus       flow.SliceStatus
	}{
		{"review conflict", flow.SliceInReview, "CONFLICTING", "DIRTY", false, false, "pr-rework", flow.SliceQueued},
		{"open conflict", flow.SlicePROpen, "CONFLICTING", "DIRTY", false, false, "pr-rework", flow.SliceQueued},
		{"ignore conflict and approve", flow.SliceInReview, "CONFLICTING", "DIRTY", true, false, "approved", flow.SliceApproved},
		{"review behind", flow.SliceInReview, "MERGEABLE", "BEHIND", false, false, "", flow.SliceInReview},
		{"open behind", flow.SlicePROpen, "MERGEABLE", "BEHIND", false, false, "", flow.SlicePROpen},
		{"review behind always", flow.SliceInReview, "MERGEABLE", "BEHIND", false, true, "branch-update", flow.SliceInReview},
		{"open behind always", flow.SlicePROpen, "MERGEABLE", "BEHIND", false, true, "branch-update", flow.SlicePROpen},
	} {
		t.Run(test.name, func(t *testing.T) {
			eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			submittedSlice(t, eng)
			if test.always {
				always := "always"
				result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{UpdateBehind: &always})
				must(t, result, err)
			}
			merges := &fakeMerges{}
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksPending}
			if test.initial == flow.SliceInReview {
				snap.HeadChecks = github.ChecksSuccess
			}
			poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Reviews: settledReviews(snap)}
			pollMerge(t, poller)
			if current := slice(t, eng); current.Status != test.initial {
				t.Fatal(current)
			}
			if test.ignoreConflict {
				ignore := "ignore"
				if _, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{OnConflict: &ignore}); err != nil {
					t.Fatal(err)
				}
				snap.Reviews = []github.Review{{ID: "review-1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: time.Now()}}
			}
			snap.Mergeable, snap.MergeState = test.mergeable, test.state
			if test.wantEvent == "" {
				wantRecorded(t, pollMerge(t, poller))
			} else {
				wantRecorded(t, pollMerge(t, poller), test.wantEvent)
			}
			wantRecorded(t, pollMerge(t, poller))
			if current := slice(t, eng); current.Status != test.wantStatus {
				t.Fatal(current)
			}
			if test.wantEvent == "pr-rework" {
				wantMergeRework(t, eng, flow.ResumeConflictsWithBase, "")
			}
			if test.wantEvent == "" {
				if merges.updates != 0 || merges.baseReads != 0 {
					t.Fatal(merges)
				}
				snap.HeadChecks = github.ChecksSuccess
				pollMerge(t, poller)
				result, err := eng.PRApproved(t.Context(), "github", "", "I1.1", "aaa", "rev")
				must(t, result, err)
				wantRecorded(t, pollMerge(t, poller), "branch-update")
				wantRecorded(t, pollMerge(t, poller))
			}
			var wantCalls []string
			if test.wantEvent == "branch-update" || test.wantEvent == "" {
				wantCalls = []string{"update acme/app#7 aaa"}
			}
			if !slices.Equal(merges.calls, wantCalls) {
				t.Fatal(merges.calls)
			}
		})
	}
}

func TestPollMergeAttemptSurvivesRestartAndTimesOut(t *testing.T) {
	for _, test := range []struct {
		name, state, attempt, reason, detail, call string
		checks                                     github.Checks
	}{
		{"update", "BEHIND", "branch-update", flow.ResumeBranchUpdateFailed, "the head did not move within 15m of the branch-update request", "update acme/app#7 aaa", github.ChecksSuccess},
		{"rerun", "UNSTABLE", "checks-rerun", flow.ResumeChecksFailedAfterApproval, "re-run reported no new result within 15m", "rerun acme/app aaa", github.ChecksFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
			now := func() time.Time { return clock }
			events := store.NewMemory()
			newEngine := func() *flow.Engine {
				t.Helper()
				eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), events, now)
				if err != nil {
					t.Fatal(err)
				}
				return eng
			}
			eng := newEngine()
			submittedSlice(t, eng)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess, Reviews: []github.Review{{ID: "review-1", Author: "rev", State: github.ReviewApproved, CommitSHA: "aaa", SubmittedAt: clock}}}
			merges := &fakeMerges{}
			if test.attempt == "branch-update" {
				merges.outcome = github.UpdateOutcome{Status: "unknown", Message: "connection lost"}
			}
			poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Now: now, Reviews: settledReviews(snap)}
			pollMerge(t, poller)
			if current := slice(t, eng); current.Status != flow.SliceApproved {
				t.Fatal(current)
			}
			snap.Mergeable, snap.MergeState, snap.HeadChecks, snap.FailedAt = "MERGEABLE", test.state, test.checks, clock
			if test.checks == github.ChecksFailure {
				wantRecorded(t, pollMerge(t, poller), "checks", test.attempt)
			} else {
				res := pollMerge(t, poller)
				wantRecorded(t, res, test.attempt)
				if !strings.Contains(strings.Join(res.Notes, "\n"), "branch update outcome unknown") {
					t.Fatal(res.Notes)
				}
			}
			eng = newEngine()
			poller.Client = mergePollClient(eng)
			clock = clock.Add(github.AttemptGrace - time.Second)
			wantRecorded(t, pollMerge(t, poller))
			if current := slice(t, eng); current.Status != flow.SliceApproved {
				t.Fatal(current)
			}
			clock = clock.Add(2 * time.Second)
			wantRecorded(t, pollMerge(t, poller), "pr-rework")
			wantRecorded(t, pollMerge(t, poller))
			wantMergeRework(t, eng, test.reason, test.detail)
			if !slices.Equal(merges.calls, []string{test.call}) {
				t.Fatal(merges.calls)
			}
		})
	}
}

func TestPollAlwaysUpdatesWithBaseReadFailure(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	always := "always"
	result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{UpdateBehind: &always})
	must(t, result, err)
	merges := &fakeMerges{base: "discarded", baseErr: errors.New("base unavailable")}
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksPending}
	poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Reviews: settledReviews(snap)}
	pollMerge(t, poller)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
	first := pollMerge(t, poller)
	wantRecorded(t, first, "branch-update")
	if action := first.Recorded[0]; action.Request.BaseSHA != "" || !strings.HasSuffix(action.RequestID, "update:aaa:1") || !strings.Contains(strings.Join(first.Notes, "\n"), "base head unavailable") {
		t.Fatal(first)
	}
	snap.HeadChecks = github.ChecksSuccess
	second := pollMerge(t, poller)
	if !slice(t, eng).PR.ChecksGreen || !strings.Contains(strings.Join(second.Notes, "\n"), "base head unavailable") || merges.updates != 1 || merges.baseReads != 2 {
		t.Fatal(second, merges)
	}
}

type trackerWriteLoss struct {
	http.RoundTripper
	path     string
	commit   bool
	requests []string
}

func (transport *trackerWriteLoss) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != transport.path {
		return transport.RoundTripper.RoundTrip(req)
	}
	transport.requests = append(transport.requests, req.Header.Get(api.HeaderRequestID))
	if len(transport.requests) > 1 {
		return transport.RoundTripper.RoundTrip(req)
	}
	if transport.commit {
		resp, err := transport.RoundTripper.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
	}
	return nil, errors.New("tracker response unavailable")
}

func TestPollBranchUpdateRecoversFromTrackerWriteLoss(t *testing.T) {
	for _, test := range []struct {
		name   string
		commit bool
	}{
		{"lost write", false},
		{"lost acknowledgment", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			transport := &trackerWriteLoss{RoundTripper: client.HTTP.Transport, path: "/v1/github/branch-update", commit: test.commit}
			client.HTTP.Transport = transport
			snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
			merges := &fakeMerges{base: "B1"}
			clock := time.Now()
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges,
				Reviews: settledReviews(snap), Now: func() time.Time { return clock }}
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) != 1 || merges.updates != 0 {
				t.Fatal(res, err, merges)
			}
			if !test.commit {
				wantRecorded(t, pollMerge(t, poller), "branch-update")
				if merges.updates != 1 || len(transport.requests) != 2 || transport.requests[0] != transport.requests[1] {
					t.Fatal(merges, transport.requests)
				}
				return
			}
			wantRecorded(t, pollMerge(t, poller))
			clock = clock.Add(github.AttemptGrace + time.Second)
			wantRecorded(t, pollMerge(t, poller), "pr-rework")
			wantMergeRework(t, eng, flow.ResumeBranchUpdateFailed, "the head did not move within 15m of the branch-update request")
			if merges.updates != 0 || len(transport.requests) != 1 {
				t.Fatal(merges, transport.requests)
			}
		})
	}
}

func TestPollForbiddenBranchUpdateDetails(t *testing.T) {
	for _, test := range []struct {
		name, base, want    string
		changed, incomplete bool
		compareErr          error
	}{
		{name: "unchanged", base: "B1"},
		{name: "workflow", base: "B1", changed: true, want: "and Workflows: write, because"},
		{name: "compare failed", base: "B1", compareErr: errors.New("compare unavailable"), want: "Metronome could not check"},
		{name: "compare capped", base: "B1", changed: true, incomplete: true, want: "Metronome could not check"},
		{name: "base unknown", want: "Metronome could not check"},
	} {
		t.Run(test.name, func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
			merges := &fakeMerges{base: test.base, workflowChanged: test.changed, compareIncomplete: test.incomplete, compareErr: test.compareErr,
				outcome: github.UpdateOutcome{Status: "forbidden", Message: "Resource not accessible"}}
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges, Reviews: settledReviews(snap)}
			res := pollMerge(t, poller)
			if test.base == "" {
				wantRecorded(t, res, "branch-update", "branch-update-refused")
				assertRefusal(t, poller, res.Recorded[1])
				if slice(t, eng).Status != flow.SliceApproved || len(merges.compares) != 0 {
					t.Fatal(slice(t, eng), merges)
				}
				merges.base = "B2"
				wantRecorded(t, pollMerge(t, poller), "branch-update", "pr-rework")
			} else {
				wantRecorded(t, res, "branch-update", "pr-rework")
				wantMergeRework(t, eng, flow.ResumeBranchUpdateFailed, res.Recorded[1].Request.Detail)
				if !slices.Equal(merges.compares, []string{"acme/app aaa...B1"}) {
					t.Fatal(merges.compares)
				}
			}
			detail := res.Recorded[1].Request.Detail
			if !strings.Contains(detail, "Contents: write") || !strings.Contains(detail, "Resource not accessible") ||
				!strings.Contains(detail, test.want) || (test.want == "" && strings.Contains(detail, "Workflows: write")) {
				t.Fatal(detail)
			}
		})
	}
}

func assertRefusal(t *testing.T, poller github.Poller, action github.Action) {
	t.Helper()
	later := pollMerge(t, poller)
	wantRecorded(t, later)
	for _, output := range []string{action.String(), strings.Join(later.Notes, "\n")} {
		if !strings.Contains(output, "branch update refused") || !strings.Contains(output, "Contents: write") || strings.Contains(output, "back to rework") {
			t.Fatal(output)
		}
	}
}

func TestPollPermissionReworkCapSurvivesBaseCyclesAndRestart(t *testing.T) {
	for _, test := range []string{"same base and head", "base cycles", "new head after restart", "lost repeat permission outcome", "confirmed 422 at capped base"} {
		t.Run(test, func(t *testing.T) {
			events := store.NewMemory()
			clock := time.Now()
			newEngine := func() *flow.Engine {
				eng, err := flow.NewEngine(t.Context(), operatedConfig(), events, func() time.Time { return clock })
				if err != nil {
					t.Fatal(err)
				}
				return eng
			}
			eng := newEngine()
			submittedSlice(t, eng)
			merges := &fakeMerges{base: "B1", outcome: github.UpdateOutcome{Status: "forbidden", Message: "Resource not accessible"}}
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen, HeadChecks: github.ChecksSuccess}
			poller := github.Poller{Client: mergePollClient(eng), Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Merges: merges,
				Reviews: settledReviews(snap), Now: func() time.Time { return clock }}
			pollMerge(t, poller)
			approve := func() {
				result, err := eng.PRApproved(t.Context(), "github", "", "I1.1", snap.HeadSHA, "rev")
				must(t, result, err)
			}
			approve()
			snap.Mergeable, snap.MergeState = "MERGEABLE", "BEHIND"
			first := pollMerge(t, poller)
			wantRecorded(t, first, "branch-update", "pr-rework")
			wantMergeRework(t, eng, flow.ResumeBranchUpdateFailed, first.Recorded[1].Request.Detail)
			if !strings.HasSuffix(first.Recorded[0].RequestID, "update:aaa:B1:1") {
				t.Fatal(first.Recorded)
			}
			if test == "new head after restart" {
				eng = newEngine()
				poller.Client = mergePollClient(eng)
				snap.HeadSHA = "bbb"
			}
			result, err := eng.Claim(t.Context(), "laptop", "", "laptop", "", "")
			must(t, result, err)
			result, err = eng.Submit(t.Context(), "laptop", "", "R2", "metronome/I1.1")
			must(t, result, err)
			pollMerge(t, poller)
			approve()
			if test == "confirmed 422 at capped base" {
				merges.outcome = github.UpdateOutcome{Status: "refused", Message: "branch cannot be updated (HTTP 422)"}
				last := pollMerge(t, poller)
				wantRecorded(t, last, "branch-update", "pr-rework")
				if after := slice(t, eng); after.Status != flow.SliceQueued || last.Recorded[1].Request.TimedOut {
					t.Fatal(after, last.Recorded)
				}
				return
			}
			if test == "lost repeat permission outcome" {
				before := slice(t, eng)
				transport := &trackerWriteLoss{RoundTripper: poller.Client.HTTP.Transport, path: "/v1/github/pr-rework"}
				poller.Client.HTTP.Transport = transport
				res, err := poller.Once(t.Context())
				wantRecorded(t, res, "branch-update")
				if err != nil || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "tracker response unavailable") {
					t.Fatal(res, err)
				}
				eng = newEngine()
				poller.Client = mergePollClient(eng)
				transport.RoundTripper, poller.Client.HTTP.Transport = poller.Client.HTTP.Transport, transport
				clock = clock.Add(github.AttemptGrace - time.Second)
				wantRecorded(t, pollMerge(t, poller))
				clock = clock.Add(2 * time.Second)
				last := pollMerge(t, poller)
				wantRecorded(t, last, "branch-update-refused")
				if len(transport.requests) != 2 || transport.requests[0] != transport.requests[1] || merges.updates != 2 ||
					!last.Recorded[0].Request.TimedOut || last.Recorded[0].Request.Permission {
					t.Fatal(transport.requests, merges)
				}
				after := slice(t, eng)
				if after.Status != flow.SliceApproved || after.Version != before.Version || !after.BranchUpdate.Refused ||
					!slices.Equal(after.PermissionReworkBases, []string{"B1"}) {
					t.Fatal(after)
				}
				later := pollMerge(t, poller)
				wantRecorded(t, later)
				for _, output := range []string{last.Recorded[0].String(), strings.Join(later.Notes, "\n")} {
					if !strings.Contains(output, "branch update refused") || !strings.Contains(output, "the head did not move within 15m") ||
						strings.Contains(output, "back to rework") || strings.Contains(output, "GitHub accepted") || strings.Contains(output, "403") {
						t.Fatal(output)
					}
				}
				return
			}
			ordinal := 2
			if test == "base cycles" {
				merges.base, merges.outcome = "B2", github.UpdateOutcome{Status: "accepted"}
				second := pollMerge(t, poller)
				wantRecorded(t, second, "branch-update")
				if !strings.HasSuffix(second.Recorded[0].RequestID, "update:aaa:B2:2") {
					t.Fatal(second.Recorded)
				}
				currentAttempt := *slice(t, eng).BranchUpdate
				for _, permission := range []bool{false, true} {
					stale := first.Recorded[1].Request
					stale.Permission = permission
					err := poller.Client.Post(t.Context(), "/v1/github/pr-rework", fmt.Sprintf("stale-%t", permission), stale, nil)
					var status *api.StatusError
					attempt := slice(t, eng).BranchUpdate
					if !errors.As(err, &status) || status.Code != http.StatusConflict || attempt == nil || *attempt != currentAttempt {
						t.Fatal(err, attempt)
					}
				}
				merges.base, merges.outcome = "B1", github.UpdateOutcome{Status: "forbidden", Message: "Resource not accessible"}
				ordinal++
			}
			before := slice(t, eng)
			last := pollMerge(t, poller)
			wantRecorded(t, last, "branch-update", "branch-update-refused")
			if !strings.HasSuffix(last.Recorded[0].RequestID, fmt.Sprintf("update:%s:B1:%d", snap.HeadSHA, ordinal)) {
				t.Fatal(last.Recorded)
			}
			after := slice(t, eng)
			if before.Status != flow.SliceApproved || after.Status != before.Status || after.Version != before.Version ||
				!slices.Equal(after.PermissionReworkBases, []string{"B1"}) || merges.updates != ordinal {
				t.Fatal(before, after, merges)
			}
			assertRefusal(t, poller, last.Recorded[1])
		})
	}
}

type liveBaseReworkTransport struct {
	handlerTransport
	posts int
}

func (transport *liveBaseReworkTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost && request.URL.Path == "/v1/github/pr-rework" {
		transport.posts++
	}
	return transport.handlerTransport.RoundTrip(request)
}

type liveBasePoll struct {
	t                 *testing.T
	clock             time.Time
	events            *store.Memory
	eng               *flow.Engine
	poller            github.Poller
	head, stale, tip  string
	updateErr         error
	updates, compares []string
	tracker           liveBaseReworkTransport
}

func newLiveBasePoll(t *testing.T) *liveBasePoll {
	t.Helper()
	fixture := &liveBasePoll{
		t: t, clock: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC), events: store.NewMemory(),
		head: strings.Repeat("a", 40), stale: strings.Repeat("b", 40), tip: strings.Repeat("c", 40),
	}
	fixture.reload()
	submittedSlice(t, fixture.eng)
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: fixture.head, State: github.PROpen, HeadChecks: github.ChecksSuccess,
		Mergeable: "MERGEABLE", MergeState: "CLEAN"}
	fixture.poller.Source = fakeGitHub{"acme/app metronome/I1.1": snap}
	fixture.poller.Reviews = settledReviews(snap)
	fixture.poller.Now = func() time.Time { return fixture.clock }
	fixture.poller.Merges = github.GH{Run: fixture.runGH}
	pollMerge(t, fixture.poller)
	fixture.approve()
	snap.MergeState = "BEHIND"
	return fixture
}

func (fixture *liveBasePoll) reload() {
	fixture.t.Helper()
	eng, err := flow.NewEngine(fixture.t.Context(), flow.DefaultConfig(), fixture.events, func() time.Time { return fixture.clock })
	if err != nil {
		fixture.t.Fatal(err)
	}
	fixture.eng = eng
	fixture.poller.Client = mergePollClient(eng)
	fixture.tracker.handlerTransport = handlerTransport{api.Handler(eng)}
	fixture.poller.Client.HTTP.Transport = &fixture.tracker
}

func (fixture *liveBasePoll) approve() {
	fixture.t.Helper()
	result, err := fixture.eng.PRApproved(fixture.t.Context(), "github", "", "I1.1", fixture.head, "rev")
	must(fixture.t, result, err)
}

func (fixture *liveBasePoll) resubmit() {
	fixture.t.Helper()
	ctx := fixture.t.Context()
	result, err := fixture.eng.Claim(ctx, "laptop", "", "laptop", "", "")
	must(fixture.t, result, err)
	result, err = fixture.eng.Submit(ctx, "laptop", "", "R2", "metronome/I1.1")
	must(fixture.t, result, err)
	pollMerge(fixture.t, fixture.poller)
	fixture.approve()
}

func (fixture *liveBasePoll) runGH(_ context.Context, args ...string) ([]byte, error) {
	switch call := strings.Join(args, " "); call {
	case "api repos/acme/app/pulls/7":
		return fmt.Appendf(nil, `{"base":{"ref":"main","sha":%q}}`, fixture.stale), nil
	case "api repos/acme/app/git/ref/heads/main":
		if fixture.tip == "" {
			return nil, errors.New("base ref unavailable")
		}
		return fmt.Appendf(nil, `{"object":{"sha":%q}}`, fixture.tip), nil
	case "api -X PUT repos/acme/app/pulls/7/update-branch -f expected_head_sha=" + fixture.head:
		fixture.updates = append(fixture.updates, fixture.tip)
		return nil, fixture.updateErr
	case "api repos/acme/app/compare/" + fixture.head + "..." + fixture.tip:
		fixture.compares = append(fixture.compares, call)
		return []byte(`{"files":[{"filename":".github/workflows/check.yml"}]}`), nil
	default:
		fixture.t.Fatalf("unexpected gh call: %s", call)
		return nil, nil
	}
}

func (fixture *liveBasePoll) wantUpdate(action github.Action, base string, ordinal int) {
	fixture.t.Helper()
	keyBase := ""
	if base != "" {
		keyBase = ":" + base
	}
	key := fmt.Sprintf("github:I1.1:acme/app#7:update:%s%s:%d", fixture.head, keyBase, ordinal)
	if action.Request.HeadSHA != fixture.head || action.Request.BaseSHA != base || action.Request.Attempt != ordinal || action.RequestID != key {
		fixture.t.Fatalf("update = %+v, want head %s, base %q, ordinal %d and key %s", action, fixture.head, base, ordinal, key)
	}
}

func TestPollBranchUpdateTracksLiveBaseTip(t *testing.T) {
	fixture := newLiveBasePoll(t)
	first, second := fixture.tip, strings.Repeat("d", 40)
	for index, tip := range []string{first, second} {
		fixture.tip = tip
		result := pollMerge(t, fixture.poller)
		wantRecorded(t, result, "branch-update")
		fixture.wantUpdate(result.Recorded[0], tip, index+1)
		wantRecorded(t, pollMerge(t, fixture.poller))
	}
	if !slices.Equal(fixture.updates, []string{first, second}) {
		t.Fatal(fixture.updates)
	}
}

func TestPollPermissionReworkUsesLiveBaseTip(t *testing.T) {
	fixture := newLiveBasePoll(t)
	fixture.updateErr = errors.New("Resource not accessible by integration (HTTP 403)")
	result := pollMerge(t, fixture.poller)
	wantRecorded(t, result, "branch-update", "pr-rework")
	fixture.wantUpdate(result.Recorded[0], fixture.tip, 1)
	request := result.Recorded[1].Request
	if !request.Permission || request.BaseSHA != fixture.tip || !strings.Contains(request.Detail, "and Workflows: write, because") ||
		!slices.Equal(fixture.compares, []string{"api repos/acme/app/compare/" + fixture.head + "..." + fixture.tip}) {
		t.Fatal(request, fixture.compares)
	}
	if sl := slice(t, fixture.eng); sl.Status != flow.SliceQueued || !slices.Equal(sl.PermissionReworkBases, []string{fixture.tip}) {
		t.Fatal(sl)
	}
}

func TestPollEmptyBasePermissionRefusalAllowsKnownTip(t *testing.T) {
	fixture := newLiveBasePoll(t)
	tip := fixture.tip
	fixture.tip, fixture.updateErr = "", errors.New("Resource not accessible by integration (HTTP 403)")
	first := pollMerge(t, fixture.poller)
	wantRecorded(t, first, "branch-update", "branch-update-refused")
	fixture.wantUpdate(first.Recorded[0], "", 1)
	if sl := slice(t, fixture.eng); sl.Status != flow.SliceApproved || !sl.BranchUpdate.Refused || sl.BranchUpdate.Resolved || len(sl.PermissionReworkBases) != 0 {
		t.Fatal(sl)
	}
	wantRecorded(t, pollMerge(t, fixture.poller))
	fixture.tip, fixture.updateErr = tip, nil
	second := pollMerge(t, fixture.poller)
	wantRecorded(t, second, "branch-update")
	fixture.wantUpdate(second.Recorded[0], tip, 2)
	wantRecorded(t, pollMerge(t, fixture.poller))
	if !slices.Equal(fixture.updates, []string{"", tip}) {
		t.Fatal(fixture.updates)
	}
}

func TestPollEmptyBaseBranchUpdateResolution(t *testing.T) {
	for _, test := range []struct {
		name     string
		update   error
		timedOut bool
	}{
		{"accepted", nil, true},
		{"unknown", errors.New("connection lost"), true},
		{"confirmed 422", errors.New("Head sha was modified (HTTP 422)"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newLiveBasePoll(t)
			tip := fixture.tip
			fixture.tip, fixture.updateErr = "", test.update
			first := pollMerge(t, fixture.poller)
			terminal := first
			if test.timedOut {
				wantRecorded(t, first, "branch-update")
				fixture.tip = tip
				fixture.clock = fixture.clock.Add(github.AttemptGrace - time.Second)
				waiting := pollMerge(t, fixture.poller)
				wantRecorded(t, waiting)
				if !strings.Contains(strings.Join(waiting.Notes, "\n"), "waiting for branch update") || fixture.tracker.posts != 0 {
					t.Fatal(waiting, fixture.tracker.posts)
				}
				fixture.clock = fixture.clock.Add(time.Second)
				terminal = pollMerge(t, fixture.poller)
				wantRecorded(t, terminal, "pr-rework")
			} else {
				wantRecorded(t, first, "branch-update", "pr-rework")
			}
			fixture.wantUpdate(first.Recorded[0], "", 1)
			rework := terminal.Recorded[len(terminal.Recorded)-1]
			request := rework.Request
			if request.Reason != flow.ResumeBranchUpdateFailed || request.BaseSHA != "" || request.Attempt != 1 ||
				request.TimedOut != test.timedOut || request.Permission || fixture.tracker.posts != 1 || !slices.Equal(fixture.updates, []string{""}) ||
				!strings.HasSuffix(rework.RequestID, "rework:"+flow.ResumeBranchUpdateFailed+":"+fixture.head+":1") {
				t.Fatal(rework, fixture.tracker.posts, fixture.updates)
			}
			if test.timedOut && request.Detail != "the head did not move within 15m of the branch-update request" {
				t.Fatal(request.Detail)
			}
			fixture.reload()
			queued := slice(t, fixture.eng)
			if queued.Status != flow.SliceQueued || queued.FailedHead != fixture.head || queued.ReworkReason != flow.ResumeBranchUpdateFailed ||
				queued.BranchUpdate == nil || !queued.BranchUpdate.Resolved || queued.BranchUpdate.BaseSHA != "" || queued.BranchUpdate.Seq != 1 {
				t.Fatal(queued)
			}
			fixture.tip, fixture.updateErr = "", nil
			fixture.resubmit()
			fixture.clock = fixture.clock.Add(github.AttemptGrace)
			suppressed := pollMerge(t, fixture.poller)
			wantRecorded(t, suppressed)
			if after := slice(t, fixture.eng); after.Status != flow.SliceApproved || after.BranchUpdate == nil || *after.BranchUpdate != *queued.BranchUpdate ||
				!strings.Contains(strings.Join(suppressed.Notes, "\n"), "already failed") || fixture.tracker.posts != 1 || len(fixture.updates) != 1 {
				t.Fatal(after, suppressed, fixture.tracker.posts, fixture.updates)
			}
			fixture.tip = tip
			fresh := pollMerge(t, fixture.poller)
			wantRecorded(t, fresh, "branch-update")
			fixture.wantUpdate(fresh.Recorded[0], tip, 2)
			wantRecorded(t, pollMerge(t, fixture.poller))
			if fixture.tracker.posts != 1 || !slices.Equal(fixture.updates, []string{"", tip}) {
				t.Fatal(fixture.tracker.posts, fixture.updates)
			}
		})
	}
}

func newConflictClearPoll(t *testing.T) *commandPoll {
	t.Helper()
	test := newCommandPoll(t, true)
	test.conflict()
	test.snap.HeadSHA, test.snap.Mergeable, test.snap.MergeState = "head-b", "MERGEABLE", "BLOCKED"
	test.snap.HeadAuthor = "pat"
	return test
}

func TestPollClearsConflictBeforeChecksAndReview(t *testing.T) {
	for _, mode := range []string{"pending", "green held", "behind", "failed", "dropped", "expired"} {
		t.Run(mode, func(t *testing.T) {
			test := newConflictClearPoll(t)
			if mode == "dropped" || mode == "expired" {
				run := test.claim()
				var result flow.Result
				var err error
				if mode == "dropped" {
					result, err = test.engine.ReleaseRun(t.Context(), "runner", "", run.RunID)
				} else {
					test.clock = run.LeaseUntil
					result, err = test.engine.Tick(t.Context())
				}
				must(t, result, err)
				if sl := slice(t, test.engine); sl.Status != flow.SliceStalled || !sl.HoldsExecute {
					t.Fatal(sl)
				}
			}
			test.snap.HeadChecks = github.ChecksPending
			want := []string{"rework-cleared"}
			switch mode {
			case "green held":
				test.snap.HeadChecks = github.ChecksSuccess
				test.reviews.activity.Author.Login = "writer"
				test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
				want = append(want, "checks")
			case "behind":
				test.snap.MergeState = "BEHIND"
				policy := "rework"
				result, err := test.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &policy})
				must(t, result, err)
				want = append(want, "pr-rework")
			case "failed":
				test.snap.HeadChecks = github.ChecksFailure
				want = append(want, "checks")
			}
			before := slice(t, test.engine)
			out := test.poll(want...)
			clear := out.Recorded[0]
			if clear.Request.ExpectedHeadSHA != "head-a" || clear.Request.HeadSHA != "head-b" {
				t.Fatal(clear)
			}
			sl := slice(t, test.engine)
			if mode == "behind" || mode == "failed" {
				reason := flow.ResumeBehindBase
				if mode == "failed" {
					reason = flow.ResumeChecksFailed
				}
				if !sl.Rework || sl.ReworkReason != reason || sl.PR.HeadSHA != "head-b" {
					t.Fatal(sl)
				}
				return
			}
			if sl.Status != flow.SlicePROpen || sl.Rework || sl.ReworkReason != "" || sl.PR.HeadSHA != "head-b" ||
				!sl.HoldsReview || sl.HoldsExecute != before.HoldsExecute || !sl.ReworkCycle {
				t.Fatal(sl)
			}
			test.poll()
			if mode == "green held" {
				if sl.ReviewHold == nil || sl.ReviewHold.Kind != "threads" {
					t.Fatal(sl.ReviewHold)
				}
				test.clock = test.clock.Add(time.Second)
				test.reviews.activity.Threads[0].Comments = append(test.reviews.activity.Threads[0].Comments, github.Comment{
					ID: "answer", Author: github.Author{Login: "writer", Person: true}, Body: "Addressed", CreatedAt: test.clock,
				})
				test.poll("ready-for-review")
			} else {
				test.snap.HeadChecks = github.ChecksSuccess
				test.poll("checks", "ready-for-review")
			}
			if sl = slice(t, test.engine); sl.Status != flow.SliceInReview || sl.HoldsExecute || !sl.HoldsReview || sl.ReworkCycle {
				t.Fatal(sl)
			}
			test.poll()
		})
	}
}

func TestPollConflictMergeabilityRetriesSameHead(t *testing.T) {
	for _, state := range []struct{ mergeable, state string }{
		{"UNKNOWN", "BLOCKED"}, {"MERGEABLE", "UNKNOWN"}, {"CONFLICTING", "DIRTY"}, {"MERGEABLE", "DIRTY"}, {"", "CLEAN"},
	} {
		t.Run(state.mergeable+"/"+state.state, func(t *testing.T) {
			test := newConflictClearPoll(t)
			test.snap.Mergeable, test.snap.MergeState = state.mergeable, state.state
			test.poll()
			sl := slice(t, test.engine)
			if sl.Status != flow.SliceQueued || sl.PR.HeadSHA != "head-a" || sl.ReworkReason != flow.ResumeConflictsWithBase {
				t.Fatal(sl)
			}
			test.snap.Mergeable, test.snap.MergeState = "MERGEABLE", "BLOCKED"
			test.poll("rework-cleared", "checks", "ready-for-review")
			if sl = slice(t, test.engine); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "head-b" {
				t.Fatal(sl)
			}
		})
	}
}

func TestPollConflictClearStaleHeadAndRecovery(t *testing.T) {
	test := newConflictClearPoll(t)
	var seq int64
	test.before = func(request *http.Request) {
		if request.URL.Path != "/v1/github/rework-cleared" {
			return
		}
		test.before = nil
		result, err := test.engine.PROpened(t.Context(), "github", "concurrent-head", "I1.1", "acme/app", 7, "head-c")
		must(t, result, err)
		seq = test.engine.LastSeq()
	}
	out, err := test.poller.Once(t.Context())
	if err != nil || len(out.Errors) != 1 || !strings.Contains(out.Errors[0], "expected prior head") {
		t.Fatal(out, err)
	}
	wantRecorded(t, out)
	for _, event := range test.engine.EventsAfter(seq, 0) {
		if event.Type == flow.EvPROpened || event.Type == flow.EvReworkCleared || event.Type == flow.EvChecksCompleted || event.Type == flow.EvPRReadyForReview {
			t.Fatal("stale poll advanced lifecycle", event)
		}
	}
	sl := slice(t, test.engine)
	if sl.Status != flow.SliceQueued || sl.PR.HeadSHA != "head-c" || sl.FailedHead != "head-a" || sl.PR.ChecksRecorded {
		t.Fatal(sl)
	}
	// The original conflict head must not clear even though it differs from recorded C.
	test.snap.HeadSHA = "head-a"
	test.poll()
	if sl = slice(t, test.engine); sl.Status != flow.SliceQueued || sl.PR.HeadSHA != "head-c" {
		t.Fatal(sl)
	}
	test.snap.HeadSHA = "head-c"
	seq = test.engine.LastSeq()
	test.poll("rework-cleared", "checks", "ready-for-review")
	for _, event := range test.engine.EventsAfter(seq, 0) {
		if event.Type == flow.EvPROpened {
			t.Fatal("fresh poll reconstructed recorded head C")
		}
	}
	if sl = slice(t, test.engine); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "head-c" {
		t.Fatal(sl)
	}
}

func TestPollConflictClearPreservesAndCapturesCommands(t *testing.T) {
	test := newConflictClearPoll(t)
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.reviews.activity.Threads = []github.Thread{test.unansweredThread()}
	test.poll("review-command", "rework-cleared", "checks")
	sl := slice(t, test.engine)
	if sl.Status != flow.SlicePROpen || !sl.ReworkCycle || len(sl.ReviewCommands) != 1 || !sl.TracksReviewCommands("acme/app", 7) {
		t.Fatal(sl)
	}
	tracking := sl.CommandTracking
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("B", "sam", "Address B"))
	test.poll("review-command", "ready-for-review", "review-rework")
	sl = slice(t, test.engine)
	if len(sl.ReviewCommands) != 2 || sl.CommandTracking.Since != tracking.Since || !sl.ReworkCycle {
		t.Fatal(sl)
	}
	test.reviews.activity.Threads[0].Resolved = true
	test.poll()
	if sl = slice(t, test.engine); sl.ReworkReason != flow.ResumeReviewCommand || len(sl.ReviewCommands) != 2 {
		t.Fatal(sl)
	}
}

func TestPollNonConflictReworkNeedsGreenHead(t *testing.T) {
	for _, reason := range []string{"comments", "command", "changes", "checks", "behind"} {
		t.Run(reason, func(t *testing.T) {
			test := newCommandPoll(t, true)
			var result flow.Result
			var err error
			switch reason {
			case "changes":
				result, err = test.engine.PRChangesRequested(t.Context(), "github", "", "I1.1", "rev")
			case "checks":
				result, err = test.engine.ChecksCompleted(t.Context(), "github", "", "I1.1", "head-a", false)
			case "behind":
				result, err = test.engine.PRRework(t.Context(), "github", "", "I1.1", "head-a", flow.ResumeBehindBase, "", flow.ReworkOutcome{})
			default:
				result, err = test.engine.ReviewRework(t.Context(), "github", "", "I1.1", "head-a", reason, "sam", []flow.ReviewComment{
					{ID: "note", Kind: "conversation", Author: "sam", Text: "Address this", CreatedAt: test.clock},
				})
			}
			must(t, result, err)
			prior := slice(t, test.engine)
			test.snap.HeadSHA, test.snap.Mergeable, test.snap.MergeState, test.snap.HeadChecks = "head-b", "MERGEABLE", "BLOCKED", github.ChecksPending
			test.poll()
			if sl := slice(t, test.engine); sl.Status != prior.Status || sl.PR.HeadSHA != "head-a" || sl.ReworkReason != prior.ReworkReason {
				t.Fatal(sl)
			}
			test.snap.HeadChecks = github.ChecksSuccess
			test.poll("rework-fixed")
			if sl := slice(t, test.engine); sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "head-b" {
				t.Fatal(sl)
			}
		})
	}
}

func TestPollDoesNotClearActiveConflictRun(t *testing.T) {
	for _, flagged := range []bool{false, true} {
		t.Run(fmt.Sprint(flagged), func(t *testing.T) {
			test := newConflictClearPoll(t)
			run := test.claim()
			if flagged {
				result, err := test.engine.FlagRun(t.Context(), "runner", "", run.RunID, flow.AskDecide, "Proceed?", "pat")
				must(t, result, err)
			}
			before := slice(t, test.engine)
			test.poll()
			if sl := slice(t, test.engine); sl.Status != before.Status || sl.PR.HeadSHA != "head-a" || !sl.Rework {
				t.Fatal(sl)
			}
		})
	}
}

func TestPollUnknownConflictStillCapturesCommands(t *testing.T) {
	test := newConflictClearPoll(t)
	test.snap.Mergeable = "UNKNOWN"
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.poll("review-command")
	sl := slice(t, test.engine)
	if sl.Status != flow.SliceQueued || sl.PR.HeadSHA != "head-a" || len(sl.ReviewCommands) != 1 || !sl.ReworkCycle {
		t.Fatal(sl)
	}
}

func TestPollTopLevelFixDoesNotExemptMergeThreads(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
			reviews := settledReviews(snap)
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			if existing {
				wantRecorded(t, pollMerge(t, poller), "merge-ready")
			}
			opener := github.Comment{ID: "open", Body: "Please fix", CreatedAt: eng.Now(), Author: github.Author{Login: "sam", Person: true}}
			command := opener
			command.ID = "fix"
			command.Body = "/metronome fix"
			command.CreatedAt = opener.CreatedAt.Add(time.Second)
			reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{opener}}}
			reviews.activity.Conversation = []github.Comment{command}
			out := pollMerge(t, poller)
			if existing {
				wantRecorded(t, out, "merge-ready")
			} else {
				wantRecorded(t, out)
			}
			if sl := slice(t, eng); sl.MergeAsk != nil || sl.Status != flow.SliceApproved {
				t.Fatal(sl)
			}
		})
	}
}
