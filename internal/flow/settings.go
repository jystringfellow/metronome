package flow

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/validation"
)

type WorkstreamDefaults struct {
	Review   PartialReviewSettings
	Merge    PartialMergeSettings
	Release  PartialReleaseSettings
	PlanGate *PlanGate
	Limits   PartialLimits
}

func (d WorkstreamDefaults) Canonical() (WorkstreamDefaults, error) {
	issues := &validation.Issues{}
	result := d.CanonicalWith(issues)
	return result, issues.First()
}

func (d WorkstreamDefaults) CanonicalWith(issues *validation.Issues) WorkstreamDefaults {
	before := issues.Count()
	review := d.Review.MergeWith(DefaultReviewSettings(), issues, "review")
	if issues.Stopped() {
		return WorkstreamDefaults{}
	}
	merge := d.Merge.MergeWith(DefaultMergeSettings(), issues, "merge")
	if issues.Stopped() {
		return WorkstreamDefaults{}
	}
	var limits StageLimits
	if issues.All {
		d.Limits.Check(issues)
		limits = resolveSettings(limitFields, limits, d.Limits)
	} else {
		var err error
		limits, err = d.Limits.merge(limits)
		if issues.Add("limits", err) {
			return WorkstreamDefaults{}
		}
	}
	if path, err := d.Release.Check(); issues.Add(path, err) {
		return WorkstreamDefaults{}
	}
	var gate *PlanGate
	if d.PlanGate != nil {
		d.PlanGate.Check(issues.Scope("plan_gate", ""))
		if issues.Stopped() {
			return WorkstreamDefaults{}
		}
		copy := *d.PlanGate
		gate = &copy
	}
	if issues.Count() != before {
		return WorkstreamDefaults{}
	}
	return WorkstreamDefaults{
		Review:   selectSettings(reviewFields, d.Review, review),
		Merge:    selectSettings(mergeFields, d.Merge, merge),
		Release:  selectSettings(releaseFields, d.Release, resolveSettings(releaseFields, defaultReleaseSettings, d.Release)),
		PlanGate: gate,
		Limits:   selectSettings(limitFields, d.Limits, limits),
	}
}

func (limits PartialLimits) Check(issues *validation.Issues) {
	for _, field := range []struct {
		name  string
		value *int
	}{
		{"ready", limits.Ready}, {"plan", limits.Plan}, {"execute", limits.Execute}, {"review", limits.Review}, {"release", limits.Release},
	} {
		if field.value != nil && *field.value < 0 && issues.Add("limits."+field.name, fmt.Errorf("limits.%s must be nonnegative", field.name)) {
			return
		}
	}
}

type settingDefaults struct {
	WorkstreamDefaults
	builtInLimits StageLimits
}

func (d *settingDefaults) inheritedLimits() StageLimits {
	return resolveSettings(limitFields, d.builtInLimits, d.Limits)
}

func (ws Workstream) settingDefaults() *settingDefaults {
	if ws.defaults != nil {
		return ws.defaults
	}
	return &settingDefaults{builtInLimits: DefaultConfig().Limits.Stages()}
}

type storedSettings struct {
	review   *ReviewSettings
	merge    *MergeSettings
	release  *ReleaseSettings
	planGate *PlanGate
	limits   *StageLimits
}

type settingField[Partial, Value any] struct {
	name    string
	present func(*Partial) bool
	save    func(*Partial, *Value)
	clear   func(*Partial)
	overlay func(*Value, *Partial)
	equal   func(*Value, *Value) bool
}

func setting[Partial, Value, Field any](name string, own func(*Partial) **Field, value func(*Value) *Field, equal func(Field, Field) bool) settingField[Partial, Value] {
	return settingField[Partial, Value]{
		name:    name,
		present: func(partial *Partial) bool { return *own(partial) != nil },
		save:    func(partial *Partial, snapshot *Value) { *own(partial) = value(snapshot) },
		clear:   func(partial *Partial) { *own(partial) = nil },
		overlay: func(snapshot *Value, partial *Partial) {
			if field := *own(partial); field != nil {
				*value(snapshot) = *field
			}
		},
		equal: func(before, after *Value) bool { return equal(*value(before), *value(after)) },
	}
}

func scalarSetting[Partial, Value any, Field comparable](name string, own func(*Partial) **Field, value func(*Value) *Field) settingField[Partial, Value] {
	return setting(name, own, value, func(before, after Field) bool { return before == after })
}

func reviewTrustField() settingField[PartialReviewSettings, ReviewSettings] {
	trust := scalarSetting("review.trust", func(p *PartialReviewSettings) **string { return &p.Trust }, func(s *ReviewSettings) *string { return &s.Trust })
	logins := setting("", func(p *PartialReviewSettings) **[]string { return &p.Logins }, func(s *ReviewSettings) *[]string { return &s.Logins }, slices.Equal[[]string])
	return settingField[PartialReviewSettings, ReviewSettings]{
		name:    trust.name,
		present: func(p *PartialReviewSettings) bool { return trust.present(p) || logins.present(p) },
		save: func(p *PartialReviewSettings, s *ReviewSettings) {
			trust.save(p, s)
			if s.Logins != nil {
				logins.save(p, s)
			}
		},
		clear: func(p *PartialReviewSettings) {
			trust.clear(p)
			logins.clear(p)
		},
		overlay: func(s *ReviewSettings, p *PartialReviewSettings) {
			if trust.present(p) || logins.present(p) {
				s.Logins = nil
				trust.overlay(s, p)
				logins.overlay(s, p)
			}
		},
		equal: func(before, after *ReviewSettings) bool {
			return trust.equal(before, after) && logins.equal(before, after)
		},
	}
}

var reviewFields = []settingField[PartialReviewSettings, ReviewSettings]{
	scalarSetting("review.ready_requires", func(p *PartialReviewSettings) **string { return &p.ReadyRequires }, func(s *ReviewSettings) *string { return &s.ReadyRequires }),
	scalarSetting("review.promote_drafts", func(p *PartialReviewSettings) **string { return &p.PromoteDrafts }, func(s *ReviewSettings) *string { return &s.PromoteDrafts }),
	scalarSetting("review.changes_requested", func(p *PartialReviewSettings) **bool { return &p.ChangesRequested }, func(s *ReviewSettings) *bool { return &s.ChangesRequested }),
	scalarSetting("review.approval_covers_bot_summaries", func(p *PartialReviewSettings) **bool { return &p.ApprovalCoversBotSummaries }, func(s *ReviewSettings) *bool { return &s.ApprovalCoversBotSummaries }),
	scalarSetting("review.fix_command", func(p *PartialReviewSettings) **string { return &p.Command }, func(s *ReviewSettings) *string { return &s.Command }),
	scalarSetting("review.quiet_period", func(p *PartialReviewSettings) **int { return &p.QuietSeconds }, func(s *ReviewSettings) *int { return &s.QuietSeconds }),
	scalarSetting("review.hold_ask_after", func(p *PartialReviewSettings) **int { return &p.HoldAskAfterSeconds }, func(s *ReviewSettings) *int { return &s.HoldAskAfterSeconds }),
	reviewTrustField(),
	setting("review.trusted_bots", func(p *PartialReviewSettings) **[]string { return &p.TrustedBots }, func(s *ReviewSettings) *[]string { return &s.TrustedBots }, slices.Equal[[]string]),
	setting("review.required_ai_reviewers", func(p *PartialReviewSettings) **[]string { return &p.RequiredAIReviewers }, func(s *ReviewSettings) *[]string { return &s.RequiredAIReviewers }, slices.Equal[[]string]),
	setting("review.ai_reviewer_aliases", func(p *PartialReviewSettings) **map[string][]string { return &p.AIReviewerAliases }, func(s *ReviewSettings) *map[string][]string { return &s.AIReviewerAliases }, AIReviewerAliasesEqual),
	setting("review.fallback_approvers", func(p *PartialReviewSettings) **[]string { return &p.FallbackApprovers }, func(s *ReviewSettings) *[]string { return &s.FallbackApprovers }, slices.Equal[[]string]),
	setting("review.approval_checks", func(p *PartialReviewSettings) **[]string { return &p.ApprovalChecks }, func(s *ReviewSettings) *[]string { return &s.ApprovalChecks }, slices.Equal[[]string]),
	scalarSetting("review.reply_footer", func(p *PartialReviewSettings) **ReplyFooter { return &p.ReplyFooter }, func(s *ReviewSettings) *ReplyFooter { return (*ReplyFooter)(&s.ReplyFooter) }),
	scalarSetting("review.pr_footer", func(p *PartialReviewSettings) **ReplyFooter { return &p.PRFooter }, func(s *ReviewSettings) *ReplyFooter { return (*ReplyFooter)(&s.PRFooter) }),
}

var mergeFields = []settingField[PartialMergeSettings, MergeSettings]{
	setting("merge.auto_tiers", func(p *PartialMergeSettings) **[]int { return &p.AutoTiers }, func(s *MergeSettings) *[]int { return &s.AutoTiers }, slices.Equal[[]int]),
	setting("merge.approvers", func(p *PartialMergeSettings) **[]string { return &p.Approvers }, func(s *MergeSettings) *[]string { return &s.Approvers }, slices.Equal[[]string]),
	scalarSetting("merge.auto_merge_delay", func(p *PartialMergeSettings) **string { return &p.AutoMergeDelay }, func(s *MergeSettings) *string { return &s.AutoMergeDelay }),
	scalarSetting("merge.on_conflict", func(p *PartialMergeSettings) **string { return &p.OnConflict }, func(s *MergeSettings) *string { return &s.OnConflict }),
	scalarSetting("merge.on_behind", func(p *PartialMergeSettings) **string { return &p.OnBehind }, func(s *MergeSettings) *string { return &s.OnBehind }),
	scalarSetting("merge.on_red_after_approval", func(p *PartialMergeSettings) **string { return &p.OnRedAfterApproval }, func(s *MergeSettings) *string { return &s.OnRedAfterApproval }),
	scalarSetting("merge.update_behind", func(p *PartialMergeSettings) **string { return &p.UpdateBehind }, func(s *MergeSettings) *string { return &s.UpdateBehind }),
	scalarSetting("merge.land_older_first", func(p *PartialMergeSettings) **bool { return &p.LandOlderFirst }, func(s *MergeSettings) *bool { return &s.LandOlderFirst }),
	scalarSetting("merge.hold_timeout", func(p *PartialMergeSettings) **string { return &p.HoldTimeout }, func(s *MergeSettings) *string { return &s.HoldTimeout }),
	scalarSetting("merge.land_before_dependents", func(p *PartialMergeSettings) **bool { return &p.LandBeforeDependents }, func(s *MergeSettings) *bool { return &s.LandBeforeDependents }),
	scalarSetting("merge.classic_protection", func(p *PartialMergeSettings) **string { return &p.ClassicProtection }, func(s *MergeSettings) *string { return &s.ClassicProtection }),
}

var releaseFields = []settingField[PartialReleaseSettings, ReleaseSettings]{
	scalarSetting("release.claim_tiers", func(p *PartialReleaseSettings) **string { return &p.ClaimTiers }, func(s *ReleaseSettings) *string { return &s.ClaimTiers }),
	scalarSetting("release.slice_gate", func(p *PartialReleaseSettings) **bool { return &p.SliceGate }, func(s *ReleaseSettings) *bool { return &s.SliceGate }),
}

var planGateFields = []settingField[*PlanGate, PlanGate]{
	scalarSetting("plan_gate.approval", func(p **PlanGate) **PlanGate { return p }, func(s *PlanGate) *PlanGate { return s }),
}

var limitFields = []settingField[PartialLimits, StageLimits]{
	scalarSetting("limits.ready", func(p *PartialLimits) **int { return &p.Ready }, func(s *StageLimits) *int { return &s.Ready }),
	scalarSetting("limits.plan", func(p *PartialLimits) **int { return &p.Plan }, func(s *StageLimits) *int { return &s.Plan }),
	scalarSetting("limits.execute", func(p *PartialLimits) **int { return &p.Execute }, func(s *StageLimits) *int { return &s.Execute }),
	scalarSetting("limits.review", func(p *PartialLimits) **int { return &p.Review }, func(s *StageLimits) *int { return &s.Review }),
	scalarSetting("limits.release", func(p *PartialLimits) **int { return &p.Release }, func(s *StageLimits) *int { return &s.Release }),
}

func resolveSettings[P, V any](fields []settingField[P, V], base V, layers ...P) V {
	for _, layer := range layers {
		for _, field := range fields {
			field.overlay(&base, &layer)
		}
	}
	return base
}

func selectSettings[P, V any](fields []settingField[P, V], selection P, snapshot V) P {
	var result P
	for _, field := range fields {
		if field.present(&selection) {
			field.save(&result, &snapshot)
		}
	}
	return result
}

func settingsUpdate[P, V any](fields []settingField[P, V], own, submitted P, before, after V) (*[]string, bool) {
	names := []string{}
	changed := false
	for _, field := range fields {
		owned, set := field.present(&own), field.present(&submitted)
		if owned || set {
			names = append(names, field.name)
		}
		changed = changed || (set && (!owned || !field.equal(&before, &after)))
	}
	slices.Sort(names)
	return &names, changed
}

func replaySettings[P, V any](fields []settingField[P, V], own *P, stored **V, builtIn, snapshot V, names *[]string) error {
	var next P
	if names != nil {
		for _, name := range *names {
			index := slices.IndexFunc(fields, func(field settingField[P, V]) bool { return field.name == name })
			if index < 0 {
				return fail(CodeInvalid, "invalid owned setting %q for event", name)
			}
			fields[index].save(&next, &snapshot)
		}
	} else {
		previous := *stored
		if previous == nil {
			previous = &builtIn
		}
		for _, field := range fields {
			if field.present(own) || !field.equal(previous, &snapshot) {
				field.save(&next, &snapshot)
			}
		}
	}
	*own, *stored = next, &snapshot
	return nil
}

const (
	SettingSourceWorkstream       = "workstream"
	SettingSourceDefaults         = "defaults"
	SettingSourceBuiltIn          = "built_in"
	EvWorkstreamSettingsInherited = "workstream_settings_inherited"
)

func visitSettingGroup[P, V any](fields []settingField[P, V], own *P, defaults P, visit func(string, string, func())) {
	for _, field := range fields {
		source := SettingSourceBuiltIn
		if field.present(own) {
			source = SettingSourceWorkstream
		} else if field.present(&defaults) {
			source = SettingSourceDefaults
		}
		visit(field.name, source, func() { field.clear(own) })
	}
}

func (ws *Workstream) visitSettings(visit func(string, string, func())) {
	defaults := ws.settingDefaults()
	visitSettingGroup(reviewFields, &ws.OwnReview, defaults.Review, visit)
	visitSettingGroup(mergeFields, &ws.OwnMerge, defaults.Merge, visit)
	visitSettingGroup(releaseFields, &ws.OwnRelease, defaults.Release, visit)
	visitSettingGroup(planGateFields, &ws.OwnPlanGate, defaults.PlanGate, visit)
	visitSettingGroup(limitFields, &ws.OwnLimits, defaults.Limits, visit)
}

var WorkstreamSettingFields = func() []string {
	var fields []string
	new(Workstream).visitSettings(func(name, _ string, _ func()) { fields = append(fields, name) })
	slices.Sort(fields)
	return fields
}()

var validSettingField = func() map[string]bool {
	fields := make(map[string]bool, len(WorkstreamSettingFields))
	for _, name := range WorkstreamSettingFields {
		fields[name] = true
	}
	return fields
}()

func (ws *Workstream) SourcesForSettings() map[string]string {
	sources := make(map[string]string, len(validSettingField))
	ws.visitSettings(func(name, source string, _ func()) { sources[name] = source })
	return sources
}

type settingsInherited struct {
	Workstream string   `json:"workstream"`
	Fields     []string `json:"fields"`
}

func (e *Engine) InheritWorkstreamSettings(ctx context.Context, actor, requestID, workstream string, fields []string) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		if err := validateInheritedFields(fields); err != nil {
			return err
		}
		sources := ws.SourcesForSettings()
		cleared := []string{}
		for _, field := range fields {
			if sources[field] == SettingSourceWorkstream {
				cleared = append(cleared, field)
				delete(sources, field)
			}
		}
		if len(cleared) == 0 {
			return nil
		}
		slices.Sort(cleared)
		after := *ws
		if err := after.inheritSettings(cleared); err != nil {
			return err
		}
		d.emit(EvWorkstreamSettingsInherited, settingsInherited{Workstream: workstream, Fields: cleared})
		d.cancelIneligibleAutoHolds(workstream, after.MergeSettings())
		for _, field := range cleared {
			if strings.HasPrefix(field, "review.") {
				d.cancelWorkstreamAutoHolds(workstream, "review settings changed")
				break
			}
		}
		if ws.MergeSettings().LandOlderFirst && !after.MergeSettings().LandOlderFirst {
			d.liftWorkstreamMergeHolds(workstream)
		}
		if after.ReviewSettings().HoldAskAfterSeconds == 0 {
			d.closeWorkstreamReplyAsks(workstream)
		}
		if reviewAskSettingsChanged(ws.ReviewSettings(), after.ReviewSettings()) {
			d.closeWorkstreamReviewAsks(workstream, "review settings changed")
		}
		if slices.Contains(cleared, "limits.release") {
			limit := after.Limits().Release
			if limit > ws.Limits().Release {
				d.fillReleaseSlots(workstream, limit-d.s.StageUsage(workstream).Release)
			}
		}
		return nil
	})
}

func validateInheritedFields(fields []string) error {
	if len(fields) == 0 {
		return fail(CodeInvalid, "give at least one field to inherit")
	}
	for _, field := range fields {
		if !validSettingField[field] {
			return fail(CodeInvalid, "unknown workstream setting %q", field)
		}
	}
	return nil
}

func (ws *Workstream) inheritSettings(fields []string) error {
	if err := validateInheritedFields(fields); err != nil {
		return err
	}
	ws.visitSettings(func(name, _ string, clear func()) {
		if slices.Contains(fields, name) {
			clear()
		}
	})
	return nil
}

func (d WorkstreamDefaults) checked() (WorkstreamDefaults, error) {
	canonical, err := d.Canonical()
	if err != nil {
		return WorkstreamDefaults{}, err
	}
	if !reflect.DeepEqual(d, canonical) {
		return WorkstreamDefaults{}, fail(CodeInvalid, "workstream defaults must be canonical")
	}
	return canonical, nil
}
