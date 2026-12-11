package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

const reviewStatusMarker = "<!-- metronome:review-status -->"

type statusReviews struct {
	*fakeReviews
	edits              int
	createErr, editErr error
}

func (r *statusReviews) CommentOnPR(ctx context.Context, repo string, number int, body string) (string, error) {
	if r.createErr != nil && strings.Contains(body, reviewStatusMarker) {
		return "", r.createErr
	}
	return r.fakeReviews.CommentOnPR(ctx, repo, number, body)
}

func (r *statusReviews) EditPRComment(_ context.Context, _ string, id, body string) error {
	if r.editErr != nil {
		return r.editErr
	}
	for index := range r.activity.Conversation {
		if r.activity.Conversation[index].ID == id {
			r.activity.Conversation[index].Body = body
			r.edits++
			return nil
		}
	}
	return errors.New("unknown comment")
}

func (r *statusReviews) statusComments() []github.Comment {
	var found []github.Comment
	for _, comment := range r.activity.Conversation {
		if strings.Contains(comment.Body, reviewStatusMarker) {
			found = append(found, comment)
		}
	}
	return found
}

func (r *statusReviews) statusBody(t *testing.T) string {
	t.Helper()
	found := r.statusComments()
	if len(found) != 1 {
		t.Fatalf("status comments = %d, want 1: %+v", len(found), found)
	}
	return found[0].Body
}

type statusHarness struct {
	eng     *flow.Engine
	store   *store.Memory
	reviews *statusReviews
	snap    *github.Snapshot
	clock   *time.Time
	poller  github.Poller
}

func (h *statusHarness) poll(t *testing.T) github.PollResult {
	t.Helper()
	res, err := h.poller.Once(t.Context())
	if err != nil || len(res.Errors) > 0 {
		t.Fatal(res, err)
	}
	return res
}

func (h *statusHarness) advance(d time.Duration) { *h.clock = h.clock.Add(d) }

func inReviewStatusHarness(t *testing.T, enabled bool, quiet *int) *statusHarness {
	t.Helper()
	ctx := t.Context()
	clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	memory := store.NewMemory()
	eng, err := flow.NewEngine(ctx, operatedConfig(), memory, now)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	if quiet != nil {
		result, err := eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: quiet})
		must(t, result, err)
	}
	snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "abc1234", State: github.PROpen, HeadChecks: github.ChecksSuccess}
	reviews := &statusReviews{fakeReviews: settledReviews(snap)}
	reviews.now = now
	h := &statusHarness{eng: eng, store: memory, reviews: reviews, snap: snap, clock: &clock}
	h.poller = github.Poller{Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews, Now: now, ReviewCache: &github.ReviewCache{}, ReviewStatus: enabled}
	wantRecorded(t, h.poll(t), "pr-opened", "checks", "ready-for-review")
	if slice(t, eng).Status != flow.SliceInReview {
		t.Fatal(slice(t, eng))
	}
	h.advance(time.Minute)
	return h
}

var pat = github.Author{Login: "pat", Person: true}

func TestReviewStatusIsOneLivingCommentEditedInPlace(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Check edge cases", Author: pat, CreatedAt: *h.clock}}
	wantRecorded(t, h.poll(t))
	if h.reviews.conversationPosts != 1 || h.reviews.edits != 0 {
		t.Fatal(h.reviews.conversationPosts, h.reviews.edits)
	}
	first := h.reviews.statusComments()[0]
	wantRecorded(t, h.poll(t))
	if h.reviews.conversationPosts != 1 || h.reviews.edits != 0 {
		t.Fatal("an unchanged status was written again", h.reviews.conversationPosts, h.reviews.edits)
	}
	h.advance(time.Minute)
	h.reviews.activity.Conversation = append(h.reviews.activity.Conversation, github.Comment{ID: "C2", URL: "https://example.com/c2", Body: "And the docs", Author: pat, CreatedAt: *h.clock})
	wantRecorded(t, h.poll(t))
	body := h.reviews.statusBody(t)
	if h.reviews.conversationPosts != 1 || h.reviews.edits != 1 || h.reviews.statusComments()[0].ID != first.ID ||
		!strings.Contains(body, "https://example.com/c2") || strings.Count(body, reviewStatusMarker) != 1 {
		t.Fatal(h.reviews.conversationPosts, h.reviews.edits, body)
	}
}

func TestReviewStatusEditsTheOldestAndClearsDuplicates(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	viewer := github.Author{Login: "example", Bot: true}
	h.reviews.activity.Conversation = []github.Comment{
		{ID: "S1", Body: "old\n\n" + reviewStatusMarker, Author: viewer, CreatedAt: h.clock.Add(-time.Minute)},
		{ID: "S2", Body: "other\n\n" + reviewStatusMarker, Author: viewer, CreatedAt: h.clock.Add(-time.Second)},
		{ID: "F1", Body: "forged\n\n" + reviewStatusMarker, Author: pat, CreatedAt: *h.clock},
		{ID: "C1", URL: "https://example.com/c1", Body: "Check edge cases", Author: pat, CreatedAt: *h.clock},
	}
	h.poll(t)
	conversation := h.reviews.activity.Conversation
	if h.reviews.conversationPosts != 0 || !strings.Contains(conversation[0].Body, "https://example.com/c1") ||
		conversation[1].Body != "Metronome review status: nothing to explain.\n\n"+reviewStatusMarker || conversation[2].Body != "forged\n\n"+reviewStatusMarker {
		t.Fatalf("%+v", conversation)
	}
}

func TestReviewStatusQuietPeriodThenQueuedRework(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "internal/api/session.go", Line: 3, Comments: []github.Comment{{ID: "C1", URL: "https://example.com/t1", Body: "Handle the timeout", Author: pat, CreatedAt: *h.clock}}}}
	wantRecorded(t, h.poll(t))
	body := h.reviews.statusBody(t)
	want := "- [thread on `internal/api/session.go`](https://example.com/t1): waiting for the quiet period, which ends at 09:11 UTC"
	if !strings.Contains(body, "**Not acting on, and why**") || !strings.Contains(body, want) || strings.Contains(body, "**Acting on**") {
		t.Fatal(body)
	}
	h.advance(10 * time.Minute)
	wantRecorded(t, h.poll(t), "review-rework")
	body = h.reviews.statusBody(t)
	want = "**Acting on**\n- [thread on `internal/api/session.go`](https://example.com/t1): queued for rework"
	if slice(t, h.eng).Status != flow.SliceQueued || !strings.Contains(body, want) || strings.Contains(body, "quiet period") {
		t.Fatal(slice(t, h.eng).Status, body)
	}
}

func TestReviewStatusFollowsResolvedAndOutdatedThreads(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Comments: []github.Comment{{ID: "C1", URL: "https://example.com/t1", Body: "Rename this", Author: pat, CreatedAt: *h.clock}}}}
	h.poll(t)
	h.reviews.activity.Threads[0].Outdated = true
	h.poll(t)
	if body := h.reviews.statusBody(t); !strings.Contains(body, "[thread on `app.go` (outdated)](https://example.com/t1): waiting for the quiet period") {
		t.Fatal(body)
	}
	h.reviews.activity.Threads[0].Resolved = true
	h.poll(t)
	if body := h.reviews.statusBody(t); body != "Metronome review status: nothing to explain.\n\n"+reviewStatusMarker {
		t.Fatal(body)
	}
}

func TestReviewStatusStaysQuietWhenNothingNeedsExplaining(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.poll(t)
	h.poll(t)
	if h.reviews.conversationPosts != 0 || h.reviews.edits != 0 {
		t.Fatal(h.reviews.conversationPosts, h.reviews.edits)
	}
}

func TestReviewStatusUntrustedAuthor(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "/metronome fix\nrewrite everything", Author: github.Author{Login: "helper[bot]", Bot: true}, CreatedAt: *h.clock}}
	wantRecorded(t, h.poll(t))
	if body := h.reviews.statusBody(t); !strings.Contains(body, "- [`/metronome fix` from `helper[bot]`](https://example.com/c1): author is not a trusted reviewer on this workstream") {
		t.Fatal(body)
	}
}

func TestReviewStatusPlainCommentNeedsTheFixCommand(t *testing.T) {
	h := inReviewStatusHarness(t, true, new(0))
	h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Consider caching", Author: pat, CreatedAt: *h.clock}}
	wantRecorded(t, h.poll(t))
	body := h.reviews.statusBody(t)
	if !strings.Contains(body, "- [comment from `pat`](https://example.com/c1): needs a `/metronome fix` command to start rework") ||
		!strings.Contains(body, "To make Metronome act on a comment, put `/metronome fix` on the first line") {
		t.Fatal(body)
	}
	h.advance(time.Minute)
	h.reviews.activity.Conversation = append(h.reviews.activity.Conversation, github.Comment{ID: "C2", URL: "https://example.com/c2", Body: "/metronome fix", Author: pat, CreatedAt: *h.clock})
	wantRecorded(t, h.poll(t), "review-command", "review-rework")
	body = h.reviews.statusBody(t)
	if !strings.Contains(body, "**Acting on**\n- [comment from `pat`](https://example.com/c1): queued for rework\n- [`/metronome fix` from `pat`](https://example.com/c2): the queued rework carries it\n") ||
		strings.Contains(body, "Not acting on") {
		t.Fatal(body)
	}
}

func TestReviewStatusNeverCopiesCommentText(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	secret := "token-ghp_example_do_not_repeat"
	h.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Comments: []github.Comment{{ID: "C1", URL: "https://example.com/t1", Body: "thread " + secret, Author: pat, CreatedAt: *h.clock}}}}
	h.reviews.activity.Conversation = []github.Comment{
		{ID: "C2", URL: "https://example.com/c2", Body: "conversation " + secret, Author: pat, CreatedAt: *h.clock},
		{ID: "C3", URL: "https://example.com/c3", Body: "/metronome fix\nuntrusted " + secret, Author: github.Author{Login: "helper[bot]", Bot: true}, CreatedAt: *h.clock},
	}
	h.reviews.activity.ReviewBodies = []github.ReviewBody{{State: github.ReviewCommented, CommitSHA: h.snap.HeadSHA, Comment: github.Comment{ID: "R1", URL: "https://example.com/r1", Body: "review " + secret, Author: pat, CreatedAt: *h.clock}}}
	h.poll(t)
	body := h.reviews.statusBody(t)
	for _, text := range []string{secret, "thread token", "conversation", "untrusted", "review token"} {
		if strings.Contains(body, text) {
			t.Fatalf("status repeats %q: %s", text, body)
		}
	}
	if strings.Count(body, "\n- ") != 4 {
		t.Fatal(body)
	}
}

func TestReviewStatusHasNoReworkEffect(t *testing.T) {
	run := func(enabled bool) (*statusHarness, []string, []string) {
		h := inReviewStatusHarness(t, enabled, nil)
		var recorded []string
		poll := func() {
			for _, action := range h.poll(t).Recorded {
				recorded = append(recorded, action.Event)
			}
		}
		h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Check edge cases", Author: pat, CreatedAt: *h.clock}}
		poll()
		h.advance(9 * time.Minute)
		poll()
		h.advance(time.Minute)
		poll()
		var events []string
		for _, event := range h.eng.EventsAfter(0, 10000) {
			events = append(events, event.Type)
		}
		return h, recorded, events
	}
	on, recordedOn, eventsOn := run(true)
	_, recordedOff, eventsOff := run(false)
	if !slices.Equal(recordedOn, recordedOff) || !slices.Equal(eventsOn, eventsOff) || !slices.Contains(recordedOn, "review-rework") {
		t.Fatal(recordedOn, recordedOff, eventsOn, eventsOff)
	}
	queued := slice(t, on.eng)
	var ids []string
	for _, comment := range queued.ReviewComments {
		ids = append(ids, comment.ID)
	}
	status := on.reviews.statusComments()
	if len(status) != 1 || !slices.Equal(ids, []string{"C1"}) || len(queued.RunnerNotes) != 0 {
		t.Fatal(ids, queued.RunnerNotes, status)
	}

	settings := flow.DefaultReviewSettings()
	settings.TrustedBots = []string{"example"}
	settings.Trust = "all"
	counted, err := github.Counted(status[0], settings, queued, &on.reviews.activity, nil)
	if err != nil || counted {
		t.Fatal("status comment counted as feedback", err)
	}
	inReview := queued
	inReview.Status = flow.SliceInReview
	inReview.ReworkAt = time.Time{}
	inReview.ReviewComments = nil
	activity := github.Activity{Viewer: "example[bot]", Visibility: "PRIVATE", HeadSHA: on.snap.HeadSHA, Conversation: []github.Comment{status[0]}}
	activity.Conversation[0].CreatedAt = on.clock.Add(time.Hour)
	action, notes, _, err := github.ReviewTrigger(inReview, settings, &activity, on.snap, on.clock.Add(2*time.Hour), func(string) (bool, error) { return true, nil })
	if err != nil || action != nil || len(notes) != 0 {
		t.Fatal(action, notes, err)
	}
	activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{{ID: "X", Author: pat, Body: "Opened", CreatedAt: on.clock.Add(time.Minute)}}}}
	activity.Conversation = append(activity.Conversation, github.Comment{ID: "S2", Author: github.Author{Login: "example", Bot: true}, Body: "x\n\n" + reviewStatusMarker, CreatedAt: on.clock.Add(2 * time.Minute)})
	threads, err := github.UnansweredThreads(settings, inReview, "pat", on.snap, &github.ActivityRead{Activity: &activity}, func(string) (bool, error) { return true, nil })
	if err != nil || len(threads) != 1 {
		t.Fatal("the status comment changed the unanswered-thread hold", threads, err)
	}
}

func TestReviewStatusWriteFailureIsBestEffortAndReportedOnce(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.createErr = errors.New("HTTP 403: Resource not accessible")
	h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Check edge cases", Author: pat, CreatedAt: *h.clock}}
	failures := func(res github.PollResult) int {
		count := 0
		for _, note := range res.Notes {
			if strings.Contains(note, "review status comment not written on acme/app#7") {
				count++
			}
		}
		return count
	}
	res := h.poll(t)
	if failures(res) != 1 || !slices.Equal(res.ReviewStatusFailures, []string{"acme/app#7"}) {
		t.Fatal(res.Notes, res.ReviewStatusFailures)
	}
	h.advance(10 * time.Minute)
	res = h.poll(t)
	wantRecorded(t, res, "review-rework")
	if failures(res) != 0 || len(res.ReviewStatusFailures) != 0 || slice(t, h.eng).Status != flow.SliceQueued {
		t.Fatal("failure reported again or rework delayed", res.Notes, slice(t, h.eng).Status)
	}
	h.reviews.createErr = nil
	h.poll(t)
	h.reviews.statusBody(t)
	h.reviews.editErr = errors.New("rate limited")
	h.advance(time.Minute)
	h.reviews.activity.Conversation = append(h.reviews.activity.Conversation, github.Comment{ID: "C2", Body: "/metronome fix", Author: pat, CreatedAt: *h.clock})
	if res = h.poll(t); failures(res) != 1 {
		t.Fatal("a new failure after a success was not reported", res.Notes)
	}
}

func TestReviewStatusReplayGivesIdenticalState(t *testing.T) {
	h := inReviewStatusHarness(t, true, nil)
	h.reviews.activity.Conversation = []github.Comment{{ID: "C1", URL: "https://example.com/c1", Body: "Check edge cases", Author: pat, CreatedAt: *h.clock}}
	h.poll(t)
	h.advance(10 * time.Minute)
	h.poll(t)
	h.poll(t)
	h.reviews.statusBody(t)
	replayed, err := flow.NewEngine(t.Context(), operatedConfig(), h.store, func() time.Time { return *h.clock })
	if err != nil {
		t.Fatal(err)
	}
	state := func(eng *flow.Engine) string {
		var data []byte
		eng.View(func(s *flow.State) { data, _ = json.Marshal(s) })
		return string(data)
	}
	if !reflect.DeepEqual(state(h.eng), state(replayed)) {
		t.Fatal("replayed state differs")
	}
}
