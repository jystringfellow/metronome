package github_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestPollUnchangedHeadReplyOutcomes(t *testing.T) {
	for _, outcome := range []struct {
		name      string
		reply     *flow.ReviewReply
		addressed bool
		text      string
	}{
		{"answered", &flow.ReviewReply{Addressed: true, Note: "Already validated before parsing"}, true, "Already validated before parsing"},
		{"unreported", nil, false, "run pushed no new commit"},
		{"blank note", &flow.ReviewReply{Addressed: true, Note: "  "}, false, "run pushed no new commit"},
		{"blank reason", &flow.ReviewReply{Reason: " "}, false, "run pushed no new commit"},
		{"explicit reason", &flow.ReviewReply{Reason: "Needs a maintainer decision"}, false, "Needs a maintainer decision"},
	} {
		for _, kind := range []string{"thread", "conversation", "review"} {
			t.Run(outcome.name+"/"+kind, func(t *testing.T) {
				test := newCommandPoll(t, true)
				test.clock = test.clock.Add(time.Minute)
				comment := github.Comment{ID: "C1", Author: github.Author{Login: "rev", Person: true}, Body: "Please clarify", CreatedAt: test.clock}
				id := comment.ID
				switch kind {
				case "thread":
					id = "T1"
					test.reviews.activity.Threads = []github.Thread{{ID: id, Comments: []github.Comment{comment}}}
				case "conversation":
					test.reviews.activity.Conversation = []github.Comment{comment}
				case "review":
					test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: comment, CommitSHA: test.snap.HeadSHA}}
				}
				sl := slice(t, test.engine)
				res, err := test.engine.ReviewRework(t.Context(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{{Kind: kind, ID: id, Text: comment.Body}})
				must(t, res, err)
				run := test.claim()
				var replies []flow.ReviewReply
				if outcome.reply != nil {
					reply := *outcome.reply
					reply.Comment = id
					replies = []flow.ReviewReply{reply}
				}
				res, err = test.engine.Submit(t.Context(), "runner", "", run.RunID, sl.Branch, replies)
				must(t, res, err)
				test.clock = test.clock.Add(time.Minute)
				result, err := test.poller.Once(t.Context())
				if err != nil || len(result.Errors) > 0 {
					t.Fatal(result, err)
				}
				bodies := append(slices.Clone(test.reviews.threadBodies), test.reviews.conversationBodies...)
				if len(bodies) != 1 || !strings.Contains(bodies[0], outcome.text) || strings.Contains(bodies[0], "Addressed in") {
					t.Fatal(bodies)
				}
				if outcome.addressed && !strings.Contains(bodies[0], "Answered by run "+run.RunID+" (no code change):") {
					t.Fatal(bodies)
				}
				if kind == "thread" && test.reviews.activity.Threads[0].Resolved != outcome.addressed {
					t.Fatal("incorrect thread resolution")
				}
				after := slice(t, test.engine)
				if len(after.PendingReplies) != 0 || (kind != "thread" && !slices.Contains(after.ReviewHandled, id)) {
					t.Fatal(after)
				}
				if _, err := test.poller.Once(t.Context()); err != nil {
					t.Fatal(err)
				}
				if test.reviews.threadPosts+test.reviews.conversationPosts != 1 {
					t.Fatal("duplicate reply")
				}
			})
		}
	}
}
