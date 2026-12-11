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

func TestPollStandingTriageRespectsReviewDecision(t *testing.T) {
	for _, decision := range []string{"", "APPROVED", "REVIEW_REQUIRED", "CHANGES_REQUESTED", "unknown", "disagreement"} {
		t.Run(decision, func(t *testing.T) {
			test := newCommandPoll(t, true)
			r, err := test.engine.SetReleaseSettings(t.Context(), "operator", "", "default", flow.PartialReleaseSettings{ClaimTiers: new("all")})
			must(t, r, err)
			test.approveTriage()
			test.triageComment("conversation")
			test.clock = test.clock.Add(10 * time.Minute)
			test.poll("review-rework")
			run := test.claim()
			test.submit(run, flow.ReviewReply{Comment: "C1", Addressed: true, Note: "The caller validates this"})
			test.snap.ReviewDecision = decision
			if decision == "unknown" {
				test.snap.ReviewDecision, test.snap.ReviewDecisionUnknown = "", true
			}
			if decision == "disagreement" {
				test.snap.ReviewDecision = "APPROVED"
				test.reviews.decision = nil
				test.reviews.activity.ReviewDecision = "REVIEW_REQUIRED"
			}
			unknown := decision == "unknown" || decision == "disagreement"
			before := test.engine.LastSeq()
			out, err := test.poller.Once(t.Context())
			if err != nil || (!unknown && len(out.Errors) != 0) {
				t.Fatal(out, err)
			}
			got := slice(t, test.engine)
			test.engine.View(func(s *flow.State) { got = s.SliceView(got.ID) })
			events := test.engine.EventsAfter(before, 0)
			approved := decision == "" || decision == "APPROVED"
			if (got.Status == flow.SliceApproved) != approved {
				t.Fatal(got, out)
			}
			if unknown {
				if (got.Status != flow.SlicePROpen && got.Status != flow.SliceSubmitted) || got.KeptApprovalHead == "" || slices.ContainsFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPRApproved || e.Type == flow.EvApprovalWithdrawn }) {
					t.Fatal("unknown review evidence must hold restoration", got, events)
				}
			} else if !approved {
				withdrawn := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvApprovalWithdrawn })
				admitted := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPRReadyForReview })
				if got.Status != flow.SliceInReview || got.PR.ApprovedSHA != "" || withdrawn < 0 || admitted <= withdrawn {
					t.Fatal("unsatisfied review decision restored standing approval", got, events)
				}
			}
			test.engine.View(func(s *flow.State) {
				if s.Items[got.ItemID].HoldsRelease != (approved || unknown) {
					t.Fatal("review evidence disagrees with Release allocation")
				}
			})
			if unknown {
				test.snap.ReviewDecision, test.snap.ReviewDecisionUnknown = "APPROVED", false
				test.reviews.decision = func() (string, bool) { return "APPROVED", false }
				out, err = test.poller.Once(t.Context())
				if err != nil || len(out.Errors) != 0 || slice(t, test.engine).Status != flow.SliceApproved {
					t.Fatal("complete review evidence did not release the hold", out, err)
				}
			}
		})
	}
}

func TestPollDefiniteFeedbackClosesMergeAskWithIncompleteReviews(t *testing.T) {
	for _, kind := range []string{"conversation", "thread", "conversation fix", "thread fix", "thread fix text"} {
		for _, gap := range []string{"count mismatch", "page budget"} {
			t.Run(kind+"/"+gap, func(t *testing.T) {
				poll := newCommandPoll(t, true)
				poll.approveTriage()
				poll.poll("merge-ready")
				ask := openMergeAsk(poll.engine)
				if ask == nil {
					t.Fatal("missing initial merge ask")
				}
				poll.clock = poll.clock.Add(time.Minute)
				pages := newReviewPages(t)
				pages.threads, pages.nested, pages.comments, pages.reviews = 0, 1, 0, 1
				pages.review = func(index int) pageObject {
					review := pagedVerdict(pages, poll.clock.Add(-time.Minute), "APPROVED")
					review["id"] = fmt.Sprintf("review-%d", index)
					return review
				}
				commentAt := poll.clock
				body := "Please explain the edge case"
				fix := strings.Contains(kind, "fix")
				if fix {
					body = "/metronome fix"
				}
				if kind == "thread fix text" {
					body += "\nPlease explain the edge case"
				}
				comment := func() pageObject {
					return pageObject{"id": "feedback", "body": body, "createdAt": commentAt, "author": pageObject{"login": "rev", "__typename": "User"}}
				}
				if strings.HasPrefix(kind, "thread") {
					pages.threads = 1
					pages.threadComment = func(int, int) pageObject { return comment() }
				} else {
					pages.comments = 1
					pages.conversationComment = func(int) pageObject { return comment() }
				}
				if gap == "page budget" {
					pages.reviews = 101
				} else {
					pages.editPage = func(_ string, pr pageObject) error {
						if reviews, ok := pr["reviews"].(pageObject); ok {
							reviews["totalCount"] = 2
						}
						return nil
					}
				}
				gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
				poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
				out, err := poll.poller.Once(t.Context())
				if err != nil || len(out.Coverage) != 1 || !slices.ContainsFunc(out.Coverage[0].Gaps, func(g github.Gap) bool { return g.Part == "reviews" }) {
					t.Fatal("expected incomplete review evidence", out, err)
				}
				poll.engine.View(func(s *flow.State) {
					if !s.Flags[ask.ID].Closed || s.SliceView("I1.1").MergeAsk != nil || s.Slices["I1.1"].Status != flow.SliceApproved {
						t.Fatal("definite feedback retained stale merge readiness", s.Flags[ask.ID])
					}
				})
				if !slices.ContainsFunc(out.Recorded, func(a github.Action) bool {
					return a.Event == "merge-ready" && !a.Request.Success && strings.Contains(a.Request.Reason, "reply or a fix")
				}) {
					t.Fatal("missing feedback-specific readiness withdrawal", out)
				}
				poll.clock = poll.clock.Add(11 * time.Minute)
				out, err = poll.poller.Once(t.Context())
				if err != nil || slice(t, poll.engine).Status != flow.SliceApproved || openMergeAsk(poll.engine) != nil {
					t.Fatal("incomplete reviews started triage or restored readiness after quiet period", out, err)
				}
				merges := &fakeMerges{}
				poll.poller.Merges = merges
				pages.mergeState = "BEHIND"
				out, err = poll.poller.Once(t.Context())
				if err != nil || merges.updates != 0 || !strings.Contains(strings.Join(out.Notes, "\n"), "branch-update deferred") {
					t.Fatal("incomplete reviews allowed branch update", out, err)
				}
				if fix {
					pages.mergeState, pages.reviews, pages.editPage = "CLEAN", 1, nil
					out = poll.poll("review-rework")
					if slice(t, poll.engine).Status != flow.SliceQueued || len(out.Recorded) != 1 || out.Recorded[0].Request.Trigger != "command" {
						t.Fatal("complete review evidence did not start command rework", out)
					}
					return
				}
				pages.mergeState, pages.threads, pages.comments = "CLEAN", 0, 0
				out, err = poll.poller.Once(t.Context())
				if err != nil || openMergeAsk(poll.engine) != nil || slice(t, poll.engine).Status != flow.SliceApproved {
					t.Fatal("incomplete evidence advertised readiness or started triage", out, err)
				}
				pages.reviews, pages.editPage = 1, nil
				poll.poll("merge-ready")
				if openMergeAsk(poll.engine) == nil {
					t.Fatal("complete handled evidence did not restore readiness")
				}
			})
		}
	}
}
