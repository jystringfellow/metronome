package flow_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestCompleteDispatcherCancelReleasesConfirmedRunsAndPromotesOnceNoHeldRunIsOpen(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 3)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	var runs []string
	for i := 1; i <= 2; i++ {
		claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", fmt.Sprintf("I1.%d", i))))
		runs = append(runs, claim.RunID)
	}
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", runs[0], "T1", []string{"status"}))
	staged := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
	if staged.Dispatcher.Outcome != "pending" || staged.Dispatcher.CancelledRuns == nil {
		t.Fatalf("staged = %+v", staged.Dispatcher)
	}

	ignored := h.ok(h.eng.CompleteDispatcherCancel(ctx(), "default", "build", []flow.DispatcherCancelOutcome{{RunID: runs[0], Task: "other"}, {RunID: "R99", Task: "T9"}}))
	if len(ignored.Events) != 0 || ignored.Dispatcher.Outcome != "pending" {
		t.Fatalf("a wrong task for a recorded run and a run outside the update must be ignored: %+v", ignored)
	}

	partial := h.ok(h.eng.CompleteDispatcherCancel(ctx(), "default", "build", []flow.DispatcherCancelOutcome{
		{RunID: runs[0], Task: "T1"}, {RunID: runs[1], Task: "T2", Err: "cancel command exited 3"},
	}))
	c := partial.Dispatcher
	if c.Outcome != "pending" || !slices.Equal(c.CancelledRuns, runs[:1]) || !slices.Equal(c.PendingRuns, runs[1:]) || !slices.Equal(c.AffectedRuns, runs) {
		t.Fatalf("partial = %+v", c)
	}
	var note string
	for _, ev := range partial.Events {
		if ev.Type == flow.EvRunClosed {
			var p struct {
				RunID            string `json:"run_id"`
				Reason           string `json:"reason"`
				RemoteTerminated bool   `json:"remote_terminated"`
				Note             string `json:"note"`
			}
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				t.Fatal(err)
			}
			if p.RunID != runs[0] || p.Reason != flow.CloseReleased || !p.RemoteTerminated {
				t.Fatalf("close = %s", ev.Data)
			}
			note = p.Note
		}
		if ev.Type == flow.EvFlagRaised {
			t.Fatalf("confirmed cancellation raised a verification hold: %s", ev.Data)
		}
	}
	if !strings.Contains(note, "T1") {
		t.Fatalf("close note %q does not name the task", note)
	}
	h.eng = h.reload()
	status, err := h.eng.DispatcherStatus("default", "build")
	if err != nil || status.PendingUpdate == nil || len(status.PendingUpdate.Cancellations) != 2 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	for _, record := range status.PendingUpdate.Cancellations {
		want := flow.CancelSucceeded
		if record.RunID == runs[1] {
			want = flow.CancelFailed
		}
		if record.State != want {
			t.Fatalf("cancellation = %+v", record)
		}
	}
	h.eng.View(func(s *flow.State) {
		if run := s.Runs[runs[1]]; run.Closed {
			t.Fatalf("failed cancel closed run: %+v", run)
		}
	})

	done := h.ok(h.eng.CompleteDispatcherCancel(ctx(), "default", "build", []flow.DispatcherCancelOutcome{{RunID: runs[1], Task: "T2"}}))
	c = done.Dispatcher
	if c.Outcome != "cancelled" || !slices.Equal(c.CancelledRuns, runs) || len(c.PendingRuns) != 0 {
		t.Fatalf("done = %+v", c)
	}
	if last := done.Events[len(done.Events)-1]; last.Type != flow.EvDispatcherSet || last.Actor != "metronome" {
		t.Fatalf("promotion = %+v", last)
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Pending != nil || d.Runner != "next" || d.Revision == ref.Revision {
			t.Fatalf("not promoted: %+v", d)
		}
	})
	_, err = h.eng.CompleteDispatcherCancel(ctx(), "default", "build", []flow.DispatcherCancelOutcome{{RunID: runs[1], Task: "T2"}})
	wantCode(t, err, flow.CodeConflict)
}
