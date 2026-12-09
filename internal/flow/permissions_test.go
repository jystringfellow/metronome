package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func permissionHarness(t *testing.T) *harness {
	h := newHarness(t, nil)
	h.workstream("team", flow.PartialLimits{})
	h.workstream("other", flow.PartialLimits{})
	h.backlogIn("team", "ACME-1", "ACME-2")
	h.backlogIn("other", "ACME-3")
	h.approvedItem("I1", 1)
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "team", "sam"))
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "other", "lee"))
	h.cfg.SignIn = true
	h.eng = h.reload()
	return h
}

func TestPermissionMatrixRefusesBeforeHousekeeping(t *testing.T) {
	h := permissionHarness(t)
	claim := h.ok(h.eng.Claim(ctx(), "sam", "", "runner", "team", "I1.1"))
	c, _ := flow.ClaimFrom(claim)
	h.clock.advance(2 * h.cfg.Lease)
	for _, actor := range []string{"visitor", "lee", "sam"} {
		commands := map[string]func() (flow.Result, error){
			"sync":   func() (flow.Result, error) { return h.eng.SyncBacklog(ctx(), actor, "", "team", nil) },
			"intake": func() (flow.Result, error) { return h.eng.IntakeBacklog(ctx(), actor, "", "team", nil) },
			"publisher": func() (flow.Result, error) {
				return h.eng.AdvancePublisher(ctx(), actor, "team", "publisher", 0, 0, nil)
			},
			"tick":       func() (flow.Result, error) { return h.eng.TickRequestAs(ctx(), actor, "") },
			"approve PR": func() (flow.Result, error) { return h.eng.PRApproved(ctx(), actor, "", "I1.1", "head", actor) },
			"merge":      func() (flow.Result, error) { return h.eng.PRMerged(ctx(), actor, "", "I1.1", actor) },
			"limits": func() (flow.Result, error) {
				return h.eng.SetWorkstreamLimits(ctx(), actor, "", "team", flow.PartialLimits{})
			},
			"collaborators": func() (flow.Result, error) { return h.eng.AddCollaborator(ctx(), actor, "", "team", "new") },
			"plan approval": func() (flow.Result, error) { return h.eng.ApprovePlan(ctx(), actor, "", "I2", nil) },
			"send back":     func() (flow.Result, error) { return h.eng.SendBackPlan(ctx(), actor, "", "I2", "change") },
		}
		if actor != "sam" {
			commands["claim"] = func() (flow.Result, error) { return h.eng.Claim(ctx(), actor, "", "runner", "team", "I1.1") }
			commands["plan claim"] = func() (flow.Result, error) { return h.eng.ClaimPlan(ctx(), actor, "", "runner", "team", "I2") }
			commands["release claim"] = func() (flow.Result, error) {
				return h.eng.ClaimRelease(ctx(), actor, "", flow.ReleaseClaimRequest{Runner: "runner", Item: "I2"})
			}
			commands["plan start"] = func() (flow.Result, error) { return h.eng.StartPlan(ctx(), actor, "", "", "I2") }
			commands["assign"] = func() (flow.Result, error) { return h.eng.Assign(ctx(), actor, "", "I2", "runner") }
			commands["heartbeat"] = func() (flow.Result, error) { return h.eng.Heartbeat(ctx(), actor, "", c.RunID, "") }
		}
		for name, command := range commands {
			t.Run(actor+"/"+name, func(t *testing.T) {
				before := h.eng.LastSeq()
				result, err := command()
				if flow.CodeOf(err) != flow.CodeForbidden || len(result.Events) != 0 || h.eng.LastSeq() != before || !strings.Contains(err.Error(), "role") && !strings.Contains(err.Error(), "owner") && !strings.Contains(err.Error(), "operator") {
					t.Fatalf("%+v %v; seq %d -> %d", result, err, before, h.eng.LastSeq())
				}
			})
		}
	}
}

func TestCollaboratorWorkflowAndRevocation(t *testing.T) {
	h := permissionHarness(t)
	h.ok(h.eng.Assign(ctx(), "sam", "assign", "I2", "planner"))
	h.ok(h.eng.Unassign(ctx(), "sam", "", "I2"))
	h.ok(h.eng.StartPlan(ctx(), "sam", "", "", "I2"))
	h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "which?", "visitor"))
	var flag string
	h.eng.View(func(st *flow.State) {
		for id, f := range st.Flags {
			if f.Question == "which?" {
				flag = id
			}
		}
	})
	h.ok(h.eng.ResolveFlag(ctx(), "sam", "", flag, "yes"))
	h.ok(h.eng.DropPlan(ctx(), "sam", "", "I2"))
	claim := h.ok(h.eng.Claim(ctx(), "sam", "claim", "runner", "team", "I1.1"))
	run, _ := flow.ClaimFrom(claim)
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.Heartbeat(flow.WithRunGrant(ctx(), grant), "sam", "", run.RunID, "working"))
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
	before := h.eng.LastSeq()
	for _, command := range []func() (flow.Result, error){
		func() (flow.Result, error) {
			return h.eng.Heartbeat(flow.WithRunGrant(ctx(), grant), "sam", "", run.RunID, "")
		},
		func() (flow.Result, error) { return h.eng.Assign(ctx(), "sam", "assign", "I2", "planner") },
		func() (flow.Result, error) { return h.eng.Claim(ctx(), "sam", "claim", "runner", "team", "I1.1") },
	} {
		result, err := command()
		if flow.CodeOf(err) != flow.CodeForbidden || len(result.Events) != 0 || h.eng.LastSeq() != before {
			t.Fatal(result, err)
		}
	}
	h.clock.advance(2 * h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	h.eng.View(func(st *flow.State) {
		if !st.Runs[run.RunID].Closed {
			t.Fatal("revoked lease did not expire")
		}
	})
}

func TestWildcardPermissionAdmissionAndFiltering(t *testing.T) {
	h := permissionHarness(t)
	for _, command := range []func() (flow.Result, error){
		func() (flow.Result, error) { return h.eng.Claim(ctx(), "visitor", "", "runner", "", "") },
		func() (flow.Result, error) { return h.eng.ClaimPlan(ctx(), "visitor", "", "runner", "", "") },
		func() (flow.Result, error) {
			return h.eng.ClaimRelease(ctx(), "visitor", "", flow.ReleaseClaimRequest{Runner: "runner"})
		},
		func() (flow.Result, error) { return h.eng.StartPlan(ctx(), "visitor", "", "", "") },
	} {
		before := h.eng.LastSeq()
		r, err := command()
		if flow.CodeOf(err) != flow.CodeForbidden || len(r.Events) != 0 || h.eng.LastSeq() != before {
			t.Fatal(r, err)
		}
	}
	claim := h.ok(h.eng.ClaimPlan(ctx(), "lee", "", "planner", "", ""))
	c, ok := flow.PlanClaimFrom(claim)
	if !ok || c.Workstream != "other" {
		t.Fatal(c)
	}
}

func TestLocalLoopIsNotManagementOrItemOwner(t *testing.T) {
	h := permissionHarness(t)
	local := flow.WithLocalLoop(context.Background())
	h.ok(h.eng.SyncBacklog(local, "service", "", "team", nil))
	before := h.eng.LastSeq()
	for _, command := range []func() (flow.Result, error){
		func() (flow.Result, error) { return h.eng.TickRequestAs(local, "service", "") },
		func() (flow.Result, error) {
			return h.eng.SetWorkstreamLimits(local, "service", "", "team", flow.PartialLimits{})
		},
		func() (flow.Result, error) { return h.eng.ApprovePlan(local, "service", "", "I2", nil) },
	} {
		r, err := command()
		if flow.CodeOf(err) != flow.CodeForbidden || len(r.Events) != 0 || h.eng.LastSeq() != before {
			t.Fatal(r, err)
		}
	}
}

func TestSeedCollaboratorRuntimeRunAsCollision(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("team", flow.PartialLimits{})
	h.workstream("other", flow.PartialLimits{})
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "other", "sam"))
	h.eng = h.reload()
	h.ok(h.eng.SeedCollaborators(ctx(), "instance", map[string][]string{"team": {"sam"}}))
	h.eng.View(func(st *flow.State) {
		if st.IsActiveCollaborator(h.cfg, "team", "sam") || !st.Workstreams["team"].CollaboratorsSeeded {
			t.Fatal("collided seed must persist inactive")
		}
	})
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "other", ""))
	h.eng.View(func(st *flow.State) {
		if !st.IsActiveCollaborator(h.cfg, "team", "sam") {
			t.Fatal("cleared collision should restore collaborator")
		}
	})
}

func TestPlanOwnerRoleAndDistinctNamedApprover(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "collaborator owner", true: "unroled named approver"}[named], func(t *testing.T) {
			h := permissionHarness(t)
			h.ok(h.eng.SetOwner(ctx(), "pat", "", "I2", "sam"))
			h.ok(h.eng.StartPlan(ctx(), "sam", "", "", "I2"))
			approver := "sam"
			if named {
				approver = "visitor"
			}
			h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I2", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, approver))
			before := h.eng.LastSeq()
			r, err := h.eng.ApprovePlan(ctx(), "lee", "", "I2", nil)
			h.wantForbiddenWrite(before, r, err)
			h.ok(h.eng.ApprovePlan(ctx(), approver, "approve", "I2", nil))
			h.ok(h.eng.SendBackPlan(ctx(), approver, "", "I2", "more detail"))
		})
	}
}

func TestPlanProposalChecksRevokedOwnerBeforeHousekeeping(t *testing.T) {
	h := permissionHarness(t)
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I2", "sam"))
	h.ok(h.eng.StartPlan(ctx(), "sam", "", "", "I2"))
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I2", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "sam"))
	request := flow.ProposalRequest{Kind: flow.ProposalPlanApprove, ItemID: "I2", Args: []byte(`{}`)}
	draft := h.ok(h.eng.ProposeAction(proposalAuth("visitor"), "visitor", "draft", request))
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
	before := h.eng.LastSeq()
	for _, command := range []func() (flow.Result, error){
		func() (flow.Result, error) { return h.eng.ApprovePlan(ctx(), "sam", "", "I2", nil) },
		func() (flow.Result, error) { return h.eng.SendBackPlan(ctx(), "sam", "", "I2", "change") },
		func() (flow.Result, error) {
			return h.eng.ProposeAction(proposalAuth("visitor"), "visitor", "", request)
		},
		func() (flow.Result, error) {
			return h.eng.ConfirmAction(proposalAuth("sam"), "sam", "", draft.ProposalID)
		},
	} {
		r, err := command()
		h.wantForbiddenWrite(before, r, err)
	}
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I2", "pat"))
}

func TestCollaboratorCollisionRevokesLiveRunAndDriver(t *testing.T) {
	for _, collision := range []string{"run_as", "restart service actor"} {
		t.Run(collision, func(t *testing.T) {
			h := permissionHarness(t)
			claim := h.ok(h.eng.ClaimPlan(proposalAuth("sam"), "sam", "", "planner", "team", "I2"))
			run, _ := flow.PlanClaimFrom(claim)
			if collision == "run_as" {
				h.ok(h.eng.SetRunAs(ctx(), "pat", "", "other", "sam"))
			} else {
				h.cfg.ServiceActors = map[string]bool{"sam": true}
				h.eng = h.reload()
			}
			grant, err := h.eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			before := h.eng.LastSeq()
			result, err := h.eng.Heartbeat(flow.WithRunGrant(ctx(), grant), "sam", "", run.RunID, "")
			h.wantForbiddenWrite(before, result, err)
			result, err = h.eng.StartPlan(proposalAuth("sam"), "sam", "", "", "I2")
			h.wantForbiddenWrite(before, result, err)
			h.eng.View(func(st *flow.State) {
				if st.IsActiveCollaborator(h.cfg, "team", "sam") {
					t.Fatal("collided collaborator still eligible")
				}
			})
		})
	}
}

func TestUnroledPersonalAndAddressedActions(t *testing.T) {
	h := permissionHarness(t)
	visitor := proposalAuth("visitor")
	h.ok(h.eng.AddRule(visitor, "visitor", "", "team", flow.RuleSpec{Trigger: flow.EvItemDone}))
	h.ok(h.eng.ShareRule(visitor, "visitor", "", "team", "N1"))
	h.ok(h.eng.UnshareRule(visitor, "visitor", "", "team", "N1"))
	h.ok(h.eng.RemoveRule(visitor, "visitor", "", "team", "N1"))
	h.ok(h.eng.AddRule(proposalAuth("sam"), "sam", "", "team", flow.RuleSpec{Trigger: flow.EvItemDone}))
	h.ok(h.eng.ShareRule(proposalAuth("sam"), "sam", "", "team", "N2"))
	h.ok(h.eng.CopyRule(visitor, "visitor", "", "team", "N2"))
	h.ok(h.eng.SetSlackPreference(visitor, "visitor", "", flow.SlackPreference{Mode: "off"}))
	raised := h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "Which format?", "visitor"))
	var flagID string
	for _, event := range raised.Events {
		if event.Type == flow.EvFlagRaised {
			var payload struct {
				FlagID string `json:"flag_id"`
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil {
				t.Fatal(err)
			}
			flagID = payload.FlagID
		}
	}
	request := flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: flagID, Args: []byte(`{"answer":"JSON"}`)}
	draft := h.ok(h.eng.ProposeAction(visitor, "visitor", "", request))
	h.ok(h.eng.DeclineAction(visitor, "visitor", "", draft.ProposalID, "Try again"))
	draft = h.ok(h.eng.ProposeAction(proposalAuth("other-visitor"), "other-visitor", "", request))
	h.ok(h.eng.ConfirmAction(visitor, "visitor", "", draft.ProposalID))
	h.ok(h.eng.CreateWorkstream(visitor, "visitor", "", "personal", flow.PartialLimits{}))
	before := h.eng.LastSeq()
	result, err := h.eng.StartPlan(visitor, "visitor", "", "team", "I2")
	h.wantForbiddenWrite(before, result, err)
}

func TestLocalPlanProposeStillRequiresClaimant(t *testing.T) {
	h := permissionHarness(t)
	claim := h.ok(h.eng.ClaimPlan(ctx(), "sam", "", "planner", "team", "I2"))
	run, _ := flow.PlanClaimFrom(claim)
	h.clock.advance(2 * h.cfg.Lease)
	before := h.eng.LastSeq()
	result, err := h.eng.ProposeRunPlan(flow.WithLocalLoop(ctx()), "pat", "", run.RunID, "I2", nil, nil)
	h.wantForbiddenWrite(before, result, err)
}

func TestProposalCloseRefusesBeforeHousekeeping(t *testing.T) {
	for _, operation := range []string{"decline", "withdraw"} {
		t.Run(operation, func(t *testing.T) {
			h := permissionHarness(t)
			h.cfg.Lease = time.Second
			h.eng = h.reload()
			raised := h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "Which?", "lee"))
			flag := proposalData(t, raised.Events[0])["flag_id"].(string)
			draft := h.ok(h.eng.ProposeAction(proposalAuth("visitor"), "visitor", "draft", answerRequest(flag)))
			claim := h.ok(h.eng.Claim(ctx(), "sam", "", "runner", "team", "I1.1"))
			grant, err := h.eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			h.clock.advance(2 * h.cfg.Lease)
			close := func(callCtx context.Context, actor string) (flow.Result, error) {
				if operation == "decline" {
					return h.eng.DeclineAction(callCtx, actor, "close", draft.ProposalID, "No")
				}
				return h.eng.WithdrawAction(callCtx, actor, "close", draft.ProposalID, "No")
			}
			before := h.eng.LastSeq()
			result, err := close(proposalAuth("intruder"), "intruder")
			h.wantForbiddenWrite(before, result, err)
			role, allowed := "addressee", "lee"
			if operation == "withdraw" {
				role, allowed = "proposer", "visitor"
			}
			if !strings.Contains(err.Error(), role) {
				t.Fatal(err)
			}
			result, err = close(flow.WithRunGrant(ctx(), grant), allowed)
			h.wantForbiddenWrite(before, result, err)
			proposalStatus(h, draft.ProposalID, "pending")
			h.ok(close(proposalAuth(allowed), allowed))
		})
	}
}

func TestMergeReadinessRefusesBeforeExternalVerification(t *testing.T) {
	h, id := autoHoldHarness(t)
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
	calls := 0
	h.cfg.SignIn = true
	h.cfg.ApprovalVerifier = approvalVerifierFunc(func(ctx context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
		calls++
		return verifiedApproval(ctx, scope)
	})
	h.eng = h.reload()
	pr := h.slice(id).PR
	before := h.eng.LastSeq()
	for _, actor := range []string{"visitor", "sam"} {
		result, err := h.eng.MergeReadiness(ctx(), actor, "", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, "")
		h.wantForbiddenWrite(before, result, err)
		if calls != 0 {
			t.Fatal("unauthorized request called the verifier")
		}
	}
	h.ok(h.eng.MergeReadiness(ctx(), "operator", "", id, pr.Repo, pr.Number, pr.HeadSHA, "", true, ""))
	if calls == 0 {
		t.Fatal("authorized request did not exercise external verification")
	}
}

func TestCollaboratorCrossWorkstreamWritesAndAddressedExceptions(t *testing.T) {
	h := permissionHarness(t)
	raised := h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "Which?", "sam"))
	flag := proposalData(t, raised.Events[0])["flag_id"].(string)
	req := adoption()
	req.Workstream = "team"
	commands := map[string]func() (flow.Result, error){
		"raise": func() (flow.Result, error) {
			return h.eng.RaiseFlag(ctx(), "lee", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "Which?", "lee")
		},
		"propose": func() (flow.Result, error) {
			return h.eng.ProposePlan(ctx(), "lee", "", "I2", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "lee")
		},
		"drop":   func() (flow.Result, error) { return h.eng.DropPlan(ctx(), "lee", "", "I2") },
		"answer": func() (flow.Result, error) { return h.eng.ResolveFlag(ctx(), "lee", "", flag, "JSON") },
		"adopt":  func() (flow.Result, error) { return h.eng.AdoptPR(ctx(), "lee", "", req) },
		"handoff": func() (flow.Result, error) {
			return h.eng.HandOffExpected(ctx(), "lee", "", "laptop", "cloud", "team", "", false, &flow.HandoffExpected{})
		},
		"owner":    func() (flow.Result, error) { return h.eng.SetOwner(ctx(), "lee", "", "I2", "sam") },
		"unassign": func() (flow.Result, error) { return h.eng.Unassign(ctx(), "lee", "", "I2") },
	}
	before := h.eng.LastSeq()
	for name, command := range commands {
		t.Run(name, func(t *testing.T) { r, err := command(); h.wantForbiddenWrite(before, r, err) })
	}
	addressed := h.ok(h.eng.RaiseFlag(ctx(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskDecide, "Addressed?", "lee"))
	h.ok(h.eng.ResolveFlag(ctx(), "lee", "", proposalData(t, addressed.Events[0])["flag_id"].(string), "JSON"))
	h.ok(h.eng.ResolveFlag(ctx(), "sam", "", flag, "JSON"))
	h.ok(h.eng.StartPlan(ctx(), "sam", "", "team", "I2"))
	h.ok(h.eng.ProposePlan(ctx(), "sam", "", "I2", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "lee"))
	h.ok(h.eng.ApprovePlan(ctx(), "lee", "", "I2", nil))
	h.ok(h.eng.SendBackPlan(ctx(), "lee", "", "I2", "More detail"))
	h.ok(h.eng.AdoptPR(ctx(), "sam", "", req))
}

func TestCollaboratorOwnHandoffTakeBackAndRevocation(t *testing.T) {
	h := permissionHarness(t)
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I2", "sam"))
	h.ok(h.eng.Assign(ctx(), "sam", "", "I2", "laptop"))
	expected := &flow.HandoffExpected{Items: []string{"I2"}}
	h.ok(h.eng.HandOffExpected(ctx(), "sam", "handoff", "laptop", "cloud", "team", "", false, expected))
	restore := &flow.TakeBackExpected{Items: []string{"I2"}}
	before := h.eng.LastSeq()
	r, err := h.eng.TakeBackExpected(ctx(), "lee", "", "H1", restore)
	h.wantForbiddenWrite(before, r, err)
	h.ok(h.eng.TakeBackExpected(ctx(), "sam", "", "H1", restore))
	h.ok(h.eng.HandOffExpected(ctx(), "sam", "handoff-again", "laptop", "cloud", "team", "", false, expected))
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
	before = h.eng.LastSeq()
	for _, key := range []string{"", "handoff-again"} {
		r, err = h.eng.HandOffExpected(ctx(), "sam", key, "laptop", "cloud", "team", "", false, expected)
		h.wantForbiddenWrite(before, r, err)
	}
	r, err = h.eng.TakeBackExpected(ctx(), "sam", "", "H2", restore)
	h.wantForbiddenWrite(before, r, err)
}

func TestSetOwnerIfRequiresRoleAndRefusesRunToken(t *testing.T) {
	h := permissionHarness(t)
	claim := h.ok(h.eng.Claim(ctx(), "sam", "", "runner", "team", "I1.1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	expected := "pat"
	before := h.eng.LastSeq()
	r, err := h.eng.SetOwnerIf(flow.WithRunGrant(ctx(), grant), "pat", "", "I2", "sam", &expected)
	h.wantForbiddenWrite(before, r, err)
	r, err = h.eng.SetOwnerIf(ctx(), "pat", "", "I2", "visitor", &expected)
	h.wantForbiddenWrite(before, r, err)
	h.ok(h.eng.SetOwnerIf(ctx(), "pat", "", "I2", "sam", &expected))
}

func TestCollaboratorDriverCannotApproveOwnHandPlan(t *testing.T) {
	h := driverHarness(t, true, "driver")
	h.driverIntake(driverItem())
	h.ok(h.eng.StartPlan(proposalAuth("planner"), "planner", "", "default", "I1"))
	if h.item("I1").Owner != "planner" {
		t.Fatal("collaborator did not become driver")
	}
	h.ok(h.eng.ProposePlan(proposalAuth("planner"), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "planner"))
	before := h.eng.LastSeq()
	r, err := h.eng.ApprovePlan(proposalAuth("planner"), "planner", "", "I1", nil)
	wantCode(t, err, flow.CodeConflict)
	if len(r.Events) != 0 || h.eng.LastSeq() != before {
		t.Fatal("self-approval changed the event log")
	}
	if !strings.Contains(err.Error(), "propos") {
		t.Fatal(err)
	}
}

func TestDecidePlanRequiresActiveItemOwner(t *testing.T) {
	h := amendHarness(t, false, false)
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
	h.cfg.SignIn = true
	h.eng = h.reload()
	revision := h.item("I1").DecisionRevision
	before := h.eng.LastSeq()
	for _, actor := range []string{"visitor", "operator", "approver"} {
		r, err := h.eng.DecidePlan(ctx(), actor, "", "I1", &revision, amendAnswer(2, "JSON"))
		h.wantForbiddenWrite(before, r, err)
	}
	h.ok(h.eng.DecidePlan(ctx(), "sam", "change", "I1", &revision, amendAnswer(2, "JSON")))
	h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "sam"))
	revision = h.item("I1").DecisionRevision
	before = h.eng.LastSeq()
	r, err := h.eng.DecidePlan(ctx(), "sam", "", "I1", &revision, amendAnswer(2, "XML"))
	h.wantForbiddenWrite(before, r, err)
}

func TestManualReleaseRequiresActiveOwnerOrReleaseAuthority(t *testing.T) {
	for _, actor := range []string{"sam", "approver", "operator"} {
		t.Run(actor, func(t *testing.T) {
			h := newHarness(t, nil)
			h.readyRelease(2)
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
			h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
			h.cfg.SignIn = true
			h.eng = h.reload()
			wait := h.releaseWaitRef()
			h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "sam"))
			before := h.eng.LastSeq()
			r, err := h.eng.ReleaseDoneIf(ctx(), "sam", "", "I1", &wait)
			h.wantForbiddenWrite(before, r, err)
			if actor == "sam" {
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
			}
			h.ok(h.eng.ReleaseDoneIf(ctx(), actor, "", "I1", &wait))
			h.wantDone("I1")
		})
	}
}

func TestReleaseSignoffRequiresActiveItemOwner(t *testing.T) {
	h := newHarness(t, nil)
	h.readyRelease(2)
	run := h.claimRelease("releaser", "I1")
	h.ok(h.eng.ReportRelease(ctx(), "releaser", "", run.RunID, released))
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
	h.cfg.SignIn = true
	h.eng = h.reload()
	flag := h.item("I1").ReleaseSignoff
	before := h.eng.LastSeq()
	for _, actor := range []string{"approver", "operator", "visitor"} {
		r, err := h.eng.ResolveFlag(ctx(), actor, "", flag, flow.SignoffAnswer)
		h.wantForbiddenWrite(before, r, err)
	}
	h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "sam"))
	before = h.eng.LastSeq()
	r, err := h.eng.ResolveFlag(ctx(), "sam", "", flag, flow.SignoffAnswer)
	h.wantForbiddenWrite(before, r, err)
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
	h.ok(h.eng.ResolveFlag(ctx(), "sam", "", flag, flow.SignoffAnswer))
	h.wantDone("I1")
}

func permissionSnapshot(t *testing.T, eng *flow.Engine) string {
	t.Helper()
	var snapshot []byte
	eng.View(func(st *flow.State) {
		var err error
		snapshot, err = json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
	})
	return string(snapshot)
}

func TestAutoMergeNamedApproverPermission(t *testing.T) {
	for _, actor := range []string{"rev", "sam", "lee", "approver", "cross-approver"} {
		t.Run(actor, func(t *testing.T) {
			h, id := namedApproverHoldHarness(t)
			readyHold(h, id)
			h.backlog(2)
			h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "planner", "", "I2"))
			h.workstream("other", flow.PartialLimits{})
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "other", "lee"))
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "other", "cross-approver"))
			h.cfg.SignIn = true
			h.eng = h.reload()
			h.clock.advance(2 * h.cfg.Lease)
			before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			r, err := h.eng.VetoAutoMerge(ctx(), actor, "veto", id, "Revise")
			h.wantForbiddenWrite(before, r, err)
			if !strings.Contains(err.Error(), "role") || snapshot != permissionSnapshot(t, h.eng) {
				t.Fatal("veto refusal changed state or omitted role", err)
			}
			h.ok(h.eng.VetoAutoMerge(ctx(), "operator", "", id, "Revise"))
			before, snapshot = h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			r, err = h.eng.ClearAutoMergeVeto(ctx(), actor, "clear", id)
			h.wantForbiddenWrite(before, r, err)
			if snapshot != permissionSnapshot(t, h.eng) {
				t.Fatal("clear refusal changed state")
			}
		})
	}
	for _, actor := range []string{"rev", "approver"} {
		t.Run(actor+" role revoked", func(t *testing.T) {
			h, id := namedApproverHoldHarness(t)
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", actor))
			h.cfg.SignIn = true
			h.eng = h.reload()
			h.ok(h.eng.VetoAutoMerge(ctx(), actor, "veto", id, "Revise"))
			h.ok(h.eng.ClearAutoMergeVeto(ctx(), actor, "clear", id))
			h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", actor))
			before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			r, err := h.eng.VetoAutoMerge(ctx(), actor, "veto", id, "Revise")
			h.wantForbiddenWrite(before, r, err)
			r, err = h.eng.ClearAutoMergeVeto(ctx(), actor, "clear", id)
			h.wantForbiddenWrite(before, r, err)
			if snapshot != permissionSnapshot(t, h.eng) {
				t.Fatal("revoked retry changed state")
			}
		})
	}
}

func TestPendingAmendApproverHasNoBaselineAuthority(t *testing.T) {
	for _, signIn := range []bool{false, true} {
		t.Run(map[bool]string{false: "auth off", true: "sign in"}[signIn], func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(2)
			h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
			h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", amendSpecs, exampleDecisions(), "approver"))
			revision := h.item("I1").ProposalRevision
			h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", nil, &revision, amendAnswer(2, "JSON")))
			claim, _ := claimAmend(h, "pat", "", "I1")
			h.ok(h.eng.ProposePlanForRun(ctx(), "pat", "", claim.RunID, "I1", amendPatch()))
			h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", amendPatch(), "sam"))
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "approver"))
			h.cfg.SignIn = signIn
			h.eng = h.reload()
			h.clock.advance(2 * h.cfg.Lease)
			before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			for _, command := range []func() (flow.Result, error){
				func() (flow.Result, error) { return h.eng.VetoAutoMerge(ctx(), "sam", "", "I1.1", "Revise") },
				func() (flow.Result, error) { return h.eng.ClearAutoMergeVeto(ctx(), "sam", "", "I1.1") },
				func() (flow.Result, error) { return h.eng.ReleaseDoneIf(ctx(), "sam", "", "I1", nil) },
			} {
				r, err := command()
				h.wantForbiddenWrite(before, r, err)
				if snapshot != permissionSnapshot(t, h.eng) {
					t.Fatal("amend approver refusal changed state")
				}
			}
			_, err := h.eng.VetoAutoMerge(ctx(), "approver", "", "I1.1", "Revise")
			wantCode(t, err, flow.CodeConflict)
			h.ok(h.eng.ClearAutoMergeVeto(ctx(), "approver", "", "I1.1"))
			_, err = h.eng.ReleaseDoneIf(ctx(), "approver", "", "I1", nil)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestAuthOffUnroledWritesReplayWithSignIn(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItem("I1", 2)
	claim := h.claim("runner")
	h.ok(h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "Working"))
	h.ok(h.eng.FlagRun(ctx(), "runner", "", claim.RunID, flow.AskAnswer, "Which format?", "visitor"))
	before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	original := h.eng
	h.cfg.SignIn = true
	h.eng = h.reload()
	identicalPermissionReplay(t, original, h.eng)
	loaded, err := h.store.Load(ctx())
	if err != nil || !reflect.DeepEqual(events, loaded) || h.eng.LastSeq() != before || snapshot != permissionSnapshot(t, h.eng) {
		t.Fatal("sign-in replay changed historical state or events", err)
	}
	r, err := h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "Working")
	h.wantForbiddenWrite(before, r, err)
	if snapshot != permissionSnapshot(t, h.eng) {
		t.Fatal("fresh unauthorized write changed replayed state")
	}
}

func namedApproverHoldHarness(t *testing.T) (*harness, string) {
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev", "cross-approver"}}}, "approver"))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", new(1)))
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.PRApprovedWith(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, "rev", "User", true))
	return h, id
}

func identicalPermissionReplay(t *testing.T, original, reloaded *flow.Engine) {
	t.Helper()
	original.View(func(before *flow.State) {
		reloaded.View(func(after *flow.State) {
			if !reflect.DeepEqual(before, after) {
				t.Fatal("complete replayed state differs, including internal history and accounting")
			}
		})
	})
}

func TestManualReleaseOwnerApproverRequiresActiveRole(t *testing.T) {
	for _, role := range []string{"unroled", "revoked"} {
		for _, command := range []string{"release-done", "release-done-if"} {
			t.Run(role+"/"+command, func(t *testing.T) {
				h := newHarness(t, nil)
				h.readyRelease(2)
				h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "approver"))
				if it := h.item("I1"); it.Owner != "approver" || it.Approver != it.Owner {
					t.Fatal("fixture needs matching owner and recorded approver", it)
				}
				if role == "revoked" {
					h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "approver"))
				}
				h.cfg.SignIn = true
				h.eng = h.reload()
				if role == "revoked" {
					h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "approver"))
				}
				h.ok(h.eng.ClaimRelease(ctx(), "operator", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"}))
				wait := h.releaseWaitRef()
				h.clock.advance(2 * h.cfg.Lease)
				before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
				original := h.reload()
				finish := func() (flow.Result, error) {
					if command == "release-done-if" {
						return h.eng.ReleaseDoneIf(ctx(), "approver", "finish", "I1", &wait)
					}
					return h.eng.ReleaseDone(ctx(), "approver", "finish", "I1")
				}
				r, err := finish()
				h.wantForbiddenWrite(before, r, err)
				if snapshot != permissionSnapshot(t, h.eng) || h.eng.Seen("finish") {
					t.Fatal("inactive owner changed state or consumed the request ID")
				}
				identicalPermissionReplay(t, original, h.eng)
			})
		}
	}
}

func TestClaimPermissionPreservesGitHubIdentity(t *testing.T) {
	for _, assigned := range []bool{false, true} {
		t.Run(map[bool]string{false: "unassigned", true: "assigned"}[assigned], func(t *testing.T) {
			h := permissionHarness(t)
			claim := h.eng.Claim
			if assigned {
				h.ok(h.eng.Assign(ctx(), "sam", "", "I1", "runner"))
				claim = h.eng.ClaimAssigned
			}
			for _, actor := range []string{"visitor", "lee"} {
				before := h.eng.LastSeq()
				result, err := claim(ctx(), actor, "", "runner", "team", "I1.1", "Example-Runner")
				if flow.CodeOf(err) != flow.CodeForbidden || len(result.Events) != 0 || h.eng.LastSeq() != before {
					t.Fatal(result, err)
				}
			}
			before := h.eng.LastSeq()
			result, err := claim(ctx(), "sam", "", "runner", "team", "I1.1", "REV")
			if flow.CodeOf(err) != flow.CodeInvalid || len(result.Events) != 0 || h.eng.LastSeq() != before {
				t.Fatal(result, err)
			}
			result = h.ok(claim(ctx(), "sam", "identity-claim", "runner", "team", "I1.1", "Example-Runner"))
			run, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatal(result)
			}
			h.eng = h.reload()
			claim = h.eng.Claim
			if assigned {
				claim = h.eng.ClaimAssigned
			}
			h.eng.View(func(st *flow.State) {
				if st.Runs[run.RunID].GitHubLogin != "example-runner" || st.Slices[run.SliceID].RunWindows[0].Login != "example-runner" {
					t.Fatal("claim identity was not preserved")
				}
			})
			h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
			before = h.eng.LastSeq()
			result, err = claim(ctx(), "sam", "identity-claim", "runner", "team", "I1.1", "Example-Runner")
			if flow.CodeOf(err) != flow.CodeForbidden || len(result.Events) != 0 || h.eng.LastSeq() != before {
				t.Fatal(result, err)
			}
		})
	}
}

func TestGitHubWritePermissionPreservesRunnerNotes(t *testing.T) {
	for _, changes := range []bool{false, true} {
		for _, local := range []bool{false, true} {
			t.Run(map[bool]string{false: "rework", true: "changes-requested"}[changes]+map[bool]string{false: "/operator", true: "/local"}[local], func(t *testing.T) {
				h := newHarness(t, nil)
				h.workstream("team", flow.PartialLimits{})
				h.backlogIn("team", "ACME-1")
				h.approvedItem("I1", 1)
				h.claim("runner")
				h.toReview("I1.1")
				h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "team", "sam"))
				h.cfg.SignIn = true
				h.eng = h.reload()
				feedback := []flow.ReviewComment{{ID: "review", Kind: "thread", Author: "rev", Text: "Please clarify"}}
				notes := []flow.ReviewComment{{ID: "self", Kind: "conversation", Author: "runner", Text: "Earlier explanation"}}
				write := func(c context.Context, actor string, entries []flow.ReviewComment) (flow.Result, error) {
					if changes {
						return h.eng.PRChangesRequestedWith(c, actor, "", "I1.1", "rev", feedback, flow.ReviewOverflow{}, entries)
					}
					return h.eng.ReviewReworkWith(c, actor, "", "I1.1", "sha-I1.1", "comments", "rev", feedback, flow.ReviewOverflow{}, entries)
				}
				for _, actor := range []string{"sam", "visitor"} {
					before := h.eng.LastSeq()
					result, err := write(ctx(), actor, notes)
					if flow.CodeOf(err) != flow.CodeForbidden || len(result.Events) != 0 || h.eng.LastSeq() != before {
						t.Fatal(result, err)
					}
				}
				c, actor := ctx(), "operator"
				if local {
					c, actor = flow.WithLocalLoop(c), "service"
				}
				before := h.eng.LastSeq()
				result, err := write(c, actor, []flow.ReviewComment{{ID: "invalid", Kind: "invalid"}})
				if flow.CodeOf(err) != flow.CodeInvalid || len(result.Events) != 0 || h.eng.LastSeq() != before {
					t.Fatal(result, err)
				}
				h.ok(write(c, actor, notes))
				h.eng = h.reload()
				result = h.ok(h.eng.Claim(ctx(), "sam", "", "runner", "team", "I1.1"))
				run, _ := flow.ClaimFrom(result)
				if history := h.history(run.RunID); !reflect.DeepEqual(history.RunnerNotes, notes) || !reflect.DeepEqual(history.ReviewComments, feedback) {
					t.Fatal(history)
				}
			})
		}
	}
}

func TestReviewReportingPermissionBeforeHousekeepingAndReplay(t *testing.T) {
	for _, command := range []string{"review-approvals", "approval-withdrawn"} {
		for _, local := range []bool{false, true} {
			t.Run(command+map[bool]string{false: "/operator", true: "/local"}[local], func(t *testing.T) {
				h := newHarness(t, nil)
				h.workstream("team", flow.PartialLimits{})
				h.workstream("other", flow.PartialLimits{})
				h.backlogIn("team", "ACME-1", "ACME-2")
				h.approvedItem("I1", 1)
				h.claim("runner")
				h.toReview("I1.1")
				if command == "approval-withdrawn" {
					h.ok(h.eng.PRApproved(ctx(), "github", "", "I1.1", "sha-I1.1", "rev"))
				}
				h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "team", "sam"))
				h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "other", "lee"))
				claim := h.ok(h.eng.ClaimPlan(ctx(), "sam", "", "planner", "team", "I2"))
				grant, err := h.eng.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				sl := h.slice("I1.1")
				write := func(c context.Context, actor, key, decision string) (flow.Result, error) {
					if command == "review-approvals" {
						return h.eng.PRApprovalsRecorded(c, actor, key, flow.PRApprovals{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, Approvals: []string{" Rev ", "rev"}, ReviewDecision: decision})
					}
					return h.eng.PRApprovalWithdrawn(c, actor, key, sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, sl.Version, &decision)
				}
				h.cfg.SignIn = true
				h.eng = h.reload()
				h.clock.advance(2 * h.cfg.Lease)
				before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
				for _, actor := range []string{"visitor", "sam", "lee", "pat"} {
					r, err := write(ctx(), actor, "write", "REVIEW_REQUIRED")
					h.wantForbiddenWrite(before, r, err)
					if !strings.Contains(err.Error(), "operator") {
						t.Fatal(err)
					}
				}
				r, err := write(flow.WithRunGrant(flow.WithLocalLoop(ctx()), grant), "operator", "write", "REVIEW_REQUIRED")
				h.wantForbiddenWrite(before, r, err)
				if snapshot != permissionSnapshot(t, h.eng) {
					t.Fatal("denial changed state or expired a lease")
				}
				c, actor := ctx(), "operator"
				if local {
					c, actor = flow.WithLocalLoop(c), "service"
				}
				_, err = write(c, actor, "invalid", "APPROVED")
				wantCode(t, err, flow.CodeInvalid)
				r = h.ok(write(c, actor, "write", "REVIEW_REQUIRED"))
				if len(r.Events) == 0 {
					t.Fatal("authorized reporting wrote no events")
				}
				if r = h.ok(write(c, actor, "write", "REVIEW_REQUIRED")); !r.Duplicate {
					t.Fatal("authorized retry did not replay")
				}
				original := h.eng
				h.cfg.Operators = nil
				h.eng = h.reload()
				identicalPermissionReplay(t, original, h.eng)
				before, snapshot = h.eng.LastSeq(), permissionSnapshot(t, h.eng)
				r, err = write(ctx(), actor, "write", "REVIEW_REQUIRED")
				h.wantForbiddenWrite(before, r, err)
				if snapshot != permissionSnapshot(t, h.eng) {
					t.Fatal("revoked replay changed state")
				}
				h.eng.View(func(st *flow.State) {
					got := st.Slices[sl.ID]
					if got.Status != flow.SliceInReview {
						t.Fatal(got)
					}
					if command == "review-approvals" && !reflect.DeepEqual(got.PR.Approvals, []string{"rev"}) {
						t.Fatal(got.PR)
					}
					if command == "approval-withdrawn" && (got.PR.ApprovedSHA != "" || st.Items[sl.ItemID].HoldsRelease) {
						t.Fatal("withdrawal retained approval or Release slot")
					}
				})
			})
		}
	}
}

func TestReviewApprovalPermissionsBeforeVerifier(t *testing.T) {
	for _, command := range []string{"approve", "rework-fixed"} {
		for _, decision := range []*string{nil, new("APPROVED"), new("REVIEW_REQUIRED")} {
			name := "omitted"
			if decision != nil {
				name = *decision
			}
			t.Run(command+"/"+name, func(t *testing.T) {
				h, id := autoHoldHarness(t)
				event := ""
				if command == "approve" {
					h.ok(h.eng.VetoAutoMerge(ctx(), "pat", "", id, "Revise"))
				} else {
					event = queueApprovalRework(h, id, "rework")
				}
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
				calls := 0
				h.cfg.SignIn = true
				h.cfg.ApprovalVerifier = approvalVerifierFunc(func(c context.Context, scope flow.ApprovalScope) (flow.ApprovalEvidence, error) {
					calls++
					return verifiedApproval(c, scope)
				})
				h.eng = h.reload()
				pr := h.slice(id).PR
				before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
				for _, actor := range []string{"visitor", "sam"} {
					var r flow.Result
					var err error
					if command == "approve" {
						r, err = h.eng.PRApprovedWith(ctx(), actor, "", id, pr.HeadSHA, "rev", "User", true, decision)
					} else {
						r, err = h.eng.ReworkFixedWith(ctx(), actor, "", id, pr.Repo, pr.Number, pr.HeadSHA, "", event, decision)
					}
					h.wantForbiddenWrite(before, r, err)
				}
				if calls != 0 || snapshot != permissionSnapshot(t, h.eng) {
					t.Fatal("unauthorized request verified approval or changed state", calls)
				}
			})
		}
	}
}

func failedReleasePermissionHarness(t *testing.T) (*harness, string, flow.RunGrant) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}, "approver"))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", new(2)))
	merged := h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", merged, "rev"))
	run := h.claimRelease("runner", "I1")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	flag := h.item("I1").ReleaseFailure
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "pat"))
	h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "sam"))
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"manager"}}))
	h.workstream("other", flow.PartialLimits{})
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "other", "lee"))
	h.backlogIn("other", "ACME-2")
	claim := h.ok(h.eng.ClaimPlan(ctx(), "lee", "", "planner", "other", "I2"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	h.cfg.SignIn = true
	h.eng = h.reload()
	return h, flag, grant
}

func TestFailedReleaseChoicePermissions(t *testing.T) {
	for _, command := range []string{"release-fix", flow.ReleaseChoiceFixForward, flow.ReleaseChoiceReleaseDone, flow.ReleaseChoiceDrop} {
		t.Run(command, func(t *testing.T) {
			h, flag, grant := failedReleasePermissionHarness(t)
			write := func(c context.Context, actor, key string) (flow.Result, error) {
				if command == "release-fix" {
					return h.eng.FixForward(c, actor, key, "I1", "Patch the failure")
				}
				return h.eng.ResolveReleaseFailure(c, actor, key, flag, command, "Patch the failure")
			}
			h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "pat"))
			h.clock.advance(2 * h.cfg.Lease)
			before, snapshot := h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			for _, actor := range []string{"visitor", "sam", "lee", "manager", "pat"} {
				for _, c := range []context.Context{ctx(), flow.WithLocalLoop(ctx())} {
					r, err := write(c, actor, "choose")
					h.wantForbiddenWrite(before, r, err)
					if !strings.Contains(err.Error(), "role") {
						t.Fatal("refusal omitted required authority", err)
					}
				}
			}
			r, err := write(flow.WithRunGrant(ctx(), grant), "operator", "choose")
			h.wantForbiddenWrite(before, r, err)
			for _, id := range []string{flag, "missing"} {
				r, err = h.eng.ResolveReleaseFailure(flow.WithRunGrant(ctx(), grant), "operator", "", id, command, "Patch")
				h.wantForbiddenWrite(before, r, err)
			}
			if snapshot != permissionSnapshot(t, h.eng) || h.eng.Seen("choose") {
				t.Fatal("refusal changed state, expired a lease or consumed a request ID")
			}
			h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "pat"))
			h.ok(write(ctx(), "pat", "choose"))
			if !h.ok(write(ctx(), "pat", "choose")).Duplicate {
				t.Fatal("authorized retry did not replay")
			}
			h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "pat"))
			before, snapshot = h.eng.LastSeq(), permissionSnapshot(t, h.eng)
			r, err = write(ctx(), "pat", "choose")
			h.wantForbiddenWrite(before, r, err)
			if snapshot != permissionSnapshot(t, h.eng) {
				t.Fatal("revoked retry changed state")
			}
			identicalPermissionReplay(t, h.eng, h.reload())
		})
		for _, actor := range []string{"pat", "approver", "operator"} {
			t.Run(command+"/allowed/"+actor, func(t *testing.T) {
				h, flag, _ := failedReleasePermissionHarness(t)
				var r flow.Result
				var err error
				if command == "release-fix" {
					r, err = h.eng.FixForward(ctx(), actor, "choose", "I1", "Patch the failure")
				} else {
					r, err = h.eng.ResolveReleaseFailure(ctx(), actor, "choose", flag, command, "Patch the failure")
				}
				h.ok(r, err)
				if len(r.Events) == 0 {
					t.Fatal("authorized choice wrote no events")
				}
				identicalPermissionReplay(t, h.eng, h.reload())
			})
		}
	}
}

func TestUnroledFailedReleaseOwnerCanRunAgain(t *testing.T) {
	h, flag, _ := failedReleasePermissionHarness(t)
	h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "pat"))
	h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceRunAgain, "Try again"))
	if it := h.item("I1"); it.Status != flow.ItemReleasing || it.ReleaseFailure != "" || !it.HoldsRelease {
		t.Fatal(it)
	}
}

func TestRoleHoldersSnapshotMatchesCurrentAuthority(t *testing.T) {
	h := permissionHarness(t)
	check := func() {
		t.Helper()
		snapshot := h.eng.RoleHolders()
		for _, actor := range []string{"pat", "operator", "sam", "lee", "visitor", ""} {
			if snapshot[actor] != h.eng.HasAnyRole(actor) {
				t.Fatalf("snapshot disagrees with current role for %q", actor)
			}
		}
		delete(snapshot, "sam")
		if h.eng.HasAnyRole("sam") && !h.eng.RoleHolders()["sam"] {
			t.Fatal("snapshot aliases engine state")
		}
	}
	check()
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "other", "sam"))
	check()
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "other", ""))
	check()
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "team", "sam"))
	check()
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "other"))
	check()
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "team", "sam"))
	h.cfg.ServiceActors = map[string]bool{"sam": true}
	h.eng = h.reload()
	check()
	h.cfg.ServiceActors = nil
	h.cfg.SafeIdentity = func(actor string) bool { return actor != "sam" }
	h.eng = h.reload()
	check()
}
