package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type roundReviews struct {
	*fakeReviews
	byNumber map[int]*fakeReviews
}

func (r roundReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	return r.byNumber[number].Activity(ctx, repo, number)
}

func TestPollRoundConvergedBoardCount(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	board := api.Board{ReviewReads: map[string]api.BoardReviewRead{}}
	source := fakeGitHub{}
	reviews := roundReviews{fakeReviews: &fakeReviews{}, byNumber: map[int]*fakeReviews{}}
	for n := 1; n <= 6; n++ {
		id := fmt.Sprintf("I%d.1", n)
		ws := "default"
		review := flow.DefaultReviewSettings()
		if n == 5 {
			ws = "ai"
			review.RequiredAIReviewers = []string{"ai"}
		}
		if n == 1 || n == 5 {
			board.Workstreams = append(board.Workstreams, flow.WorkstreamView{Name: ws, Review: review, Merge: flow.DefaultMergeSettings()})
		}
		sl := flow.Slice{ID: id, ItemID: fmt.Sprintf("I%d", n), Workstream: ws, Repo: "acme/app", Branch: id, Status: flow.SliceInReview,
			PR:              &flow.PR{Repo: "acme/app", Number: n, HeadSHA: "head-a", HeadSeenAt: now.Add(-time.Hour), FirstSeenAt: now.Add(-time.Hour), ChecksRecorded: true, ChecksGreen: true, ReadySince: now.Add(-time.Hour)},
			CommandTracking: &flow.CommandTracking{Repo: "acme/app", Number: n, Since: now.Add(-time.Hour)}}
		snap := &github.Snapshot{Repo: "acme/app", Number: n, HeadSHA: "head-a", State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ChecksGreenAt: now.Add(-time.Minute)}
		activity := settledReviews(snap)
		switch n {
		case 1:
			// Empty-head and wrong-PR entries are no-op reply paths, including the
			// needsCurrent refresh. Neither requires a fresh preflight read.
			sl.PendingReplies = []flow.PendingReplies{{RunID: "empty"}, {RunID: "other", Repo: "acme/app", Number: 99, Head: "head-a"}}
		case 2:
			sl.Status = flow.SlicePROpen
			sl.CommandTracking.Held = true
			sl.ReviewHold = &flow.ReviewHold{Repo: snap.Repo, Number: n, Head: snap.HeadSHA, Kind: flow.ReviewHoldUnknown, Reason: "review activity incomplete"}
			activity.activity.Truncated = true
			activity.activity.Gaps = []github.Gap{{Part: "comments", Read: 1, Total: 2, Reason: "budget exhausted"}}
		case 3:
			sl.Status = flow.SliceApproved
			sl.PR.ApprovedSHA = snap.HeadSHA
			snap.MergeState = "BEHIND"
			sl.BranchUpdates = 1
			sl.BranchUpdate = &flow.HeadAttempt{HeadSHA: snap.HeadSHA, At: now, Seq: 1}
		case 4:
			sl.Status = flow.SliceApproved
			sl.PR.ApprovedSHA = snap.HeadSHA
			sl.MergeAsk = &flow.Flag{ID: "merge-ask"}
			snap.Reviews = []github.Review{{ID: "approval", Author: "rev", State: github.ReviewApproved, CommitSHA: snap.HeadSHA, SubmittedAt: now}}
		case 5:
			activity.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "ai-review", Author: github.Author{Login: "ai[bot]", Bot: true}, CreatedAt: now.Add(-time.Minute)}, State: github.ReviewCommented, CommitSHA: snap.HeadSHA}}
		case 6:
			activity.activity.Truncated = true
			activity.activity.Gaps = []github.Gap{{Part: "comments", Read: 1, Total: 2, Reason: "budget exhausted"}}
		}
		if n == 2 || n == 6 {
			board.ReviewReads[id] = api.BoardReviewRead{Repo: snap.Repo, Number: n, HeadSHA: snap.HeadSHA, Parts: []api.ReviewReadPart{{Part: "activity.comments", Read: 1, Total: 2, Reason: "budget exhausted", ObservedAt: now.Add(-time.Minute)}}}
		}
		board.Slices = append(board.Slices, sl)
		board.Items = append(board.Items, flow.Item{ID: sl.ItemID, Status: flow.ItemExecuting})
		source["acme/app "+sl.Branch] = snap
		reviews.byNumber[n] = activity
	}
	boards, coveragePosts, humanPosts, otherPosts := 0, 0, 0, 0
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/board":
			boards++
			_ = json.NewEncoder(w).Encode(board)
		case r.URL.Path == "/v1/github/review-read":
			coveragePosts++
			_ = json.NewEncoder(w).Encode(flow.Result{})
		case r.URL.Path == "/v1/github/human-review":
			humanPosts++
			// The ownerless item and empty fallback list yield no events.
			_ = json.NewEncoder(w).Encode(flow.Result{})
		default:
			otherPosts++
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			_ = json.NewEncoder(w).Encode(flow.Result{})
		}
	})}}}
	poller := github.Poller{Client: client, Source: source, Reviews: reviews, Now: func() time.Time { return now }}
	for round := 1; round <= 2; round++ {
		boards, coveragePosts, humanPosts, otherPosts = 0, 0, 0, 0
		res, err := poller.Once(t.Context())
		if err != nil || boards != 1 || coveragePosts != 0 || humanPosts != 1 || otherPosts != 0 {
			t.Fatalf("round %d: boards=%d review-reads=%d human=%d other=%d result=%+v err=%v", round, boards, coveragePosts, humanPosts, otherPosts, res, err)
		}
	}
}

func TestPollCompleteReadsWithoutPriorNote(t *testing.T) {
	for _, mode := range []string{"follow", "once", "new head"} {
		t.Run(mode, func(t *testing.T) {
			poll := newCommandPoll(t, true)
			poll.handler = api.Handler(poll.engine)
			posts := 0
			poll.before = func(r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/github/review-read" {
					posts++
				}
			}
			if mode == "new head" {
				poll.snap.HeadSHA = "head-b"
			}
			var result github.PollResult
			var err error
			if mode == "follow" {
				result, err = poll.poller.Follow(t.Context(), "I1.1")
			} else {
				result, err = poll.poller.Once(t.Context())
			}
			if err != nil || len(result.Errors) != 0 || posts != 0 {
				t.Fatal(result, err, posts)
			}
			if mode == "new head" && slice(t, poll.engine).PR.HeadSHA != "head-b" {
				t.Fatal("head was not recorded")
			}
		})
	}
}

func TestPollReviewReadChangesAcrossRounds(t *testing.T) {
	poll := newCommandPoll(t, true)
	poll.handler = api.Handler(poll.engine)
	poll.reviews.activity.Truncated = true
	poll.reviews.activity.Gaps = []github.Gap{{Part: "comments", Read: 1, Total: 2, Reason: "budget exhausted"}}
	posts := 0
	poll.before = func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/review-read" {
			posts++
		}
	}
	for round, wantPosts := range []int{1, 0, 1, 0} {
		poll.clock = poll.clock.Add(time.Minute)
		if round == 2 {
			poll.reviews.activity.Truncated = false
			poll.reviews.activity.Gaps = nil
		}
		posts = 0
		result, err := poll.poller.Once(t.Context())
		if err != nil || posts != wantPosts {
			t.Fatal(round, posts, wantPosts, result, err)
		}
		if round < 2 && len(result.Coverage) != 1 {
			t.Fatal("unchanged gaps must still be reported", result)
		}
		var board api.Board
		if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		_, visible := board.ReviewReads["I1.1"]
		if visible != (round < 2) {
			t.Fatal(round, board.ReviewReads)
		}
	}
}

func TestPollStaleNegativeSnapshotKeepsNewHeadMergeAsk(t *testing.T) {
	eng, client, snap, _ := pollingApprovedSlice(t)
	snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
	poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: settledReviews(snap)}
	pollMerge(t, poller)
	view := func() flow.Slice {
		var sl flow.Slice
		eng.View(func(state *flow.State) { sl = state.SliceView("I1.1") })
		return sl
	}
	original := view().MergeAsk.ID
	snap.MergeState = "BLOCKED"
	handler := api.Handler(eng)
	boards, withdrawals := 0, 0
	replacement := ""
	client.HTTP.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			boards++
			if boards == 2 {
				check := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
				check(eng.PROpened(t.Context(), "github", "", "I1.1", snap.Repo, snap.Number, "new-head"))
				check(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "new-head", true))
				check(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
				check(eng.PRApproved(t.Context(), "github", "", "I1.1", "new-head", "rev"))
				check(eng.MergeReadiness(t.Context(), "github", "", "I1.1", snap.Repo, snap.Number, "new-head", "", true, ""))
				replacement = view().MergeAsk.ID
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/merge-ready" {
			withdrawals++
		}
		handler.ServeHTTP(w, r)
	})}
	result := pollMerge(t, poller)
	current := view()
	if boards != 2 || withdrawals != 0 || replacement == "" || replacement == original || current.MergeAsk == nil || current.MergeAsk.ID != replacement || current.MergeAsk.Closed {
		t.Fatal(boards, withdrawals, original, replacement, current.MergeAsk, result)
	}
}

func TestPollDelayedIncompleteObservationClearsInLaterEligibleRound(t *testing.T) {
	poll := newCommandPoll(t, true)
	handler := api.Handler(poll.engine)
	var delayed api.ReviewReadRequest
	posts := 0
	delay := true
	poll.poller.Client.HTTP.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/review-read" {
			posts++
			if delay {
				if err := json.NewDecoder(r.Body).Decode(&delayed); err != nil {
					t.Fatal(err)
				}
				_ = json.NewEncoder(w).Encode(flow.Result{})
				return
			}
		}
		handler.ServeHTTP(w, r)
	})}
	poll.reviews.activity.Truncated = true
	poll.reviews.activity.Gaps = []github.Gap{{Part: "comments", Read: 1, Total: 2, Reason: "budget exhausted"}}
	if _, err := poll.poller.Once(t.Context()); err != nil || posts != 1 {
		t.Fatal(err, posts)
	}
	// A second poller can observe completion while the earlier request is delayed.
	poll.clock = poll.clock.Add(time.Minute)
	poll.reviews.activity.Truncated, poll.reviews.activity.Gaps = false, nil
	posts = 0
	if _, err := poll.poller.Once(t.Context()); err != nil || posts != 0 {
		t.Fatal(err, posts)
	}
	delay = false
	if err := poll.poller.Client.Post(t.Context(), "/v1/github/review-read", "delayed", delayed, nil); err != nil {
		t.Fatal(err)
	}
	var board api.Board
	if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if len(board.ReviewReads["I1.1"].Parts) != 1 {
		t.Fatal(board.ReviewReads)
	}
	// Only an eligible round that both sees the note and attempts the part clears it.
	poll.clock = poll.clock.Add(time.Minute)
	posts = 0
	if _, err := poll.poller.Once(t.Context()); err != nil || posts != 1 {
		t.Fatal(err, posts)
	}
	board = api.Board{}
	if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	if len(board.ReviewReads) != 0 {
		t.Fatal(board.ReviewReads)
	}
}
