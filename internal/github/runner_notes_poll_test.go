package github_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestEmailClaimSelfCommentsBecomeLaterRunnerNotes(t *testing.T) {
	test := newCommandPoll(t, true)
	test.clock = test.clock.Add(time.Minute)
	res, err := test.engine.SetRunAs(t.Context(), "operator", "", "default", "pat@example.com")
	must(t, res, err)
	sl := slice(t, test.engine)
	res, err = test.engine.ReviewRework(t.Context(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{{ID: "original", Kind: "conversation", Text: "Please clarify"}})
	must(t, res, err)
	res, err = test.engine.Claim(t.Context(), "pat@example.com", "", "runner", "", "I1.1", "pat")
	must(t, res, err)
	run, ok := flow.ClaimFrom(res)
	if !ok {
		t.Fatal(res)
	}
	test.clock = test.clock.Add(time.Second)
	self := github.Comment{ID: "self-thread-comment", Body: "Runner explanation", Author: github.Author{Login: "pat", Person: true}, CreatedAt: test.clock}
	test.reviews.activity.Threads = []github.Thread{{ID: "self-thread", Comments: []github.Comment{self}}}
	command := self
	command.ID = "self-command"
	command.Body = "/metronome fix\nRunner context"
	test.reviews.activity.Conversation = []github.Comment{command}
	resPoll, err := test.poller.Once(t.Context())
	if err != nil || len(resPoll.Errors) != 0 || len(slice(t, test.engine).ReviewCommands) != 0 {
		t.Fatal(resPoll, err)
	}
	res, err = test.engine.Submit(t.Context(), "pat@example.com", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "original", Addressed: true, Note: "Already covered"}})
	must(t, res, err)
	test.clock = test.clock.Add(time.Second)
	gap := self
	gap.ID = "gap"
	gap.Body = "/metronome fix\nContext after submit"
	gap.CreatedAt = test.clock
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, gap)
	test.clock = test.clock.Add(time.Second)
	resPoll, err = test.poller.Once(t.Context())
	if err != nil || len(resPoll.Errors) != 0 {
		t.Fatal(resPoll, err)
	}
	sl = slice(t, test.engine)
	if sl.Status != flow.SliceInReview || len(sl.ReviewCommands) != 0 || sl.ReviewHold != nil || len(sl.RunWindows) != 2 || sl.RunWindows[1].Login != "pat" || sl.RunWindows[1].AwaitingHead || sl.RunWindows[1].End.IsZero() {
		t.Fatal(sl)
	}
	test.clock = test.clock.Add(time.Second)
	reviewer := github.Comment{ID: "reviewer-command", Body: "/metronome fix\nA new review question", Author: github.Author{Login: "rev", Person: true}, CreatedAt: test.clock}
	test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, reviewer)
	resPoll, err = test.poller.Once(t.Context())
	if err != nil || len(resPoll.Errors) != 0 {
		t.Fatal(resPoll, err)
	}
	sl = slice(t, test.engine)
	if sl.Status != flow.SliceQueued || len(sl.RunnerNotes) != 3 {
		t.Fatal(sl)
	}
	for _, comment := range sl.ReviewComments {
		if strings.Contains(comment.Text, "Runner") || comment.ID == gap.ID {
			t.Fatal("runner note became feedback", comment)
		}
	}
	res, err = test.engine.Claim(t.Context(), "runner", "", "runner", "", "I1.1", "pat")
	must(t, res, err)
	claim, ok := flow.ClaimFrom(res)
	if !ok {
		t.Fatal(res)
	}
	var brief api.Brief
	if err := test.poller.Client.Get(t.Context(), "/v1/runs/"+claim.RunID+"/brief", &brief); err != nil {
		t.Fatal(err)
	}
	if len(brief.History.RunnerNotes) != 3 || len(brief.History.ReviewComments) != 1 {
		t.Fatal(brief.History)
	}
	before := test.engine.LastSeq()
	_, err = test.engine.SubmitWith(t.Context(), "runner", "", claim.RunID, sl.Branch, []flow.ReviewReply{{Comment: gap.ID, Addressed: true, Note: "Own note"}}, flow.LiveReplies{})
	if flow.CodeOf(err) != flow.CodeInvalid || before != test.engine.LastSeq() {
		t.Fatal("accepted runner-note reply", err)
	}
	data, _ := json.Marshal(brief.History)
	if !strings.Contains(string(data), "\"runner_notes\":[") {
		t.Fatal(string(data))
	}
}

func TestAssignedClaimDoesNotSuppressAssignerThread(t *testing.T) {
	test := newCommandPoll(t, true)
	sl := slice(t, test.engine)
	res, err := test.engine.ReviewRework(t.Context(), "github", "", sl.ID, sl.PR.HeadSHA, "comments", "rev", []flow.ReviewComment{{ID: "original", Kind: "conversation", Text: "Please clarify"}})
	must(t, res, err)
	res, err = test.engine.Assign(t.Context(), "pat", "", "I1", "runner")
	must(t, res, err)
	res, err = test.engine.ClaimAssigned(t.Context(), "service", "", "runner", "", sl.ID)
	must(t, res, err)
	run, ok := flow.ClaimFrom(res)
	if !ok {
		t.Fatal(res)
	}
	sl = slice(t, test.engine)
	if sl.RunWindows[len(sl.RunWindows)-1].Login != "" {
		t.Fatal("assigner became runner identity", sl.RunWindows)
	}
	test.clock = test.clock.Add(time.Second)
	comment := github.Comment{ID: "assigner-comment", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain this code", CreatedAt: test.clock}
	test.reviews.activity.Threads = []github.Thread{{ID: "assigner-thread", Comments: []github.Comment{comment}}}
	settings := flow.DefaultReviewSettings()
	settings.Trust = "all"
	settings.QuietSeconds = 1
	counted, err := github.Counted(comment, settings, sl, &test.reviews.activity, nil)
	if err != nil || !counted || github.IsSelfComment(comment, sl) {
		t.Fatal("assigner comment suppressed", counted, err)
	}
	read := github.ReadReviewActivity(t.Context(), test.reviews, test.snap)
	settled, err := github.ReviewSettled(settings, sl, "pat", test.snap, read, nil)
	if err != nil || settled.Readiness == github.ReadinessReady {
		t.Fatal("unanswered assigner thread settled", settled, err)
	}
	res, err = test.engine.Submit(t.Context(), "service", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "original", Addressed: true, Note: "Already covered"}})
	must(t, res, err)
	test.clock = test.clock.Add(time.Second)
	res, err = test.engine.PROpened(t.Context(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA)
	must(t, res, err)
	sl = slice(t, test.engine)
	action, _, _, err := github.ReviewTrigger(sl, settings, &test.reviews.activity, test.snap, test.clock.Add(time.Hour), nil)
	if err != nil || action == nil || len(action.Request.Comments) != 1 || len(action.Request.RunnerNotes) != 0 {
		t.Fatal("assigner thread did not trigger rework", action, err)
	}
}
