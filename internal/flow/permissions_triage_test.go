package flow_test

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestIntegratedReviewWritePermissions(t *testing.T) {
	for _, entry := range []string{"ready", "ready-decision", "rework", "rework-fenced", "triage", "triage-clear"} {
		for _, caller := range []string{"visitor", "collaborator", "cross-workstream", "owner", "operator", "local", "token", "token-local"} {
			t.Run(entry+"/"+caller, func(t *testing.T) {
				h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.QuietSeconds = new(0) })
				h.backlog(2)
				h.approvedItem("I1", 1)
				run := h.claim("runner")
				id := run.SliceID
				if strings.HasPrefix(entry, "ready") {
					h.ok(h.eng.Submit(ctx(), "runner", "", run.RunID, "metronome/"+id))
					h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10, "sha-"+id))
					h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "sha-"+id, true))
				} else {
					h.toReview(id)
				}
				if strings.HasPrefix(entry, "triage") {
					h.ok(h.eng.PRApproved(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev"))
				}
				h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "owner"))
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "collaborator"))
				h.workstream("other", flow.PartialLimits{})
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "other", "cross-workstream"))
				sl := h.slice(id)
				req := flow.TriageAskRequest{SliceID: id, TriageAsk: flow.TriageAsk{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, CommentIDs: []string{"C1"}, LatestCommentID: "C1"}}
				if entry == "triage-clear" {
					h.ok(h.eng.TriageAskNeeded(ctx(), "github", "", req))
					req.TriageAsk = *triageView(h, id).TriageAsk
				}
				h.ok(h.eng.ClaimPlan(ctx(), "pat", "", "planner", "default", "I2"))
				h.cfg.SignIn = true
				h.eng = h.reload()
				h.clock.advance(2 * h.cfg.Lease)
				c, actor := ctx(), caller
				if caller == "local" {
					c, actor = flow.WithLocalLoop(c), "service"
				}
				if strings.HasPrefix(caller, "token") {
					c, actor = flow.WithRunGrant(c, flow.RunGrant{RunID: run.RunID, Actor: "operator"}), "operator"
					if caller == "token-local" {
						c = flow.WithLocalLoop(c)
					}
				}
				command := func() (flow.Result, error) {
					switch entry {
					case "ready":
						return h.eng.ReadyForReviewFenced(c, actor, "permission", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, nil)
					case "ready-decision":
						return h.eng.ReadyForReviewWithDecision(c, actor, "permission", id, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, nil, new("REVIEW_REQUIRED"))
					case "rework":
						return h.eng.ReviewReworkWith(c, actor, "permission", id, sl.PR.HeadSHA, "triage", "rev", []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Please explain"}}, flow.ReviewOverflow{})
					case "rework-fenced":
						return h.eng.ReviewReworkFenced(c, actor, "permission", flow.ReviewReworkRequest{SliceID: id, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, Trigger: "triage", By: "rev", Comments: []flow.ReviewComment{{ID: "C1", Kind: "conversation", Text: "Please explain"}}})
					case "triage":
						return h.eng.TriageAskNeeded(c, actor, "permission", req)
					default:
						return h.eng.TriageAskCleared(c, actor, "permission", req)
					}
				}
				before := h.eng.LastSeq()
				snapshot := permissionSnapshot(t, h.eng)
				result, err := command()
				if caller != "operator" && caller != "local" {
					h.wantForbiddenWrite(before, result, err)
					if snapshot != permissionSnapshot(t, h.eng) {
						t.Fatal("denial changed state")
					}
					return
				}
				h.ok(result, err)
				if !h.ok(command()).Duplicate {
					t.Fatal("retry not duplicate")
				}
				if caller == "operator" {
					h.cfg.Operators = nil
					h.eng = h.reload()
					before = h.eng.LastSeq()
					result, err = command()
					h.wantForbiddenWrite(before, result, err)
				}
			})
		}
	}
}
