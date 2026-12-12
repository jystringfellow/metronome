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
	"github.com/jystringfellow/metronome/internal/store"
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

func sliceGateHarness(t *testing.T, tier int, specs []flow.SliceSpec) *harness {
	t.Helper()
	h := gateHarness(t)
	h.backlog(1)
	h.planGated("I1", tier, specs)
	return h
}

func (h *harness) wantWaits(id string, waits ...string) {
	h.t.Helper()
	if got := h.slice(id).WaitsOn; !slices.Equal(got, waits) {
		h.t.Fatalf("%s waits on %v, want %v", id, got, waits)
	}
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
	before := eventCount(h, flow.EvWorkstreamReleaseSet)
	_, err := h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(true)})
	wantCode(t, err, flow.CodeInvalid)
	if !strings.Contains(err.Error(), "not yet implemented") || eventCount(h, flow.EvWorkstreamReleaseSet) != before {
		t.Fatal(err)
	}
	own, set := payload(h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)})))
	if !slices.Equal(own, []string{"release.slice_gate"}) || set["slice_gate"] != nil || set["claim_tiers"] != "2_and_3" {
		t.Fatal(own, set)
	}
	own, set = payload(h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{ClaimTiers: new("all")})))
	if !slices.Equal(own, []string{"release.claim_tiers", "release.slice_gate"}) || set["slice_gate"] != nil || set["claim_tiers"] != "all" {
		t.Fatal(own, set)
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", flow.DefaultWorkstream, []string{"release.slice_gate"}))
	if got, src := settings(), sources(); got.SliceGate || got.ClaimTiers != "all" || src["release.slice_gate"] != flow.SettingSourceBuiltIn || src["release.claim_tiers"] != flow.SettingSourceWorkstream {
		t.Fatal(got, src)
	}
	h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)}))
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", flow.DefaultWorkstream, []string{"release.claim_tiers"}))
	if got, src := settings(), sources(); got.SliceGate || got.ClaimTiers != "2_and_3" || src["release.slice_gate"] != flow.SettingSourceWorkstream || src["release.claim_tiers"] != flow.SettingSourceBuiltIn {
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
		if strings.Contains(string(data), "slice_gate") {
			t.Fatalf("workstream %s shows slice_gate: %s", view.Name, data)
		}
	}
}

func TestSliceReleaseMarkProposalAndAmend(t *testing.T) {
	h := sliceGateHarness(t, 1, gateChain(true, false))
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
	t.Run("gate off rebuilds the live state", func(t *testing.T) {
		h := sliceGateHarness(t, 0, gateChain(true, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		identicalReplay(h, "I1.2")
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
			if sl.Release {
				t.Fatal(sl)
			}
		}
	})
}

var sliceReleaseEvents = []string{flow.EvSliceReleasePending, flow.EvReleaseSlotHeld, flow.EvReleaseSlotFreed}

// enableSliceGate records the gate as on by rewriting the log; the setter refuses true.
func (h *harness) enableSliceGate() {
	h.t.Helper()
	h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)}))
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Type != flow.EvWorkstreamReleaseSet {
		h.t.Fatalf("last event is %s, want %s", last.Type, flow.EvWorkstreamReleaseSet)
	}
	var data map[string]json.RawMessage
	var settings map[string]any
	if err := json.Unmarshal(last.Data, &data); err != nil {
		h.t.Fatal(err)
	}
	if err := json.Unmarshal(data["settings"], &settings); err != nil {
		h.t.Fatal(err)
	}
	settings["slice_gate"] = true
	data["settings"], _ = json.Marshal(settings)
	events[len(events)-1].Data, _ = json.Marshal(data)
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
	var on bool
	h.eng.View(func(s *flow.State) { on = s.Workstreams[flow.DefaultWorkstream].ReleaseSettings().SliceGate })
	if !on {
		h.t.Fatal("slice gate not on after reload")
	}
}

func gatedHarness(t *testing.T, tier int, specs []flow.SliceSpec) *harness {
	t.Helper()
	h := gateHarness(t)
	h.enableSliceGate()
	h.backlog(1)
	h.planGated("I1", tier, specs)
	return h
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

func (h *harness) wantItemReleaseRefused(item, slice string) {
	h.t.Helper()
	_, err := h.eng.ReleaseDone(ctx(), "pat", "", item)
	h.wantConflictNaming(err, slice)
	if claim, _ := h.claimSliceRelease(item); claim.SliceID != slice {
		h.t.Fatalf("item release claimed while the release of %s was pending: %+v", slice, claim)
	}
	_, err = h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: item})
	h.wantConflictNaming(err, "item "+item+" waits on the release of slice "+slice)
}

func (h *harness) claimSliceRelease(item string) (flow.ReleaseClaim, context.Context) {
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

func (h *harness) recorded(eventType string) []map[string]any {
	h.t.Helper()
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	var out []map[string]any
	for _, event := range events {
		if event.Type == eventType {
			var data map[string]any
			if err := json.Unmarshal(event.Data, &data); err != nil {
				h.t.Fatal(err)
			}
			out = append(out, data)
		}
	}
	return out
}

func (h *harness) sliceReleaseHistory(id string) flow.ReleaseHistory {
	h.t.Helper()
	var history flow.ReleaseHistory
	h.eng.View(func(s *flow.State) { history, _ = s.SliceReleaseHistoryOf(id) })
	return history
}

func (h *harness) openFlags() int {
	open := 0
	h.eng.View(func(s *flow.State) {
		for _, f := range s.Flags {
			if !f.Closed {
				open++
			}
		}
	})
	return open
}

func (h *harness) sliceView(id string) flow.Slice {
	var out flow.Slice
	h.eng.View(func(s *flow.State) { out = s.SliceView(id) })
	return out
}

func (h *harness) itemView(id string) flow.Item {
	var out flow.Item
	h.eng.View(func(s *flow.State) { out = s.ItemView(id) })
	return out
}

func TestSliceGateHoldsDependentsAtMerge(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	if reason := flow.MergeReadinessBlocker(h.eng, "I1.1"); reason != "" || !h.item("I1").HoldsRelease {
		t.Fatal(reason, h.item("I1"))
	}
	result := h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	pending := slices.IndexFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvSliceReleasePending })
	merged := slices.IndexFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvPRMerged })
	if pending < 0 || merged < 0 || pending > merged {
		t.Fatalf("slice_release_pending at %d, pr_merged at %d", pending, merged)
	}
	if sl := h.slice("I1.1"); !sl.ReleasePending || sl.Status != flow.SliceMerged {
		t.Fatal(sl)
	}
	if h.slice("I1.2").Status != flow.SliceQueued || h.item("I1").Status != flow.ItemExecuting {
		t.Fatal(h.slice("I1.2"), h.item("I1"))
	}
	h.wantWaits("I1.2", "I1.1")
	if got := h.sliceView("I1.2").WaitsFor; !slices.Equal(got, []string{"release of I1.1"}) {
		t.Fatal(got)
	}
	h.wantUnclaimable()
	identicalReplay(h, "I1.2")
}

func TestSliceReleaseGateUnmarkedClearsAtMerge(t *testing.T) {
	t.Run("unmarked slice", func(t *testing.T) {
		h := gatedHarness(t, 0, gateChain(false, false))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.wantWaits("I1.2")
		if h.slice("I1.1").ReleasePending || h.item("I1").HoldsRelease || len(h.sliceView("I1.2").WaitsFor) != 0 {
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
		h := gatedHarness(t, 2, []flow.SliceSpec{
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
		h.wantItemReleaseRefused("I1", "I1.1")
		it := h.itemView("I1")
		if it.Status != flow.ItemReleasing || !it.HoldsRelease || h.releaseUsage() != 1 {
			t.Fatal(it)
		}
		if it.ReleaseWait == nil || it.ReleaseWait.Kind != "slice" || it.ReleaseWait.Text != "Waiting on the release of slice I1.1" {
			t.Fatal(it.ReleaseWait)
		}
		identicalReplay(h, "I1.1")
	})
}

func TestSliceGateMarkedFinalSliceDefersCompletion(t *testing.T) {
	t.Run("no item release", func(t *testing.T) {
		h := gatedHarness(t, 0, gateChain(true))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		if it := h.item("I1"); it.Status != flow.ItemExecuting || !it.HoldsRelease || !h.slice("I1.1").ReleasePending || h.releaseUsage() != 1 {
			t.Fatal(it, h.usage())
		}
		h.wantItemReleaseRefused("I1", "I1.1")
		identicalReplay(h, "I1.1")
	})
	t.Run("item release", func(t *testing.T) {
		h := gatedHarness(t, 2, gateChain(false, true))
		h.approveNext("I1.1", 11)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
		h.approveNext("I1.2", 12)
		h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !h.slice("I1.2").ReleasePending {
			t.Fatal(it)
		}
		h.wantItemReleaseRefused("I1", "I1.2")
		if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease {
			t.Fatal(it)
		}
		identicalReplay(h, "I1.2")
	})
}

func TestSliceReleaseCountsAgainstReleaseLimit(t *testing.T) {
	h := gateHarness(t)
	h.backlog(2)
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
	h.enableSliceGate()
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
	if !h.slice("I1.1").ReleasePending || h.releaseUsage() != 1 {
		t.Fatal(h.slice("I1.1"), h.usage())
	}
	if it := h.item("I1"); it.Status != flow.ItemExecuting || !it.HoldsRelease || h.releaseUsage() != 1 || eventCount(h, flow.EvReleaseSlotHeld) != 1 {
		t.Fatal(it, h.usage())
	}
	identicalReplay(h, "I1.1")
}

func TestSliceGateApprovalWithdrawnKeepsReleaseSlot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withdraw func(h *harness)
	}{
		{"new head", func(h *harness) { h.ok(h.eng.PROpened(ctx(), "github", "", "I1.2", "acme/app", 12, "head-I1.2-new")) }},
		{"review required", func(h *harness) {
			sl, decision := h.slice("I1.2"), "REVIEW_REQUIRED"
			h.ok(h.eng.PRApprovalWithdrawn(ctx(), "github", "", "I1.2", "acme/app", 12, sl.PR.HeadSHA, sl.Version, &decision))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := gateHarness(t)
			h.backlog(2)
			h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
			h.enableSliceGate()
			h.planGated("I1", 2, []flow.SliceSpec{
				{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
				{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}},
			})
			h.approveNext("I1.1", 11)
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
			taken := eventCount(h, flow.EvReleaseSlotTaken)
			h.approveNext("I1.2", 12)
			if it := h.item("I1"); it.Status != flow.ItemReleasing || h.releaseUsage() != 1 || eventCount(h, flow.EvReleaseSlotHeld) != 1 || eventCount(h, flow.EvReleaseSlotTaken) != taken+1 {
				t.Fatal("the item-level release took a second slot", it, h.usage())
			}
			h.planGated("I2", 2, []flow.SliceSpec{{Title: "other", Repo: "acme/app", Approvers: []string{"rev"}}})
			h.approveNext("I2.1", 21)
			if h.item("I1").Status != flow.ItemReleasing || h.item("I2").Status != flow.ItemAwaitingRelease || h.releaseUsage() != 1 {
				t.Fatal(h.item("I1"), h.item("I2"))
			}
			tc.withdraw(h)
			if it := h.item("I1"); !it.HoldsRelease || it.Status != flow.ItemExecuting || !h.slice("I1.1").ReleasePending {
				t.Fatal(it)
			}
			if h.releaseUsage() != 1 || h.item("I2").Status != flow.ItemAwaitingRelease || h.item("I2").HoldsRelease {
				t.Fatal(h.usage(), h.item("I2"))
			}
			identicalReplay(h, "I1.2")
		})
	}
}

func TestSliceGateDroppedApprovedMarkedSliceFreesSlot(t *testing.T) {
	h := gatedHarness(t, 0, []flow.SliceSpec{
		{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
		{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}},
	})
	h.approveNext("I1.1", 11)
	if !h.item("I1").HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(h.item("I1"))
	}
	h.ok(h.eng.DropSlice(ctx(), "pat", "", "I1.1", "moved elsewhere"))
	if it := h.item("I1"); it.HoldsRelease || it.Status != flow.ItemExecuting || h.releaseUsage() != 0 {
		t.Fatal("dropping the approved marked slice stranded its slot", it)
	}
	if eventCount(h, flow.EvReleaseSlotFreed) != 1 {
		t.Fatal("no release_slot_freed recorded")
	}
	identicalReplay(h, "I1.2")
}

func TestSliceGateOffUnchangedRecordsNoGateEvents(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  bool
	}{{"unset", false}, {"false", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := gateHarness(t)
			if tc.set {
				h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)}))
			}
			h.backlog(1)
			h.planGated("I1", 0, gateChain(true, true))
			h.approveNext("I1.1", 11)
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
			h.wantWaits("I1.2")
			h.approveNext("I1.2", 12)
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
			h.wantDone("I1")
			if n := eventCount(h, flow.EvSliceReleasePending, flow.EvReleaseSlotHeld, flow.EvReleaseSlotFreed); n != 0 {
				t.Fatalf("%d slice gate events with the gate off", n)
			}
		})
	}
}

func TestSliceGateSiblingWithdrawalKeepsApprovedMarkedSliceSlot(t *testing.T) {
	for _, tc := range []struct {
		name, slice   string
		number, usage int
	}{{"unmarked sibling", "I1.2", 12, 1}, {"the marked slice", "I1.1", 11, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			h := gatedHarness(t, 0, []flow.SliceSpec{
				{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
				{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}},
			})
			h.approveNext("I1.1", 11)
			h.approveNext("I1.2", 12)
			if !h.item("I1").HoldsRelease || h.releaseUsage() != 1 {
				t.Fatal(h.item("I1"), h.usage())
			}
			h.ok(h.eng.PROpened(ctx(), "github", "", tc.slice, "acme/app", tc.number, "head-"+tc.slice+"-new"))
			keeps := tc.usage == 1
			if it := h.item("I1"); it.HoldsRelease != keeps || h.releaseUsage() != tc.usage || (keeps && h.slice("I1.1").Status != flow.SliceApproved) {
				t.Fatalf("withdrawing %s left HoldsRelease %v, want %v", tc.slice, it.HoldsRelease, keeps)
			}
			identicalReplay(h, "I1.1")
		})
	}
}

func TestSliceGateAmendKeepsWaitOnPendingRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
		waits  []string
	}{{"release pending", true, []string{"I1.1"}}, {"no release pending", false, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			h := gateHarness(t)
			h.enableSliceGate()
			h.backlog(1)
			h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
			decisions := []flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{2}}}
			h.ok(h.eng.ProposePlanWithDecisions(ctx(), "planner", "", "I1", gateChain(tc.marked, false), decisions, ""))
			tier, revision := 0, h.item("I1").ProposalRevision
			h.ok(h.eng.ApprovePlanDecisions(ctx(), "pat", "", "I1", &tier, &revision, nil))
			h.approveNext("I1.1", 11)
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
			decideAmend(h, "", 1, "JSON")
			plan, result := claimAmend(h, "planner", "", "I1")
			patch := []flow.SliceSpec{{Replaces: 2, Title: "slice 2 revised", Repo: "acme/app", Approvers: []string{"rev"}, After: []int{1}}}
			h.ok(h.eng.ProposePlanForRun(amendToken(h, result), "planner", "", plan.RunID, "I1", patch))
			revision = h.item("I1").Amend.Revision
			h.ok(h.eng.ApprovePlanAtRevision(ctx(), "pat", "", "I1", nil, &revision))
			h.wantWaits("I1.2", tc.waits...)
			if got := h.sliceView("I1.2").WaitsFor; tc.marked != slices.Equal(got, []string{"release of I1.1"}) {
				t.Fatal(got)
			}
			identicalReplay(h, "I1.2")
		})
	}
}

func TestSliceGateItemReleaseSlotKeptForPendingSlice(t *testing.T) {
	h := gatedHarness(t, 2, []flow.SliceSpec{
		{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}},
		{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}, Release: true},
	})
	h.approveNext("I1.1", 11)
	h.approveNext("I1.2", 12)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
	if it := h.item("I1"); it.Status != flow.ItemReleasing || it.SliceReleaseSlot || !h.slice("I1.2").ReleasePending || eventCount(h, flow.EvReleaseSlotHeld) != 0 {
		t.Fatal("slot not taken through release_slot_taken", it)
	}
	h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 11, "head-I1.1-new"))
	if it := h.item("I1"); !it.HoldsRelease || it.Status != flow.ItemExecuting || h.releaseUsage() != 1 {
		t.Fatal("withdrawing a sibling freed the slot a pending slice release needs", it, h.usage())
	}
	identicalReplay(h, "I1.2")
}

func TestSliceGateWithdrawalKeepsSlotWhileASiblingNeedsIt(t *testing.T) {
	for _, origin := range []string{"release_slot_held", "release_slot_taken", "item-level"} {
		for _, sibling := range []struct {
			name   string
			marked bool
			merged bool
			keeps  bool
		}{
			{"release pending", true, true, true},
			{"merged with Release required", false, true, true},
			{"approved and marked", true, false, true},
			{"none", false, false, false},
		} {
			t.Run(origin+"/"+sibling.name, func(t *testing.T) {
				h := gateHarness(t)
				h.backlog(2)
				if origin == "item-level" {
					h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", flow.DefaultWorkstream, flow.PartialLimits{Release: intp(1)}))
				}
				h.enableSliceGate()
				if origin == "item-level" {
					h.planGated("I2", 2, []flow.SliceSpec{{Title: "other", Repo: "acme/app", Approvers: []string{"rev"}}})
					h.approveNext("I2.1", 21)
					h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", "pat"))
				}
				h.planGated("I1", 2, []flow.SliceSpec{
					{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}, Release: origin == "release_slot_held"},
					{Title: "slice 2", Repo: "acme/app", Approvers: []string{"rev"}, Release: sibling.marked},
				})
				h.approveNext("I1.1", 11)
				h.approveNext("I1.2", 12)
				if origin == "item-level" {
					if h.item("I1").Status != flow.ItemAwaitingRelease {
						t.Fatal(h.item("I1"))
					}
					h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I2"))
				}
				if it := h.item("I1"); it.Status != flow.ItemReleasing || !it.HoldsRelease || it.SliceReleaseSlot != (origin == "release_slot_held") {
					t.Fatal("slot not taken through", origin, it)
				}
				if sibling.merged {
					h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
				}
				h.ok(h.eng.PROpened(ctx(), "github", "", "I1.1", "acme/app", 11, "head-I1.1-new"))
				want := 0
				if sibling.keeps {
					want = 1
				}
				if it := h.item("I1"); it.Status != flow.ItemExecuting || it.HoldsRelease != sibling.keeps || h.releaseUsage() != want {
					t.Fatalf("withdrawing slice 1 left HoldsRelease %v, want %v (usage %d)", it.HoldsRelease, sibling.keeps, h.releaseUsage())
				}
				identicalReplay(h, "I1.1")
			})
		}
	}
}

func TestSliceGateExecutingItemWaitsOnPendingSliceRelease(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	want := &flow.ReleaseWait{Kind: "slice", Text: "Waiting on the release of slice I1.1"}
	if it, got := h.item("I1"), h.releaseWait("I1"); it.Status != flow.ItemExecuting || it.ReleaseRunID != "" || !reflect.DeepEqual(got, want) {
		t.Fatal(it.Status, got)
	}
	identicalReplay(h, "I1.1")
}

func TestSliceGateExplicitClaimWaitsOnPendingRelease(t *testing.T) {
	for _, marked := range []bool{true, false} {
		t.Run(fmt.Sprint("release pending ", marked), func(t *testing.T) {
			h := gatedHarness(t, 0, gateChain(marked, false))
			h.approveNext("I1.1", 11)
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
			_, err := h.eng.Claim(ctx(), "runner", "", "runner", "", "I1.2")
			if marked {
				h.wantConflictNaming(err, "slice I1.2 waits on the release of slice I1.1")
			} else if err != nil || h.slice("I1.2").Status != flow.SliceRunning {
				t.Fatal(err, h.slice("I1.2"))
			}
			identicalReplay(h, "I1.2")
		})
	}
}

func TestSliceReleaseClaimAuto(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	claim, _ := h.claimSliceRelease("")
	if claim.SliceID != "I1.1" || claim.ItemID != "I1" || claim.Stage != "release" {
		t.Fatal(claim)
	}
	h.wantSliceReleaseRun(claim, "I1.1")
	if _, err := h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner"}); err == nil {
		t.Fatal("claimed the release of I1.1 twice")
	}
	identicalReplay(h, "I1.1")
}

func TestSliceReleaseClaimExplicitItem(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	claim, _ := h.claimSliceRelease("I1")
	if claim.SliceID != "I1.1" || claim.ItemID != "I1" {
		t.Fatal(claim)
	}
	h.wantSliceReleaseRun(claim, "I1.1")
	_, err := h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	h.wantConflictNaming(err, "item I1 waits on the release of slice I1.1")
	identicalReplay(h, "I1.1")
}

func (h *harness) wantSliceReleaseRun(claim flow.ReleaseClaim, slice string) {
	h.t.Helper()
	var run flow.Run
	h.eng.View(func(s *flow.State) { run = *s.Runs[claim.RunID] })
	if run.ReleaseSlice != slice || run.Stage != "release" || h.slice(slice).ReleaseRunID != claim.RunID || h.item(claim.ItemID).ReleaseRunID != "" {
		h.t.Fatal(run, h.slice(slice))
	}
	claimed := h.recorded(flow.EvReleaseClaimed)
	if len(claimed) == 0 || claimed[len(claimed)-1]["slice_id"] != slice {
		h.t.Fatal(claimed)
	}
}

func TestSliceReleaseReleasedClearsDependents(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	h.wantWaits("I1.2", "I1.1")
	_, err := h.eng.Claim(ctx(), "runner", "", "runner", "", "I1.2")
	h.wantConflictNaming(err, "I1.1")
	claim, scoped := h.claimSliceRelease("")
	h.ok(h.eng.ReportRelease(scoped, "pat", "", claim.RunID, released))
	reported := h.recorded(flow.EvReleaseReported)
	if len(reported) != 1 || reported[0]["slice_id"] != "I1.1" || reported[0]["outcome"] != "released" {
		t.Fatal(reported)
	}
	h.wantWaits("I1.2")
	if sl := h.slice("I1.1"); sl.ReleasePending || !sl.Released || sl.ReleaseRunID != "" || sl.LastRelease == nil || sl.LastRelease.Outcome != "released" {
		t.Fatal(sl)
	}
	if it := h.item("I1"); it.Status != flow.ItemExecuting || it.HoldsRelease || h.releaseUsage() != 0 {
		t.Fatal(it, h.usage())
	}
	if history := h.sliceReleaseHistory("I1.1"); len(history.Attempts) != 1 || history.Attempts[0].RunID != claim.RunID || history.Attempts[0].Outcome != "released" {
		t.Fatal(history)
	}
	if attempts := h.releaseHistory().Attempts; len(attempts) != 0 {
		t.Fatal("slice release in the item release history", attempts)
	}
	if claim := h.claim("runner"); claim.SliceID != "I1.2" {
		t.Fatal(claim)
	}
	identicalReplay(h, "I1.2")
}

func TestSliceReleaseFailedKeepsReleasePending(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	flags := h.openFlags()
	first, scoped := h.claimSliceRelease("")
	result := h.ok(h.eng.ReportRelease(scoped, "pat", "", first.RunID, releaseFailed))
	if slices.ContainsFunc(result.Events, func(e flow.Event) bool { return e.Type == flow.EvFlagRaised }) || h.openFlags() != flags {
		t.Fatal("a failed slice release raised an ask", result.Events)
	}
	if reported := h.recorded(flow.EvReleaseReported); len(reported) != 1 || reported[0]["slice_id"] != "I1.1" || reported[0]["outcome"] != "failed" {
		t.Fatal(reported)
	}
	if sl := h.slice("I1.1"); !sl.ReleasePending || sl.Released || sl.ReleaseRunID != "" || sl.LastRelease == nil || sl.LastRelease.Outcome != "failed" {
		t.Fatal(sl)
	}
	h.wantWaits("I1.2", "I1.1")
	h.wantUnclaimable()
	if it := h.item("I1"); !it.HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(it)
	}
	second, scoped := h.claimSliceRelease("")
	if second.SliceID != "I1.1" || second.RunID == first.RunID {
		t.Fatal(second)
	}
	h.ok(h.eng.ReportRelease(scoped, "pat", "", second.RunID, released))
	history := h.sliceReleaseHistory("I1.1")
	if len(history.Attempts) != 2 || history.Attempts[0].Outcome != "failed" || history.Attempts[1].Outcome != "released" {
		t.Fatal(history)
	}
	h.wantWaits("I1.2")
	identicalReplay(h, "I1.1")
}

func TestSliceReleaseFinalSliceFinishesItem(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(false, true))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	h.approveNext("I1.2", 12)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.2", "pat"))
	if it := h.item("I1"); it.Status != flow.ItemExecuting || !it.HoldsRelease || h.releaseUsage() != 1 {
		t.Fatal(it)
	}
	claim, scoped := h.claimSliceRelease("")
	h.ok(h.eng.ReportRelease(scoped, "pat", "", claim.RunID, released))
	h.wantDone("I1")
	if it := h.item("I1"); it.HoldsRelease || it.SliceReleaseSlot || h.releaseUsage() != 0 {
		t.Fatal(it, h.usage())
	}
	identicalReplay(h, "I1.2")
}

func TestSliceReleaseFlagRaisesSliceAsk(t *testing.T) {
	h := gatedHarness(t, 0, gateChain(true, false))
	h.approveNext("I1.1", 11)
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "pat"))
	claim, scoped := h.claimSliceRelease("")
	h.ok(h.eng.FlagRun(scoped, "pat", "", claim.RunID, flow.AskDecide, "Which region first?", ""))
	var open []flow.Flag
	h.eng.View(func(s *flow.State) {
		for _, f := range s.Flags {
			if !f.Closed {
				open = append(open, *f)
			}
		}
	})
	if len(open) != 1 || open[0].Subject != (flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}) {
		t.Fatal(open)
	}
	if sl := h.slice("I1.1"); sl.ReleaseRunID != "" || sl.LastRelease == nil || sl.LastRelease.Outcome != "dropped" {
		t.Fatal(sl)
	}
	_, err := h.eng.ClaimRelease(ctx(), "pat", "", flow.ReleaseClaimRequest{Runner: "release-runner", Item: "I1"})
	h.wantConflictNaming(err, "slice I1.1 waits on ask "+open[0].ID)
	identicalReplay(h, "I1.1")
}
