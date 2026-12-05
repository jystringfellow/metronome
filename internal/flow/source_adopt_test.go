package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestSourceAdoptReplayAndReconcile(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{
		Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app", "acme/lib"}, Projects: []string{"acme/3"},
	}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = policy })
	const ws = "default"
	spec := func(name, repo string) flow.SourceSpec {
		return flow.SourceSpec{Name: name, Command: "issues", Params: map[string]string{"repo": repo, "project": "acme/3"}}
	}
	alpha, beta := spec("alpha", "acme/app"), spec("beta", "acme/app")
	for _, source := range []flow.SourceSpec{alpha, beta} {
		h.ok(h.eng.AddSource(ctx(), "operator", "", ws, source))
	}
	items := sourceItems(1, 2, 3)
	items[0].Takeover = &flow.Takeover{Assignee: "team", State: "Old"}
	h.intake(items[0], items[1])
	h.ok(h.eng.ClaimPlan(ctx(), "pat", "", "planner", ws, "I1"))
	h.intake(items[0])
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, alpha.Name, items[2:]))
	adopt := func(name string, dryRun bool, refs ...string) flow.SourceAdoptResult {
		t.Helper()
		source, err := h.eng.PrecheckSourceAdoption(ctx(), "operator", "", ws, name, refs)
		if err != nil {
			t.Fatal(err)
		}
		result, err := h.eng.AdoptSourceItems(flow.WithLoopRevision(ctx(), ws, name, source.Revision), "operator", "", ws, name, refs, items, dryRun)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	batch := func(eng *flow.Engine, name string) flow.PublishBatch {
		t.Helper()
		result, err := eng.SourcePublisherBatch(ctx(), ws, name, 100)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	cutoff := h.eng.LastSeq()
	preview := adopt(alpha.Name, true, items[1].Ref, items[0].Ref, items[2].Ref)
	if !preview.DryRun || len(preview.Events) != 0 || !preview.Moves[2].Unchanged || h.eng.LastSeq() != cutoff {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	moved := adopt(alpha.Name, false, items[1].Ref, items[0].Ref, items[2].Ref)
	wantEventTypes(t, flow.Result{Events: moved.Events}, flow.EvItemSourceAdopted, flow.EvItemSourceAdopted)
	if !reflect.DeepEqual(moved.Moves, preview.Moves) || h.item("I1").Takeover.State != "Old" || h.item("I2").Status != flow.ItemShelved || len(batch(h.eng, alpha.Name).Transitions) != 0 {
		t.Fatalf("adoption changed held work or replayed history: %+v", moved)
	}
	items[0].Owner, items[0].ClaimedBy = "team", "other"
	items[1].After = []string{items[0].Ref}
	items[1].Takeover = &flow.Takeover{Assignee: "team", State: "New"}
	res := h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, alpha.Name, items))
	wantNote(t, res, "other")
	if h.item("I1").Owner != "team" || h.item("I1").Status != flow.ItemPlanning || !slices.Equal(h.item("I2").After, items[1].After) {
		t.Fatalf("sync did not keep held work or restore dependencies: %+v %+v", h.item("I1"), h.item("I2"))
	}
	h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskAnswer, "Proceed?", "pat"))
	for _, engine := range []*flow.Engine{h.eng, h.reload()} {
		projected := batch(engine, alpha.Name)
		if !slices.ContainsFunc(projected.Transitions, func(record flow.Transition) bool {
			return record.Ref == items[1].Ref && record.AdoptedSeq == moved.Events[0].Seq && record.Takeover != nil && record.Takeover.State == "New"
		}) {
			t.Fatalf("missing fresh restore metadata: %+v", projected)
		}
	}
	away := adopt(beta.Name, false, items[0].Ref).Events[0].Seq
	returned := adopt(alpha.Name, false, items[0].Ref).Events[0].Seq
	cutoff = h.eng.LastSeq()
	h.clock.advance(h.cfg.Lease)
	if repeated := adopt(alpha.Name, false, items[0].Ref); !repeated.Moves[0].Unchanged || h.eng.LastSeq() != cutoff {
		t.Fatal("repeat wrote events with an expiry due")
	}
	for _, engine := range []*flow.Engine{h.eng, h.reload()} {
		projected := batch(engine, alpha.Name)
		if projected.AdoptedAway[items[0].Ref] != away || batch(engine, beta.Name).AdoptedAway[items[0].Ref] != returned ||
			slices.ContainsFunc(projected.Transitions, func(record flow.Transition) bool { return record.Ref == items[0].Ref }) {
			t.Fatalf("round-trip leaked transitions or forgot departure: %+v", projected)
		}
		legacy, err := engine.PublisherBatch(ws, alpha.Name, 100)
		if err != nil || len(legacy.AdoptedAway) != 0 || !slices.ContainsFunc(legacy.Transitions, func(record flow.Transition) bool {
			return record.Ref == items[0].Ref && record.Takeover != nil && record.AdoptedSeq == 0
		}) {
			t.Fatalf("standalone history changed: %+v, %v", legacy, err)
		}
	}
	h.ok(h.eng.Tick(ctx()))
	projected := batch(h.reload(), alpha.Name)
	if !slices.ContainsFunc(projected.Transitions, func(record flow.Transition) bool {
		return record.Ref == items[0].Ref && record.Seq > returned && record.AdoptedSeq == returned && record.Takeover == nil
	}) {
		t.Fatalf("retained takeover leaked into new generation: %+v", projected)
	}
	last := projected.Transitions[len(projected.Transitions)-1].Seq
	h.ok(h.eng.AdvanceSourcePublisher(ctx(), "operator", ws, alpha.Name, 0, last, json.RawMessage(`{"other":"kept"}`)))
	if got := batch(h.reload(), alpha.Name); len(got.AdoptedAway) != 0 || string(got.State) != `{"other":"kept"}` {
		t.Fatalf("unexpected cursor/state after advancing: %+v", got)
	}
}

func TestSourceAdoptPreviousStoredTarget(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{
		Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app", "acme/lib"}, Projects: []string{"acme/3"},
	}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = policy })
	const ws, name = "default", "example"
	params := map[string]string{"repo": "acme/app", "project": "acme/3"}
	h.ok(h.eng.AddSource(ctx(), "operator", "", ws, flow.SourceSpec{Name: name, Command: "issues", Params: params}))
	items := sourceItems(1)
	refs := []string{items[0].Ref}
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, name, items))
	first := h.item("I1")
	source, err := h.eng.PrecheckSourceAdoption(ctx(), "operator", "", ws, name, refs)
	if err != nil {
		t.Fatal(err)
	}
	params = map[string]string{"repo": "acme/lib", "project": "acme/3"}
	h.ok(h.eng.SetSource(ctx(), "operator", "", ws, name, flow.SourcePatch{Params: &params}))
	before := h.eng.LastSeq()
	_, err = h.eng.AdoptSourceItems(flow.WithLoopRevision(ctx(), ws, name, source.Revision), "operator", "", ws, name, refs, items, false)
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != before {
		t.Fatal("replaced target query appended an event")
	}
	result, err := h.eng.AdoptSourceItems(ctx(), "operator", "", ws, name, refs, items, false)
	if err != nil || len(result.Events) != 1 || result.Moves[0].FromSource != name || result.Moves[0].FromTargetID == result.Moves[0].SourceTargetID {
		t.Fatalf("previous target adoption failed: %+v %v", result, err)
	}
	if h.item("I1").Status != flow.ItemShelved {
		t.Fatal("adoption unexpectedly restored the item")
	}
	wantEventTypes(t, h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, name, items)), flow.EvItemRestored)
	if after := h.item("I1"); after.Status != flow.ItemReady || !after.AddedAt.Equal(first.AddedAt) || flow.SourceTargetID(after.SourceTarget) != result.Moves[0].SourceTargetID {
		t.Fatalf("destination did not restore the same item: %+v", after)
	}
}
