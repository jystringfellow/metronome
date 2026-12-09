package flow

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
)

const (
	EvCollaboratorAdded   = "workstream_collaborator_added"
	EvCollaboratorRemoved = "workstream_collaborator_removed"
	EvCollaboratorsSeeded = "workstream_collaborators_seeded"
)

type collaboratorChange struct {
	Collaborators []string `json:"collaborators,omitempty"`
	Workstream    string   `json:"workstream"`
	Actor         string   `json:"actor,omitempty"`
}

type collaboratorReplayKey struct{}

type collaboratorOperation struct {
	change collaboratorChange
	kind   string
}

func matchCollaboratorReplay(ctx context.Context, actor string, event Event) bool {
	op, collaborator := ctx.Value(collaboratorReplayKey{}).(collaboratorOperation)
	if event.Type != EvCollaboratorAdded && event.Type != EvCollaboratorRemoved {
		return !collaborator
	}
	var change collaboratorChange
	return collaborator && event.Type == op.kind && actor == event.Actor && json.Unmarshal(event.Data, &change) == nil && change.Workstream == op.change.Workstream && change.Actor == op.change.Actor
}

func (e *Engine) AddCollaborator(ctx context.Context, actor, requestID, name, collaborator string) (Result, error) {
	return e.changeCollaborator(ctx, actor, requestID, name, collaborator, EvCollaboratorAdded)
}

func (e *Engine) RemoveCollaborator(ctx context.Context, actor, requestID, name, collaborator string) (Result, error) {
	return e.changeCollaborator(ctx, actor, requestID, name, collaborator, EvCollaboratorRemoved)
}

func (e *Engine) changeCollaborator(ctx context.Context, actor, requestID, name, collaborator, kind string) (Result, error) {
	change := collaboratorChange{Workstream: name, Actor: collaborator}
	ctx = context.WithValue(ctx, collaboratorReplayKey{}, collaboratorOperation{change: change, kind: kind})
	return e.manageChecked(ctx, actor, requestID, name, func() error {
		return e.checkCollaboratorChange(collaborator, kind)
	}, func(d *decider, ws *Workstream) error {
		e.emitCollaboratorChange(d, ws, collaborator, kind)
		return nil
	})
}

func (e *Engine) checkCollaboratorChange(collaborator, kind string) error {
	if !ValidMember(collaborator) || (e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(collaborator)) {
		return fail(CodeInvalid, "invalid collaborator identity")
	}
	if kind == EvCollaboratorAdded {
		if reason := memberCollision(e.state, e.cfg, collaborator); reason != "" {
			return fail(CodeInvalid, "cannot add collaborator: %s", reason)
		}
	}
	return nil
}

// emitCollaboratorChange reports false when the workstream already matches the change.
func (e *Engine) emitCollaboratorChange(d *decider, ws *Workstream, collaborator, kind string) bool {
	if (kind == EvCollaboratorAdded) == slices.Contains(ws.Collaborators, collaborator) {
		return false
	}
	d.emit(kind, collaboratorChange{Workstream: ws.Name, Actor: collaborator})
	return true
}

// ActiveCollaborators projects eligibility against current config and all workstream run identities.
func (s *State) ActiveCollaborators(cfg Config, name string) []string {
	out := []string{}
	if ws := s.Workstreams[name]; ws != nil {
		for _, actor := range ws.Collaborators {
			if ValidMember(actor) && (cfg.SafeIdentity == nil || cfg.SafeIdentity(actor)) && memberCollision(s, cfg, actor) == "" {
				out = append(out, actor)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *State) IsActiveCollaborator(cfg Config, name, actor string) bool {
	return slices.Contains(s.ActiveCollaborators(cfg, name), actor)
}

func (e *Engine) SeedCollaborators(ctx context.Context, actor string, seeds map[string][]string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot seed workstream collaborators")
	}
	d := e.newDecider(e.clock(), actor, "")
	for _, name := range slices.Sorted(maps.Keys(seeds)) {
		ws := d.s.Workstreams[name]
		if ws == nil {
			return Result{}, errUnknown("workstream", name)
		}
		if err := archivedConflict(ws); err != nil {
			return Result{}, err
		}
		if ws.CollaboratorsSeeded {
			continue
		}
		collaborators := seeds[name]
		for entry, collaborator := range collaborators {
			if !ValidMember(collaborator) || (e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(collaborator)) || e.cfg.ServiceActors[collaborator] {
				return Result{}, fail(CodeInvalid, "workstream %s: invalid collaborators[%d] entry", name, entry)
			}
		}
		d.emit(EvCollaboratorsSeeded, collaboratorChange{Workstream: name, Collaborators: collaborators})
	}
	return e.commit(ctx, d)
}
