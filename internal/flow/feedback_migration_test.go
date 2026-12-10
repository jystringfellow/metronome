package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

// legacyLog rewrites the harness log the way a build before the any-time rule wrote it: no feedback_any_time on
// any event. The harness is reloaded from that log.
func (h *harness) legacyLog() {
	h.t.Helper()
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range events {
		var data map[string]json.RawMessage
		if json.Unmarshal(events[i].Data, &data) != nil {
			continue
		}
		if _, ok := data["feedback_any_time"]; !ok {
			continue
		}
		delete(data, "feedback_any_time")
		events[i].Data, _ = json.Marshal(data)
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
}

func (h *harness) migrationEvents() int {
	h.t.Helper()
	events, err := h.store.Load(ctx())
	if err != nil {
		h.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == flow.EvFeedbackAnyTimeEnabled {
			n++
		}
	}
	return n
}

func (h *harness) rule(id string) string {
	var out string
	h.eng.View(func(s *flow.State) { out = s.SliceView(id).FeedbackRule })
	return out
}

func (h *harness) migrate() []string {
	h.t.Helper()
	moved, err := h.eng.MigrateFeedbackAnyTime(ctx(), flow.SystemActor)
	if err != nil {
		h.t.Fatal(err)
	}
	return moved
}

func TestMigrateFeedbackAnyTimeMovesAnOpenSliceOnce(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SliceSubmitted, flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			claim := h.claim("example")
			id := claim.SliceID
			h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
			if status != flow.SliceSubmitted {
				h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10, "sha-"+id))
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "sha-"+id, true))
			}
			if status == flow.SliceInReview || status == flow.SliceApproved {
				h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
			}
			if status == flow.SliceApproved {
				h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev"))
			}
			if status == flow.SliceSubmitted {
				// A submitted slice has no recorded PR yet, so there is no rule to move.
				if moved := h.migrate(); len(moved) != 0 || h.migrationEvents() != 0 {
					t.Fatalf("slice without a PR was migrated: %v", moved)
				}
				return
			}
			h.legacyLog()
			before := h.slice(id)
			if before.Status != status || before.PR == nil || before.PR.FeedbackAnyTime || !before.OnLegacyFeedbackFloor() {
				t.Fatalf("not a legacy open slice: %+v", before)
			}
			if got := h.rule(id); got != flow.FeedbackRuleTimeFloor {
				t.Fatalf("rule before = %q", got)
			}
			if moved := h.migrate(); !reflect.DeepEqual(moved, []string{id}) {
				t.Fatalf("moved = %v", moved)
			}
			after := h.slice(id)
			if !after.PR.FeedbackAnyTime || after.Status != status || after.PR.HeadSHA != before.PR.HeadSHA {
				t.Fatalf("slice after = %+v", after.PR)
			}
			if got := h.rule(id); got != flow.FeedbackRuleAnyTime {
				t.Fatalf("rule after = %q", got)
			}
			// Same engine, a restart, and a second engine started on the same log emit nothing more.
			if moved := h.migrate(); len(moved) != 0 {
				t.Fatalf("second call moved %v", moved)
			}
			h.eng = h.reload()
			if moved := h.migrate(); len(moved) != 0 {
				t.Fatalf("restart moved %v", moved)
			}
			second := h.reload()
			if moved, err := second.MigrateFeedbackAnyTime(ctx(), flow.SystemActor); err != nil || len(moved) != 0 {
				t.Fatalf("second engine moved %v, %v", moved, err)
			}
			if n := h.migrationEvents(); n != 1 {
				t.Fatalf("migration events = %d, want 1", n)
			}
		})
	}
}

func TestMigrateFeedbackAnyTimeTwoEnginesStartedTogetherEmitOnce(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("example").SliceID
	h.toReview(id)
	h.legacyLog()
	// Both engines loaded the log before either migrated, as two starts racing on one store would.
	other := h.reload()
	h.migrate()
	moved, err := other.MigrateFeedbackAnyTime(ctx(), flow.SystemActor)
	// The log refuses the second event for the same request ID, so the stale start fails loudly instead of
	// moving the slice twice.
	if len(moved) != 0 || err == nil || !strings.Contains(err.Error(), "duplicate event id") {
		t.Fatalf("second engine moved %v, err %v", moved, err)
	}
	if n := h.migrationEvents(); n != 1 {
		t.Fatalf("migration events = %d, want 1", n)
	}
	replayed := h.reload()
	var got flow.Slice
	replayed.View(func(s *flow.State) { got = *s.Slices[id] })
	if !got.PR.FeedbackAnyTime {
		t.Fatal("log with the event did not replay onto the rule")
	}
}

func TestMigrateFeedbackAnyTimeLeavesClosedAndReworkingSlicesAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(4)
	for _, item := range []string{"I1", "I2", "I3", "I4"} {
		h.approvedItem(item, 1)
	}
	merged, dropped, reworking, open := h.claim("a").SliceID, h.claim("b").SliceID, h.claim("c").SliceID, h.claim("d").SliceID
	h.toReview(merged)
	h.ok(h.eng.PRApproved(ctx(), "github", "", merged, "sha-"+merged, "rev"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", merged, ""))
	h.toReview(dropped)
	h.ok(h.eng.DropSlice(ctx(), "pat", "", dropped, "Refile"))
	h.toReview(reworking)
	rs := h.slice(reworking)
	h.ok(h.eng.ReviewReworkFenced(ctx(), "github", "", flow.ReviewReworkRequest{SliceID: rs.ID, HeadSHA: rs.PR.HeadSHA, Trigger: "command", By: "pat", CommandID: "C1",
		Comments: []flow.ReviewComment{{Kind: "conversation", ID: "C1", Author: "pat", Text: "fix it"}}}))
	h.toReview(open)
	h.legacyLog()
	closed := map[string]flow.SliceStatus{merged: flow.SliceMerged, dropped: flow.SliceDropped}
	for id, status := range closed {
		if sl := h.slice(id); sl.Status != status || sl.PR == nil || sl.PR.FeedbackAnyTime {
			t.Fatalf("%s setup = %+v", id, sl)
		}
	}
	if sl := h.slice(reworking); sl.OnLegacyFeedbackFloor() || sl.PR == nil {
		t.Fatalf("reworking slice counts as open: %s %+v", sl.Status, sl.PR)
	}
	if moved := h.migrate(); !reflect.DeepEqual(moved, []string{open}) {
		t.Fatalf("moved = %v, want only %s", moved, open)
	}
	for _, id := range []string{merged, dropped, reworking} {
		if h.slice(id).PR.FeedbackAnyTime {
			t.Fatalf("%s was migrated", id)
		}
	}
	if n := h.migrationEvents(); n != 1 {
		t.Fatalf("migration events = %d", n)
	}
}

func TestFeedbackAnyTimeMigrationReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("example").SliceID
	h.toReview(id)
	h.legacyLog()
	// A log written before the event existed replays onto the time floor, every time, and replays to equal state.
	first := h.slice(id)
	h.eng = h.reload()
	if again := h.slice(id); !reflect.DeepEqual(first, again) || again.PR.FeedbackAnyTime || h.migrationEvents() != 0 {
		t.Fatalf("pre-change log replay changed: %+v", again.PR)
	}
	h.migrate()
	want := h.slice(id)
	events, err := h.store.Load(ctx())
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Type != flow.EvFeedbackAnyTimeEnabled || !strings.Contains(string(last.Data), id) {
		t.Fatalf("last event = %s %s", last.Type, last.Data)
	}
	// Replaying the log with the event, on a fresh store and engine, gives identical state, and applying it twice
	// (a duplicated delivery) changes nothing further.
	for range 2 {
		h.eng = h.reload()
		if got := h.slice(id); !reflect.DeepEqual(want, got) {
			t.Fatalf("replay with the event changed the slice: %+v", got.PR)
		}
	}
	// Events before the migration still apply their own recorded rule: only the migration event flips it.
	for _, ev := range events[:len(events)-1] {
		if strings.Contains(string(ev.Data), `"feedback_any_time":true`) {
			t.Fatalf("legacy log carries the flag in %s", ev.Type)
		}
	}
}
