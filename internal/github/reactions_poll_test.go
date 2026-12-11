package github_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func (test *commandPoll) wantReactions(want map[string]int) {
	test.t.Helper()
	got := test.reviews.reactionCalls
	if len(got) != len(want) {
		test.t.Fatalf("reactions = %v, want %v", got, want)
	}
	for id, n := range want {
		if got[id] != n {
			test.t.Fatalf("reactions = %v, want %v", got, want)
		}
	}
}

func TestPollReactsToPickedUpThreadAfterQuietPeriod(t *testing.T) {
	memory := store.NewMemory()
	test := newCommandPollWithStore(t, true, flow.PartialReviewSettings{}, memory)
	test.approveTriage()
	test.triageComment("thread")
	test.poll()
	test.clock = test.clock.Add(10*time.Minute - time.Nanosecond)
	test.poll()
	test.wantReactions(nil)
	test.clock = test.clock.Add(time.Nanosecond)
	test.poll("review-rework")
	test.wantReactions(map[string]int{"C1": 1})
	test.poll()
	seq := test.engine.LastSeq()
	test.poll()
	test.poll()
	test.wantReactions(map[string]int{"C1": 1})
	if test.engine.LastSeq() != seq {
		t.Fatal("reaction changed the log", test.engine.EventsAfter(seq, 10))
	}
	reloaded, err := flow.NewEngine(t.Context(), test.engine.Config(), memory, func() time.Time { return test.clock })
	if err != nil {
		t.Fatal(err)
	}
	if before, after := slice(t, test.engine), slice(t, reloaded); !reflect.DeepEqual(before, after) {
		t.Fatal("replay differs", before, after)
	}
}

func TestPollReactsToFixCommandInThreadAndAtTopLevel(t *testing.T) {
	test := newCommandPoll(t, true)
	test.conflict()
	test.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 7, Comments: []github.Comment{test.comment("A", "pat", "Address A")}}}
	test.poll("review-command")
	test.wantReactions(map[string]int{"A": 1})
	test.reviews.activity.Conversation = []github.Comment{test.comment("B", "pat", "Address B")}
	test.poll("review-command")
	test.poll()
	test.wantReactions(map[string]int{"A": 1, "B": 1})
}

func TestPollReactsToChangesRequestedReviewBody(t *testing.T) {
	test := newCommandPoll(t, true)
	verdict := github.Review{ID: "R1", Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}
	test.snap.Reviews = []github.Review{verdict}
	test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: verdict.ID, Author: github.Author{Login: verdict.Author, Person: true}, Body: "Please rename the helper"}, State: verdict.State, CommitSHA: verdict.CommitSHA}}
	test.poll("changes-requested")
	test.wantReactions(map[string]int{"R1": 1})
	test.poll()
	test.wantReactions(map[string]int{"R1": 1})
}

func TestPollNoReactionForIgnoredComments(t *testing.T) {
	t.Run("untrusted author", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.conflict()
		stray := test.comment("A", "stray[bot]", "Address A")
		stray.Author = github.Author{Login: "stray[bot]", Bot: true}
		test.reviews.activity.Conversation = []github.Comment{stray}
		test.poll()
		test.wantReactions(nil)
	})
	t.Run("claiming run", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.conflict()
		result, err := test.engine.Claim(t.Context(), "runner", "", "runner", "", "I1.1", "runner-login")
		must(t, result, err)
		test.reviews.activity.Conversation = []github.Comment{test.comment("A", "runner-login", "Address A")}
		test.poll()
		test.wantReactions(nil)
	})
	t.Run("covered by an approval", func(t *testing.T) {
		test := newCommandPoll(t, true)
		test.approveTriage()
		test.triageComment("review")
		test.reviews.activity.ReviewBodies[0].State = github.ReviewApproved
		test.clock = test.clock.Add(11 * time.Minute)
		test.poll("merge-ready")
		test.wantReactions(nil)
	})
}

func TestPollReactionFailureIsReportedOnceAndNotRetried(t *testing.T) {
	test := newCommandPoll(t, true)
	test.conflict()
	test.reviews.reactionErr = errors.New("Resource not accessible by integration")
	test.reviews.activity.Conversation = []github.Comment{test.comment("A", "pat", "Address A")}
	result := test.poll("review-command")
	if len(result.Errors) != 0 || !strings.Contains(strings.Join(result.Notes, "\n"), "eyes reaction") {
		t.Fatal(result)
	}
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("B", "pat", "Address B"))
	result = test.poll("review-command")
	for _, note := range result.Notes {
		if strings.Contains(note, "eyes reaction") {
			t.Fatal("failure reported twice", result.Notes)
		}
	}
	test.poll()
	test.wantReactions(map[string]int{"A": 1, "B": 1})
	test.brief(test.claim(), "A", "B")
}

func TestGHReactToCommentSendsEyesMutation(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		runErr  error
		wantErr bool
	}{
		"confirmed":   {reply: `{"data":{"addReaction":{"reaction":{"content":"EYES"}}}}`},
		"unconfirmed": {reply: `{"data":{"addReaction":null}}`, wantErr: true},
		"refused":     {runErr: errors.New("Resource not accessible by integration"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				got = args
				return []byte(tc.reply), tc.runErr
			}}
			err := gh.ReactToComment(t.Context(), "acme/app", "PRRC_1")
			if (err != nil) != tc.wantErr {
				t.Fatal(err)
			}
			joined := strings.Join(got, " ")
			if !strings.Contains(joined, "api graphql") || !strings.Contains(joined, "addReaction(input:{subjectId:$id,content:EYES})") || !slices.Contains(got, "id=PRRC_1") {
				t.Fatal(got)
			}
		})
	}
}

func (test *commandPoll) triageThreads(n int) {
	test.clock = test.clock.Add(time.Minute)
	test.reviews.activity.Threads = nil
	for i := range n {
		id := fmt.Sprintf("C%d", i)
		c := github.Comment{ID: id, Author: github.Author{Login: "rev", Person: true}, Body: "Please explain case " + id, URL: "https://example.com/" + id, CreatedAt: test.clock}
		test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: "T" + id, Comments: []github.Comment{c}})
	}
}

func hasNote(result github.PollResult, text string) bool {
	return strings.Contains(strings.Join(result.Notes, "\n"), text)
}

func TestPollHangingReactionsDoNotStallTheRound(t *testing.T) {
	github.SetReactionRoundBudget(t, 200*time.Millisecond, 20)
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.reviews.reactionHangs = true
	test.triageThreads(30)
	test.poll()
	test.clock = test.clock.Add(10 * time.Minute)
	start := time.Now()
	result := test.poll("review-rework")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("poll round took %s with hanging reactions", elapsed)
	}
	if len(test.reviews.reactionCalls) != 1 || !hasNote(result, "skipped the eyes reaction") || !hasNote(result, "could not add the eyes reaction") {
		t.Fatal(test.reviews.reactionCalls, result.Notes)
	}
	if got := len(result.Recorded[0].Request.Comments); got != 30 {
		t.Fatalf("rework carried %d comments, want 30", got)
	}
	result = test.poll()
	if len(test.reviews.reactionCalls) != 1 || hasNote(result, "eyes reaction") {
		t.Fatal(test.reviews.reactionCalls, result.Notes)
	}
}

func TestPollReactionsBeyondRoundLimitAreSkipped(t *testing.T) {
	github.SetReactionRoundBudget(t, time.Minute, 3)
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageThreads(5)
	test.poll()
	test.clock = test.clock.Add(10 * time.Minute)
	seq := test.engine.LastSeq()
	result := test.poll("review-rework")
	test.wantReactions(map[string]int{"C0": 1, "C1": 1, "C2": 1})
	if !hasNote(result, "skipped the eyes reaction") || test.engine.LastSeq() != seq+1 {
		t.Fatal(result.Notes, test.engine.EventsAfter(seq, 10))
	}
	result = test.poll()
	test.wantReactions(map[string]int{"C0": 1, "C1": 1, "C2": 1})
	if hasNote(result, "eyes reaction") {
		t.Fatal(result.Notes)
	}
}
