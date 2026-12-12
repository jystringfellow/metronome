package github

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const requiredFailure = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-12-01T09:00:00Z","isRequired":true,"checkSuite":{"workflowRun":{"databaseId":47120291675,"workflow":{"name":"CI"}}}}`
const optionalFailure = `{"__typename":"CheckRun","name":"lint","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-12-01T09:01:00Z","isRequired":false,"checkSuite":{"workflowRun":{"databaseId":2,"workflow":{"name":"CI"}}}}`
const optionalStatus = `{"__typename":"StatusContext","context":"external","state":"FAILURE","createdAt":"2026-12-01T09:02:00Z","isRequired":false}`

func checkPage(oid string, next bool, checks ...string) string {
	return fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"headRefOid":"aaa","commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":%t,"endCursor":"cursor"},"nodes":[%s]}}}}]}}}}}`, oid, next, strings.Join(checks, ","))
}

func TestGHRequiredChecks(t *testing.T) {
	const wantQuery = `query($owner:String!,$name:String!,$number:Int!,$endCursor:String){repository(owner:$owner,name:$name){pullRequest(number:$number){headRefOid commits(last:1){nodes{commit{oid statusCheckRollup{contexts(first:100,after:$endCursor){pageInfo{hasNextPage endCursor} nodes{__typename ... on CheckRun{name status conclusion startedAt completedAt isRequired(pullRequestNumber:$number) checkSuite{workflowRun{databaseId workflow{name}}}} ... on StatusContext{context state createdAt isRequired(pullRequestNumber:$number)}}}}}}}}}}`
	gh, done := exchanges(t, []ghExchange{{args: []string{"api", "graphql", "--paginate", "-f", "query=" + wantQuery,
		"-f", "owner=acme", "-f", "name=app", "-F", "number=7"}, response: checkPage("aaa", false, requiredFailure, optionalFailure, optionalStatus)}})
	snap := open("aaa", ChecksPending)
	if err := gh.RequiredChecks(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	done()
	if !snap.ChecksRead || !snap.AnyRequired || snap.HeadChecks != ChecksFailure || snap.FailedAt.Format(time.RFC3339) != "2026-12-01T09:00:00Z" ||
		snap.RerunBaseline.Format(time.RFC3339) != "2026-12-01T09:02:00Z" || len(snap.Unrerunnable) != 0 ||
		!reflect.DeepEqual(snap.RerunScope, RerunScope{Scoped: true, Runs: []int64{47120291675}}) || !slices.Equal(snap.NonRequiredFailing, []string{"external", "lint"}) {
		t.Fatal(snap)
	}
}

func TestGHRequiredChecksPaginationAndFallback(t *testing.T) {
	first := checkPage("aaa", true, optionalFailure)
	second := checkPage("aaa", false, requiredFailure)
	noRollup := `{"data":{"repository":{"pullRequest":{"headRefOid":"aaa","commits":{"nodes":[{"commit":{"oid":"aaa","statusCheckRollup":null}}]}}}}}`
	for _, test := range []struct {
		name, body string
		runErr     error
		want       Checks
		fallback   bool
	}{
		{name: "second page fails a required check", body: first + "\n" + second, want: ChecksFailure},
		{name: "second page GraphQL errors", body: first + `{"errors":[{"message":"read failed"}]}`, fallback: true},
		{name: "second page head mismatch", body: first + checkPage("bbb", false, requiredFailure), fallback: true},
		{name: "second page malformed", body: first + `{`, fallback: true},
		{name: "second page missing", body: first, fallback: true},
		{name: "second page null rollup", body: first + noRollup, fallback: true},
		{name: "gh error", runErr: errors.New("unavailable"), fallback: true},
		{name: "null pull request", body: `{"data":{"repository":{"pullRequest":null}}}`, fallback: true},
		{name: "null required flag", body: strings.Replace(second, `"isRequired":true`, `"isRequired":null`, 1), fallback: true},
		{name: "null rollup", body: noRollup, want: ChecksNone},
		{name: "no required checks", body: checkPage("aaa", false, optionalFailure, optionalStatus), want: ChecksFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap := open("aaa", ChecksFailure)
			snap.FailedAt = time.Date(2026, 12, 1, 9, 1, 0, 0, time.UTC)
			snap.Unrerunnable = []string{"rollup context"}
			original := *snap
			gh := GH{Run: func(context.Context, ...string) ([]byte, error) { return []byte(test.body), test.runErr }}
			err := gh.RequiredChecks(t.Context(), snap)
			if test.fallback {
				if err == nil || !reflect.DeepEqual(*snap, original) {
					t.Fatal(snap, err)
				}
				return
			}
			if err != nil || !snap.ChecksRead || snap.HeadChecks != test.want {
				t.Fatal(snap, err)
			}
			if test.body == first+"\n"+second {
				if !snap.AnyRequired || !slices.Equal(snap.NonRequiredFailing, []string{"lint"}) || !slices.Equal(snap.RerunScope.Runs, []int64{47120291675}) {
					t.Fatal(snap)
				}
			} else if snap.AnyRequired || snap.RerunScope.Scoped || len(snap.NonRequiredFailing) > 0 {
				t.Fatal(snap)
			}
		})
	}
}

func TestRequiredCheckRerunWiring(t *testing.T) {
	optionalInRequiredRun := strings.NewReplacer(`"lint"`, `"other lint"`, `"databaseId":2`, `"databaseId":47120291675`).Replace(optionalFailure)
	for _, test := range []struct {
		name, response string
		want           []string
		noMatch        bool
	}{
		{name: "scoped", response: checkPage("aaa", false, requiredFailure, optionalInRequiredRun, optionalFailure), want: []string{"47120291675"}},
		{name: "none required", response: checkPage("aaa", false, strings.Replace(requiredFailure, `"isRequired":true`, `"isRequired":false`, 1), optionalFailure), want: []string{"47120291675", "2"}},
		{name: "fallback", response: `{"errors":[{}]}`, want: []string{"47120291675", "2"}},
		{name: "unmatched required run", response: checkPage("aaa", false, strings.Replace(requiredFailure, `47120291675`, `3`, 1), optionalFailure), noMatch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var posts []string
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[1] {
				case "graphql":
					return []byte(test.response), nil
				case "-X":
					if args[2] == "GET" {
						return []byte(`{"total_count":2,"workflow_runs":[{"id":47120291675,"status":"completed","conclusion":"failure"},{"id":2,"status":"completed","conclusion":"failure"}]}`), nil
					}
					posts = append(posts, args[3])
				}
				return nil, nil
			}}
			snap := open("aaa", ChecksFailure)
			_ = gh.RequiredChecks(t.Context(), snap)
			err := gh.RerunFailedChecks(t.Context(), snap.Repo, snap.HeadSHA, snap.RerunScope)
			var want []string
			for _, id := range test.want {
				want = append(want, "repos/acme/app/actions/runs/"+id+"/rerun-failed-jobs")
			}
			if !slices.Equal(posts, want) || (err != nil) != test.noMatch {
				t.Fatal(posts, err)
			}
		})
	}
}

func TestReconcileNeedsCurrentGreenOnRecordedHead(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SlicePROpen, flow.SliceInReview} {
		t.Run(string(status), func(t *testing.T) {
			sl := inReview("aaa")
			sl.Status = status
			snap := open("aaa", ChecksPending)
			snap.Reviews = []Review{{ID: "review-1", Author: "rev", State: ReviewApproved, CommitSHA: "aaa"}}
			if actions, _ := Reconcile(sl, snap); len(actions) != 0 {
				t.Fatal(actions)
			}
			settings := flow.DefaultReviewSettings()
			activity := &Activity{HeadSHA: "aaa"}
			if verdict, _, _, err := reviewVerdict(sl, settings, flow.MergeSettings{}, snap, activity, time.Time{}, nil, approvalCover{}); verdict != nil || err != nil {
				t.Fatal(verdict, err)
			}
			snap.HeadChecks = ChecksSuccess
			want := []string{"approved"}
			if status == flow.SlicePROpen {
				want = []string{"ready-for-review", "approved"}
			}
			if actions, _ := Reconcile(sl, snap); !slices.Equal(events(actions), want) {
				t.Fatal(actions)
			}
			if verdict, _, _, err := reviewVerdict(sl, settings, flow.MergeSettings{}, snap, activity, time.Time{}, nil, approvalCover{}); verdict == nil || verdict.Event != "approved" || err != nil {
				t.Fatal(verdict, err)
			}
		})
	}
}
