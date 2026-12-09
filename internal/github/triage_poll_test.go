package github_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func (test *commandPoll) approveTriage() {
	test.t.Helper()
	sl := slice(test.t, test.engine)
	res, err := test.engine.PRApproved(test.t.Context(), "github", "", sl.ID, sl.PR.HeadSHA, "rev")
	must(test.t, res, err)
	test.snap.Mergeable, test.snap.MergeState = "MERGEABLE", "CLEAN"
	test.snap.Reviews = []github.Review{{ID: "approval", Author: "rev", State: github.ReviewApproved, CommitSHA: test.snap.HeadSHA, SubmittedAt: test.clock}}
}

func (test *commandPoll) triageComment(kind string) {
	test.clock = test.clock.Add(time.Minute)
	c := github.Comment{ID: "C1", Author: github.Author{Login: "rev", Person: true}, Body: "Please explain the edge case", URL: "https://example.com/comment", CreatedAt: test.clock}
	switch kind {
	case "thread":
		test.reviews.activity.Threads = []github.Thread{{ID: "T1", Comments: []github.Comment{c}}}
	case "conversation":
		test.reviews.activity.Conversation = []github.Comment{c}
	case "review":
		test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: c, State: github.ReviewCommented, CommitSHA: test.snap.HeadSHA}}
	}
}

func TestPollHeldAndApprovedTriage(t *testing.T) {
	for _, status := range []string{"held", "approved"} {
		for _, kind := range []string{"thread", "conversation", "review"} {
			if status == "held" && kind != "thread" {
				continue
			}
			t.Run(status+"/"+kind, func(t *testing.T) {
				test := newCommandPoll(t, status == "approved")
				if status == "approved" {
					test.approveTriage()
					test.triageComment(kind)
				} else {
					test.startReviewHold()
				}
				test.poll()
				test.clock = test.clock.Add(10*time.Minute - time.Nanosecond)
				test.poll()
				test.clock = test.clock.Add(time.Nanosecond)
				out := test.poll("review-rework")
				req := out.Recorded[0].Request
				if req.Trigger != "triage" || len(req.Comments) != 1 {
					t.Fatal(req)
				}
				sl := slice(t, test.engine)
				if sl.ReworkReason != flow.ResumeReviewTriage {
					t.Fatal(sl)
				}
				run := test.claim()
				brief := test.brief(run)
				if brief.ReworkReason != flow.ResumeReviewTriage || brief.ReviewCommentsNotice != api.TriageCommentsNotice || !strings.Contains(out.Recorded[0].String(), "reply or a fix") {
					t.Fatal(brief, out)
				}
			})
		}
	}
}

func TestPollTriageBlocksUpdateAndMergeReadiness(t *testing.T) {
	for _, quiet := range []int{600, 0} {
		for _, kind := range []string{"thread", "conversation"} {
			t.Run(kind+"/"+time.Duration(quiet).String(), func(t *testing.T) {
				test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
				test.approveTriage()
				test.poll("merge-ready")
				test.triageComment(kind)
				if quiet == 0 {
					test.poll()
				} else {
					test.poll("merge-ready")
				} // Close stale readiness before handling feedback.
				sl := slice(t, test.engine)
				var board api.Board
				if err := test.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				if board.Slices[0].MergeAsk != nil {
					t.Fatal("stale merge ask remains")
				}
				if quiet == 0 && (sl.TriageAsk == nil || sl.TriageAsk.Closed) {
					t.Fatal("no durable owner ask", sl)
				}
				merges := &fakeMerges{}
				test.poller.Merges = merges
				test.snap.MergeState = "BEHIND"
				out := test.poll()
				if merges.updates != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
					t.Fatal(merges, out)
				}
				if quiet == 0 && kind == "conversation" {
					res, err := test.engine.ResolveFlag(t.Context(), "pat", "", sl.TriageAsk.FlagID, "Explained in the discussion")
					must(t, res, err)
				} else {
					test.reviews.activity.Threads = nil
					test.reviews.activity.Conversation = nil
				}
				test.snap.MergeState = "CLEAN"
				test.poll("merge-ready")
				test.snap.MergeState = "BEHIND"
				test.poll("branch-update", "merge-ready")
				if merges.updates != 1 {
					t.Fatal("handled feedback still blocks update")
				}
			})
		}
	}
}

func TestPollApprovedTriageExcludesApprovalBodyAndIncompleteActivity(t *testing.T) {
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageComment("review")
	test.reviews.activity.ReviewBodies[0].State = github.ReviewApproved
	test.clock = test.clock.Add(11 * time.Minute)
	test.poll("merge-ready")
	merges := &fakeMerges{}
	test.poller.Merges = merges
	test.snap.MergeState = "BEHIND"
	test.reviews.activity.Truncated = true
	out, err := test.poller.Once(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if merges.updates != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
		t.Fatal(out)
	}
	test.reviews.activity.Truncated = false
	test.poll("branch-update")
	if merges.updates != 1 {
		t.Fatal("approval body blocked updates")
	}
}

func TestPollTriageFeedbackSurvivesHeadMove(t *testing.T) {
	for _, kind := range []string{"thread", "conversation"} {
		t.Run(kind, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.approveTriage()
			approved := slice(t, test.engine).PR.ApprovedAt
			test.triageComment(kind)
			test.clock = test.clock.Add(time.Minute)
			sl := slice(t, test.engine)
			res, err := test.engine.PROpened(t.Context(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, "H2")
			must(t, res, err)
			if got := slice(t, test.engine).PR.TriageSince; !got.Equal(approved) {
				t.Fatalf("floor=%s, approval=%s", got, approved)
			}
			test.snap.HeadSHA = "H2"
			test.reviews.activity.HeadSHA = "H2"
			test.clock = test.clock.Add(11 * time.Minute)
			out, err := test.poller.Once(t.Context())
			if err != nil || len(out.Errors) > 0 {
				t.Fatal(out, err)
			}
			if !slices.ContainsFunc(out.Recorded, func(a github.Action) bool { return a.Event == "review-rework" }) {
				t.Fatal("feedback lost behind head recording", out)
			}
		})
	}
}

func TestPollStandingTriageReplyOnlyRestoresManualApproval(t *testing.T) {
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageComment("thread")
	test.clock = test.clock.Add(10 * time.Minute)
	test.poll("review-rework")
	run := test.claim()
	test.submit(run, flow.ReviewReply{Comment: "T1", Addressed: true, Note: "The caller already validates this input"})
	out := test.poll("pr-opened", "checks", "review-replies", "ready-for-review", "merge-ready")
	if !test.reviews.activity.Threads[0].Resolved || slice(t, test.engine).Status != flow.SliceApproved {
		t.Fatal(out, slice(t, test.engine))
	}
	before := slice(t, test.engine)
	test.poll()
	if !reflect.DeepEqual(before.PR, slice(t, test.engine).PR) {
		t.Fatal("approval changed on repeat poll")
	}
}

func TestPollStandingTriageRejectsUnsuccessfulReplies(t *testing.T) {
	for _, outcome := range []string{"blank note", "explicit false", "unreported", "omitted report"} {
		t.Run(outcome, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.approveTriage()
			test.triageComment("conversation")
			test.clock = test.clock.Add(10 * time.Minute)
			test.poll("review-rework")
			run := test.claim()
			reply := flow.ReviewReply{Comment: "C1", Addressed: true}
			switch outcome {
			case "explicit false":
				reply.Addressed, reply.Reason = false, "Needs an owner decision"
			case "blank note":
				reply.Note = " "
			}
			switch outcome {
			case "omitted report":
				test.clock = test.clock.Add(time.Minute)
				res, err := test.engine.Submit(t.Context(), "runner", "", run.RunID, "metronome/I1.1")
				must(t, res, err)
			case "unreported":
				test.submit(run)
			default:
				test.submit(run, reply)
			}
			seq := test.engine.LastSeq()
			out, err := test.poller.Once(t.Context())
			if err != nil || len(out.Errors) != 0 {
				t.Fatal(out, err)
			}
			sl := slice(t, test.engine)
			if sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" || sl.PR.ApprovalWithdrawnAt.IsZero() {
				t.Fatal(sl)
			}
			events := test.engine.EventsAfter(seq, 0)
			if !slices.ContainsFunc(events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn }) || slices.ContainsFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPRApproved }) {
				t.Fatal(events)
			}
			// The old GitHub verdict must not approve the unsuccessful reply on a later poll.
			test.poll()
			if slice(t, test.engine).Status != flow.SliceInReview {
				t.Fatal("old approval restored")
			}
			test.clock = test.clock.Add(time.Minute)
			test.snap.Reviews[0].ID, test.snap.Reviews[0].SubmittedAt = "fresh-approval", test.clock
			test.poll("approved", "merge-ready")
			if slice(t, test.engine).Status != flow.SliceApproved {
				t.Fatal("fresh approval refused")
			}
		})
	}
}

func TestPollTriageOwnerAskHandlesOnlyRecordedComments(t *testing.T) {
	for _, kind := range []string{"conversation", "review"} {
		t.Run(kind, func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(0)})
			test.approveTriage()
			test.triageComment(kind)
			test.poll()
			ask := slice(t, test.engine).TriageAsk
			if ask == nil || ask.Closed || ask.HasThreads {
				t.Fatal(ask)
			}
			test.poll()
			if slice(t, test.engine).TriageAsk.FlagID != ask.FlagID {
				t.Fatal("duplicate owner ask")
			}
			res, err := test.engine.ResolveFlag(t.Context(), "pat", "", ask.FlagID, "Explained")
			must(t, res, err)
			test.poll("merge-ready")
			test.poll()
			if !slice(t, test.engine).TriageAsk.Closed {
				t.Fatal("handled feedback raised again")
			}
			test.triageComment(kind)
			if kind == "conversation" {
				test.reviews.activity.Conversation[0].ID = "C2"
			} else {
				test.reviews.activity.ReviewBodies[0].ID = "C2"
			}
			test.poll()
			if next := slice(t, test.engine).TriageAsk; next.Closed || next.FlagID == ask.FlagID || next.LatestCommentID != "C2" {
				t.Fatal(next)
			}
		})
	}
}

func TestPollTriageFeedbackDoesNotSuppressCheckReruns(t *testing.T) {
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageComment("conversation")
	test.clock = test.clock.Add(10 * time.Minute)
	test.snap.MergeState, test.snap.HeadChecks = "BEHIND", github.ChecksFailure
	merges := &fakeMerges{}
	test.poller.Merges = merges
	out, err := test.poller.Once(t.Context())
	if err != nil || len(out.Errors) != 0 || merges.reruns != 1 || merges.updates != 0 {
		t.Fatal(out, err, merges)
	}
}

func TestPollChangeRequestPrecedesApprovedCommentTriage(t *testing.T) {
	for _, quiet := range []int{0, 600} {
		t.Run(time.Duration(quiet).String(), func(t *testing.T) {
			test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
			test.approveTriage()
			test.triageComment("conversation")
			comment := test.reviews.activity.Conversation[0]
			comment.ID, comment.Body = "change-request", "Please fix the validation"
			test.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: comment, State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA}}
			test.snap.Reviews = append(test.snap.Reviews, github.Review{ID: comment.ID, Author: comment.Author.Login, State: github.ReviewChangesRequested, CommitSHA: test.snap.HeadSHA, SubmittedAt: comment.CreatedAt})
			test.clock = test.clock.Add(10 * time.Minute)
			test.poll("changes-requested")
			if sl := slice(t, test.engine); sl.Status != flow.SliceQueued || sl.ReworkReason != flow.ResumeChangesRequested || sl.TriageAsk != nil || sl.PR.ApprovedSHA != "" {
				t.Fatal(sl)
			}
		})
	}
}

func TestPollTriageNeverAdvertisesInitialReadiness(t *testing.T) {
	for _, quiet := range []int{0, 600} {
		for _, kind := range []string{"thread", "conversation"} {
			t.Run(kind+"/"+time.Duration(quiet).String(), func(t *testing.T) {
				test := newCommandPollWithReviewDefaults(t, true, flow.PartialReviewSettings{QuietSeconds: new(quiet)})
				test.approveTriage()
				test.triageComment(kind)
				test.poll()
				if openMergeAsk(test.engine) != nil {
					t.Fatal("pending feedback advertised merge readiness")
				}
				if quiet == 0 {
					return
				}
				test.clock = test.clock.Add(10 * time.Minute)
				test.poll("review-rework")
				merges := &fakeMerges{}
				test.poller.Merges = merges
				test.snap.MergeState = "BEHIND"
				for _, phase := range []string{"queued", "running", "submitted"} {
					switch phase {
					case "running":
						test.claim()
					case "submitted":
						sl := slice(t, test.engine)
						res, err := test.engine.Submit(t.Context(), "runner", "", sl.RunID, sl.Branch, []flow.ReviewReply{{Comment: map[string]string{"thread": "T1", "conversation": "C1"}[kind], Addressed: true, Note: "The caller validates this"}})
						must(t, res, err)
					}
					// Pending checks keep submitted work in pr_open after recording.
					test.snap.HeadChecks = github.ChecksPending
					out, err := test.poller.Once(t.Context())
					if err != nil || len(out.Errors) != 0 || merges.updates != 0 || openMergeAsk(test.engine) != nil {
						t.Fatal(phase, out, err, merges)
					}
				}
			})
		}
	}
}

func TestPollApprovedUpdateFailsClosedOnUnknownFeedback(t *testing.T) {
	for _, evidence := range []string{"truncated", "wrong head", "viewer unknown", "permission", "reviews incomplete"} {
		t.Run(evidence, func(t *testing.T) {
			test := newCommandPoll(t, true)
			test.approveTriage()
			test.triageComment("conversation")
			switch evidence {
			case "truncated":
				test.reviews.activity.Truncated = true
			case "wrong head":
				test.reviews.head = func() string { return "other-head" }
			case "viewer unknown":
				test.reviews.activity.Viewer = ""
			case "permission":
				test.reviews.activity.Visibility = "PUBLIC"
				test.reviews.permissionErr = errors.New("permission read unavailable")
			case "reviews incomplete":
				test.snap.ReviewsIncomplete = true
			}
			merges := &fakeMerges{}
			test.poller.Merges = merges
			test.snap.MergeState = "BEHIND"
			out, err := test.poller.Once(t.Context())
			if err != nil || merges.updates != 0 || openMergeAsk(test.engine) != nil || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
				t.Fatal(out, err, merges)
			}
		})
	}
}

func TestPollTriageQuietPeriodRestartsForNewFeedback(t *testing.T) {
	for _, phase := range []string{"held", "approved"} {
		t.Run(phase, func(t *testing.T) {
			test := newCommandPoll(t, phase == "approved")
			if phase == "approved" {
				test.approveTriage()
				test.triageComment("thread")
			} else {
				test.startReviewHold()
			}
			test.poll()
			test.clock = test.clock.Add(9 * time.Minute)
			newer := github.Comment{ID: "C2", Author: github.Author{Login: "rev", Person: true}, Body: "Please explain another case", CreatedAt: test.clock}
			test.reviews.activity.Threads[0].Comments = append(test.reviews.activity.Threads[0].Comments, newer)
			test.clock = test.clock.Add(time.Minute)
			test.poll() // The original deadline no longer triggers triage.
			test.clock = newer.CreatedAt.Add(10*time.Minute - time.Nanosecond)
			test.poll()
			test.clock = test.clock.Add(time.Nanosecond)
			test.poll("review-rework")
		})
	}
}

func TestPollApprovalReviewBodyFixCommandStillTriggers(t *testing.T) {
	test := newCommandPoll(t, true)
	test.approveTriage()
	test.triageComment("review")
	test.reviews.activity.ReviewBodies[0].State = github.ReviewApproved
	test.reviews.activity.ReviewBodies[0].Body = "/metronome fix\nExplain the edge case"
	out := test.poll("review-rework")
	if out.Recorded[0].Request.Trigger != "command" {
		t.Fatal(out)
	}
}
