package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestPollPostsReviewReadCoverage(t *testing.T) {
	type round struct {
		result github.PollResult
		writes int64
	}
	run := func(t *testing.T, mode string) round {
		t.Helper()
		poll := newCommandPoll(t, true)
		headSeenAt := slice(t, poll.engine).PR.HeadSeenAt
		poll.clock = poll.clock.Add(time.Minute)
		pages := newReviewPages(t)
		pages.threads, pages.reviews = 2, 100
		pages.editPage = func(kind string, pr pageObject) error {
			if kind == "first" {
				threads := pr["reviewThreads"].(pageObject)["nodes"].([]pageObject)
				threads[1]["comments"] = pageConnection("after", "", 220, false, func(index int) pageObject { return pages.comment(1, index) })
			}
			return nil
		}
		gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
		poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
		handler := api.Handler(poll.engine)
		var reports []api.ReviewReadRequest
		skip := mode == "stale head" || mode == "stale generation" || mode == "done item" || mode == "dropped item" || mode == "dropped slice"
		poll.poller.Client.HTTP.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v1/board" && (mode == "legacy" || skip && pages.activityCalls != 0):
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				var board map[string]json.RawMessage
				if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "legacy":
					delete(board, "review_reads")
				case "stale head":
					board["slices"] = json.RawMessage(strings.ReplaceAll(string(board["slices"]), `"head-a"`, `"head-b"`))
				case "stale generation":
					board["slices"] = json.RawMessage(strings.ReplaceAll(string(board["slices"]), headSeenAt.Format(time.RFC3339Nano), poll.clock.Format(time.RFC3339Nano)))
				case "dropped slice":
					var slices []flow.Slice
					if err := json.Unmarshal(board["slices"], &slices); err != nil {
						t.Fatal(err)
					}
					slices[0].Status = flow.SliceDropped
					board["slices"], _ = json.Marshal(slices)
				case "dropped item":
					board["items"] = json.RawMessage(strings.ReplaceAll(string(board["items"]), `"status":"executing"`, `"status":"dropped"`))
				case "done item":
					board["items"] = json.RawMessage(strings.ReplaceAll(string(board["items"]), `"status":"executing"`, `"status":"done"`))
				}
				_ = json.NewEncoder(w).Encode(board)
			case r.URL.Path == "/v1/github/review-read":
				body, err := r.GetBody()
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				var report api.ReviewReadRequest
				if err := json.NewDecoder(body).Decode(&report); err != nil {
					t.Fatal(err)
				}
				reports = append(reports, report)
				if r.Header.Get(api.HeaderRequestID) != "github:I1.1:acme/app#7:review-read:head-a:round" {
					t.Fatal(r.Header)
				}
				switch mode {
				case "conflict":
					w.WriteHeader(http.StatusConflict)
				case "unknown field":
					r = httptest.NewRequest(http.MethodPost, r.URL.Path, strings.NewReader(`{"new_field":true}`))
					r.Header.Set(api.HeaderActor, "github")
					handler.ServeHTTP(w, r)
				case "unavailable":
					w.WriteHeader(http.StatusInternalServerError)
				default:
					handler.ServeHTTP(w, r)
				}
			default:
				handler.ServeHTTP(w, r)
			}
		})}
		poll.poller.PollID = func() string { return "round" }
		before := poll.engine.LastSeq()
		result, err := poll.poller.Once(t.Context())
		if err != nil || pages.activityCalls != 1 || pages.reviewCalls != 0 || len(result.Coverage) != 1 || len(result.Errors) == 0 ||
			!strings.Contains(result.Errors[0], "incomplete GitHub review data:") {
			t.Fatal(result, err, pages.activityCalls, pages.reviewCalls)
		}
		if mode == "legacy" || skip {
			if len(reports) != 0 {
				t.Fatal(reports)
			}
		} else {
			want := api.ReviewReadRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head-a", HeadSeenAt: headSeenAt, Parts: []api.ReviewReadPart{
				{Part: "activity.review_threads", Complete: true, ObservedAt: poll.clock},
				{Part: "activity.thread_comments", Threads: 2, Read: 200, Total: 470, Reason: "not reached", ObservedAt: poll.clock},
				{Part: "activity.comments", Read: 100, Total: 250, Reason: "budget exhausted", ObservedAt: poll.clock},
				{Part: "activity.reviews", Complete: true, ObservedAt: poll.clock},
			}}
			if !reflect.DeepEqual(reports, []api.ReviewReadRequest{want}) {
				t.Fatalf("got %+v, want %+v", reports, want)
			}
		}
		return round{result, poll.engine.LastSeq() - before}
	}
	legacy := run(t, "legacy")
	for _, mode := range []string{"current", "stale head", "stale generation", "done item", "dropped item", "dropped slice", "conflict", "unknown field", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			got := run(t, mode)
			if !reflect.DeepEqual(got.result.Coverage, legacy.result.Coverage) || !reflect.DeepEqual(got.result.Recorded, legacy.result.Recorded) || got.writes != legacy.writes {
				t.Fatal(got, legacy)
			}
			if mode == "unknown field" || mode == "unavailable" {
				if len(got.result.Errors) != 2 || !strings.Contains(got.result.Errors[1], "review-read:") ||
					mode == "unknown field" && !strings.Contains(got.result.Errors[1], `unknown field "new_field"`) {
					t.Fatal(got.result.Errors)
				}
			} else if !reflect.DeepEqual(got.result.Errors, legacy.result.Errors) {
				t.Fatal(got.result.Errors, legacy.result.Errors)
			}
			noted := strings.Contains(strings.Join(got.result.Notes, "\n"), "review-read note not recorded:")
			if noted != (mode == "conflict") {
				t.Fatal(got.result.Notes)
			}
		})
	}
}

func TestPollDoesNotPostReviewReadAfterMerge(t *testing.T) {
	poll := newCommandPoll(t, true)
	poll.snap.State, poll.snap.MergedBy = github.PRMerged, "pat"
	var posts int
	poll.before = func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/github/review-read" {
			posts++
		}
	}
	result := poll.poll("merged")
	if sl := slice(t, poll.engine); sl.Status != flow.SliceMerged {
		t.Fatal(sl.Status)
	}
	if posts != 0 || strings.Contains(strings.Join(result.Notes, "\n"), "review-read note not recorded:") {
		t.Fatalf("got %d review-read posts and notes %v after merge", posts, result.Notes)
	}
}

func TestPollReportsOnlyAttemptedSnapshotReviews(t *testing.T) {
	for _, mode := range []string{"full activity", "complete lister", "budget stop", "unread", "no lister", "not needed"} {
		t.Run(mode, func(t *testing.T) {
			poll := newCommandPoll(t, mode != "not needed")
			pages := newReviewPages(t)
			pages.threads, pages.nested, pages.comments, pages.reviews = 1, 1, 1, 101
			budget := 2
			if mode == "budget stop" {
				budget = 1
			} else if mode == "full activity" {
				budget = 50
			}
			gh := github.GH{Run: pages.run, ReviewPageBudget: budget}
			poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, nil
			if mode == "full activity" {
				poll.poller.Reviews = gh
			}
			if mode == "unread" || mode == "no lister" || mode == "not needed" {
				poll.snap.ReviewsIncomplete = true
				poll.snap.ReviewsGap = github.Gap{Part: "snapshot.reviews", Reason: "truncated", Read: 100, Total: -1}
				poll.poller.Source = fakeGitHub{"acme/app metronome/I1.1": poll.snap}
				if mode == "unread" {
					poll.snap.ReviewsGap.Reason = "unread: unavailable"
					poll.poller.Source = reviewReadSource{Snapshot: poll.snap, GH: gh}
				}
			}
			if mode == "full activity" || mode == "complete lister" {
				poll.handler = api.Handler(poll.engine)
				sl := slice(t, poll.engine)
				req := api.ReviewReadRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HeadSeenAt: sl.PR.HeadSeenAt,
					Parts: []api.ReviewReadPart{{Part: "snapshot.reviews", Read: 100, Total: 101, Reason: "budget exhausted", ObservedAt: poll.clock.Add(-time.Second)}}}
				if err := poll.poller.Client.Post(t.Context(), "/v1/github/review-read", "seed", req, nil); err != nil {
					t.Fatal(err)
				}
			}
			var parts []api.ReviewReadPart
			poll.before = func(r *http.Request) {
				if r.URL.Path == "/v1/github/review-read" {
					body, err := r.GetBody()
					if err != nil {
						t.Fatal(err)
					}
					defer body.Close()
					var report api.ReviewReadRequest
					if err := json.NewDecoder(body).Decode(&report); err != nil {
						t.Fatal(err)
					}
					parts = append(parts, report.Parts...)
				}
			}
			result, err := poll.poller.Follow(t.Context(), "I1.1")
			if err != nil {
				t.Fatal(result, err)
			}
			var snapshot []api.ReviewReadPart
			for _, part := range parts {
				if part.Part == "snapshot.reviews" {
					snapshot = append(snapshot, part)
				}
			}
			var want []api.ReviewReadPart
			switch mode {
			case "full activity", "complete lister":
				want = []api.ReviewReadPart{{Part: "snapshot.reviews", Complete: true, ObservedAt: poll.clock}}
			case "budget stop":
				want = []api.ReviewReadPart{{Part: "snapshot.reviews", Read: 100, Total: 101, Reason: "budget exhausted", ObservedAt: poll.clock}}
			}
			if !reflect.DeepEqual(snapshot, want) || mode == "unread" && pages.reviewCalls != 0 {
				t.Fatal(snapshot, want, result)
			}
		})
	}
}

type reviewReadSource struct {
	github.GH
	Snapshot *github.Snapshot
}

func (source reviewReadSource) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	return source.Snapshot, nil
}
