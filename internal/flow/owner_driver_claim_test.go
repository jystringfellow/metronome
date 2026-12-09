package flow_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func driverHarness(t *testing.T, signIn bool, setting string, owners ...string) *harness {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.SignIn = signIn
		cfg.IntakeActors = []string{"intake", "instance"}
		cfg.Operators = []string{"operator", "operator-intake", "operator-runner"}
		cfg.IntakeActors = append(cfg.IntakeActors, "operator-intake")
	})
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": owners}))
	h.ok(h.eng.SetOwnerOnClaim(ctx(), "operator", "", "default", setting))
	h.ok(h.eng.SeedCollaborators(ctx(), "operator", map[string][]string{"default": {"runner", "runner-a", "runner-b", "planner", "acme-team", "bot", "test"}}))
	return h
}

func driverItem() flow.BacklogItem {
	return flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "acme-team"}
}

func (h *harness) driverIntake(items ...flow.BacklogItem) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.IntakeBacklog(flow.WithLocalLoop(ctx()), "intake", "", "default", items))
}

func checkDriverOwner(h *harness, result flow.Result, want string, driven bool) {
	h.t.Helper()
	count := 0
	for _, event := range result.Events {
		if event.Type == flow.EvItemOwnerChanged {
			count++
			data := proposalData(h.t, event)
			if !driven || data["driver"] != true || data["owner"] != want || data["source"] != nil {
				h.t.Fatalf("unexpected owner event: %s", event.Data)
			}
		}
	}
	if (count == 1) != driven || count > 1 || h.item("I1").Owner != want {
		h.t.Fatalf("owner %q, %d owner changes; want owner %q, transfer %v", h.item("I1").Owner, count, want, driven)
	}
}

func TestOwnerOnClaimSetting(t *testing.T) {
	h := driverHarness(t, true, "keep", "alice")
	check := func(want string) {
		t.Helper()
		h.eng.View(func(state *flow.State) {
			if got := state.WorkstreamViews()[0].OwnerOnClaim; got != want {
				t.Fatalf("setting = %q, want %q", got, want)
			}
		})
	}
	check("keep")
	_, err := h.eng.SetOwnerOnClaim(ctx(), "bob", "", "default", "driver")
	wantCode(t, err, flow.CodeForbidden)
	for _, invalid := range []string{"", "other"} {
		_, err := h.eng.SetOwnerOnClaim(ctx(), "alice", "", "default", invalid)
		wantCode(t, err, flow.CodeInvalid)
	}
	wantEventTypes(t, h.ok(h.eng.SetOwnerOnClaim(ctx(), "alice", "setting", "default", "driver")), flow.EvWorkstreamOwnerOnClaimSet)
	wantEventTypes(t, h.ok(h.eng.SetOwnerOnClaim(ctx(), "operator", "", "default", "driver")))
	h.eng = h.reload()
	check("driver")
	wantEventTypes(t, h.ok(h.eng.SetOwnerOnClaim(ctx(), "operator", "", "default", "keep")), flow.EvWorkstreamOwnerOnClaimSet)
	check("keep")
}

func TestOwnerDriverKeep(t *testing.T) {
	for _, mode := range []string{"assigned", "self", "start"} {
		t.Run(mode, func(t *testing.T) {
			h := driverHarness(t, true, "keep", "alice")
			h.driverIntake(driverItem())
			var result flow.Result
			switch mode {
			case "assigned":
				h.ok(h.eng.Assign(proposalAuth("alice"), "alice", "", "I1", "runner"))
				result = h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
			case "self":
				result = h.ok(h.eng.ClaimPlan(proposalAuth("alice"), "alice", "", "runner", "", "I1"))
			case "start":
				result = h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1"))
			}
			checkDriverOwner(h, result, "acme-team", false)
		})
	}
}

func TestOwnerDriverClaim(t *testing.T) {
	for _, actor := range []string{"alice", "operator"} {
		for _, assigned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/assigned=%t", actor, assigned), func(t *testing.T) {
				h := driverHarness(t, true, "driver", "alice", "bob")
				h.driverIntake(driverItem())
				claimActor, auth, assignedBy := actor, proposalAuth(actor), ""
				if assigned {
					h.ok(h.eng.Assign(auth, actor, "", "I1", "runner"))
					claimActor, auth, assignedBy = "runner", ctx(), actor
				}
				result := h.ok(h.eng.ClaimPlan(auth, claimActor, "claim", "runner", "", "I1"))
				wantEventTypes(t, result, flow.EvPlanStarted, flow.EvItemOwnerChanged, flow.EvPlanClaimed)
				checkDriverOwner(h, result, actor, true)
				if got := proposalData(t, result.Events[1])["previous"]; got != "acme-team" {
					t.Fatal("previous owner:", got)
				}
				claim, ok := flow.PlanClaimFrom(result)
				if !ok || claim.AssignedBy != assignedBy {
					t.Fatal(claim)
				}
				h.ok(h.eng.ReleaseRun(ctx(), claimActor, "", claim.RunID))
				if assigned {
					h.ok(h.eng.Assign(proposalAuth("bob"), "bob", "", "I1", "runner"))
				}
				checkDriverOwner(h, h.ok(h.eng.ClaimPlan(proposalAuth("bob"), "bob", "", "runner", "", "I1")), actor, false)
			})
		}
	}
}

func TestOwnerDriverFirstClaimOfPlanningItem(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	h.driverIntake(driverItem())
	h.ok(h.eng.StartPlan(ctx(), "alice", "", "", "I1"))
	checkDriverOwner(h, h.ok(h.eng.ClaimPlan(proposalAuth("alice"), "alice", "", "runner", "", "I1")), "acme-team", false)
}

func TestOwnerDriverEarlierWork(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	item := coveredPRItem()
	item.Owner = "acme-team"
	h.driverIntake(item)
	observeItem(h, 1, observedPR(item.PRs[0], "MERGED", h.clock.Now()))
	h.ok(h.eng.Assign(proposalAuth("alice"), "alice", "", "I1", "runner"))
	result := h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
	wantEventTypes(t, result, flow.EvPlanStarted, flow.EvItemOwnerChanged, flow.EvPlanClaimed)
	checkDriverOwner(h, result, "alice", true)
}

func TestOwnerDriverBacklogPlanApprover(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			h := driverHarness(t, true, "driver", "alice")
			item := driverItem()
			item.Slices = plannedBacklogItem().Slices
			h.driverIntake(item)
			want := "alice"
			if manual {
				want = "carol"
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "carol"))
				h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", want))
			}
			result := h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1"))
			checkDriverOwner(h, result, want, !manual)
			for _, event := range result.Events {
				if event.Type == flow.EvPlanProposed && proposalData(t, event)["approver"] != want {
					t.Fatal(string(event.Data))
				}
			}
			if got := h.item("I1").Approver; got != want {
				t.Fatalf("approver = %q, want %q", got, want)
			}
			checkDriverAsk(h, "F1", flow.AskApprove, want)
		})
	}
}

func TestOwnerDriverRefusals(t *testing.T) {
	for _, test := range []struct {
		name, actor, issuer, subject string
		owner                        bool
	}{
		{"trusted local", "alice", "", "", true},
		{"empty issuer", "alice", "", "id", true},
		{"empty subject", "alice", proposalIssuer, "", true},
		{"intake", "intake", proposalIssuer, "id", true},
		{"instance", "instance", proposalIssuer, "id", true},
		{"other workstream run_as", "runner-account", proposalIssuer, "id", true},
		{"bot suffix", "Auto[BOT]", proposalIssuer, "id", true},
		{"inherited trusted bot", "Helper", proposalIssuer, "id", true},
		{"required AI reviewer", "Reviewer", proposalIssuer, "id", true},
		{"not allowed", "outsider", proposalIssuer, "id", false},
		{"operator intake", "operator-intake", proposalIssuer, "id", false},
		{"operator run_as", "operator-runner", proposalIssuer, "id", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			owners := []string{"bob"}
			if test.owner {
				owners = append(owners, test.actor)
			}
			h := driverHarness(t, true, "driver", owners...)
			h.cfg.WorkstreamDefaults.Review.TrustedBots = new([]string{"helper"})
			h.eng = h.reload()
			h.ok(h.eng.CreateWorkstream(ctx(), "operator", "", "example", flow.PartialLimits{}))
			runAs := "runner-account"
			if test.actor == "operator-runner" {
				runAs = test.actor
			}
			h.ok(h.eng.SetRunAs(ctx(), "operator", "", "example", runAs))
			h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"reviewer"})}))
			h.driverIntake(driverItem())
			auth := ctx()
			if test.issuer != "" || test.subject != "" {
				auth = flow.WithAuth(auth, test.issuer, test.subject)
			}
			if test.name == "not allowed" {
				before := h.eng.LastSeq()
				result, err := h.eng.ClaimPlan(auth, test.actor, "", "runner", "", "I1")
				h.wantForbiddenWrite(before, result, err)
				return
			}
			result := h.ok(h.eng.ClaimPlan(auth, test.actor, "", "runner", "", "I1"))
			wantEventTypes(t, result, flow.EvPlanStarted, flow.EvPlanClaimed)
			checkDriverOwner(h, result, "acme-team", false)
		})
	}
}

func TestOwnerDriverRunGrant(t *testing.T) {
	for _, signIn := range []bool{false, true} {
		t.Run(fmt.Sprintf("signIn=%t", signIn), func(t *testing.T) {
			h := driverHarness(t, signIn, "driver", "alice")
			other := driverItem()
			other.Ref = "ACME-2"
			h.driverIntake(driverItem(), other)
			claim := h.ok(h.eng.ClaimPlan(proposalAuth("alice"), "alice", "claim", "runner", "", "I2"))
			grant, err := h.eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(proposalAuth("alice"), grant)
			result, err := h.eng.Assign(scoped, "alice", "", "I1", "runner")
			wantCode(t, err, flow.CodeForbidden)
			if !strings.Contains(err.Error(), "a run token cannot assign work") || len(result.Events) != 0 || h.item("I1").Assignment != nil {
				t.Fatal(result, err)
			}
			_, err = h.eng.SetOwnerOnClaim(scoped, "alice", "", "default", "keep")
			wantCode(t, err, flow.CodeForbidden)
			result, err = h.eng.StartPlan(scoped, "alice", "", "", "I1")
			wantCode(t, err, flow.CodeForbidden)
			wantEventTypes(t, result)
			checkDriverOwner(h, result, "acme-team", false)
		})
	}
}

func TestOwnerDriverReplayDiscardsRunTokenAssignmentAuth(t *testing.T) {
	h := driverHarness(t, true, "driver", "alice")
	h.driverIntake(driverItem())
	_, err := h.store.Append(ctx(), []flow.Event{{ID: "historical-assignment", Actor: "alice", At: h.clock.Now(),
		Type: flow.EvItemAssigned, Auth: &flow.EventAuth{Issuer: proposalIssuer, Subject: "alice-id", RunToken: "historical"},
		Data: json.RawMessage(`{"item_id":"I1","runner":"runner"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	if got := h.item("I1").Assignment; got == nil || got.By != "alice" || got.Issuer != "" || got.Subject != "" {
		t.Fatal(got)
	}
	checkDriverOwner(h, h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1")), "acme-team", false)
}

func TestOwnerDriverSignInOff(t *testing.T) {
	for _, test := range []struct {
		mode, actor string
		transfer    bool
	}{
		{"assigned", "alice", true}, {"assigned", "operator", true}, {"assigned", "acme-team", false}, {"refused", "outsider", false},
		{"self", "alice", false}, {"start", "alice", true}, {"start", "operator", true},
	} {
		t.Run(test.mode+"/"+test.actor, func(t *testing.T) {
			h := driverHarness(t, false, "driver", "alice")
			h.driverIntake(driverItem())
			var result flow.Result
			switch test.mode {
			case "refused":
				before := h.eng.LastSeq()
				assignment, err := h.eng.Assign(ctx(), test.actor, "", "I1", "runner")
				h.wantForbiddenWrite(before, assignment, err)
				result = h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
			case "assigned":
				h.ok(h.eng.Assign(ctx(), test.actor, "", "I1", "runner"))
				result = h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
			case "self":
				result = h.ok(h.eng.ClaimPlan(ctx(), test.actor, "", "runner", "", "I1"))
			case "start":
				result = h.ok(h.eng.StartPlan(ctx(), test.actor, "", "", "I1"))
			}
			want := "acme-team"
			if test.transfer {
				want = test.actor
			}
			checkDriverOwner(h, result, want, test.transfer)
		})
	}
}

func TestOwnerDriverScope(t *testing.T) {
	for _, mode := range []string{"manual back to source", "defaulted", "adoption", "shelving"} {
		t.Run(mode, func(t *testing.T) {
			h := driverHarness(t, true, "driver", "alice")
			item := driverItem()
			item.OwnerDefaulted = mode == "defaulted"
			if mode == "adoption" {
				item.PRs = []string{"acme/app#12"}
			}
			h.driverIntake(item)
			h.ok(h.eng.Assign(proposalAuth("alice"), "alice", "", "I1", "runner"))
			var result flow.Result
			switch mode {
			case "manual back to source":
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "carol"))
				h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", "carol"))
				h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", item.Owner))
				result = h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
			case "defaulted":
				result = h.ok(h.eng.ClaimPlan(ctx(), "runner", "", "runner", "", "I1"))
			case "adoption":
				request := adoption()
				request.ItemID = "I1"
				request.PRCheck = h.item("I1").PRCheck
				observation := observedPR(item.PRs[0], "OPEN", h.clock.Now())
				_, err := h.eng.ObservePRs(flow.WithLocalLoop(ctx()), "github", "", flow.PRObservationRequest{ItemID: "I1", Check: request.PRCheck, Observations: []flow.PRObservation{observation}})
				wantCode(t, err, flow.CodeConflict)
				taken := coveredPRItem()
				item.Takeover, item.PRsComplete = taken.Takeover, taken.PRsComplete
				h.driverIntake(item)
				request.PRCheck = h.item("I1").PRCheck
				_, err = h.eng.AdoptPR(proposalAuth("alice"), "alice", "", request)
				wantCode(t, err, flow.CodeConflict)
				observeItem(h, request.PRCheck, observation)
				result = h.ok(h.eng.AdoptPR(proposalAuth("alice"), "alice", "", request))
				wantEventTypes(t, result, flow.EvPRAdopted)
			case "shelving":
				result = h.driverIntake()
				wantEventTypes(t, result, flow.EvItemShelved)
			}
			want := item.Owner
			if item.OwnerDefaulted {
				want = "alice"
			}
			checkDriverOwner(h, result, want, item.OwnerDefaulted)
		})
	}
}

func TestOwnerDriverOnceAcrossParkingAndReplay(t *testing.T) {
	for _, mode := range []string{"start", "claim"} {
		t.Run(mode, func(t *testing.T) {
			h := driverHarness(t, true, "driver", "alice", "bob")
			item := driverItem()
			h.driverIntake(item)
			checkDriverOwner(h, h.ok(h.eng.StartPlan(proposalAuth("alice"), "alice", "", "", "I1")), "alice", true)
			item.Owner = "acme-ops"
			h.driverIntake(item)
			h.ok(h.eng.RaiseFlag(ctx(), "runner", "", proposalItem, flow.AskAnswer, "Which tenant?", ""))
			h.clock.advance(h.cfg.AskTimeout)
			h.ok(h.eng.Tick(ctx()))
			h.eng = h.reload()
			if got := h.item("I1"); got.Status != flow.ItemReady || got.Owner != item.Owner || !got.OwnerDriven || !got.OwnerFromSource {
				t.Fatal(got)
			}
			var result flow.Result
			if mode == "start" {
				result = h.ok(h.eng.StartPlan(proposalAuth("bob"), "bob", "", "", "I1"))
			} else {
				result = h.ok(h.eng.ClaimPlan(proposalAuth("bob"), "bob", "", "runner", "", "I1"))
			}
			checkDriverOwner(h, result, item.Owner, false)
		})
	}
}

func TestOwnerDriverHandoffAndTakeBackReplay(t *testing.T) {
	for _, mode := range []string{"handoff", "take-back"} {
		for _, authenticated := range []bool{false, true} {
			for _, signIn := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/auth=%t/signIn=%t", mode, authenticated, signIn), func(t *testing.T) {
					h := driverHarness(t, authenticated, "driver", "alice", "bob")
					item := driverItem()
					actor, runner := "alice", "runner-b"
					if mode == "handoff" {
						item.Owner = actor
					} else {
						actor, runner = "bob", "runner-a"
					}
					h.driverIntake(item)
					auth, issuer, subject := ctx(), "", ""
					if authenticated {
						auth, issuer, subject = proposalAuth(actor), proposalIssuer, actor+"-id"
					}
					if mode == "handoff" {
						h.ok(h.eng.HandOff(auth, actor, "", "runner-a", "runner-b", "", "", false))
						item.Owner = "acme-team"
						h.driverIntake(item)
					} else {
						h.ok(h.eng.Assign(auth, actor, "", "I1", runner))
						h.ok(h.eng.HandOff(proposalAuth(item.Owner), item.Owner, "", runner, "runner-b", "", "", false))
						h.ok(h.eng.TakeBack(proposalAuth(item.Owner), item.Owner, "", "H1"))
					}
					h.cfg.SignIn = signIn
					h.eng = h.reload()
					got := h.item("I1")
					if got.HandoffID != "" || got.Assignment == nil || got.Assignment.By != actor || got.Assignment.Runner != runner || got.Assignment.Issuer != issuer || got.Assignment.Subject != subject {
						t.Fatalf("handoff ID %q; assignment %+v", got.HandoffID, got.Assignment)
					}
					transfer := authenticated || !signIn
					want := item.Owner
					if transfer {
						want = actor
					}
					checkDriverOwner(h, h.ok(h.eng.ClaimPlan(ctx(), runner, "", runner, "", "I1")), want, transfer)
					h.eng = h.reload()
					if got := h.item("I1"); got.Owner != want || got.OwnerDriven != transfer || got.SourceOwner != item.Owner {
						t.Fatal(got)
					}
				})
			}
		}
	}
}
