package github_test

import (
	"errors"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

func TestLiveApprovalTriageGuards(t *testing.T) {
	for _, mode := range []string{"clean", "conversation", "review", "command", "standing", "ask", "missing viewer", "handled", "approval body", "manual approval"} {
		t.Run(mode, func(t *testing.T) {
			at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
			c := github.Comment{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain", CreatedAt: at.Add(time.Minute)}
			activity := github.Activity{HeadSHA: "H1", Viewer: "poller", Visibility: "PRIVATE", ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "approval", Author: c.Author, CreatedAt: at}, State: github.ReviewApproved, CommitSHA: "H1"}}}
			scope := flow.ApprovalScope{RequireSettled: true, By: "pat", Item: flow.Item{Owner: "owner", PlanConfirmedTier: true, ConfirmedTier: 1}, Slice: flow.Slice{ID: "I1.1", Status: flow.SliceApproved, PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "H1", ApprovedSHA: "H1", HeadSeenAt: at}}, Merge: flow.DefaultMergeSettings(), Review: flow.DefaultReviewSettings()}
			switch mode {
			case "conversation", "handled", "manual approval":
				activity.Conversation = []github.Comment{c}
			case "review":
				activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{Comment: c, State: github.ReviewCommented, CommitSHA: "H1"})
			case "command":
				c.Body = "/metronome fix"
				activity.ReviewBodies[0].Body = c.Body
				activity.ReviewBodies[0].CreatedAt = c.CreatedAt
			case "standing":
				scope.Slice.KeptApprovalHead = "H1"
			case "ask":
				scope.Slice.TriageAsk = &flow.TriageAsk{FlagID: "F1"}
			case "missing viewer":
				activity.Viewer = ""
			case "approval body":
				activity.ReviewBodies[0].Body = "Looks good"
			}
			if mode == "handled" {
				scope.Slice.ReviewHandled = []string{"C1"}
			}
			if mode == "manual approval" {
				scope.RequireSettled = false
			}
			reviews := &approvalReviews{fakeReviews: &fakeReviews{activity: activity}, write: true}
			got, err := (github.LiveReviews{Source: reviews}).VerifyApproval(t.Context(), scope)
			allowed := mode == "clean" || mode == "handled" || mode == "approval body" || mode == "manual approval"
			if (err == nil) != allowed || (got.ReviewID != "") != allowed {
				t.Fatal("incorrect triage approval verdict", got, err)
			}
			if !allowed {
				want := flow.ErrApprovalDenied
				if mode == "missing viewer" {
					want = github.ErrIncompleteActivity
				}
				if !errors.Is(err, want) {
					t.Fatal("incorrect refusal category", err)
				}
			}
		})
	}
}

func TestInitialAutoMergeHoldBlocksSiblingTriage(t *testing.T) {
	for _, mode := range []string{"clean", "conversation", "review", "command", "ask"} {
		t.Run(mode, func(t *testing.T) {
			f := prepareExecutionFixture(t, 2, false, false, 2)
			for _, id := range []string{"I1.1", "I1.2"} {
				pr := f.source["acme/app metronome/"+id]
				result, err := f.engine.PROpened(t.Context(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA)
				must(t, result, err)
				result, err = f.engine.ChecksCompleted(t.Context(), "github", "", id, pr.HeadSHA, true)
				must(t, result, err)
				result, err = f.engine.ReadyForReview(t.Context(), "github", "", id)
				must(t, result, err)
				result, err = f.engine.PRApprovedWith(t.Context(), "github", "", id, pr.HeadSHA, "pat", "User", true)
				must(t, result, err)
			}
			var result flow.Result
			var err error
			f.engine.View(func(s *flow.State) {
				for _, id := range s.Items["I1"].Slices {
					if sl := s.Slices[id]; sl.AutoMergeHoldGen != 0 || sl.Status != flow.SliceApproved {
						t.Fatal("fixture is not initial readiness", sl)
					}
				}
			})
			f.now = f.now.Add(time.Minute)
			f.reviews.feedbackPR = 8
			c := github.Comment{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain", CreatedAt: f.now}
			switch mode {
			case "conversation":
				f.reviews.conversation = &c
			case "review":
				f.reviews.feedbackReview = &github.ReviewBody{Comment: c, State: github.ReviewCommented, CommitSHA: f.source["acme/app metronome/I1.2"].HeadSHA}
			case "command":
				c.Body = "/metronome fix"
				f.reviews.conversation = &c
			case "ask":
				result, err = f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)})
				must(t, result, err)
				var sl flow.Slice
				f.engine.View(func(s *flow.State) { sl = s.SliceView("I1.2") })
				result, err = f.engine.TriageAskNeeded(t.Context(), "github", "", flow.TriageAskRequest{SliceID: sl.ID, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}})
				must(t, result, err)
			}
			if mode == "ask" {
				sl := f.view()
				result, err = f.engine.MergeReadiness(t.Context(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", true, "")
				must(t, result, err)
			} else {
				f.poll()
			}
			sl := f.view()
			if mode == "clean" {
				if sl.AutoMergeHold == nil {
					t.Fatal("clean initial readiness did not start hold")
				}
			} else if sl.AutoMergeHold != nil || sl.AutoMergeHoldGen != 0 {
				t.Fatal("sibling triage started an initial hold", sl)
			}
		})
	}
}

func TestStartAutoMergeBlocksLiveTriage(t *testing.T) {
	for _, target := range []string{"I1.1", "I1.2"} {
		for _, mode := range []string{"conversation", "ask"} {
			t.Run(target+"/"+mode, func(t *testing.T) {
				f := newExecutionFixture(t, 2, false, false, 2)
				sl := f.view()
				req := flow.AutoMergeStart{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HoldID: sl.AutoMergeHoldAsk.ID, Generation: sl.AutoMergeHold.Generation, AttemptID: "triage-test", Method: "squash"}
				var feedback flow.Slice
				f.engine.View(func(s *flow.State) { feedback = s.SliceView(target) })
				f.reviews.feedbackPR = feedback.PR.Number
				if mode == "conversation" {
					f.reviews.conversation = &github.Comment{ID: "C1", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain", CreatedAt: f.now}
				} else {
					result, err := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{QuietSeconds: new(0)})
					must(t, result, err)
					result, err = f.engine.TriageAskNeeded(t.Context(), "github", "", flow.TriageAskRequest{SliceID: target, TriageAsk: flow.TriageAsk{Repo: feedback.PR.Repo, Number: feedback.PR.Number, HeadSHA: feedback.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}})
					must(t, result, err)
				}
				result, err := f.engine.StartAutoMerge(t.Context(), "github", "", req)
				if flow.CodeOf(err) != flow.CodeConflict || len(result.Events) != 0 || f.view().LastAutoMergeAttempt != nil {
					t.Fatalf("direct auto-merge start ignored triage: events=%d error=%v", len(result.Events), err)
				}
				before := autoExecutionState(f.engine)
				reloaded, err := flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
				if err != nil || autoExecutionState(reloaded) != before {
					t.Fatal("triage refusal did not replay", err)
				}
			})
		}
	}
}
