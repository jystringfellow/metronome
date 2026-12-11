package github_test

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func (test *commandPoll) reopenAfterConflict(checks string) {
	test.t.Helper()
	test.conflict()
	test.clock = test.clock.Add(time.Minute)
	test.snap.Mergeable = "MERGEABLE"
	switch checks {
	case "pending":
		test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksPending
		test.poll("rework-cleared")
	case "none":
		test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksNone
		test.poll("rework-cleared")
	case "failing":
		ctx := test.t.Context()
		for _, step := range []func() (flow.Result, error){
			func() (flow.Result, error) {
				return test.engine.PROpened(ctx, "github", "failing-head", "I1.1", "acme/app", 7, "head-b")
			},
			func() (flow.Result, error) {
				return test.engine.ChecksCompleted(ctx, "github", "failing-checks", "I1.1", "head-b", false)
			},
			func() (flow.Result, error) {
				return test.engine.ClearConflictRework(ctx, "github", "failing-cleared", "I1.1", "acme/app", 7, "head-b", "head-b", "")
			},
		} {
			result, err := step()
			must(test.t, result, err)
		}
		test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksFailure
		test.poll()
	}
	sl := slice(test.t, test.engine)
	if sl.Status != flow.SlicePROpen || sl.PR.HeadSHA != "head-b" || (sl.PR.ChecksRecorded && sl.PR.ChecksGreen) || !sl.TracksReviewCommands("acme/app", 7) {
		test.t.Fatalf("setup: %+v %+v", sl, sl.PR)
	}
	if checks == "failing" != (sl.PR.ChecksRecorded && !sl.PR.ChecksGreen) {
		test.t.Fatalf("setup checks: %+v", sl.PR)
	}
}

func (test *commandPoll) postFix(kind, id, author string) {
	command := test.comment(id, author, "Rename the helper")
	if author != "pat" && author != "rev" {
		command.Author = github.Author{Login: author, Bot: true}
	}
	switch kind {
	case "thread":
		opener := github.Comment{ID: id + "-opener", Author: github.Author{Login: "rev", Person: true}, Body: "This name is unclear", CreatedAt: command.CreatedAt.Add(-time.Millisecond)}
		test.reviews.activity.Threads = append(test.reviews.activity.Threads, github.Thread{ID: id + "-thread", Path: "app.go", Line: 3, Comments: []github.Comment{opener, command}})
	case "conversation":
		test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, command)
	}
}

func TestPollPROpenFixCommandBeforeGreenChecks(t *testing.T) {
	for _, checks := range []string{"pending", "none", "failing"} {
		for _, kind := range []string{"thread", "conversation"} {
			t.Run(checks+"/"+kind, func(t *testing.T) {
				test := newCommandPoll(t, true)
				test.reopenAfterConflict(checks)
				test.postFix(kind, "fix", "pat")
				out := test.poll("review-command", "review-rework")
				if req := out.Recorded[1].Request; req.Trigger != "command" || req.CommandID != "fix" || req.By != "pat" || len(req.Comments) == 0 {
					t.Fatalf("rework request: %+v", req)
				}
				test.wantReactions(map[string]int{"fix": 1})
				sl := slice(t, test.engine)
				if sl.Status != flow.SliceQueued || !sl.Rework || sl.ReviewTrigger != "command" || sl.ReworkReason != flow.ResumeReviewCommand || sl.ReworkBy != "pat" {
					t.Fatalf("slice: %+v", sl)
				}
				test.poll()
				history := test.brief(test.claim(), "fix")
				if history.ReviewTrigger != "command" || history.ReworkBy != "pat" {
					t.Fatalf("brief: %+v", history)
				}
			})
		}
	}
}

func TestPollHeldPRFixCommandOnPendingHead(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	test.clock = test.clock.Add(time.Minute)
	test.snap.HeadSHA, test.snap.HeadChecks = "head-b", github.ChecksPending
	test.poll("pr-opened")
	if sl := slice(t, test.engine); sl.Status != flow.SlicePROpen || !sl.CommandTracking.Held || sl.PR.ChecksRecorded {
		t.Fatalf("setup: %+v", sl)
	}
	test.reviews.activity.Threads = append([]github.Thread{{ID: "interrupted", Comments: []github.Comment{test.comment("interrupted", "pat", "Address interruption")}}}, test.reviews.activity.Threads...)
	out := test.poll("review-command", "review-rework")
	if req := out.Recorded[1].Request; req.Trigger != "command" || req.CommandID != "interrupted" {
		t.Fatalf("rework request: %+v", req)
	}
	test.poll()
	test.brief(test.claim(), "interrupted")
}

func TestPollPROpenUntrustedFixCommandIgnored(t *testing.T) {
	for _, checks := range []string{"pending", "failing"} {
		t.Run(checks, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.reopenAfterConflict(checks)
			test.postFix("conversation", "fix", "outsider[bot]")
			for range 2 {
				test.clock = test.clock.Add(10 * time.Minute)
				if out := test.poll(); len(out.Notes) != 0 {
					t.Fatalf("notes: %v", out.Notes)
				}
			}
			if sl := slice(t, test.engine); sl.Status != flow.SlicePROpen || len(sl.ReviewCommands) != 0 {
				t.Fatalf("slice: %+v", sl)
			}
		})
	}
}

func TestPollPROpenFixCommandStartsOneRework(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reopenAfterConflict("pending")
	test.postFix("conversation", "fix", "pat")
	test.poll("review-command", "review-rework")
	test.poll()
	run := test.claim()
	test.brief(run, "fix")
	test.poll()
	test.submit(run)
	test.snap.HeadSHA = "head-c"
	test.poll("pr-opened", "review-replies")
	for range 2 {
		test.clock = test.clock.Add(10 * time.Minute)
		test.poll()
	}
	sl := slice(t, test.engine)
	if sl.Status != flow.SlicePROpen || sl.PR.HeadSHA != "head-c" || sl.PR.ChecksRecorded {
		t.Fatalf("slice: %+v %+v", sl, sl.PR)
	}
	replay := flow.ReviewReworkRequest{SliceID: sl.ID, Repo: "acme/app", Number: 7, HeadSHA: "head-c", Trigger: "command", By: "pat", CommandID: "fix", Comments: []flow.ReviewComment{{ID: "fix", Kind: "conversation", Text: "Rename the helper"}}}
	if _, err := test.engine.ReviewReworkFenced(t.Context(), "github", "replayed-command", replay); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatalf("carried command replay: %v", err)
	}
	test.postFix("conversation", "fix-again", "pat")
	out := test.poll("review-command", "review-rework")
	if req := out.Recorded[1].Request; req.Trigger != "command" || req.CommandID != "fix-again" {
		t.Fatalf("second command: %+v", req)
	}
}

func TestPollTriageWaitsForGreenChecks(t *testing.T) {
	t.Run("review hold", func(t *testing.T) {
		test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(600)})
		test.startReviewHold()
		test.clock = test.clock.Add(time.Minute)
		test.snap.HeadChecks = github.ChecksPending
		test.poll("pr-opened")
		test.clock = test.clock.Add(20 * time.Minute)
		test.poll()
		if sl := slice(t, test.engine); sl.Status != flow.SlicePROpen || sl.PR.ChecksRecorded {
			t.Fatalf("slice: %+v %+v", sl, sl.PR)
		}
	})
	t.Run("after rework", func(t *testing.T) {
		test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(600)})
		test.reopenAfterConflict("pending")
		test.clock = test.clock.Add(time.Second)
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Path: "app.go", Line: 3, Comments: []github.Comment{{ID: "C1", Author: github.Author{Login: "rev", Person: true}, Body: "Please explain this branch", CreatedAt: test.clock}}}}
		test.poll()
		test.clock = test.clock.Add(20 * time.Minute)
		test.poll()
		if sl := slice(t, test.engine); sl.Status != flow.SlicePROpen {
			t.Fatalf("slice: %+v", sl)
		}
	})
}

func TestReviewReworkOnPROpenNeedsRecordedCommand(t *testing.T) {
	test := newCommandPoll(t, true)
	test.reopenAfterConflict("pending")
	sl := slice(t, test.engine)
	request := flow.ReviewReworkRequest{SliceID: sl.ID, Repo: "acme/app", Number: 7, HeadSHA: "head-b", By: "pat", Comments: []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Rename the helper"}}}
	for name, change := range map[string]func(*flow.ReviewReworkRequest){
		"unrecorded command": func(r *flow.ReviewReworkRequest) { r.Trigger, r.CommandID = "command", "C1" },
		"no command id":      func(r *flow.ReviewReworkRequest) { r.Trigger = "command" },
		"triage":             func(r *flow.ReviewReworkRequest) { r.Trigger = "triage" },
		"comments":           func(r *flow.ReviewReworkRequest) { r.Trigger = "comments" },
	} {
		attempt := request
		change(&attempt)
		if _, err := test.engine.ReviewReworkFenced(t.Context(), "github", "", attempt); flow.CodeOf(err) != flow.CodeConflict {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if current := slice(t, test.engine); current.Status != flow.SlicePROpen || current.Version != sl.Version {
		t.Fatalf("slice changed: %+v", current)
	}
}
