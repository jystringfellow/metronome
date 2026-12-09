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
			cfg := operatedConfig()
			cfg.ApprovalVerifier = deniedApprovalVerifier{}
			eng := discoveryEngineWithConfig(t, cfg, nil, spec)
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
	for _, legacy := range []bool{true, false} {
		t.Run(legacyName(legacy), func(t *testing.T) { overlappingDelegateWaitsForRequiredReview(t, legacy) })
	}
}

func legacyName(legacy bool) string {
	if legacy {
		return "legacy time floor"
	}
	return "feedback any time"
}

func newPollFixtureFor(t *testing.T, legacy bool, reviewers, fallback []string) *reviewPollFixture {
	if legacy {
		return newLegacyReviewPollFixture(t, reviewers, fallback)
	}
	return newReviewPollFixture(t, reviewers, fallback)
}

func overlappingDelegateWaitsForRequiredReview(t *testing.T, legacy bool) {
	fixture := newPollFixtureFor(t, legacy, []string{"team"}, nil)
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
	// A record without the feedback_any_time marker keeps the time floor, so the thread (older than the
	// head) is ignored and the slice stays in review. Otherwise the early unresolved thread counts and the
	// slice goes to rework: either way the reviewer's thread is not bypassed.
	want := flow.SliceQueued
	if legacy {
		want = flow.SliceInReview
	}
	if len(blocked.ReviewAsks) != 0 || blocked.MergeAsk != nil || blocked.Status != want {
		t.Fatalf("required reviewer's unresolved thread was bypassed: %+v", blocked)
	}
}

func TestPollDelegateWaitsForRequiredAIReview(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		for _, evidence := range []string{"absent", "stale", "unresolved", "unread"} {
			t.Run(legacyName(legacy)+"/"+evidence, func(t *testing.T) { delegateWaitsForRequiredAIReview(t, legacy, evidence) })
		}
	}
}

func delegateWaitsForRequiredAIReview(t *testing.T, legacy bool, evidence string) {
	{
		{
			fixture := newPollFixtureFor(t, legacy, []string{"review-agent"}, nil)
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
			// Without the feedback_any_time marker the early thread is ignored and the slice waits in review. With
			// it, the thread counts and sends the slice to rework, which also keeps the delegate from approving.
			wantWaiting := flow.SliceInReview
			if evidence == "unresolved" && !legacy {
				wantWaiting = flow.SliceQueued
			}
			for range 2 {
				_, _, waiting := fixture.poll()
				if waiting.Status != wantWaiting || waiting.PR.ApprovedSHA != "" || waiting.PR.ApprovedKind != "" || waiting.MergeAsk != nil || len(waiting.ReviewAsks) != 0 {
					t.Fatalf("delegate bypassed required review (%s): %+v", evidence, waiting)
				}
			}
			fixture.poller.Reviews = github.GH{Run: fixture.run}
			fixture.reviews = fmt.Sprintf("[%s,%s]", delegate, required)
			fixture.threads = "[]"
			fixture.poll()
			_, _, approved := fixture.poll()
			if evidence == "unresolved" && !legacy && approved.Status == flow.SliceQueued {
				// The early unresolved thread was sent to rework; approval waits for the next head.
				return
			}
			if approved.Status != flow.SliceApproved || approved.PR.ApprovedKind != "delegate" || approved.PR.ApprovedBy != "other-delegate" || approved.MergeAsk == nil {
				t.Fatalf("complete required review did not release delegate approval: %+v", approved)
			}
		}
	}
}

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

type mergeEligibilityReviews struct {
	*approvalReviews
	prs map[string]*github.Snapshot
}

func (r mergeEligibilityReviews) Activity(_ context.Context, repo string, number int) (*github.Activity, error) {
	pr := r.prs[fmt.Sprintf("%s#%d", repo, number)]
	if pr == nil {
		return nil, fmt.Errorf("unexpected review read: %s#%d", repo, number)
	}
	activity := &github.Activity{ReviewDecision: pr.ReviewDecision, ReviewDecisionUnknown: pr.ReviewDecisionUnknown, HeadSHA: pr.HeadSHA, Visibility: "PRIVATE", Viewer: "poller", Author: github.Author{Login: "runner", Person: true}}
	for _, review := range pr.Reviews {
		activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{
			Comment: github.Comment{ID: review.ID, Author: github.Author{Login: review.Author, Person: review.AuthorPerson, Bot: review.AuthorBot}, CreatedAt: review.SubmittedAt},
			State:   review.State, CommitSHA: review.CommitSHA,
		})
	}
	return activity, nil
}

type changeRequestReviews struct{ mergeEligibilityReviews }

func (r changeRequestReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	activity, err := r.mergeEligibilityReviews.Activity(ctx, repo, number)
	if err == nil {
		for i := range activity.ReviewBodies {
			if activity.ReviewBodies[i].State == github.ReviewChangesRequested {
				activity.ReviewBodies[i].Body = "Please handle the error"
			}
		}
	}
	return activity, err
}

func TestPollAutoMergeChangeRequestCancelsSiblingHolds(t *testing.T) {
	for _, kind := range []string{"human", "delegate"} {
		for _, method := range []string{"once", "follow"} {
			t.Run(kind+"/"+method, func(t *testing.T) {
				now := time.Now()
				reviews := changeRequestReviews{mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: true}, prs: map[string]*github.Snapshot{}}}
				cfg := operatedConfig()
				cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
				eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "First", Repo: "acme/app"}, flow.SliceSpec{Title: "Second", Repo: "acme/app"})
				settings := flow.PartialMergeSettings{AutoTiers: new([]int{1})}
				login := "sam"
				if kind == "delegate" {
					login = "example[bot]"
					settings.Approvers = new([]string{"example"})
				}
				result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", settings)
				must(t, result, err)
				writes := 0
				handler := api.Handler(eng)
				client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPut {
						writes++
					}
					handler.ServeHTTP(w, r)
				})}}}
				source := fakeGitHub{}
				for i := range 2 {
					id := fmt.Sprintf("I1.%d", i+1)
					pr := &github.Snapshot{Repo: "acme/app", Number: 51 + i, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ReviewDecision: "APPROVED",
						Reviews: []github.Review{{ID: fmt.Sprintf("approval-%d", i), Author: login, AuthorPerson: kind == "human", AuthorBot: kind == "delegate", State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: now.Add(-time.Minute)}}}
					source["acme/app metronome/"+id] = pr
					reviews.prs[fmt.Sprintf("acme/app#%d", pr.Number)] = pr
				}
				poller := github.Poller{Client: client, Source: source, Reviews: reviews, Now: func() time.Time { return now }}
				for range 3 {
					pollMerge(t, poller)
				}
				view := func(id string) flow.Slice {
					var sl flow.Slice
					eng.View(func(s *flow.State) { sl = s.SliceView(id) })
					return sl
				}
				for _, id := range []string{"I1.1", "I1.2"} {
					if sl := view(id); sl.AutoMergeHold == nil || sl.PR.ApprovedKind != kind {
						t.Fatal("fixture did not enter sibling holds", sl)
					}
				}
				now = now.Add(time.Minute)
				pr := source["acme/app metronome/I1.2"]
				pr.Reviews = append(pr.Reviews, github.Review{ID: "changes", Author: "sam", AuthorPerson: true, State: github.ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: now})
				pr.UpdatedAt, pr.ReviewDecision = now, "CHANGES_REQUESTED"
				for range 2 {
					if method == "once" {
						pollMerge(t, poller)
					} else if res, err := poller.Follow(t.Context(), "I1.2"); err != nil || len(res.Errors) > 0 {
						t.Fatal(res, err)
					}
				}
				for _, id := range []string{"I1.1", "I1.2"} {
					if sl := view(id); sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.MergeAsk != nil || sl.AutoMergeHoldGen != 2 {
						t.Fatal("change request retained sibling readiness", sl)
					}
				}
				changeRequests := 0
				for _, event := range eng.EventsAfter(0, 0) {
					if event.Type == flow.EvPRChangesRequested {
						changeRequests++
					}
				}
				if changeRequests != 1 {
					t.Fatal("repeated polling duplicated the change request", changeRequests)
				}
				sl := view("I1.2")
				if sl.Status != flow.SliceQueued || !sl.Rework || sl.Resume != flow.ResumeChangesRequested || sl.ChangesRequestedBy != "sam" || sl.PR.ApprovedSHA != "" || sl.PR.ApprovedKind != "" || len(sl.ReviewComments) != 1 || sl.ReviewComments[0].Text != "Please handle the error" || writes != 0 {
					t.Fatal("trusted change request did not queue rework and withdraw approval", sl, writes)
				}
			})
		}
	}
}

func TestPollAutoMergeEligibilityWithLiveVerifier(t *testing.T) {
	for _, mode := range []string{"eligible", "unverified kind", "adopted", "multiple repos", "non auto tier"} {
		t.Run(mode, func(t *testing.T) {
			reviews := mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: mode != "unverified kind"}, prs: map[string]*github.Snapshot{}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			specs := []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}
			if mode == "multiple repos" {
				specs = append(specs, flow.SliceSpec{Title: "Sibling", Repo: "acme/other"})
			}
			var eng *flow.Engine
			branch := "metronome/I1.1"
			if mode == "adopted" {
				var err error
				eng, err = flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
				if err != nil {
					t.Fatal(err)
				}
				branch = "example-branch"
				result, err := eng.AdoptPR(t.Context(), "github", "", flow.Adoption{Repo: "acme/app", HeadRepo: "acme/app", Number: 7, HeadSHA: "abc", Branch: branch, Author: "runner", Title: "Example", Tier: new(1)})
				must(t, result, err)
			} else {
				eng = discoveryEngineWithConfig(t, cfg, nil, specs...)
			}
			tiers, approvers := []int{1}, []string{"pat"}
			if mode == "non auto tier" {
				tiers = []int{2}
			}
			if mode == "unverified kind" {
				approvers = []string{}
			}
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &approvers})
			must(t, result, err)
			source := fakeGitHub{}
			for i, spec := range specs {
				pr := &github.Snapshot{Repo: spec.Repo, Number: 7 + i, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: fmt.Sprintf("review-%d", i), Author: "pat", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: time.Now().Add(-time.Minute)}}}
				prBranch := branch
				if i > 0 {
					prBranch = fmt.Sprintf("metronome/I1.%d", i+1)
				}
				source[spec.Repo+" "+prBranch] = pr
				reviews.prs[fmt.Sprintf("%s#%d", spec.Repo, pr.Number)] = pr
			}
			poller := github.Poller{Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}, Source: source, Reviews: reviews}
			for range 3 {
				pollMerge(t, poller)
			}
			eng.View(func(s *flow.State) {
				for _, id := range s.Items["I1"].Slices {
					sl := s.SliceView(id)
					if sl.Status != flow.SliceApproved || sl.PR.ApprovedSHA != sl.PR.HeadSHA {
						t.Fatal("fixture never reached approved readiness", sl)
					}
					if mode == "unverified kind" {
						if sl.PR.ApprovedKind != "" {
							t.Fatal("read-only approval must remain unverified", sl.PR)
						}
					} else if sl.PR.ApprovedKind != "human" {
						t.Fatal("fixture must isolate eligibility from approval kind", sl.PR)
					}
					if mode == "eligible" {
						if sl.AutoMergeHold == nil || sl.AutoMergeHoldAsk == nil || sl.MergeAsk != nil || len(sl.AutoMergeHold.Approvals) != 1 {
							t.Fatal("live eligible control did not enter a hold", sl)
						}
					} else if sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeHoldGen != 0 || sl.MergeAsk == nil || sl.MergeAsk.Closed {
						t.Fatal("ineligible slice must stay manual", sl)
					}
				}
			})
			if reviews.calls == 0 {
				t.Fatal("live permission source was never consulted")
			}
		})
	}
}

func TestPollReconsidersManualMergeAskWhenAutoMergeBecomesEligible(t *testing.T) {
	for _, mode := range []string{"sibling review becomes available", "foreign sibling merged"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			reviews := mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: true}, prs: map[string]*github.Snapshot{}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
			otherRepo := "acme/app"
			if mode == "foreign sibling merged" {
				otherRepo = "acme/other"
			}
			eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "Example", Repo: "acme/app"}, flow.SliceSpec{Title: "Sibling", Repo: otherRepo})
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
			must(t, result, err)
			mergePosts := 0
			handler := api.Handler(eng)
			client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/github/merge-ready" {
					mergePosts++
				}
				handler.ServeHTTP(w, r)
			})}}}
			source := fakeGitHub{}
			approval := github.Review{ID: "review-1", Author: "pat", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: now.Add(-time.Minute)}
			for i, repo := range []string{"acme/app", otherRepo} {
				id := fmt.Sprintf("I1.%d", i+1)
				pr := &github.Snapshot{Repo: repo, Number: 7 + i, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
				if mode == "foreign sibling merged" {
					pr.Reviews = []github.Review{approval}
				}
				source[repo+" metronome/"+id] = pr
				reviews.prs[fmt.Sprintf("%s#%d", repo, pr.Number)] = pr
				if mode == "sibling review becomes available" {
					for _, entry := range []struct {
						event string
						req   api.GitHubRequest
					}{
						{"pr-opened", api.GitHubRequest{SliceID: id, Repo: repo, Number: pr.Number, HeadSHA: "abc"}},
						{"checks", api.GitHubRequest{SliceID: id, HeadSHA: "abc", Success: true}},
						{"ready-for-review", api.GitHubRequest{SliceID: id}},
						{"approved", api.GitHubRequest{SliceID: id, HeadSHA: "abc", By: "pat", AuthorType: "User", AuthorCanWrite: true}},
					} {
						if err := client.Post(t.Context(), "/v1/github/"+entry.event, "", entry.req, nil); err != nil {
							t.Fatal(entry.event, err)
						}
					}
				}
			}
			poller := github.Poller{ReviewCache: &github.ReviewCache{}, Client: client, Source: source, Reviews: reviews, Now: func() time.Time { return now }}
			view := func() flow.Slice {
				var sl flow.Slice
				eng.View(func(s *flow.State) { sl = s.SliceView("I1.1") })
				return sl
			}
			if mode == "sibling review becomes available" {
				source["acme/app metronome/I1.1"].Reviews = []github.Review{approval}
			}
			for range 3 {
				pollMerge(t, poller)
			}
			before := view()
			if before.MergeAsk == nil || before.AutoMergeHold != nil || before.AutoMergeManualHead != "" {
				t.Fatal("fixture must reach a reconsiderable manual ask", before)
			}
			posts := mergePosts
			for range 3 {
				pollMerge(t, poller)
			}
			if mergePosts != posts {
				t.Fatal("unchanged siblings retried reconsideration", posts, mergePosts)
			}
			sibling := source[otherRepo+" metronome/I1.2"]
			if mode == "sibling review becomes available" {
				sibling.Reviews = []github.Review{approval}
			} else {
				sibling.State, sibling.MergedBy = github.PRMerged, "pat"
			}
			for range 3 {
				pollMerge(t, poller)
			}
			after := view()
			if mergePosts <= posts {
				t.Fatal("sibling change did not reconsider readiness")
			}
			if after.AutoMergeHold == nil || after.MergeAsk != nil || after.AutoMergeHoldAsk == nil {
				t.Fatal("manual ask was not reconsidered after eligibility recovered", after)
			}
			eng.View(func(s *flow.State) {
				if !s.Flags[before.MergeAsk.ID].Closed {
					t.Fatal("replaced manual ask is still open")
				}
				other := s.SliceView("I1.2")
				if mode == "sibling review becomes available" && other.AutoMergeHold == nil {
					t.Fatal("both live approvals must allow sibling holds", other)
				}
				if mode == "foreign sibling merged" && other.Status != flow.SliceMerged {
					t.Fatal("foreign sibling was not observed merged", other)
				}
			})
			if mode == "sibling review becomes available" {
				sibling.HeadChecks = github.ChecksFailure
				result, err := eng.ChecksCompletedWith(t.Context(), "github", "", "I1.2", "abc", false, false)
				must(t, result, err)
				for range 3 {
					pollMerge(t, poller)
					if got := view(); got.AutoMergeHold != nil || got.AutoMergeHoldAsk != nil {
						t.Fatal("ready polls restarted a hold during sibling rerun", got)
					}
				}
				sibling.HeadChecks = github.ChecksSuccess
				for range 3 {
					pollMerge(t, poller)
				}
				recovered := view()
				if recovered.AutoMergeHold == nil || recovered.AutoMergeHoldGen <= after.AutoMergeHoldGen {
					t.Fatal("green sibling rerun did not restart a hold", recovered)
				}
				after = recovered
			}
			hold := *after.AutoMergeHold
			seq := eng.LastSeq()
			now = now.Add(time.Minute)
			pollMerge(t, poller)
			if got := view().AutoMergeHold; got == nil || got.Generation != hold.Generation || !got.StartedAt.Equal(hold.StartedAt) || !got.ExpiresAt.Equal(hold.ExpiresAt) || eng.LastSeq() != seq {
				t.Fatal("clean polling changed the active hold", got)
			}
			now = hold.ExpiresAt
			pollMerge(t, poller)
			manual := view()
			if manual.AutoMergeHold != nil || manual.MergeAsk == nil || manual.AutoMergeManualHead != "abc" {
				t.Fatal("expiry must pin manual merge", manual)
			}
			seq = eng.LastSeq()
			for range 2 {
				pollMerge(t, poller)
			}
			if got := view(); got.AutoMergeHold != nil || got.MergeAsk == nil || got.MergeAsk.ID != manual.MergeAsk.ID || eng.LastSeq() != seq {
				t.Fatal("eligibility reconsideration overrode manual expiry", got)
			}
		})
	}
}

func TestPollBoundsManualAskReconsideration(t *testing.T) {
	for _, mode := range []string{"periodic recovery", "snapshot change", "review change", "merge settings", "review settings", "head change", "PR change", "unready", "unsettled thread", "activity error", "permission error"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []github.Review{{ID: "review-1", Author: "pat", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "abc", SubmittedAt: now.Add(-time.Minute)}}}
			live := &approvalReviews{fakeReviews: settledReviews(snap)}
			live.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "review-1", Author: github.Author{Login: "pat", Person: true}, CreatedAt: now.Add(-time.Minute)}, State: github.ReviewApproved, CommitSHA: "abc"}}
			cfg := operatedConfig()
			cfg.ApprovalVerifier = github.LiveReviews{Source: live}
			eng := discoveryEngineWithConfig(t, cfg, func() time.Time { return now }, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}}
			threads := settledReviews(snap)
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: threads, ReviewCache: &github.ReviewCache{}, Now: func() time.Time { return now }}
			for _, entry := range []struct {
				event string
				req   api.GitHubRequest
			}{
				{"pr-opened", api.GitHubRequest{SliceID: "I1.1", Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}},
				{"checks", api.GitHubRequest{SliceID: "I1.1", HeadSHA: snap.HeadSHA, Success: true}},
				{"ready-for-review", api.GitHubRequest{SliceID: "I1.1"}},
				{"approved", api.GitHubRequest{SliceID: "I1.1", HeadSHA: snap.HeadSHA, By: "pat", AuthorType: "User", AuthorCanWrite: true}},
			} {
				if err := client.Post(t.Context(), "/v1/github/"+entry.event, "", entry.req, nil); err != nil {
					t.Fatal(entry.event, err)
				}
			}
			pollMerge(t, poller)
			view := func() flow.Slice {
				var sl flow.Slice
				eng.View(func(s *flow.State) { sl = s.SliceView("I1.1") })
				return sl
			}
			before := view()
			if before.MergeAsk == nil {
				t.Fatal(before)
			}
			result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
			must(t, result, err)
			live.calls, live.activityCalls = 0, 0
			if mode == "activity error" || mode == "permission error" {
				if mode == "activity error" {
					live.activityErr = errors.New("unavailable")
				} else {
					live.err = errors.New("unavailable")
				}
				for range 3 {
					reads := live.activityCalls
					res, err := poller.Once(t.Context())
					if err != nil || len(res.Errors) == 0 || live.activityCalls != reads+1 {
						t.Fatal(res, err, live.activityCalls)
					}
				}
				live.activityErr, live.err = nil, nil
				live.calls, live.activityCalls = 0, 0
			}
			pollMerge(t, poller)
			if live.calls != 1 || live.activityCalls != 1 {
				t.Fatal("expected live denial", live.calls, live.activityCalls)
			}
			threadReads := threads.activityCalls
			for range 3 {
				pollMerge(t, poller)
			}
			if live.calls != 1 || live.activityCalls != 1 || threads.activityCalls <= threadReads {
				t.Fatal("unexpected reads", live.calls, live.activityCalls, threads.activityCalls)
			}
			switch mode {
			case "periodic recovery":
				for delay := time.Minute; ; delay = min(delay*2, time.Hour) {
					calls := live.calls
					now = now.Add(delay - time.Second)
					pollMerge(t, poller)
					if live.calls != calls {
						t.Fatal("early retry", delay)
					}
					now = now.Add(time.Second)
					pollMerge(t, poller)
					if live.calls != calls+1 {
						t.Fatal("missing retry", delay)
					}
					if delay == time.Hour {
						break
					}
				}
				live.write = true
				now = now.Add(time.Hour)
				pollMerge(t, poller)
				if got := view(); got.AutoMergeHold == nil || got.MergeAsk != nil {
					t.Fatal(got)
				}
			case "snapshot change", "review change", "merge settings", "review settings", "head change", "PR change":
				now = now.Add(time.Minute)
				pollMerge(t, poller)
				if live.calls != 2 {
					t.Fatal(live.calls)
				}
				switch mode {
				case "snapshot change":
					snap.UpdatedAt = now
				case "review change":
					snap.Reviews[0].SubmittedAt = now
				case "merge settings":
					result, err := eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoMergeDelay: new("20m")})
					must(t, result, err)
				case "review settings":
					result, err := eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: new([]string{"example"})})
					must(t, result, err)
				case "head change", "PR change":
					if mode == "head change" {
						snap.HeadSHA = "new-head"
					} else {
						snap.Number++
					}
					snap.Reviews[0].CommitSHA = snap.HeadSHA
					live.activity.ReviewBodies[0].CommitSHA = snap.HeadSHA
					ok := func(result flow.Result, err error) { must(t, result, err) }
					ok(eng.PROpened(t.Context(), "github", "", "I1.1", snap.Repo, snap.Number, snap.HeadSHA))
					ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", snap.HeadSHA, true))
					ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
					ok(eng.PRApprovedWith(t.Context(), "github", "", "I1.1", snap.HeadSHA, "pat", "User", true))
					pollMerge(t, poller)
					if got := view(); got.MergeAsk == nil || got.MergeAsk.ID == before.MergeAsk.ID {
						t.Fatal(got)
					}
				}
				calls := live.calls
				pollMerge(t, poller)
				if live.calls != calls+1 {
					t.Fatal(live.calls)
				}
				calls = live.calls
				now = now.Add(time.Minute - time.Second)
				pollMerge(t, poller)
				if live.calls != calls {
					t.Fatal("early retry", live.calls)
				}
				now = now.Add(time.Second)
				pollMerge(t, poller)
				if live.calls != calls+1 {
					t.Fatal("backoff did not reset", live.calls)
				}
			case "unready", "unsettled thread":
				if mode == "unready" {
					snap.Draft = true
				} else {
					threads.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{ID: "comment", Author: github.Author{Login: "pat", Person: true}, Body: "Please revise", CreatedAt: now}}}}
				}
				pollMerge(t, poller)
				if got := view(); got.MergeAsk != nil {
					t.Fatal(got)
				}
			case "activity error", "permission error":
				now = now.Add(time.Minute)
				if mode == "activity error" {
					live.activityErr = errors.New("unavailable")
				} else {
					live.err = errors.New("unavailable")
				}
				for range 3 {
					reads := live.activityCalls
					res, err := poller.Once(t.Context())
					if err != nil || len(res.Errors) == 0 || live.activityCalls != reads+1 {
						t.Fatal(res, err, live.activityCalls)
					}
				}
				live.activityErr, live.err = nil, nil
				live.write = true
				pollMerge(t, poller)
				if got := view(); got.AutoMergeHold == nil {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestPollApprovedUntrustedChangesAvoidRepeatedActivity(t *testing.T) {
	for _, mode := range []string{"bot", "read only", "private read only", "permission error", "activity error", "incomplete activity"} {
		t.Run(mode, func(t *testing.T) {
			eng := discoveryEngineWithConfig(t, operatedConfig(), nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
			ok := func(result flow.Result, err error) { must(t, result, err) }
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "abc"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "abc", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			ok(eng.PRApproved(t.Context(), "github", "", "I1.1", "abc", "pat"))
			login := "sam"
			if mode == "bot" {
				login = "example[bot]"
			}
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "BLOCKED", ReviewDecision: "CHANGES_REQUESTED",
				Reviews: []github.Review{{ID: "changes", Author: login, State: github.ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: time.Now()}}}
			reviews := &approvalReviews{fakeReviews: settledReviews(snap)}
			reviews.activity.Visibility = "PUBLIC"
			if mode == "private read only" {
				reviews.activity.Visibility = "PRIVATE"
			}
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "changes", Author: github.Author{Login: login, Person: mode != "bot", Bot: mode == "bot"}, CreatedAt: time.Now()}, State: github.ReviewChangesRequested, CommitSHA: "abc"}}
			if mode == "permission error" {
				reviews.err = errors.New("permission unavailable")
			}
			if mode == "incomplete activity" {
				reviews.activity.Truncated = true
			}
			if mode == "activity error" {
				reviews.activityErr = errors.New("activity unavailable")
			}
			writes := 0
			handler := api.Handler(eng)
			poller := github.Poller{ReviewCache: &github.ReviewCache{}, Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					writes++
				}
				handler.ServeHTTP(w, r)
			})}}}, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			for range 3 {
				round := poller
				if _, err := round.Once(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "private read only" {
				if slice(t, eng).Status != flow.SliceQueued {
					t.Fatal("private reviewer should count")
				}
				return
			}
			if slice(t, eng).Status != flow.SliceApproved || writes != 0 {
				t.Fatal("untrusted verdict changed approval", slice(t, eng), writes)
			}
			if mode == "bot" || mode == "read only" {
				if reviews.activityCalls != 3 {
					t.Fatal("approved feedback must be re-read", reviews.activityCalls)
				}
			} else if reviews.activityCalls != 3 {
				t.Fatal("unknown evidence must retry", reviews.activityCalls)
			}
			if mode == "bot" || mode == "read only" {
				snap.Reviews[0].ID = "replacement"
				reviews.activity.ReviewBodies[0].ID = "replacement"
				if _, err := poller.Once(t.Context()); err != nil {
					t.Fatal(err)
				}
				if reviews.activityCalls != 4 || slice(t, eng).Status != flow.SliceApproved {
					t.Fatal("new verdict must be read again", reviews.activityCalls)
				}
			}
			reviews.activity.Truncated = false
			if mode == "bot" {
				ok(eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: new([]string{"example"})}))
			} else {
				reviews.write, reviews.err, reviews.activityErr = true, nil, nil
			}
			if _, err := poller.Once(t.Context()); err != nil {
				t.Fatal(err)
			}
			if slice(t, eng).Status != flow.SliceQueued || reviews.activityCalls < 2 {
				t.Fatal("changed trust did not reconsider review", slice(t, eng), reviews.activityCalls)
			}
		})
	}
}

type deniedApprovalVerifier struct{}

func (deniedApprovalVerifier) VerifyApproval(context.Context, flow.ApprovalScope) (flow.ApprovalEvidence, error) {
	return flow.ApprovalEvidence{}, flow.ErrApprovalDenied
}
