package flow

import (
	"context"
	"maps"
	"slices"
	"time"
)

const (
	EvSkillRegistered = "skill_registered"
	EvSkillUpdated    = "skill_updated"
	EvSkillRemoved    = "skill_removed"
)

// SkillPin is the immutable provenance retained independently of registry changes.
type SkillPin struct {
	Name      string `json:"name"`
	Repo      string `json:"repo"`
	SourceURL string `json:"source_url"`
	Path      string `json:"path"`
	Commit    string `json:"commit"`
	Digest    string `json:"digest"`
	Scripts   string `json:"scripts,omitempty"`
}
type SkillPolicy interface {
	ResolveSkill(string, bool) (SkillPin, error)
}
type FileSkillPolicy interface{ FileDispatcherSkill(string, string) string }
type SkillCollector interface {
	CollectSkillBlobs(context.Context, time.Time, map[string]bool) error
}
type skillChange struct {
	Name      string   `json:"name"`
	Pin       SkillPin `json:"pin"`
	OldCommit string   `json:"old_commit,omitempty"`
	OldDigest string   `json:"old_digest,omitempty"`
	NewCommit string   `json:"new_commit,omitempty"`
	NewDigest string   `json:"new_digest,omitempty"`
}

// ReconcileSkills publishes only a completely hydrated registry. Call before admission.
func (e *Engine) ReconcileSkills(ctx context.Context, actor string, pins map[string]SkillPin) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := ctx.Value(runGrantKey{}).(RunGrant); ok {
		return Result{}, fail(CodeForbidden, "a run token cannot register skills")
	}
	if ctx.Value(instanceConfigKey{}) != true {
		return Result{}, fail(CodeForbidden, "skill registry is instance configuration")
	}
	if !ValidActor(actor) {
		return Result{}, fail(CodeInvalid, "invalid skill registry actor")
	}
	d := e.newDecider(e.clock(), actor, "")
	for _, name := range slices.Sorted(maps.Keys(pins)) {
		pin := pins[name]
		old, ok := e.state.Skills[name]
		if ok && old == pin {
			continue
		}
		kind := EvSkillRegistered
		if ok {
			kind = EvSkillUpdated
		}
		d.emit(kind, skillChange{Name: name, Pin: pin, OldCommit: old.Commit, OldDigest: old.Digest, NewCommit: pin.Commit, NewDigest: pin.Digest})
	}
	for _, name := range slices.Sorted(maps.Keys(e.state.Skills)) {
		if _, ok := pins[name]; !ok {
			old := e.state.Skills[name]
			d.emit(EvSkillRemoved, skillChange{Name: name, Pin: old, OldCommit: old.Commit, OldDigest: old.Digest})
		}
	}
	result, err := e.commit(ctx, d)
	if err == nil {
		err = e.collectSkillsLocked(ctx, e.clock())
	}
	return result, err
}
func (e *Engine) collectSkillsLocked(ctx context.Context, now time.Time) error {
	gc, ok := e.store.(SkillCollector)
	if !ok {
		return nil
	}
	retention := e.cfg.SkillRetention
	if retention <= 0 {
		retention = 720 * time.Hour
	}
	cutoff := now.Add(-retention)
	keep := map[string]bool{}
	for _, p := range e.state.Skills {
		keep[p.Digest] = true
	}
	for _, w := range e.state.Workstreams {
		for _, d := range w.Dispatchers {
			keep[d.SkillPin.Digest] = true
		}
	}
	for _, r := range e.state.Runs {
		if r.SkillPin != nil && (!r.Closed || r.ClosedAt.IsZero() || !r.ClosedAt.Before(cutoff)) {
			keep[r.SkillPin.Digest] = true
		}
	}
	return gc.CollectSkillBlobs(ctx, cutoff, keep)
}
