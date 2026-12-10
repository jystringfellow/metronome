package github_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func dependentExecutionFixture(t *testing.T, on bool) *executionFixture {
	t.Helper()
	f := &executionFixture{t: t, now: time.Now(), source: fakeGitHub{}, merger: &executionMerger{outcome: github.MergeOutcome{Merged: true, SHA: strings.Repeat("a", 40)}}}
	f.reviews = &executionReviews{mergeEligibilityReviews: mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: true}, prs: map[string]*github.Snapshot{}}}
	f.cfg = operatedConfig()
	f.cfg.ApprovalVerifier = github.LiveReviews{Source: f.reviews}
	f.cfg.CriteriaSyncActor = "github"
	f.storage = store.NewMemory()
	var err error
	f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	ok := func(r flow.Result, e error) { must(t, r, e) }
	ok(f.engine.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: new(1)}}))
	ok(f.engine.StartPlan(t.Context(), "planner", "", "", "I1"))
	ok(f.engine.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{
		{Title: "First", Repo: "acme/app", Approvers: []string{"pat"}},
		{Title: "Second", Repo: "acme/app", Approvers: []string{"pat"}, After: []int{1}},
	}, ""))
	ok(f.engine.ApprovePlan(t.Context(), "operator", "", "I1", new(1)))
	r, e := f.engine.Claim(t.Context(), "laptop", "", "laptop", "", "I1.1")
	must(t, r, e)
	var run string
	f.engine.View(func(s *flow.State) { run = s.Slices["I1.1"].RunID })
	ok(f.engine.Submit(t.Context(), "laptop", "", run, "metronome/I1.1"))
	settings := flow.PartialMergeSettings{AutoTiers: new([]int{1}), AutoMergeDelay: new("1s")}
	if on {
		settings.LandBeforeDependents = new(true)
	}
	ok(f.engine.SetMergeSettings(t.Context(), "operator", "", "default", settings))
	head := strings.Repeat("b", 40)
	pr := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: head, State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ReviewDecision: "APPROVED", Reviews: []github.Review{{ID: "review-0", Author: "pat", AuthorPerson: true, CommitSHA: head, State: github.ReviewApproved, SubmittedAt: f.now.Add(-time.Minute)}}}
	f.source["acme/app metronome/I1.1"] = pr
	f.reviews.prs["acme/app#7"] = pr
	f.handler = api.Handler(f.engine)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{f.handler}}}
	f.poller = github.Poller{Client: client, Source: f.source, Reviews: f.reviews, Merger: f.merger, Now: func() time.Time { return f.now }}
	for range 3 {
		f.poll()
	}
	return f
}

func TestPollAutoMergesSliceAheadOfItsDependent(t *testing.T) {
	f := dependentExecutionFixture(t, true)
	sl := f.view()
	if sl.Status != flow.SliceApproved || sl.AutoMergeHold == nil {
		t.Fatal("no auto-merge hold while the dependent sibling waits", sl)
	}
	f.now = f.now.Add(2 * time.Second)
	if res := f.poll(); len(res.Errors) != 0 {
		t.Fatal(res.Errors, res.Notes)
	}
	if sl := f.view(); f.merger.puts != 1 || sl.Status != flow.SliceMerged {
		t.Fatal("hold did not merge", f.merger, sl)
	}
	var waits []string
	f.engine.View(func(s *flow.State) { waits = s.Slices["I1.2"].WaitsOn })
	if len(waits) != 0 {
		t.Fatal("dependent still waits after the merge", waits)
	}
}

func TestPollKeepsDependentDeadlockByDefault(t *testing.T) {
	f := dependentExecutionFixture(t, false)
	f.now = f.now.Add(2 * time.Second)
	f.poll()
	if sl := f.view(); sl.AutoMergeHold != nil || sl.MergeAsk != nil || f.merger.puts != 0 || sl.Status != flow.SliceApproved {
		t.Fatal("setting off changed readiness", sl)
	}
}
