package flow_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func claimSliceAssignedBySam(h *harness) flow.Claim {
	h.t.Helper()
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"sam", "kim"}}))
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
			h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "sam"))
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

func (h *harness) wantForbiddenWrite(before int64, result flow.Result, err error) {
	h.t.Helper()
	wantCode(h.t, err, flow.CodeForbidden)
	if !reflect.DeepEqual(result, flow.Result{}) || h.eng.LastSeq() != before {
		h.t.Fatalf("forbidden write returned %+v or appended events after %d", result, before)
	}
}

func TestAssignmentAuthorizationAndReplay(t *testing.T) {
	for _, actor := range []string{"pat", "stream-owner", "operator"} {
		t.Run(actor, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(2)
			h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "stream-owner"))
			claim := h.ok(h.eng.ClaimPlan(ctx(), actor, "", "planner", "", "I2"))
			grant, err := h.eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(ctx(), grant)
			h.ok(h.eng.RaiseFlag(ctx(), "outsider", "flag", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify?", "outsider"))
			h.clock.advance(h.cfg.Lease + 1)
			before := h.eng.LastSeq()
			result, err := h.eng.Unassign(ctx(), "outsider", "", "I1")
			h.wantForbiddenWrite(before, result, err)
			result, err = h.eng.Unassign(scoped, actor, "", "I1")
			h.wantForbiddenWrite(before, result, err)
			for _, command := range []struct {
				key, event string
				call       func(context.Context, string, string) (flow.Result, error)
			}{
				{"assign", flow.EvItemAssigned, func(ctx context.Context, actor, key string) (flow.Result, error) {
					return h.eng.Assign(ctx, actor, key, "I1", "runner")
				}},
				{"unassign", flow.EvItemUnassigned, func(ctx context.Context, actor, key string) (flow.Result, error) {
					return h.eng.Unassign(ctx, actor, key, "I1")
				}},
			} {
				before := h.eng.LastSeq()
				result, err := command.call(ctx(), "outsider", "")
				h.wantForbiddenWrite(before, result, err)
				result, err = command.call(scoped, actor, "")
				h.wantForbiddenWrite(before, result, err)
				result, err = command.call(ctx(), "outsider", "flag")
				h.wantForbiddenWrite(before, result, err)
				first := h.ok(command.call(ctx(), actor, command.key))
				if releaseEventCount(first, command.event) != 1 {
					t.Fatal(first)
				}
				before = h.eng.LastSeq()
				result, err = command.call(ctx(), "outsider", command.key)
				h.wantForbiddenWrite(before, result, err)
				retry := h.ok(command.call(ctx(), actor, command.key))
				if !retry.Duplicate || !reflect.DeepEqual(retry.Events, first.Events) || h.eng.LastSeq() != before {
					t.Fatal(first, retry)
				}
			}
			h.ok(h.eng.Assign(ctx(), actor, "", "I1", "runner"))
			h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
			h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
			before = h.eng.LastSeq()
			result, err = h.eng.Unassign(ctx(), "outsider", "", "I1")
			h.wantForbiddenWrite(before, result, err)
			result, err = h.eng.Unassign(scoped, actor, "", "I1")
			h.wantForbiddenWrite(before, result, err)
			h.ok(h.eng.Unassign(ctx(), actor, "", "I1"))
			if item := h.item("I1"); item.Assignment != nil || item.Status != flow.ItemDropped {
				t.Fatal(item)
			}
		})
	}
}

func TestLegacyUnauthorizedWritesReplay(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator", "former-operator"} })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	h.ok(h.eng.Assign(ctx(), "former-operator", "assigned-and-cleared", "I1", "runner"))
	h.ok(h.eng.Unassign(ctx(), "former-operator", "unassigned", "I1"))
	h.ok(h.eng.Assign(ctx(), "former-operator", "assigned-and-kept", "I2", "runner"))
	h.ok(h.eng.ReleaseDone(ctx(), "former-operator", "finished", "I1"))
	historical := permissionSnapshot(t, h.eng)
	h.eng.View(func(s *flow.State) {
		if s.Items["I1"].Status != flow.ItemDone || s.Items["I1"].Assignment != nil || s.Items["I2"].Assignment.By != "former-operator" {
			t.Fatal("incomplete historical fixture")
		}
	})
	events := h.eng.EventsAfter(0, 0)
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	original := h.eng
	h.cfg.Operators = []string{"operator"}
	h.cfg.SignIn = true
	h.eng = h.reload()
	identicalPermissionReplay(t, original, h.eng)
	if historical != permissionSnapshot(t, h.eng) {
		t.Fatal("replay changed historical state")
	}
	loaded, err := h.store.Load(ctx())
	if err != nil || !reflect.DeepEqual(events, loaded) {
		t.Fatal("replay changed historical events", err)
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
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"pat@example.com", "sam@example.com"}}))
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
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"pat@example.com", "sam@example.com"}}))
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
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "pat@example.com"))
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
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "default", "pat@example.com"))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Ready", Owner: "pat"},
		{Ref: "ACME-2", Title: "Already planned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}},
	}))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I1", "platform"))
	h.ok(h.eng.Assign(ctx(), "pat@example.com", "", "I2", "platform"))
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.AddOwner(ctx(), "pat", "", "example", "pat@example.com"))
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
