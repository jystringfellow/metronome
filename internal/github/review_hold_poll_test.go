package github_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func (test *commandPoll) heldPoll(reason string, errorCount int, events ...string) {
	test.t.Helper()
	result, err := test.poller.Once(test.t.Context())
	if err != nil || len(result.Errors) != errorCount || !strings.Contains(strings.Join(result.Notes, "\n"), "ready for review held: "+reason) {
		test.t.Fatal(result, err)
	}
	wantRecorded(test.t, result, events...)
	if sl := slice(test.t, test.engine); sl.Status != flow.SlicePROpen {
		test.t.Fatal(sl)
	}
}

func (test *commandPoll) admit(events ...string) github.PollResult {
	test.t.Helper()
	proposals, _ := github.Reconcile(slice(test.t, test.engine), test.snap)
	index := slices.IndexFunc(proposals, func(action github.Action) bool { return action.Event == "ready-for-review" })
	if index == -1 {
		test.t.Fatal(proposals)
	}
	result := test.poll(events...)
	indexRecorded := slices.IndexFunc(result.Recorded, func(action github.Action) bool { return action.Event == "ready-for-review" })
	if indexRecorded == -1 {
		test.t.Fatal(result)
	}
	want, got := proposals[index], result.Recorded[indexRecorded]
	if got.RequestID != want.RequestID || got.Request.HeadSHA != test.snap.HeadSHA || got.Request.Repo != test.snap.Repo || got.Request.Number != test.snap.Number {
		test.t.Fatalf("recorded %+v, reconcile proposed %+v", got, want)
	}
	return result
}

func (test *commandPoll) feedback() github.Comment {
	return github.Comment{ID: "C1", Author: github.Author{Login: "sam", Person: true}, Body: "Please add a test", CreatedAt: test.clock}
}

func TestPollCommandThreadDoesNotHoldReviewEntry(t *testing.T) {
	assertBrief := func(test *commandPoll, result github.PollResult, by, threadID, text string, ids ...string) {
		test.t.Helper()
		action := result.Recorded[len(result.Recorded)-1]
		if action.Event != "review-rework" || action.Request.Trigger != "command" || action.Request.By != by {
			test.t.Fatal(action)
		}
		history := test.brief(test.claim(), ids...)
		if history.ReviewTrigger != "command" || history.ReworkBy != by || len(history.ReviewComments) != 1 ||
			history.ReviewComments[0].ID != threadID || strings.Count(history.ReviewComments[0].Text, text) != 1 {
			test.t.Fatal(history)
		}
		test.poll()
	}
	for _, name := range []string{"new thread during hold", "reply in held thread"} {
		t.Run(name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.feedback()}}}
			test.heldPoll("a trusted review thread is unanswered", 0, "pr-opened", "checks")
			command := test.comment("A", "sam", "Address A")
			threadID := "T1"
			if name == "new thread during hold" {
				threadID = "T2"
				test.reviews.activity.Threads[0].Resolved = true
				test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: threadID, Comments: []github.Comment{command}})
			} else {
				thread := &test.reviews.activity.Threads[0]
				thread.Comments = append(thread.Comments, command)
			}
			result := test.admit("review-command", "ready-for-review", "review-rework")
			assertBrief(test, result, "sam", threadID, "Address A", "A")
		})
	}
	t.Run("after submit before green checks", func(t *testing.T) {
		test := newCommandPoll(t, false)
		test.poll("pr-opened")
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.comment("A", "sam", "Address A")}}}
		test.poll()
		test.clock = test.clock.Add(time.Minute)
		test.snap.HeadChecks = github.ChecksSuccess
		result := test.admit("checks", "ready-for-review", "review-rework")
		assertBrief(test, result, "sam", "T1", "Address A")
	})
	t.Run("during a rework run", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.conflict()
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{test.comment("A", "sam", "Address A")}}}
		test.poll("review-command")
		first := test.claim()
		test.brief(first, "A")
		test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T2", Comments: []github.Comment{test.comment("B", "pat", "Address B")}})
		test.poll("review-command")
		test.submit(first, flow.ReviewReply{Comment: "T1", Addressed: true})
		test.clock = test.clock.Add(time.Minute)
		test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
		result := test.admit("pr-opened", "checks", "review-replies", "ready-for-review", "review-rework")
		assertBrief(test, result, "pat", "T2", "Address B", "B")
	})
}

func TestPollReadyForReviewHold(t *testing.T) {
	failure := errors.New("unavailable")
	for _, scenario := range []struct {
		name, reason string
		errors       int
		block        func(*commandPoll)
		fix          func(*commandPoll)
	}{
		{"trusted thread", "a trusted review thread is unanswered", 0, func(test *commandPoll) {
			test.reviews.activity.Threads = []github.Thread{{Comments: []github.Comment{test.feedback()}}}
		}, func(test *commandPoll) { test.reviews.activity.Threads[0].Resolved = true }},
		{"no source", "no review source", 0, func(test *commandPoll) { test.poller.Reviews = nil }, func(test *commandPoll) { test.poller.Reviews = test.reviews }},
		{"read error", "review activity unavailable", 1, func(test *commandPoll) { test.reviews.activityErr = failure }, func(test *commandPoll) { test.reviews.activityErr = nil }},
		{"truncated", "review activity incomplete", 1, func(test *commandPoll) { test.reviews.activity.Truncated = true }, func(test *commandPoll) { test.reviews.activity.Truncated = false }},
		{"empty viewer", "viewer unknown", 0, func(test *commandPoll) { test.reviews.activity.Viewer = "" }, func(test *commandPoll) { test.reviews.activity.Viewer = "example[bot]" }},
		{"other head", "review activity is not for the current head", 1, func(test *commandPoll) { test.reviews.head = func() string { return "other" } }, func(test *commandPoll) { test.reviews.head = func() string { return test.snap.HeadSHA } }},
		{"empty head", "review activity is not for the current head", 0, func(test *commandPoll) { test.reviews.head = nil }, func(test *commandPoll) { test.reviews.head = func() string { return test.snap.HeadSHA } }},
		{"thread permission error", "review permission unavailable", 1, func(test *commandPoll) {
			test.reviews.activity.Visibility, test.reviews.permissionErr = "PUBLIC", failure
			test.reviews.activity.Threads = []github.Thread{{Comments: []github.Comment{test.feedback()}}}
		}, func(test *commandPoll) {
			test.reviews.permissionErr = nil
			test.reviews.activity.Threads[0].Resolved = true
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			scenario.block(test)
			test.heldPoll(scenario.reason, scenario.errors, "pr-opened", "checks")
			sl := slice(t, test.engine)
			if sl.CommandTracking == nil || !sl.CommandTracking.Held || !sl.CommandTracking.Since.Equal(sl.PR.ReadySince) || !sl.PR.ReadySince.Equal(test.clock) {
				t.Fatal(sl.PR, sl.CommandTracking)
			}
			previous := test.engine.LastSeq()
			test.heldPoll(scenario.reason, scenario.errors)
			if test.engine.LastSeq() != previous {
				t.Fatal("repeated hold changed the event log")
			}
			scenario.fix(test)
			test.admit("ready-for-review")
			if current := slice(t, test.engine); current.Status != flow.SliceInReview || current.CommandTracking.Held || current.CommandTrackGen != 1 {
				t.Fatal(current)
			}
		})
	}
}

func TestPollReadyForReviewThreadsSettledImmediately(t *testing.T) {
	for _, scenario := range []string{"untrusted opener", "author reply", "viewer reply", "resolved"} {
		t.Run(scenario, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			thread := github.Thread{Comments: []github.Comment{test.feedback()}}
			answer := github.Comment{CreatedAt: test.clock.Add(time.Second)}
			switch scenario {
			case "untrusted opener":
				thread.Comments[0].Author = github.Author{Login: "checker[bot]", Bot: true}
			case "author reply":
				test.reviews.activity.Author = github.Author{Login: "pat"}
				answer.Author.Login = "Pat"
				thread.Comments = append(thread.Comments, answer)
			case "viewer reply":
				answer.Author = github.Author{Login: "Example", Bot: true}
				thread.Comments = append(thread.Comments, answer)
			case "resolved":
				thread.Resolved = true
			}
			test.reviews.activity.Threads = []github.Thread{thread}
			test.admit("pr-opened", "checks", "ready-for-review")
		})
	}
}

func TestPollReadyForReviewWaitsForPendingReplies(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.poll("review-command", "review-rework")
	run := test.claim()
	test.submit(run, flow.ReviewReply{Comment: "A", Addressed: true})
	test.snap.HeadSHA = "head-b"
	test.reviews.activity.HeadSHA, test.reviews.head = "head-a", nil
	test.heldPoll("review activity is not for the current head", 1, "pr-opened", "checks")
	if test.reviews.conversationPosts != 0 {
		t.Fatal(test.reviews)
	}
	test.reviews.head = func() string { return test.snap.HeadSHA }
	test.reviews.commentErr = errors.New("could not post reply")
	test.heldPoll("review replies are pending", 1)
	test.reviews.commentErr = nil
	reads := test.reviews.activityCalls
	test.reviews.head = func() string {
		if test.reviews.activityCalls-reads == 2 {
			test.reviews.activity.Threads = []github.Thread{{ID: "T2", Resolved: true, Comments: []github.Comment{test.comment("B", "sam", "Address B")}}}
		}
		return test.snap.HeadSHA
	}
	test.admit("review-replies", "review-command", "ready-for-review", "review-rework")
	if test.reviews.activityCalls-reads != 2 || len(slice(t, test.engine).PendingReplies) != 0 {
		t.Fatal(test.reviews, slice(t, test.engine).PendingReplies)
	}
	test.brief(test.claim(), "B")
}

func TestPollReadyForReviewRejectsConcurrentPRChange(t *testing.T) {
	for _, scenario := range []struct {
		name, head string
		number     int
	}{{"new head", "head-b", 7}, {"new number with same head", "head-a", 8}} {
		t.Run(scenario.name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks = github.ChecksSuccess
			test.before = func(req *http.Request) {
				if req.URL.Path != "/v1/github/ready-for-review" {
					return
				}
				test.before = nil
				result, err := test.engine.PROpened(t.Context(), "github", "", "I1.1", test.snap.Repo, scenario.number, scenario.head)
				must(t, result, err)
				result, err = test.engine.ChecksCompletedWith(t.Context(), "github", "", "I1.1", scenario.head, true, true)
				must(t, result, err)
			}
			test.heldPoll("could not record review entry", 1, "pr-opened", "checks")
			sl := slice(t, test.engine)
			if sl.PR.Number != scenario.number || sl.PR.HeadSHA != scenario.head || !sl.PR.ChecksGreen {
				t.Fatal(sl.PR)
			}
		})
	}
}

func TestPollHeldCaptureReportsPermissionErrorOnce(t *testing.T) {
	test := newCommandPoll(t, false)
	test.snap.HeadChecks = github.ChecksSuccess
	test.reviews.activity.Viewer = ""
	test.heldPoll("viewer unknown", 0, "pr-opened", "checks")
	test.reviews.activity.Viewer, test.reviews.activity.Visibility = "example[bot]", "PUBLIC"
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "sam", "Address A")}
	test.reviews.permissionErr = errors.New("cannot read permissions")
	test.heldPoll("command capture failed", 1)
	test.reviews.permissionErr = nil
	test.admit("review-command", "ready-for-review", "review-rework")
	test.brief(test.claim(), "A")
}

func TestPollHeldStartRecoversResolvedCommands(t *testing.T) {
	for _, draft := range []bool{false, true} {
		name := "new green checks"
		if draft {
			name = "green draft becomes ready"
		}
		t.Run(name, func(t *testing.T) {
			test := newCommandPoll(t, false)
			test.snap.HeadChecks, test.snap.Draft = github.ChecksSuccess, draft
			var prefix []string
			if draft {
				result := test.poll("pr-opened", "checks")
				sl := slice(t, test.engine)
				if result.Recorded[1].Request.Ready || sl.CommandTracking != nil || !sl.PR.ReadySince.IsZero() || !sl.PR.ChecksGreen {
					t.Fatal(result, sl.PR, sl.CommandTracking)
				}
				test.reviews.activity.Threads = []github.Thread{{Resolved: true, Comments: []github.Comment{test.comment("draft", "sam", "Do not record")}}}
				test.clock = test.clock.Add(time.Minute)
				test.snap.Draft = false
			} else {
				prefix = []string{"pr-opened", "checks"}
			}
			test.fail = func(req *http.Request) bool {
				if req.URL.Path != "/v1/github/review-commands-tracked" {
					return false
				}
				test.fail = nil
				return true
			}
			floor := test.clock
			test.heldPoll("could not start command tracking", 1, prefix...)
			if sl := slice(t, test.engine); sl.CommandTracking != nil || !sl.PR.ReadySince.Equal(floor) {
				t.Fatal(sl.PR, sl.CommandTracking)
			}
			at := test.comment("at-floor", "pat", "Do not record")
			at.CreatedAt = floor
			after := test.comment("A", "sam", "Address A")
			after.CreatedAt = floor.Add(time.Nanosecond)
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T1", Resolved: true, Comments: []github.Comment{at, after}})
			before := test.engine.LastSeq()
			test.admit("review-command", "ready-for-review", "review-rework")
			assertHeldStart(t, test, before, floor)
			test.brief(test.claim(), "A")
			test.poll()
		})
	}
}

func assertHeldStart(t *testing.T, test *commandPoll, before int64, floor time.Time) {
	t.Helper()
	var started bool
	for _, event := range test.engine.EventsAfter(before, 0) {
		switch event.Type {
		case flow.EvReviewCommandsTracked:
			var tracking flow.CommandTracking
			if err := json.Unmarshal(event.Data, &tracking); err != nil || started || !tracking.Held || !tracking.Since.Equal(floor) {
				t.Fatal(event, tracking, err)
			}
			started = true
		case flow.EvPRReadyForReview:
			if !started {
				t.Fatal("review entry preceded the held start")
			}
			return
		}
	}
	t.Fatal("review entry not recorded")
}

func TestPollCapturesResolvedCommandsThroughReviewHold(t *testing.T) {
	for _, origin := range []string{"first admission", "after withdrawal", "rework cycle", "interrupted by new head"} {
		t.Run(origin, func(t *testing.T) {
			test := newCommandPoll(t, origin == "after withdrawal" || origin == "rework cycle")
			prefix := []string{"pr-opened", "checks"}
			switch origin {
			case "after withdrawal":
				result, err := test.engine.PRApproved(t.Context(), "github", "", "I1.1", test.snap.HeadSHA, "rev")
				must(t, result, err)
				test.reviews.activity.Threads = []github.Thread{{ID: "approved", Resolved: true, Comments: []github.Comment{test.comment("approved", "sam", "Do not record")}}}
				test.poll()
				test.clock = test.clock.Add(time.Minute)
				test.snap.HeadSHA = "head-b"
			case "rework cycle":
				test.conflict()
				test.submit(test.claim())
				test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
			}
			before := test.engine.LastSeq()
			gen := slice(t, test.engine).CommandTrackGen
			test.snap.HeadChecks = github.ChecksSuccess
			test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T1", Comments: []github.Comment{test.feedback()}})
			test.heldPoll("a trusted review thread is unanswered", 0, prefix...)
			sl := slice(t, test.engine)
			floor := sl.PR.ReadySince
			if origin == "rework cycle" {
				if !sl.ReworkCycle || sl.CommandTracking.Held || sl.CommandTrackGen != gen {
					t.Fatal(sl)
				}
			} else if !sl.CommandTracking.Held || sl.CommandTrackGen != gen+1 || !floor.Equal(sl.CommandTracking.Since) {
				t.Fatal(sl.PR, sl.CommandTracking, sl.CommandTrackGen)
			}
			if origin == "interrupted by new head" {
				test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksPending
				test.poll("pr-opened")
				if current := slice(t, test.engine); !current.CommandTracking.Held || !current.CommandTracking.Since.Equal(floor) {
					t.Fatal(current.CommandTracking)
				}
				test.reviews.activity.Threads = append([]github.Thread{{ID: "interrupted", Comments: []github.Comment{test.comment("interrupted", "pat", "Address interruption")}}}, test.reviews.activity.Threads...)
				test.poll("review-command")
				test.reviews.activity.Threads[0].Resolved = true
			}
			command := test.comment("A", "sam", "Address A")
			thread := &test.reviews.activity.Threads[len(test.reviews.activity.Threads)-1]
			thread.Resolved = true
			thread.Comments = append(thread.Comments, command)
			if origin == "interrupted by new head" {
				test.poll()
				test.clock = test.clock.Add(time.Minute)
				test.snap.HeadChecks = github.ChecksSuccess
				test.admit("checks", "review-command", "ready-for-review", "review-rework")
			} else {
				test.admit("review-command", "ready-for-review", "review-rework")
			}
			if origin != "rework cycle" {
				assertHeldStart(t, test, before, floor)
			}
			ids := []string{"A"}
			if origin == "interrupted by new head" {
				ids = []string{"interrupted", "A"}
			}
			test.brief(test.claim(), ids...)
			test.poll()
		})
	}
}

func TestPollDoesNotScanResolvedCommandsOutsideHold(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reviews.activity.Threads = []github.Thread{{ID: "T1", Resolved: true,
		Comments: []github.Comment{test.comment("A", "sam", "Do not record")}}}
	test.poll()
	test.conflict()
	test.poll()
	if sl := slice(t, test.engine); len(sl.ReviewCommands) != 0 {
		t.Fatal(sl.ReviewCommands)
	}
	test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T2", Comments: []github.Comment{test.feedback()}})
	test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
	test.poll("rework-fixed")
}
