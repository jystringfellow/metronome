package github

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRunGHWithNoEnvironStripsSlackToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntest \"${METRONOME_SLACK_BOT_TOKEN-unset}:${METRONOME_SLACK_APP_TOKEN-unset}\" = unset:unset\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
	t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
	if _, err := runGH(t.Context(), nil, "acme/example", "pr", "list"); err != nil {
		t.Fatal("gh inherited the Slack token", err)
	}
}

const prList = `[
  {"number": 3, "headRefOid": "old", "isDraft": false, "state": "CLOSED", "updatedAt": "2026-11-26T10:00:00Z", "reviews": [], "statusCheckRollup": []},
  {"number": 7, "url": "https://git.example.com/acme/app/pull/7", "headRefOid": "aaa", "isDraft": true, "state": "OPEN", "updatedAt": "2026-11-26T09:00:00Z",
   "reviews": [
     {"id": "PRR_1", "author": {"login": "rev"}, "state": "APPROVED", "submittedAt": "2026-11-26T09:30:00Z", "commit": {"oid": "aaa"}},
     {"id": "", "author": {"login": "bot"}, "state": "COMMENTED", "submittedAt": "2026-11-26T09:31:00Z", "commit": {"oid": "aaa"}}
   ],
   "statusCheckRollup": [
     {"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"},
     {"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SKIPPED"},
     {"__typename": "StatusContext", "state": "SUCCESS"}
   ]}
]`

func TestParsePRListPrefersTheOpenPRAndKeepsURLAndReviewCommits(t *testing.T) {
	snap, err := ParsePRList("acme/app", []byte(prList))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Number != 7 || snap.HeadSHA != "aaa" || !snap.Draft || snap.State != PROpen || snap.HeadChecks != ChecksSuccess || snap.UpdatedAt.Format(time.RFC3339) != "2026-11-26T09:00:00Z" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.WebURL != "https://git.example.com/acme/app/pull/7" {
		t.Fatalf("snapshot URL = %q", snap.WebURL)
	}
	if len(snap.Reviews) != 2 || snap.Reviews[0].CommitSHA != "aaa" || snap.Reviews[0].Author != "rev" {
		t.Fatalf("reviews = %+v", snap.Reviews)
	}
	if snap.Reviews[1].ID == "" {
		t.Fatal("a review GitHub gives no ID still needs one, since request IDs are built from it")
	}
}

func TestParsePRListKeepsMergeDetails(t *testing.T) {
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const at = "2026-11-26T09:00:00Z"
	data := `[{"number":1,"headRefOid":"h","state":"MERGED","updatedAt":"` + at + `","mergedAt":"` + at + `","mergeCommit":{"oid":"` + commit + `"},"mergedBy":{"login":"pat","is_bot":false},"reviews":[],"statusCheckRollup":[]}]`
	snap, err := ParsePRList("acme/app", []byte(data))
	if err != nil || snap.MergedBy != "pat" || snap.MergeCommit != commit || snap.MergedAt.Format(time.RFC3339) != at {
		t.Fatalf("snapshot = %+v, err = %v", snap, err)
	}
	for _, status := range []flow.SliceStatus{flow.SliceApproved, flow.SliceInReview} {
		sl := flow.Slice{ID: "I1.1", Status: status, PR: &flow.PR{Repo: "acme/app", Number: 1, HeadSHA: "h"}}
		actions, notes := Reconcile(sl, snap)
		if len(actions) != 1 || actions[0].Event != "merged" || actions[0].Request.MergeCommit != commit || !actions[0].Request.MergedAt.Equal(snap.MergedAt) {
			t.Fatal(actions, notes)
		}
	}
}

func TestParsePRListHeadAuthor(t *testing.T) {
	for commits, want := range map[string]string{
		`[{"oid":"old","authors":[{"login":"pat"}]},{"oid":"h","authors":[{}, {"login":"sam"},{"login":"rev"}]}]`: "sam",
		`[{"oid":"old","authors":[{"login":"pat"}]}]`:                                                             "",
		`[{"oid":"h","authors":[{}]}]`:                                                                            "",
	} {
		snap, err := ParsePRList("acme/app", []byte(`[{"number":7,"headRefOid":"h","state":"OPEN","commits":`+commits+`}]`))
		if err != nil || snap.HeadAuthor != want {
			t.Fatalf("snapshot = %+v, err = %v, want author %q", snap, err, want)
		}
	}
}

func TestParsePRListWithNoPRs(t *testing.T) {
	snap, err := ParsePRList("acme/app", []byte(`[]`))
	if err != nil || snap != nil {
		t.Fatalf("snapshot = %+v, err = %v", snap, err)
	}
}

func TestParsePRListReviewDecisionPresence(t *testing.T) {
	for _, test := range []struct {
		field    string
		decision string
		unknown  bool
	}{
		{"", "", true},
		{`,"reviewDecision":null`, "", true},
		{`,"reviewDecision":""`, "", false},
		{`,"reviewDecision":"APPROVED"`, "APPROVED", false},
	} {
		snap, err := ParsePRList("acme/app", []byte(`[{"number":7,"state":"OPEN"`+test.field+`}]`))
		if err != nil || snap.ReviewDecision != test.decision || snap.ReviewDecisionUnknown != test.unknown {
			t.Fatalf("field %q: snapshot = %+v, err = %v", test.field, snap, err)
		}
	}
}

func TestHeadChecksTakeTheWorstResult(t *testing.T) {
	cases := map[string]Checks{
		`[]`: ChecksNone,
		`[{"__typename":"CheckRun","name":"c1","status":"COMPLETED","conclusion":"SUCCESS"},{"__typename":"CheckRun","name":"c2","status":"IN_PROGRESS"}]`:    ChecksPending,
		`[{"__typename":"CheckRun","name":"c3","status":"COMPLETED","conclusion":"FAILURE"},{"__typename":"CheckRun","name":"c4","status":"IN_PROGRESS"}]`:    ChecksFailure,
		`[{"__typename":"CheckRun","name":"c5","status":"COMPLETED","conclusion":"CANCELLED"}]`:                                                               ChecksFailure,
		`[{"__typename":"CheckRun","name":"c6","status":"COMPLETED","conclusion":"NEUTRAL"},{"__typename":"StatusContext","context":"s7","state":"PENDING"}]`: ChecksPending,
		`[{"__typename":"StatusContext","context":"s8","state":"ERROR"}]`:                                                                                     ChecksFailure,
	}
	for rollup, want := range cases {
		data := `[{"number":1,"headRefOid":"h","state":"OPEN","updatedAt":"2026-11-26T09:00:00Z","reviews":[],"statusCheckRollup":` + rollup + `}]`
		snap, err := ParsePRList("acme/app", []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		if snap.HeadChecks != want {
			t.Errorf("%s: checks = %s, want %s", rollup, snap.HeadChecks, want)
		}
	}
}

func TestGHAsksForThePRsOfOneBranch(t *testing.T) {
	var got []string
	g := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`[{"number":7,"state":"OPEN","reviewDecision":"REVIEW_REQUIRED"}]`), nil
	}}
	if snap, err := g.PRForBranch(context.Background(), "acme/app", "metronome/I1.1"); err != nil || snap.ReviewDecision != "REVIEW_REQUIRED" {
		t.Fatal(snap, err)
	}
	want := []string{"pr", "list", "--repo", "acme/app", "--head", "metronome/I1.1", "--state", "all", "--limit", "10", "--json", prFields}
	if !slices.Equal(got, want) || !slices.Contains(strings.Split(got[len(got)-1], ","), "reviewDecision") {
		t.Fatalf("gh %v", got)
	}
}

func TestOnlyTheLatestRunOfEachCheckCounts(t *testing.T) {
	data := `[{"number":1,"headRefOid":"h","state":"OPEN","updatedAt":"2026-11-26T09:00:00Z","reviews":[],"statusCheckRollup":[
	  {"__typename":"CheckRun","workflowName":"ci","name":"test","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-11-26T09:00:00Z"},
	  {"__typename":"CheckRun","workflowName":"ci","name":"test","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-11-26T09:05:00Z"},
	  {"__typename":"CheckRun","workflowName":"lint","name":"test","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-11-26T09:00:00Z"}
	]}]`
	snap, err := ParsePRList("acme/app", []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if snap.HeadChecks != ChecksSuccess {
		t.Fatalf("a cancelled run superseded by a passing one gives %s", snap.HeadChecks)
	}
}
