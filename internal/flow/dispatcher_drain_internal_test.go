package flow

import (
	"encoding/json"
	"testing"
	"time"
)

func TestPendingClosureTerminalScope(t *testing.T) {
	for _, tc := range []struct{ stage, reason, event string }{
		{"plan", CloseSuperseded, EvPlanDropped}, {"plan", CloseSuperseded, EvItemDropped},
		{"release", CloseSuperseded, EvItemDropped}, {"release", CloseReported, EvReleaseDone},
		{"release", CloseSuperseded, EvReleaseDone}, {"execute", CloseSliceDropped, EvSliceDropped},
	} {
		for _, same := range []bool{true, false} {
			run := &Run{ID: "R1", ItemID: "I1", SliceID: "I1.1", Stage: tc.stage}
			item, slice := "I1", "I1.1"
			if !same {
				item, slice = "I2", "I2.1"
			}
			data, _ := json.Marshal(map[string]string{"item_id": item, "slice_id": slice})
			s := NewState()
			s.Items["I1"] = &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream}
			s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: DefaultWorkstream}
			run.Dispatcher = &DispatcherRef{Workstream: DefaultWorkstream, Name: "build", Origin: "stored", Revision: 1}
			s.Runs[run.ID] = run
			s.Workstreams[DefaultWorkstream].Dispatchers = map[string]*StoredDispatcher{"build": {Pending: &PendingDispatcherUpdate{AffectedRuns: []string{run.ID}}}}
			closed, _ := json.Marshal(runClosed{RunID: run.ID, Reason: tc.reason})
			d := &decider{s: s, events: []Event{{Type: EvRunClosed, Data: closed}, {Type: tc.event, Data: data}}}
			if got := d.permanentClosure(run, runClosed{Reason: tc.reason}); got != same {
				t.Fatalf("%s/%s same=%v: %v", tc.stage, tc.event, same, got)
			}
			d.protectPendingClosures()
			wantEvents := 2
			if !same {
				wantEvents = 3
			}
			if len(d.events) != wantEvents {
				t.Fatalf("%s/%s same=%v: events=%+v", tc.stage, tc.event, same, d.events)
			}
		}
	}
}

func TestDispatcherReplayRequiresActiveDefinition(t *testing.T) {
	for _, kind := range []string{EvDispatcherTuned, EvDispatcherUpdatePending} {
		s := NewState()
		err := s.applyManagement(Event{Type: kind, Data: json.RawMessage(`{"workstream":"default","name":"missing"}`)})
		if CodeOf(err) != CodeNotFound {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

func TestSlackTickRemoteHoldProtection(t *testing.T) {
	now := time.Now()
	cfg := DefaultConfig()
	for _, amend := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			s := NewState()
			it := &Item{ID: "I1", Status: ItemPlanning, Workstream: DefaultWorkstream, PlanRunID: "R1"}
			if amend {
				it.Status = ItemExecuting
				it.Amend = &PlanAmend{Phase: "queued"}
			}
			s.Items[it.ID] = it
			subject := Subject{Kind: SubjectItem, ID: it.ID}
			ordinary := &Flag{ID: "F1", Subject: subject, Ask: AskDecide}
			s.Flags[ordinary.ID] = ordinary
			ref := DispatcherRef{Workstream: DefaultWorkstream, Name: "build", Origin: "stored", Revision: 1}
			s.Workstreams[DefaultWorkstream].Dispatchers = map[string]*StoredDispatcher{"build": {Pending: &PendingDispatcherUpdate{AffectedRuns: []string{"R1"}}}}
			s.Runs["R1"] = &Run{ID: "R1", Stage: "plan", ItemID: it.ID, LeaseUntil: now.Add(-cfg.StallTimeout), Dispatcher: &ref}
			hold := &Flag{ID: "F2", Subject: subject, Ask: AskVerify, UnconfirmedRemote: &UnconfirmedRemoteHold{RunID: "R1"}}
			if existing {
				s.Flags[hold.ID] = hold
			}
			if s.tickWouldParkItem(it, now, cfg) || s.tickWouldParkAmend(it, now, cfg) || s.tickWouldCloseFlag(ordinary, now, cfg) || s.tickWouldCloseFlag(hold, now, cfg) {
				t.Fatalf("hold predicted closed: amend=%v existing=%v", amend, existing)
			}
			if !existing && amend {
				s.Runs["R1"].LeaseUntil = now.Add(time.Hour)
				ordinary.TimeoutAt = now.Add(-time.Second)
				if s.tickWouldParkAmend(it, now, cfg) {
					t.Fatal("same-tick amend timeout predicted parking despite pending hold")
				}
			}
			d := &decider{s: s, cfg: cfg, now: now, actor: "metronome"}
			d.tick()
			for _, ev := range d.events {
				if ev.Type == EvItemParked || ev.Type == EvAmendParked {
					t.Fatalf("tick parked held item: %+v", d.events)
				}
				if ev.Type == EvFlagResolved || ev.Type == EvFlagTimedOut {
					var p flagRef
					if err := json.Unmarshal(ev.Data, &p); err != nil {
						t.Fatal(err)
					}
					if p.FlagID == hold.ID {
						t.Fatal("tick closed verification hold")
					}
				}
			}
		}
	}
}

func TestRemoteVerificationCapturesCriteriaRevision(t *testing.T) {
	for _, stage := range []string{"execute", "plan", "release"} {
		s := NewState()
		s.Items["I1"] = &Item{ID: "I1", Owner: "pat", Workstream: DefaultWorkstream, CriteriaMetadata: CriteriaMetadata{CriteriaRevision: 7}}
		s.Slices["I1.1"] = &Slice{ID: "I1.1", ItemID: "I1", Workstream: DefaultWorkstream, CriteriaMetadata: CriteriaMetadata{CriteriaRevision: 9}}
		ref := DispatcherRef{Workstream: DefaultWorkstream, Name: "build", Origin: "stored", Revision: 1}
		s.Workstreams[DefaultWorkstream].Dispatchers = map[string]*StoredDispatcher{"build": {Pending: &PendingDispatcherUpdate{AffectedRuns: []string{"R1"}}}}
		s.Runs["R1"] = &Run{ID: "R1", ItemID: "I1", SliceID: "I1.1", Stage: stage, Dispatcher: &ref}
		data, _ := json.Marshal(runClosed{RunID: "R1", Reason: CloseLeaseExpired})
		d := &decider{s: s, now: time.Now(), events: []Event{{Type: EvRunClosed, Data: data}}}
		d.protectPendingClosures()
		if len(d.events) != 2 {
			t.Fatalf("events: %+v", d.events)
		}
		var raised flagRaised
		if err := json.Unmarshal(d.events[1].Data, &raised); err != nil {
			t.Fatal(err)
		}
		flag := &Flag{ID: raised.FlagID, Subject: raised.Subject, Ask: raised.Ask, CriteriaRevision: raised.CriteriaRevision, UnconfirmedRemote: raised.UnconfirmedRemote}
		want := int64(7)
		if stage == "execute" {
			want = 9
		}
		if raised.CriteriaRevision != want || s.FlagView(flag).CriteriaOutOfDate {
			t.Fatalf("%s: %+v", stage, s.FlagView(flag))
		}
	}
}
