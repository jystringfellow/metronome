package flow_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func gateChain(marked ...bool) []flow.SliceSpec {
	var specs []flow.SliceSpec
	for i, mark := range marked {
		spec := flow.SliceSpec{Title: fmt.Sprintf("slice %d", i+1), Repo: "acme/app", Approvers: []string{"rev"}, Release: mark}
		if i > 0 {
			spec.After = []int{i}
		}
		specs = append(specs, spec)
	}
	return specs
}

func gateHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, func(c *flow.Config) { c.ApprovalVerifier = approvalVerifierFunc(verifiedApproval) })
	tiers := []int{}
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, LandBeforeDependents: new(true)}))
	return h
}

func (h *harness) planGated(item string, tier int, specs []flow.SliceSpec) {
	h.t.Helper()
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", item))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", item, specs, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", item, &tier))
}

func sliceGateHarness(t *testing.T, tier int, gate bool, specs []flow.SliceSpec) *harness {
	t.Helper()
	h := gateHarness(t)
	h.backlog(1)
	h.planGated("I1", tier, specs)
	if gate {
		h.setSliceGate(true)
	}
	return h
}

func (h *harness) setSliceGate(on bool) {
	h.t.Helper()
	h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(on)}))
}

func (h *harness) claimGateRelease(item string) (flow.ReleaseClaim, context.Context) {
	h.t.Helper()
	result := h.ok(h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: item}))
	claim, ok := flow.ReleaseClaimFrom(result)
	if !ok {
		h.t.Fatal("claim produced no release run")
	}
	grant, err := h.eng.RunGrant(result.RunToken)
	if err != nil {
		h.t.Fatal(err)
	}
	return claim, flow.WithRunGrant(ctx(), grant)
}

func (h *harness) gateFlag(id string) flow.Flag {
	var flag flow.Flag
	h.eng.View(func(s *flow.State) { flag = *s.Flags[id] })
	return flag
}

func raisedFlagID(t *testing.T, result flow.Result) string {
	t.Helper()
	for _, event := range result.Events {
		if event.Type == flow.EvFlagRaised {
			var p struct {
				FlagID string `json:"flag_id"`
			}
			if err := json.Unmarshal(event.Data, &p); err != nil {
				t.Fatal(err)
			}
			return p.FlagID
		}
	}
	t.Fatal("no flag raised", result.Events)
	return ""
}

func (h *harness) wantWaits(id string, waits ...string) {
	h.t.Helper()
	if got := h.slice(id).WaitsOn; !slices.Equal(got, waits) {
		h.t.Fatalf("%s waits on %v, want %v", id, got, waits)
	}
}

func (h *harness) wantConflictNaming(err error, name string) {
	h.t.Helper()
	wantCode(h.t, err, flow.CodeConflict)
	if !strings.Contains(err.Error(), name) {
		h.t.Fatalf("error %v does not name %s", err, name)
	}
}

func (h *harness) releaseUsage() int {
	return h.usage().Release
}

func (h *harness) signOff(scoped context.Context, run flow.ReleaseClaim) {
	h.t.Helper()
	flag := raisedFlagID(h.t, h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released)))
	if got := h.gateFlag(flag); got.Ask != flow.AskVerify {
		h.t.Fatalf("release report raised %+v, want a sign-off", got)
	}
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag, flow.SignoffAnswer))
}

func eventCount(h *harness, types ...string) int {
	h.t.Helper()
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if slices.Contains(types, event.Type) {
			count++
		}
	}
	return count
}

var sliceReleaseEvents = []string{flow.EvSliceReleasePending, flow.EvSliceReleaseDone, flow.EvReleaseSlotHeld, flow.EvReleaseSlotFreed}

func TestReleaseSliceGateSetting(t *testing.T) {
	h := newHarness(t, nil)
	settings := func() flow.ReleaseSettings {
		var out flow.ReleaseSettings
		h.eng.View(func(s *flow.State) { out = s.Workstreams[flow.DefaultWorkstream].ReleaseSettings() })
		return out
	}
	sources := func() map[string]string {
		var out map[string]string
		h.eng.View(func(s *flow.State) { out = s.Workstreams[flow.DefaultWorkstream].SourcesForSettings() })
		return out
	}
	payload := func(result flow.Result) (own []string, settings map[string]any) {
		t.Helper()
		for _, event := range result.Events {
			if event.Type == flow.EvWorkstreamReleaseSet {
				var p struct {
					Own      []string       `json:"own"`
					Settings map[string]any `json:"settings"`
				}
				if err := json.Unmarshal(event.Data, &p); err != nil {
					t.Fatal(err)
				}
				return p.Own, p.Settings
			}
		}
		t.Fatal("no workstream_release_set", result.Events)
		return nil, nil
	}
	if got := settings(); got.SliceGate || got.ClaimTiers != "2_and_3" {
		t.Fatal(got)
	}
	own, set := payload(h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(true)})))
	if !slices.Equal(own, []string{"release.slice_gate"}) || set["slice_gate"] != true || set["claim_tiers"] != "2_and_3" {
		t.Fatal(own, set)
	}
	own, set = payload(h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new("all")})))
	if !slices.Equal(own, []string{"release.claim_tiers", "release.slice_gate"}) || set["slice_gate"] != true || set["claim_tiers"] != "all" {
		t.Fatal(own, set)
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", flow.DefaultWorkstream, []string{"release.slice_gate"}))
	if got, src := settings(), sources(); got.SliceGate || got.ClaimTiers != "all" || src["release.slice_gate"] != flow.SettingSourceBuiltIn || src["release.claim_tiers"] != flow.SettingSourceWorkstream {
		t.Fatal(got, src)
	}
	h.setSliceGate(true)
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", flow.DefaultWorkstream, []string{"release.claim_tiers"}))
	if got, src := settings(), sources(); !got.SliceGate || got.ClaimTiers != "2_and_3" || src["release.slice_gate"] != flow.SettingSourceWorkstream || src["release.claim_tiers"] != flow.SettingSourceBuiltIn {
		t.Fatal(got, src)
	}
	if !slices.Contains(flow.WorkstreamSettingFields, "release.claim_tiers") || !slices.Contains(flow.WorkstreamSettingFields, "release.slice_gate") || !slices.IsSorted(flow.WorkstreamSettingFields) {
		t.Fatal(flow.WorkstreamSettingFields)
	}
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	var views []flow.WorkstreamView
	h.eng.View(func(s *flow.State) { views = s.WorkstreamViews() })
	for _, view := range views {
		data, err := json.Marshal(view.Release)
		if err != nil {
			t.Fatal(err)
		}
		if view.Name == "example" && strings.Contains(string(data), "slice_gate") {
			t.Fatalf("unset workstream shows slice_gate: %s", data)
		}
		if view.Name == flow.DefaultWorkstream && !strings.Contains(string(data), `"slice_gate":true`) {
			t.Fatalf("gated workstream hides slice_gate: %s", data)
		}
	}
}

func TestSliceReleaseMarkProposalAndAmend(t *testing.T) {
	h := sliceGateHarness(t, 1, false, gateChain(true, false))
	if !h.slice("I1.1").Release || h.slice("I1.2").Release {
		t.Fatal(h.slice("I1.1"), h.slice("I1.2"))
	}
	data, err := json.Marshal(h.slice("I1.2"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"release":`) {
		t.Fatalf("unmarked slice JSON names release: %s", data)
	}

	h = amendHarness(t, false, true)
	claim := h.claim("laptop")
	h.ok(h.eng.Submit(ctx(), "laptop", "", claim.RunID, "agent/example"))
	h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/docs", 10, "example"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "pat"))
	plan, result := claimAmend(h, "planner", "", "I1")
	patch := amendPatch()
	patch[0].After, patch[1].After = []int{2}, []int{2}
	patch[0].Release, patch[1].Release = true, true
	h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", plan.RunID, "I1", patch))
	revision := h.item("I1").Amend.Revision
	h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
	if replaced, appended := h.slice("I1.1"), h.slice("I1.3"); !replaced.Release || !appended.Release || h.slice("I1.2").Release {
		t.Fatal(replaced, appended)
	}
	identicalReplay(h, "I1.3")
}

func TestSliceReleaseGateClearsDependentsOnReleased(t *testing.T) {
	h := sliceGateHarness(t, 0, true, gateChain(true, false))
	h.approveNext("I1.1", 11)
	if reason := flow.MergeReadinessBlocker(h.eng, "I1.1"); reason != "" || !h.item("I1").HoldsRelease {
		t.Fatal(reason, h.item("I1"))
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	if sl := h.slice("I1.1"); !sl.ReleasePending || sl.Released {
		t.Fatal(sl)
	}
	if h.slice("I1.2").Status != flow.SliceQueued || h.item("I1").Status != flow.ItemExecuting {
		t.Fatal(h.slice("I1.2"), h.item("I1"))
	}
	h.wantWaits("I1.2", "I1.1")
	h.wantUnclaimable()
	run, scoped := h.claimGateRelease("")
	if run.SliceID != "I1.1" || run.ItemID != "I1" || run.Stage != "release" {
		t.Fatal(run)
	}
	h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released))
	h.wantWaits("I1.2")
	if sl, it := h.slice("I1.1"), h.item("I1"); sl.ReleasePending || !sl.Released || it.HoldsRelease || it.Status != flow.ItemExecuting {
		t.Fatal(sl, it)
	}
	if attempts := h.releaseHistory().Attempts; len(attempts) != 0 {
		t.Fatal("slice release mixed into item release history", attempts)
	}
	var history flow.ReleaseHistory
	h.eng.View(func(s *flow.State) { history, _ = s.SliceReleaseHistoryOf("I1.1") })
	if len(history.Attempts) != 1 || history.Attempts[0].Outcome != "released" {
		t.Fatal(history)
	}
	h.approveNext("I1.2", 12)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
	h.wantDone("I1")
	identicalReplay(h, "I1.2")
}

func TestSliceReleaseGateFailedRaisesDecide(t *testing.T) {
	h := sliceGateHarness(t, 0, true, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	run, scoped := h.claimGateRelease("I1")
	if run.SliceID != "I1.1" {
		t.Fatal(run)
	}
	failure := raisedFlagID(t, h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, releaseFailed)))
	flag := h.gateFlag(failure)
	if flag.Ask != flow.AskDecide || flag.Subject != (flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}) || flag.Owner != "pat" ||
		!strings.Contains(flag.Question, "slice I1.1") || !strings.Contains(flag.Question, "run-again, release-done, drop") || strings.Contains(flag.Question, flow.ReleaseChoiceFixForward) {
		t.Fatal(flag)
	}
	h.wantWaits("I1.2", "I1.1")
	h.wantUnclaimable()
	_, err := h.eng.ResolveReleaseFailure(ctx(), "pat", "", failure, flow.ReleaseChoiceFixForward, "patch the deployment")
	h.wantConflictNaming(err, "slice")
	_, err = h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	h.wantConflictNaming(err, "I1.1")
	_, err = h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner"})
	wantCode(t, err, flow.CodeNoWork)
	h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", failure, "", "try again"))
	again, scoped := h.claimGateRelease("")
	if again.SliceID != "I1.1" || again.RunID == run.RunID {
		t.Fatal(again)
	}
	second := raisedFlagID(t, h.ok(h.eng.ReportRelease(scoped, "pat", "", again.RunID, releaseFailed)))
	h.wantWaits("I1.2", "I1.1")
	h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", second, flow.ReleaseChoiceReleaseDone, "verified by hand"))
	h.wantWaits("I1.2")
	if sl := h.slice("I1.1"); sl.ReleasePending || !sl.Released || sl.ReleaseFailure != "" {
		t.Fatal(sl)
	}
	if claim := h.claim("runner"); claim.SliceID != "I1.2" {
		t.Fatal(claim)
	}
	identicalReplay(h, "I1.1")
}

func TestSliceReleaseGateFailedDropEndsItem(t *testing.T) {
	h := sliceGateHarness(t, 0, true, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	run, scoped := h.claimGateRelease("")
	failure := raisedFlagID(t, h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, releaseFailed)))
	h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", failure, flow.ReleaseChoiceDrop, "abandon"))
	if it := h.item("I1"); it.Status != flow.ItemDropped || it.HoldsRelease || h.slice("I1.2").Status != flow.SliceDropped || h.releaseUsage() != 0 {
		t.Fatal(it, h.slice("I1.2"))
	}
	identicalReplay(h, "I1.2")
}

func TestSliceReleaseCountsAgainstReleaseLimit(t *testing.T) {
	h := gateHarness(t)
	h.backlog(2)
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
	h.setSliceGate(true)
	h.planGated("I2", 2, []flow.SliceSpec{{Title: "other", Repo: "acme/app", Approvers: []string{"rev"}}})
	h.approveNext("I2.1", 21)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", "pat"))
	if !h.item("I2").HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(h.item("I2"))
	}
	h.planGated("I1", 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	if reason := flow.MergeReadinessBlocker(h.eng, "I1.1"); reason != "no longer ready: waiting for a release slot" || h.item("I1").HoldsRelease {
		t.Fatal(reason, h.item("I1"))
	}
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I2"))
	if !h.item("I1").HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(h.item("I1"), h.usage())
	}
	if reason := flow.MergeReadinessBlocker(h.eng, "I1.1"); reason != "" {
		t.Fatal(reason)
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	run, scoped := h.claimGateRelease("")
	if run.SliceID != "I1.1" || h.releaseUsage() != 1 {
		t.Fatal(run, h.usage())
	}
	h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released))
	if h.releaseUsage() != 0 {
		t.Fatal(h.usage())
	}
	identicalReplay(h, "I1.1")
}

func TestSliceReleaseGateUnmarkedClearsAtMerge(t *testing.T) {
	t.Run("unmarked slice", func(t *testing.T) {
		h := sliceGateHarness(t, 0, true, gateChain(false, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.wantWaits("I1.2")
		if h.slice("I1.1").ReleasePending || h.item("I1").HoldsRelease {
			t.Fatal(h.slice("I1.1"), h.item("I1"))
		}
		if claim := h.claim("runner"); claim.SliceID != "I1.2" {
			t.Fatal(claim)
		}
		if eventCount(h, sliceReleaseEvents...) != 0 {
			t.Fatal("unmarked slice emitted slice release events")
		}
	})
	t.Run("item release with a marked slice", func(t *testing.T) {
		h := sliceGateHarness(t, 2, true, []flow.SliceSpec{
			{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
			{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}},
		})
		h.approveNext("I1.1", 11)
		h.approveNext("I1.2", 12)
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease || h.releaseUsage() != 1 {
			t.Fatal(it)
		}
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
		slice, scoped := h.claimGateRelease("I1")
		if slice.SliceID != "I1.1" {
			t.Fatal(slice)
		}
		h.ok(h.eng.ReportRelease(scoped, "pat", "", slice.RunID, released))
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
			t.Fatal(it)
		}
		item, scoped := h.claimGateRelease("I1")
		if item.SliceID != "" || item.ItemID != "I1" {
			t.Fatal(item)
		}
		h.signOff(scoped, item)
		h.wantDone("I1")
		if attempts := h.releaseHistory().Attempts; len(attempts) != 1 || attempts[0].RunID != item.RunID {
			t.Fatal(attempts)
		}
		identicalReplay(h, "I1.1")
	})
}

func TestSliceGateLandBeforeDependentsWithRelease(t *testing.T) {
	h := sliceGateHarness(t, 2, true, gateChain(false, false))
	h.approveNext("I1.1", 11)
	if reason := flow.MergeReadinessBlocker(h.eng, "I1.1"); reason != "" || !h.item("I1").HoldsRelease || h.item("I1").Status != flow.ItemExecuting {
		t.Fatal(reason, h.item("I1"))
	}
	if !h.mergeAsked("I1.1") {
		t.Fatal("no merge ask for the first slice")
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	h.approveNext("I1.2", 12)
	if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(it)
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
	run, scoped := h.claimGateRelease("")
	if run.SliceID != "" {
		t.Fatal(run)
	}
	h.signOff(scoped, run)
	h.wantDone("I1")
	identicalReplay(h, "I1.2")

	off := sliceGateHarness(t, 2, false, gateChain(false, false))
	off.approveNext("I1.1", 11)
	if reason := flow.MergeReadinessBlocker(off.eng, "I1.1"); !strings.Contains(reason, "waiting on a sibling that depends on this slice") || off.item("I1").HoldsRelease {
		t.Fatal(reason)
	}
}

func TestSliceGateApprovalWithdrawnKeepsReleaseSlot(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := gateHarness(t)
		h.backlog(2)
		h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
		h.setSliceGate(true)
		h.planGated("I1", 2, gateChain(false, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.approveNext("I1.2", 12)
		h.planGated("I2", 2, []flow.SliceSpec{{Title: "other", Repo: "acme/app", Approvers: []string{"rev"}}})
		h.approveNext("I2.1", 21)
		if h.item("I1").Status != flow.ItemReleasing || h.item("I2").Status != flow.ItemAwaitingRelease || h.releaseUsage() != 1 {
			t.Fatal(h.item("I1"), h.item("I2"))
		}
		return h
	}
	check := func(t *testing.T, h *harness) {
		t.Helper()
		if it := h.item("I1"); !it.HoldsRelease || it.Status != flow.ItemExecuting {
			t.Fatal(it)
		}
		if h.releaseUsage() != 1 || h.item("I2").Status != flow.ItemAwaitingRelease || h.item("I2").HoldsRelease {
			t.Fatal(h.usage(), h.item("I2"))
		}
		identicalReplay(h, "I1.2")
	}
	t.Run("new head", func(t *testing.T) {
		h := setup(t)
		h.ok(h.eng.PROpened(ctx(), "github", "", "I1.2", "acme/app", 12, "head-I1.2-new"))
		check(t, h)
	})
	t.Run("review required", func(t *testing.T) {
		h := setup(t)
		sl := h.slice("I1.2")
		decision := "REVIEW_REQUIRED"
		h.ok(h.eng.PRApprovalWithdrawn(ctx(), "github", "", "I1.2", "acme/app", 12, sl.PR.HeadSHA, sl.Version, &decision))
		check(t, h)
	})
}

func TestSliceGateMarkedFinalSliceDefersCompletion(t *testing.T) {
	t.Run("no item release", func(t *testing.T) {
		h := sliceGateHarness(t, 0, true, gateChain(true))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		if it := h.item("I1"); it.Status != flow.ItemExecuting || !it.HoldsRelease {
			t.Fatal(it)
		}
		run, scoped := h.claimGateRelease("")
		if run.SliceID != "I1.1" {
			t.Fatal(run)
		}
		h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released))
		h.wantDone("I1")
		if h.releaseUsage() != 0 {
			t.Fatal(h.usage())
		}
		identicalReplay(h, "I1.1")
	})
	t.Run("item release", func(t *testing.T) {
		h := sliceGateHarness(t, 2, true, gateChain(false, true))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.approveNext("I1.2", 12)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !h.slice("I1.2").ReleasePending {
			t.Fatal(it)
		}
		_, err := h.eng.ReleaseDone(ctx(), "pat", "", "I1")
		h.wantConflictNaming(err, "I1.2")
		run, scoped := h.claimGateRelease("I1")
		if run.SliceID != "I1.2" {
			t.Fatalf("item release claimed while the release of I1.2 was unclaimed: %+v", run)
		}
		_, err = h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
		h.wantConflictNaming(err, "I1.2")
		failure := raisedFlagID(t, h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, releaseFailed)))
		_, err = h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
		h.wantConflictNaming(err, "I1.2")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", failure, flow.ReleaseChoiceRunAgain, ""))
		run, scoped = h.claimGateRelease("I1")
		if run.SliceID != "I1.2" {
			t.Fatal(run)
		}
		h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released))
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
			t.Fatal(it)
		}
		item, scoped := h.claimGateRelease("I1")
		if item.SliceID != "" {
			t.Fatal(item)
		}
		h.signOff(scoped, item)
		h.wantDone("I1")
		identicalReplay(h, "I1.2")
	})
}

func TestSliceGateSwitchedOffMidFlight(t *testing.T) {
	mergedThenOff := func(t *testing.T) *harness {
		h := sliceGateHarness(t, 0, true, gateChain(true, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.setSliceGate(false)
		h.wantWaits("I1.2", "I1.1")
		h.wantUnclaimable()
		return h
	}
	t.Run("released", func(t *testing.T) {
		h := mergedThenOff(t)
		run, scoped := h.claimGateRelease("")
		if run.SliceID != "I1.1" {
			t.Fatal(run)
		}
		h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, released))
		h.wantWaits("I1.2")
		h.approveNext("I1.2", 12)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
		h.wantDone("I1")
		if h.releaseUsage() != 0 {
			t.Fatal(h.usage())
		}
		identicalReplay(h, "I1.2")
	})
	t.Run("failed then finished by hand", func(t *testing.T) {
		h := mergedThenOff(t)
		run, scoped := h.claimGateRelease("")
		failure := raisedFlagID(t, h.ok(h.eng.ReportRelease(scoped, "pat", "", run.RunID, releaseFailed)))
		h.wantWaits("I1.2", "I1.1")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", failure, flow.ReleaseChoiceReleaseDone, "checked by hand"))
		h.wantWaits("I1.2")
		if h.item("I1").HoldsRelease {
			t.Fatal(h.item("I1"))
		}
		identicalReplay(h, "I1.2")
	})
	t.Run("off between approval and merge", func(t *testing.T) {
		h := gateHarness(t)
		h.backlog(2)
		h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
		h.setSliceGate(true)
		h.planGated("I1", 0, gateChain(true, false))
		h.approveNext("I1.1", 11)
		if !h.item("I1").HoldsRelease {
			t.Fatal(h.item("I1"))
		}
		h.planGated("I2", 2, []flow.SliceSpec{{Title: "other", Repo: "acme/app", Approvers: []string{"rev"}}})
		h.approveNext("I2.1", 21)
		if h.item("I2").Status != flow.ItemAwaitingRelease {
			t.Fatal(h.item("I2"))
		}
		h.setSliceGate(false)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.wantWaits("I1.2")
		if it := h.item("I1"); it.HoldsRelease || h.slice("I1.1").ReleasePending {
			t.Fatal("slot stranded after the gate was switched off before the merge", it)
		}
		if it := h.item("I2"); it.Status != flow.ItemReleasing || !it.HoldsRelease || h.releaseUsage() != 1 {
			t.Fatal("freed slot was not refilled", it, h.usage())
		}
		identicalReplay(h, "I1.2")
	})
	t.Run("off before the merge", func(t *testing.T) {
		h := sliceGateHarness(t, 0, false, gateChain(true, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.wantWaits("I1.2")
		if eventCount(h, sliceReleaseEvents...) != 0 || h.item("I1").HoldsRelease {
			t.Fatal("marked slice under the gate off emitted slice release events")
		}
	})
}

func runChainedPair(t *testing.T, marked bool) []flow.Event {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.planGated("I1", 1, gateChain(marked, false))
	for _, id := range []string{"I1.1", "I1.2"} {
		claim := h.claim("runner")
		if claim.SliceID != id {
			t.Fatalf("claimed %s, want %s", claim.SliceID, id)
		}
		h.toReview(id)
		h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev"))
		h.ok(h.eng.PRMerged(ctx(), "github", "", id, ""))
		if id == "I1.1" {
			h.wantWaits("I1.2")
		}
	}
	h.wantDone("I1")
	var views []flow.WorkstreamView
	h.eng.View(func(s *flow.State) { views = s.WorkstreamViews() })
	if data, _ := json.Marshal(views[0].Release); strings.Contains(string(data), "slice_gate") {
		t.Fatalf("settings JSON names slice_gate: %s", data)
	}
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func normalisedAfterProposal(t *testing.T, events []flow.Event) []string {
	t.Helper()
	start := slices.IndexFunc(events, func(e flow.Event) bool { return e.Type == flow.EvPlanProposed })
	if start < 0 {
		t.Fatal("no plan_proposed event")
	}
	var out []string
	for _, event := range events[start+1:] {
		if slices.Contains(sliceReleaseEvents, event.Type) {
			t.Fatalf("slice release event %s with the gate unset", event.Type)
		}
		var data map[string]any
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		delete(data, "token_hash")
		normal, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, event.Type+" "+event.Actor+" "+string(normal))
	}
	return out
}

func TestSliceGateOffUnchanged(t *testing.T) {
	marked := normalisedAfterProposal(t, runChainedPair(t, true))
	unmarked := normalisedAfterProposal(t, runChainedPair(t, false))
	if !slices.Equal(marked, unmarked) {
		t.Fatalf("a marked slice changed events with the gate unset:\n%s\n---\n%s", strings.Join(marked, "\n"), strings.Join(unmarked, "\n"))
	}
}

func TestSliceReleaseGateReplay(t *testing.T) {
	t.Run("gate on and off rebuild the live state", func(t *testing.T) {
		on := sliceGateHarness(t, 0, true, gateChain(true, false))
		on.approveNext("I1.1", 11)
		on.ok(on.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		run, scoped := on.claimGateRelease("")
		on.ok(on.eng.ReportRelease(scoped, "pat", "", run.RunID, releaseFailed))
		identicalReplay(on, "I1.1")
		off := sliceGateHarness(t, 0, false, gateChain(true, false))
		off.approveNext("I1.1", 11)
		off.ok(off.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		identicalReplay(off, "I1.2")
	})
	t.Run("log written before the gate", func(t *testing.T) {
		file, err := os.Open("testdata/pre_slice_release_gate.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		state := flow.NewState()
		var types []string
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
		for scanner.Scan() {
			var event flow.Event
			if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
				t.Fatal(err)
			}
			if err := state.Apply(event); err != nil {
				t.Fatal(err)
			}
			types = append(types, event.Type)
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{flow.EvWorkstreamReleaseSet, flow.EvWorkstreamSettingsInherited, flow.EvPRMerged, flow.EvReleaseClaimed, flow.EvReleaseDone} {
			if !slices.Contains(types, want) {
				t.Fatalf("fixture lacks %s", want)
			}
		}
		got, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile("testdata/pre_slice_release_gate.golden.json")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(append(got, '\n'), want) {
			t.Fatalf("old log replayed to a different state:\n%s", got)
		}
		ws := state.Workstreams[flow.DefaultWorkstream]
		if settings := ws.ReleaseSettings(); !reflect.DeepEqual(settings, flow.ReleaseSettings{ClaimTiers: "2_and_3"}) {
			t.Fatal(settings)
		}
		if sources := ws.SourcesForSettings(); sources["release.claim_tiers"] != flow.SettingSourceBuiltIn || sources["release.slice_gate"] != flow.SettingSourceBuiltIn {
			t.Fatal(sources)
		}
		for _, sl := range state.Slices {
			if sl.Release || sl.ReleasePending || sl.Released {
				t.Fatal(sl)
			}
		}
	})
}

func TestSliceGateDroppedApprovedMarkedSliceFreesSlot(t *testing.T) {
	h := sliceGateHarness(t, 0, true, []flow.SliceSpec{
		{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
		{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}},
	})
	h.approveNext("I1.1", 11)
	if !h.item("I1").HoldsRelease {
		t.Fatal(h.item("I1"))
	}
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", "moved elsewhere"))
	if it := h.item("I1"); it.HoldsRelease || it.Status != flow.ItemExecuting || h.releaseUsage() != 0 {
		t.Fatal("dropping the approved marked slice stranded its slot", it)
	}
	identicalReplay(h, "I1.2")
}
