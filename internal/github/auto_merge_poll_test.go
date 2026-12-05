package github_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type approvalReviews struct {
	*fakeReviews
	calls int
	write bool
	err   error
}

func (r *approvalReviews) CanWrite(context.Context, string, string) (bool, error) {
	r.calls++
	return r.write, r.err
}

func TestPollApprovalPolicyEvidence(t *testing.T) {
	for _, test := range []struct {
		name, login, kind                                                       string
		person, auto, confirmed, listed, write, permissionError, overlap, named bool
		calls                                                                   int
		skipped                                                                 bool
	}{
		{name: "default manual no permission calls", login: "pat", person: true, confirmed: true},
		{name: "verified write human", login: "pat", person: true, auto: true, confirmed: true, write: true, kind: "human", calls: 1},
		{name: "read only unverified", login: "pat", person: true, auto: true, confirmed: true, calls: 1},
		{name: "permission failure unverified", login: "pat", person: true, auto: true, confirmed: true, permissionError: true, calls: 1},
		{name: "first sight delegate", login: "team[bot]", auto: true, confirmed: true, listed: true, kind: "delegate"},
		{name: "review overlap delegate", login: "team[bot]", auto: true, confirmed: true, listed: true, overlap: true, kind: "delegate"},
		{name: "non auto overlap refused", login: "team[bot]", confirmed: true, overlap: true, skipped: true, listed: true},
		{name: "unconfirmed overlap refused", login: "team[bot]", auto: true, overlap: true, skipped: true, listed: true},
		{name: "non auto listed write human", login: "team", person: true, confirmed: true, listed: true, write: true, kind: "human", calls: 1},
		{name: "unconfirmed listed write human", login: "team", person: true, auto: true, listed: true, write: true, kind: "human", calls: 1},
		{name: "non auto bot skipped", login: "team[bot]", confirmed: true, listed: true, skipped: true},
		{name: "unconfirmed bot skipped", login: "team[bot]", auto: true, listed: true, skipped: true},
		{name: "non auto read only skipped", login: "team", person: true, confirmed: true, listed: true, calls: 1, skipped: true},
		{name: "non auto permission failure skipped", login: "team", person: true, confirmed: true, listed: true, permissionError: true, calls: 1, skipped: true},
		{name: "named slice excludes delegate", login: "team[bot]", auto: true, confirmed: true, listed: true, named: true, skipped: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := flow.SliceSpec{Title: "Example", Repo: "acme/app"}
			if test.named {
				spec.Approvers = []string{"pat"}
			}
			eng := discoveryEngineWithConfig(t, operatedConfig(), nil, spec)
			eng.View(func(s *flow.State) { s.Items["I1"].PlanConfirmedTier = test.confirmed })
			tiers, logins := []int{}, []string{}
			if test.auto {
				tiers = []int{1}
			}
			if test.listed {
				logins = []string{"team"}
			}
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins})
			must(t, result, err)
			if test.overlap {
				result, err = eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: &logins, RequiredAIReviewers: &logins})
				must(t, result, err)
			}
			at := time.Now().Add(-time.Minute)
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "r1", Author: test.login, CommitSHA: "abc", State: github.ReviewApproved, SubmittedAt: at}}}
			reviews := &approvalReviews{fakeReviews: settledReviews(snap), write: test.write}
			if test.permissionError {
				reviews.err = errors.New("permission unavailable")
			}
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "r1", Author: github.Author{Login: test.login, Person: test.person, Bot: !test.person}, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "abc"}}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			res, err := poller.Once(t.Context())
			if err != nil || len(res.Errors) > 0 {
				t.Fatal(res, err)
			}
			sl := slice(t, eng)
			if reviews.calls != test.calls || (sl.Status == flow.SliceApproved) == test.skipped || sl.PR.ApprovedKind != test.kind {
				t.Fatal(reviews.calls, sl.Status, sl.PR, res)
			}
			if !test.skipped {
				found := false
				eng.View(func(s *flow.State) {
					for _, flag := range s.Inbox("pat") {
						if flag.Ask == flow.AskMerge && !flag.Closed {
							found = true
						}
					}
				})
				if !found || sl.AutoMergeHold != nil {
					t.Fatal("ineligible slice must have a manual merge ask and no hold", res, sl)
				}
			}
		})
	}
}

func TestPollOverlappingDelegateKeepsReworkTrust(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"team"}, nil)
	tiers, logins := []int{1}, []string{"team"}
	result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins})
	must(t, result, err)
	result, err = fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: &logins})
	must(t, result, err)
	fixture.reviews = strings.ReplaceAll(fixture.reviews, `"APPROVED"`, `"CHANGES_REQUESTED"`)
	_, _, sl := fixture.poll()
	if sl.Status != flow.SliceQueued || !sl.Rework || sl.ChangesRequestedBy != "team" {
		t.Fatalf("overlapping delegate did not trigger rework: %+v", sl)
	}
}

func TestPollOverlappingDelegateStillWaitsForRequiredReview(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"team"}, nil)
	tiers, logins := []int{1}, []string{"team"}
	result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins})
	must(t, result, err)
	result, err = fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: &logins})
	must(t, result, err)
	reviewed := strings.ReplaceAll(fixture.reviews, `"APPROVED"`, `"COMMENTED"`)
	fixture.reviews = "[]"
	_, _, waiting := fixture.poll()
	if waiting.Status != flow.SliceInReview || len(waiting.ReviewAsks) != 0 || waiting.MergeAsk != nil {
		t.Fatalf("missing required review was bypassed: %+v", waiting)
	}
	fixture.reviews = reviewed
	_, _, ready := fixture.poll()
	if ready.Status != flow.SliceInReview || len(ready.ReviewAsks) != 1 {
		t.Fatalf("required review did not enable human-review ask: %+v", ready)
	}
	fixture.threads = `[{"id":"thread","isResolved":false,"comments":{"nodes":[{"id":"comment","author":{"login":"team","__typename":"Bot"},"createdAt":"2026-12-01T09:00:00Z"}]}}]`
	_, _, blocked := fixture.poll()
	if len(blocked.ReviewAsks) != 0 || blocked.MergeAsk != nil || blocked.Status != flow.SliceInReview {
		t.Fatalf("required reviewer's unresolved thread was bypassed: %+v", blocked)
	}
}

func TestPollDelegateWaitsForRequiredAIReview(t *testing.T) {
	for _, evidence := range []string{"absent", "stale", "unresolved", "unread"} {
		t.Run(evidence, func(t *testing.T) {
			fixture := newReviewPollFixture(t, []string{"review-agent"}, nil)
			fixture.state, fixture.decision = "CLEAN", "APPROVED"
			tiers, delegates, trusted := []int{1}, []string{"review-agent", "other-delegate"}, []string{"review-agent"}
			result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &delegates})
			must(t, result, err)
			result, err = fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: &trusted})
			must(t, result, err)
			delegate := `{"id":"delegate","author":{"login":"other-delegate","__typename":"Bot"},"state":"APPROVED","commit":{"oid":"head-a"}}`
			required := `{"id":"required","author":{"login":"review-agent","__typename":"Bot"},"state":"COMMENTED","commit":{"oid":"head-a"}}`
			fixture.reviews = "[" + delegate + "]"
			if evidence == "stale" {
				fixture.reviews = fmt.Sprintf("[%s,%s]", delegate, strings.ReplaceAll(required, "head-a", "old-head"))
			}
			if evidence == "unresolved" {
				fixture.reviews = fmt.Sprintf("[%s,%s]", delegate, required)
				fixture.threads = `[{"id":"thread","isResolved":false,"comments":{"nodes":[{"id":"comment","author":{"login":"review-agent","__typename":"Bot"},"createdAt":"2026-12-01T09:00:00Z"}]}}]`
			}
			if evidence == "unread" {
				fixture.poller.Reviews = nil
			}
			for range 2 {
				_, _, waiting := fixture.poll()
				if waiting.Status != flow.SliceInReview || waiting.PR.ApprovedSHA != "" || waiting.PR.ApprovedKind != "" || waiting.MergeAsk != nil || len(waiting.ReviewAsks) != 0 {
					t.Fatalf("delegate bypassed required review (%s): %+v", evidence, waiting)
				}
			}
			fixture.poller.Reviews = github.GH{Run: fixture.run}
			fixture.reviews = fmt.Sprintf("[%s,%s]", delegate, required)
			fixture.threads = "[]"
			fixture.poll()
			_, _, approved := fixture.poll()
			if approved.Status != flow.SliceApproved || approved.PR.ApprovedKind != "delegate" || approved.PR.ApprovedBy != "other-delegate" || approved.MergeAsk == nil {
				t.Fatalf("complete required review did not release delegate approval: %+v", approved)
			}
		})
	}
}

// Conflict recovery must discard old approval evidence and carry the item policy
// through review admission into the later verdict pass.
func TestPollConflictRecoveryApprovalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, login, kind                string
		auto, person, excluded, required bool
		calls                            int
	}{
		{name: "delegate from activity", login: "rev", auto: true, kind: "delegate"},
		{name: "verified human", login: "rev", auto: true, person: true, kind: "human", calls: 1},
		{name: "default manual", login: "rev", person: true},
		{name: "named approver excludes delegate", login: "team", auto: true, excluded: true},
		{name: "delegate waits for required review", login: "rev", auto: true, required: true, kind: "delegate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test := newCommandPoll(t, true)
			if tc.auto {
				tiers, logins := []int{1}, []string{tc.login}
				result, err := test.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins})
				must(t, result, err)
			}
			result, err := test.engine.PRApprovedWith(t.Context(), "github", "", "I1.1", "head-a", "rev", "User", true)
			must(t, result, err)
			test.conflict()
			test.snap.HeadSHA, test.snap.Mergeable, test.snap.MergeState = "head-b", "MERGEABLE", "CLEAN"
			test.snap.HeadChecks = github.ChecksPending
			reviews := &approvalReviews{fakeReviews: test.reviews, write: true}
			test.poller.Reviews = reviews
			// The snapshot deliberately lacks account type; current-head activity supplies it.
			at := test.clock.Add(-time.Second)
			test.snap.Reviews = []github.Review{
				{ID: "old", Author: "rev", CommitSHA: "head-a", State: github.ReviewApproved, SubmittedAt: at},
			}
			test.poll("rework-cleared")
			assertUnapproved := func(status flow.SliceStatus) {
				t.Helper()
				sl := slice(t, test.engine)
				if sl.Status != status || sl.PR.HeadSHA != "head-b" || sl.PR.ApprovedSHA != "" || sl.PR.ApprovedBy != "" || sl.PR.ApprovedKind != "" || openMergeAsk(test.engine) != nil {
					t.Fatalf("recovery reused approval or bypassed readiness: %+v", sl)
				}
			}
			assertUnapproved(flow.SlicePROpen)
			test.snap.HeadChecks = github.ChecksSuccess
			test.poll("checks", "ready-for-review")
			assertUnapproved(flow.SliceInReview)
			test.snap.Reviews = append(test.snap.Reviews, github.Review{ID: "new", Author: tc.login, CommitSHA: "head-b", State: github.ReviewApproved, SubmittedAt: test.clock})
			test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "new", Author: github.Author{Login: tc.login, Person: tc.person, Bot: !tc.person}, CreatedAt: test.clock}, State: github.ReviewApproved, CommitSHA: "head-b"}}
			test.reviews.activity.Truncated = true
			incomplete, err := test.poller.Once(t.Context())
			if err != nil || len(incomplete.Recorded) != 0 {
				t.Fatal(incomplete, err)
			}
			assertUnapproved(flow.SliceInReview)
			test.reviews.activity.Truncated = false
			if tc.required {
				required := []string{"review-agent"}
				result, err := test.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: &required})
				must(t, result, err)
				test.poll()
				assertUnapproved(flow.SliceInReview)
				test.reviews.activity.ReviewBodies = append(test.reviews.activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{ID: "required", Author: github.Author{Login: "review-agent", Bot: true}, CreatedAt: test.clock}, State: github.ReviewCommented, CommitSHA: "head-b"})
			}
			if tc.excluded {
				test.poll()
				assertUnapproved(flow.SliceInReview)
			} else {
				test.poll("approved", "merge-ready")
			}
			check := func(engine *flow.Engine) {
				t.Helper()
				sl := slice(t, engine)
				if !tc.excluded && (sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != "head-b" || sl.PR.ApprovedBy != tc.login || sl.PR.ApprovedKind != tc.kind || openMergeAsk(engine) == nil) {
					t.Fatalf("recovered approval lost policy: %+v", sl)
				}
				engine.View(func(s *flow.State) {
					if !s.Items[sl.ItemID].PlanConfirmedTier {
						t.Fatal("recovery lost plan confirmation")
					}
				})
			}
			check(test.engine)
			if reviews.calls != tc.calls {
				t.Fatalf("permission calls = %d, want %d", reviews.calls, tc.calls)
			}
			memory := store.NewMemory()
			if _, err := memory.Append(t.Context(), test.engine.EventsAfter(0, 0)); err != nil {
				t.Fatal(err)
			}
			replayed, err := flow.NewEngine(t.Context(), test.engine.Config(), memory, func() time.Time { return test.clock })
			if err != nil {
				t.Fatal(err)
			}
			check(replayed)
		})
	}
}
