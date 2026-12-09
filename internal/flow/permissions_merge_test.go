package flow_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestAutoMergeAttemptPermissions(t *testing.T) {
	for _, phase := range []string{"start", "succeeded", "failed", "unknown", "recovery"} {
		for _, caller := range []string{"visitor", "collaborator", "cross-workstream", "owner", "operator", "local", "token", "token-local"} {
			t.Run(phase+"/"+caller, func(t *testing.T) {
				h, id := autoHoldHarness(t)
				readyHold(h, id)
				h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "owner"))
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "collaborator"))
				h.workstream("other", flow.PartialLimits{})
				h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "other", "cross-workstream"))
				h.clock.advance(10 * time.Minute)
				req := attemptRequest(h, id)
				if phase != "start" {
					h.ok(h.eng.StartAutoMerge(ctx(), "github", "seed-start", req))
				}
				h.cfg.SignIn = true
				reads := 0
				h.cfg.ApprovalVerifier = approvalVerifierFunc(func(c context.Context, s flow.ApprovalScope) (flow.ApprovalEvidence, error) {
					reads++
					return verifiedApproval(c, s)
				})
				h.eng = h.reload()
				h.ok(h.eng.SyncBacklog(ctx(), "operator", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Waiting", Owner: "pat"}}))
				h.ok(h.eng.ClaimPlan(ctx(), "operator", "", "planner", "other", "I2"))
				h.clock.advance(2*h.cfg.Lease + flow.AutoMergeRecoveryDelay)
				c, actor := ctx(), caller
				if caller == "local" {
					c, actor = flow.WithLocalLoop(c), "service"
				}
				if strings.HasPrefix(caller, "token") {
					c = flow.WithRunGrant(c, flow.RunGrant{RunID: "R1", Actor: "operator"})
					actor = "operator"
					if caller == "token-local" {
						c = flow.WithLocalLoop(c)
					}
				}
				command := func() (flow.Result, error) {
					if phase == "start" {
						return h.eng.StartAutoMerge(c, actor, "permission-start", req)
					}
					outcome := phase
					if phase == "recovery" {
						outcome = "unknown"
					}
					return h.eng.RecordAutoMergeResult(c, actor, "permission-result", flow.AutoMergeResult{AutoMergeStart: req, Outcome: outcome, Recover: phase == "recovery"})
				}
				before := h.eng.LastSeq()
				var state []byte
				h.eng.View(func(s *flow.State) { state, _ = json.Marshal(s) })
				result, err := command()
				if caller != "operator" && caller != "local" {
					h.wantForbiddenWrite(before, result, err)
					var after []byte
					h.eng.View(func(s *flow.State) { after, _ = json.Marshal(s) })
					if string(state) != string(after) || reads != 0 {
						t.Fatal("denial changed state or read GitHub", reads)
					}
					return
				}
				h.ok(result, err)
				sl := projected(h, id)
				if sl.LastAutoMergeAttempt == nil || phase != "start" && sl.LastAutoMergeAttempt.Outcome == "" {
					t.Fatal("authorized attempt did not progress", sl)
				}
				if !h.ok(command()).Duplicate {
					t.Fatal("authorized retry not duplicate")
				}
				if caller == "operator" {
					h.cfg.Operators = nil
					h.eng = h.reload()
					before = h.eng.LastSeq()
					reads = 0
					result, err = command()
					h.wantForbiddenWrite(before, result, err)
					if reads != 0 {
						t.Fatal("unauthorized replay read GitHub")
					}
				}
			})
		}
	}
}

func TestSubmitEntryPointPermissions(t *testing.T) {
	for _, entry := range []string{"Submit", "SubmitWith", "SubmitHead"} {
		for _, head := range []string{"", strings.Repeat("ab", 20)} {
			for _, caller := range []string{"visitor", "lee", "revoked token", "claimant", "token", "dispatcher-local"} {
				t.Run(entry+"/"+head+"/"+caller, func(t *testing.T) {
					h := permissionHarness(t)
					c, actor := ctx(), "sam"
					if caller == "dispatcher-local" {
						c = flow.WithDispatcher(flow.WithLocalLoop(c), flow.DispatcherRef{Workstream: "team", Name: "executor", Origin: "config"})
						actor = "service"
					}
					claim := h.ok(h.eng.Claim(c, actor, "claim", "runner", "team", "I1.1"))
					run, _ := flow.ClaimFrom(claim)
					if caller == "token" || caller == "revoked token" {
						grant, err := h.eng.RunGrant(claim.RunToken)
						if err != nil {
							t.Fatal(err)
						}
						c = flow.WithRunGrant(c, grant)
					}
					if caller == "revoked token" {
						h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
					}
					if caller == "visitor" || caller == "lee" {
						actor = caller
					}
					before := h.eng.LastSeq()
					var result flow.Result
					var err error
					switch entry {
					case "Submit":
						result, err = h.eng.Submit(c, actor, "submit", run.RunID, "topic")
					case "SubmitWith":
						result, err = h.eng.SubmitWith(c, actor, "submit", run.RunID, "topic", nil, flow.LiveReplies{})
					case "SubmitHead":
						result, err = h.eng.SubmitHead(c, actor, "submit", run.RunID, "topic", head, nil, flow.LiveReplies{})
					}
					if caller == "visitor" || caller == "lee" || caller == "revoked token" {
						h.wantForbiddenWrite(before, result, err)
						return
					}
					h.ok(result, err)
					if entry == "SubmitHead" && h.slice("I1.1").SubmittedHead != head {
						t.Fatal("submitted head lost")
					}
				})
			}
		}
	}
}
