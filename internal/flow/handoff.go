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
	ItemID             string             `json:"item_id"`
	HandoffID          string             `json:"handoff_id"`
	Runner             string             `json:"runner"`
	From               string             `json:"from"`
	Workstream         string             `json:"workstream,omitempty"`
	Note               string             `json:"note"`
	PreviousAssignment *Assignment        `json:"previous_assignment"`
	Request            *handoffRequestRef `json:"request,omitempty"`
}

type HandoffExpected struct {
	Items []string `json:"items"`
	Runs  []string `json:"runs"`
}

type TakeBackExpected struct {
	Items []string `json:"items"`
}

type handoffRequestRef struct {
	From           string          `json:"from"`
	To             string          `json:"to"`
	Workstream     string          `json:"workstream"`
	Note           string          `json:"note"`
	ReleaseRunning bool            `json:"release_running"`
	Expected       HandoffExpected `json:"expected"`
}

type handoffReplayCheck func([]Event) bool

type handoffReplayKey struct{}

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
	return e.HandOffExpected(ctx, actor, requestID, from, to, workstream, note, releaseRunning, nil)
}

func ValidateHandoffNote(note string) error {
	if len(note) > 500 || !utf8.ValidString(note) || strings.ContainsFunc(note, func(char rune) bool {
		return unicode.IsControl(char) || char == '\u2028' || char == '\u2029'
	}) || HoldsRunToken(note) {
		return fail(CodeInvalid, "handoff note must be one UTF-8 line of at most 500 bytes without controls or credentials")
	}
	return nil
}

func canonicalIDs(ids []string) []string {
	sorted := append([]string{}, ids...)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

func handoffIDs(events []Event) (items, runs []string) {
	for _, ev := range events {
		switch ev.Type {
		case EvItemHandedOff, EvItemHandoffTakenBack:
			var item itemRef
			if json.Unmarshal(ev.Data, &item) == nil {
				items = append(items, item.ItemID)
			}
		case EvRunClosed:
			var closed runClosed
			if json.Unmarshal(ev.Data, &closed) == nil && closed.Via == opHandoff {
				runs = append(runs, closed.RunID)
			}
		}
	}
	return canonicalIDs(items), canonicalIDs(runs)
}

func (ref *handoffRequestRef) matches(events []Event) bool {
	items, runs := handoffIDs(events)
	return slices.Equal(items, ref.Expected.Items) && slices.Equal(runs, ref.Expected.Runs)
}

func (ref *handoffRequestRef) matchesReplay(events []Event) bool {
	if !ref.matches(events) {
		return false
	}
	for _, ev := range events {
		if ev.Type == EvFlagRaised {
			var flag flagRaised
			if json.Unmarshal(ev.Data, &flag) == nil && flag.UnconfirmedRemote != nil {
				continue
			}
		}
		var payload struct {
			Request *handoffRequestRef `json:"request"`
		}
		if handoffOp(ev) != opHandoff || json.Unmarshal(ev.Data, &payload) != nil || payload.Request == nil {
			return false
		}
		prior := payload.Request
		if !ref.matchesArguments(prior) || !slices.Equal(prior.Expected.Items, ref.Expected.Items) || !slices.Equal(prior.Expected.Runs, ref.Expected.Runs) {
			return false
		}
	}
	return true
}

func (ref *handoffRequestRef) matchesArguments(prior *handoffRequestRef) bool {
	return prior.From == ref.From && prior.To == ref.To && prior.Workstream == ref.Workstream && prior.Note == ref.Note && prior.ReleaseRunning == ref.ReleaseRunning
}

func (e *Engine) HandOffExpected(ctx context.Context, actor, requestID, from, to, workstream, note string, releaseRunning bool, expected *HandoffExpected) (Result, error) {
	ctx = e.requirePermission(ctx, "contribute", Subject{}, workstream)
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot hand off work")
	}
	var ref *handoffRequestRef
	if expected != nil {
		ref = &handoffRequestRef{From: from, To: to, Workstream: workstream, Note: note, ReleaseRunning: releaseRunning,
			Expected: HandoffExpected{Items: canonicalIDs(expected.Items), Runs: canonicalIDs(expected.Runs)}}
		ctx = context.WithValue(ctx, handoffReplayKey{}, handoffReplayCheck(ref.matchesReplay))
	}
	return e.execute(context.WithValue(ctx, handoffOpKey{}, opHandoff), actor, requestID, func(d *decider) error {
		if err := d.validateHandoff(from, to, workstream); err != nil {
			return err
		}
		if err := ValidateHandoffNote(note); err != nil {
			return err
		}
		handoffID, existing := d.decideHandoff(from, to, workstream, releaseRunning)
		if ref != nil && !ref.matches(d.events) {
			return fail(CodeConflict, "handoff candidates changed; preview again")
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
		for index := range d.events {
			ev := &d.events[index]
			switch ev.Type {
			case EvItemHandedOff:
				setHandoffPayload(ev, func(item *itemHandedOff) { item.Note, item.Request = note, ref })
			case EvRunClosed:
				if ref != nil {
					setHandoffPayload(ev, func(closed *runClosed) { closed.Request = ref })
				}
			}
		}
		return nil
	})
}

func setHandoffPayload[Payload any](ev *Event, update func(*Payload)) {
	var payload Payload
	if err := json.Unmarshal(ev.Data, &payload); err != nil {
		panic(err)
	}
	update(&payload)
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	ev.Data = data
}

func (d *decider) validateHandoff(from, to, workstream string) error {
	actor := d.actor
	if d.cfg.SignIn && ((workstream == "" && !hasAnyWorkstreamRole(d.s, d.cfg, actor)) || (workstream != "" && !canContribute(d.s, d.cfg, d.s.Workstreams[workstream], actor))) {
		return fail(CodeForbidden, "handoff requires a workstream collaborator, owner or operator")
	}
	if from == "" || to == "" || actor == "" || !ValidIdentity(from) || !ValidIdentity(to) || !ValidIdentity(actor) {
		return fail(CodeInvalid, "from, to and actor must be non-empty, valid identities")
	}
	if from == to {
		return fail(CodeInvalid, "from and to must name different runners")
	}
	if workstream != "" && d.s.Workstreams[workstream] == nil {
		return errUnknown("workstream", workstream)
	}
	return nil
}

func (d *decider) decideHandoff(from, to, workstream string, releaseRunning bool) (string, []string) {
	actor := d.actor
	var handoffID string
	var existing []string
	for _, id := range slices.SortedFunc(maps.Keys(d.s.Items), compareNumberedIDs) {
		it := d.s.Items[id]
		if it.Owner != actor || (d.cfg.SignIn && !canContribute(d.s, d.cfg, d.s.Workstreams[it.Workstream], actor)) || (workstream != "" && it.Workstream != workstream) {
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
				Workstream: workstream, PreviousAssignment: it.Assignment})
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
	return handoffID, existing
}

func (e *Engine) TakeBack(ctx context.Context, actor, requestID, id string) (Result, error) {
	return e.TakeBackExpected(ctx, actor, requestID, id, nil)
}

func (e *Engine) TakeBackExpected(ctx context.Context, actor, requestID, id string, expected *TakeBackExpected) (Result, error) {
	ctx = withPermission(ctx, func(st *State, actor string) error {
		d := e.newDecider(e.clock(), actor, "")
		if err := d.decideTakeBack(id); CodeOf(err) == CodeForbidden {
			return err
		}
		return nil
	})
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot take back work")
	}
	var items []string
	if expected != nil {
		items = canonicalIDs(expected.Items)
		ctx = context.WithValue(ctx, handoffReplayKey{}, handoffReplayCheck(func(events []Event) bool {
			for _, ev := range events {
				var restored itemHandoffTakenBack
				if ev.Type != EvItemHandoffTakenBack || json.Unmarshal(ev.Data, &restored) != nil || restored.HandoffID != id {
					return false
				}
			}
			actual, _ := handoffIDs(events)
			return slices.Equal(items, actual)
		}))
	}
	return e.execute(context.WithValue(ctx, handoffOpKey{}, opTakeBack), actor, requestID, func(d *decider) error {
		if err := d.decideTakeBack(id); err != nil {
			return err
		}
		actual, _ := handoffIDs(d.events)
		if expected != nil && !slices.Equal(items, actual) {
			return fail(CodeConflict, "take-back candidates changed; preview again")
		}
		if len(d.events) == 0 {
			return d.handoffConflict("no items restored")
		}
		return nil
	})
}

func (d *decider) decideTakeBack(id string) error {
	actor := d.actor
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
		if (d.cfg.SignIn && !canContribute(d.s, d.cfg, ws, actor)) || (!all && (ws == nil || !slices.Contains(ws.Owners, actor))) {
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
	return nil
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
