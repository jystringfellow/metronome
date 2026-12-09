package github_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestPollTriageCountsThreadsBeforeApprovalAndAfterRework(t *testing.T) {
	for _, phase := range []string{"approving review", "post-rework hold"} {
		for _, quiet := range []int{0, 600} {
			t.Run(phase+"/"+time.Duration(quiet).String(), func(t *testing.T) {
				test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
				test.triageComment("thread")
				if phase == "approving review" {
					test.approveTriage()
					c := test.reviews.activity.Threads[0].Comments[0]
					test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "approval", Author: c.Author, CreatedAt: c.CreatedAt, Body: "Looks good"}, State: github.ReviewApproved, CommitSHA: test.snap.HeadSHA}}
					if c.CreatedAt.After(slice(t, test.engine).PR.ApprovedAt) {
						t.Fatal("thread must predate approval recording")
					}
					test.snap.MergeState = "BEHIND"
					merges := &fakeMerges{}
					test.poller.Merges = merges
					out := test.poll()
					if merges.updates != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
						t.Fatal(out, merges)
					}
				} else {
					test.conflict()
					test.clock = test.clock.Add(time.Minute)
					test.snap.HeadSHA, test.snap.Mergeable = "head-b", "MERGEABLE"
					test.poll("rework-cleared", "checks")
					sl := slice(t, test.engine)
					if sl.ReworkAt.IsZero() || sl.Status != flow.SlicePROpen || sl.ReviewHold == nil || sl.ReviewHold.Kind != flow.ReviewHoldThreads {
						t.Fatal(sl)
					}
				}
				sl := slice(t, test.engine)
				if quiet == 0 {
					if sl.TriageAsk == nil || sl.TriageAsk.Closed || !sl.TriageAsk.HasThreads {
						t.Fatal(sl)
					}
					test.poll()
					if slice(t, test.engine).TriageAsk.FlagID != sl.TriageAsk.FlagID {
						t.Fatal("duplicate ask")
					}
				} else {
					test.clock = test.clock.Add(10 * time.Minute)
					out := test.poll("review-rework")
					if out.Recorded[0].Request.Trigger != "triage" || len(out.Recorded[0].Request.Comments) != 1 || out.Recorded[0].Request.Comments[0].ID != "T1" {
						t.Fatal(out)
					}
					brief := test.brief(test.claim())
					if !strings.Contains(brief.ReviewCommentsNotice, api.ReviewCommentsNotice) {
						t.Fatal("triage dropped shared guidance", brief)
					}
				}
			})
		}
	}
}

func TestPollApprovedInlineFixCommand(t *testing.T) {
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageComment("thread")
	command := test.comment("inline-fix", "rev", "Please fix the validation")
	test.reviews.activity.Threads[0].Comments = append(test.reviews.activity.Threads[0].Comments, command)
	out := test.poll("review-rework")
	if req := out.Recorded[0].Request; req.Trigger != "command" || req.By != "rev" || req.Comments[0].ID != "T1" {
		t.Fatal(req)
	}
	if slice(t, test.engine).ReworkReason != flow.ResumeReviewCommand {
		t.Fatal(slice(t, test.engine))
	}
}

func TestPollHeldChangeRequestDoesNotPostIneligibleVerdict(t *testing.T) {
	test := newCommandPoll(t, false)
	test.startReviewHold()
	test.clock = test.clock.Add(time.Minute)
	c := github.Comment{ID: "change-request", Author: github.Author{Login: "rev", Person: true}, Body: "Please fix", CreatedAt: test.clock}
	test.snap.Reviews = []github.Review{{ID: c.ID, Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}}
	test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: c, State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA}}
	test.clock = test.clock.Add(10 * time.Minute)
	out := test.poll("review-rework")
	if out.Recorded[0].Request.Trigger != "triage" {
		t.Fatal(out)
	}
}

func TestPollStandingTriageAdmitsNewChangeRequestsAndCommands(t *testing.T) {
	for _, feedback := range []string{"change request", "command", "change request with thread", "command with thread"} {
		t.Run(feedback, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.approveTriage()
			test.triageComment("conversation")
			test.clock = test.clock.Add(10 * time.Minute)
			test.poll("review-rework")
			run := test.claim()
			test.submit(run, flow.ReviewReply{Comment: "C1", Addressed: true, Note: "The caller validates this"})
			if strings.HasPrefix(feedback, "command") {
				test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, test.comment("new-command", "rev", "Fix the new edge case"))
			} else {
				test.clock = test.clock.Add(time.Second)
				c := github.Comment{ID: "new-change-request", Author: github.Author{Login: "rev", Person: true}, Body: "Fix the new edge case", CreatedAt: test.clock}
				test.snap.Reviews = append(test.snap.Reviews, github.Review{ID: c.ID, Author: "rev", State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock})
				test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: c, State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA}}
			}
			if strings.HasSuffix(feedback, "with thread") {
				test.triageComment("thread")
			}
			before := test.engine.LastSeq()
			out, err := test.poller.Once(t.Context())
			if err != nil || len(out.Errors) != 0 {
				t.Fatal(out, err)
			}
			sl := slice(t, test.engine)
			reason := flow.ResumeChangesRequested
			if strings.HasPrefix(feedback, "command") {
				reason = flow.ResumeReviewCommand
			}
			if sl.Status != flow.SliceQueued || sl.ReworkReason != reason || sl.PR.ApprovedSHA != "" {
				t.Fatal(sl, out)
			}
			events := test.engine.EventsAfter(before, 0)
			withdrawn := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn })
			admitted := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPRReadyForReview })
			if withdrawn < 0 || admitted <= withdrawn || slices.ContainsFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPRApproved }) {
				t.Fatal(events)
			}
		})
	}
}

func TestPollStandingRestoreRetainsFeedbackPostedDuringRun(t *testing.T) {
	for _, kind := range []string{"conversation", "review"} {
		t.Run(kind, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.approveTriage()
			test.triageComment("conversation")
			test.clock = test.clock.Add(10 * time.Minute)
			test.poll("review-rework")
			floor := slice(t, test.engine).ReworkAt
			run := test.claim()
			test.clock = test.clock.Add(time.Minute)
			c := github.Comment{ID: "during-run", Author: github.Author{Login: "rev", Person: true}, Body: "Please explain this other case", CreatedAt: test.clock}
			if kind == "conversation" {
				test.reviews.activity.Conversation = append(test.reviews.activity.Conversation, c)
			} else {
				test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: c, State: github.ReviewCommented, CommitSHA: test.snap.HeadSHA}}
			}
			test.submit(run, flow.ReviewReply{Comment: "C1", Addressed: true, Note: "The caller validates this"})
			merges := &fakeMerges{}
			test.poller.Merges = merges
			test.snap.MergeState = "BEHIND"
			out := test.poll("pr-opened", "checks", "review-replies", "ready-for-review")
			sl := slice(t, test.engine)
			if sl.Status != flow.SliceApproved || !sl.PR.TriageSince.Equal(floor) || merges.updates != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
				t.Fatal(sl, out, merges)
			}
			test.snap.MergeState = "CLEAN"
			test.poll()
			if openMergeAsk(test.engine) != nil {
				t.Fatal("new feedback advertised merge readiness")
			}
			test.clock = test.clock.Add(10 * time.Minute)
			out = test.poll("review-rework")
			if !slices.ContainsFunc(out.Recorded[0].Request.Comments, func(c flow.ReviewComment) bool { return c.ID == "during-run" }) {
				t.Fatal(out)
			}
		})
	}
}

func TestPollTriageAskRequiresTrackedPRConfirmation(t *testing.T) {
	for _, scenario := range []string{"unconfirmed missing", "unrelated closed", "unrelated draft", "lookup failed", "confirmed open", "wrong identity", "confirmed missing", "confirmed closed", "confirmed draft"} {
		t.Run(scenario, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(0)})
			test.approveTriage()
			test.triageComment("conversation")
			test.poll()
			original := slice(t, test.engine).TriageAsk
			test.poller.Source = fakeGitHub{}
			closeAsk := strings.HasPrefix(scenario, "confirmed") && scenario != "confirmed open"
			if strings.HasPrefix(scenario, "unrelated") {
				snap := *test.snap
				snap.Number, snap.State = 8, github.PRClosed
				if scenario == "unrelated draft" {
					snap.State, snap.Draft = github.PROpen, true
				}
				test.poller.Source = fakeGitHub{"acme/app metronome/I1.1": &snap}
			} else if scenario != "unconfirmed missing" {
				lookup := &reviewHoldLookup{t: t}
				test.poller.Adopt = lookup
				switch scenario {
				case "lookup failed":
					lookup.err = errors.New("lookup unavailable")
				case "confirmed open", "confirmed closed", "confirmed draft", "wrong identity":
					snap := *test.snap
					if scenario == "confirmed closed" {
						snap.State = github.PRClosed
					}
					if scenario == "confirmed draft" {
						snap.Draft = true
					}
					if scenario == "wrong identity" {
						snap.Number, snap.State = 8, github.PRClosed
					}
					lookup.pr = &github.PullRequest{Snapshot: snap}
				}
			}
			out, err := test.poller.Once(t.Context())
			wantErrors := 0
			if scenario == "lookup failed" {
				wantErrors = 1
			}
			if err != nil || len(out.Errors) != wantErrors {
				t.Fatal(out, err)
			}
			ask := slice(t, test.engine).TriageAsk
			if ask.FlagID != original.FlagID || ask.Closed != closeAsk {
				t.Fatal(ask, out)
			}
		})
	}
}

func TestPollHeldTriageCompletesSnapshotReviews(t *testing.T) {
	for _, quiet := range []int{0, 600} {
		t.Run(time.Duration(quiet).String(), func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
			test.snap.ReviewsIncomplete = true
			test.startReviewHold()
			if quiet == 0 {
				if ask := slice(t, test.engine).TriageAsk; ask == nil || ask.Closed {
					t.Fatal(ask)
				}
			} else {
				test.clock = test.clock.Add(10 * time.Minute)
				out := test.poll("review-rework")
				if out.Recorded[0].Request.Trigger != "triage" {
					t.Fatal(out)
				}
			}
		})
	}
}

func TestPollRemainingThreadsAfterCommandUseTriagePolicy(t *testing.T) {
	for _, quiet := range []int{0, 600} {
		for _, newer := range []bool{false, true} {
			t.Run(fmt.Sprintf("quiet=%d/newer=%t", quiet, newer), func(t *testing.T) {
				test := newCommandPollWithReviewDefaults(t, false, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
				test.startReviewHold()
				command := test.comment("top", "sam", "")
				test.reviews.activity.Conversation = []github.Comment{command}
				late := test.unansweredThread()
				late.ID, late.Path = "T2", "later.go"
				late.Comments[0].CreatedAt = command.CreatedAt
				if newer {
					test.clock = test.clock.Add(time.Second)
					late.Comments[0].CreatedAt = test.clock
				}
				test.reviews.activity.Threads = append(test.reviews.activity.Threads, late)
				test.poll("review-command")
				sl := slice(t, test.engine)
				if sl.Status != flow.SlicePROpen || sl.ReviewHold == nil || len(sl.ReviewHold.Threads) != 1 || sl.ReviewHold.Threads[0].ID != "T2" ||
					sl.ReviewHold.Reason != flow.ReviewThreadsAfterCommandReason(sl.ReviewHold.Threads) {
					t.Fatal("command bypassed the remaining-thread hold", sl)
				}
				if quiet == 0 {
					ask := sl.TriageAsk
					if ask == nil || ask.Closed || !ask.HasThreads || !slices.Contains(ask.CommentIDs, "T2") {
						t.Fatal("remaining thread needs an owner ask", ask)
					}
					test.poll()
					if again := slice(t, test.engine).TriageAsk; again.Closed || again.FlagID != ask.FlagID {
						t.Fatal("owner ask was not durable", again)
					}
					test.reviews.activity.Threads[1].Resolved = true
					test.poll("ready-for-review", "review-rework")
					sl = slice(t, test.engine)
					if sl.ReworkReason != flow.ResumeReviewCommand || !sl.TriageAsk.Closed {
						t.Fatal("settled command did not supersede the owner ask", sl)
					}
					return
				}
				test.clock = test.clock.Add(10*time.Minute - time.Nanosecond)
				test.poll()
				test.clock = test.clock.Add(time.Nanosecond)
				out := test.poll("review-rework")
				if req := out.Recorded[0].Request; req.Trigger != "triage" || !slices.ContainsFunc(req.Comments, func(c flow.ReviewComment) bool { return c.ID == "T2" }) {
					t.Fatal("remaining thread did not receive quiet-period triage", req)
				}
				if sl := slice(t, test.engine); sl.ReworkReason != flow.ResumeReviewTriage {
					t.Fatal(sl)
				}
			})
		}
	}
}
