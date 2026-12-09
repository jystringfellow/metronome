package flow_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRemoteTaskRevisionFenceAndRelease(t *testing.T) {
	for _, remove := range []bool{false, true} {
		name := "replace"
		if remove {
			name = "remove"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			h.backlog(1)
			h.approvedItem("I1", 2)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			claim := func(slice string) string {
				result := h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", slice))
				assertDispatcherEvent(t, result, flow.EvSliceClaimed, &ref)
				claim, _ := flow.ClaimFrom(result)
				return claim.RunID
			}
			first, late := claim("I1.1"), claim("I1.2")
			status := []string{"status", "private-argv"}
			_, err := h.eng.RecordRemoteTask(hosted, "different", "", first, "T1", status)
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.RecordRemoteTask(ctx(), "runner", "", first, "T1", status)
			wantCode(t, err, flow.CodeConflict)
			h.ok(h.eng.RecordRemoteTask(hosted, "runner", "record", first, "T1", status))
			if replay := h.ok(h.eng.RecordRemoteTask(hosted, "runner", "record", first, "T1", status)); !replay.Duplicate {
				t.Fatal("record request did not replay")
			}
			noop := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: &spec.Runner}))
			if len(noop.Events) != 0 || len(h.reload().RecoverableRuns(ref, "runner", "execute", h.clock.now)) != 1 {
				t.Fatal("unchanged definition did not preserve the run")
			}
			var change flow.Result
			if remove {
				change = h.ok(h.eng.RemoveDispatcher(ctx(), "pat", "", "default", "build"))
			} else {
				runner := "different"
				change = h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: &runner}))
			}
			if !remove {
				if len(change.Events) != 1 || change.Events[0].Type != flow.EvDispatcherUpdatePending || change.Dispatcher.Outcome != "pending" {
					t.Fatalf("change = %+v", change)
				}
				h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", late, "T2", status))
				restarted := h.reload()
				if len(restarted.RecoverableRuns(ref, "runner", "execute", h.clock.now)) != 2 {
					t.Fatal("pending update prevented adoption")
				}
				restarted.View(func(s *flow.State) {
					if s.Runs[first].Closed || s.Workstreams["default"].Dispatchers["build"].Revision != ref.Revision {
						t.Fatal("pending update replaced the running definition")
					}
				})
				return
			}
			if len(change.Events) != 2 || change.Events[1].Type != flow.EvRunClosed || !strings.Contains(string(change.Events[1].Data), "remote task T1") {
				t.Fatalf("definition change did not atomically release the recorded run: %+v", change.Events)
			}
			before := len(h.eng.EventsAfter(0, 1000))
			_, err = h.eng.RecordRemoteTask(hosted, "runner", "", late, "T2", status)
			wantCode(t, err, flow.CodeConflict)
			if len(h.eng.EventsAfter(0, 1000)) != before {
				t.Fatal("obsolete dispatcher appended a recovery record")
			}
			restarted := h.reload()
			if len(restarted.RecoverableRuns(ref, "runner", "execute", h.clock.now)) != 0 {
				t.Fatal("obsolete revision is recoverable")
			}
			restarted.View(func(s *flow.State) {
				if run := s.Runs[first]; run.ClosedReason != flow.CloseReleased || !strings.Contains(run.LastNote, "remote task T1") {
					t.Fatalf("recorded run = %+v", run)
				}
				if run := s.Runs[late]; run.Closed || run.LastNote != "" {
					t.Fatalf("unrecorded run = %+v", run)
				}
			})
		})
	}
}

func assertDispatcherEvent(t *testing.T, result flow.Result, kind string, ref *flow.DispatcherRef) {
	t.Helper()
	for _, event := range result.Events {
		if event.Type == kind {
			var payload struct{ Dispatcher *flow.DispatcherRef }
			if err := json.Unmarshal(event.Data, &payload); err != nil || (ref == nil) != (payload.Dispatcher == nil) || ref != nil && *payload.Dispatcher != *ref {
				t.Fatalf("%s attribution = %s (%v)", kind, event.Data, err)
			}
			return
		}
	}
	t.Fatalf("missing %s in %+v", kind, result)
}

func TestRemoteTaskAdoptionPredicateAndExpiry(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 2)
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	hosted := flow.WithDispatcher(ctx(), ref)
	first := h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1"))
	claim, _ := flow.ClaimFrom(first)
	second := h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "default", "I1.2"))
	unrecorded, _ := flow.ClaimFrom(second)
	assertDispatcherEvent(t, second, flow.EvSliceClaimed, nil)
	_, err := h.eng.RecordRemoteTask(hosted, "runner", "", unrecorded.RunID, "T2", []string{"status"})
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{first.RunToken})
	wantCode(t, err, flow.CodeInvalid)
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	h.eng = h.reload()
	if got := h.eng.RecoverableRuns(ref, "runner", "execute", h.clock.now); len(got) != 1 || got[0].RunID != claim.RunID || got[0].Stage != "" || got[0].Status[0] != "status" {
		t.Fatalf("recoverable = %+v", got)
	}
	otherOrigin, otherRevision := ref, ref
	otherOrigin.Origin, otherRevision.Revision = "stored", 1
	for _, test := range []struct {
		ref   flow.DispatcherRef
		actor string
		now   time.Time
	}{
		{ref, "other", h.clock.now},
		{otherOrigin, "runner", h.clock.now},
		{otherRevision, "runner", h.clock.now},
		{ref, "runner", claim.LeaseUntil},
	} {
		if got := h.eng.RecoverableRuns(test.ref, test.actor, "execute", test.now); len(got) != 0 {
			t.Fatalf("invalid adoption %+v = %+v", test, got)
		}
	}
	h.eng.View(func(s *flow.State) {
		if s.Runs[claim.RunID].Closed || s.Runs[unrecorded.RunID].Closed {
			t.Fatal("replay closed an open run")
		}
	})
	h.clock.advance(h.cfg.Lease)
	tick := h.ok(h.eng.Tick(ctx()))
	if releaseEventCount(tick, flow.EvRunClosed) != 2 {
		t.Fatalf("tick = %+v", tick)
	}
	h.reload().View(func(s *flow.State) {
		for _, id := range []string{claim.RunID, unrecorded.RunID} {
			run := s.Runs[id]
			if run.ClosedReason != flow.CloseLeaseExpired || strings.Contains(run.LastNote, "remote task T1") != (id == claim.RunID) {
				t.Fatalf("expired run = %+v", run)
			}
		}
	})
	_, err = h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"})
	wantCode(t, err, flow.CodeConflict)
}

func TestRemoteTaskStageAttribution(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(3)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	hosted := flow.WithDispatcher(ctx(), ref)
	plan := h.ok(h.eng.ClaimPlan(hosted, "planner", "", "planner", "default", "I2"))
	assertDispatcherEvent(t, plan, flow.EvPlanClaimed, &ref)
	planned, _ := flow.PlanClaimFrom(plan)
	h.ok(h.eng.RecordRemoteTask(hosted, "planner", "", planned.RunID, "T1", []string{"status"}))
	release := h.ok(h.eng.ClaimRelease(hosted, "planner", "", flow.ReleaseClaimRequest{Runner: "planner", Workstream: "default"}))
	assertDispatcherEvent(t, release, flow.EvReleaseClaimed, &ref)
	released, _ := flow.ReleaseClaimFrom(release)
	h.ok(h.eng.RecordRemoteTask(hosted, "planner", "", released.RunID, "T2", []string{"status"}))
	h.approvedItem("I3", 1)
	executed, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "planner", "", "planner", "default", "I3.1")))
	h.ok(h.eng.RecordRemoteTask(hosted, "planner", "", executed.RunID, "T3", []string{"status"}))
	replayed := h.reload()
	for selector, runID := range map[string]string{"plan": planned.RunID, "release": released.RunID, "execute": executed.RunID} {
		if got := replayed.RecoverableRuns(ref, "planner", selector, h.clock.now); len(got) != 1 || got[0].RunID != runID {
			t.Fatalf("recoverable %s runs = %+v, want only %s", selector, got, runID)
		}
	}
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I2"))
	if got := h.reload().RecoverableRuns(ref, "planner", "plan", h.clock.now); len(got) != 0 {
		t.Fatalf("superseded plan is recoverable: %+v", got)
	}
	h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
	if got := h.reload().RecoverableRuns(ref, "planner", "release", h.clock.now); len(got) != 0 {
		t.Fatalf("superseded release is recoverable: %+v", got)
	}
}
