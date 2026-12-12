package flow

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	EvOwnerAdded               = "workstream_owner_added"
	EvOwnerRemoved             = "workstream_owner_removed"
	EvOwnersSeeded             = "workstream_owners_seeded"
	EvSourceSet                = "workstream_source_set"
	EvSourceRemoved            = "workstream_source_removed"
	EvDispatcherTuned          = "workstream_dispatcher_tuned"
	EvDispatcherUpdatePending  = "workstream_dispatcher_update_pending"
	EvDispatcherCancelRecorded = "workstream_dispatcher_cancel_recorded"
	EvDispatcherSet            = "workstream_dispatcher_set"
	EvDispatcherRemoved        = "workstream_dispatcher_removed"
	EvDispatcherPaused         = "workstream_dispatcher_paused"
	EvDispatcherResumed        = "workstream_dispatcher_resumed"
)

type LoopPolicy interface {
	ValidateLoop(workstream, name, kind, command string, params map[string]string) error
}

type FileDispatchers interface {
	FileDispatcher(workstream, name string) bool
}

type SourceTargeter interface {
	SourceTarget(workstream, name, command string, params map[string]string) (target, publishTarget string, err error)
}

type EffectiveStateMap struct {
	Fallback map[string]string
	ByType   map[string]map[string]string
}

type SourceStateMapper interface {
	SourceStateMap(workstream string, source StoredSource) EffectiveStateMap
}

func (e *Engine) SourceStateMap(workstream string, source StoredSource) EffectiveStateMap {
	if policy, ok := e.cfg.Loops.(SourceStateMapper); ok {
		return policy.SourceStateMap(workstream, source)
	}
	return EffectiveStateMap{}
}

type SourceSpec struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Params  map[string]string `json:"params"`
	Every   string            `json:"every"`
}

type SourcePatch struct {
	Command *string            `json:"command,omitempty"`
	Params  *map[string]string `json:"params,omitempty"`
	Every   *string            `json:"every,omitempty"`
}

type DispatcherSettings struct {
	Skill        string `json:"skill,omitempty"`
	Sandboxed    bool   `json:"sandboxed"`
	LinkTemplate string `json:"link_template,omitempty"`
	Runner       string `json:"runner"`
	Stage        string `json:"stage"`
	Assigned     bool   `json:"assigned"`
	Concurrency  int    `json:"concurrency"`
	Remote       bool   `json:"remote"`
	Poll         string `json:"poll"`
	Idle         string `json:"idle"`
	MaxIdle      string `json:"max_idle"`
	MaxFailures  int    `json:"max_failures"`
	OpenPR       bool   `json:"open_pr"`
	PRBase       string `json:"pr_base"`
	Draft        bool   `json:"draft"`
}

func DefaultDispatcherSettings() DispatcherSettings {
	return DispatcherSettings{Stage: "execute", Concurrency: 1, Idle: "30s", MaxIdle: "5m", MaxFailures: 3}
}

func (d DispatcherSettings) Validate(every string, executable bool) error {
	issues := &validation.Issues{}
	d.Check(every, executable, issues)
	return issues.First()
}

func (d DispatcherSettings) Check(every string, executable bool, issues *validation.Issues) {
	idle, _ := time.ParseDuration(d.Idle)
	maximum, _ := time.ParseDuration(d.MaxIdle)
	poll, _ := time.ParseDuration(d.Poll)
	interval, _ := time.ParseDuration(every)
	for _, rule := range []struct {
		field   string
		invalid bool
		reason  string
	}{
		{"link_template", ValidateLinkTemplate(d.LinkTemplate) != nil, "invalid link template"},
		{"runner", strings.TrimSpace(d.Runner) == "" || strings.ContainsFunc(d.Runner, unicode.IsControl), "runner must be nonempty without control characters"},
		{"stage", d.Stage != "execute" && d.Stage != "plan" && d.Stage != "release", "stage must be execute, plan or release"},
		{"command", !executable, "command must have a nonempty executable"},
		{"concurrency", d.Concurrency < 1 || d.Concurrency > 64, "concurrency must be 1 to 64"},
		{"max_failures", d.MaxFailures < 1, "max-failures must be positive"},
		{"idle", idle <= 0, "idle and max-idle must be positive and idle <= max-idle"},
		{"max_idle", (idle > 0 && maximum < idle) || (issues.All && maximum <= 0), "idle and max-idle must be positive and idle <= max-idle"},
		{"every", interval <= 0, "every must be a positive duration"},
		{"poll", d.Poll != "" && (!d.Remote || poll <= 0), "poll must be positive and requires remote"},
		{"open_pr", d.OpenPR && d.Stage != "execute", "open-pr requires stage execute"},
		{"draft", !d.OpenPR && d.Draft, "pr-base and draft require open-pr"},
		{"pr_base", !d.OpenPR && d.PRBase != "", "pr-base and draft require open-pr"},
	} {
		if rule.invalid && issues.Add(rule.field, errors.New(rule.reason)) {
			return
		}
	}
}

type DispatcherSpec struct {
	SourceSpec
	DispatcherSettings
}

func DefaultDispatcherSpec() DispatcherSpec {
	return DispatcherSpec{SourceSpec: SourceSpec{Every: "5m"}, DispatcherSettings: DefaultDispatcherSettings()}
}

type DispatcherPatch struct {
	Skill        *string `json:"skill,omitempty"`
	Sandboxed    *bool   `json:"sandboxed,omitempty"`
	LinkTemplate *string `json:"link_template,omitempty"`
	SourcePatch
	Runner      *string `json:"runner,omitempty"`
	Stage       *string `json:"stage,omitempty"`
	Assigned    *bool   `json:"assigned,omitempty"`
	Concurrency *int    `json:"concurrency,omitempty"`
	Remote      *bool   `json:"remote,omitempty"`
	Poll        *string `json:"poll,omitempty"`
	Idle        *string `json:"idle,omitempty"`
	MaxIdle     *string `json:"max_idle,omitempty"`
	MaxFailures *int    `json:"max_failures,omitempty"`
	OpenPR      *bool   `json:"open_pr,omitempty"`
	PRBase      *string `json:"pr_base,omitempty"`
	Draft       *bool   `json:"draft,omitempty"`
}

func assign[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

func (p SourcePatch) apply(s *SourceSpec) {
	assign(&s.Command, p.Command)
	assign(&s.Params, p.Params)
	assign(&s.Every, p.Every)
}

func (p DispatcherPatch) Apply(d *DispatcherSpec) {
	assign(&d.Skill, p.Skill)
	assign(&d.Sandboxed, p.Sandboxed)
	p.SourcePatch.apply(&d.SourceSpec)
	assign(&d.LinkTemplate, p.LinkTemplate)
	assign(&d.Runner, p.Runner)
	assign(&d.Stage, p.Stage)
	assign(&d.Assigned, p.Assigned)
	assign(&d.Concurrency, p.Concurrency)
	assign(&d.Remote, p.Remote)
	assign(&d.Poll, p.Poll)
	assign(&d.Idle, p.Idle)
	assign(&d.MaxIdle, p.MaxIdle)
	assign(&d.MaxFailures, p.MaxFailures)
	assign(&d.OpenPR, p.OpenPR)
	assign(&d.PRBase, p.PRBase)
	assign(&d.Draft, p.Draft)
}

type StoredSource struct {
	SourceSpec
	Revision         int64  `json:"revision"`
	Target           string `json:"target,omitempty"`
	PublishTarget    string `json:"publish_target,omitempty"`
	Paired           bool   `json:"paired,omitempty"`
	SliceMirrorSince int64  `json:"slice_mirror_since,omitempty"`
}

type StoredDispatcher struct {
	SkillPin SkillPin `json:"skill_pin,omitzero"`
	DispatcherSpec
	Revision       int64                    `json:"revision"`
	ConfigRevision int64                    `json:"config_revision"`
	Pending        *PendingDispatcherUpdate `json:"pending,omitempty"`
}

type PendingDispatcherUpdate struct {
	SkillPin      SkillPin                 `json:"skill_pin,omitzero"`
	Spec          DispatcherSpec           `json:"spec"`
	AffectedRuns  []string                 `json:"affected_runs"`
	Cancellations []DispatcherCancellation `json:"cancellations,omitempty"`
}

const (
	CancelSucceeded = "cancelled"
	CancelFailed    = "failed"
)

type DispatcherCancellation struct {
	RunID  string `json:"run_id"`
	Task   string `json:"task"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type DispatcherChange struct {
	Workstream    string   `json:"workstream"`
	Name          string   `json:"name"`
	Outcome       string   `json:"outcome"`
	AffectedRuns  []string `json:"affected_runs"`
	CancelledRuns []string `json:"cancelled_runs"`
	PendingRuns   []string `json:"pending_runs"`
}

type dispatcherCancelRecorded struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name"`
	DispatcherCancellation
}

type dispatcherUpdatePending struct {
	Change           *DispatcherChange `json:"change,omitempty"`
	Workstream       string            `json:"workstream"`
	Name             string            `json:"name"`
	BoundByReference bool              `json:"bound_by_reference,omitempty"`
	PendingDispatcherUpdate
}

type ownerChange struct {
	Workstream string   `json:"workstream"`
	Actor      string   `json:"actor,omitempty"`
	Owners     []string `json:"owners,omitempty"`
}

type loopRef struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name"`
}

type sourceSet struct {
	Workstream string `json:"workstream"`
	SourceSpec
	Target        string `json:"target,omitempty"`
	PublishTarget string `json:"publish_target,omitempty"`
	Paired        bool   `json:"paired,omitempty"`
}

func intakeTargetFromLegacy(target string) string {
	if strings.HasPrefix(target, "github ") {
		intake, _, _ := strings.Cut(target, " project=")
		return intake
	}
	return target
}

type dispatcherSet struct {
	SkillPin   SkillPin                 `json:"skill_pin,omitzero"`
	Pending    *PendingDispatcherUpdate `json:"pending,omitempty"`
	Change     *DispatcherChange        `json:"change,omitempty"`
	Workstream string                   `json:"workstream"`
	// BoundByReference marks a write made by a skill-ref bind, so a reused request ID can tell it from another dispatcher command.
	BoundByReference bool `json:"bound_by_reference,omitempty"`
	DispatcherSpec
}

func ruleCommandEvent(ev Event) bool {
	return ev.Type == EvRuleAdded || ev.Type == EvRuleRemoved || ev.Type == EvRuleShared || ev.Type == EvRuleUnshared
}

func managementWorkstream(ev Event) string {
	switch ev.Type {
	case EvWorkstreamArchived, EvWorkstreamUnarchived, EvOwnerAdded, EvOwnerRemoved, EvOwnersSeeded, EvMemberAdded, EvMemberRemoved, EvCollaboratorAdded, EvCollaboratorRemoved, EvCollaboratorsSeeded, EvSourceSet, EvSourceRemoved, EvDispatcherSet, EvDispatcherTuned, EvDispatcherUpdatePending, EvDispatcherCancelRecorded, EvDispatcherRemoved,
		EvDispatcherPaused, EvDispatcherResumed, EvPublisherSet, EvPublisherRemoved, EvPublisherPaused, EvPublisherResumed, EvWorkstreamPlanGateSet,
		EvWorkstreamLimitsSet, EvWorkstreamAdoptLabelSet, EvWorkstreamRunAsSet, EvWorkstreamOwnerOnClaimSet, EvWorkstreamPlanAutoStartSet, EvWorkstreamMergeSet, EvWorkstreamReposSet, EvWorkstreamGroupsSet,
		EvWorkstreamReleaseSet, EvWorkstreamReviewSet, EvWorkstreamSettingsInherited, EvItemSourceAdopted:
		var ref loopRef
		// Replay has already validated the payload.
		_ = json.Unmarshal(ev.Data, &ref)
		return ref.Workstream
	default:
		return ""
	}
}

func (s *State) applyManagement(ev Event) error {
	var ref loopRef
	if err := json.Unmarshal(ev.Data, &ref); err != nil {
		return err
	}
	ws := s.Workstreams[ref.Workstream]
	if ws == nil {
		return errUnknown("workstream", ref.Workstream)
	}
	switch ev.Type {
	case EvCollaboratorAdded, EvCollaboratorRemoved, EvCollaboratorsSeeded:
		var change collaboratorChange
		if err := json.Unmarshal(ev.Data, &change); err != nil {
			return err
		}
		switch ev.Type {
		case EvCollaboratorAdded:
			ws.Collaborators = append(slices.Clone(ws.Collaborators), change.Actor)
		case EvCollaboratorRemoved:
			ws.Collaborators = without(ws.Collaborators, change.Actor)
		case EvCollaboratorsSeeded:
			ws.Collaborators = append(slices.Clone(ws.Collaborators), change.Collaborators...)
			ws.CollaboratorsSeeded = true
		}
		slices.Sort(ws.Collaborators)
		ws.Collaborators = slices.Compact(ws.Collaborators)
	case EvMemberAdded, EvMemberRemoved:
		var change memberChange
		if err := json.Unmarshal(ev.Data, &change); err != nil {
			return err
		}
		if ev.Type == EvMemberAdded {
			if !slices.Contains(ws.RuntimeMembers, change.Actor) {
				ws.RuntimeMembers = append(slices.Clone(ws.RuntimeMembers), change.Actor)
			}
		} else {
			ws.RuntimeMembers = without(ws.RuntimeMembers, change.Actor)
		}
	case EvOwnerAdded, EvOwnerRemoved, EvOwnersSeeded:
		var p ownerChange
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		switch ev.Type {
		case EvOwnerAdded:
			ws.Owners = append(slices.Clone(ws.Owners), p.Actor)
		case EvOwnerRemoved:
			ws.Owners = without(ws.Owners, p.Actor)
		case EvOwnersSeeded:
			ws.Owners = append(slices.Clone(ws.Owners), p.Owners...)
			ws.OwnersSeeded = true
		}
		slices.Sort(ws.Owners)
		ws.Owners = slices.Compact(ws.Owners)
	case EvSourceSet:
		var p sourceSet
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		if ws.Sources == nil {
			ws.Sources = map[string]*StoredSource{}
		}
		if p.Paired && p.PublishTarget == "" {
			p.PublishTarget = p.Target
			p.Target = intakeTargetFromLegacy(p.Target)
		}
		var mirrorSince int64
		if p.Params["slice_type"] != "" {
			mirrorSince = ev.Seq
			if prior := ws.Sources[p.Name]; prior != nil && prior.Target == p.Target && prior.PublishTarget == p.PublishTarget && prior.Params["slice_type"] == p.Params["slice_type"] {
				mirrorSince = prior.SliceMirrorSince
			}
		}
		ws.Sources[p.Name] = &StoredSource{SourceSpec: p.SourceSpec, Revision: ev.Seq, Target: p.Target, PublishTarget: p.PublishTarget, Paired: p.Paired, SliceMirrorSince: mirrorSince}
	case EvDispatcherSet, EvDispatcherTuned:
		var p dispatcherSet
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		if ws.Dispatchers == nil {
			ws.Dispatchers = map[string]*StoredDispatcher{}
		}
		if ws.Dispatchers[p.Name] == nil {
			delete(ws.Paused, p.Name)
		}
		revision := ev.Seq
		configRevision := ev.Seq
		if prev := ws.Dispatchers[p.Name]; ev.Type == EvDispatcherSet && prev != nil && prev.SkillPin == p.SkillPin && sameDispatcherScheduling(prev.DispatcherSpec, p.DispatcherSpec) {
			revision, configRevision = prev.Revision, prev.ConfigRevision
		}
		if ev.Type == EvDispatcherTuned {
			if ws.Dispatchers[p.Name] == nil {
				return errUnknown("dispatcher", p.Name)
			}
			revision = ws.Dispatchers[p.Name].Revision
		}
		ws.Dispatchers[p.Name] = &StoredDispatcher{SkillPin: p.SkillPin, DispatcherSpec: p.DispatcherSpec, Revision: revision, ConfigRevision: configRevision, Pending: p.Pending}
	case EvDispatcherUpdatePending:
		var p dispatcherUpdatePending
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		if ws.Dispatchers[p.Name] == nil {
			return errUnknown("dispatcher", p.Name)
		}
		prior := *ws.Dispatchers[p.Name]
		prior.ConfigRevision = ev.Seq
		prior.Pending = &p.PendingDispatcherUpdate
		ws.Dispatchers[p.Name] = &prior
	case EvDispatcherCancelRecorded:
		var p dispatcherCancelRecorded
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			return err
		}
		stored := ws.Dispatchers[p.Name]
		if stored == nil || stored.Pending == nil {
			return errUnknown("pending dispatcher update", p.Name)
		}
		prior := *stored
		pending := *stored.Pending
		pending.Cancellations = slices.DeleteFunc(slices.Clone(pending.Cancellations), func(c DispatcherCancellation) bool { return c.RunID == p.RunID })
		pending.Cancellations = append(pending.Cancellations, p.DispatcherCancellation)
		prior.Pending = &pending
		ws.Dispatchers[p.Name] = &prior
	case EvSourceRemoved:
		delete(ws.Sources, ref.Name)
	case EvDispatcherRemoved:
		delete(ws.Dispatchers, ref.Name)
		delete(ws.Paused, ref.Name)
	case EvDispatcherPaused:
		if ws.Paused == nil {
			ws.Paused = map[string]bool{}
		}
		ws.Paused[ref.Name] = true
	case EvDispatcherResumed:
		delete(ws.Paused, ref.Name)
	case EvPublisherSet, EvPublisherRemoved, EvPublisherPaused, EvPublisherResumed:
		return s.applyPublisher(ev, ws, ref)
	}
	return nil
}

func ValidActor(actor string) bool {
	return strings.TrimSpace(actor) != "" && len(actor) <= 200 && utf8.ValidString(actor) && !strings.ContainsFunc(actor, unicode.IsControl)
}

func (e *Engine) BoardActor(actor string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.boardActorLocked(actor)
}

func (e *Engine) boardActorLocked(actor string) bool {
	if slices.Contains(e.cfg.Operators, actor) {
		return true
	}
	for _, ws := range e.state.Workstreams {
		if !ws.Archived && slices.Contains(ws.Owners, actor) {
			return true
		}
	}
	return false
}

type instanceConfigKey struct{}

func WithInstanceConfig(ctx context.Context) context.Context {
	return context.WithValue(ctx, instanceConfigKey{}, true)
}

func (e *Engine) manage(ctx context.Context, actor, requestID, name string, fn func(*decider, *Workstream) error) (Result, error) {
	return e.manageChecked(ctx, actor, requestID, name, nil, fn)
}

func (e *Engine) manageChecked(ctx context.Context, actor, requestID, name string, check func() error, fn func(*decider, *Workstream) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot manage workstream loops")
	}
	ws := e.state.Workstreams[name]
	if ws == nil {
		return Result{}, errUnknown("workstream", name)
	}
	if !e.canManage(ws, actor) && (check != nil || ctx.Value(instanceConfigKey{}) != true) {
		if start, ok := e.requestStart(requestID); ok && check == nil {
			if _, err := e.proposalReplay(ctx, actor, requestID, start, proposalOp{}); err != nil {
				return Result{}, err
			}
		}
		return Result{}, fail(CodeForbidden, "workstream management requires an owner or operator")
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if err := archivedConflict(ws); err != nil {
		return Result{}, err
	}
	if check != nil {
		if err := check(); err != nil {
			return Result{}, err
		}
	}
	return e.executeScoped(ctx, actor, requestID, name, false, proposalOp{}, nil, func(d *decider) error { return fn(d, ws) })
}

func (e *Engine) SeedOwners(ctx context.Context, actor string, seeds map[string][]string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot seed workstream owners")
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
		if ws.OwnersSeeded {
			continue
		}
		owners := seeds[name]
		for _, owner := range owners {
			if !ValidActor(owner) {
				return Result{}, fail(CodeInvalid, "invalid owner actor")
			}
		}
		d.emit(EvOwnersSeeded, ownerChange{Workstream: name, Owners: owners})
	}
	return e.commit(ctx, d)
}

func (e *Engine) AddOwner(ctx context.Context, actor, requestID, ws, owner string) (Result, error) {
	return e.changeOwner(ctx, actor, requestID, ws, owner, true, false)
}

func (e *Engine) AddOwnerCheckingMember(ctx context.Context, actor, requestID, ws, owner string) (Result, error) {
	return e.changeOwner(ctx, actor, requestID, ws, owner, true, true)
}

func (e *Engine) RemoveOwner(ctx context.Context, actor, requestID, ws, owner string) (Result, error) {
	return e.changeOwner(ctx, actor, requestID, ws, owner, false, false)
}

func (e *Engine) RemoveOwnerKeepingOne(ctx context.Context, actor, requestID, ws, owner string) (Result, error) {
	return e.changeOwner(ctx, actor, requestID, ws, owner, false, true)
}

const LastOwnerRefusal = "cannot remove the last owner; make someone else an owner first"

func (e *Engine) changeOwner(ctx context.Context, actor, requestID, ws, owner string, add, boardRules bool) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if !ValidActor(owner) {
			return fail(CodeInvalid, "invalid owner actor")
		}
		if boardRules && add && !slices.Contains(state.Owners, owner) {
			if err := e.checkCollaboratorChange(owner, EvCollaboratorAdded); err != nil {
				return err
			}
		}
		if boardRules && !add && slices.Equal(state.Owners, []string{owner}) {
			return fail(CodeConflict, LastOwnerRefusal)
		}
		if slices.Contains(state.Owners, owner) != add {
			kind := EvOwnerRemoved
			if add {
				kind = EvOwnerAdded
			}
			d.emit(kind, ownerChange{Workstream: ws, Actor: owner})
		}
		return nil
	})
}

func (d *decider) validateLoop(ws, kind string, spec *SourceSpec) error {
	if !ValidWorkstreamName(spec.Name) || !ValidWorkstreamName(spec.Command) {
		return fail(CodeInvalid, "invalid loop or registered command name")
	}
	if every, err := time.ParseDuration(spec.Every); err != nil || every <= 0 {
		return fail(CodeInvalid, "every must be a positive duration")
	}
	if spec.Params == nil {
		spec.Params = map[string]string{}
	}
	if d.cfg.Loops == nil {
		return fail(CodeInvalid, "command %s is not registered", spec.Command)
	}
	if err := d.cfg.Loops.ValidateLoop(ws, spec.Name, kind, spec.Command, spec.Params); err != nil {
		return fail(CodeInvalid, "%s", err)
	}
	return nil
}

func (e *Engine) AddSource(ctx context.Context, actor, requestID, ws string, spec SourceSpec) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if storedLoopExists(state, spec.Name) {
			return fail(CodeConflict, "a stored loop with this name already exists")
		}
		if spec.Every == "" {
			spec.Every = "5m"
		}
		return d.saveSource(ws, spec, nil)
	})
}

func (e *Engine) SetSource(ctx context.Context, actor, requestID, ws, name string, patch SourcePatch) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		old := state.Sources[name]
		if old == nil {
			return errUnknown("source", name)
		}
		spec := old.SourceSpec
		patch.apply(&spec)
		return d.saveSource(ws, spec, old)
	})
}

func (d *decider) saveSource(ws string, spec SourceSpec, old *StoredSource) error {
	if repo, ok := spec.Params["repo"]; ok {
		spec.Params = maps.Clone(spec.Params)
		spec.Params["repo"] = d.s.CanonicalRepo(repo)
	}
	if err := d.validateLoop(ws, "intake", &spec); err != nil {
		return err
	}
	setting := sourceSet{Workstream: ws, SourceSpec: spec}
	if policy, ok := d.cfg.Loops.(SourceTargeter); ok {
		var err error
		setting.Target, setting.PublishTarget, err = policy.SourceTarget(ws, spec.Name, spec.Command, spec.Params)
		if err != nil {
			return fail(CodeInvalid, "%s", err)
		}
		setting.Target = rewriteGitHubTarget(setting.Target, strings.ToLower)
		setting.PublishTarget = rewriteGitHubTarget(setting.PublishTarget, strings.ToLower)
		setting.Paired = setting.PublishTarget != ""
		if setting.Paired && setting.Target == "" {
			return fail(CodeInvalid, "paired source needs a target")
		}
	}
	if old == nil || !sameSource(old.SourceSpec, spec) || old.Target != setting.Target || old.PublishTarget != setting.PublishTarget || old.Paired != setting.Paired {
		d.emit(EvSourceSet, setting)
		for _, id := range slices.Sorted(maps.Keys(d.s.Items)) {
			it := d.s.Items[id]
			if it.Workstream == ws && it.Source == spec.Name && it.SourceTarget != setting.Target && it.Status == ItemReady {
				d.emit(EvItemShelved, itemShelved{ItemID: id, Reason: "missing"})
			}
		}
	}
	return nil
}

func (s *State) sourceTarget(ws, name string) string {
	if workstream := s.Workstreams[ws]; name != "" && workstream != nil {
		if source := workstream.Sources[name]; source != nil {
			return source.Target
		}
	}
	return ""
}

func sameSource(a, b SourceSpec) bool {
	return a.Name == b.Name && a.Command == b.Command && a.Every == b.Every && maps.Equal(a.Params, b.Params)
}

func (e *Engine) AddDispatcher(ctx context.Context, actor, requestID, ws string, spec DispatcherSpec) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if storedLoopExists(state, spec.Name) {
			return fail(CodeConflict, "a stored loop with this name already exists")
		}
		return d.saveDispatcher(ws, spec, nil)
	})
}

func (e *Engine) SetDispatcher(ctx context.Context, actor, requestID, ws, name string, patch DispatcherPatch) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		old := state.Dispatchers[name]
		if old == nil {
			return errUnknown("dispatcher", name)
		}
		spec := old.DispatcherSpec
		if old.Pending != nil {
			spec = old.Pending.Spec
		}
		patch.Apply(&spec)
		return d.saveDispatcher(ws, spec, old)
	})
}

type SkillSourcePolicy interface {
	SkillSourceAllowed(repo, path string) bool
}

func (d *decider) resolveSkill(name string, sandboxed bool, current SkillPin) (SkillPin, error) {
	pin, ok := d.s.Skills[name]
	byReference := ok && d.s.SkillsByReference[name]
	if d.boundSkill != nil && d.boundSkill.Name == name {
		pin, byReference = *d.boundSkill, true
	} else if byReference {
		// A by-name bind would hand this dispatcher a commit another owner chose; it may only keep its own pin.
		if current.Name != name {
			return SkillPin{}, fail(CodeConflict, "skill %q was registered by reference, not by an operator; bind it by reference to %s//%s@REF so this dispatcher resolves and reviews its own commit", name, pin.Repo, pin.Path)
		}
		pin = current
	}
	if byReference {
		if pin.Scripts == "sandboxed" && !sandboxed {
			return SkillPin{}, fail(CodeInvalid, "sandboxed skill requires sandboxed: true")
		}
		if policy, ok := d.cfg.Skills.(SkillSourcePolicy); ok && !policy.SkillSourceAllowed(pin.Repo, pin.Path) {
			return SkillPin{}, fail(CodeInvalid, "skill source %q is not allowlisted in skill_sources", pin.Repo)
		}
		return pin, nil
	}
	if d.cfg.Skills == nil {
		return SkillPin{}, fail(CodeInvalid, "unknown skill")
	}
	pin, err := d.cfg.Skills.ResolveSkill(name, sandboxed)
	if err != nil {
		return SkillPin{}, fail(CodeInvalid, "%s", err)
	}
	return pin, nil
}

func (d *decider) saveDispatcher(ws string, spec DispatcherSpec, old *StoredDispatcher) error {
	if spec.LinkTemplate != "" && (len(spec.LinkTemplate) > 2048 || !safeLinkValue(d.cfg, spec.LinkTemplate)) {
		return fail(CodeInvalid, "invalid link template")
	}
	if err := spec.DispatcherSettings.Validate(spec.Every, spec.Command != ""); err != nil {
		return fail(CodeInvalid, "%s", err)
	}
	if err := d.validateLoop(ws, "dispatch", &spec.SourceSpec); err != nil {
		return err
	}
	pin, current := SkillPin{}, SkillPin{}
	if old != nil {
		current = old.SkillPin
		if old.Pending != nil {
			current = old.Pending.SkillPin
		}
	}
	if spec.Skill != "" {
		var err error
		if pin, err = d.resolveSkill(spec.Skill, spec.Sandboxed, current); err != nil {
			return err
		}
	}
	change := &DispatcherChange{Workstream: ws, Name: spec.Name, Outcome: "applied", AffectedRuns: []string{}, CancelledRuns: []string{}, PendingRuns: []string{}}
	d.dispatcherChange = change
	byRef := d.boundSkill != nil
	if old == nil {
		d.emit(EvDispatcherSet, dispatcherSet{SkillPin: pin, Workstream: ws, BoundByReference: byRef, DispatcherSpec: spec, Change: change})
		return nil
	}
	openRuns := []string{}
	for _, run := range sortedRuns(d.s) {
		ref := run.Dispatcher
		if !run.Closed && ref != nil && ref.Origin == "stored" && ref.Workstream == ws && ref.Name == spec.Name {
			openRuns = append(openRuns, run.ID)
		}
	}
	desired := old.DispatcherSpec
	desiredPin := old.SkillPin
	if old.Pending != nil {
		desired = old.Pending.Spec
		desiredPin = old.Pending.SkillPin
	}
	if desiredPin == pin && sameDispatcher(desired, spec) {
		change.Outcome = "unchanged"
		if old.Pending != nil {
			change.Outcome = "pending"
			change.AffectedRuns = slices.Clone(old.Pending.AffectedRuns)
			for _, id := range change.AffectedRuns {
				if run := d.s.Runs[id]; run != nil && !run.Closed {
					change.PendingRuns = append(change.PendingRuns, id)
				}
			}
		}
		return nil
	}
	if desiredPin == pin && sameDispatcherScheduling(desired, spec) {
		active := old.DispatcherSpec
		active.LinkTemplate = spec.LinkTemplate
		var pending *PendingDispatcherUpdate
		if old.Pending != nil {
			pending = &PendingDispatcherUpdate{SkillPin: pin, Spec: spec, AffectedRuns: slices.Clone(old.Pending.AffectedRuns), Cancellations: slices.Clone(old.Pending.Cancellations)}
			change.Outcome = "pending"
			change.AffectedRuns = slices.Clone(pending.AffectedRuns)
			for _, id := range pending.AffectedRuns {
				if run := d.s.Runs[id]; run != nil && !run.Closed {
					change.PendingRuns = append(change.PendingRuns, id)
				}
			}
		} else {
			change.Outcome = "applied_in_place"
		}
		d.emit(EvDispatcherSet, dispatcherSet{SkillPin: old.SkillPin, Workstream: ws, BoundByReference: byRef, DispatcherSpec: active, Pending: pending, Change: change})
	} else if old.SkillPin == pin && sameDispatcherExecution(old.DispatcherSpec, spec) {
		change.Outcome = "applied_in_place"
		change.AffectedRuns = openRuns
		if old.Pending != nil {
			change.AffectedRuns = slices.Clone(old.Pending.AffectedRuns)
		}
		d.emit(EvDispatcherTuned, dispatcherSet{SkillPin: pin, Workstream: ws, BoundByReference: byRef, DispatcherSpec: spec, Change: change})
	} else if old.Remote && len(openRuns) != 0 {
		change.AffectedRuns = openRuns
		change.Outcome = "pending"
		if old.Pending != nil {
			change.AffectedRuns = append(change.AffectedRuns, old.Pending.AffectedRuns...)
		}
		slices.Sort(change.AffectedRuns)
		change.AffectedRuns = slices.Compact(change.AffectedRuns)
		for _, id := range change.AffectedRuns {
			if run := d.s.Runs[id]; run != nil && !run.Closed {
				change.PendingRuns = append(change.PendingRuns, id)
			}
		}
		var cancellations []DispatcherCancellation
		if old.Pending != nil {
			cancellations = slices.Clone(old.Pending.Cancellations)
		}
		d.emit(EvDispatcherUpdatePending, dispatcherUpdatePending{Change: change, Workstream: ws, Name: spec.Name, BoundByReference: byRef, PendingDispatcherUpdate: PendingDispatcherUpdate{SkillPin: pin, Spec: spec, AffectedRuns: slices.Clone(change.AffectedRuns), Cancellations: cancellations}})
	} else {
		change.AffectedRuns = openRuns
		d.emit(EvDispatcherSet, dispatcherSet{SkillPin: pin, Workstream: ws, BoundByReference: byRef, DispatcherSpec: spec, Change: change})
		d.releaseDispatcherRuns(ws, spec.Name, old.Revision, "dispatcher definition changed")
	}
	return nil
}

func sameDispatcher(a, b DispatcherSpec) bool {
	return a.DispatcherSettings == b.DispatcherSettings && sameSource(a.SourceSpec, b.SourceSpec)
}

func sameDispatcherExecution(a, b DispatcherSpec) bool {
	a.LinkTemplate = b.LinkTemplate
	a.Concurrency, a.Idle, a.MaxIdle, a.MaxFailures, a.Poll, a.Every = b.Concurrency, b.Idle, b.MaxIdle, b.MaxFailures, b.Poll, b.Every
	if a.Assigned && !b.Assigned {
		a.Assigned = false
	}
	return sameDispatcher(a, b)
}

func sameDispatcherScheduling(a, b DispatcherSpec) bool {
	a.LinkTemplate, b.LinkTemplate = "", ""
	return sameSource(a.SourceSpec, b.SourceSpec) && a.DispatcherSettings == b.DispatcherSettings
}

func (e *Engine) RemoveSource(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.removeLoop(ctx, actor, requestID, ws, name, false)
}

func (e *Engine) RemoveDispatcher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.removeLoop(ctx, actor, requestID, ws, name, true)
}

func dispatcherExists(policy LoopPolicy, ws *Workstream, name string) bool {
	files, _ := policy.(FileDispatchers)
	return ws.Dispatchers[name] != nil || (files != nil && files.FileDispatcher(ws.Name, name))
}

func (e *Engine) PauseDispatcher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.setDispatcherPaused(ctx, actor, requestID, ws, name, true)
}

func (e *Engine) ResumeDispatcher(ctx context.Context, actor, requestID, ws, name string) (Result, error) {
	return e.setDispatcherPaused(ctx, actor, requestID, ws, name, false)
}

func (e *Engine) setDispatcherPaused(ctx context.Context, actor, requestID, ws, name string, paused bool) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		if !dispatcherExists(d.cfg.Loops, state, name) && (paused || !state.Paused[name]) {
			return errUnknown("dispatcher", name)
		}
		if state.Paused[name] != paused {
			kind := EvDispatcherResumed
			if paused {
				kind = EvDispatcherPaused
			}
			d.emit(kind, loopRef{Workstream: ws, Name: name})
		}
		return nil
	})
}

type DispatcherStatus struct {
	PendingUpdate *PendingDispatcherUpdate `json:"pending_update,omitempty"`
	Workstream    string                   `json:"workstream"`
	Name          string                   `json:"name"`
	Paused        bool                     `json:"paused"`
	OpenRuns      int                      `json:"open_runs"`
	Drained       bool                     `json:"drained"`
}

func (e *Engine) DispatcherStatus(ws, name string) (DispatcherStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.state.Workstreams[ws]
	if state == nil {
		return DispatcherStatus{}, errUnknown("workstream", ws)
	}
	status := DispatcherStatus{Workstream: ws, Name: name, Paused: state.Paused[name]}
	if !status.Paused && !dispatcherExists(e.cfg.Loops, state, name) {
		return DispatcherStatus{}, errUnknown("dispatcher", name)
	}
	if stored := state.Dispatchers[name]; stored != nil && stored.Pending != nil {
		copy := *stored.Pending
		copy.Spec.Params = maps.Clone(copy.Spec.Params)
		copy.AffectedRuns = slices.Clone(copy.AffectedRuns)
		copy.Cancellations = slices.Clone(copy.Cancellations)
		status.PendingUpdate = &copy
	}
	now := e.clock()
	for _, run := range e.state.Runs {
		ref := run.Dispatcher
		if ref != nil && ref.Workstream == ws && ref.Name == name && !run.Closed && now.Before(run.LeaseUntil) {
			status.OpenRuns++
		}
	}
	status.Drained = status.Paused && status.OpenRuns == 0
	return status, nil
}

func (e *Engine) removeLoop(ctx context.Context, actor, requestID, ws, name string, dispatch bool) (Result, error) {
	return e.manage(ctx, actor, requestID, ws, func(d *decider, state *Workstream) error {
		kind := EvSourceRemoved
		if dispatch {
			kind = EvDispatcherRemoved
			if state.Dispatchers[name] == nil {
				return errUnknown("dispatcher", name)
			}
		} else if state.Sources[name] == nil {
			return errUnknown("source", name)
		}
		d.emit(kind, loopRef{Workstream: ws, Name: name})
		if dispatch {
			d.releaseDispatcherRuns(ws, name, state.Dispatchers[name].Revision, "dispatcher definition removed")
		}
		return nil
	})
}

type loopRevisionKey struct{}

type loopRevision struct {
	workstream, name string
	seq              int64
}

// WithLoopRevision fences in-process intake and claims against a replaced or removed definition.
func WithLoopRevision(ctx context.Context, workstream, name string, seq int64) context.Context {
	return context.WithValue(ctx, loopRevisionKey{}, loopRevision{workstream, name, seq})
}

func (e *Engine) checkDispatcherRevision(ctx context.Context, workstream string) error {
	if rev, ok := ctx.Value(loopRevisionKey{}).(loopRevision); ok {
		ws := e.state.Workstreams[workstream]
		if ws == nil || rev.workstream != workstream || ws.Dispatchers[rev.name] == nil || ws.Dispatchers[rev.name].Revision != rev.seq {
			return fail(CodeConflict, "dispatcher definition is no longer current")
		}
	}
	return nil
}
