package flow_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestSliceMirrorSinceEngineReplay(t *testing.T) {
	storage := store.NewMemory()
	for index, test := range []struct {
		kind, data string
		want       int64
	}{
		{flow.EvSourceSet, `{"workstream":"default","name":"example","params":{"slice_type":"Task"},"paired":true,"target":"github acme/app project=acme/3"}`, 1},
		{flow.EvSourceSet, `{"workstream":"default","name":"example","params":{"slice_type":"Task","area":"changed"},"paired":true,"target":"github acme/app","publish_target":"github acme/app project=acme/3"}`, 1},
		{flow.EvSourceRemoved, `{"workstream":"default","name":"example"}`, 0},
		{flow.EvSourceSet, `{"workstream":"default","name":"example","params":{"slice_type":"Task"},"paired":true,"target":"github acme/app project=acme/3"}`, 4},
	} {
		_, err := storage.Append(ctx(), []flow.Event{{ID: fmt.Sprintf("source-%d", index), Type: test.kind, Data: json.RawMessage(test.data)}})
		if err != nil {
			t.Fatal(err)
		}
		engine, err := flow.NewEngine(ctx(), flow.DefaultConfig(), storage, nil)
		if err != nil {
			t.Fatal(err)
		}
		engine.View(func(state *flow.State) {
			source := state.Workstreams["default"].Sources["example"]
			if test.want == 0 {
				if source != nil {
					t.Fatal(source)
				}
				return
			}
			if source == nil || source.SliceMirrorSince != test.want {
				t.Fatal(source, test.want)
			}
		})
	}
}

func TestSliceLifecycleAdoptionReplay(t *testing.T) {
	for _, existing := range []bool{false, true} {
		h := newHarness(t, nil)
		req := adoption()
		if existing {
			h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "sam", PRs: []string{"acme/app#12"}}}))
			req.ItemID = "I1"
		}
		result := h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
		options := flow.BatchOptions{SliceLifecycle: true}
		batch, err := h.eng.PublisherBatchWithOptions("default", "example", 1, options)
		if err != nil || len(batch.Transitions) != 3 || batch.More {
			t.Fatalf("adoption batch: %+v, %v", batch, err)
		}
		for index, kind := range []string{flow.TransitionSliceCreated, "adopted", "executing"} {
			record := batch.Transitions[index]
			if record.Transition != kind || index < 2 && (record.From != "" || record.PlanGen != 1 || record.SliceCreatedSeq != result.Events[0].Seq) {
				t.Fatal(record)
			}
		}
		replayed, err := h.reload().PublisherBatchWithOptions("default", "example", 1, options)
		if err != nil || !reflect.DeepEqual(replayed, batch) {
			t.Fatalf("replay: %+v, %v", replayed, err)
		}
	}
}

func TestSliceLifecycleAmendReplay(t *testing.T) {
	h := amendHarness(t, false, true)
	claim, _ := claimAmend(h, "pat", "", "I1")
	patch := amendPatch()
	h.ok(h.eng.ProposePlanForRun(ctx(), "pat", "", claim.RunID, "I1", patch))
	h.ok(h.eng.ProposePlan(ctx(), "pat", "", "I1", patch, "sam"))
	revision := h.item("I1").Amend.Revision
	result := h.ok(h.eng.ApprovePlanAtRevision(ctx(), "sam", "", "I1", nil, &revision))
	var amendSeq int64
	for _, event := range result.Events {
		if event.Type == flow.EvAmendApproved {
			amendSeq = event.Seq
		}
	}
	options := flow.BatchOptions{SliceLifecycle: true}
	batch, err := h.eng.PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil {
		t.Fatal(err)
	}
	var records []flow.Transition
	for _, record := range batch.Transitions {
		if record.Seq == amendSeq {
			records = append(records, record)
		}
	}
	if len(records) != 2 || records[0].Transition != flow.TransitionSliceCreated || records[1].Transition != flow.TransitionSliceUpdated || records[0].SliceCreatedSeq != amendSeq || records[1].SliceCreatedSeq >= records[0].SliceCreatedSeq || records[0].PlanGen != 1 || records[1].PlanGen != 1 {
		t.Fatalf("amend: %+v", records)
	}
	replayed, err := h.reload().PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil || !reflect.DeepEqual(batch, replayed) {
		t.Fatalf("replay: %+v, %v", replayed, err)
	}
}

func TestSliceLifecycleSendBackReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 2)
	h.ok(h.eng.SendBackPlan(ctx(), "pat", "", "I1", "More detail"))
	options := flow.BatchOptions{SliceLifecycle: true}
	withdrawn, err := h.eng.PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil {
		t.Fatal(err)
	}
	var records []flow.Transition
	for _, record := range withdrawn.Transitions {
		if record.Transition == flow.TransitionSliceSuperseded {
			records = append(records, record)
		}
	}
	if len(records) != 2 || records[0].SliceID != "I1.1" || records[1].SliceID != "I1.2" || records[0].PlanGen != 1 || records[0].SliceCreatedSeq == 0 || !records[0].Superseded {
		t.Fatal(records)
	}
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Revised", Repo: "acme/app"}}, ""))
	h.ok(h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil))
	h.claim("team")
	batch, err := h.eng.PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil {
		t.Fatal(err)
	}
	var current int
	for _, record := range batch.Transitions {
		if record.SliceID == "" {
			continue
		}
		if record.PlanGen == 1 && !record.Superseded {
			t.Fatal(record)
		}
		if record.PlanGen == 2 {
			if record.Superseded || record.SliceCreatedSeq <= records[0].SliceCreatedSeq {
				t.Fatal(record)
			}
			current++
		}
	}
	if current < 2 {
		t.Fatal(batch)
	}
	replay, err := h.reload().PublisherBatchWithOptions("default", "example", 100, options)
	if err != nil || !reflect.DeepEqual(batch, replay) {
		t.Fatal(replay, err)
	}
}

func TestSourcePublisherReleasesClaimOnlyOnLastExplicitRunDrop(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{
		Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"}, Projects: []string{"acme/3"},
	}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = policy; cfg.Operators = []string{"operator"} })
	const workstream, source = "default", "app"
	h.ok(h.eng.AddSource(ctx(), "operator", "", workstream, flow.SourceSpec{
		Name: source, Command: "issues", Params: map[string]string{"repo": "acme/app", "project": "acme/3"},
	}))
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", workstream, source, []flow.BacklogItem{{Ref: "acme/app#1", Title: "Example", Owner: "pat"}}))
	h.approvedItemAt("I1", 2, 1)
	first, second := h.claim("team"), h.claim("team")
	firstDrop := h.ok(h.eng.ReleaseRun(ctx(), "team", "", first.RunID)).Events[0].Seq
	lastDrop := h.ok(h.eng.ReleaseRun(ctx(), "team", "", second.RunID)).Events[0].Seq
	h.claim("team")
	h.clock.advance(h.cfg.Lease)
	var expired int64
	for _, event := range h.ok(h.eng.Tick(ctx())).Events {
		if event.Type == flow.EvRunClosed {
			expired = event.Seq
		}
	}
	for _, engine := range []*flow.Engine{h.eng, h.reload()} {
		paired, err := engine.SourcePublisherBatch(ctx(), workstream, source, 100)
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := engine.PublisherBatch(workstream, source, 100)
		if err != nil {
			t.Fatal(err)
		}
		for seq, want := range map[int64]string{firstDrop: "stalled", lastDrop: flow.TransitionClaimReleased, expired: "stalled"} {
			if !slices.ContainsFunc(paired.Transitions, func(record flow.Transition) bool { return record.Seq == seq && record.Transition == want }) {
				t.Errorf("paired publisher lacks %q for seq %d: %+v", want, seq, paired.Transitions)
			}
			if !slices.ContainsFunc(legacy.Transitions, func(record flow.Transition) bool { return record.Seq == seq && record.Transition == "stalled" }) {
				t.Errorf("legacy publisher lacks stalled for seq %d: %+v", seq, legacy.Transitions)
			}
		}
	}
}

func TestSourcePublisherIdentityAndRevision(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{
		Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app", "acme/lib"}, Projects: []string{"acme/3", "acme/4"},
	}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = policy; cfg.Operators = []string{"operator"} })
	const ws = "default"
	app := flow.SourceSpec{Name: "app", Command: "issues", Params: map[string]string{"repo": "acme/app", "project": "acme/3"}}
	lib := flow.SourceSpec{Name: "lib", Command: "issues", Params: map[string]string{"repo": "acme/lib", "project": "acme/3"}}
	h.ok(h.eng.AddSource(ctx(), "operator", "", ws, flow.SourceSpec{Name: app.Name, Command: app.Command, Params: map[string]string{"repo": "acme/app"}}))
	h.ok(h.eng.AddSource(ctx(), "operator", "", ws, lib))
	item := flow.BacklogItem{Ref: "EXAMPLE-1", Title: "Example", Owner: "team"}
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, app.Name, []flow.BacklogItem{item, {Ref: "EXAMPLE-2", Title: "Ready", Owner: "team"}}))
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, lib.Name, []flow.BacklogItem{{Ref: "EXAMPLE-3", Title: "Library", Owner: "team"}}))
	setProject := func(params map[string]string) int64 {
		t.Helper()
		result := h.ok(h.eng.SetSource(ctx(), "operator", "", ws, app.Name, flow.SourcePatch{Params: &params}))
		if h.item("I2").Status != flow.ItemReady || slices.ContainsFunc(result.Events, func(event flow.Event) bool { return event.Type == flow.EvItemShelved }) {
			t.Fatalf("editing the project shelved Ready work: %+v", result)
		}
		return result.Events[0].Seq
	}
	appRevision := setProject(app.Params)
	h.ok(h.eng.StartPlan(ctx(), "team", "", ws, "I1"))
	h.ok(h.eng.StartPlan(ctx(), "team", "", ws, "I3"))
	withRevision := flow.WithLoopRevision(ctx(), ws, app.Name, appRevision)
	batch, err := h.eng.SourcePublisherBatch(withRevision, ws, app.Name, 1)
	if err != nil || batch.Cursor != 0 || batch.State != nil || len(batch.Transitions) != 1 || batch.Transitions[0].Ref != item.Ref {
		t.Fatalf("wrong source batch: %+v, %v", batch, err)
	}
	seq := batch.Transitions[0].Seq
	state := json.RawMessage(`{"marker":"hosted"}`)
	h.ok(h.eng.AdvanceSourcePublisher(withRevision, "operator", ws, app.Name, 0, seq, state))
	if _, err := h.eng.AdvanceSourcePublisher(withRevision, "operator", ws, app.Name, 0, seq, state); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatalf("source publisher accepted stale cursor: %v", err)
	}
	legacy, err := h.eng.PublisherBatch(ws, app.Name, 10)
	if err != nil || legacy.Cursor != 0 || legacy.State != nil || len(legacy.Transitions) != 2 ||
		legacy.Transitions[0].Ref != item.Ref || legacy.Transitions[1].Ref != "EXAMPLE-3" {
		t.Fatalf("legacy publisher was scoped or shared state: %+v, %v", legacy, err)
	}
	if _, err := h.eng.AdvancePublisher(ctx(), "operator", ws, "app@github acme/app instance=hosted project=acme/3", 0, seq, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("legacy route could address pair namespace: %v", err)
	}
	setProject(map[string]string{"repo": "acme/app", "project": "acme/4"})
	batch, err = h.eng.SourcePublisherBatch(ctx(), ws, app.Name, 10)
	if err != nil || batch.Cursor != 0 || batch.State != nil || len(batch.Transitions) != 1 || batch.Transitions[0].Ref != item.Ref {
		t.Fatalf("new project inherited another project's cursor or lost the source's transitions: %+v, %v", batch, err)
	}
	setProject(map[string]string{"repo": "acme/app"})
	if _, err := h.eng.SourcePublisherBatch(ctx(), ws, app.Name, 10); flow.CodeOf(err) != flow.CodeNotFound {
		t.Fatalf("removing project did not disable publishing: %v", err)
	}
	setProject(app.Params)
	h.ok(h.eng.RemoveSource(ctx(), "operator", "", ws, app.Name))
	h.ok(h.eng.AddSource(ctx(), "operator", "", ws, app))
	if _, err := h.eng.SourcePublisherBatch(withRevision, ws, app.Name, 10); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatalf("old revision read the live batch: %v", err)
	}
	if _, err := h.eng.AdvanceSourcePublisher(withRevision, "operator", ws, app.Name, seq, seq, state); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatalf("old revision could advance: %v", err)
	}
	batch, err = h.eng.SourcePublisherBatch(ctx(), ws, app.Name, 10)
	if err != nil || batch.Cursor != seq || !reflect.DeepEqual(batch.State, state) || len(batch.Transitions) != 0 {
		t.Fatalf("same target failed to resume: %+v, %v", batch, err)
	}
	legacySeq := h.eng.LastSeq()
	legacyState := json.RawMessage(`{"marker":"legacy"}`)
	h.ok(h.eng.AdvancePublisher(ctx(), "operator", ws, app.Name, 0, legacySeq, legacyState))
	for _, engine := range []*flow.Engine{h.eng, h.reload()} {
		legacy, err := engine.PublisherBatch(ws, app.Name, 10)
		if err != nil || legacy.Cursor != legacySeq || !reflect.DeepEqual(legacy.State, legacyState) {
			t.Fatalf("legacy publisher failed to advance independently: %+v, %v", legacy, err)
		}
		paired, err := engine.SourcePublisherBatch(ctx(), ws, app.Name, 10)
		if err != nil || !reflect.DeepEqual(paired, batch) {
			t.Fatalf("legacy advance changed the recreated pair batch: got %+v, %v; want %+v", paired, err, batch)
		}
	}
	h.ok(h.eng.SetSource(ctx(), "operator", "", ws, app.Name, flow.SourcePatch{Params: &lib.Params}))
	if h.item("I1").Status != flow.ItemPlanning || h.item("I2").Status != flow.ItemShelved || h.item("I3").Status != flow.ItemPlanning {
		t.Fatal("edit did not preserve held work or shelve only old-target Ready work")
	}
	result := h.ok(h.eng.IntakeSource(ctx(), "operator", "", ws, app.Name, []flow.BacklogItem{{Ref: "EXAMPLE-2", Title: "Replacement", Owner: "team"}}))
	if len(result.Notes) == 0 || !strings.Contains(strings.Join(result.Notes, " "), "different target") || h.item("I2").Status != flow.ItemShelved {
		t.Fatalf("replacement took over an old ref: %+v", result)
	}
	batch, err = h.eng.SourcePublisherBatch(ctx(), ws, app.Name, 10)
	if err != nil || batch.Cursor != 0 || batch.State != nil || len(batch.Transitions) != 0 {
		t.Fatalf("new target inherited old state or crossed source names: %+v, %v", batch, err)
	}
}

func TestTransitionLifecycleAndReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	claim := h.claim("laptop-a")
	h.toReview(claim.SliceID)
	h.ok(h.eng.PRApproved(ctx(), "github", "", claim.SliceID, "sha-"+claim.SliceID, "rev"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", claim.SliceID, "rev"))
	transitions, more := h.eng.Transitions("default", 0, 100)
	want := []string{"planning", "asked", "answered", "executing", "claimed", "submitted", "pr_open", "in_review", "approved", "merged", "done"}
	if more || len(transitions) != len(want) {
		t.Fatal(transitions, more)
	}
	for index, transition := range transitions {
		if transition.Transition != want[index] || transition.ItemID != "I1" || transition.Ref != "ACME-1" || transition.Actor == "" || transition.At.IsZero() {
			t.Fatal(transition)
		}
		if index >= 4 && index <= 9 && transition.SliceID != claim.SliceID {
			t.Fatal(transition)
		}
		if index >= 6 && index <= 9 && (transition.PR == nil || transition.PR.Repo != "acme/app" || transition.PR.Head != "sha-"+claim.SliceID) {
			t.Fatal(transition)
		}
		if index > 0 && transition.Seq <= transitions[index-1].Seq {
			t.Fatal(transition)
		}
	}
	if transitions[4].Runner != "laptop-a" || transitions[5].Branch != "metronome/"+claim.SliceID || transitions[1].Ask == nil || transitions[2].Ask == nil {
		t.Fatal(transitions)
	}
	replayed, _ := h.reload().Transitions("default", 0, 100)
	if !reflect.DeepEqual(transitions, replayed) {
		t.Fatal(replayed)
	}
	opted, err := h.eng.PublisherBatchWithOptions("default", "identity", 100, flow.BatchOptions{SliceLifecycle: true})
	if err != nil {
		t.Fatal(err)
	}
	var creation int64
	for _, record := range opted.Transitions {
		if record.Transition == flow.TransitionSliceCreated {
			creation = record.Seq
		}
		if record.SliceID != "" {
			if creation == 0 || record.PlanGen != 1 || record.SliceCreatedSeq != creation {
				t.Fatal(record)
			}
		} else if record.PlanGen != 0 || record.SliceCreatedSeq != 0 {
			t.Fatal(record)
		}
	}
	plain, derived := flow.NewState(), flow.NewState()
	for _, event := range h.eng.EventsAfter(0, 0) {
		if err := plain.Apply(event); err != nil {
			t.Fatal(err)
		}
		if _, err := derived.ApplyTransitions(event); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := json.Marshal(plain)
	second, _ := json.Marshal(derived)
	if string(first) != string(second) {
		t.Fatal(string(first), string(second))
	}
}

func TestReworkFixedTransition(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	claim := h.claim("laptop")
	h.toReview(claim.SliceID)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", claim.SliceID, "sha-"+claim.SliceID, false))
	events := h.eng.EventsAfter(0, 0)
	h.ok(h.eng.ReworkFixed(ctx(), "github", "", claim.SliceID, "acme/app", 10, "ccc", "sam"))
	transitions, more := h.eng.Transitions("default", events[len(events)-1].Seq, 100)
	if more || len(transitions) != 1 || transitions[0].Transition != "in_review" || transitions[0].From != "stalled" || transitions[0].PR == nil || transitions[0].PR.Head != "ccc" {
		t.Fatal(transitions, more)
	}
}

func TestReleaseTransitions(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	slice := h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", slice, ""))
	cursor := h.eng.LastSeq()
	claim := h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, releaseFailed))
	claim = h.claimRelease("runner", "I1")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", claim.RunID, released))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", h.item("I1").ReleaseSignoff, flow.SignoffAnswer))
	transitions, _ := h.eng.Transitions("default", cursor, 0)
	var actual []string
	for _, tr := range transitions {
		if strings.HasPrefix(tr.Transition, "release_") {
			if tr.ItemID != "I1" || tr.SliceID != "" {
				t.Fatal(tr)
			}
			actual = append(actual, tr.Transition)
		}
	}
	if want := []string{"release_claimed", "release_failed", "release_claimed", "release_reported", "release_signed_off"}; !reflect.DeepEqual(actual, want) {
		t.Fatal(actual)
	}
}

func TestTransitionWorkstreamBatchAndWithdrawal(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.ok(h.eng.CreateWorkstream(ctx(), "pat", "", "example", flow.PartialLimits{}))
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "example", []flow.BacklogItem{{Ref: "ACME-2", Title: "other", Owner: "pat"}}))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "example", "I2"))
	h.approvedItemAt("I1", 1, 2)
	id := h.claimAndApprove()
	h.newHead(id, "new-head")
	other, more := h.eng.Transitions("example", 0, 1)
	if len(other) != 1 || other[0].ItemID != "I2" || more {
		t.Fatal(other, more)
	}
	all, _ := h.eng.Transitions("default", 0, 100)
	for _, transition := range all {
		if transition.ItemID != "I1" {
			t.Fatal(transition)
		}
	}
	last := all[len(all)-1]
	batch, more := h.eng.Transitions("default", last.Seq-1, 1)
	if more || len(batch) != 2 || batch[0].Transition != "pr_open" || batch[1].Transition != "executing" || batch[0].Seq != batch[1].Seq {
		t.Fatal(batch, more)
	}
	first, more := h.eng.Transitions("default", 0, 1)
	if !more || len(first) != 1 || first[0].Transition != "planning" {
		t.Fatal(first, more)
	}
}

func TestPublisherCursorReplayAndValidation(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	batch, err := h.eng.PublisherBatch("default", "board", 1)
	if err != nil || len(batch.Transitions) != 1 || !batch.More || batch.Cursor != 0 {
		t.Fatal(batch, err)
	}
	seq := batch.Transitions[0].Seq
	h.ok(h.eng.AdvancePublisher(ctx(), "pat", "default", "board", 0, 0, json.RawMessage(`{"status":"Ready"}`)))
	h.ok(h.eng.AdvancePublisher(ctx(), "pat", "default", "board", 0, seq, nil))
	_, err = h.eng.AdvancePublisher(ctx(), "pat", "default", "board", 0, seq, nil)
	wantCode(t, err, flow.CodeConflict)
	for _, invalid := range []struct {
		ws, name   string
		after, seq int64
		state      json.RawMessage
		code       flow.ErrorCode
	}{
		{"missing", "board", 0, 0, nil, flow.CodeNotFound},
		{"default", "bad/name", 0, 0, nil, flow.CodeInvalid},
		{"default", "board", seq, seq - 1, nil, flow.CodeInvalid},
		{"default", "board", seq, 9999, nil, flow.CodeInvalid},
		{"default", "board", seq, seq, json.RawMessage(`{`), flow.CodeInvalid},
	} {
		_, err := h.eng.AdvancePublisher(ctx(), "pat", invalid.ws, invalid.name, invalid.after, invalid.seq, invalid.state)
		wantCode(t, err, invalid.code)
	}
	_, err = h.eng.AdvancePublisher(ctx(), "pat", "default", "board", seq, seq, json.RawMessage(`"`+strings.Repeat("x", flow.MaxPublisherState)+`"`))
	wantCode(t, err, flow.CodeInvalid)
	if result := h.ok(h.eng.AdvancePublisher(ctx(), "pat", "default", "board", seq, seq, nil)); len(result.Events) != 0 {
		t.Fatal(result)
	}
	restarted := h.reload()
	cursor, state := restarted.Publisher("default", "board")
	if cursor != seq || string(state) != `{"status":"Ready"}` {
		t.Fatal(cursor, string(state))
	}
	if cursor, _ := restarted.Publisher("default", "other"); cursor != 0 {
		t.Fatal(cursor)
	}
	batch, err = restarted.PublisherBatch("default", "board", 100)
	if err != nil || len(batch.Transitions) != 3 || batch.Transitions[2].Transition != "executing" {
		t.Fatal(batch, err)
	}
}

func TestTransitionWaitingAndRework(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	claim := h.claim("laptop-a")
	h.ok(h.eng.FlagRun(ctx(), "laptop-a", "", claim.RunID, flow.AskAnswer, "CSV or JSON?", "pat"))
	var flagID string
	h.eng.View(func(state *flow.State) { flagID = state.Inbox("pat")[0].ID })
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flagID, "CSV"))
	claim = h.claim("laptop-a")
	h.clock.advance(h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	h.clock.advance(h.cfg.StallTimeout)
	h.ok(h.eng.Tick(ctx()))
	claim = h.claim("laptop-a")
	h.ok(h.eng.Submit(ctx(), "laptop-a", "", claim.RunID, "example"))
	h.ok(h.eng.PROpened(ctx(), "github", "", claim.SliceID, "acme/app", 7, "abc"))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", claim.SliceID, "abc", false))
	transitions, _ := h.eng.Transitions("default", 0, 100)
	var names []string
	for _, transition := range transitions {
		names = append(names, transition.Transition)
	}
	want := []string{"planning", "asked", "answered", "executing", "claimed", "flagged", "asked", "stalled", "answered", "claimed", "stalled", "parked", "claimed", "submitted", "pr_open", "rework"}
	if !reflect.DeepEqual(names, want) {
		t.Fatal(names)
	}
	if transitions[6].Ask == nil || transitions[8].Ask == nil || transitions[8].Ask.Answer != "CSV" || transitions[6].SliceID != claim.SliceID || transitions[7].Seq != transitions[8].Seq {
		t.Fatal(transitions)
	}
}

func TestTransitionIntakeDoesNotEchoSource(t *testing.T) {
	h := newHarness(t, nil)
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", nil))
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "default", items))
	if transitions, _ := h.eng.Transitions("default", 0, 100); len(transitions) != 0 {
		t.Fatal(transitions)
	}
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "default", "I1"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	if transitions, _ := h.eng.Transitions("default", 0, 100); len(transitions) != 2 || transitions[1].Transition != "dropped" {
		t.Fatal(transitions)
	}
}

func TestTransitionChangesRequestedAndReworkParked(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	claim := h.claim("laptop-a")
	h.toReview(claim.SliceID)
	h.ok(h.eng.PRChangesRequested(ctx(), "github", "", claim.SliceID, "rev"))
	h.claim("laptop-a")
	h.clock.advance(h.cfg.Lease)
	h.ok(h.eng.Tick(ctx()))
	h.clock.advance(h.cfg.StallTimeout)
	h.ok(h.eng.Tick(ctx()))
	transitions, _ := h.eng.Transitions("default", 0, 100)
	var names []string
	for _, transition := range transitions {
		names = append(names, transition.Transition)
	}
	want := []string{"planning", "asked", "answered", "executing", "claimed", "submitted", "pr_open", "in_review", "rework", "claimed", "stalled", "parked"}
	if !reflect.DeepEqual(names, want) {
		t.Fatal(names)
	}
	if slice := h.slice(claim.SliceID); !slice.Rework || slice.Status != flow.SliceQueued {
		t.Fatal(slice)
	}
	if parked := transitions[len(transitions)-1]; parked.From != "stalled" || parked.SliceID != claim.SliceID || parked.PR == nil {
		t.Fatal(parked)
	}
}

func TestTransitionTierTwoRelease(t *testing.T) {
	h := newHarness(t, func(config *flow.Config) { config.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItemAt("I1", 1, 2)
	h.approvedItemAt("I2", 1, 2)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", first, "rev"))
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", h.slice(first).ItemID))
	h.ok(h.eng.PRMerged(ctx(), "github", "", second, "rev"))
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", h.slice(second).ItemID))
	transitions, _ := h.eng.Transitions("default", 0, 100)
	stages := map[string][]string{}
	for _, transition := range transitions {
		switch transition.Transition {
		case "awaiting_release", "releasing", "merged", "done":
			stages[transition.ItemID] = append(stages[transition.ItemID], transition.Transition)
		}
	}
	want := map[string][]string{
		"I1": {"releasing", "merged", "done"},
		"I2": {"awaiting_release", "releasing", "merged", "done"},
	}
	if !reflect.DeepEqual(stages, want) {
		t.Fatal(stages)
	}
}
