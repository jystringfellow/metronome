package cli_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type branchPRs map[string]*github.Snapshot

func (b branchPRs) PRForBranch(_ context.Context, _, branch string) (*github.Snapshot, error) {
	return b[branch], nil
}

func (b branchPRs) Activity(_ context.Context, repo string, number int) (*github.Activity, error) {
	for _, snap := range b {
		if snap.Repo == repo && snap.Number == number {
			return fixtureActivity(snap), nil
		}
	}
	return nil, nil
}

func fixtureActivity(snap *github.Snapshot) *github.Activity {
	return &github.Activity{ReviewDecision: snap.ReviewDecision, ReviewDecisionUnknown: snap.ReviewDecisionUnknown, Visibility: "PRIVATE", Viewer: "example[bot]", HeadSHA: snap.HeadSHA}
}

func (branchPRs) CanWrite(context.Context, string, string) (bool, error) { return false, nil }
func (branchPRs) ReplyToThread(context.Context, string, int, string, string) (string, error) {
	return "", nil
}
func (branchPRs) ResolveThread(context.Context, string, string) error { return nil }
func (branchPRs) CommentOnPR(context.Context, string, int, string) (string, error) {
	return "", nil
}

type discoveringPRs struct{ calls chan string }

func (source discoveringPRs) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	return nil, nil
}

func (source discoveringPRs) BranchPR(_ context.Context, repo, branch string, _ github.BranchPRScope) (*github.PullRequest, error) {
	select {
	case source.calls <- repo + " " + branch:
	default:
	}
	return &github.PullRequest{Snapshot: github.Snapshot{Repo: repo, Number: 42, HeadSHA: "abc1234", State: github.PROpen}}, nil
}

func (e *env) poll(prs github.Source, args ...string) (string, int) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	code := cli.RunWithDeps(context.Background(),
		append([]string{"--server", "http://metronome.test", "--as", "github", "github", "poll"}, args...),
		&out, &errOut, cli.Deps{HTTP: e.http, GitHub: prs})
	return out.String() + errOut.String(), code
}

func submitBranchWithoutPR(e *env) {
	e.t.Helper()
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}})
	e.ok("pat", "backlog", "sync", backlog)
	e.ok("pat", "plan", "start")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("laptop", "next", "--runner", "laptop")
	e.ok("laptop", "submit", "R1", "--branch", "metronome/I1.1")
}

func TestGitHubPollDiscoversUnlinkedBranchPR(t *testing.T) {
	e := newEnv(t)
	submitBranchWithoutPR(e)
	source := discoveringPRs{calls: make(chan string, 1)}
	if out, code := e.poll(source); code != 0 || !strings.Contains(out, "recorded I1.1 pr-opened acme/app#42") {
		t.Fatalf("poll exited %d:\n%s", code, out)
	}
	select {
	case got := <-source.calls:
		if got != "acme/app metronome/I1.1" {
			t.Fatal(got)
		}
	default:
		t.Fatal("poll did not use branch discovery")
	}
	if pr := e.board().Slices[0].PR; pr == nil || pr.Number != 42 {
		t.Fatal(pr)
	}
}

func TestGitHubPollMovesASliceThroughReviewFromTheCommandLine(t *testing.T) {
	e := newEnv(t)
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Add export", Owner: "pat", PredictedTier: intp(1)}}})
	e.ok("pat", "backlog", "sync", backlog)
	e.ok("agent", "plan", "start")
	slices := e.file("slices.json", []flow.SliceSpec{{Title: "API endpoint", Repo: "acme/app", Approvers: []string{"rev"}}})
	e.ok("agent", "plan", "propose", "I1", "--slices", slices)
	e.ok("pat", "plan", "approve", "I1", "--tier", "1")
	e.ok("laptop", "next", "--runner", "laptop")
	e.ok("laptop", "submit", "R1", "--branch", "metronome/I1.1")

	prs := branchPRs{"metronome/I1.1": {Repo: "acme/app", Number: 42, HeadSHA: "abc1234567", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
	out, code := e.poll(prs)
	if code != 0 {
		t.Fatalf("poll exited %d:\n%s", code, out)
	}
	for _, want := range []string{"recorded I1.1 pr-opened acme/app#42 at abc1234", "recorded I1.1 checks green at abc1234", "recorded I1.1 ready-for-review"} {
		if !strings.Contains(out, want) {
			t.Fatalf("poll output lacks %q:\n%s", want, out)
		}
	}
	if u := e.board().Usage; u.Execute != 0 || u.Review != 1 {
		t.Fatalf("usage in review = %+v", u)
	}

	snap := prs["metronome/I1.1"]
	snap.HeadChecks = github.ChecksFailure
	if out, code := e.poll(prs); code != 0 || !strings.Contains(out, "checks failed") {
		t.Fatalf("poll exited %d:\n%s", code, out)
	}
	snap.HeadSHA, snap.HeadChecks, snap.HeadAuthor = "cccccccc", github.ChecksSuccess, "sam"
	if out, code := e.poll(prs); code != 0 || !strings.Contains(out, "recorded I1.1 back in review at ccccccc, fixed outside a run by sam") {
		t.Fatalf("poll exited %d:\n%s", code, out)
	}
	snap.Reviews = []github.Review{{ID: "PRR_1", Author: "rev", State: github.ReviewApproved, CommitSHA: "cccccccc", SubmittedAt: time.Now()}}
	if out, code := e.poll(prs); code != 0 || !strings.Contains(out, "recorded I1.1 approved by rev at ccccccc") {
		t.Fatalf("poll exited %d:\n%s", code, out)
	}
	if out, code := e.poll(prs); code != 0 || strings.Contains(out, "recorded") {
		t.Fatalf("a repeat poll exited %d and recorded:\n%s", code, out)
	}
}

func stalledReworkEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Add export", Owner: "pat", Slices: []flow.SliceSpec{{Title: "API endpoint", Repo: "acme/app"}}}}})
	e.ok("pat", "backlog", "sync", backlog)
	e.ok("agent", "plan", "start")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("laptop", "next", "--runner", "laptop")
	e.ok("laptop", "submit", "R1", "--branch", "metronome/I1.1")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "aaa")
	e.ok("github", "github", "checks", "--slice", "I1.1", "--head", "aaa", "--failure")
	return e
}

func TestGitHubReworkFixedCommand(t *testing.T) {
	e := stalledReworkEnv(t)
	out := e.ok("github", "github", "rework-fixed", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "ccc", "--by", "sam")
	for _, want := range []string{"pr_opened", "checks_completed", "rework_fixed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q lacks %q", out, want)
		}
	}
	if out := e.ok("github", "help"); !strings.Contains(out, "github rework-fixed") {
		t.Fatal(out)
	}
}

func TestGitHubReworkFixedOnAGreenRerun(t *testing.T) {
	e := stalledReworkEnv(t)
	args := []string{"github", "rework-fixed", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "aaa"}
	if out, code := e.run("github", append(args, "--by", "sam")...); code == 0 || !strings.Contains(out, "nothing was pushed") {
		t.Fatalf("rework-fixed with --by exited %d: %s", code, out)
	}
	if sl := e.board().Slices[0]; sl.Status != flow.SliceStalled || sl.ReworkReason != flow.ResumeChecksFailed {
		t.Fatal(sl)
	}
	out := e.ok("github", args...)
	if !strings.Contains(out, "checks_completed") || !strings.Contains(out, "rework_fixed") || strings.Contains(out, "pr_opened") {
		t.Fatal(out)
	}
	if sl := e.board().Slices[0]; sl.Status != flow.SliceInReview || sl.PR.HeadSHA != "aaa" {
		t.Fatal(sl)
	}
}

func TestGitHubReworkFixedRestoresRecordedApproval(t *testing.T) {
	for _, bind := range []bool{true, false} {
		name := "current occurrence"
		if bind {
			name = "explicit occurrence"
		}
		t.Run(name, func(t *testing.T) {
			e := stalledReworkEnv(t)
			args := []string{"github", "rework-fixed", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "aaa"}
			e.ok("github", args...)
			e.ok("github", "github", "approved", "--slice", "I1.1", "--head", "aaa", "--by", "rev")
			e.ok("github", "github", "checks", "--slice", "I1.1", "--head", "aaa", "--failure")
			client := api.Client{BaseURL: e.serverURL(), Actor: "github", HTTP: e.http}
			req := api.GitHubRequest{SliceID: "I1.1", HeadSHA: "aaa", Reason: flow.ResumeChecksFailedAfterApproval}
			var queued flow.Result
			if err := client.Post(t.Context(), "/v1/github/pr-rework", "red", req, &queued); err != nil {
				t.Fatal(err)
			}
			if out, code := e.run("github", append(args, "--rework-event", "stale")...); code == 0 || !strings.Contains(out, "not the current rework") {
				t.Fatalf("stale restore exited %d: %s", code, out)
			}
			if bind {
				args = append(args, "--rework-event", e.board().Slices[0].ReworkEvent)
			}
			if out := e.ok("github", args...); !strings.Contains(out, "pr_approved") || strings.Contains(out, "pr_opened") {
				t.Fatal(out)
			}
			if sl := e.board().Slices[0]; sl.Status != flow.SliceApproved || sl.PR.ApprovedBy != "rev" {
				t.Fatal(sl)
			}
			if out := e.ok("github", "help"); !strings.Contains(out, "checks_failed slice turns green on a rerun, it returns to review") || !strings.Contains(out, "checks_failed_after_approval slice turns green on a rerun, it restores the recorded approval") {
				t.Fatal(out)
			}
		})
	}
}

func TestGitHubPollRefusesANegativeInterval(t *testing.T) {
	e := newEnv(t)
	if out, code := e.poll(branchPRs{}, "--every", "-1m"); code != 2 || !strings.Contains(out, "--every") {
		t.Fatalf("poll --every -1m exited %d:\n%s", code, out)
	}
}

func TestGitHubPollReviewPageBudget(t *testing.T) {
	const fallback = "required-check data unavailable"
	e := newEnv(t)
	submitBranchWithoutPR(e)
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "aaa")
	if out, code := e.poll(branchPRs{}, "--review-page-budget", "0"); code != 2 || !strings.Contains(out, "--review-page-budget must be at least 1") {
		t.Fatal(out, code)
	}
	var calls int
	var fail bool
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "isRequired") {
			return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"aaa","commits":{"nodes":[{"commit":{"oid":"aaa","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[{"__typename":"StatusContext","context":"CI","state":"SUCCESS","isRequired":true}]}}}}]}}}}}`), nil
		}
		if args[0] == "pr" && args[1] == "list" {
			return []byte(`[{"number":7,"state":"OPEN","reviewDecision":"","headRefOid":"aaa","statusCheckRollup":[{"__typename":"StatusContext","context":"CI","state":"SUCCESS"}]}]`), nil
		}
		calls++
		if fail {
			return nil, errors.New("unavailable")
		}
		if !strings.Contains(strings.Join(args, " "), "withThreads=") {
			return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"aaa","reviewThreads":{"totalCount":1,"nodes":[{"id":"T1","comments":{}}],"pageInfo":{"hasNextPage":true}},"comments":{},"reviews":{}}}}}`), nil
		}
		return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"aaa","reviewThreads":{"totalCount":1,"nodes":[{"id":"T1","comments":{}}]},"comments":{},"reviews":{}}}}}`), nil
	}}
	if out, code := e.poll(gh, "--review-page-budget", "1"); code != 1 || calls != 1 || strings.Contains(out, fallback) || !strings.Contains(out, "reviewThreads 1/1 (budget exhausted)") {
		t.Fatal(out, code, calls)
	}
	calls = 0
	if out, code := e.poll(gh); code != 0 || calls != 2 || strings.Contains(out, fallback) {
		t.Fatal(out, code, calls)
	}
	calls, fail = 0, true
	out, code := e.poll(gh)
	if code != 1 || calls != 1 || strings.Contains(out, fallback) || strings.Count(out, "incomplete GitHub review data") != 1 {
		t.Fatal(out, code, calls)
	}
	for _, part := range []string{"reviewThreads", "thread comments", "comments", "reviews"} {
		if !strings.Contains(out, part+" 0/? (error: unavailable)") {
			t.Fatal(out, part)
		}
	}
}

func TestGitHubPollDroppedPRClosedWindowFlag(t *testing.T) {
	e := newEnv(t)
	for _, value := range []string{"168h", "1s", "1000ms", "1.5m"} {
		if out, code := e.poll(branchPRs{}, "--dropped-pr-closed-window", value); code != 0 {
			t.Fatal(value, code, out)
		}
	}
	for _, args := range [][]string{
		{"--dropped-pr-closed-window"}, {"--dropped-pr-closed-window", "bad"}, {"--dropped-pr-closed-window", ""},
		{"--dropped-pr-closed-window", "0s"}, {"--dropped-pr-closed-window", "-1s"}, {"--dropped-pr-closed-window", "1ms"}, {"--dropped-pr-closed-window", "1500ms"}, {"--dropped-pr-closed-window", "999999999999999h"},
	} {
		if out, code := e.poll(branchPRs{}, args...); code != 2 || !strings.Contains(out, "dropped-pr-closed-window") {
			t.Fatal(args, code, out)
		}
	}
	var out bytes.Buffer
	if code := cli.Run(t.Context(), []string{"help"}, &out, &out); code != 0 || !strings.Contains(out.String(), "--dropped-pr-closed-window 168h") {
		t.Fatal(code, out.String())
	}
}
