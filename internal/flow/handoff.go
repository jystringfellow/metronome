package flow

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Handoff struct {
	ID, By, From, To, Note, Workstream string
	At                                 time.Time
	Items                              []string
	Previous                           map[string]*Assignment `json:"-"`
}

type HistoryHandoff struct {
	ID   string `json:"id"`
	By   string `json:"by"`
	Note string `json:"note"`
}

type itemHandedOff struct {
	ItemID             string      `json:"item_id"`
	HandoffID          string      `json:"handoff_id"`
	Runner             string      `json:"runner"`
	From               string      `json:"from"`
	Workstream         string      `json:"workstream,omitempty"`
	Note               string      `json:"note"`
	PreviousAssignment *Assignment `json:"previous_assignment"`
}

type itemHandoffTakenBack struct {
	ItemID    string      `json:"item_id"`
	HandoffID string      `json:"handoff_id"`
	Restored  *Assignment `json:"restored"`
}

type handoffOpKey struct{}

const (
	opHandoff  = "handoff"
	opTakeBack = "take_back"
)

func handoffOp(ev Event) string {
	switch ev.Type {
	case EvItemHandedOff:
		return opHandoff
	case EvItemHandoffTakenBack:
		return opTakeBack
	case EvRunClosed:
		var closed runClosed
		if json.Unmarshal(ev.Data, &closed) == nil && closed.Via == opHandoff {
			return opHandoff
		}
	}
	return ""
}

func (e *Engine) HandOff(ctx context.Context, actor, requestID, from, to, workstream, note string, releaseRunning bool) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot hand off work")
	}
	return e.execute(context.WithValue(ctx, handoffOpKey{}, opHandoff), actor, requestID, func(d *decider) error {
		if from == "" || to == "" || actor == "" || !ValidIdentity(from) || !ValidIdentity(to) || !ValidIdentity(actor) {
			return fail(CodeInvalid, "from, to and actor must be non-empty, valid identities")
		}
		if from == to {
			return fail(CodeInvalid, "from and to must name different runners")
		}
		if workstream != "" && d.s.Workstreams[workstream] == nil {
			return errUnknown("workstream", workstream)
		}
		if len(note) > 500 || !utf8.ValidString(note) || strings.ContainsFunc(note, func(char rune) bool {
			return unicode.IsControl(char) || char == '\u2028' || char == '\u2029'
		}) || HoldsRunToken(note) {
			return fail(CodeInvalid, "handoff note must be one UTF-8 line of at most 500 bytes without controls or credentials")
		}

		var handoffID string
		var existing []string
		for _, id := range slices.SortedFunc(maps.Keys(d.s.Items), compareNumberedIDs) {
			it := d.s.Items[id]
			if it.Owner != actor || (workstream != "" && it.Workstream != workstream) {
				continue
			}
			switch it.Status {
			case ItemReady, ItemPlanning, ItemExecuting:
			default:
				continue
			}
			runs := d.s.handoffRuns(it)
			if (it.Assignment != nil && it.Assignment.Runner != from && it.Assignment.Runner != to) ||
				(it.Assignment == nil && slices.ContainsFunc(runs, func(run *Run) bool { return run.RunnerID != from && run.RunnerID != to })) {
				d.handoffSkip(it, "other_runner")
				continue
			}
			itemHandoffID := it.HandoffID
			before := len(d.events)
			if it.Assignment == nil || it.Assignment.Runner == from {
				if handoffID == "" {
					handoffID = fmt.Sprintf("H%d", len(d.s.Handoffs)+1)
				}
				itemHandoffID = handoffID
				d.emit(EvItemHandedOff, itemHandedOff{ItemID: id, HandoffID: handoffID, Runner: to, From: from,
					Workstream: workstream, Note: note, PreviousAssignment: it.Assignment})
			} else if itemHandoffID != "" && !slices.Contains(existing, itemHandoffID) {
				existing = append(existing, itemHandoffID)
			}
			if releaseRunning {
				for _, run := range runs {
					if run.RunnerID == from && run.Claimant == actor {
						d.releaseRun(run, opHandoff, id, itemHandoffID, "")
					}
				}
			}
			if len(d.events) == before {
				d.handoffSkip(it, "already_on_runner")
			}
		}
		if handoffID == "" && note != "" {
			if len(existing) > 0 {
				return d.handoffConflict("items are already handed off as " + strings.Join(existing, ", ") + "; a note needs a new handoff")
			}
			return d.handoffConflict("a note needs a new handoff")
		}
		if len(d.events) == 0 {
			return d.handoffConflict("no items moved or runs released")
		}
		return nil
	})
}

func (e *Engine) TakeBack(ctx context.Context, actor, requestID, id string) (Result, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot take back work")
	}
	return e.execute(context.WithValue(ctx, handoffOpKey{}, opTakeBack), actor, requestID, func(d *decider) error {
		if actor == "" || !ValidIdentity(actor) {
			return fail(CodeInvalid, "actor must be a non-empty, valid identity")
		}
		h := d.s.Handoffs[id]
		if h == nil {
			return errUnknown("handoff", id)
		}
		all := h.By == actor || d.cfg.isOperator(actor)
		permitted := false
		for _, itemID := range h.Items {
			it := d.s.Items[itemID]
			ws := d.s.Workstreams[it.Workstream]
			if !all && (ws == nil || !slices.Contains(ws.Owners, actor)) {
				d.handoffSkip(it, "not_permitted")
				continue
			}
			permitted = true
			switch {
			case it.Status == ItemDone || it.Status == ItemDropped:
				d.handoffSkip(it, "closed")
			case it.Status == ItemAwaitingRelease || it.Status == ItemReleasing:
				d.handoffSkip(it, "release_stage")
			case it.HandoffID != id:
				d.handoffSkip(it, "changed")
			default:
				d.emit(EvItemHandoffTakenBack, itemHandoffTakenBack{ItemID: itemID, HandoffID: id, Restored: h.Previous[itemID]})
			}
		}
		if !permitted {
			return fail(CodeForbidden, "take-back requires the handoff creator, a workstream owner or an operator")
		}
		if len(d.events) == 0 {
			return d.handoffConflict("no items restored")
		}
		return nil
	})
}

func compareNumberedIDs(left, right string) int {
	if order := cmp.Compare(len(left), len(right)); order != 0 {
		return order
	}
	return strings.Compare(left, right)
}

func (s *State) handoffRuns(it *Item) []*Run {
	var runs []*Run
	if run := s.Runs[it.PlanRunID]; run != nil && !run.Closed {
		runs = append(runs, run)
	}
	for _, sliceID := range it.Slices {
		if run := s.Runs[s.Slices[sliceID].RunID]; run != nil && !run.Closed {
			runs = append(runs, run)
		}
	}
	slices.SortFunc(runs, func(left, right *Run) int { return compareNumberedIDs(left.ID, right.ID) })
	return runs
}

func (d *decider) handoffSkip(it *Item, reason string) {
	d.note("%s (%s): %s", it.Ref, it.ID, reason)
}

func (d *decider) handoffConflict(message string) error {
	if len(d.notes) > 0 {
		message += ": " + strings.Join(d.notes[:min(20, len(d.notes))], "; ")
		if len(d.notes) > 20 {
			message += fmt.Sprintf("; and %d more", len(d.notes)-20)
		}
	}
	return fail(CodeConflict, "%s", message)
}

func (s *State) historyHandoff(it *Item) *HistoryHandoff {
	if h := s.Handoffs[it.HandoffID]; h != nil {
		return &HistoryHandoff{ID: h.ID, By: h.By, Note: h.Note}
	}
	return nil
}
