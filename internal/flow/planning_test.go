package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPlanningClaimFenceAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", Intent: "Save records", Criteria: []string{"Records exported"}}}))
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"Acme/App"}))
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "claim", "laptop", "", "")))
	if !ok || claim.ItemID != "I1" || claim.Stage != "plan" || !claim.LeaseUntil.Equal(h.clock.now.Add(h.cfg.Lease)) {
		t.Fatal(claim)
	}
	_, err := h.eng.ClaimPlan(ctx(), "other", "", "other", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	h.eng.View(func(s *flow.State) {
		if s.Usage().Plan != 1 || s.Usage().Execute != 0 {
			t.Fatal(s.Usage())
		}
	})
	h.clock.advance(h.cfg.Lease)
	second, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	if !ok || second.RunID == claim.RunID {
		t.Fatal(second)
	}
	specs := []flow.SliceSpec{{Title: "Export records", Repo: "acme/app", Notes: "Use the existing exporter", Criteria: []string{"Records exported"}}}
	_, err = h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", specs)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ProposePlanForRun(ctx(), "planner", "", second.RunID, "I1", []flow.SliceSpec{{Title: "wrong", Repo: "acme/other"}})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", second.RunID, "I1", specs))
	_, err = h.eng.ApprovePlan(ctx(), "planner", "", "I1", nil, nil)
	wantCode(t, err, flow.CodeConflict)
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if s.Runs[second.RunID].ClosedReason != flow.CloseProposed || s.Items["I1"].ProposalRun != second.RunID || len(s.Inbox("pat")) != 1 || s.Runs[second.RunID].PlanHistory.Reason != flow.ResumeLeaseExpired {
			t.Fatal(s.Items["I1"], s.Runs[second.RunID])
		}
	})
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
	h.eng.View(func(s *flow.State) {
		if s.Slices["I1.1"].Notes != specs[0].Notes || s.Items["I1"].Criteria[0] != "Records exported" {
			t.Fatal(s.Slices["I1.1"])
		}
	})
	if got := h.claim("laptop"); got.RunID != "R3" {
		t.Fatal(got)
	}
}

func TestPlanningAskDropAndParking(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
	h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
	_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "CSV", ""))
	claim, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
	h.eng.View(func(s *flow.State) {
		history := s.Runs[claim.RunID].PlanHistory
		if history.Reason != flow.ResumeAnswered || len(history.Asks) != 1 || history.Asks[0].Answer != "CSV" {
			t.Fatal(history)
		}
	})
	h.ok(h.eng.ReleaseRun(ctx(), "planner", "", claim.RunID))
	h.clock.advance(h.cfg.StallTimeout)
	h.ok(h.eng.Tick(ctx()))
	h.eng.View(func(s *flow.State) {
		if s.Items["I1"].Status != flow.ItemReady || s.Usage().Plan != 0 {
			t.Fatal(s.Items["I1"])
		}
	})
}

func TestPlanningReclaimConsumesResumeReason(t *testing.T) {
	for _, outcome := range []string{"ask", "approve"} {
		t.Run(outcome, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			first, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
			h.ok(h.eng.ReleaseRun(ctx(), "planner", "", first.RunID))
			second, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
			if outcome == "ask" {
				h.ok(h.eng.FlagRun(ctx(), "planner", "", second.RunID, flow.AskAnswer, "Which format?", ""))
			} else {
				h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", second.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
			}
			for _, eng := range []*flow.Engine{h.eng, h.reload()} {
				eng.View(func(s *flow.State) {
					if reason := s.Items["I1"].PlanResume; reason != "" {
						t.Errorf("item still has resume reason %q after %s", reason, outcome)
					}
					if history, ok := s.PlanHistoryOf(second.RunID); !ok || history.Reason != flow.ResumeDropped || history.PreviousRun != first.RunID {
						t.Errorf("reclaimed run history = %+v", history)
					}
				})
			}
		})
	}
}

func TestPlanningExistingSlotsAndCapacity(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Plan = 1 })
	h.backlog(2)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: intp(0)}))
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
	if !ok || claim.ItemID != "I1" || h.usage().Plan != 1 {
		t.Fatal(claim, h.usage())
	}
	_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I2")
	wantCode(t, err, flow.CodeNoCapacity)
	h.clock.advance(time.Minute)
	h.ok(h.eng.Heartbeat(ctx(), "planner", "", claim.RunID, "working"))
	h.eng.View(func(s *flow.State) {
		if !s.Runs[claim.RunID].LeaseUntil.Equal(h.clock.Now().Add(h.cfg.Lease)) {
			t.Fatal(s.Runs[claim.RunID])
		}
	})
	_, err = h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")
	wantCode(t, err, flow.CodeConflict)
}

func TestPlanningSkipsPreplannedAndPRItems(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Already planned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Existing PR", Owner: "pat", PRs: []string{"acme/app#12"}},
		{Ref: "ACME-3", Title: "Plan this", Owner: "pat"},
	}))
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
	if !ok || claim.ItemID != "I3" {
		t.Fatal(claim)
	}
	_, err := h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoWork)
	if !strings.Contains(err.Error(), "I3") || !strings.Contains(err.Error(), claim.RunID) {
		t.Fatal(err)
	}
}

func TestPlanningSupersededByHandProposalOrDrop(t *testing.T) {
	for _, action := range []string{"propose", "drop"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
			if action == "propose" {
				h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", []flow.SliceSpec{{Title: "Hand plan", Repo: "acme/app"}}, ""))
			} else {
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
			}
			h.eng = h.reload()
			h.eng.View(func(s *flow.State) {
				if s.Runs[claim.RunID].ClosedReason != flow.CloseSuperseded || s.Items["I1"].PlanRunID != "" || s.Items["I1"].ProposalRun != "" {
					t.Fatal(s.Runs[claim.RunID], s.Items["I1"])
				}
			})
			_, err := h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Late", Repo: "acme/app"}})
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestPlanningRunRejectsWrongOperations(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.approvedItem("I2", 1)
	slice := h.claim("laptop")
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	_, err := h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.Submit(ctx(), "planner", "", claim.RunID, "example/branch")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ProposePlanForRun(ctx(), "planner", "", slice.RunID, "", []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}})
	wantCode(t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), "is not a planning run") || strings.Contains(err.Error(), "for item") {
		t.Fatal(err)
	}
}

func TestPlanningExpiredLeaseAndTimedOutAskPark(t *testing.T) {
	for _, mode := range []string{"lease", "ask"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(2)
			h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
			claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
			want := flow.ResumeLeaseExpired
			if mode == "ask" {
				h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
				h.clock.advance(h.cfg.AskTimeout)
				want = flow.ResumeAskTimedOut
			} else {
				h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
			}
			h.ok(h.eng.Tick(ctx()))
			h.eng = h.reload()
			if item := h.item("I1"); item.Status != flow.ItemReady || item.PlanResume != want || !item.PlanStalledAt.IsZero() {
				t.Fatal(item)
			}
			if item := h.item("I2"); item.Status != flow.ItemPlanning || h.usage().Plan != 1 {
				t.Fatal(item, h.usage())
			}
			resumed, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
			h.eng.View(func(s *flow.State) {
				if history, ok := s.PlanHistoryOf(resumed.RunID); !ok || history.Reason != want || history.PreviousRun != claim.RunID {
					t.Fatal(history)
				}
			})
		})
	}
}

func TestPlanningProposalClearsStallAndApprovalDoesNotResume(t *testing.T) {
	for _, end := range []string{"approve", "drop", "replace"} {
		t.Run(end, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "")))
			h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
			h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "CSV", ""))
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, ""))
			if !h.item("I1").PlanStalledAt.IsZero() {
				t.Fatal(h.item("I1"))
			}
			switch end {
			case "approve":
				h.ok(h.eng.ApprovePlan(ctx(), "sam", "", "I1", nil, nil))
			case "drop":
				h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
			case "replace":
				h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, ""))
			}
			h.eng = h.reload()
			if end == "approve" && h.item("I1").PlanResume != "" {
				t.Fatal(h.item("I1"))
			}
			if !h.item("I1").PlanStalledAt.IsZero() {
				t.Fatal(h.item("I1"))
			}
		})
	}
}

func TestPlanningTransitionsAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	h.ok(h.eng.ReleaseRun(ctx(), "planner", "", claim.RunID))
	claim, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	h.ok(h.eng.FlagRun(ctx(), "planner", "", claim.RunID, flow.AskAnswer, "Format?", ""))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "CSV", ""))
	claim, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", specs))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
	claim, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I2")))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I2", specs, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I2", nil, nil))
	h.claim("laptop")
	transitions, _ := h.eng.Transitions("default", 0, 100)
	var names []string
	for _, tr := range transitions {
		names = append(names, tr.Transition)
		if strings.HasPrefix(tr.Transition, "plan_") {
			if tr.SliceID != "" || (tr.Transition == "plan_claimed" && tr.Runner != "laptop") {
				t.Fatal(tr)
			}
		}
	}
	want := []string{"planning", "plan_claimed", "plan_stalled", "plan_claimed", "plan_flagged", "asked", "answered", "plan_claimed", "plan_proposed", "asked", "answered", "executing", "planning", "plan_claimed", "plan_superseded", "asked", "answered", "executing", "claimed"}
	if !reflect.DeepEqual(names, want) {
		t.Fatal(names)
	}
	replayed, _ := h.reload().Transitions("default", 0, 100)
	if !reflect.DeepEqual(transitions, replayed) {
		t.Fatal(replayed)
	}
}

func TestPlanningLegacyLogReplay(t *testing.T) {
	h := newHarness(t, nil)
	_, err := h.store.Append(ctx(), []flow.Event{
		{ID: "add", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","ref":"ACME-1","title":"Export","owner":"pat","predicted_tier":1,"rank":1}`)},
		{ID: "start", Type: flow.EvPlanStarted, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1"}`)},
		{ID: "proposal", Type: flow.EvPlanProposed, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","slices":[{"title":"Export","repo":"acme/app"}],"approver":"pat"}`)},
		{ID: "approve", Type: flow.EvPlanApproved, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I1","confirmed_tier":1,"slice_ids":["I1.1"]}`)},
		{ID: "claim", Type: flow.EvSliceClaimed, At: h.clock.Now(), Actor: "runner", Data: json.RawMessage(`{"run_id":"R1","slice_id":"I1.1","runner_id":"laptop","run_as":"svc-example","lease_until":"2026-11-29T12:00:00Z","takes_execute":true,"takes_review":true}`)},
		{ID: "add-2", Type: flow.EvItemAdded, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I2","ref":"ACME-2","title":"Import","owner":"pat","predicted_tier":1,"rank":2}`)},
		{ID: "start-2", Type: flow.EvPlanStarted, At: h.clock.Now(), Actor: "pat", Data: json.RawMessage(`{"item_id":"I2"}`)},
		{ID: "claim-2", Type: flow.EvPlanClaimed, At: h.clock.Now(), Actor: "runner", Data: json.RawMessage(`{"run_id":"R2","item_id":"I2","runner_id":"laptop","workstream":"default","run_as":"svc-example","lease_until":"2026-11-29T12:00:00Z"}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		it, sl, run := s.Items["I1"], s.Slices["I1.1"], s.Runs["R1"]
		if it.Status != flow.ItemExecuting || it.ProposalRun != "" || it.LastPlanRunID != "" || len(it.Criteria) != 0 || sl.Status != flow.SliceRunning || sl.Notes != "" || run.Stage != "" || run.ItemID != "" {
			t.Fatal(it, sl, run)
		}
		for _, id := range []string{"R1", "R2"} {
			if r := s.Runs[id]; r.AssignedBy != "" || r.AssignedTo != "" || r.RunAs != "svc-example" {
				t.Fatalf("legacy claim identity changed: %+v", r)
			}
		}
	})
	_, err = h.eng.RunGrant("mrt_R1_" + strings.Repeat("a", 43))
	wantCode(t, err, flow.CodeUnauthenticated)
	trs, _ := h.eng.Transitions("default", 0, 100)
	var names []string
	for _, tr := range trs {
		names = append(names, tr.Transition)
	}
	if !reflect.DeepEqual(names, []string{"planning", "executing", "claimed", "planning", "plan_claimed"}) {
		t.Fatal(names)
	}
}

func TestPlanningOwnerApprovesOwnRunProposal(t *testing.T) {
	for _, mode := range []string{"signed in", "no sign-in", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			ownerCtx := ctx()
			if mode == "signed in" {
				ownerCtx = flow.WithAuth(ownerCtx, "https://login.example.com", "pat-id")
			}
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}, {Title: "Verify", Repo: "acme/app", After: []int{1}}}
			wantRunner := "laptop"
			if mode == "legacy" {
				wantRunner = ""
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
				if _, err := h.store.Append(ctx(), []flow.Event{
					{ID: "claim", Type: flow.EvPlanClaimed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"run_id":"R1","item_id":"I1","runner_id":"laptop","workstream":"default","lease_until":"2026-11-29T12:00:00Z"}`)},
					{ID: "close", Type: flow.EvRunClosed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"run_id":"R1","reason":"proposed"}`)},
					{ID: "proposal", Type: flow.EvPlanProposed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"run_id":"R1","item_id":"I1","slices":[{"title":"Export","repo":"acme/app"},{"title":"Verify","repo":"acme/app","after":[1]}],"approver":"pat"}`)},
					{ID: "ask", Type: flow.EvFlagRaised, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"flag_id":"F1","subject":{"kind":"item","id":"I1"},"ask":"approve","owner":"pat"}`)},
				}); err != nil {
					t.Fatal(err)
				}
				h.eng = h.reload()
			} else {
				result := h.ok(h.eng.ClaimPlan(ownerCtx, "pat", "claim", "laptop", "", "I1"))
				grant, err := h.eng.RunGrant(result.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), grant), "pat", "propose", grant.RunID, "I1", specs))
			}
			for _, eng := range []*flow.Engine{h.eng, h.reload()} {
				eng.View(func(s *flow.State) {
					item, run, asks := s.Items["I1"], s.Runs["R1"], s.Inbox("pat")
					if item.ProposedBy != "pat" || item.ProposalRun != run.ID || item.ProposalRunner != wantRunner || len(s.Slices) != 0 ||
						!run.Closed || run.ClosedReason != flow.CloseProposed || len(asks) != 1 || asks[0].Ask != flow.AskApprove || asks[0].Owner != "pat" {
						t.Fatal("expected an owner ask and no slices after proposal")
					}
				})
				_, err := eng.ApprovePlan(ctx(), "sam", "", "I1", nil, nil)
				wantCode(t, err, flow.CodeConflict)
			}
			h.eng = h.reload()
			transitions, _ := h.eng.Transitions("default", 0, 0)
			var proposed int
			for _, transition := range transitions {
				if transition.Transition == "plan_proposed" {
					proposed++
					if transition.Runner != "laptop" {
						t.Fatal("plan proposal transition lost runner attribution")
					}
				}
			}
			if proposed != 1 {
				t.Fatalf("expected one plan proposal transition, got %d", proposed)
			}
			h.ok(h.eng.ApprovePlan(ownerCtx, "pat", "approve", "I1", intp(3), nil))
			h.eng.View(func(s *flow.State) {
				if s.Items["I1"].ConfirmedTier != 3 || s.Items["I1"].ProposalRunner != "" || !reflect.DeepEqual(s.Slices["I1.2"].After, []string{"I1.1"}) || len(s.Inbox("pat")) != 0 {
					t.Fatal("approval did not confirm tier, preserve dependencies and resolve the ask")
				}
			})
		})
	}
}

func TestPlanningNonClaimantCannotProposeThroughRun(t *testing.T) {
	for _, signedIn := range []bool{false, true} {
		mode := "no sign-in"
		if signedIn {
			mode = "signed in"
		}
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			claimCtx, ownerCtx := ctx(), ctx()
			if signedIn {
				claimCtx = flow.WithAuth(claimCtx, "https://login.example.com", "sam-id")
				ownerCtx = flow.WithAuth(ownerCtx, "https://login.example.com", "pat-id")
			}
			result := h.ok(h.eng.ClaimPlan(claimCtx, "sam", "claim", "laptop", "", "I1"))
			claim, _ := flow.PlanClaimFrom(result)
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			before := h.eng.LastSeq()
			_, err := h.eng.ProposePlanForRun(ownerCtx, "pat", "propose", claim.RunID, "I1", specs)
			wantCode(t, err, flow.CodeForbidden)
			h.eng.View(func(s *flow.State) {
				if s.Runs[claim.RunID].Closed || len(s.Inbox("pat")) != 0 {
					t.Fatal("refused proposal changed the run or inbox")
				}
			})
			if h.eng.LastSeq() != before {
				t.Fatal("refused proposal recorded events")
			}
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), grant), "sam", "propose", claim.RunID, "I1", specs))
			h.ok(h.eng.ApprovePlan(ownerCtx, "pat", "approve", "I1", nil, nil))
		})
	}
}

func TestPlanningUnverifiedClaimantProposal(t *testing.T) {
	for _, test := range []struct{ claimant, approver, refused string }{
		{"pat", "sam", "pat"}, {"planner", "pat", "sam"},
	} {
		t.Run(test.claimant, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), test.claimant, "", "laptop", "", "I1")))
			result := h.ok(h.eng.ProposePlanForRun(ctx(), test.claimant, "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
			if !strings.Contains(string(result.Events[1].Data), `"source":"claimant"`) {
				t.Fatal("proposal did not record unverified provenance")
			}
			h.eng = h.reload()
			if item := h.item("I1"); item.ProposalRunner != "" || item.ProposedBy != test.claimant {
				t.Fatal("unverified proposal has incorrect attribution")
			}
			_, err := h.eng.ApprovePlan(ctx(), test.refused, "", "I1", nil, nil)
			wantCode(t, err, flow.CodeConflict)
			h.ok(h.eng.ApprovePlan(ctx(), test.approver, "", "I1", nil, nil))
		})
	}
}

func TestPlanningRunGrantCannotApprove(t *testing.T) {
	for _, mode := range []string{"live", "closed", "expired", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			result := h.ok(h.eng.ClaimPlan(ctx(), "pat", "claim", "laptop", "", "I1"))
			claim, _ := flow.PlanClaimFrom(result)
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(ctx(), grant)
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			switch mode {
			case "closed":
				h.ok(h.eng.ProposePlanForRun(scoped, "pat", "propose", claim.RunID, "I1", specs))
			case "expired":
				h.clock.advance(h.cfg.Lease)
			case "replaced":
				h.ok(h.eng.ClaimPlan(ctx(), "pat", "claim", "laptop", "", "I1"))
			}
			before := len(h.eng.EventsAfter(0, 100))
			_, err = h.eng.ApprovePlan(scoped, "pat", "approve", "I1", nil, nil)
			wantCode(t, err, flow.CodeForbidden)
			if len(h.eng.EventsAfter(0, 100)) != before {
				t.Fatal("run-scoped approval recorded events")
			}
			if mode == "live" {
				_, err = h.eng.RunGrant("mrt_invalid")
				wantCode(t, err, flow.CodeUnauthenticated)
				h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "pat", Slices: specs}}))
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I2"))
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "other-approval", "I2", nil, nil))
				replay, err := h.eng.ApprovePlan(scoped, "pat", "other-approval", "I2", nil, nil)
				wantCode(t, err, flow.CodeForbidden)
				if replay.Duplicate || len(replay.Events) != 0 {
					t.Fatal("live grant replayed an owner's approval")
				}
			}
			if mode == "expired" {
				h.ok(h.eng.Tick(ctx()))
				_, err = h.eng.ApprovePlan(scoped, "pat", "approve", "I1", nil, nil)
				wantCode(t, err, flow.CodeForbidden)
			}
			if mode != "closed" {
				h.ok(h.eng.ProposePlan(ctx(), "sam", "propose", "I1", specs, ""))
			}
			h.ok(h.eng.ApprovePlan(ctx(), "pat", "approve", "I1", nil, nil))
			if replay, err := h.eng.ApprovePlan(scoped, "pat", "approve", "I1", nil, nil); err == nil || replay.Duplicate || len(replay.Events) != 0 {
				t.Fatal("run grant replayed an owner's approval")
			}
		})
	}
}

func TestPlanningHandProposerCannotSelfApprove(t *testing.T) {
	for _, source := range []string{"none", "run", "backlog replacement", "authored", "legacy hand", "legacy backlog", "legacy backlog random IDs", "legacy separate requests"} {
		t.Run(source, func(t *testing.T) {
			h := newHarness(t, nil)
			specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
			item := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"}
			legacyBacklog := strings.HasPrefix(source, "legacy backlog")
			if source == "backlog replacement" || source == "authored" || legacyBacklog || source == "legacy separate requests" {
				item.Slices = specs
			}
			h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "", []flow.BacklogItem{item}))
			if strings.HasPrefix(source, "legacy") {
				startID, proposalID := "start/0", "start/1"
				if source == "legacy separate requests" {
					proposalID = "propose/0"
				} else if source == "legacy backlog random IDs" {
					startID, proposalID = "26d80098ba2e6542424f3ac0", "cd97afe97b7e1175e90cc796"
				}
				if _, err := h.store.Append(ctx(), []flow.Event{
					{ID: startID, Type: flow.EvPlanStarted, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1"}`)},
					{ID: proposalID, Type: flow.EvPlanProposed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"item_id":"I1","slices":[{"title":"Export","repo":"acme/app"}],"approver":"pat"}`)},
				}); err != nil {
					t.Fatal(err)
				}
			} else if source == "run" {
				claim := h.ok(h.eng.ClaimPlan(ctx(), "pat", "", "laptop", "", "I1"))
				grant, err := h.eng.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				h.ok(h.eng.ProposePlanForRun(flow.WithRunGrant(ctx(), grant), "pat", "", grant.RunID, "I1", specs))
			} else {
				h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
			}
			if !strings.HasPrefix(source, "legacy") && source != "authored" {
				h.ok(h.eng.ProposePlan(ctx(), "pat", "hand", "I1", specs, ""))
			}
			h.eng = h.reload()
			if item := h.item("I1"); item.ProposedBy != "" || item.ProposalRun != "" || item.ProposalRunner != "" {
				t.Fatal("hand or authored proposal has public run attribution")
			}
			if source == "authored" || legacyBacklog {
				h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil))
				return
			}
			_, err := h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil, nil)
			wantCode(t, err, flow.CodeConflict)
			h.ok(h.eng.ApprovePlan(ctx(), "sam", "", "I1", nil, nil))
		})
	}
}

func TestPlanningIntakeCriteriaAndNotesValidation(t *testing.T) {
	h := newHarness(t, nil)
	item := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", Criteria: []string{"CSV"}}
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{item}))
	item.Criteria = []string{"JSON"}
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{item}))
	if got := h.item("I1").Criteria; !reflect.DeepEqual(got, item.Criteria) {
		t.Fatal(got)
	}
	claim, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	for _, notes := range []string{"bad\x00", string([]byte{0xff}), strings.Repeat("x", 8193)} {
		specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Notes: notes}}
		_, err := h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", specs)
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.ProposePlan(ctx(), "pat", "", "I1", specs, "")
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Notes: "line\n\ttab"}}))
}

func TestPlanningReposNormaliseClearAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"Acme/Web", "acme/app", "ACME/WEB"}))
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if got := s.Workstreams["default"].Repos; !reflect.DeepEqual(got, []string{"acme/app", "acme/web"}) {
			t.Fatal(got)
		}
	})
	if res := h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"acme/web", "acme/app"})); len(res.Events) != 0 {
		t.Fatal(res)
	}
	_, err := h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", []string{"invalid"})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.SetWorkstreamRepos(ctx(), "operator", "", "default", nil))
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if len(s.Workstreams["default"].Repos) != 0 {
			t.Fatal(s.Workstreams["default"])
		}
	})
}
