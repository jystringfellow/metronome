package flow_test

import (
	"bufio"
	"bytes"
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
