package flow

import (
	"context"
	"encoding/json"
)

type HandoffItem struct {
	ID    string `json:"id"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
}

type HandoffMove struct {
	HandoffItem
	Assignment *Assignment `json:"assignment"`
}

type HandoffRestore struct {
	HandoffItem
	Restored *Assignment `json:"restored"`
}

type HandoffRun struct {
	ID       string `json:"id"`
	ItemID   string `json:"item_id"`
	SliceID  string `json:"slice_id,omitempty"`
	RunnerID string `json:"runner_id"`
}

type HandoffPreview struct {
	Items []HandoffMove `json:"items"`
	Runs  []HandoffRun  `json:"runs"`
	Notes []string      `json:"notes"`
}

type TakeBackPreview struct {
	Items []HandoffRestore `json:"items"`
	Notes []string         `json:"notes"`
}

func (e *Engine) PreviewHandoff(ctx context.Context, actor, from, to, workstream string, releaseRunning bool) (HandoffPreview, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return HandoffPreview{}, fail(CodeForbidden, "a run token cannot preview a handoff")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.newDecider(e.clock(), actor, "")
	if err := d.validateHandoff(from, to, workstream); err != nil {
		return HandoffPreview{}, err
	}
	d.decideHandoff(from, to, workstream, releaseRunning)
	preview := HandoffPreview{Items: []HandoffMove{}, Runs: []HandoffRun{}, Notes: append([]string{}, d.notes...)}
	for _, ev := range d.events {
		switch ev.Type {
		case EvItemHandedOff:
			var move itemHandedOff
			if err := json.Unmarshal(ev.Data, &move); err != nil {
				return HandoffPreview{}, err
			}
			preview.Items = append(preview.Items, HandoffMove{d.handoffItem(move.ItemID), move.PreviousAssignment})
		case EvRunClosed:
			var closed runClosed
			if err := json.Unmarshal(ev.Data, &closed); err != nil {
				return HandoffPreview{}, err
			}
			run := d.s.Runs[closed.RunID]
			preview.Runs = append(preview.Runs, HandoffRun{ID: run.ID, ItemID: closed.ItemID, SliceID: run.SliceID, RunnerID: run.RunnerID})
		}
	}
	return preview, nil
}

func (e *Engine) PreviewTakeBack(ctx context.Context, actor, id string) (TakeBackPreview, error) {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return TakeBackPreview{}, fail(CodeForbidden, "a run token cannot preview a take-back")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.newDecider(e.clock(), actor, "")
	if err := d.decideTakeBack(id); err != nil {
		return TakeBackPreview{}, err
	}
	preview := TakeBackPreview{Items: []HandoffRestore{}, Notes: append([]string{}, d.notes...)}
	for _, ev := range d.events {
		var restore itemHandoffTakenBack
		if err := json.Unmarshal(ev.Data, &restore); err != nil {
			return TakeBackPreview{}, err
		}
		preview.Items = append(preview.Items, HandoffRestore{d.handoffItem(restore.ItemID), restore.Restored})
	}
	return preview, nil
}

func (d *decider) handoffItem(id string) HandoffItem {
	it := d.s.Items[id]
	return HandoffItem{ID: it.ID, Ref: it.Ref, Title: it.Title}
}
