package flow_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestClassicProtectionSettingAndInherit(t *testing.T) {
	h := newHarness(t, nil)
	check := func(eng *flow.Engine, name, value, source string) {
		t.Helper()
		view := workstreamView(eng, name)
		if view.Merge.ClassicProtection != value || view.Merge.EvaluatesClassicProtection() != (value == "evaluate") || view.Sources["merge.classic_protection"] != source {
			t.Fatal(view.Merge, view.Sources)
		}
	}
	check(h.eng, "default", "", flow.SettingSourceBuiltIn)
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{ClassicProtection: new("evaluate")}))
	if result := h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{ClassicProtection: new("evaluate")})); len(result.Events) != 0 {
		t.Fatal("unchanged setting emitted events")
	}
	check(h.eng, "default", "evaluate", flow.SettingSourceWorkstream)
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.classic_protection"}))
	check(h.eng, "default", "", flow.SettingSourceBuiltIn)
	check(h.reload(), "default", "", flow.SettingSourceBuiltIn)
	_, err := h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{ClassicProtection: new("other")})
	if err == nil || !strings.Contains(err.Error(), "invalid classic_protection") {
		t.Fatal(err)
	}
	if _, err := (flow.WorkstreamDefaults{Merge: flow.PartialMergeSettings{ClassicProtection: new("other")}}).Canonical(); err == nil || !strings.Contains(err.Error(), "invalid classic_protection") {
		t.Fatal(err)
	}

	inherited := newHarness(t, func(cfg *flow.Config) {
		cfg.WorkstreamDefaults.Merge = flow.PartialMergeSettings{ClassicProtection: new("evaluate")}
	})
	inherited.workstream("example", flow.PartialLimits{})
	check(inherited.eng, "example", "evaluate", flow.SettingSourceDefaults)
	inherited.ok(inherited.eng.SetMergeSettings(ctx(), "operator", "", "example", flow.PartialMergeSettings{ClassicProtection: new("refuse")}))
	check(inherited.eng, "example", "", flow.SettingSourceWorkstream)
	check(inherited.reload(), "example", "", flow.SettingSourceWorkstream)
	inherited.ok(inherited.eng.InheritWorkstreamSettings(ctx(), "operator", "", "example", []string{"merge.classic_protection"}))
	check(inherited.eng, "example", "evaluate", flow.SettingSourceDefaults)
}

func TestClassicProtectionOmittedWhileRefuse(t *testing.T) {
	data, err := json.Marshal(flow.DefaultMergeSettings())
	if err != nil || strings.Contains(string(data), "classic_protection") {
		t.Fatal(string(data), err)
	}
	h, id := autoHoldHarness(t)
	result := h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{ClassicProtection: new("refuse")}))
	wantEventTypes(t, result, flow.EvWorkstreamMergeSet)
	var event struct {
		Own      []string                   `json:"own"`
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(result.Events[0].Data, &event); err != nil {
		t.Fatal(err)
	}
	if _, ok := event.Settings["classic_protection"]; ok || !slices.Contains(event.Own, "merge.classic_protection") {
		t.Fatal(string(result.Events[0].Data))
	}
	view := workstreamView(h.eng, "default")
	if view.Merge.ClassicProtection != "" || view.Merge.EvaluatesClassicProtection() || view.Sources["merge.classic_protection"] != flow.SettingSourceWorkstream {
		t.Fatal(view.Merge, view.Sources)
	}
	identicalReplay(h, id)
}
