package flow_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func claimSliceAssignedBySam(h *harness) flow.Claim {
	h.t.Helper()
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.Assign(ctx(), "sam", "", "I1", "laptop"))
	return h.claim("laptop")
}

func TestAssignedSliceRunAsksGoToAssigner(t *testing.T) {
	for _, ask := range []flow.AskType{flow.AskAnswer, flow.AskDecide, flow.AskVerify, flow.AskApprove} {
		t.Run(string(ask), func(t *testing.T) {
			h := newHarness(t, nil)
			claim := claimSliceAssignedBySam(h)
			h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, ask, "Which format?", ""))
			want := flow.Subject{Kind: flow.SubjectSlice, ID: claim.SliceID}
			if flags := h.inbox("sam"); len(flags) != 1 || flags[0].Ask != ask || flags[0].Subject != want {
				t.Fatalf("assigner inbox: %v; want one %s ask on %v", flags, ask, want)
			}
			if flags := h.inbox("pat"); len(flags) != 0 {
				t.Fatalf("item owner's inbox: %v; want no asks", flags)
			}
		})
	}
}

func TestAssignedPlanAndReleaseRunAsksGoToAssigner(t *testing.T) {
	for _, tt := range []struct {
		stage      string
		approveErr string
	}{
		{stage: "plan", approveErr: "invalid: planning approval is requested by proposing a plan"},
		{stage: "release", approveErr: "invalid: release sign-off is requested by reporting a release"},
	} {
		t.Run(tt.stage, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			if tt.stage == "release" {
				h.approvedItem("I1", 1)
				sliceID := h.claimAndApprove()
				h.ok(h.eng.PRMerged(ctx(), "github", "", sliceID, ""))
			}
			h.ok(h.eng.Assign(ctx(), "sam", "", "I1", "laptop"))
			var claim flow.ItemClaim
			if tt.stage == "plan" {
				claim, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlanAssigned(ctx(), "laptop", "", "laptop", "", "")))
			} else {
				claim, _ = flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "laptop", "", flow.ReleaseClaimRequest{Runner: "laptop", Assigned: true})))
			}
			_, err := h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskApprove, "Ready?", "")
			wantCode(t, err, flow.CodeInvalid)
			if err.Error() != tt.approveErr {
				t.Fatalf("approve error: %v; want %q", err, tt.approveErr)
			}
			h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "Which target?", ""))
			want := flow.Subject{Kind: flow.SubjectItem, ID: claim.ItemID}
			if flags := h.inbox("sam"); len(flags) != 1 || flags[0].Owner != "sam" || flags[0].Subject != want {
				t.Fatalf("assigner inbox: %v; want one ask owned by sam on %v", flags, want)
			}
		})
	}
}

func TestExplicitAskOwnerBeatsAssigner(t *testing.T) {
	h := newHarness(t, nil)
	claim := claimSliceAssignedBySam(h)
	h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "Which format?", "lead"))
	if len(h.inbox("lead")) != 1 || len(h.inbox("sam")) != 0 {
		t.Fatal("expected the ask in the named owner's inbox only")
	}
}

func TestUnassignedRunAskIgnoresRunAs(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.SetRunAs(ctx(), "operator", "", "default", "svc-example"))
	claim := h.claim("laptop")
	if claim.RunAs != "svc-example" {
		t.Fatalf("claim run-as identity: %q; want svc-example", claim.RunAs)
	}
	h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
	if len(h.inbox("pat")) != 1 || len(h.inbox("svc-example")) != 0 {
		t.Fatal("expected the ask in the item owner's inbox, not the service identity's")
	}
}

func TestAskUsesClaimTimeAssigner(t *testing.T) {
	for _, change := range []string{"reassign", "unassign"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t, nil)
			claim := claimSliceAssignedBySam(h)
			if change == "reassign" {
				h.ok(h.eng.Assign(ctx(), "kim", "", "I1", "other"))
			} else {
				h.ok(h.eng.Unassign(ctx(), "sam", "", "I1"))
			}
			h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
			if flags := h.inbox("sam"); len(flags) != 1 {
				t.Fatalf("claim-time assigner inbox: %v; want one ask", flags)
			}
		})
	}
}

func TestOwnerChangeKeepsAskRoutedToAssigner(t *testing.T) {
	h := newHarness(t, nil)
	claim := claimSliceAssignedBySam(h)
	h.ok(h.eng.FlagRun(ctx(), "laptop", "", claim.RunID, flow.AskAnswer, "Which format?", ""))
	h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "lead"))
	h.eng = h.reload()
	if h.item("I1").Owner != "lead" || len(h.inbox("sam")) != 1 || len(h.inbox("lead")) != 0 {
		t.Fatal("expected the item owner to change and the open ask to stay with the assigner after replay")
	}
}

func TestAssignmentEventsAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	before := h.eng.LastSeq()
	const pat, sam = "pat@example.com", "sam@example.com"
	const issuer, subject = "https://id.example.com", "pat-id"
	auth := flow.WithAuth(ctx(), issuer, subject)
	r := h.ok(h.eng.Assign(auth, pat, "", "I1", "platform"))
	want := flow.Assignment{Runner: "platform", By: pat, Issuer: issuer, Subject: subject, At: h.clock.Now()}
	if len(r.Events) != 1 || r.Events[0].Type != flow.EvItemAssigned || r.Events[0].Actor != pat ||
		r.Events[0].Auth == nil || r.Events[0].Auth.Issuer != issuer || r.Events[0].Auth.Subject != subject ||
		!reflect.DeepEqual(h.item("I1").Assignment, &want) {
		t.Fatalf("assignment: %+v, %+v", r.Events, h.item("I1").Assignment)
	}
	var view flow.Item
	h.eng.View(func(s *flow.State) { view = s.ItemView("I1") })
	view.Assignment.By = sam
	if h.item("I1").Assignment.By != pat {
		t.Fatal("item view mutated assignment")
	}
	if r := h.ok(h.eng.Assign(auth, pat, "", "I1", "platform")); len(r.Events) != 0 {
		t.Fatalf("repeat assignment emitted %+v", r.Events)
	}
	h.ok(h.eng.Assign(ctx(), sam, "", "I1", "platform"))
	if a := h.item("I1").Assignment; a.By != sam || a.Issuer != "" || a.Subject != "" {
		t.Fatalf("reassigning the same runner retained the old assigner: %+v", a)
	}
	h.ok(h.eng.Assign(ctx(), sam, "", "I1", "other"))
	if a := h.item("I1").Assignment; a.Runner != "other" || a.By != sam {
		t.Fatalf("reassignment: %+v", a)
	}
	h.reload().View(func(s *flow.State) {
		if !reflect.DeepEqual(s.ItemView("I1"), h.item("I1")) {
			t.Fatal("assignment changed on replay")
		}
	})
	r = h.ok(h.eng.Unassign(auth, pat, "", "I1"))
	if len(r.Events) != 1 || r.Events[0].Type != flow.EvItemUnassigned || r.Events[0].Actor != pat ||
		r.Events[0].Auth == nil || r.Events[0].Auth.Subject != subject || h.item("I1").Assignment != nil {
		t.Fatalf("unassignment: %+v", r.Events)
	}
	if r := h.ok(h.eng.Unassign(auth, pat, "", "I1")); len(r.Events) != 0 {
		t.Fatalf("repeat unassign emitted %+v", r.Events)
	}
	replayed := h.reload()
	replayed.View(func(s *flow.State) {
		if !reflect.DeepEqual(s.ItemView("I1"), h.item("I1")) {
			t.Fatal("unassignment changed on replay")
		}
	})
	if trs, _ := replayed.Transitions("default", before, 100); len(trs) != 0 {
		t.Fatalf("assignment produced publisher transitions: %+v", trs)
	}
}

func TestAssignmentValidation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	_, err := h.eng.Assign(ctx(), "pat", "", "I3", "platform")
	wantCode(t, err, flow.CodeNotFound)
	_, err = h.eng.Unassign(ctx(), "pat", "", "I3")
	wantCode(t, err, flow.CodeNotFound)
	for _, invalid := range []string{"", " platform", "a\nb", "\xff", strings.Repeat("x", 257)} {
		_, err := h.eng.Assign(ctx(), "pat", "", "I1", invalid)
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.Assign(ctx(), invalid, "", "I1", "platform")
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", strings.Repeat("\u00e9", 128)))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	_, err = h.eng.Assign(ctx(), "pat", "", "I1", "platform")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Unassign(ctx(), "pat", "", "I1"))
	h.approvedItemAt("I2", 1, 1)
	h.claim("laptop")
	h.mergeDependency("I2.1")
	_, err = h.eng.Assign(ctx(), "pat", "", "I2", "platform")
	wantCode(t, err, flow.CodeConflict)
}

func TestAssignedSliceRoutingAndCapturedIdentity(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Execute = 1 })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	h.ok(h.eng.SetRunAs(ctx(), "operator", "", "default", "svc-example"))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I1", "platform"))

	_, err := h.eng.Claim(ctx(), "sam", "", "Platform", "", "I1.1")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ClaimAssigned(ctx(), "sam", "", "platform", "", "I2.1")
	wantCode(t, err, flow.CodeConflict)
	ordinary, _ := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "sam", "", "laptop", "", "")))
	if ordinary.SliceID != "I2.1" || ordinary.RunAs != "svc-example" || ordinary.AssignedBy != "" || ordinary.AssignedTo != "" {
		t.Fatalf("ordinary claim: %+v", ordinary)
	}
	_, err = h.eng.Claim(ctx(), "sam", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoWork)
	if !strings.Contains(err.Error(), "I1.1 is assigned to runner platform") {
		t.Fatal(err)
	}
	h.mergeDependency("I2.1")

	initial, _ := flow.ClaimFrom(h.ok(h.eng.ClaimAssigned(ctx(), "sam", "assigned-claim", "platform", "", "")))
	if initial.SliceID != "I1.1" || initial.RunAs != "pat@example.com" || initial.AssignedBy != initial.RunAs || initial.AssignedTo != "platform" {
		t.Fatalf("assigned claim: %+v", initial)
	}
	h.ok(h.eng.Assign(ctx(), "sam@example.com", "", "I1", "other"))
	retry, _ := flow.ClaimFrom(h.ok(h.eng.ClaimAssigned(ctx(), "sam", "assigned-claim", "platform", "", "")))
	if retry != initial {
		t.Fatalf("claim retry changed: %+v", retry)
	}
	h.ok(h.eng.ReleaseRun(ctx(), "sam", "", initial.RunID))
	next, _ := flow.ClaimFrom(h.ok(h.eng.Claim(ctx(), "sam", "", "other", "", "")))
	if next.RunAs != "sam@example.com" || next.AssignedBy != next.RunAs || next.AssignedTo != "other" {
		t.Fatalf("new claim did not capture reassignment: %+v", next)
	}
	h.ok(h.eng.Unassign(ctx(), "pat", "", "I1"))
	h.ok(h.eng.Heartbeat(ctx(), "sam", "", next.RunID, "working"))
	h.ok(h.eng.Submit(ctx(), "sam", "", next.RunID, "example/assigned"))
	h.reload().View(func(s *flow.State) {
		for _, c := range []flow.Claim{ordinary, initial, next} {
			if r := s.Runs[c.RunID]; r.RunAs != c.RunAs || r.AssignedBy != c.AssignedBy || r.AssignedTo != c.AssignedTo {
				t.Fatalf("replayed run lost claim identity: %+v", r)
			}
		}
	})
}

func TestAssignedPlanningAndDependencyWaits(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(2)
	h.ok(h.eng.SetRunAs(ctx(), "operator", "", "default", "svc-example"))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I1", "platform"))
	_, err := h.eng.ClaimPlan(ctx(), "sam", "", "laptop", "", "I1")
	wantCode(t, err, flow.CodeConflict)
	plan, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "sam", "", "laptop", "", "")))
	if plan.ItemID != "I2" || plan.RunAs != "svc-example" {
		t.Fatalf("unassigned planning claim: %+v", plan)
	}

	_, err = h.eng.ClaimPlanAssigned(ctx(), "sam", "", "other", "", "")
	wantCode(t, err, flow.CodeNoWork)
	if got := err.Error(); !strings.HasSuffix(got, "no claimable planning items assigned to runner other") {
		t.Fatal(got)
	}
	plan, _ = flow.PlanClaimFrom(h.ok(h.eng.ClaimPlanAssigned(ctx(), "sam", "", "platform", "", "")))
	if plan.ItemID != "I1" || plan.RunAs != "pat@example.com" || plan.AssignedBy != plan.RunAs || plan.AssignedTo != "platform" {
		t.Fatalf("assigned planning claim: %+v", plan)
	}
	specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}, {Title: "Verify", Repo: "acme/app", After: []int{1}}}
	h.ok(h.eng.ProposePlanForRun(ctx(), "sam", "", plan.RunID, "I1", specs))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	_, err = h.eng.Claim(ctx(), "sam", "", "laptop", "", "")
	wantCode(t, err, flow.CodeNoWork)
	c, _ := flow.ClaimFrom(h.ok(h.eng.ClaimAssigned(ctx(), "sam", "", "platform", "", "")))
	if c.SliceID != "I1.1" || c.RunAs != plan.RunAs {
		t.Fatalf("planner-created slice lost assignment: %+v", c)
	}
	_, err = h.eng.ClaimAssigned(ctx(), "sam", "", "platform", "", "")
	wantCode(t, err, flow.CodeNoWork)
	if !strings.Contains(err.Error(), "no claimable slices assigned to runner platform; I1.2 waits on I1.1") {
		t.Fatal(err)
	}
	h.reload().View(func(s *flow.State) {
		if r := s.Runs[plan.RunID]; r.RunAs != plan.RunAs || r.AssignedTo != plan.AssignedTo || r.AssignedBy != plan.AssignedBy {
			t.Fatalf("replayed planning identity: %+v", r)
		}
	})
}

func TestPlanningNoWorkNamesReadyAssignments(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Plan = 0 })
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Ready", Owner: "pat"},
		{Ref: "ACME-2", Title: "Already planned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}},
	}))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I1", "platform"))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I2", "platform"))
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "example", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Other stream", Owner: "pat"}}))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I3", "platform"))

	_, err := h.eng.ClaimPlan(ctx(), "sam", "", "laptop", "default", "")
	wantCode(t, err, flow.CodeNoWork)
	if got := err.Error(); got != "no_work: no claimable planning items: item I1 is assigned to runner platform" {
		t.Fatal(got)
	}
	_, err = h.eng.ClaimPlanAssigned(ctx(), "sam", "", "platform", "default", "")
	wantCode(t, err, flow.CodeNoCapacity)
}
