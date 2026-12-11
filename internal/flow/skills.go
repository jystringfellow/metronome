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
	Kind      string `json:"kind,omitempty"`
}
type SkillPolicy interface {
	ResolveSkill(string, bool) (SkillPin, error)
}
type FileSkillPolicy interface{ FileDispatcherSkill(string, string) string }
type SkillCollector interface {
	CollectSkillBlobs(context.Context, time.Time, map[string]bool) error
}
type skillChange struct {
	Name        string   `json:"name"`
	Pin         SkillPin `json:"pin"`
	OldCommit   string   `json:"old_commit,omitempty"`
	OldDigest   string   `json:"old_digest,omitempty"`
	NewCommit   string   `json:"new_commit,omitempty"`
	NewDigest   string   `json:"new_digest,omitempty"`
	ByReference bool     `json:"by_reference,omitempty"`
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
		if ok && old == pin && !e.state.SkillsByReference[name] {
			continue
		}
		kind := EvSkillRegistered
		if ok {
			kind = EvSkillUpdated
		}
		d.emit(kind, skillChange{Name: name, Pin: pin, OldCommit: old.Commit, OldDigest: old.Digest, NewCommit: pin.Commit, NewDigest: pin.Digest})
	}
	for _, name := range slices.Sorted(maps.Keys(e.state.Skills)) {
		if _, ok := pins[name]; !ok && !e.state.SkillsByReference[name] {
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
func (e *Engine) skillCutoff(now time.Time) time.Time {
	retention := e.cfg.SkillRetention
	if retention <= 0 {
		retention = 720 * time.Hour
	}
	return now.Add(-retention)
}

type SkillReference struct {
	Digest string   `json:"digest"`
	Kind   string   `json:"kind"`
	Name   string   `json:"name"`
	Pin    SkillPin `json:"pin"`
}

func (e *Engine) skillReferencesLocked(cutoff time.Time) []SkillReference {
	var refs []SkillReference
	add := func(kind, name string, pin SkillPin) {
		if pin.Digest != "" {
			refs = append(refs, SkillReference{Digest: pin.Digest, Kind: kind, Name: name, Pin: pin})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(e.state.Skills)) {
		add("registry", name, e.state.Skills[name])
	}
	for _, wsName := range slices.Sorted(maps.Keys(e.state.Workstreams)) {
		w := e.state.Workstreams[wsName]
		for _, name := range slices.Sorted(maps.Keys(w.Dispatchers)) {
			d := w.Dispatchers[name]
			add("dispatcher", wsName+"/"+name, d.SkillPin)
			if d.Pending != nil {
				add("pending_dispatcher", wsName+"/"+name, d.Pending.SkillPin)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(e.state.Runs)) {
		r := e.state.Runs[id]
		if r.SkillPin != nil && (!r.Closed || r.ClosedAt.IsZero() || !r.ClosedAt.Before(cutoff)) {
			add("run", id, *r.SkillPin)
		}
	}
	return refs
}

func (e *Engine) SkillReferences() []SkillReference {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.skillReferencesLocked(e.skillCutoff(e.clock()))
}

func (e *Engine) SkillRegistry() []SkillPin {
	e.mu.Lock()
	defer e.mu.Unlock()
	pins := make([]SkillPin, 0, len(e.state.Skills))
	for _, name := range slices.Sorted(maps.Keys(e.state.Skills)) {
		pins = append(pins, e.state.Skills[name])
	}
	return pins
}

func (e *Engine) collectSkillsLocked(ctx context.Context, now time.Time) error {
	gc, ok := e.store.(SkillCollector)
	if !ok {
		return nil
	}
	cutoff := e.skillCutoff(now)
	keep := map[string]bool{}
	for _, ref := range e.skillReferencesLocked(cutoff) {
		keep[ref.Digest] = true
	}
	return gc.CollectSkillBlobs(ctx, cutoff, keep)
}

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

const (
	SkillBindingRegistered = "registered"
	SkillBindingUpdated    = "updated"
	SkillBindingBound      = "bound"
)

type SkillBinding struct {
	Outcome   string   `json:"outcome"`
	Pin       SkillPin `json:"pin"`
	OldCommit string   `json:"old_commit,omitempty"`
}

func (e *Engine) CanManageWorkstream(ctx context.Context, actor, ws string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return fail(CodeForbidden, "a run token cannot manage workstream loops")
	}
	state := e.state.Workstreams[ws]
	if state == nil {
		return errUnknown("workstream", ws)
	}
	if !e.canManage(state, actor) {
		return fail(CodeForbidden, "workstream management requires an owner or operator")
	}
	return archivedConflict(state)
}

// BindDispatcherSkill replays an already committed request ID from its recorded events, so a retry may pass a zero pin.
func (e *Engine) BindDispatcherSkill(ctx context.Context, actor, requestID, ws, name string, patch DispatcherPatch, pin SkillPin, previous string) (Result, error) {
	if patch.Skill != nil {
		return Result{}, fail(CodeInvalid, "skill and skill_ref cannot be used together")
	}
	binding := &SkillBinding{Outcome: SkillBindingBound, Pin: pin}
	result, err := e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if err := skill.ValidatePin(pin.SourceURL, pin.Path, pin.Commit, pin.Digest); err != nil || !ValidWorkstreamName(pin.Name) || pin.Repo == "" {
			return fail(CodeInvalid, "invalid skill pin")
		}
		old := state.Dispatchers[name]
		if old == nil {
			return errUnknown("dispatcher", name)
		}
		own := old.SkillPin
		if old.Pending != nil {
			own = old.Pending.SkillPin
		}
		current, registered := d.s.Skills[pin.Name]
		// Rebinding at the commit this dispatcher already holds must not move the shared entry another workstream re-pinned.
		keepOwn := registered && pin == own && current != pin && d.s.SkillsByReference[pin.Name]
		if !keepOwn && (registered && current.Commit != previous || !registered && previous != "") {
			return fail(CodeConflict, "skill %q changed in the registry while binding; review it again", pin.Name)
		}
		var change *skillChange
		switch {
		case keepOwn:
		case !registered:
			binding.Outcome = SkillBindingRegistered
			change = &skillChange{Name: pin.Name, Pin: pin, NewCommit: pin.Commit, NewDigest: pin.Digest, ByReference: true}
		case current != pin:
			if !d.s.SkillsByReference[pin.Name] {
				return fail(CodeConflict, "skill %q is declared in the instance file; re-pin it with skill update", pin.Name)
			}
			binding.Outcome, binding.OldCommit = SkillBindingUpdated, current.Commit
			change = &skillChange{Name: pin.Name, Pin: pin, OldCommit: current.Commit, OldDigest: current.Digest, NewCommit: pin.Commit, NewDigest: pin.Digest, ByReference: true}
		}
		spec := old.DispatcherSpec
		if old.Pending != nil {
			spec = old.Pending.Spec
		}
		patch.Skill = &pin.Name
		patch.Apply(&spec)
		d.boundSkill = &pin
		if err := d.saveDispatcher(ws, spec, old); err != nil {
			return err
		}
		if change != nil {
			kind := EvSkillRegistered
			if registered {
				kind = EvSkillUpdated
			}
			d.emit(kind, *change)
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if result.Duplicate {
		bound, ok := boundSkillPinFrom(result.Events, ws, name)
		if !ok {
			return Result{}, fail(CodeConflict, "request ID %s was used for a different command", requestID)
		}
		binding = skillBindingFrom(result.Events, bound)
	}
	result.Skill = binding
	return result, nil
}

func boundSkillPinFrom(events []Event, ws, name string) (SkillPin, bool) {
	for _, ev := range events {
		var pin SkillPin
		switch ev.Type {
		case EvDispatcherSet, EvDispatcherTuned:
			var p dispatcherSet
			if json.Unmarshal(ev.Data, &p) != nil || p.Workstream != ws || p.Name != name || !p.BoundByReference {
				continue
			}
			pin = p.SkillPin
			if p.Pending != nil {
				pin = p.Pending.SkillPin
			}
		case EvDispatcherUpdatePending:
			var p dispatcherUpdatePending
			if json.Unmarshal(ev.Data, &p) != nil || p.Workstream != ws || p.Name != name || !p.BoundByReference {
				continue
			}
			pin = p.SkillPin
		default:
			continue
		}
		if pin.Name != "" {
			return pin, true
		}
	}
	for _, ev := range events {
		var change skillChange
		if (ev.Type == EvSkillRegistered || ev.Type == EvSkillUpdated) && json.Unmarshal(ev.Data, &change) == nil && change.ByReference && change.Pin.Name != "" {
			return change.Pin, true
		}
	}
	return SkillPin{}, false
}

func skillBindingFrom(events []Event, pin SkillPin) *SkillBinding {
	binding := &SkillBinding{Outcome: SkillBindingBound, Pin: pin}
	for _, ev := range events {
		if ev.Type != EvSkillRegistered && ev.Type != EvSkillUpdated {
			continue
		}
		var change skillChange
		if json.Unmarshal(ev.Data, &change) != nil || change.Name != pin.Name {
			continue
		}
		binding.Pin = change.Pin
		if ev.Type == EvSkillRegistered {
			binding.Outcome = SkillBindingRegistered
		} else {
			binding.Outcome, binding.OldCommit = SkillBindingUpdated, change.OldCommit
		}
		break
	}
	return binding
}
