package flow_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/validation"
)

func TestCanonicalDefaultsCollectsIndependentErrors(t *testing.T) {
	incorrect, negative := "invalid", -1
	settings := flow.WorkstreamDefaults{
		Review:  flow.PartialReviewSettings{ReadyRequires: &incorrect, Command: &incorrect},
		Limits:  flow.PartialLimits{Ready: &negative, Release: &negative},
		Release: flow.PartialReleaseSettings{ClaimTiers: new(incorrect)},
	}
	issues := &validation.Issues{All: true}
	if result := settings.CanonicalWith(issues); !reflect.DeepEqual(result, flow.WorkstreamDefaults{}) {
		t.Fatal("invalid defaults produced a canonical result")
	}
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !slices.Equal(paths, []string{"review.ready_requires", "review.fix_command", "limits.ready", "limits.release", "release.claim_tiers"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestMergeSettingsCollectsHoldTimeoutWithOtherErrors(t *testing.T) {
	incorrect, tooLong := "invalid", "169h"
	partial := flow.PartialMergeSettings{OnConflict: &incorrect, HoldTimeout: &tooLong, OnBehind: &incorrect}
	issues := &validation.Issues{All: true}
	result := partial.MergeWith(flow.DefaultMergeSettings(), issues, "merge")
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !slices.Equal(paths, []string{"merge.hold_timeout", "merge.on_conflict", "merge.on_behind"}) {
		t.Fatalf("paths = %v", paths)
	}
	if result.HoldTimeout != flow.DefaultMergeSettings().HoldTimeout {
		t.Fatalf("invalid hold_timeout was stored: %q", result.HoldTimeout)
	}
	stopping := &validation.Issues{}
	partial.MergeWith(flow.DefaultMergeSettings(), stopping, "merge")
	if len(stopping.List) != 1 || stopping.List[0].Path != "merge.hold_timeout" {
		t.Fatalf("fail-fast issues = %v", stopping.List)
	}
}

func workstreamView(eng *flow.Engine, name string) flow.WorkstreamView {
	var view flow.WorkstreamView
	eng.View(func(state *flow.State) {
		for _, candidate := range state.WorkstreamViews() {
			if candidate.Name == name {
				view = candidate
			}
		}
	})
	return view
}

func TestReadyRequiresOverrideAndInheritance(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.WorkstreamDefaults.Review.ReadyRequires = new(flow.ReadyRequiresNoOpenThreads)
	})
	check := func(want, source string) {
		t.Helper()
		view := workstreamView(h.eng, "default")
		if view.Review.ReadyRequires != want || view.Sources["review.ready_requires"] != source {
			t.Fatal(view)
		}
	}
	check(flow.ReadyRequiresNoOpenThreads, flow.SettingSourceDefaults)
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{ReadyRequires: new(flow.ReadyRequiresChecks)}))
	h.eng = h.reload()
	check(flow.ReadyRequiresChecks, flow.SettingSourceWorkstream)
	for _, invalid := range []string{"", "complete", "Checks"} {
		if _, err := h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{ReadyRequires: &invalid}); err == nil {
			t.Fatalf("accepted ready_requires=%q", invalid)
		}
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"review.ready_requires"}))
	h.eng = h.reload()
	check(flow.ReadyRequiresNoOpenThreads, flow.SettingSourceDefaults)
}

func TestPromoteDraftsSettingsDefaultOverrideAndInheritance(t *testing.T) {
	if got := flow.DefaultReviewSettings().PromoteDrafts; got != flow.PromoteDraftsOff {
		t.Fatalf("default promote_drafts = %q", got)
	}
	h := newHarness(t, nil)
	check := func(want, source string) {
		t.Helper()
		view := workstreamView(h.eng, "default")
		if view.Review.PromoteDrafts != want || view.Sources["review.promote_drafts"] != source {
			t.Fatal(view)
		}
	}
	check(flow.PromoteDraftsOff, flow.SettingSourceBuiltIn)
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PromoteDrafts: new(flow.PromoteDraftsChecksGreen)}))
	h.eng = h.reload()
	check(flow.PromoteDraftsChecksGreen, flow.SettingSourceWorkstream)
	for _, invalid := range []string{"bogus", "", "Checks_Green", "on"} {
		_, err := h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PromoteDrafts: &invalid})
		if err == nil || !strings.Contains(err.Error(), "review promote_drafts must be off or checks_green") {
			t.Fatalf("promote_drafts=%q: %v", invalid, err)
		}
	}
	check(flow.PromoteDraftsChecksGreen, flow.SettingSourceWorkstream)
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"review.promote_drafts"}))
	h.eng = h.reload()
	check(flow.PromoteDraftsOff, flow.SettingSourceBuiltIn)
}

func TestPromoteDraftsSettingsFromInstanceDefaults(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.WorkstreamDefaults.Review.PromoteDrafts = new(flow.PromoteDraftsChecksGreen)
	})
	view := workstreamView(h.eng, "default")
	if view.Review.PromoteDrafts != flow.PromoteDraftsChecksGreen || view.Sources["review.promote_drafts"] != flow.SettingSourceDefaults {
		t.Fatal(view)
	}
	h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{PromoteDrafts: new(flow.PromoteDraftsOff)}))
	view = workstreamView(h.reload(), "default")
	if view.Review.PromoteDrafts != flow.PromoteDraftsOff || view.Sources["review.promote_drafts"] != flow.SettingSourceWorkstream {
		t.Fatal(view)
	}
}

func TestPromoteDraftsSettingsLegacyEventReplaysOff(t *testing.T) {
	h := newHarness(t, nil)
	appendHistoricalSettings(t, h, flow.EvWorkstreamReviewSet, map[string]any{"workstream": "default", "settings": json.RawMessage(`{"changes_requested":true,"command":"/legacy fix","quiet_seconds":600,"trust":"auto"}`)})
	view := workstreamView(h.reload(), "default")
	if view.Review.Command != "/legacy fix" || view.Review.PromoteDrafts != flow.PromoteDraftsOff {
		t.Fatal(view)
	}
}

func TestLegacyReviewSettingsDoNotOwnHoldAskAfter(t *testing.T) {
	for _, own := range []bool{false, true} {
		h := newHarness(t, nil)
		payload := map[string]any{"workstream": "default", "settings": json.RawMessage(`{"changes_requested":true,"command":"/legacy fix","quiet_seconds":600,"trust":"auto"}`)}
		if own {
			payload["own"] = []string{"review.fix_command"}
		}
		appendHistoricalSettings(t, h, flow.EvWorkstreamReviewSet, payload)
		view := workstreamView(h.reload(), "default")
		if view.Review.Command != "/legacy fix" || view.Review.HoldAskAfterSeconds != 1800 || view.Sources["review.hold_ask_after"] != flow.SettingSourceBuiltIn {
			t.Fatal(view)
		}
		h.cfg.WorkstreamDefaults.Review.HoldAskAfterSeconds = new(0)
		view = workstreamView(h.reload(), "default")
		if view.Review.HoldAskAfterSeconds != 0 || view.Sources["review.hold_ask_after"] != flow.SettingSourceDefaults {
			t.Fatal(view)
		}
	}
}

func TestWorkstreamDefaultsRoundTrip(t *testing.T) {
	bots := []string{"example-bot"}
	behind, command := "ignore", "/fix"
	defaults := flow.WorkstreamDefaults{
		Review:  flow.PartialReviewSettings{TrustedBots: &bots, Command: &command},
		Merge:   flow.PartialMergeSettings{OnBehind: &behind},
		Release: flow.PartialReleaseSettings{ClaimTiers: new("all")}, PlanGate: &flow.PlanGate{Approval: "never"},
		Limits: flow.PartialLimits{Release: intp(5), Ready: intp(20)},
	}
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults = defaults })
	created := h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	var payload struct {
		Own    []string         `json:"own"`
		Limits flow.StageLimits `json:"limits"`
	}
	if err := json.Unmarshal(created.Events[0].Data, &payload); err != nil || payload.Own == nil || len(payload.Own) != 0 || payload.Limits != workstreamView(h.eng, "example").Limits {
		t.Fatal(string(created.Events[0].Data), err)
	}
	for _, name := range []string{"default", "example"} {
		view := workstreamView(h.eng, name)
		if !slices.Equal(view.Review.TrustedBots, bots) || view.Limits.Release != 5 || view.Sources["review.trusted_bots"] != "defaults" || view.Sources["limits.release"] != "defaults" || view.Sources["limits.review"] != "built_in" {
			t.Fatal(view)
		}
	}
	otherBots := []string{"other-bot"}
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "own", flow.PartialLimits{Ready: intp(10), Release: intp(2)}))
	h.ok(h.eng.SetReviewSettings(ctx(), "pat", "", "own", flow.PartialReviewSettings{TrustedBots: &otherBots}))
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "pat", "", "own", []string{"limits.release"}))
	view := workstreamView(h.eng, "own")
	if !slices.Equal(view.Review.TrustedBots, otherBots) || view.Sources["review.trusted_bots"] != "workstream" || view.Limits.Release != 5 || view.Sources["limits.release"] != "defaults" {
		t.Fatal(view)
	}
	bots[0] = "modified"
	if got := workstreamView(h.eng, "example").Review.TrustedBots; !slices.Equal(got, []string{"example-bot"}) {
		t.Fatal(got)
	}
	before, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	newBots := []string{"new-bot"}
	newBehind, newCommand := "update", "/new"
	h.cfg.WorkstreamDefaults = flow.WorkstreamDefaults{
		Review:  flow.PartialReviewSettings{TrustedBots: &newBots, Command: &newCommand},
		Merge:   flow.PartialMergeSettings{OnBehind: &newBehind},
		Release: flow.PartialReleaseSettings{ClaimTiers: new("none")}, PlanGate: &flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2},
		Limits: flow.PartialLimits{Release: intp(9), Ready: intp(30)},
	}
	h.eng = h.reload()
	after, err := h.store.Load(ctx())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("rebuilding the engine changed the log", err)
	}
	for _, name := range []string{"default", "example", "own"} {
		view := workstreamView(h.eng, name)
		wantBots, wantReady := newBots, 30
		if name == "own" {
			wantBots, wantReady = otherBots, 10
		}
		if !slices.Equal(view.Review.TrustedBots, wantBots) || view.Review.Command != newCommand || view.Merge.OnBehind != newBehind || view.PlanGate != *h.cfg.WorkstreamDefaults.PlanGate || view.Release.ClaimTiers != "none" || view.Limits.Ready != wantReady || view.Limits.Release != 9 {
			t.Fatal(view)
		}
	}
}

func appendHistoricalSettings(t *testing.T, h *harness, eventType string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Append(ctx(), []flow.Event{{ID: fmt.Sprintf("legacy-%d", len(events)), Type: eventType, Data: data, At: h.clock.Now()}}); err != nil {
		t.Fatal(err)
	}
}

func TestOlderMergeSettingsInheritanceAndReplay(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.WorkstreamDefaults.Merge = flow.PartialMergeSettings{LandOlderFirst: new(true), HoldTimeout: new("1h30m0s")}
	})
	const name = "example"
	h.workstream(name, flow.PartialLimits{})
	check := func(name string, land bool, timeout, landSource, timeoutSource string) {
		t.Helper()
		view := workstreamView(h.eng, name)
		if view.Merge.LandOlderFirst != land || view.Merge.HoldTimeout != timeout ||
			view.Sources["merge.land_older_first"] != landSource || view.Sources["merge.hold_timeout"] != timeoutSource {
			t.Fatal(view)
		}
	}
	check("default", true, "1h30m0s", "defaults", "defaults")
	check(name, true, "1h30m0s", "defaults", "defaults")
	h.ok(h.eng.SetMergeSettings(ctx(), "pat", "", name, flow.PartialMergeSettings{LandOlderFirst: new(false)}))
	check(name, false, "1h30m0s", "workstream", "defaults")
	if result := h.ok(h.eng.SetMergeSettings(ctx(), "pat", "", name, flow.PartialMergeSettings{HoldTimeout: new("90m")})); len(result.Events) != 1 {
		t.Fatal(result)
	}
	h.eng = h.reload()
	check(name, false, "1h30m0s", "workstream", "workstream")
	if result := h.ok(h.eng.SetMergeSettings(ctx(), "pat", "", name, flow.PartialMergeSettings{HoldTimeout: new("5400s"), LandOlderFirst: new(false)})); len(result.Events) != 0 {
		t.Fatal(result)
	}
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "pat", "", name, []string{"merge.land_older_first"}))
	h.eng = h.reload()
	check(name, true, "1h30m0s", "defaults", "workstream")
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "pat", "", name, []string{"merge.hold_timeout"}))
	h.eng = h.reload()
	check(name, true, "1h30m0s", "defaults", "defaults")
}

func TestLegacyWorkstreamOwnershipUsesStoredSnapshots(t *testing.T) {
	h := newHarness(t, nil)
	name := "example"
	write := func(eventType, key string, value any) {
		appendHistoricalSettings(t, h, eventType, map[string]any{"workstream": name, key: value})
	}
	limits := h.cfg.Limits.Stages()
	limits.Ready = 7
	write(flow.EvWorkstreamCreated, "limits", limits)
	review := flow.DefaultReviewSettings()
	review.TrustedBots = []string{"example-bot"}
	write(flow.EvWorkstreamReviewSet, "settings", review)
	review.TrustedBots, review.RequiredAIReviewers, review.FallbackApprovers = []string{}, nil, nil
	write(flow.EvWorkstreamReviewSet, "settings", review)
	merge := map[string]string{"on_conflict": "rework", "on_behind": "ignore", "on_red_after_approval": "rerun_then_rework"}
	write(flow.EvWorkstreamMergeSet, "settings", merge)
	merge["on_behind"] = "update"
	write(flow.EvWorkstreamMergeSet, "settings", merge)
	write(flow.EvWorkstreamReleaseSet, "settings", flow.ReleaseSettings{ClaimTiers: "none"})
	write(flow.EvWorkstreamReleaseSet, "settings", flow.ReleaseSettings{ClaimTiers: "2_and_3"})
	write(flow.EvWorkstreamPlanGateSet, "gate", flow.PlanGate{Approval: "never"})
	write(flow.EvWorkstreamPlanGateSet, "gate", flow.DefaultPlanGate())
	limits.Execute = 9
	write(flow.EvWorkstreamLimitsSet, "limits", limits)
	limits.Execute = h.cfg.Limits.Execute
	write(flow.EvWorkstreamLimitsSet, "limits", limits)
	for _, name := range []string{"default", "example"} {
		view := workstreamView(h.reload(), name)
		wantLimits := h.cfg.Limits.Stages()
		if name == "example" {
			wantLimits = limits
		}
		if !reflect.DeepEqual(view.Review, flow.DefaultReviewSettings()) || !reflect.DeepEqual(view.Merge, flow.DefaultMergeSettings()) || view.Release.ClaimTiers != "2_and_3" || view.PlanGate != flow.DefaultPlanGate() || view.Limits != wantLimits {
			t.Fatal(view)
		}
	}
	bots := []string{"default-bot"}
	behind, conflict, command := "ignore", "ignore", "/default"
	h.cfg.WorkstreamDefaults = flow.WorkstreamDefaults{
		Review:  flow.PartialReviewSettings{TrustedBots: &bots, RequiredAIReviewers: &bots, FallbackApprovers: &bots, Command: &command},
		Merge:   flow.PartialMergeSettings{OnBehind: &behind, OnConflict: &conflict, LandOlderFirst: new(true), HoldTimeout: new("5h0m0s")},
		Release: flow.PartialReleaseSettings{ClaimTiers: new("all")}, PlanGate: &flow.PlanGate{Approval: "never"},
		Limits: flow.PartialLimits{Ready: intp(30), Execute: intp(31), Release: intp(32)},
	}
	view := workstreamView(h.reload(), name)
	if view.Sources["merge.update_behind"] != "built_in" || view.Merge.UpdateBehind != "approved" {
		t.Fatal(view)
	}
	if !view.Merge.LandOlderFirst || view.Merge.HoldTimeout != "5h0m0s" || view.Sources["merge.land_older_first"] != "defaults" || view.Sources["merge.hold_timeout"] != "defaults" {
		t.Fatal(view)
	}
	for _, field := range []string{"review.trusted_bots", "merge.on_behind", "release.claim_tiers", "plan_gate.approval", "limits.ready", "limits.execute"} {
		if view.Sources[field] != "workstream" {
			t.Fatalf("%s source = %q", field, view.Sources[field])
		}
	}
	for _, field := range []string{"review.required_ai_reviewers", "review.fallback_approvers", "review.fix_command", "merge.on_conflict", "limits.release"} {
		if view.Sources[field] != "defaults" {
			t.Fatalf("%s source = %q", field, view.Sources[field])
		}
	}
	if view.Review.TrustedBots == nil || len(view.Review.TrustedBots) != 0 || view.Limits.Ready != 7 || view.Limits.Execute != h.cfg.Limits.Execute || view.Limits.Release != 32 || view.Merge.OnBehind != "update" || view.Release.ClaimTiers != "2_and_3" || view.PlanGate != flow.DefaultPlanGate() {
		t.Fatal(view)
	}
}

func TestUpdateBehindDefaultsOverrideAndInherit(t *testing.T) {
	always, approved, bogus := "always", "approved", "bogus"
	h := newHarness(t, func(cfg *flow.Config) { cfg.WorkstreamDefaults.Merge.UpdateBehind = &always })
	check := func(value string, source string) {
		t.Helper()
		view := workstreamView(h.reload(), "default")
		if view.Merge.UpdateBehind != value || view.Sources["merge.update_behind"] != source {
			t.Fatal(view)
		}
	}
	check("always", "defaults")
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{UpdateBehind: &approved}))
	check("approved", "workstream")
	_, err := h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{UpdateBehind: &bogus})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"merge.update_behind"}))
	check("always", "defaults")
}

func TestWorkstreamDefaultsRequireCanonicalReview(t *testing.T) {
	config := flow.DefaultConfig()
	bots := []string{" Example-Bot[bot] ", "example-bot"}
	trust := "Sam, Pat"
	config.WorkstreamDefaults.Review = flow.PartialReviewSettings{TrustedBots: &bots, Trust: &trust}
	storage := store.NewMemory()
	_, err := flow.NewEngine(ctx(), config, storage, nil)
	wantCode(t, err, flow.CodeInvalid)
	config.WorkstreamDefaults, err = config.WorkstreamDefaults.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := flow.NewEngine(ctx(), config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	review := workstreamView(engine, "default").Review
	if review.Trust != "logins" || !slices.Equal(review.Logins, []string{"pat", "sam"}) || !slices.Equal(review.TrustedBots, []string{"example-bot"}) {
		t.Fatal(review)
	}
}

func TestReviewTrustInheritsAsOneField(t *testing.T) {
	logins := []string{"example"}
	trust := "logins"
	h := newHarness(t, func(c *flow.Config) {
		c.WorkstreamDefaults.Review = flow.PartialReviewSettings{Trust: &trust, Logins: &logins}
	})
	auto := "auto"
	set := h.ok(h.eng.SetReviewSettings(ctx(), "operator", "", "default", flow.PartialReviewSettings{Trust: &auto}))
	wantEventTypes(t, set, flow.EvWorkstreamReviewSet)
	view := workstreamView(h.eng, "default")
	if view.Review.Trust != auto || len(view.Review.Logins) != 0 || view.Sources["review.trust"] != "workstream" {
		t.Fatal(view)
	}
	wantEventTypes(t, h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"review.trust"})), flow.EvWorkstreamSettingsInherited)
	appendHistoricalSettings(t, h, flow.EvWorkstreamReviewSet, map[string]any{"workstream": "default", "settings": flow.DefaultReviewSettings()})
	view = workstreamView(h.reload(), "default")
	if view.Review.Trust != trust || !slices.Equal(view.Review.Logins, logins) || view.Sources["review.trust"] != "defaults" {
		t.Fatal(view)
	}
}

func TestInheritedTrustedBotsAffectPRApproval(t *testing.T) {
	bots, empty := []string{"example-bot"}, []string{}
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Review.TrustedBots = &bots })
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "own", flow.PartialLimits{}))
	h.ok(h.eng.SetReviewSettings(ctx(), "pat", "", "own", flow.PartialReviewSettings{TrustedBots: &empty}))
	h.backlog(1)
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "own", []flow.BacklogItem{{Ref: "EXAMPLE", Title: "example", Owner: "pat"}}))
	for _, id := range []string{"I1", "I2"} {
		h.approvedItem(id, 1)
		h.eng.View(func(s *flow.State) { s.Slices[id+".1"].Approvers = nil })
		h.toReview(h.claim("runner").SliceID)
	}
	approve := func(id string) (flow.Result, error) {
		return h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "example-bot")
	}
	before := len(h.eng.EventsAfter(0, 1000))
	_, err := approve("I1.1")
	wantCode(t, err, flow.CodeConflict)
	if len(h.eng.EventsAfter(0, 1000)) != before || h.slice("I1.1").Status != flow.SliceInReview {
		t.Fatal("trusted bot changed review state")
	}
	if got := h.ok(approve("I2.1")); len(got.Events) == 0 || got.Events[0].Type != flow.EvPRApproved {
		t.Fatal(got)
	}
	h.cfg.WorkstreamDefaults.Review.TrustedBots = nil
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) { s.Slices["I1.1"].Approvers = nil })
	if got := h.ok(approve("I1.1")); len(got.Events) == 0 || got.Events[0].Type != flow.EvPRApproved {
		t.Fatal(got)
	}
}

type appendCounter struct {
	flow.Store
	appends int
}

func (s *appendCounter) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	s.appends++
	return s.Store.Append(ctx, events)
}

func TestTickFillsInheritedReleaseCapacity(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Limits.Release = intp(1) })
	h.backlog(4)
	for id, rank := range map[string]int{"I2": 10, "I3": 3, "I4": 3} {
		appendHistoricalSettings(t, h, flow.EvItemUpdated, map[string]any{"item_id": id, "rank": rank, "title": id})
	}
	h.eng = h.reload()
	for _, id := range []string{"I1", "I2", "I3", "I4"} {
		h.approvedItem(id, 1)
		h.claimAndApprove()
	}
	h.cfg.WorkstreamDefaults.Limits.Release = intp(3)
	startupStore := store.NewMemory()
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := startupStore.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	startupEngine, err := flow.NewEngine(ctx(), h.cfg, startupStore, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	startup := h.ok(startupEngine.CreateWorkstream(flow.WithInstanceConfig(ctx()), "pat", "", "startup", flow.PartialLimits{}))
	wantEventTypes(t, startup, flow.EvWorkstreamCreated, flow.EvOwnerAdded)
	if recorded, err := startupStore.Load(ctx()); err != nil || len(recorded) != len(events)+2 {
		t.Fatal("startup admitted Release before configuration was applied", err)
	}
	counted := &appendCounter{Store: h.store}
	h.eng, err = flow.NewEngine(ctx(), h.cfg, counted, h.clock.Now)
	if err != nil || counted.appends != 0 {
		t.Fatal(counted.appends, err)
	}
	result := h.ok(h.eng.Tick(ctx()))
	wantEventTypes(t, result, flow.EvReleaseSlotTaken, flow.EvReleaseSlotTaken)
	for index, id := range []string{"I3", "I4"} {
		var payload struct {
			ItemID string `json:"item_id"`
		}
		if err := json.Unmarshal(result.Events[index].Data, &payload); err != nil || payload.ItemID != id {
			t.Fatal(payload, err)
		}
	}
	wantEventTypes(t, h.ok(h.eng.Tick(ctx())))
	if counted.appends != 1 || h.item("I2").Status != flow.ItemAwaitingRelease {
		t.Fatal(counted.appends, h.item("I2"))
	}
}

func TestInheritReleaseLimitFillsInSameCommit(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Limits.Release = intp(2) })
	setLimit := func(limit int) flow.Result {
		return h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Release: &limit}))
	}
	wantEventTypes(t, setLimit(1), flow.EvWorkstreamLimitsSet)
	h.backlog(3)
	for _, id := range []string{"I1", "I2", "I3"} {
		h.approvedItem(id, 1)
		h.claimAndApprove()
	}
	wantEventTypes(t, setLimit(0), flow.EvWorkstreamLimitsSet)
	wantEventTypes(t, h.ok(h.eng.Tick(ctx())))
	wantEventTypes(t, h.ok(h.eng.SetReleaseSettings(ctx(), "operator", "", "default", flow.PartialReleaseSettings{ClaimTiers: new("none")})), flow.EvWorkstreamReleaseSet)
	if !h.item("I1").HoldsRelease || h.item("I2").Status != flow.ItemAwaitingRelease || h.item("I3").Status != flow.ItemAwaitingRelease {
		t.Fatal("updating settings changed already approved items")
	}
	wantEventTypes(t, h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "", "default", []string{"limits.release"})), flow.EvWorkstreamSettingsInherited, flow.EvReleaseSlotTaken)
	if !h.item("I2").HoldsRelease || h.item("I3").Status != flow.ItemAwaitingRelease {
		t.Fatal("inherit did not fill exactly one slot")
	}
	wantEventTypes(t, setLimit(3), flow.EvWorkstreamLimitsSet, flow.EvReleaseSlotTaken)
}

func TestInstanceConfigHoldsReleaseAdmission(t *testing.T) {
	for _, inherit := range []bool{false, true} {
		h := newHarness(t, func(c *flow.Config) { c.WorkstreamDefaults.Limits.Release = intp(1) })
		wantEventTypes(t, h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Release: intp(0)})), flow.EvWorkstreamLimitsSet)
		h.backlog(1)
		h.approvedItem("I1", 1)
		h.claimAndApprove()
		startup := flow.WithInstanceConfig(ctx())
		if inherit {
			wantEventTypes(t, h.ok(h.eng.InheritWorkstreamSettings(startup, "operator", "", "default", []string{"limits.release"})), flow.EvWorkstreamSettingsInherited)
		} else {
			wantEventTypes(t, h.ok(h.eng.SetWorkstreamLimits(startup, "operator", "", "default", flow.PartialLimits{Release: intp(1)})), flow.EvWorkstreamLimitsSet)
		}
		if h.item("I1").Status != flow.ItemAwaitingRelease {
			t.Fatal(h.item("I1"))
		}
		wantEventTypes(t, h.ok(h.eng.Tick(ctx())), flow.EvReleaseSlotTaken)
	}
}
