package flow

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode"
)

type UnconfirmedRemoteHold struct {
	RunID      string        `json:"run_id"`
	Dispatcher DispatcherRef `json:"dispatcher"`
	Task       string        `json:"task,omitempty"`
}

func (s *State) checkRemoteHoldResolver(cfg Config, flag *Flag, actor string) error {
	if flag == nil || flag.UnconfirmedRemote == nil {
		return nil
	}
	if actor != "" {
		if actor == flag.Owner || cfg.isOperator(actor) {
			return nil
		}
		if item, _, _, err := s.criteriaTarget(flag.Subject); err == nil && item != nil {
			ws := s.Workstreams[item.Workstream]
			if canActAsItemOwner(s, cfg, item, actor) || (ws != nil && slices.Contains(ws.Owners, actor)) {
				return nil
			}
		}
	}
	return fail(CodeForbidden, "only the ask owner, item owner, workstream owner or an instance operator can resolve remote termination verification")
}

func dispatcherChangeFrom(events []Event) *DispatcherChange {
	for _, ev := range events {
		switch ev.Type {
		case EvDispatcherSet, EvDispatcherTuned, EvDispatcherUpdatePending:
			var p struct {
				Change *DispatcherChange `json:"change"`
			}
			if json.Unmarshal(ev.Data, &p) == nil {
				if p.Change != nil && p.Change.CancelledRuns == nil {
					p.Change.CancelledRuns = []string{}
				}
				return p.Change
			}
		}
	}
	return nil
}

func (e *Engine) promoteDispatchers(ctx context.Context) error {
	var d *decider
	for _, wsName := range slices.Sorted(maps.Keys(e.state.Workstreams)) {
		ws := e.state.Workstreams[wsName]
		for _, name := range slices.Sorted(maps.Keys(ws.Dispatchers)) {
			old := ws.Dispatchers[name]
			if old.Pending == nil {
				continue
			}
			open := false
			for _, id := range old.Pending.AffectedRuns {
				if run := e.state.Runs[id]; run == nil || !run.Closed {
					open = true
					break
				}
			}
			if !open {
				if d == nil {
					d = e.newDecider(e.clock(), "metronome", "")
					d.promotingDispatcher = true
				}
				d.emit(EvDispatcherSet, dispatcherSet{SkillPin: old.Pending.SkillPin, Workstream: wsName, DispatcherSpec: old.Pending.Spec})
			}
		}
	}
	if d == nil {
		return nil
	}
	systemCtx := context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil))
	systemCtx = context.WithValue(systemCtx, runGrantKey{}, nil)
	_, err := e.commit(systemCtx, d)
	return err
}

type DispatcherCancelOutcome struct {
	RunID string
	Task  string
	Err   string
}

func dispatcherCancelNote(task string) string {
	return "dispatcher update pending; remote task " + task + " cancelled by the registered cancel command"
}

// CompleteDispatcherCancel records registered cancel results for runs held by a pending update. Confirmed
// cancellations close their runs as released with remote termination, and the update is promoted once no held run is open.
func (e *Engine) CompleteDispatcherCancel(ctx context.Context, workstream, name string, outcomes []DispatcherCancelOutcome) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ws := e.state.Workstreams[workstream]
	if ws == nil {
		return Result{}, errUnknown("workstream", workstream)
	}
	stored := ws.Dispatchers[name]
	if stored == nil || stored.Pending == nil {
		return Result{}, fail(CodeConflict, "dispatcher %s/%s has no pending update", workstream, name)
	}
	pending := stored.Pending
	d := e.newDecider(e.clock(), "metronome", "")
	cancelled := map[string]bool{}
	for _, c := range pending.Cancellations {
		if c.State == CancelSucceeded {
			cancelled[c.RunID] = true
		}
	}
	closed := map[string]bool{}
	for _, outcome := range outcomes {
		run := e.state.Runs[outcome.RunID]
		ref := run.dispatcherRef()
		if ref == nil || ref.Workstream != workstream || ref.Name != name || !slices.Contains(pending.AffectedRuns, run.ID) || closed[run.ID] {
			continue
		}
		if outcome.Task == "" || len(outcome.Task) > 256 || strings.ContainsFunc(outcome.Task, unicode.IsControl) || HoldsRunToken(outcome.Task) ||
			(run.RemoteTask != "" && run.RemoteTask != outcome.Task) || HoldsRunToken(outcome.Err) {
			continue
		}
		record := DispatcherCancellation{RunID: run.ID, Task: outcome.Task, State: CancelSucceeded}
		if outcome.Err != "" {
			record.State, record.Detail = CancelFailed, truncateNote(outcome.Err)
		}
		d.emit(EvDispatcherCancelRecorded, dispatcherCancelRecorded{Workstream: workstream, Name: name, DispatcherCancellation: record})
		cancelled[run.ID] = record.State == CancelSucceeded
		if record.State == CancelSucceeded && !run.Closed {
			d.emit(EvRunClosed, runClosed{RunID: run.ID, Reason: CloseReleased, RemoteTerminated: true, Note: dispatcherCancelNote(outcome.Task)})
			closed[run.ID] = true
		}
	}
	change := &DispatcherChange{Workstream: workstream, Name: name, Outcome: "pending", AffectedRuns: slices.Clone(pending.AffectedRuns), CancelledRuns: []string{}, PendingRuns: []string{}}
	for _, id := range pending.AffectedRuns {
		if cancelled[id] {
			change.CancelledRuns = append(change.CancelledRuns, id)
		}
		if run := e.state.Runs[id]; run == nil || (!run.Closed && !closed[id]) {
			change.PendingRuns = append(change.PendingRuns, id)
		}
	}
	if len(change.PendingRuns) == 0 {
		change.Outcome = "cancelled"
		d.emit(EvDispatcherSet, dispatcherSet{SkillPin: pending.SkillPin, Workstream: workstream, DispatcherSpec: pending.Spec, Change: change})
	}
	d.dispatcherChange = change
	systemCtx := context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil))
	systemCtx = context.WithValue(systemCtx, runGrantKey{}, nil)
	return e.commit(systemCtx, d)
}

func (run *Run) dispatcherRef() *DispatcherRef {
	if run == nil {
		return nil
	}
	return run.Dispatcher
}

func truncateNote(note string) string {
	if len(note) > 500 {
		note = strings.ToValidUTF8(note[:500], "")
	}
	return note
}

func runSubject(run *Run) Subject {
	if run.Stage == "plan" || run.Stage == "release" {
		return Subject{Kind: SubjectItem, ID: run.ItemID}
	}
	return Subject{Kind: SubjectSlice, ID: run.SliceID}
}

func (d *decider) pendingRun(run *Run) bool {
	if run == nil || run.Dispatcher == nil {
		return false
	}
	ref := run.Dispatcher
	ws := d.s.Workstreams[ref.Workstream]
	if ws == nil {
		return false
	}
	dispatcher := ws.Dispatchers[ref.Name]
	if dispatcher == nil || dispatcher.Pending == nil || !slices.Contains(dispatcher.Pending.AffectedRuns, run.ID) {
		return false
	}
	for _, ev := range d.events {
		if ev.Type != EvDispatcherRemoved && ev.Type != EvDispatcherTuned && ev.Type != EvDispatcherSet {
			continue
		}
		var p struct {
			loopRef
			Pending *PendingDispatcherUpdate `json:"pending"`
		}
		if json.Unmarshal(ev.Data, &p) == nil && p.Workstream == ref.Workstream && p.Name == ref.Name && p.Pending == nil {
			return false
		}
	}
	return true
}

func (d *decider) permanentClosure(run *Run, close runClosed) bool {
	for _, ev := range d.events {
		var p struct {
			SliceID string `json:"slice_id"`
			ItemID  string `json:"item_id"`
		}
		if json.Unmarshal(ev.Data, &p) != nil {
			continue
		}
		if run.Stage == "plan" || run.Stage == "release" {
			if p.ItemID != run.ItemID {
				continue
			}
			if close.Reason == CloseSuperseded && (ev.Type == EvItemDropped || (run.Stage == "plan" && ev.Type == EvPlanDropped)) {
				return true
			}
			if run.Stage == "release" && ev.Type == EvReleaseDone && (close.Reason == CloseSuperseded || close.Reason == CloseReported) {
				return true
			}
		} else if p.SliceID == run.SliceID && ((close.Reason == CloseSliceDropped && ev.Type == EvSliceDropped) || (close.Reason == CloseSuperseded && ev.Type == EvPRMerged)) {
			return true
		}
	}
	return false
}

func (d *decider) needsRemoteHold(run *Run, close runClosed) bool {
	if !d.pendingRun(run) || d.permanentClosure(run, close) {
		return false
	}
	if close.RemoteTerminated {
		switch close.Reason {
		case CloseReleased, CloseSubmitted, CloseProposed, CloseReported:
			return false
		}
	}
	return true
}

func (d *decider) remoteHoldPending(subject Subject) bool {
	for _, flag := range d.s.openFlagsFor(subject) {
		if flag.UnconfirmedRemote != nil {
			return true
		}
	}
	for _, ev := range d.events {
		if ev.Type != EvRunClosed {
			continue
		}
		var close runClosed
		if json.Unmarshal(ev.Data, &close) != nil {
			continue
		}
		run := d.s.Runs[close.RunID]
		if run != nil && runSubject(run) == subject && d.needsRemoteHold(run, close) {
			return true
		}
	}
	return false
}

func (d *decider) protectPendingClosures() {
	for index, ev := range slices.Clone(d.events) {
		if ev.Type != EvRunClosed {
			continue
		}
		var close runClosed
		if json.Unmarshal(ev.Data, &close) != nil {
			continue
		}
		run := d.s.Runs[close.RunID]
		if !d.pendingRun(run) {
			continue
		}
		if close.Note == "" && !close.RemoteTerminated && run.RemoteTask != "" {
			close.Note = run.remoteTaskNote("tracker run closed")
			d.events[index].Data, _ = json.Marshal(close)
		}
		if !d.needsRemoteHold(run, close) {
			continue
		}
		subject := runSubject(run)
		itemID := run.ItemID
		if subject.Kind == SubjectSlice {
			itemID = d.s.Slices[run.SliceID].ItemID
		}
		owner := d.s.runAskOwner(run, itemID, "")
		if owner == "" {
			owners := slices.Clone(d.s.Workstreams[run.Dispatcher.Workstream].Owners)
			slices.Sort(owners)
			if len(owners) != 0 {
				owner = owners[0]
			}
		}
		var revision int64
		if _, _, meta, err := d.s.criteriaTarget(subject); err == nil {
			revision = meta.CriteriaRevision
		}
		d.emit(EvFlagRaised, flagRaised{CriteriaRevision: revision, FlagID: d.nextFlagID(), Subject: subject, Ask: AskVerify, Owner: owner,
			Question:          "Verify that the remote task for run " + run.ID + " has ended on the platform before resolving this ask. The tracker closure does not confirm termination.",
			UnconfirmedRemote: &UnconfirmedRemoteHold{RunID: run.ID, Dispatcher: *run.Dispatcher, Task: run.RemoteTask}})
	}
}
