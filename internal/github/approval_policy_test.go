package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRecordApprovalEvidence(t *testing.T) {
	for _, test := range []struct {
		name, login                                                   string
		person, bot, confirmed, auto, write, permissionError, overlap bool
		kind                                                          string
		calls                                                         int
		skip                                                          bool
	}{
		{name: "defaults no permission calls", login: "pat", person: true},
		{name: "verified human", login: "pat", person: true, confirmed: true, auto: true, write: true, kind: "human", calls: 1},
		{name: "read only unverified", login: "pat", person: true, confirmed: true, auto: true, calls: 1},
		{name: "permission error unverified", login: "pat", person: true, confirmed: true, auto: true, permissionError: true, calls: 1},
		{name: "unknown unverified", login: "pat", confirmed: true, auto: true},
		{name: "unlisted bot unverified", login: "other[bot]", bot: true, confirmed: true, auto: true},
		{name: "delegate", login: "team[bot]", bot: true, confirmed: true, auto: true, kind: "delegate"},
		{name: "overlap delegate", login: "team[bot]", bot: true, confirmed: true, auto: true, overlap: true, kind: "delegate"},
		{name: "non auto overlap refused", login: "team[bot]", confirmed: true, overlap: true, skip: true, bot: true},
		{name: "unconfirmed overlap refused", login: "team[bot]", auto: true, overlap: true, skip: true, bot: true},
		{name: "overlap User delegate needs no write lookup", login: "team", person: true, confirmed: true, auto: true, overlap: true, kind: "delegate"},
		{name: "non auto listed human", login: "team", person: true, write: true, kind: "human", calls: 1},
		{name: "unconfirmed listed human", login: "team", person: true, auto: true, write: true, kind: "human", calls: 1},
		{name: "non auto listed read only", login: "team", person: true, calls: 1, skip: true},
		{name: "non auto listed permission error", login: "team", person: true, permissionError: true, calls: 1, skip: true},
		{name: "non auto listed bot", login: "team[bot]", bot: true, skip: true},
		{name: "unconfirmed delegate", login: "team[bot]", bot: true, auto: true, skip: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			merge := flow.DefaultMergeSettings()
			if test.login == "team" || test.login == "team[bot]" {
				merge.Approvers = []string{"team"}
			}
			if test.auto {
				merge.AutoTiers = []int{1}
			}
			settings := flow.DefaultReviewSettings()
			if test.overlap {
				settings.TrustedBots = []string{"team"}
				settings.RequiredAIReviewers = []string{"team"}
			}
			item := flow.Item{PlanConfirmedTier: test.confirmed, ConfirmedTier: 1}
			snap := &Snapshot{HeadSHA: "abc", Reviews: []Review{{ID: "r1", Author: test.login, AuthorPerson: test.person, AuthorBot: test.bot, State: ReviewApproved, CommitSHA: "abc"}}}
			calls := 0
			permission := func(string) (bool, error) {
				calls++
				if test.permissionError {
					return false, errors.New("unavailable")
				}
				return test.write, nil
			}
			var requests []api.GitHubRequest
			recordReviews(flow.Slice{ID: "I1.1"}, snap, api.GitHubRequest{}, true, settings.CanApprove, func(_ string, _ string, r api.GitHubRequest) { requests = append(requests, r) }, func(string, ...any) {}, approvalPolicy{item, merge, settings, permission, true})
			if calls != test.calls || (len(requests) == 0) != test.skip {
				t.Fatal(calls, requests)
			}
			if !test.skip {
				kind, allowed := merge.ApprovalKind(item, settings, nil, requests[0].By, requests[0].AuthorType, requests[0].AuthorCanWrite)
				if !allowed || kind != test.kind {
					t.Fatal(kind, allowed, requests)
				}
			}
		})
	}
}

func TestRecordReviewsPrefersHumanThenDelegateAndNamedFilter(t *testing.T) {
	merge := flow.DefaultMergeSettings()
	merge.AutoTiers = []int{1}
	merge.Approvers = []string{"team"}
	settings := flow.DefaultReviewSettings()
	item := flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}
	reviews := []Review{{ID: "r0", Author: "a-bot", AuthorBot: true, State: ReviewApproved, CommitSHA: "abc"}, {ID: "r1", Author: "team[bot]", AuthorBot: true, State: ReviewApproved, CommitSHA: "abc"}, {ID: "r2", Author: "z-human", AuthorPerson: true, State: ReviewApproved, CommitSHA: "abc"}}
	for _, named := range [][]string{nil, {"team[bot]"}, {"absent"}} {
		var by string
		recordReviews(flow.Slice{Approvers: named}, &Snapshot{HeadSHA: "abc", Reviews: reviews}, api.GitHubRequest{}, true, settings.CanApprove, func(_ string, _ string, r api.GitHubRequest) { by = r.By }, func(string, ...any) {}, approvalPolicy{item, merge, settings, func(string) (bool, error) { return true, nil }, false})
		want := "z-human"
		if len(named) > 0 {
			want = "team[bot]"
			if named[0] == "absent" {
				want = ""
			}
		}
		if by != want {
			t.Fatal(named, by)
		}
	}
}

func TestReviewAuthorTypeEnrichedBeforeFirstVerdict(t *testing.T) {
	if !strings.Contains(reviewsQuery, "author{login __typename}") {
		t.Fatal("review query lacks account type")
	}
	snap := &Snapshot{HeadSHA: "abc", Reviews: []Review{{ID: "r1", Author: "team[bot]", CommitSHA: "abc"}}}
	activity := &Activity{HeadSHA: "abc", ReviewBodies: []ReviewBody{{Comment: Comment{ID: "r1", Author: Author{Login: "team[bot]", Bot: true}}, CommitSHA: "abc"}}}
	enrichReviewAuthors(snap, activity)
	if !snap.Reviews[0].AuthorBot || activity.ReviewBodies[0].verdict().AuthorBot != true {
		t.Fatal(snap.Reviews)
	}
	snap.Reviews[0].AuthorBot = false
	activity.HeadSHA = "old"
	enrichReviewAuthors(snap, activity)
	if snap.Reviews[0].AuthorBot {
		t.Fatal("trusted type from other head")
	}
}

func TestManualMergeDelegateEligibility(t *testing.T) {
	for _, test := range []struct {
		name                 string
		delegates, approvers []string
		required             int
		person, allowed      bool
	}{
		{name: "delegate zero required", delegates: []string{"rev"}, allowed: true},
		{name: "unlisted bot"},
		{name: "delegate excluded by slice", delegates: []string{"rev"}, approvers: []string{"other"}},
		{name: "delegate included by slice", delegates: []string{"rev"}, approvers: []string{"rev"}, allowed: true},
		{name: "delegate cannot replace people", delegates: []string{"rev"}, required: 1},
		{name: "live person", person: true, required: 1, allowed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "merge", "review_activity.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !test.person {
				data = []byte(strings.ReplaceAll(string(data), `"__typename": "User"`, `"__typename": "Bot"`))
			}
			gh := GH{Run: func(context.Context, ...string) ([]byte, error) { return data, nil }}
			snap := &Snapshot{State: PROpen, HeadSHA: mergeFixtureHead, Repo: "acme/app", Number: 7, ReviewDecision: "APPROVED"}
			err = gh.manualMergeReviews(t.Context(), MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: mergeFixtureHead, Delegates: test.delegates, Approvers: test.approvers}, snap, test.required)
			if (err == nil) != test.allowed {
				t.Fatal(err)
			}
		})
	}
}

func TestStaleApprovalsSkipPermissionAndEligibility(t *testing.T) {
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed=%t", listed), func(t *testing.T) {
			merge := flow.DefaultMergeSettings()
			merge.AutoTiers = []int{1}
			if listed {
				merge.Approvers = []string{"pat"}
			}
			settings := flow.DefaultReviewSettings()
			snap := &Snapshot{HeadSHA: "current", Reviews: []Review{{ID: "r1", Author: "pat", AuthorPerson: true, State: ReviewApproved, CommitSHA: "old"}}}
			var notes []string
			permission := func(string) (bool, error) {
				t.Fatal("stale approval read permissions")
				return false, errors.New("unavailable")
			}
			recordReviews(flow.Slice{}, snap, api.GitHubRequest{}, true, settings.CanApprove,
				func(string, string, api.GitHubRequest) { t.Fatal("recorded stale approval") },
				func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) },
				approvalPolicy{flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}, merge, settings, permission, false})
			if len(notes) != 1 || notes[0] != "approval by pat is for old, not the head current" {
				t.Fatal(notes)
			}
		})
	}
}

func TestExcludedUsersSkipApprovalPermission(t *testing.T) {
	for _, required := range []bool{false, true} {
		settings := flow.DefaultReviewSettings()
		if required {
			settings.RequiredAIReviewers = []string{"team"}
		} else {
			settings.TrustedBots = []string{"team"}
		}
		merge := flow.DefaultMergeSettings()
		merge.AutoTiers = []int{1}
		snap := &Snapshot{HeadSHA: "abc", Reviews: []Review{{ID: "r1", Author: "team", AuthorPerson: true, State: ReviewApproved, CommitSHA: "abc"}}}
		recordReviews(flow.Slice{}, snap, api.GitHubRequest{}, true, settings.CanApprove,
			func(string, string, api.GitHubRequest) { t.Fatal("excluded User approved") }, func(string, ...any) {},
			approvalPolicy{flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}, merge, settings,
				func(string) (bool, error) { t.Fatal("excluded User read permissions"); return true, nil }, false})
	}
}

func TestReviewsParseAccountTypes(t *testing.T) {
	calls := 0
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if !slices.Contains(args, "query="+reviewsQuery) || !strings.Contains(reviewsQuery, "author{login __typename}") {
			t.Fatal(args)
		}
		return []byte(`{"data":{"repository":{"pullRequest":{"headRefOid":"abc","reviewDecision":null,"reviews":{"totalCount":3,"pageInfo":{"hasNextPage":false},"nodes":[
   {"id":"user","author":{"login":"pat","__typename":"User"},"state":"APPROVED","commit":{"oid":"abc"}},
   {"id":"bot","author":{"login":"team[bot]","__typename":"Bot"},"state":"APPROVED","commit":{"oid":"abc"}},
   {"id":"unknown","author":{"login":"example","__typename":"Unknown"},"state":"APPROVED","commit":{"oid":"abc"}}
  ]}}}}}`), nil
	}}
	list, gaps, err := gh.Reviews(t.Context(), "acme/app", 7, "abc")
	reviews := list.Reviews
	if err != nil || len(gaps) != 0 || len(reviews) != 3 || calls != 1 {
		t.Fatal(reviews, gaps, err, calls)
	}
	for i, r := range reviews {
		if r.AuthorPerson != (i == 0) || r.AuthorBot != (i == 1) || r.CommitSHA != "abc" {
			t.Fatal(r)
		}
	}
}

func TestOverlappingDelegateKeepsReviewGates(t *testing.T) {
	settings := flow.DefaultReviewSettings()
	settings.TrustedBots, settings.RequiredAIReviewers = []string{"team"}, []string{"team"}
	merge := flow.DefaultMergeSettings()
	merge.AutoTiers, merge.Approvers = []int{1}, []string{"team"}
	item := flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}
	if kind, allowed := merge.ApprovalKind(item, settings, nil, "team[bot]", "Bot", false); !allowed || kind != "delegate" {
		t.Fatal(kind, allowed)
	}
	snap := &Snapshot{Repo: "acme/app", Number: 7, State: PROpen, HeadSHA: "abc", HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
	read := &ActivityRead{Activity: &Activity{HeadSHA: "abc", Viewer: "viewer", Visibility: "PUBLIC"}}
	if result := HumanReviewReadiness(settings, merge, snap, read); result.Readiness != ReadinessNotReady || result.Reason != "waiting for team to review the current head" {
		t.Fatal(result)
	}
	body := ReviewBody{Comment: Comment{ID: "r1", Author: Author{Login: "team[bot]", Bot: true}, CreatedAt: time.Unix(100, 0)}, State: ReviewCommented, CommitSHA: "abc"}
	read.Activity.ReviewBodies = []ReviewBody{body}
	if result := HumanReviewReadiness(settings, merge, snap, read); result.Readiness != ReadinessReady {
		t.Fatal(result)
	}
	body.State = ReviewChangesRequested
	read.Activity.ReviewBodies[0] = body
	snap.Reviews = []Review{body.verdict()}
	sl := flow.Slice{ID: "I1.1", PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "abc"}}
	action, _, _, err := reviewVerdict(sl, settings, merge, snap, read.Activity, time.Unix(200, 0),
		func(string) (bool, error) { t.Fatal("trusted bot required permission lookup"); return false, nil }, approvalCover{}, item)
	if err != nil || action == nil || action.Event != "changes-requested" || action.Request.By != "team[bot]" {
		t.Fatal(action, err)
	}
}
