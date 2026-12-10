package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var released = flow.ReleaseReport{Outcome: "released", Summary: "Deployment verified", Evidence: "https://example.com/deployments/42"}
var releaseFailed = flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}

func (h *harness) readyRelease(tier int) {
	h.t.Helper()
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}}, "approver"))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", &tier))
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
}

func (h *harness) releaseWaitRef() flow.ReleaseWaitRef {
	h.t.Helper()
	var item flow.Item
	h.eng.View(func(s *flow.State) { item = s.ItemView("I1") })
	if item.ReleaseWait == nil {
		h.t.Fatal("missing release wait", item.Status)
	}
	return item.ReleaseWait.Ref()
}

func TestReleaseDoneAuthorizationAndReplay(t *testing.T) {
	for _, conditioned := range []bool{false, true} {
		for _, actor := range []string{"pat", "approver", "operator", "signoff-owner", "signoff-operator"} {
			t.Run(fmt.Sprintf("%s/conditioned=%t", actor, conditioned), func(t *testing.T) {
				h := newHarness(t, nil)
				h.readyRelease(2)
				claim := h.ok(h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"}))
				grant, err := h.eng.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				denied := []string{"outsider"}
				allowed := actor
				if strings.HasPrefix(actor, "signoff-") {
					denied = append(denied, "pat", "approver")
					if actor == "signoff-operator" {
						allowed = "operator"
					}
					if _, err := h.store.Append(ctx(), []flow.Event{
						{ID: "historical-report", Type: flow.EvReleaseReported, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"item_id":"I1","flag_id":"F20","outcome":"released"}`, grant.RunID))},
						{ID: "historical-close", Type: flow.EvRunClosed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"reason":"reported"}`, grant.RunID))},
						{ID: "historical-ask", Type: flow.EvFlagRaised, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"flag_id":"F20","subject":{"kind":"item","id":"I1"},"ask":"verify","owner":"signoff-owner"}`)},
					}); err != nil {
						t.Fatal(err)
					}
					h.eng = h.reload()
				}
				h.ok(h.eng.RaiseFlag(ctx(), "outsider", "flag", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify?", "outsider"))
				wait := h.releaseWaitRef()
				finish := func(actor, key string) (flow.Result, error) {
					if conditioned {
						return h.eng.ReleaseDoneIf(ctx(), actor, key, "I1", &wait)
					}
					return h.eng.ReleaseDone(ctx(), actor, key, "I1")
				}
				before := h.eng.LastSeq()
				for _, deniedActor := range denied {
					result, err := finish(deniedActor, "")
					h.wantForbiddenWrite(before, result, err)
				}
				result, err := finish("outsider", "flag")
				h.wantForbiddenWrite(before, result, err)
				scoped := flow.WithRunGrant(ctx(), grant)
				if conditioned {
					result, err = h.eng.ReleaseDoneIf(scoped, allowed, "", "I1", &wait)
				} else {
					result, err = h.eng.ReleaseDone(scoped, allowed, "", "I1")
				}
				h.wantForbiddenWrite(before, result, err)
				first := h.ok(finish(allowed, "finish"))
				h.wantDone("I1")
				before = h.eng.LastSeq()
				result, err = finish("outsider", "finish")
				h.wantForbiddenWrite(before, result, err)
				retry := h.ok(finish(allowed, "finish"))
				if !retry.Duplicate || h.eng.LastSeq() != before || !reflect.DeepEqual(first.Events, retry.Events) {
					t.Fatal(first, retry)
				}
			})
		}
	}
}

func TestReleaseDoneAuthorizationBeforeLeaseExpiry(t *testing.T) {
	for _, conditioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("conditioned=%t", conditioned), func(t *testing.T) {
			h := newHarness(t, nil)
			h.readyRelease(2)
			run := h.claimRelease("pat", "I1")
			wait := h.releaseWaitRef()
			var expected *flow.ReleaseWaitRef
			if conditioned {
				expected = &wait
			}
			h.ok(h.eng.RaiseFlag(ctx(), "outsider", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify?", "outsider"))
			h.clock.advance(h.cfg.Lease + 1)
			before := h.eng.LastSeq()
			result, err := h.eng.ReleaseDoneIf(ctx(), "outsider", "", "I1", expected)
			h.wantForbiddenWrite(before, result, err)
			if h.item("I1").ReleaseRunID != run.RunID {
				t.Fatal("forbidden command closed the run")
			}
			result, err = h.eng.ReleaseDoneIf(ctx(), "approver", "", "I1", expected)
			if conditioned {
				wantCode(t, err, flow.CodeConflict)
				if releaseEventCount(flow.Result{Events: h.eng.EventsAfter(before, 0)}, flow.EvReleaseDone) != 0 {
					t.Fatal("stale pin finished release")
				}
			} else {
				h.ok(result, err)
				h.wantDone("I1")
			}
			h.eng.View(func(s *flow.State) {
				if r := s.Runs[run.RunID]; !r.Closed || r.ClosedReason != flow.CloseLeaseExpired {
					t.Fatal(r)
				}
			})
		})
	}
}

func TestReleaseRunVerifyAskDoesNotAuthorizeManualCompletion(t *testing.T) {
	h := newHarness(t, nil)
	h.readyRelease(2)
	run := h.claimRelease("outsider", "I1")
	h.ok(h.eng.FlagRun(ctx(), "outsider", "flag", run.RunID, flow.AskVerify, "Verify?", "outsider"))
	wait := h.releaseWaitRef()
	if wait.Kind != "unclaimed" || h.item("I1").ReleaseSignoff != "" {
		t.Fatal(wait)
	}
	before := h.eng.LastSeq()
	result, err := h.eng.ReleaseDone(ctx(), "outsider", "flag", "I1")
	h.wantForbiddenWrite(before, result, err)
	h.ok(h.eng.ReleaseDoneIf(ctx(), "approver", "", "I1", &wait))
	h.wantDone("I1")
}

func TestManualReleaseCannotReplayReportOrSignoff(t *testing.T) {
	for _, tier := range []int{1, 2} {
		t.Run(fmt.Sprint(tier), func(t *testing.T) {
			h := newHarness(t, nil)
			h.setReleasePolicy("all")
			h.readyRelease(tier)
			reporter := "pat"
			if tier == 2 {
				reporter = "releaser"
			}
			run := h.claimRelease(reporter, "I1")
			h.ok(h.eng.ReportRelease(ctx(), reporter, "release", run.RunID, released))
			if tier == 2 {
				h.ok(h.eng.ResolveFlag(ctx(), "pat", "signoff", h.item("I1").ReleaseSignoff, flow.SignoffAnswer))
			}
			h.wantDone("I1")
			key := "release"
			if tier == 2 {
				key = "signoff"
			}
			before := h.eng.LastSeq()
			result, err := h.eng.ReleaseDone(ctx(), "pat", key, "I1")
			wantCode(t, err, flow.CodeConflict)
			if result.Duplicate || len(result.Events) != 0 || h.eng.LastSeq() != before {
				t.Fatal(result)
			}
		})
	}
}

func (h *harness) setReleasePolicy(policy string) flow.Result {
	h.t.Helper()
	return h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new(policy)}))
}

func releaseEventCount(result flow.Result, eventType string) int {
	count := 0
	for _, event := range result.Events {
		if event.Type == eventType {
			count++
		}
	}
	return count
}

func wantReviewEvent(t *testing.T, result flow.Result, eventType, field string, want bool) {
	t.Helper()
	if releaseEventCount(result, eventType) != 1 {
		t.Fatalf("want exactly one %s: %+v", eventType, result.Events)
	}
	for _, event := range result.Events {
		if event.Type == eventType {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(event.Data, &fields); err != nil {
				t.Fatal(err)
			}
			var value bool
			if raw, ok := fields[field]; ok {
				if err := json.Unmarshal(raw, &value); err != nil {
					t.Fatal(err)
				}
			}
			if value != want {
				t.Fatalf("%s want %s=%v: %s", eventType, field, want, event.Data)
			}
		}
	}
}

func TestReleaseSettingsNoneReplay(t *testing.T) {
	h := newHarness(t, nil)
	result := h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new("none")}))
	if len(result.Events) != 1 || releaseEventCount(result, flow.EvWorkstreamReleaseSet) != 1 {
		t.Fatal(result)
	}
	view := func(eng *flow.Engine) []flow.WorkstreamView {
		var value []flow.WorkstreamView
		eng.View(func(s *flow.State) {
			if settings := s.Workstreams[flow.DefaultWorkstream].ReleaseSettings(); settings.ClaimTiers != "none" {
				t.Fatal(settings)
			}
			value = s.WorkstreamViews()
		})
		return value
	}
	if !reflect.DeepEqual(view(h.eng), view(h.reload())) {
		t.Fatal("replay changed workstream state")
	}
	_, err := h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new("bogus")})
	wantCode(t, err, flow.CodeInvalid)
	if !strings.Contains(err.Error(), "2_and_3, all or none") {
		t.Fatal(err)
	}
	if _, err := h.store.Append(ctx(), []flow.Event{{ID: "invalid-release", Type: flow.EvWorkstreamReleaseSet, Actor: "owner", At: h.clock.Now(),
		Data: json.RawMessage(`{"workstream":"default","settings":{"claim_tiers":"bogus"}}`)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := flow.NewEngine(ctx(), h.cfg, h.store, h.clock.Now); err == nil || !strings.Contains(err.Error(), "2_and_3, all or none") {
		t.Fatalf("want invalid release policy replay error, got %v", err)
	}
}

func TestReleasePolicyByTier(t *testing.T) {
	for _, policy := range []string{"none", "2_and_3", "all"} {
		for tier := range 4 {
			t.Run(fmt.Sprintf("%s/tier_%d", policy, tier), func(t *testing.T) {
				h := newHarness(t, nil)
				h.setReleasePolicy(policy)
				h.backlog(1)
				h.approvedItemAt("I1", 2, tier)
				before := h.eng.LastSeq()
				first, second := h.claim("runner").SliceID, h.claim("runner").SliceID
				h.toReview(first)
				h.toReview(second)
				wantRelease := policy == "all" || (policy == "2_and_3" && tier >= 2)
				wantSlots, wantDone := 0, 1
				if wantRelease {
					wantSlots, wantDone = 1, 0
				}
				for index, id := range []string{first, second} {
					approval := h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev"))
					wantReviewEvent(t, approval, flow.EvPRApproved, "keeps_review", index == 1)
					if slots := index * wantSlots; releaseEventCount(approval, flow.EvReleaseSlotTaken) != slots ||
						releaseEventCount(approval, flow.EvItemAwaitsRelease) != 0 || h.usage().Release != slots {
						t.Fatal(approval, h.usage())
					}
				}
				for index, id := range []string{first, second} {
					merge := h.ok(h.eng.PRMerged(ctx(), "github", "", id, ""))
					if releaseEventCount(merge, flow.EvItemDone) != index*wantDone || h.usage().Release != wantSlots {
						t.Fatal(merge, h.usage())
					}
				}
				if wantRelease {
					if item := h.item("I1"); item.Status != flow.ItemReleasing || !item.HoldsRelease {
						t.Fatal(item)
					}
				} else {
					h.wantDone("I1")
				}
				if policy == "none" {
					for _, event := range h.eng.EventsAfter(before, 0) {
						if event.Type == flow.EvFlagRaised {
							t.Fatalf("unexpected ask: %s", event.Data)
						}
					}
					if tier == 2 {
						req := flow.ReleaseClaimRequest{Runner: "runner", Workstream: flow.DefaultWorkstream}
						_, err := h.eng.ClaimRelease(ctx(), "runner", "", req)
						wantCode(t, err, flow.CodeNoWork)
						req.Item = "I1"
						_, err = h.eng.ClaimRelease(ctx(), "runner", "", req)
						wantCode(t, err, flow.CodeConflict)
					}
				}
			})
		}
	}
}

func TestReleaseMergeOrderAndReviewAccounting(t *testing.T) {
	for _, test := range []struct {
		name, policy string
		early        bool
	}{
		{name: "reverse merge order", policy: "none"},
		{name: "early merge", policy: "none", early: true},
		{name: "early merge with release", policy: "2_and_3", early: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.setReleasePolicy(test.policy)
			h.backlog(1)
			h.approvedItem("I1", 2)
			firstRun, second := h.claim("runner"), h.claim("runner").SliceID
			first := firstRun.SliceID
			h.toReview(second)
			approve := func(id string) { h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev")) }
			checkReview := func(result flow.Result, frees, firstHolds, secondHolds bool) {
				t.Helper()
				wantReviewEvent(t, result, flow.EvPRMerged, "frees_review", frees)
				if h.slice(first).HoldsReview != firstHolds || h.slice(second).HoldsReview != secondHolds {
					t.Fatalf("unexpected Review holds: first=%v second=%v", h.slice(first).HoldsReview, h.slice(second).HoldsReview)
				}
			}
			var initial, final flow.Result
			wantDone := 1
			if test.early {
				h.ok(h.eng.Submit(ctx(), "runner", "", firstRun.RunID, "feature"))
				h.ok(h.eng.PROpened(ctx(), "github", "", first, "acme/app", 11, "sha-"+first))
				if h.slice(first).Status != flow.SlicePROpen || !h.slice(first).HoldsReview || !h.slice(second).HoldsReview {
					t.Fatal(h.slice(first), h.slice(second))
				}
				before := h.usage().Review
				initial = h.ok(h.eng.PRMerged(ctx(), "github", "", first, "rev"))
				wantReviewEvent(t, initial, flow.EvPRApproved, "keeps_review", false)
				checkReview(initial, true, false, true)
				if h.usage().Review != before-1 {
					t.Fatal(h.usage())
				}
				approve(second)
				final = h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
				checkReview(final, test.policy == "none", false, false)
				if test.policy != "none" {
					wantDone = 0
					if item := h.item("I1"); item.Status != flow.ItemReleasing || !item.HoldsRelease {
						t.Fatal(item)
					}
				}
			} else {
				h.toReview(first)
				approve(first)
				approve(second)
				if h.slice(first).HoldsReview || !h.slice(second).HoldsReview {
					t.Fatal(h.slice(first), h.slice(second))
				}
				initial = h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
				checkReview(initial, true, false, false)
				final = h.ok(h.eng.PRMerged(ctx(), "github", "", first, ""))
				checkReview(final, true, false, false)
			}
			if releaseEventCount(initial, flow.EvItemDone) != 0 || releaseEventCount(final, flow.EvItemDone) != wantDone {
				t.Fatal(initial, final)
			}
		})
	}
}

func TestReleaseOwnerSignoffRequiresVerifiedRunForSameActor(t *testing.T) {
	for _, mode := range []string{"signed in", "no sign-in", "legacy", "unverified"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
			ownerCtx := ctx()
			if mode == "signed in" {
				ownerCtx = flow.WithAuth(ownerCtx, "https://login.example.com", "pat-id")
			}
			result := h.ok(h.eng.ClaimRelease(ownerCtx, "pat", "claim", flow.ReleaseClaimRequest{Runner: "laptop", Item: "I1"}))
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			scoped := flow.WithRunGrant(ctx(), grant)
			switch mode {
			case "legacy":
				if _, err := h.store.Append(ctx(), []flow.Event{
					{ID: "legacy-report", Type: flow.EvReleaseReported, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"item_id":"I1","flag_id":"F2","outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`, grant.RunID))},
					{ID: "legacy-close", Type: flow.EvRunClosed, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(fmt.Sprintf(`{"run_id":%q,"reason":"reported"}`, grant.RunID))},
					{ID: "legacy-ask", Type: flow.EvFlagRaised, Actor: "pat", At: h.clock.Now(), Data: json.RawMessage(`{"flag_id":"F2","subject":{"kind":"item","id":"I1"},"ask":"verify","owner":"pat"}`)},
				}); err != nil {
					t.Fatal(err)
				}
			case "unverified":
				h.ok(h.eng.ReportRelease(ownerCtx, "pat", "report", grant.RunID, released))
			default:
				h.ok(h.eng.ReportRelease(scoped, "pat", "report", grant.RunID, released))
			}
			h.eng = h.reload()
			flag := h.item("I1").ReleaseSignoff
			before := h.eng.LastSeq()
			denied, err := h.eng.ResolveFlag(scoped, "pat", "report", flag, flow.SignoffAnswer)
			wantCode(t, err, flow.CodeForbidden)
			_, err = h.eng.ResolveFlag(ctx(), "sam", "", flag, flow.SignoffAnswer)
			wantCode(t, err, flow.CodeConflict)
			if denied.Duplicate || h.eng.LastSeq() != before {
				t.Fatal("refused sign-off replayed or recorded events")
			}
			_, err = h.eng.ResolveFlag(ownerCtx, "pat", "signoff", flag, flow.SignoffAnswer)
			if mode == "unverified" {
				wantCode(t, err, flow.CodeConflict)
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
			} else if err != nil {
				t.Fatal(err)
			}
			if h.item("I1").Status != flow.ItemDone {
				t.Fatal("item did not finish release")
			}
		})
	}
}

func (h *harness) claimRelease(actor, item string) flow.ReleaseClaim {
	h.t.Helper()
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), actor, "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: item})))
	if !ok {
		h.t.Fatal("claim produced no release run")
	}
	return claim
}

func (h *harness) releaseHistory() flow.ReleaseHistory {
	h.t.Helper()
	var history flow.ReleaseHistory
	h.eng.View(func(s *flow.State) { history, _ = s.ReleaseHistoryOf("I1") })
	return history
}

func TestReleaseDispatcherRevisionFencesClaims(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	ws := flow.DefaultWorkstream
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{ws: {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))

	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Stage, spec.Runner = "deploy", "worker", "release", "first"
	old := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", ws, spec)).Events[0].Seq
	runner := "second"
	current := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", ws, spec.Name, flow.DispatcherPatch{Runner: &runner})).Events[0].Seq
	claim := func(revision int64, requestID, runner string) (flow.Result, error) {
		return h.eng.ClaimRelease(flow.WithLoopRevision(ctx(), ws, spec.Name, revision), "pat", requestID,
			flow.ReleaseClaimRequest{Runner: runner, Workstream: ws})
	}
	refuse := func(revision int64, requestID, runner string) {
		t.Helper()
		before := h.eng.LastSeq()
		res, err := claim(revision, requestID, runner)
		wantCode(t, err, flow.CodeConflict)
		if len(res.Events) != 0 || res.RunToken != "" || h.eng.LastSeq() != before {
			t.Fatal("stale release dispatcher returned privileged results or changed the log")
		}
	}
	refuse(old, "", spec.Runner)
	res := h.ok(claim(current, "release-claim", runner))
	if result, ok := flow.ReleaseClaimFrom(res); !ok || result.ItemID != "I1" {
		t.Fatal("current dispatcher did not claim eligible release work")
	}
	h.ok(h.eng.RemoveDispatcher(ctx(), "pat", "", ws, spec.Name))
	refuse(current, "release-claim", runner)
	refuse(current, "", runner)
}

func TestReleaseClaimRenewalAndSignoff(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	req := flow.ReleaseClaimRequest{Runner: "release-runner"}
	_, err := h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.PRMerged(ctx(), "github", "", first, ""))
	h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: req.Runner, Item: "I2"})
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", req.Runner))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "other"})
	wantCode(t, err, flow.CodeNoWork)
	req.Assigned = true
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "runner", "", req)))
	if !ok || claim.ItemID != "I1" || claim.Stage != "release" || claim.AssignedTo != req.Runner || !claim.LeaseUntil.Equal(h.clock.now.Add(h.cfg.Lease)) {
		t.Fatal(claim)
	}
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.clock.advance(h.cfg.Lease / 2)
	h.ok(h.eng.Heartbeat(ctx(), "runner", "", claim.RunID, "deploying"))
	h.eng.View(func(s *flow.State) {
		r := s.Runs[claim.RunID]
		if !r.LeaseUntil.Equal(h.clock.now.Add(h.cfg.Lease)) || r.SliceID != "" || r.LastNote != "deploying" || s.Usage().Release != 1 {
			t.Fatal(r, s.Usage())
		}
	})
	_, err = h.eng.Submit(ctx(), "runner", "", claim.RunID, "branch")
	wantCode(t, err, flow.CodeConflict)
	for _, report := range []flow.ReleaseReport{
		{Outcome: "released", Evidence: released.Evidence},
		{Outcome: "released", Summary: "verified", Evidence: "//example.com"},
		{Outcome: "failed", Reason: "line\nbreak"},
		{Outcome: "failed", Reason: strings.Repeat("x", 501)},
		{Outcome: "failed", Reason: "\xff"},
	} {
		_, err = h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, report)
		wantCode(t, err, flow.CodeInvalid)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released))
	_, err = h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", req)
	wantCode(t, err, flow.CodeNoWork)
	h.clock.advance(2 * h.cfg.AskTimeout)
	h.ok(h.eng.Tick(ctx()))
	h.eng = h.reload()
	it := h.item("I1")
	if it.LastRelease == nil || it.LastRelease.Evidence != released.Evidence || !it.HoldsRelease || it.ReleaseRunID != "" || it.ReleaseSignoff == "" {
		t.Fatal(it)
	}
	h.eng.View(func(s *flow.State) {
		ask := s.Flags[it.ReleaseSignoff]
		if ask.Closed || ask.Ask != flow.AskVerify || ask.Owner != "pat" ||
			!strings.Contains(ask.Question, released.Evidence) || !strings.Contains(ask.Question, `Answer "Signed off"`) {
			t.Fatal(ask)
		}
	})
	for _, actor := range []string{"runner", "someone"} {
		_, err = h.eng.ResolveFlag(ctx(), actor, "", it.ReleaseSignoff, flow.SignoffAnswer)
		wantCode(t, err, flow.CodeConflict)
	}
	seq := h.eng.LastSeq()
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseSignoff, "REJECT: prod is down")
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != seq {
		t.Fatal("refused answer wrote events")
	}
	h.eng.View(func(s *flow.State) {
		item, ask := s.Items["I1"], s.Flags[it.ReleaseSignoff]
		if item.Status != flow.ItemReleasing || !item.HoldsRelease || ask.Closed {
			t.Fatal(item, ask)
		}
	})
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseSignoff, " signed off "))
	h.wantDone("I1")
	if next := h.item("I2"); next.Status != flow.ItemReleasing || !next.HoldsRelease {
		t.Fatal(next)
	}
}

func TestRepeatedlyStalledReleaseYieldsToHigherRank(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 2 })
	h.backlog(3)
	mergeNext := func(item string) {
		h.approvedItem(item, 1)
		h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	}
	mergeNext("I1")
	mergeNext("I2")

	run := h.claimRelease("runner", "I2")
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
	run = h.claimRelease("runner", "")
	if run.ItemID != "I2" {
		t.Fatalf("first stall should get a priority retry, got %s", run.ItemID)
	}
	h.clock.advance(h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	h.eng = h.reload()
	if item := h.item("I2"); item.ReleaseStalls != 2 || !item.HoldsRelease {
		t.Fatal(item)
	}
	run = h.claimRelease("runner", "")
	if run.ItemID != "I1" {
		t.Fatalf("repeatedly stalled release should yield to I1, got %s", run.ItemID)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I1").ReleaseSignoff, flow.SignoffAnswer))
	run = h.claimRelease("runner", "")
	if run.ItemID != "I2" {
		t.Fatalf("stalled release should remain eligible, got %s", run.ItemID)
	}
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I2").ReleaseFailure, "try again"))
	if stalls := h.item("I2").ReleaseStalls; stalls != 0 {
		t.Fatalf("report should reset release stalls, got %d", stalls)
	}
	mergeNext("I3")
	h.eng = h.reload()
	if run = h.claimRelease("runner", ""); run.ItemID != "I2" {
		t.Fatalf("reported release should resume with priority after replay, got %s", run.ItemID)
	}
}

func TestReleaseFailureRetryExpiryDropAndManualOverride(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	slice := h.claimAndApprove()
	mergedAt := h.clock.now.Add(-time.Minute)
	details := flow.MergeDetails{MergeCommit: strings.Repeat("a", 40), MergedAt: mergedAt}
	_, err := h.eng.PRMerged(ctx(), "github", "", slice, "", flow.MergeDetails{MergeCommit: "short"})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.PRMerged(ctx(), "github", "", slice, "", details))
	if pr := h.slice(slice).PR; pr.MergeCommit != details.MergeCommit || !pr.MergedAt.Equal(mergedAt) {
		t.Fatal(pr)
	}
	run := h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	h.clock.advance(2 * h.cfg.AskTimeout)
	h.ok(h.eng.Tick(ctx()))
	it := h.item("I1")
	h.eng.View(func(s *flow.State) {
		ask := s.Flags[it.ReleaseFailure]
		if ask == nil || ask.Closed || ask.Ask != flow.AskDecide || ask.Owner != "pat" || !strings.Contains(ask.Question, releaseFailed.Reason) || !it.HoldsRelease {
			t.Fatal(it, ask)
		}
	})
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "release-runner"})
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", it.ReleaseFailure, "try again"))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, releaseFailed))
	run = h.claimRelease("runner", "I1")
	h.clock.advance(h.cfg.Lease + h.cfg.StallTimeout)
	h.ok(h.eng.Tick(ctx()))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.FlagRun(ctx(), "runner", "", run.RunID, flow.AskAnswer, "Which target?", ""))
	_, err = h.eng.ClaimRelease(ctx(), "runner", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	wantCode(t, err, flow.CodeConflict)
	var flag string
	h.eng.View(func(s *flow.State) { flag = s.Inbox("pat")[0].ID })
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag, "example"))
	run = h.claimRelease("runner", "")
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.wantDone("I1")
	history := h.releaseHistory()
	want := []string{"failed", "failed", "lease_expired", "dropped", "dropped", "superseded"}
	if len(history.Attempts) != len(want) {
		t.Fatal(history)
	}
	for i, attempt := range history.Attempts {
		if attempt.Outcome != want[i] || attempt.ClosedAt.Before(attempt.ClaimedAt) {
			t.Fatal(attempt)
		}
	}
	if history.Attempts[0].FailureResolution == nil || history.Attempts[0].FailureResolution.Answer != "try again" ||
		history.Attempts[1].FailureResolution == nil || !strings.HasPrefix(history.Attempts[1].FailureResolution.Answer, "superseded by release claim ") {
		t.Fatal(history)
	}
	h.eng = h.reload()
	h.wantDone("I1")
	if !reflect.DeepEqual(history, h.releaseHistory()) || h.slice(slice).PR.MergeCommit != details.MergeCommit {
		t.Fatal(h.releaseHistory())
	}
}

func TestReleaseOptInEvaluatedAtFinalApproval(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enabled    bool
		mergeFirst bool
	}{
		{name: "default despite later toggle"},
		{name: "opted in despite later toggle", enabled: true},
		{name: "opted in merge before approval", enabled: true, mergeFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			set := func(value string) {
				h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", "default", flow.PartialReleaseSettings{ClaimTiers: new(value)}))
			}
			if tc.enabled {
				set("all")
			}
			slice := h.claim("runner").SliceID
			h.toReview(slice)
			if !tc.mergeFirst {
				h.ok(h.eng.PRApproved(ctx(), "github", "", slice, "sha-"+slice, "rev"))
				if tc.enabled {
					set("2_and_3")
				} else {
					set("all")
				}
			}
			h.ok(h.eng.PRMerged(ctx(), "github", "", slice, "rev"))
			if tc.enabled {
				if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
					t.Fatal(it)
				}
				run := h.claimRelease("runner", "")
				h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
			}
			h.wantDone("I1")
		})
	}
	for _, test := range []struct {
		before, after string
		wantRelease   bool
	}{
		{before: "none", after: "2_and_3"},
		{before: "2_and_3", after: "none", wantRelease: true},
	} {
		t.Run(test.before+" to "+test.after, func(t *testing.T) {
			h := newHarness(t, nil)
			h.setReleasePolicy(test.before)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			if h.item("I1").HoldsRelease != test.wantRelease {
				t.Fatal(h.item("I1"))
			}
			h.setReleasePolicy(test.after)
			merge := h.ok(h.eng.PRMerged(ctx(), "github", "", id, ""))
			if test.wantRelease {
				if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease || releaseEventCount(merge, flow.EvItemDone) != 0 {
					t.Fatal(it, merge)
				}
				done := h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
				if releaseEventCount(done, flow.EvReleaseDone) != 1 {
					t.Fatal(done)
				}
			} else if releaseEventCount(merge, flow.EvItemDone) != 1 || h.usage().Release != 0 {
				t.Fatal(merge, h.usage())
			}
			h.wantDone("I1")
		})
	}
}

func TestReleaseWaitPrecedence(t *testing.T) {
	state := flow.NewState()
	item := &flow.Item{ID: "I1", Workstream: flow.DefaultWorkstream, Status: flow.ItemReleasing, HoldsRelease: true,
		Slices: []string{"I1.1"}, ReleaseRunID: "R1", ReleaseSignoff: "F4", ReleaseFailure: "F3"}
	state.Items[item.ID] = item
	state.Slices["I1.1"] = &flow.Slice{Status: flow.SliceMerged, PR: &flow.PR{Repo: "acme/app", Number: 7}}
	state.Runs["R1"] = &flow.Run{ID: "R1", RunnerID: "deploy"}
	for _, id := range []string{"F4", "F3", "F2", "F1"} {
		state.Flags[id] = &flow.Flag{ID: id, Owner: "owner", Subject: flow.Subject{Kind: flow.SubjectItem, ID: item.ID}}
	}
	stream := state.Workstreams[item.Workstream]
	stream.Dispatchers = map[string]*flow.StoredDispatcher{}
	for name, stage := range map[string]string{"build": "execute", "deploy-b": "release", "deploy-a": "release"} {
		spec := flow.DefaultDispatcherSpec()
		spec.Name, spec.Stage = name, stage
		stream.Dispatchers[name] = &flow.StoredDispatcher{DispatcherSpec: spec}
	}
	want := func(expected *flow.ReleaseWait) {
		t.Helper()
		if got := state.ItemView(item.ID).ReleaseWait; !reflect.DeepEqual(got, expected) {
			t.Fatalf("release wait = %+v, want %+v", got, expected)
		}
	}
	want(&flow.ReleaseWait{Kind: "run", RunID: "R1", Runner: "deploy", Text: "Release run R1 by deploy"})
	state.Runs["R1"].Closed = true
	want(&flow.ReleaseWait{Kind: "verify", FlagID: "F4", Owner: "owner", Text: "Verify ask F4 waiting on owner"})
	state.Flags["F4"].Closed = true
	want(&flow.ReleaseWait{Kind: "unclaimed", Text: "No release runner is dispatching for this workstream"})
	state.Slices["I1.1"].PR = nil
	want(&flow.ReleaseWait{Kind: "blocked", Text: "Release cannot be claimed: release slice I1.1 has no PR"})
	state.Runs["R1"].Closed = false
	want(&flow.ReleaseWait{Kind: "run", RunID: "R1", Runner: "deploy", Text: "Release run R1 by deploy"})
	state.Runs["R1"].Closed = true
	item.Status, item.HoldsRelease = flow.ItemAwaitingRelease, false
	want(nil)
	item.Status, item.HoldsRelease = flow.ItemReleasing, true
	state.Slices["I1.1"].Status = flow.SliceApproved
	want(nil)
}

func TestReleasePolicyNoneKeepsWaitingItems(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Limits.Release = 1
	})
	h.backlog(3)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	h.approvedItem("I3", 1)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	third := h.claimAndApprove()
	h.setReleasePolicy("none")
	wantWaiting := func(id string) {
		t.Helper()
		h.eng.View(func(state *flow.State) {
			item := state.ItemView(id)
			if item.Status != flow.ItemAwaitingRelease || item.HoldsRelease || item.ReleaseWait != nil {
				t.Fatal(item)
			}
		})
	}
	wantWaiting("I2")
	wantWaiting("I3")
	for _, slice := range []string{second, third} {
		if ready := h.ok(h.eng.MergeReadiness(ctx(), "github", "", slice, "acme/app", 10, "sha-"+slice, "", true, "")); len(ready.Events) != 0 {
			t.Fatal(ready)
		}
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", first, ""))
	freed := h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	if item := h.item("I2"); releaseEventCount(freed, flow.EvReleaseSlotTaken) != 1 || item.Status != flow.ItemReleasing || !item.HoldsRelease {
		t.Fatal(freed, item)
	}
	wantWaiting("I3")
	merge := h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
	if releaseEventCount(merge, flow.EvItemDone) != 0 {
		t.Fatal(merge)
	}
	claim, ok := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(ctx(), "releaser", "", flow.ReleaseClaimRequest{Runner: "deploy", Workstream: flow.DefaultWorkstream})))
	if !ok || claim.ItemID != "I2" {
		t.Fatal(claim)
	}
	h.ok(h.eng.ReportRelease(ctx(), "releaser", "", claim.RunID, released))
	if item := h.item("I2"); item.Status != flow.ItemReleasing || !item.HoldsRelease || item.ReleaseSignoff == "" {
		t.Fatal(item)
	}
	finish := h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I2").ReleaseSignoff, flow.SignoffAnswer))
	if releaseEventCount(finish, flow.EvReleaseDone) != 1 || releaseEventCount(finish, flow.EvReleaseSlotTaken) != 1 || h.usage().Release != 1 {
		t.Fatal(finish, h.usage())
	}
	h.wantDone("I2")
	if item := h.item("I3"); item.Status != flow.ItemReleasing || !item.HoldsRelease {
		t.Fatal(item)
	}
}

func TestReleasePolicyNoneOpenRunCompletes(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	slice := h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", slice, ""))
	run := h.claimRelease("releaser", "I1")
	h.setReleasePolicy("none")
	report := h.ok(h.eng.ReportRelease(ctx(), "releaser", "", run.RunID, released))
	if releaseEventCount(report, flow.EvReleaseDone) != 0 || releaseEventCount(report, flow.EvItemDone) != 0 {
		t.Fatal(report)
	}
	h.eng.View(func(state *flow.State) {
		item := state.ItemView("I1")
		ask := state.Flags[item.ReleaseSignoff]
		if item.Status != flow.ItemReleasing || !item.HoldsRelease || item.ReleaseWait == nil || item.ReleaseWait.Kind != "verify" ||
			ask == nil || ask.Closed || ask.Ask != flow.AskVerify || ask.Owner != "pat" || item.ReleaseWait.FlagID != ask.ID {
			t.Fatal(item, ask)
		}
	})
	finish := h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I1").ReleaseSignoff, flow.SignoffAnswer))
	if releaseEventCount(finish, flow.EvReleaseDone) != 1 || h.usage().Release != 0 {
		t.Fatal(finish, h.usage())
	}
	h.wantDone("I1")
}

func TestReleaseReportWrongStageAndManualSignoffOverride(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("runner")
	_, err := h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	h.toReview(claim.SliceID)
	h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "rev"))
	run := h.claimRelease("pat", "")
	h.ok(h.eng.ReportRelease(ctx(), "pat", "", run.RunID, released))
	flag := h.item("I1").ReleaseSignoff
	_, err = h.eng.ResolveFlag(ctx(), "pat", "", flag, flow.SignoffAnswer)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	h.wantDone("I1")
	h.eng.View(func(s *flow.State) {
		if s.Flags[flag].Answer != "release finished by hand" || s.Items["I1"].ReleaseSignoff != "" || len(s.Inbox("pat")) != 0 {
			t.Fatal(s.Flags[flag], s.Items["I1"])
		}
	})
}

func TestReleaseReportCannotDisplaceLaterClaim(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	first := h.claimRelease("runner", "")
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", first.RunID))
	current := h.claimRelease("runner", "")
	h.eng = h.reload()
	before := h.eng.LastSeq()
	_, err := h.eng.ReportRelease(ctx(), "runner", "", first.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	if item := h.item("I1"); item.ReleaseRunID != current.RunID || item.ReleaseSignoff != "" || h.eng.LastSeq() != before {
		t.Fatal(item)
	}
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	_, err = h.eng.ReportRelease(ctx(), "runner", "", current.RunID, released)
	wantCode(t, err, flow.CodeConflict)
	if history := h.releaseHistory(); len(history.Attempts) != 2 || history.Attempts[1].Outcome != "superseded" {
		t.Fatal(history)
	}
}
