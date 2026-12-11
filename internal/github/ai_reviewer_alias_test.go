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

func aliasSettings(on bool) flow.ReviewSettings {
	settings := flow.DefaultReviewSettings()
	settings.RequiredAIReviewers = []string{"acme-reviewer"}
	if on {
		settings.AIReviewerAliases = map[string][]string{"acme-reviewer": {"reviewer-bot"}}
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

	outdated := thread
	outdated.Outdated = true
	if !startedByRequiredAI(outdated, aliasSettings(true)) {
		t.Fatal("outdated alias thread not treated as started by the required reviewer")
	}
	if startedByRequiredAI(outdated, aliasSettings(false)) {
		t.Fatal("outdated alias thread treated as required without aliases")
	}
}

func TestAIReviewerAliasCover(t *testing.T) {
	approvedAt := t0.Add(10 * time.Minute)
	merge := flow.DefaultMergeSettings()
	merge.AutoTiers = []int{1}
	item := flow.Item{PlanConfirmedTier: true, ConfirmedTier: 1}
	canWrite := func(string) (bool, error) { return false, nil }
	for _, test := range []struct {
		name, login string
		person      bool
	}{{"bot", "reviewer-bot[bot]", false}, {"user", "reviewer-bot", true}} {
		for _, on := range []bool{true, false} {
			settings := aliasSettings(on)
			settings.ApprovalCoversBotSummaries = true
			body := aliasBody("R1", test.login, test.person, ReviewApproved, approvedAt)
			body.Body = "Looks correct."
			snap := aliasOpenSnapshot()
			snap.Reviews = []Review{{ID: "R1", Author: test.login, State: ReviewApproved, CommitSHA: "head", SubmittedAt: approvedAt}}
			activity := aliasRead([]ReviewBody{body}).Activity
			policy := approvalPolicy{item: item, merge: merge, review: settings, canWrite: canWrite, requiredReviewReady: on}
			cover := coverFor(inReview("head"), snap, activity, policy)
			comment := Comment{ID: "S1", Author: Author{Login: test.login, Person: test.person, Bot: !test.person}, Body: "Summary: no issues.", CreatedAt: approvedAt.Add(-time.Minute)}
			if on {
				if !cover.at.Equal(approvedAt) || !cover.coversApprovedBody(body, settings, "head") || !cover.coversConversation(comment, settings) {
					t.Fatalf("%s aliases on: cover %+v", test.name, cover)
				}
				late := comment
				late.CreatedAt = approvedAt.Add(time.Minute)
				if cover.coversConversation(late, settings) {
					t.Fatalf("%s: comment after the cover time was covered", test.name)
				}
				continue
			}
			if test.person && (!cover.at.IsZero() || cover.coversConversation(comment, settings) || cover.coversApprovedBody(body, settings, "head")) {
				t.Fatalf("user aliases off: cover %+v", cover)
			}
		}
	}
}

type aliasReviews struct {
	cacheReviews
	writers map[string]bool
}

func (r *aliasReviews) CanWrite(_ context.Context, _ string, login string) (bool, error) {
	return r.writers[flow.NormalizeBotLogin(login)], nil
}

func aliasPoll(t *testing.T, on, covers bool, reviews *aliasReviews, snap *Snapshot, start time.Time) (*flow.Engine, PollResult) {
	t.Helper()
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := start
	clock := func() time.Time { return now }
	cfg := flow.DefaultConfig()
	cfg.Operators, cfg.CriteriaSyncActor = []string{"operator"}, "github"
	cfg.ApprovalVerifier = LiveReviews{Source: reviews}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), clock)
	if err != nil {
		t.Fatal(err)
	}
	tier := 1
	ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "example", Title: "Example", Owner: "pat", PredictedTier: &tier, Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	ok(eng.ApprovePlan(t.Context(), "pat", "", "I1", nil))
	ok(eng.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1"))
	ok(eng.Submit(t.Context(), "laptop", "", "R1", "metronome/I1.1"))
	eng.View(func(s *flow.State) { s.Items["I1"].PlanConfirmedTier = true })
	ok(eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &[]int{1}}))
	partial := flow.PartialReviewSettings{RequiredAIReviewers: &[]string{"acme-reviewer"}, ApprovalCoversBotSummaries: &covers}
	if on {
		partial.AIReviewerAliases = &map[string][]string{"acme-reviewer": {"reviewer-bot"}}
	}
	ok(eng.SetReviewSettings(t.Context(), "operator", "", "default", partial))
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}}
	reviews.activity.HeadSHA, reviews.activity.Viewer, reviews.activity.Visibility = snap.HeadSHA, "example[bot]", "PRIVATE"
	arrived, activity := snap.Reviews, reviews.activity
	snap.Reviews, reviews.activity.Conversation, reviews.activity.ReviewBodies = nil, nil, nil
	poller := Poller{Client: client, Source: roundSource{snap}, Reviews: reviews, Now: clock}
	var res PollResult
	for round := range 3 {
		if round == 1 {
			snap.Reviews, reviews.activity, now = arrived, activity, start.Add(20*time.Minute)
		}
		res, err = poller.Once(t.Context())
		if err != nil {
			t.Fatal(res, err)
		}
	}
	return eng, res
}

func aliasSlice(eng *flow.Engine) (sl flow.Slice) {
	eng.View(func(s *flow.State) { sl = *s.Slices["I1.1"] })
	return sl
}

func aliasEvents(eng *flow.Engine, kind string) (found []flow.Event) {
	for _, event := range eng.EventsAfter(0, 0) {
		if event.Type == kind {
			found = append(found, event)
		}
	}
	return found
}

func TestAIReviewerAliasApprovalNotCountedAsHuman(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	at := start.Add(time.Minute)
	for _, on := range []bool{true, false} {
		snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN",
			Reviews: []Review{{ID: "R1", Author: "reviewer-bot", CommitSHA: "head", State: ReviewApproved, SubmittedAt: at}}}
		reviews := &aliasReviews{writers: map[string]bool{"reviewer-bot": true}, cacheReviews: cacheReviews{activity: Activity{ReviewBodies: []ReviewBody{aliasBody("R1", "reviewer-bot", true, ReviewApproved, at)}}}}
		eng, res := aliasPoll(t, on, false, reviews, snap, start)
		approved := aliasEvents(eng, flow.EvPRApproved)
		if on && len(approved) != 0 {
			t.Fatalf("alias approval counted as an approver: %+v %+v", approved, res)
		}
		if !on && (len(approved) != 1 || aliasSlice(eng).PR.ApprovedBy != "reviewer-bot") {
			t.Fatalf("aliases off: approval not counted: %+v %+v %+v", approved, aliasSlice(eng).PR, res)
		}
	}
}

func TestAIReviewerAliasCoverAutoMergeHold(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	at := start.Add(time.Minute)
	for _, test := range []struct {
		name, login string
		person, on  bool
	}{{"bot", "reviewer-bot[bot]", false, true}, {"user", "reviewer-bot", true, true}, {"user aliases off", "reviewer-bot", true, false}} {
		t.Run(test.name, func(t *testing.T) {
			summary := Comment{ID: "S1", Author: Author{Login: test.login, Person: test.person, Bot: !test.person}, Body: "Summary: the change looks correct.", CreatedAt: at}
			alias := aliasBody("R1", test.login, test.person, ReviewApproved, at.Add(time.Minute))
			alias.Body = "Looks correct."
			human := aliasBody("R2", "pat", true, ReviewApproved, at.Add(2*time.Minute))
			snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []Review{
				{ID: "R1", Author: test.login, AuthorPerson: test.person, AuthorBot: !test.person, CommitSHA: "head", State: ReviewApproved, SubmittedAt: alias.CreatedAt},
				{ID: "R2", Author: "pat", AuthorPerson: true, CommitSHA: "head", State: ReviewApproved, SubmittedAt: human.CreatedAt},
			}}
			reviews := &aliasReviews{writers: map[string]bool{"pat": true}, cacheReviews: cacheReviews{activity: Activity{Conversation: []Comment{summary}, ReviewBodies: []ReviewBody{alias, human}}}}
			eng, res := aliasPoll(t, test.on, true, reviews, snap, start)
			sl := aliasSlice(eng)
			report := strings.Join(append(append([]string{}, res.Notes...), res.Errors...), "\n")
			held := len(aliasEvents(eng, flow.EvAutoMergeHoldStarted)) > 0 && sl.AutoMergeHold != nil
			if !test.on {
				if held || sl.Status == flow.SliceApproved {
					t.Fatalf("aliases off: uncovered alias summary still reached the hold: %s %+v", sl.Status, sl.AutoMergeHold)
				}
				return
			}
			if strings.Contains(report, "review triage pending") || !held || sl.Status != flow.SliceApproved || sl.PR.ApprovedBy != "pat" || sl.PR.ApprovedKind != "human" {
				t.Fatalf("hold not started: %s %+v %+v\n%s", sl.Status, sl.PR, sl.AutoMergeHold, report)
			}
		})
	}
}
