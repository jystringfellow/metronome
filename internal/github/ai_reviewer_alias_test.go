package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

var aliasMap = map[string][]string{"acme-reviewer": {"reviewer-bot"}}

func aliasSettings(on bool) flow.ReviewSettings {
	settings := flow.DefaultReviewSettings()
	settings.RequiredAIReviewers = []string{"acme-reviewer"}
	if on {
		settings.AIReviewerAliases = aliasMap
	}
	return settings
}

func aliasOpenSnapshot() *Snapshot {
	return &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ChecksGreenAt: t0}
}

func aliasRead(bodies []ReviewBody, threads ...Thread) *ActivityRead {
	return &ActivityRead{stage: readFull, Activity: &Activity{HeadSHA: "head", Viewer: "example[bot]", ReviewBodies: bodies, Threads: threads}}
}

func aliasBody(id, login string, person bool, state ReviewState, at time.Time) ReviewBody {
	return ReviewBody{Comment: Comment{ID: id, Author: Author{Login: login, Person: person, Bot: !person && strings.HasSuffix(login, "[bot]")}, CreatedAt: at}, State: state, CommitSHA: "head"}
}

// aliasReviews derives review bodies from the fixture snapshot, so tests only edit snap.Reviews.
type aliasReviews struct {
	cacheReviews
	snap    *Snapshot
	writers map[string]bool
	bodies  map[string]string
}

func (r *aliasReviews) Activity(context.Context, string, int) (*Activity, error) {
	activity := r.activity
	activity.HeadSHA, activity.Viewer, activity.Visibility = r.snap.HeadSHA, "example[bot]", "PRIVATE"
	for _, review := range r.snap.Reviews {
		activity.ReviewBodies = append(activity.ReviewBodies, ReviewBody{State: review.State, CommitSHA: review.CommitSHA,
			Comment: Comment{ID: review.ID, Body: r.bodies[review.ID], Author: Author{Login: review.Author, Person: review.AuthorPerson, Bot: review.AuthorBot}, CreatedAt: review.SubmittedAt}})
	}
	return &activity, nil
}

func (r *aliasReviews) CanWrite(_ context.Context, _ string, login string) (bool, error) {
	return r.writers[flow.NormalizeBotLogin(login)], nil
}

type aliasFixture struct {
	eng     *flow.Engine
	poller  Poller
	snap    *Snapshot
	reviews *aliasReviews
	now     *time.Time
	posts   *int
}

// newAliasFixture submits a tier-1 slice on auto tier 1 requiring acme-reviewer; nil approvers keeps the default.
func newAliasFixture(t *testing.T, aliases, covers bool, approvers *[]string) aliasFixture {
	t.Helper()
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
	reviews := &aliasReviews{snap: snap, writers: map[string]bool{}, bodies: map[string]string{}}
	cfg := flow.DefaultConfig()
	cfg.Operators, cfg.CriteriaSyncActor = []string{"operator"}, "github"
	cfg.ApprovalVerifier = LiveReviews{Source: reviews}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	tier := 1
	ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "example", Title: "Example", Owner: "pat", PredictedTier: &tier, Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	ok(eng.ApprovePlan(t.Context(), "pat", "", "I1", nil))
	ok(eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1"))
	ok(eng.Submit(t.Context(), "laptop", "", "R1", "metronome/I1.1"))
	ok(eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &[]int{1}, Approvers: approvers}))
	partial := flow.PartialReviewSettings{RequiredAIReviewers: &[]string{"acme-reviewer"}, ApprovalCoversBotSummaries: &covers}
	if aliases {
		partial.AIReviewerAliases = &aliasMap
	}
	ok(eng.SetReviewSettings(t.Context(), "operator", "", "default", partial))
	posts := 0
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/merge-ready" {
			posts++
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}}
	poller := Poller{ReviewCache: &ReviewCache{}, Client: client, Source: roundSource{snap}, Reviews: reviews, Now: func() time.Time { return now }}
	return aliasFixture{eng: eng, poller: poller, snap: snap, reviews: reviews, now: &now, posts: &posts}
}

func (f aliasFixture) poll(t *testing.T, rounds int) (res PollResult) {
	t.Helper()
	for range rounds {
		var err error
		if res, err = f.poller.Once(t.Context()); err != nil || len(res.Errors) > 0 {
			t.Fatal(res, err)
		}
	}
	return res
}

// arrive polls once before the reviews and conversation exist, then twice after they arrive 20 minutes later.
func (f aliasFixture) arrive(t *testing.T) PollResult {
	t.Helper()
	reviews, conversation := f.snap.Reviews, f.reviews.activity.Conversation
	f.snap.Reviews, f.reviews.activity.Conversation = nil, nil
	f.poll(t, 1)
	f.snap.Reviews, f.reviews.activity.Conversation = reviews, conversation
	*f.now = f.now.Add(20 * time.Minute)
	return f.poll(t, 2)
}

func (f aliasFixture) slice() (sl flow.Slice, question string) {
	f.eng.View(func(s *flow.State) {
		sl = s.SliceView("I1.1")
		if sl.MergeAsk != nil {
			question = s.Flags[sl.MergeAsk.ID].Question
		}
	})
	return sl, question
}

func (f aliasFixture) events(kind string, after int64) (found []flow.Event) {
	for _, event := range f.eng.EventsAfter(after, 0) {
		if event.Type == kind {
			found = append(found, event)
		}
	}
	return found
}

func TestAIReviewerAliasReadiness(t *testing.T) {
	reviewedAt := t0.Add(5 * time.Minute)
	for _, state := range []ReviewState{ReviewCommented, ReviewApproved} {
		for _, on := range []bool{true, false} {
			read := aliasRead([]ReviewBody{aliasBody("R1", "reviewer-bot", false, state, reviewedAt)})
			got := EvaluateHumanReview(inReview("head"), aliasSettings(on), flow.DefaultMergeSettings(), aliasOpenSnapshot(), read, reviewedAt.Add(time.Hour), func(string) (bool, error) { return false, nil })
			reach := humanReviewReach(aliasSettings(on), aliasOpenSnapshot(), read.Activity)
			if on && (got.Readiness != ReadinessReady || !got.ReachAt.Equal(reviewedAt) || !reach.Equal(reviewedAt) || got.Err != nil) {
				t.Fatalf("%s aliases on: %+v reach %v", state, got, reach)
			}
			if !on && (got.Readiness != ReadinessNotReady || got.Reason != "waiting for acme-reviewer to review the current head" || !reach.Equal(t0)) {
				t.Fatalf("%s aliases off: %+v reach %v", state, got, reach)
			}
		}
	}
}

func TestAIReviewerAliasThread(t *testing.T) {
	opener := Comment{ID: "C1", Author: Author{Login: "reviewer-bot"}, Body: "Consider a guard here.", CreatedAt: t0}
	reply := Comment{ID: "C2", Author: Author{Login: "pat", Person: true}, Body: "Looking.", CreatedAt: t0.Add(time.Minute)}
	thread := Thread{ID: "T1", Path: "main.go", Line: 3, Comments: []Comment{reply, opener}}
	bodies := []ReviewBody{aliasBody("R1", "reviewer-bot", false, ReviewCommented, t0)}
	got := HumanReviewReadiness(aliasSettings(true), flow.DefaultMergeSettings(), aliasOpenSnapshot(), aliasRead(bodies, thread))
	if got.Readiness != ReadinessNotReady || got.Reason != "a required reviewer's thread is unresolved" {
		t.Fatalf("aliases on: %+v", got)
	}
	thread.Outdated = true
	if !startedByRequiredAI(thread, aliasSettings(true)) || startedByRequiredAI(thread, aliasSettings(false)) {
		t.Fatal("outdated alias thread must count as started by the required reviewer only with aliases")
	}
}

func TestAIReviewerAliasApprovalNotCountedAsHuman(t *testing.T) {
	for _, on := range []bool{true, false} {
		f := newAliasFixture(t, on, false, nil)
		f.reviews.writers["reviewer-bot"] = true
		f.snap.Reviews = []Review{{ID: "R1", Author: "reviewer-bot", AuthorPerson: true, CommitSHA: "abc", State: ReviewApproved, SubmittedAt: f.now.Add(time.Minute)}}
		res := f.arrive(t)
		approved := f.events(flow.EvPRApproved, 0)
		if sl, _ := f.slice(); (on && len(approved) != 0) || (!on && (len(approved) != 1 || sl.PR.ApprovedBy != "reviewer-bot")) {
			t.Fatalf("aliases %v: approvals %+v %+v %+v", on, approved, sl.PR, res)
		}
	}
}

func TestAIReviewerAliasCover(t *testing.T) {
	merge := flow.DefaultMergeSettings()
	merge.AutoTiers = []int{1}
	for _, test := range []struct {
		name, login string
		person, on  bool
	}{{"bot", "reviewer-bot[bot]", false, true}, {"user", "reviewer-bot", true, true}, {"user aliases off", "reviewer-bot", true, false}} {
		t.Run(test.name, func(t *testing.T) {
			author := Author{Login: test.login, Person: test.person, Bot: !test.person}
			approvedAt := t0.Add(10 * time.Minute)
			settings := aliasSettings(test.on)
			settings.ApprovalCoversBotSummaries = true
			body := aliasBody("R1", test.login, test.person, ReviewApproved, approvedAt)
			body.Body = "Looks correct."
			snap := aliasOpenSnapshot()
			snap.Reviews = []Review{{ID: "R1", Author: test.login, State: ReviewApproved, CommitSHA: "head", SubmittedAt: approvedAt}}
			policy := approvalPolicy{item: flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}, merge: merge, review: settings, canWrite: func(string) (bool, error) { return false, nil }, requiredReviewReady: test.on}
			cover := coverFor(inReview("head"), snap, aliasRead([]ReviewBody{body}).Activity, policy)
			comment := Comment{ID: "S1", Author: author, Body: "Summary: no issues.", CreatedAt: approvedAt.Add(-time.Minute)}
			late := comment
			late.CreatedAt = approvedAt.Add(time.Minute)
			if cover.at.Equal(approvedAt) != test.on || cover.at.IsZero() == test.on || cover.coversApprovedBody(body, settings, "head") != test.on || cover.coversConversation(comment, settings) != test.on || cover.coversConversation(late, settings) {
				t.Fatalf("aliases %v: cover %+v", test.on, cover)
			}

			f := newAliasFixture(t, test.on, true, nil)
			at := f.now.Add(time.Minute)
			f.reviews.writers["pat"], f.reviews.bodies["R1"] = true, "Looks correct."
			f.reviews.activity.Conversation = []Comment{{ID: "S1", Author: author, Body: "Summary: the change looks correct.", CreatedAt: at}}
			f.snap.Reviews = []Review{
				{ID: "R1", Author: test.login, AuthorPerson: test.person, AuthorBot: !test.person, CommitSHA: "abc", State: ReviewApproved, SubmittedAt: at.Add(time.Minute)},
				{ID: "R2", Author: "pat", AuthorPerson: true, CommitSHA: "abc", State: ReviewApproved, SubmittedAt: at.Add(2 * time.Minute)},
			}
			res := f.arrive(t)
			sl, _ := f.slice()
			report := strings.Join(append(append([]string{}, res.Notes...), res.Errors...), "\n")
			held := len(f.events(flow.EvAutoMergeHoldStarted, 0)) > 0 && sl.AutoMergeHold != nil
			if !test.on && (held || sl.Status == flow.SliceApproved) {
				t.Fatalf("aliases off: uncovered alias summary still reached the hold: %s %+v", sl.Status, sl.AutoMergeHold)
			}
			if test.on && (strings.Contains(report, "review triage pending") || !held || sl.Status != flow.SliceApproved || sl.PR.ApprovedBy != "pat" || sl.PR.ApprovedKind != "human") {
				t.Fatalf("hold not started: %s %+v %+v\n%s", sl.Status, sl.PR, sl.AutoMergeHold, report)
			}
		})
	}
}
