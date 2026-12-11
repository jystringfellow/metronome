package github_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func decisionReview(id, login, state, head string) string {
	return fmt.Sprintf(`{"id":%q,"author":{"login":%q,"__typename":"User"},"state":%q,"commit":{"oid":%q},"submittedAt":"2026-12-01T09:01:00Z"}`, id, login, state, head)
}

func TestPollRequiredApprovalsAndPushDismissal(t *testing.T) {
	f := newReviewPollFixture(t, []string{"ai"}, nil)
	ai := strings.ReplaceAll(f.reviews[1:len(f.reviews)-1], "APPROVED", "COMMENTED")
	first := decisionReview("one", "pat", "APPROVED", f.head)
	f.reviews = "[" + ai + "," + first + "]"
	res, _, sl := f.poll()
	if sl.Status != flow.SliceInReview || !reflect.DeepEqual(sl.PR.Approvals, []string{"pat"}) || sl.PR.ReviewDecision != "REVIEW_REQUIRED" || len(sl.ReviewAsks) != 1 {
		t.Fatal(sl, res)
	}
	res, _, sl = f.poll()
	for _, action := range res.Recorded {
		if action.Event == "review-approvals" {
			t.Fatal("unchanged approvals appended evidence")
		}
	}
	f.reviews = "[" + ai + "," + first + "," + decisionReview("two", "sam", "APPROVED", f.head) + "]"
	f.decision, f.state = "APPROVED", "CLEAN"
	_, _, sl = f.poll()
	if sl.Status != flow.SliceApproved {
		t.Fatal("second required approval did not approve", sl)
	}
	f.head, f.activityHead, f.decision, f.state = "head-b", "head-b", "REVIEW_REQUIRED", "BLOCKED"
	_, _, sl = f.poll()
	if sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" || len(sl.PR.Approvals) != 0 {
		t.Fatal("push retained stale approval", sl)
	}
}

func TestPollRulesetOnlyReviewDecision(t *testing.T) {
	f := newReviewPollFixture(t, nil, nil)
	activityReads := 0
	gh := github.GH{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		for _, arg := range args {
			lower := strings.ToLower(arg)
			if strings.Contains(lower, "protection") || strings.Contains(lower, "/branches/") {
				t.Fatalf("classic branch protection consulted: %v", args)
			}
		}
		if args[0] == "api" && args[1] == "graphql" && strings.Contains(strings.Join(args, " "), "headRefOid reviewThreads") {
			if !strings.Contains(strings.Join(args, " "), "reviewDecision") {
				t.Fatal("activity query omitted reviewDecision", args)
			}
			activityReads++
		}
		return f.run(ctx, args...)
	}}
	f.poller.Source, f.poller.Reviews = gh, gh
	first := decisionReview("one", "pat", "APPROVED", f.head)
	f.reviews = "[" + first + "]"
	res, _, sl := f.poll()
	if len(res.Errors) != 0 || activityReads == 0 || sl.Status != flow.SliceInReview || !reflect.DeepEqual(sl.PR.Approvals, []string{"pat"}) || sl.PR.ReviewDecision != "REVIEW_REQUIRED" {
		t.Fatal(sl, res, activityReads)
	}
	f.engine.View(func(s *flow.State) {
		if s.Items[sl.ItemID].HoldsRelease {
			t.Fatal("partial approval took Release")
		}
	})
	before := activityReads
	f.reviews = "[" + first + "," + decisionReview("two", "sam", "APPROVED", f.head) + "]"
	f.decision, f.state = "APPROVED", "CLEAN"
	res, _, sl = f.poll()
	if len(res.Errors) != 0 || activityReads <= before || sl.Status != flow.SliceApproved {
		t.Fatal(sl, res, activityReads)
	}
	approved := false
	for _, action := range res.Recorded {
		if action.Event == "approved" {
			approved = action.Request.ReviewDecision != nil && *action.Request.ReviewDecision == "APPROVED"
		}
	}
	if !approved {
		t.Fatal("missing GraphQL-confirmed approval action", res)
	}
}

func TestPollPartialApprovalsIndependentOfChangeRequests(t *testing.T) {
	for _, state := range []string{"CLEAN", "BLOCKED"} {
		for _, actionable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/actionable=%t", state, actionable), func(t *testing.T) {
				f := newReviewPollFixture(t, []string{"ai"}, nil)
				enabled, trust, logins := actionable, "logins", []string{"sam"}
				r, err := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{ChangesRequested: &enabled, Trust: &trust, Logins: &logins})
				must(t, r, err)
				f.decision, f.state = "CHANGES_REQUESTED", state
				f.reviews = "[" + f.reviews[1:len(f.reviews)-1] + "," + decisionReview("approve", "pat", "APPROVED", f.head) + "," + decisionReview("changes", "sam", "CHANGES_REQUESTED", f.head) + "]"
				res, requests, sl := f.poll()
				if actionable {
					if sl.Status != flow.SliceQueued || !sl.Rework || len(sl.PR.Approvals) != 0 || len(sl.ReviewAsks) != 0 || len(requests) != 0 {
						t.Fatal("actionable change request lost rework", sl, requests)
					}
				} else {
					if sl.Status != flow.SliceInReview || !reflect.DeepEqual(sl.PR.Approvals, []string{"pat"}) || sl.PR.ReviewDecision != "CHANGES_REQUESTED" || len(sl.ReviewAsks) != 1 || sl.ReviewAsks[0].Owner != "pat" || len(requests) != 1 || requests[0].Event != "human-review" {
						t.Fatal("non-actionable changes suppressed evidence or ask", sl, requests)
					}
					recorded := false
					for _, action := range res.Recorded {
						recorded = recorded || action.Event == "review-approvals"
					}
					if !recorded {
						t.Fatal("partial approval action missing", res)
					}
					res, requests, sl = f.poll()
					if len(requests) != 0 || len(sl.ReviewAsks) != 1 {
						t.Fatal("review ask repeated", requests, sl)
					}
					for _, action := range res.Recorded {
						if action.Event == "review-approvals" {
							t.Fatal("unchanged approvals appended evidence")
						}
					}
					f.reviews = "[" + f.reviews[1:len(f.reviews)-1] + "," + decisionReview("dismissed", "pat", "DISMISSED", f.head) + "]"
					_, _, sl = f.poll()
					if len(sl.PR.Approvals) != 0 || sl.PR.ReviewDecision != "CHANGES_REQUESTED" {
						t.Fatal("dismissal kept partial approval", sl)
					}
				}
			})
		}
	}
}

func TestPollContinuouslyWithdrawsReviewRequiredApproval(t *testing.T) {
	eng, _, snap, poll := pollingApprovedSlice(t)
	snap.ReviewDecision = "REVIEW_REQUIRED"
	snap.MergeState = "BLOCKED"
	res := poll()
	found := false
	for _, action := range res.Recorded {
		found = found || action.Event == "approval-withdrawn"
	}
	sl := slice(t, eng)
	if !found || sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" {
		t.Fatal("known required review did not withdraw", sl, res)
	}
	eng.View(func(s *flow.State) {
		if s.Items[sl.ItemID].HoldsRelease {
			t.Fatal("withdrawal retained Release")
		}
	})
	res = poll()
	for _, action := range res.Recorded {
		if action.Event == "approval-withdrawn" {
			t.Fatal("withdrawal repeated")
		}
	}
}

func TestPollSnapshotActivityDecisionDisagreement(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		t.Run(fmt.Sprint(incomplete), func(t *testing.T) {
			eng, client, snap, _ := pollingApprovedSlice(t)
			snap.ReviewDecision = "REVIEW_REQUIRED"
			snap.ReviewsIncomplete = incomplete
			reviews := settledReviews(snap)
			reviews.decision = nil
			reviews.activity.ReviewDecision = "APPROVED"
			poller := github.Poller{Client: client, Source: fakeGitHub{"acme/app metronome/I1.1": snap}, Reviews: reviews}
			res, err := poller.Once(t.Context())
			if err != nil || slice(t, eng).Status != flow.SliceApproved || len(res.Coverage) == 0 {
				t.Fatal("conflicting evidence changed approval", res, err)
			}
		})
	}
}

func TestPollSameHeadRecoveryReviewRequired(t *testing.T) {
	for _, kind := range []string{"human", "delegate"} {
		for _, decision := range []string{"REVIEW_REQUIRED", "APPROVED"} {
			t.Run(kind+"/"+decision, func(t *testing.T) {
				live := &approvalReviews{fakeReviews: &fakeReviews{activity: github.Activity{
					HeadSHA: "head-a", Viewer: "poller", ReviewDecision: "APPROVED",
					ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "kept-review", Author: github.Author{Login: "rev", Person: true}}, State: github.ReviewApproved, CommitSHA: "head-a"}},
				}}, write: true}
				poll := newCommandPollWithStoreAndVerifier(t, true, flow.PartialReviewSettings{}, store.NewMemory(), github.LiveReviews{Source: live})
				r, err := poll.engine.SetReleaseSettings(t.Context(), "operator", "", "default", flow.PartialReleaseSettings{ClaimTiers: new("all")})
				must(t, r, err)
				if kind == "delegate" {
					r, err := poll.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1}), Approvers: new([]string{"rev"})})
					must(t, r, err)
				}
				authorType := "User"
				if kind == "delegate" {
					authorType = "Bot"
				}
				r, err = poll.engine.PRApprovedWith(t.Context(), "github", "", "I1.1", "head-a", "rev", authorType, kind == "human")
				must(t, r, err)
				if got := slice(t, poll.engine).PR.ApprovedKind; got != kind {
					t.Fatal(got)
				}
				r, err = poll.engine.ChecksCompleted(t.Context(), "github", "", "I1.1", "head-a", false)
				must(t, r, err)
				r, err = poll.engine.PRRework(t.Context(), "github", "", "I1.1", "head-a", flow.ResumeChecksFailedAfterApproval, "", flow.ReworkOutcome{})
				must(t, r, err)
				poll.snap.ReviewDecision, poll.snap.MergeState = decision, "BLOCKED"
				poll.poll("rework-fixed")
				got := slice(t, poll.engine)
				if !got.PR.ChecksRecorded || !got.PR.ChecksGreen {
					t.Fatal("recovery did not record green checks", got)
				}
				approved := decision == "APPROVED"
				if approved {
					if got.Status != flow.SliceApproved || got.PR.ApprovedSHA != "head-a" || got.PR.ApprovedBy != "rev" || got.PR.ApprovedKind != kind {
						t.Fatal("satisfied decision did not restore eligible approval", got)
					}
				} else if got.Status != flow.SliceInReview || got.PR.ApprovedSHA != "" || got.PR.ApprovedBy != "" {
					t.Fatal("restored approval under required review", got)
				}
				poll.engine.View(func(s *flow.State) {
					if s.Items[got.ItemID].HoldsRelease != approved {
						t.Fatal("recovery Release allocation disagrees with review decision")
					}
				})
			})
		}
	}
}

func TestPollReviewReworkDiscardsPartialApprovals(t *testing.T) {
	for _, trigger := range []string{"command", "comments"} {
		for _, seeded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/seeded=%t", trigger, seeded), func(t *testing.T) {
				poll := newCommandPoll(t, true)
				if seeded {
					r, err := poll.engine.PRApprovalsRecorded(t.Context(), "github", "", flow.PRApprovals{
						SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head-a", Approvals: []string{"rev"}, ReviewDecision: "REVIEW_REQUIRED",
					})
					must(t, r, err)
				}
				poll.snap.ReviewDecision = "CHANGES_REQUESTED"
				poll.snap.Reviews = []github.Review{{ID: "approval", Author: "rev", AuthorPerson: true, State: github.ReviewApproved, CommitSHA: "head-a", SubmittedAt: poll.clock}}
				poll.reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "approval", Author: github.Author{Login: "rev", Person: true}, CreatedAt: poll.clock}, State: github.ReviewApproved, CommitSHA: "head-a"}}
				comment := poll.comment("feedback", "pat", "Address this feedback")
				if trigger == "comments" {
					comment.Body = "Address this feedback"
				}
				poll.reviews.activity.Conversation = []github.Comment{comment}
				poll.clock = poll.clock.Add(time.Hour)
				if trigger == "command" {
					poll.poll("review-command", "review-rework")
				} else {
					poll.poll("review-rework")
				}
				got := slice(t, poll.engine)
				if got.Status != flow.SliceQueued || !got.Rework || got.ReviewTrigger != trigger || len(got.PR.Approvals) != 0 || got.PR.ReviewDecision != "" {
					t.Fatal("review rework retained partial approval evidence", got)
				}
			})
		}
	}
}
