package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func assignedDispatcherHarness(t *testing.T, assigned bool) (*harness, flow.DispatcherRef, flow.Claim) {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Loops = loopTestPolicy{}
		cfg.Limits.Execute = 5
	})
	h.backlog(2)
	h.approvedItem("I1", 2)
	h.approvedItem("I2", 1)
	h.ok(h.eng.Assign(ctx(), "operator", "", "I1", "runner"))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote, spec.Assigned = "build", "worker", "runner", true, assigned
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	claim, _ := flow.ClaimFrom(h.ok(h.eng.ClaimAssigned(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", "default", "I1.1")))
	return h, ref, claim
}

func TestDispatcherAssignedLooseningAppliesInPlace(t *testing.T) {
	h, ref, held := assignedDispatcherHarness(t, true)
	hosted := flow.WithDispatcher(ctx(), ref)
	var run flow.Run
	var before flow.StoredDispatcher
	h.eng.View(func(s *flow.State) {
		run = *s.Runs[held.RunID]
		before = *s.Workstreams["default"].Dispatchers["build"]
	})
	result := h.ok(h.eng.SetDispatcher(ctx(), "operator", "loosen", "default", "build", flow.DispatcherPatch{Assigned: new(false)}))
	change := result.Dispatcher
	if change == nil || change.Outcome != "applied_in_place" || !slices.Equal(change.AffectedRuns, []string{held.RunID}) || len(change.PendingRuns) != 0 || len(change.CancelledRuns) != 0 {
		t.Fatalf("loosening outcome = %+v", change)
	}
	if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherTuned {
		t.Fatalf("loosening events = %+v", result.Events)
	}
	var after flow.StoredDispatcher
	h.eng.View(func(s *flow.State) {
		after = *s.Workstreams["default"].Dispatchers["build"]
		if !reflect.DeepEqual(run, *s.Runs[held.RunID]) {
			t.Fatalf("loosening changed the held run: %+v", s.Runs[held.RunID])
		}
	})
	if after.Pending != nil || after.Assigned || after.Revision != ref.Revision || after.Revision != before.Revision || after.ConfigRevision != result.Events[0].Seq {
		t.Fatalf("dispatcher after loosening = %+v", after)
	}
	status, err := h.eng.DispatcherStatus("default", "build")
	if err != nil || status.PendingUpdate != nil || status.OpenRuns != 1 {
		t.Fatalf("status = %+v, %v", status, err)
	}

	unassigned, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I2.1")))
	assigned, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.2")))
	if unassigned.SliceID != "I2.1" || assigned.SliceID != "I1.2" || assigned.AssignedTo != "runner" || unassigned.AssignedTo != "" {
		t.Fatalf("claims after loosening = %+v, %+v", unassigned, assigned)
	}

	var state struct {
		dispatcher flow.StoredDispatcher
		runs       map[string]flow.Run
	}
	snapshot := func() {
		h.eng.View(func(s *flow.State) {
			state.dispatcher = *s.Workstreams["default"].Dispatchers["build"]
			state.runs = map[string]flow.Run{}
			for id, r := range s.Runs {
				state.runs[id] = *r
			}
		})
	}
	snapshot()
	live := state
	h.eng = h.reload()
	snapshot()
	if !reflect.DeepEqual(live, state) {
		t.Fatalf("replay changed state:\nlive   %+v\nreplay %+v", live, state)
	}
	replay := h.ok(h.eng.SetDispatcher(ctx(), "operator", "loosen", "default", "build", flow.DispatcherPatch{Assigned: new(false)}))
	if !replay.Duplicate || !reflect.DeepEqual(replay.Dispatcher, result.Dispatcher) {
		t.Fatalf("idempotent replay = %+v", replay)
	}
}

func TestDispatcherAssignedTighteningNeedsNewDefinition(t *testing.T) {
	h, ref, held := assignedDispatcherHarness(t, false)
	hosted := flow.WithDispatcher(ctx(), ref)
	result := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Assigned: new(true)}))
	if c := result.Dispatcher; c == nil || c.Outcome != "pending" || !slices.Equal(c.PendingRuns, []string{held.RunID}) || !slices.Equal(c.AffectedRuns, []string{held.RunID}) {
		t.Fatalf("tightening outcome = %+v", result.Dispatcher)
	}
	if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherUpdatePending {
		t.Fatalf("tightening events = %+v", result.Events)
	}
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending == nil || !d.Pending.Spec.Assigned || d.Assigned || d.Revision != ref.Revision {
			t.Fatalf("tightening pending = %+v", d)
		}
	})
	_, err := h.eng.Claim(hosted, "runner", "", "runner", "default", "I2.1")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ClaimAssigned(hosted, "runner", "", "runner", "default", "I1.2")
	wantCode(t, err, flow.CodeConflict)
}

func TestDispatcherAssignedLooseningWithDefinitionChangeNeedsNewDefinition(t *testing.T) {
	for name, patch := range map[string]flow.DispatcherPatch{
		"command": {SourcePatch: flow.SourcePatch{Command: new("other")}},
		"runner":  {Runner: new("next")},
		"stage":   {Stage: new("plan")},
	} {
		t.Run(name, func(t *testing.T) {
			h, ref, held := assignedDispatcherHarness(t, true)
			patch.Assigned = new(false)
			result := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", patch))
			if c := result.Dispatcher; c == nil || c.Outcome != "pending" || !slices.Equal(c.PendingRuns, []string{held.RunID}) {
				t.Fatalf("combined outcome = %+v", result.Dispatcher)
			}
			if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherUpdatePending {
				t.Fatalf("combined events = %+v", result.Events)
			}
			h.eng.View(func(s *flow.State) {
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Pending == nil || d.Pending.Spec.Assigned || !d.Assigned || d.Revision != ref.Revision {
					t.Fatalf("combined change applied part in place: %+v", d)
				}
			})
			_, err := h.eng.Claim(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", "default", "I2.1")
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestDispatcherAssignedLooseningReplaysLogWrittenAsNewDefinition(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Assigned = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	loosened := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Assigned: new(false)}))
	if loosened.Dispatcher.Outcome != "applied_in_place" || loosened.Events[0].Type != flow.EvDispatcherTuned {
		t.Fatalf("loosening = %+v", loosened)
	}
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	seq := loosened.Events[0].Seq
	for index, event := range events {
		if event.Seq != seq {
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		payload["change"] = json.RawMessage(`{"workstream":"default","name":"build","outcome":"applied","affected_runs":[],"cancelled_runs":[],"pending_runs":[]}`)
		events[index].Type = flow.EvDispatcherSet
		if events[index].Data, err = json.Marshal(payload); err != nil {
			t.Fatal(err)
		}
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		t.Fatal(err)
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Assigned || d.Revision != seq || d.ConfigRevision != seq || d.Revision == added.Events[0].Seq || d.Pending != nil {
			t.Fatalf("earlier new-definition loosening replayed differently: %+v", d)
		}
	})
}
