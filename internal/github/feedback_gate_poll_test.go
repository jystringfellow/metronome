package github_test

import (
	"slices"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func gatePoll(t *testing.T, quiet int) *commandPoll {
	t.Helper()
	review := flow.PartialReviewSettings{Trust: new("logins"), Logins: new([]string{"sam"}), QuietSeconds: new(quiet)}
	return newCommandPollWithReviewDefaults(t, true, review)
}

// earlyFeedback posts feedback written well before the slice's submit, claim and head recording.
func (test *commandPoll) earlyFeedback(kind, author string) {
	early := test.clock.Add(-48 * time.Hour)
	c := github.Comment{ID: "E1", Author: github.Author{Login: author, Person: true}, Body: "Please handle the nil case", URL: "https://example.com/E1", CreatedAt: early}
	switch kind {
	case "thread":
		test.reviews.activity.Threads = []github.Thread{{ID: "TE", Comments: []github.Comment{c}}}
	case "fix":
		c.Body = "/metronome fix\nPlease handle the nil case"
		test.reviews.activity.Conversation = []github.Comment{c}
	case "plain":
		test.reviews.activity.Conversation = []github.Comment{c}
	}
}

func TestPollEarlyTrustedFeedbackReworksApprovedSlice(t *testing.T) {
	for _, kind := range []string{"thread", "fix"} {
		t.Run(kind, func(t *testing.T) {
			test := gatePoll(t, 600)
			test.approveTriage()
			test.earlyFeedback(kind, "sam")
			out := test.poll("review-rework")
			req := out.Recorded[0].Request
			if (kind == "fix") != (req.Trigger == "command") || len(req.Comments) != 1 {
				t.Fatal(req)
			}
			sl := slice(t, test.engine)
			if kind == "fix" && !slices.Equal(sl.CarriedCommands, []string{"E1"}) {
				t.Fatalf("fix command not recorded as carried: %+v", sl.CarriedCommands)
			}
			if sl.Status != flow.SliceQueued {
				t.Fatal(sl.Status)
			}
		})
	}
}

func TestPollEarlyFixCommandCountsOnce(t *testing.T) {
	test := gatePoll(t, 600)
	test.earlyFeedback("fix", "sam")
	test.poll("review-rework")
	sl := slice(t, test.engine)
	if !slices.Equal(sl.CarriedCommands, []string{"E1"}) {
		t.Fatal(sl.CarriedCommands)
	}
	claim := test.claim()
	test.submit(claim)
	test.clock = test.clock.Add(time.Hour)
	test.snap.HeadSHA = "head-b"
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review")
	for range 2 {
		test.clock = test.clock.Add(time.Hour)
		test.poll()
	}
}

func TestPollMergeGateNeverHoldsSilently(t *testing.T) {
	for _, kind := range []string{"thread", "fix"} {
		for _, quiet := range []int{600, 0} {
			t.Run(kind+"/"+time.Duration(quiet).String(), func(t *testing.T) {
				test := gatePoll(t, quiet)
				test.approveTriage()
				test.poll("merge-ready")
				test.earlyFeedback(kind, "sam")
				switch {
				case kind == "fix":
					test.poll("review-rework")
				case quiet == 0:
					test.poll()
					sl := slice(t, test.engine)
					if sl.TriageAsk == nil || sl.TriageAsk.Closed || sl.MergeAsk != nil {
						t.Fatalf("triage off: owner not asked and merge not withdrawn: %+v", sl)
					}
				default:
					test.poll("review-rework")
				}
				if sl := slice(t, test.engine); sl.MergeAsk != nil || sl.Status == flow.SliceMerged {
					t.Fatalf("merge offered or done with unhandled trusted feedback: %+v", sl)
				}
				if sl := slice(t, test.engine); sl.Status == flow.SliceApproved && sl.TriageAsk == nil {
					t.Fatalf("held with no loop acting on it: %+v", sl)
				}
			})
		}
	}
}

func TestPollQuietPeriodThenApprovalIsTriaged(t *testing.T) {
	for _, quiet := range []int{600, 0} {
		t.Run(time.Duration(quiet).String(), func(t *testing.T) {
			test := gatePoll(t, quiet)
			test.clock = test.clock.Add(time.Minute)
			c := github.Comment{ID: "C1", Author: github.Author{Login: "sam", Person: true}, Body: "Explain this", CreatedAt: test.clock}
			test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{c}}}
			test.clock = test.clock.Add(time.Second)
			test.approveTriage()
			if quiet == 0 {
				test.poll()
				if sl := slice(t, test.engine); sl.TriageAsk == nil || sl.MergeAsk != nil {
					t.Fatal(sl)
				}
				return
			}
			test.poll()
			if sl := slice(t, test.engine); sl.MergeAsk != nil || sl.Status != flow.SliceApproved {
				t.Fatal(sl)
			}
			test.clock = test.clock.Add(11 * time.Minute)
			test.poll("review-rework")
		})
	}
}

func TestPollUntrustedAndPlainEarlyFeedbackTriggersNothing(t *testing.T) {
	for _, tc := range []struct{ kind, author string }{
		{"thread", "outsider"}, {"fix", "outsider"}, {"plain", "sam"},
	} {
		t.Run(tc.kind+"/"+tc.author, func(t *testing.T) {
			test := gatePoll(t, 0)
			test.approveTriage()
			test.earlyFeedback(tc.kind, tc.author)
			test.poll("merge-ready")
			if sl := slice(t, test.engine); sl.TriageAsk != nil || sl.Status != flow.SliceApproved {
				t.Fatal(sl)
			}
		})
	}
}

// Threads, fix commands and the merge gate share Counted, so a trusted author blocks all of them
// and an untrusted one blocks none.
func TestPollOneTrustRuleForThreadsCommandsAndGate(t *testing.T) {
	settings := anyTimeSettings()
	for _, kind := range []string{"thread", "fix"} {
		for _, author := range []string{"sam", "outsider"} {
			t.Run(kind+"/"+author, func(t *testing.T) {
				trusted := author == "sam"
				test := gatePoll(t, 0)
				test.approveTriage()
				test.earlyFeedback(kind, author)

				// The one rule, asked directly of the comment each path reads.
				var comment github.Comment
				if kind == "thread" {
					comment = test.reviews.activity.Threads[0].Comments[0]
				} else {
					comment = test.reviews.activity.Conversation[0]
				}
				counted, err := github.Counted(comment, settings, slice(t, test.engine), &test.reviews.activity, func(string) (bool, error) { return false, nil })
				if err != nil || counted != trusted {
					t.Fatalf("Counted(%s) = %v, %v; want %v", author, counted, err, trusted)
				}

				if trusted {
					// Thread and command paths and the merge gate all see the feedback.
					if kind == "fix" {
						test.poll("review-rework")
						return
					}
					test.poll()
					if sl := slice(t, test.engine); sl.TriageAsk == nil || sl.MergeAsk != nil {
						t.Fatal(kind, sl)
					}
					return
				}
				// None of them see it: no rework or review command, no triage ask, and the merge gate
				// ends where it does with no feedback at all.
				test.poll("merge-ready")
				sl := slice(t, test.engine)
				base := gatePoll(t, 0)
				base.approveTriage()
				base.poll("merge-ready")
				want := slice(t, base.engine)
				if sl.Status != flow.SliceApproved || sl.TriageAsk != nil || (sl.MergeAsk == nil) != (want.MergeAsk == nil) || sl.Status != want.Status ||
					len(sl.ReviewCommands) != 0 || len(sl.CarriedCommands) != 0 || sl.Rework {
					t.Fatalf("untrusted %s was counted by a path: %+v\nbaseline without feedback: %+v", kind, sl, want)
				}
			})
		}
	}
}

// The claiming run's own comments follow the self-comment window, so they trigger nothing: no
// review command, rework or triage ask, and the merge is not held back.
func TestPollRunsOwnCommentsInSelfWindowTriggerNothing(t *testing.T) {
	review := flow.PartialReviewSettings{Trust: new("logins"), Logins: new([]string{"pat", "sam"}), QuietSeconds: new(0)}
	test := newCommandPollWithReviewDefaults(t, true, review)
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
	sl = slice(t, test.engine)

	// Both comments are by the run's own login, are otherwise trusted, and are written while its window is open.
	test.clock = test.clock.Add(time.Second)
	own := github.Comment{ID: "own-thread-comment", Author: github.Author{Login: "pat", Person: true}, Body: "Runner explanation", URL: "https://example.com/own", CreatedAt: test.clock}
	command := own
	command.ID, command.Body = "own-command", "/metronome fix\nRunner context"
	test.reviews.activity.Threads = []github.Thread{{ID: "own-thread", Comments: []github.Comment{own}}}
	test.reviews.activity.Conversation = []github.Comment{command}
	for _, c := range []github.Comment{own, command} {
		if !github.IsSelfComment(c, sl) {
			t.Fatalf("%s is not inside the run's self-comment window: %+v", c.ID, sl.RunWindows)
		}
		if counted, err := github.Counted(c, anyTimeSettings(), sl, &test.reviews.activity, func(string) (bool, error) { return false, nil }); err != nil || counted {
			t.Fatalf("own comment %s counted: %v, %v", c.ID, counted, err)
		}
	}
	test.poll()
	if got := slice(t, test.engine); len(got.ReviewCommands) != 0 || got.ReviewHold != nil || got.TriageAsk != nil || len(got.CarriedCommands) != 0 {
		t.Fatalf("run's own comments were counted while it ran: %+v", got)
	}

	res, err = test.engine.Submit(t.Context(), "pat@example.com", "", run.RunID, sl.Branch, []flow.ReviewReply{{Comment: "original", Addressed: true, Note: "Already covered"}})
	must(t, res, err)
	test.clock = test.clock.Add(time.Second)
	test.poll("pr-opened", "checks", "review-replies", "ready-for-review")
	test.poll()
	if got := slice(t, test.engine); got.Status != flow.SliceInReview || len(got.ReviewCommands) != 0 || got.ReviewHold != nil || got.TriageAsk != nil {
		t.Fatalf("run's own comments triggered after submit: %+v", got)
	}

	// The merge gate agrees: with approval in, the slice reaches merge-ready and nothing is held for the run's comments.
	test.approveTriage()
	test.poll("merge-ready")
	if got := slice(t, test.engine); got.Status != flow.SliceApproved || got.TriageAsk != nil || got.Rework {
		t.Fatalf("run's own comments blocked the merge: %+v", got)
	}
}
