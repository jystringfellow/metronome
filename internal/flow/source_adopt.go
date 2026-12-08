package flow

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sourceProvenance struct {
	workstream, source, target string
}

type SourceAdoptMove struct {
	Ref            string `json:"ref"`
	ItemID         string `json:"item_id"`
	FromSource     string `json:"from_source"`
	FromTargetID   string `json:"from_target_id"`
	Source         string `json:"source"`
	SourceTargetID string `json:"source_target_id"`
	Unchanged      bool   `json:"unchanged"`
}

type SourceAdoptResult struct {
	DryRun bool              `json:"dry_run"`
	Moves  []SourceAdoptMove `json:"moves"`
	Events []Event           `json:"events"`
}

func validAdoptionRef(ref string) bool {
	return ref != "" && strings.TrimSpace(ref) == ref && utf8.ValidString(ref) && !strings.ContainsFunc(ref, unicode.IsControl)
}

func (e *Engine) PrecheckSourceAdoption(ctx context.Context, actor, requestID, workstream, name string, refs []string) (StoredSource, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	refs = e.state.canonicalRefs(refs)

	source, err := e.checkSourceAdoption(ctx, actor, requestID, workstream, name, refs)
	if err != nil {
		return StoredSource{}, err
	}
	snapshot := *source
	snapshot.Params = maps.Clone(source.Params)
	return snapshot, nil
}

func (e *Engine) checkSourceAdoption(ctx context.Context, actor, requestID, workstream, name string, refs []string) (*StoredSource, error) {
	if ctx.Value(runGrantKey{}) != nil || !e.cfg.isOperator(actor) {
		return nil, fail(CodeForbidden, "source adoption requires an instance operator without a run token")
	}
	if requestID != "" {
		return nil, fail(CodeInvalid, "source adoption does not accept a request ID")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ws := e.state.Workstreams[workstream]
	var source *StoredSource
	if ws != nil {
		source = ws.Sources[name]
	}
	if rev, ok := ctx.Value(loopRevisionKey{}).(loopRevision); ok &&
		(rev.name != name || rev.workstream != workstream || source == nil || rev.seq != source.Revision) {
		return nil, fail(CodeConflict, "source definition was replaced")
	}
	if ws == nil {
		return nil, errUnknown("workstream", workstream)
	}
	if source == nil {
		return nil, errUnknown("source", name)
	}
	if len(refs) == 0 {
		return nil, fail(CodeInvalid, "source adoption needs at least one ref")
	}
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if !validAdoptionRef(ref) {
			return nil, fail(CodeInvalid, "invalid item ref")
		}
		if seen[ref] {
			return nil, fail(CodeInvalid, "repeated item ref %q", ref)
		}
		seen[ref] = true
		item := e.state.Items[e.state.byRef[ref]]
		if item == nil || item.Workstream != workstream {
			return nil, errUnknown("item ref in workstream", ref)
		}
		if item.Status == ItemDone || item.Status == ItemDropped {
			return nil, fail(CodeConflict, "item %q is %s", ref, item.Status)
		}
	}
	return source, nil
}

func (e *Engine) AdoptSourceItems(ctx context.Context, actor, requestID, workstream, name string, refs []string, items []BacklogItem, dryRun bool) (SourceAdoptResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	items = e.state.canonicalBacklog(items)

	refs = e.state.canonicalRefs(refs)

	source, err := e.checkSourceAdoption(ctx, actor, requestID, workstream, name, refs)
	if err != nil {
		return SourceAdoptResult{}, err
	}
	items, err = normaliseBacklog(items)
	if err != nil {
		return SourceAdoptResult{}, fail(CodeInvalid, "source query returned an invalid backlog item")
	}
	for _, item := range items {
		if !validAdoptionRef(item.Ref) {
			return SourceAdoptResult{}, fail(CodeInvalid, "source query returned an invalid backlog ref")
		}
	}
	positions, err := backlogPositions(items)
	if err != nil {
		return SourceAdoptResult{}, fail(CodeInvalid, "source query returned duplicate refs")
	}
	result := SourceAdoptResult{DryRun: dryRun, Moves: make([]SourceAdoptMove, 0, len(refs)), Events: []Event{}}
	var changes []itemSourceAdopted
	for _, ref := range refs {
		if positions[ref] == 0 {
			return SourceAdoptResult{}, fail(CodeConflict, "source query did not return item %q", ref)
		}
		item := e.state.Items[e.state.byRef[ref]]
		unchanged := item.Source == name && item.SourceTarget == source.Target
		result.Moves = append(result.Moves, SourceAdoptMove{
			Ref: ref, ItemID: item.ID, FromSource: item.Source, FromTargetID: SourceTargetID(item.SourceTarget),
			Source: name, SourceTargetID: SourceTargetID(source.Target), Unchanged: unchanged,
		})
		if !unchanged {
			changes = append(changes, itemSourceAdopted{
				Workstream: workstream, ItemID: item.ID, Ref: ref, FromSource: item.Source, FromTarget: item.SourceTarget,
				Source: name, SourceTarget: source.Target,
			})
		}
	}
	if err := ctx.Err(); err != nil {
		return SourceAdoptResult{}, err
	}
	if dryRun || len(changes) == 0 {
		return result, nil
	}
	committed, err := e.executeScoped(ctx, actor, "", workstream, false, proposalOp{}, nil, func(d *decider) error {
		for _, change := range changes {
			d.emit(EvItemSourceAdopted, change)
		}
		return nil
	})
	if err != nil {
		return SourceAdoptResult{}, err
	}
	result.Events = slices.Clone(committed.Events)
	for index, change := range changes {
		change.FromTarget = SourceTargetID(change.FromTarget)
		change.SourceTarget = SourceTargetID(change.SourceTarget)
		result.Events[index].Data, _ = json.Marshal(change)
	}
	return result, nil
}
