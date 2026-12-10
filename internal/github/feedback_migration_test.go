package github_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

// A slice recorded before the any-time rule, with a trusted fix command from before its submit, ignores the
// command until the instance moves it onto the rule; after the move the next poll reworks it exactly as a PR
// recorded under the rule does.
func TestPollMigratedSliceTriagesFeedbackFromBeforeSubmit(t *testing.T) {
	submitted := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	clock := submitted
	now := func() time.Time { return clock }
	eng := discoveryEngineWithStore(t, flow.DefaultConfig(), legacyStore{store.NewMemory()}, now, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	clock = submitted.Add(36 * time.Second)
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
	source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return pr, nil }, snapshot: &pr.Snapshot}
	reviews := settledReviews(&pr.Snapshot)
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	poller := github.Poller{
		Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: source, Reviews: reviews, Now: now, Skipped: &github.SkippedCommands{},
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := poller.Once(t.Context())
		if err != nil || len(res.Errors) != 0 {
			t.Fatal(res, err)
		}
		return res
	}
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	if sl := slice(t, eng); sl.PR == nil || sl.PR.FeedbackAnyTime || !sl.OnLegacyFeedbackFloor() {
		t.Fatalf("not a legacy open slice: %+v", sl.PR)
	}
	comment := github.Comment{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "/metronome fix", CreatedAt: submitted.Add(-10 * time.Second), URL: "https://example.com/C1"}
	reviews.activity.Conversation = []github.Comment{comment}
	if res := poll(); len(res.Recorded) != 0 || slice(t, eng).Status != flow.SliceInReview {
		t.Fatalf("time floor acted on the early command: %+v", res)
	}
	moved, err := eng.MigrateFeedbackAnyTime(t.Context(), flow.SystemActor)
	if err != nil || len(moved) != 1 {
		t.Fatal(moved, err)
	}
	poller.Skipped = &github.SkippedCommands{}
	res := poll()
	wantRecorded(t, res, "review-rework")
	sl := slice(t, eng)
	want := []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", URL: comment.URL, CreatedAt: comment.CreatedAt}}
	if !sl.PR.FeedbackAnyTime || len(sl.ReviewComments) != 1 || sl.ReviewComments[0] != want[0] {
		t.Fatal(sl.PR, sl.ReviewComments)
	}
}

// An unresolved trusted thread from before the slice's submit is likewise ignored by a slice still on the time
// floor, and is triaged once the instance has moved the slice onto the rule.
func TestPollMigratedSliceTriagesUnresolvedThreadFromBeforeSubmit(t *testing.T) {
	submitted := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	clock := submitted
	now := func() time.Time { return clock }
	eng := discoveryEngineWithStore(t, flow.DefaultConfig(), legacyStore{store.NewMemory()}, now, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
	clock = submitted.Add(36 * time.Second)
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}}
	source := &discoverySource{lookup: func(_, _ string) (*github.PullRequest, error) { return pr, nil }, snapshot: &pr.Snapshot}
	reviews := settledReviews(&pr.Snapshot)
	transport := &countingTransport{handlerTransport: handlerTransport{api.Handler(eng)}}
	poller := github.Poller{
		Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}},
		Source: source, Reviews: reviews, Now: now, Skipped: &github.SkippedCommands{},
	}
	poll := func() github.PollResult {
		t.Helper()
		res, err := poller.Once(t.Context())
		if err != nil || len(res.Errors) != 0 {
			t.Fatal(res, err)
		}
		return res
	}
	wantRecorded(t, poll(), "pr-opened", "checks", "ready-for-review")
	reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 3, Comments: []github.Comment{
		{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain this", CreatedAt: submitted.Add(-10 * time.Second), URL: "https://example.com/C1"}}}}
	clock = clock.Add(time.Hour)
	if res := poll(); len(res.Recorded) != 0 || slice(t, eng).Status != flow.SliceInReview {
		t.Fatalf("time floor acted on the early thread: %+v", res)
	}
	if moved, err := eng.MigrateFeedbackAnyTime(t.Context(), flow.SystemActor); err != nil || len(moved) != 1 {
		t.Fatal(moved, err)
	}
	poller.Skipped = &github.SkippedCommands{}
	clock = clock.Add(time.Hour)
	res := poll()
	sl := slice(t, eng)
	if len(res.Recorded) != 1 || sl.Status != flow.SliceQueued || !sl.Rework || len(sl.ReviewComments) != 1 || sl.ReviewComments[0].ID != "T1" || sl.ReviewComments[0].Kind != "thread" {
		t.Fatalf("migrated slice did not rework on the early thread: %+v %s %+v", res.Recorded, sl.Status, sl.ReviewComments)
	}
}
