package flow

import (
	"context"
	"encoding/json"
	"maps"
)

const (
	EvPublisherSet     = "workstream_publisher_set"
	EvPublisherRemoved = "workstream_publisher_removed"
	EvPublisherPaused  = "workstream_publisher_paused"
	EvPublisherResumed = "workstream_publisher_resumed"
)

const DefaultPublisherBatch = 100

type PublisherSpec struct {
	SourceSpec
	Batch       int    `json:"batch"`
	GitHubOwner string `json:"github_owner,omitempty"`
}

func DefaultPublisherSpec() PublisherSpec {
	return PublisherSpec{SourceSpec: SourceSpec{Every: "5m"}, Batch: DefaultPublisherBatch}
}

type PublisherPatch struct {
	SourcePatch
	Batch       *int    `json:"batch,omitempty"`
	GitHubOwner *string `json:"github_owner,omitempty"`
}

func (p PublisherPatch) Apply(spec *PublisherSpec) {
	p.SourcePatch.apply(&spec.SourceSpec)
	assign(&spec.Batch, p.Batch)
	assign(&spec.GitHubOwner, p.GitHubOwner)
}

type StoredPublisher struct {
	PublisherSpec
	Revision int64 `json:"revision"`
	Paused   bool  `json:"paused"`
}

type publisherSet struct {
	Workstream string `json:"workstream"`
	PublisherSpec
}

type PublisherOwnerPolicy interface {
	ValidatePublisherOwner(command, owner string) error
}

func storedLoopExists(ws *Workstream, name string) bool {
	return ws.Sources[name] != nil || ws.Dispatchers[name] != nil || ws.Publishers[name] != nil
}

func (s *State) applyPublisher(ev Event, ws *Workstream, ref loopRef) error {
	switch ev.Type {
	case EvPublisherSet:
		var p publisherSet
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		if ws.Publishers == nil {
			ws.Publishers = map[string]*StoredPublisher{}
		}
		prior := ws.Publishers[p.Name]
		if prior == nil {
			delete(s.Publishers, publisherKey(ref.Workstream, p.Name, ""))
		}
		ws.Publishers[p.Name] = &StoredPublisher{PublisherSpec: p.PublisherSpec, Revision: ev.Seq, Paused: prior != nil && prior.Paused}
	case EvPublisherRemoved:
		delete(ws.Publishers, ref.Name)
	case EvPublisherPaused, EvPublisherResumed:
		prior := ws.Publishers[ref.Name]
		if prior == nil {
			return errUnknown("publisher", ref.Name)
		}
		next := *prior
		next.Paused = ev.Type == EvPublisherPaused
		ws.Publishers[ref.Name] = &next
	}
	return nil
}

func (e *Engine) AddPublisher(ctx context.Context, actor, requestID, ws string, spec PublisherSpec) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if storedLoopExists(state, spec.Name) {
			return fail(CodeConflict, "a stored loop with this name already exists")
		}
		if spec.Every == "" {
			spec.Every = "5m"
		}
		return d.savePublisher(ws, spec, nil)
	})
}

func (e *Engine) SetPublisher(ctx context.Context, actor, requestID, ws, name string, patch PublisherPatch) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		old := state.Publishers[name]
		if old == nil {
			return errUnknown("publisher", name)
		}
		spec := old.PublisherSpec
		spec.Params = maps.Clone(spec.Params)
		patch.Apply(&spec)
		return d.savePublisher(ws, spec, old)
	})
}

func (d *decider) savePublisher(ws string, spec PublisherSpec, old *StoredPublisher) error {
	if spec.Batch < 1 || spec.Batch > 1000 {
		return fail(CodeInvalid, "batch must be 1 to 1000")
	}
	if err := d.validateLoop(ws, "publish", &spec.SourceSpec); err != nil {
		return err
	}
	if spec.GitHubOwner != "" {
		policy, ok := d.cfg.Loops.(PublisherOwnerPolicy)
		if !ok {
			return fail(CodeInvalid, "github_owner needs a registered publish command")
		}
		if err := policy.ValidatePublisherOwner(spec.Command, spec.GitHubOwner); err != nil {
			return fail(CodeInvalid, "%s", err)
		}
	}
	if old != nil && old.Batch == spec.Batch && old.GitHubOwner == spec.GitHubOwner && sameSource(old.SourceSpec, spec.SourceSpec) {
		return nil
	}
	d.emit(EvPublisherSet, publisherSet{Workstream: ws, PublisherSpec: spec})
	return nil
}

func (e *Engine) RemovePublisher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if state.Publishers[name] == nil {
			return errUnknown("publisher", name)
		}
		d.emit(EvPublisherRemoved, loopRef{Workstream: ws, Name: name})
		return nil
	})
}

func (e *Engine) PausePublisher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.setPublisherPaused(ctx, actor, requestID, ws, name, true)
}

func (e *Engine) ResumePublisher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.setPublisherPaused(ctx, actor, requestID, ws, name, false)
}

func (e *Engine) setPublisherPaused(ctx context.Context, actor, requestID, ws, name string, paused bool) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		stored := state.Publishers[name]
		if stored == nil {
			return errUnknown("publisher", name)
		}
		if stored.Paused != paused {
			kind := EvPublisherResumed
			if paused {
				kind = EvPublisherPaused
			}
			d.emit(kind, loopRef{Workstream: ws, Name: name})
		}
		return nil
	})
}

func (s *State) checkPublisherRevision(ctx context.Context, workstream, name string) error {
	rev, ok := ctx.Value(loopRevisionKey{}).(loopRevision)
	if !ok {
		return nil
	}
	var stored *StoredPublisher
	if ws := s.Workstreams[workstream]; ws != nil {
		stored = ws.Publishers[name]
	}
	if rev.workstream != workstream || rev.name != name || stored == nil || stored.Revision != rev.seq || stored.Paused {
		return fail(CodeConflict, "publisher definition is no longer current")
	}
	return nil
}
