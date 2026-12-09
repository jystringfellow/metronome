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
	for _, kind := range []string{"thread", "fix"} {
		trusted := gatePoll(t, 0)
		trusted.approveTriage()
		trusted.earlyFeedback(kind, "sam")
		if kind == "fix" {
			trusted.poll("review-rework")
		} else {
			trusted.poll()
			if sl := slice(t, trusted.engine); sl.TriageAsk == nil || sl.MergeAsk != nil {
				t.Fatal(kind, sl)
			}
		}
		untrusted := gatePoll(t, 0)
		untrusted.approveTriage()
		untrusted.earlyFeedback(kind, "outsider")
		untrusted.poll("merge-ready")
	}
}
