package flow

import (
	"context"
	"encoding/json"
	"github.com/jystringfellow/metronome/internal/skill"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	EvSkillRegistered = "skill_registered"
	EvSkillUpdated    = "skill_updated"
	EvSkillRemoved    = "skill_removed"
)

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

// SkillArchiveReader returns only stored archives whose compressed hash and content
// have both been verified. Claims and delivery never contact the source repository.
type SkillArchiveReader interface {
	VerifiedSkillArchive(context.Context, string) ([]byte, error)
}

const EvSkillFetchFailed = "skill_fetch_failed"

type skillFetchFailed struct {
	Pin    SkillPin `json:"skill_pin"`
	Reason string   `json:"reason"`
}

func claimBundleHash(stage, workstream, target string, pin *SkillPin) string {
	data, _ := json.Marshal(struct {
		Stage      string    `json:"stage"`
		Workstream string    `json:"workstream"`
		Target     string    `json:"target"`
		Skill      *SkillPin `json:"skill_pin,omitempty"`
	}{stage, workstream, target, pin})
	return skill.Hash(data)
}

func (d *decider) runSkill(id string) *SkillPin {
	if r := d.s.Runs[id]; r != nil {
		return r.SkillPin
	}
	return nil
}

func (e *Engine) archive(ctx context.Context, pin *SkillPin) ([]byte, error) {
	reader, ok := e.store.(SkillArchiveReader)
	if !ok || pin == nil {
		return nil, fail(CodeConflict, "stored skill archive unavailable")
	}
	archive, err := reader.VerifiedSkillArchive(ctx, pin.Digest)
	if err != nil {
		return nil, fail(CodeConflict, "stored skill archive unavailable or invalid")
	}
	return archive, nil
}

func (e *Engine) RunSkillArchive(ctx context.Context, id string) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.state.Runs[id]
	if r == nil {
		return nil, errUnknown("run", id)
	}
	if r.SkillPin == nil {
		return nil, fail(CodeNotFound, "run has no bound skill")
	}
	return e.archive(ctx, r.SkillPin)
}

func (e *Engine) claimSkill(ctx context.Context) (*SkillPin, error) {
	ref := DispatcherFrom(ctx)
	if ref == nil {
		return nil, nil
	}
	var pin SkillPin
	if ref.Origin == "stored" {
		ws := e.state.Workstreams[ref.Workstream]
		if ws == nil || ws.Dispatchers[ref.Name] == nil {
			return nil, nil
		}
		binding := ws.Dispatchers[ref.Name]
		if binding.Skill == "" {
			return nil, nil
		}
		pin = binding.SkillPin
		if pin.Name != binding.Skill || pin.Scripts == "sandboxed" && !binding.Sandboxed {
			return nil, fail(CodeConflict, "invalid dispatcher skill binding")
		}
	} else if policy, ok := e.cfg.Skills.(FileSkillPolicy); ok {
		name := policy.FileDispatcherSkill(ref.Workstream, ref.Name)
		if name == "" {
			return nil, nil
		}
		sandboxed := false
		if p, ok := e.cfg.Skills.(interface{ FileDispatcherSandboxed(string, string) bool }); ok {
			sandboxed = p.FileDispatcherSandboxed(ref.Workstream, ref.Name)
		}
		var err error
		pin, err = e.cfg.Skills.ResolveSkill(name, sandboxed)
		if err != nil {
			return nil, fail(CodeConflict, "invalid dispatcher skill binding")
		}
	} else {
		return nil, nil
	}
	if err := skill.ValidatePin(pin.SourceURL, pin.Path, pin.Commit, pin.Digest); err != nil {
		return nil, fail(CodeConflict, "invalid dispatcher skill binding")
	}
	if _, err := e.archive(ctx, &pin); err != nil {
		// A failed decider is discarded. Persist this independent audit under the
		// engine lock, without consuming the unsuccessful claim's request ID.
		if !e.state.SkillFailures[pin.Digest] {
			d := e.newDecider(e.clock(), "metronome", "skill-fetch:"+pin.Digest)
			d.emit(EvSkillFetchFailed, skillFetchFailed{Pin: pin, Reason: "stored skill archive unavailable or invalid"})
			auditCtx := context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil))
			if _, auditErr := e.commit(auditCtx, d); auditErr != nil {
				return nil, auditErr
			}
		}
		return nil, err
	}
	return &pin, nil
}

// SkillRef is stable provenance shared by runners and generated PR bodies.
func SkillRef(pin SkillPin) string {
	repo := pin.Repo
	if u, err := url.Parse(pin.SourceURL); err == nil && u.Hostname() != "" && !strings.EqualFold(u.Host, "github.com") {
		repo = u.Host + "/" + repo
	}
	commit := pin.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	return repo + "@" + commit + " " + pin.Digest
}
