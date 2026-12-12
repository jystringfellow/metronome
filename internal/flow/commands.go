package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/identity"
)

type BacklogItem struct {
	Criteria         []string    `json:"criteria,omitempty"`
	CriteriaWithheld bool        `json:"criteria_withheld,omitempty"`
	After            []string    `json:"after,omitempty"`
	PRs              []string    `json:"prs,omitempty"`
	PRsComplete      bool        `json:"prs_complete,omitempty"`
	Ref              string      `json:"ref"`
	Title            string      `json:"title"`
	Intent           string      `json:"intent"`
	Details          string      `json:"details,omitempty"`
	Labels           []string    `json:"labels,omitempty"`
	Owner            string      `json:"owner"`
	OwnerDefaulted   bool        `json:"owner_defaulted,omitempty"`
	Value            float64     `json:"value"`
	PredictedTier    *int        `json:"predicted_tier,omitempty"`
	Slices           []SliceSpec `json:"slices,omitempty"`
	ClaimedBy        string      `json:"claimed_by,omitempty"`
	Started          string      `json:"started,omitempty"`
	Takeover         *Takeover   `json:"takeover,omitempty"`
}

type Takeover struct {
	Assignee string `json:"assignee"`
	State    string `json:"state"`
}

type workstreamLimits struct {
	Own        *[]string   `json:"own,omitempty"`
	Workstream string      `json:"workstream"`
	Limits     StageLimits `json:"limits"`
}

var workstreamName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func ValidWorkstreamName(name string) bool { return workstreamName.MatchString(name) }

func (e *Engine) CreateWorkstream(ctx context.Context, actor, requestID, name string, limits PartialLimits) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot create a workstream")
	}
	if e.cfg.WorkstreamCreation == "operators" && !e.cfg.isOperator(actor) && ctx.Value(instanceConfigKey{}) != true {
		return Result{}, fail(CodeForbidden, "workstream creation requires an operator")
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if !ValidActor(actor) {
		return Result{}, fail(CodeInvalid, "invalid owner actor")
	}
	if err := archivedConflict(e.state.Workstreams[name]); err != nil {
		return Result{}, err
	}
	scope := name
	if !e.canManage(e.state.Workstreams[name], actor) {
		scope = ""
	}
	return e.executeScoped(ctx, actor, requestID, scope, true, proposalOp{}, nil, func(d *decider) error {
		if !ValidWorkstreamName(name) {
			return fail(CodeInvalid, "invalid workstream name %q", name)
		}
		if d.s.Workstreams[name] != nil {
			return fail(CodeConflict, "workstream %s already exists", name)
		}
		base := d.s.defaults.inheritedLimits()
		resolved, err := limits.merge(base)
		if err != nil {
			return err
		}
		own, _ := settingsUpdate(limitFields, PartialLimits{}, limits, base, resolved)
		d.emit(EvWorkstreamCreated, workstreamLimits{Workstream: name, Limits: resolved, Own: own})
		d.emit(EvOwnerAdded, ownerChange{Workstream: name, Actor: actor})
		return nil
	})
}

func (e *Engine) SetWorkstreamLimits(ctx context.Context, actor, requestID, name string, limits PartialLimits) (Result, error) {
	return e.manage(ctx, actor, requestID, name, func(d *decider, ws *Workstream) error {
		if limits == (PartialLimits{}) {
			return fail(CodeInvalid, "give at least one limit")
		}
		before := ws.Limits()
		resolved, err := limits.merge(before)
		if err != nil {
			return err
		}
		own, changed := settingsUpdate(limitFields, ws.OwnLimits, limits, before, resolved)
		if !changed {
			return nil
		}
		d.emit(EvWorkstreamLimitsSet, workstreamLimits{Workstream: name, Limits: resolved, Own: own})
		if resolved.Release > before.Release {
			d.fillReleaseSlots(name, resolved.Release-d.s.StageUsage(name).Release)
		}
		return nil
	})
}

func (e *Engine) SyncBacklog(ctx context.Context, actor, requestID, workstream string, items []BacklogItem) (Result, error) {
	ctx = e.requirePermission(ctx, "manage", Subject{}, workstream)
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		items = d.s.canonicalBacklog(items)

		if workstream == "" {
			workstream = DefaultWorkstream
		}
		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		if err := archivedConflict(ws); err != nil {
			return err
		}
		byRef := map[string]*Item{}
		for _, it := range d.s.Items {
			if d.s.itemByRef(it.Ref) == it {
				byRef[it.Ref] = it
			}
		}
		items, err := normaliseBacklog(items)
		if err != nil {
			return err
		}
		items, err = d.prepareDependencies(workstream, "", items, false, nil)
		if err != nil {
			return err
		}
		for _, bi := range items {
			if it := byRef[bi.Ref]; it != nil {
				d.notePRDifferences(it, bi)
			}
			if bi.ClaimedBy != "" {
				d.note("%s is claimed by %s in the source; skipped", bi.Ref, bi.ClaimedBy)
			}
		}
		ready := d.s.StageUsage(workstream).Ready
		limit := ws.Limits().Ready
		d.refillItems(workstream, "", items, ready, limit, ready < d.cfg.Limits.readyRefillBelow(limit), false)
		return nil
	})
}

var labelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9 ._:/-]*$`)

func NormaliseLabel(label string) (string, error) {
	label = strings.ToLower(strings.Join(strings.Fields(label), " "))
	switch {
	case label == "":
		return "", fail(CodeInvalid, "%q is empty", label)
	case len(label) > 40:
		return "", fail(CodeInvalid, "%q exceeds 40 characters", label)
	case !labelPattern.MatchString(label):
		return "", fail(CodeInvalid, "%q must start with a-z or 0-9 and may use only a-z, 0-9, space and . _ - : /", label)
	}
	return label, nil
}

func normaliseBacklog(items []BacklogItem) ([]BacklogItem, error) {
	items = slices.Clone(items)
	for i, bi := range items {
		if len(bi.Criteria) == 0 {
			items[i].Criteria = nil
		}
		if len(bi.Criteria) > 50 {
			return nil, fail(CodeInvalid, "item %s has too many criteria", bi.Ref)
		}
		if bi.CriteriaWithheld && len(bi.Criteria) > 0 {
			return nil, fail(CodeInvalid, "item %s has criteria_withheld and criteria", bi.Ref)
		}
		for _, criterion := range bi.Criteria {
			if strings.TrimSpace(criterion) == "" {
				return nil, fail(CodeInvalid, "item %s has an empty criterion", bi.Ref)
			}
		}
		if err := validateItemRefs(bi.Ref, bi.After); err != nil {
			return nil, err
		}
		for _, spec := range bi.Slices {
			if err := validateItemRefs(bi.Ref, spec.AfterItems); err != nil {
				return nil, err
			}
		}
		if bi.Ref == "" || bi.Title == "" || bi.Owner == "" {
			return nil, fail(CodeInvalid, "backlog item %d needs ref, title and owner", i+1)
		}
		if !validDetails(bi.Details) {
			return nil, fail(CodeInvalid, "backlog item %q details must be at most 4000 runes without control characters other than newline and tab", bi.Ref)
		}
		if err := checkSourceField(bi.Ref, "started", bi.Started); err != nil {
			return nil, err
		}
		if takeover := bi.Takeover; takeover != nil {
			if strings.TrimSpace(takeover.Assignee) == "" || strings.TrimSpace(takeover.State) == "" {
				return nil, fail(CodeInvalid, "backlog item %q takeover needs assignee and state", bi.Ref)
			}
			if err := checkSourceField(bi.Ref, "takeover.assignee", takeover.Assignee); err != nil {
				return nil, err
			}
			if err := checkSourceField(bi.Ref, "takeover.state", takeover.State); err != nil {
				return nil, err
			}
		}
		if bi.PredictedTier != nil && (*bi.PredictedTier < 0 || *bi.PredictedTier > 3) {
			return nil, fail(CodeInvalid, "backlog item %q has tier %d, want 0 to 3", bi.Ref, *bi.PredictedTier)
		}
		if len(bi.Slices) > 0 {
			if err := validateSpecs(bi.Slices); err != nil {
				return nil, fail(CodeInvalid, "backlog item %q: %s", bi.Ref, err.(*Error).Message)
			}
		}
		if err := validateImportedSpecs(bi.Ref, bi.Slices); err != nil {
			return nil, err
		}
		var labels []string
		seen := map[string]bool{}
		for index, raw := range bi.Labels {
			label, err := NormaliseLabel(raw)
			if err != nil {
				return nil, fail(CodeInvalid, "backlog item %q label %d: %s", bi.Ref, index+1, err.(*Error).Message)
			}
			if !seen[label] {
				labels = append(labels, label)
				seen[label] = true
			}
		}
		if len(labels) > 20 {
			return nil, fail(CodeInvalid, "backlog item %q has %d labels, want at most 20", bi.Ref, len(labels))
		}
		sort.Strings(labels)
		items[i].Labels = labels
		prs, err := NormalisePRs(bi.PRs)
		if err != nil {
			return nil, err
		}
		if len(prs) > 0 && (len(allItemRefs(bi)) > 0 || len(bi.Slices) > 1 || (len(bi.Slices) == 1 && len(bi.Slices[0].After) > 0)) {
			return nil, fail(CodeInvalid, "backlog item %q names PRs and must have at most one slice without dependencies", bi.Ref)
		}
		items[i].PRs = prs
		if bi.PRsComplete && (bi.Takeover == nil || len(prs) == 0) {
			return nil, fail(CodeInvalid, "backlog item %q prs_complete needs takeover and prs", bi.Ref)
		}
	}
	return items, nil
}

func backlogPositions(items []BacklogItem) (map[string]int, error) {
	positions := make(map[string]int, len(items))
	for index, item := range items {
		if positions[item.Ref] != 0 {
			return nil, fail(CodeInvalid, "repeated backlog ref %q", item.Ref)
		}
		positions[item.Ref] = index + 1
	}
	return positions, nil
}

func checkSourceField(ref, name, value string) error {
	if utf8.RuneCountInString(value) > 200 || strings.ContainsFunc(value, unicode.IsControl) {
		return fail(CodeInvalid, "backlog item %q %s must be at most 200 characters without control characters", ref, name)
	}
	return nil
}

func (d *decider) addBacklogItem(workstream, source string, bi BacklogItem, rank int) {
	tier := 1
	if bi.PredictedTier != nil {
		tier = *bi.PredictedTier
	}
	d.emit(EvItemAdded, itemAdded{
		Criteria:     bi.Criteria,
		After:        bi.After,
		Workstream:   workstream,
		Source:       source,
		SourceTarget: d.s.sourceTarget(workstream, source),
		ItemID:       d.nextItemID(), Ref: bi.Ref, Title: bi.Title, Intent: bi.Intent, Owner: bi.Owner,
		Details:        bi.Details,
		OwnerDefaulted: bi.OwnerDefaulted,
		Labels:         bi.Labels,
		PRs:            bi.PRs,
		PRsComplete:    bi.PRsComplete,
		Started:        bi.Started,
		Takeover:       bi.Takeover,
		Value:          bi.Value, PredictedTier: tier, Rank: rank,
		Slices: bi.Slices, TierDefaulted: bi.PredictedTier == nil,
	})
}

func (e *Engine) IntakeBacklog(ctx context.Context, actor, requestID, workstream string, items []BacklogItem) (Result, error) {
	return e.IntakeSource(ctx, actor, requestID, workstream, "", items)
}

func (e *Engine) IntakeSource(ctx context.Context, actor, requestID, workstream, source string, items []BacklogItem) (Result, error) {
	return e.IntakeSourceWithIgnored(ctx, actor, requestID, workstream, source, items, nil)
}

// IntakeSourceWithIgnored reconciles a source while retaining deliberately excluded refs.
func (e *Engine) IntakeSourceWithIgnored(ctx context.Context, actor, requestID, workstream, source string, items []BacklogItem, ignoredRefs []string) (Result, error) {
	ctx = e.requirePermission(ctx, "manage", Subject{}, workstream)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkPermission(ctx, actor); err != nil {
		return Result{}, err
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if err := archivedConflict(e.state.Workstreams[workstream]); err != nil {
		return Result{}, err
	}
	if source != "" {
		ws := e.state.Workstreams[workstream]
		if rev, ok := ctx.Value(loopRevisionKey{}).(loopRevision); ok &&
			(rev.name != source || rev.workstream != workstream || ws == nil || ws.Sources[source] == nil || rev.seq != ws.Sources[source].Revision) {
			return Result{}, fail(CodeConflict, "source definition was replaced")
		}
		if ws == nil || ws.Sources[source] == nil {
			return Result{}, errUnknown("source", source)
		}
	}
	return e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		items = d.s.canonicalBacklog(items)
		ignoredRefs = d.s.canonicalRefs(ignoredRefs)

		if workstream == "" {
			return fail(CodeInvalid, "intake needs a workstream")
		}
		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		items, err := normaliseBacklog(items)
		if err != nil {
			return err
		}
		positions, err := backlogPositions(items)
		if err != nil {
			return err
		}
		if err := ValidateIgnoredRefs(items, ignoredRefs); err != nil {
			return err
		}
		ignored := map[string]bool{}
		for _, ref := range ignoredRefs {
			ignored[ref] = true
		}
		items, err = d.prepareDependencies(workstream, source, items, true, ignored)
		if err != nil {
			return err
		}
		known := map[string]*Item{}
		target := d.s.sourceTarget(workstream, source)
		var existing []*Item
		for _, it := range d.s.Items {
			if d.s.itemByRef(it.Ref) != it {
				continue
			}
			known[it.Ref] = it
			if it.Workstream == workstream && it.Source == source && it.SourceTarget == target {
				existing = append(existing, it)
			}
		}
		sort.Slice(existing, func(i, j int) bool { return existing[i].ID < existing[j].ID })
		held := d.holdTrackedChildren(items, known)
		ready := d.s.StageUsage(workstream).Ready
		for _, it := range existing {
			rank := positions[it.Ref]
			if rank == 0 && ignored[it.Ref] {
				continue
			}
			var bi BacklogItem
			if rank != 0 {
				bi = items[rank-1]
				if bi.CriteriaWithheld {
					if len(it.Criteria) > 0 {
						d.note("%s (%s): the source withheld its criteria; kept stored criteria", it.Ref, it.ID)
					}
					bi.Criteria = slices.Clone(it.Criteria)
				}
				if it.CriteriaRevision > 0 && !slices.Equal(it.Criteria, bi.Criteria) {
					d.note("%s (%s): source criteria diverge from owner revision %d; kept revised criteria", it.Ref, it.ID, it.CriteriaRevision)
					bi.Criteria = slices.Clone(it.Criteria)
				}
				d.notePRDifferences(it, bi)
				if it.Status != ItemDone && it.Status != ItemDropped && !bi.OwnerDefaulted && bi.Owner != it.SourceOwner {
					switch {
					case !d.cfg.mayApplySourceOwner(d.actor):
						d.note("%s (%s): the source names owner %s; only the instance's intake or an operator can change owners; kept %s", it.Ref, it.ID, bi.Owner, it.Owner)
					case !it.OwnerFromSource && it.Owner != it.SourceOwner && bi.Owner == identity.NormaliseEmailOwner(it.SourceOwner):
						d.emit(EvItemSourceOwnerNormalised, itemSourceOwnerNormalised{ItemID: it.ID, Previous: it.SourceOwner, Owner: bi.Owner})
						d.note("%s (%s): source owner normalized from %s to %s; kept %s", it.Ref, it.ID, it.SourceOwner, bi.Owner, it.Owner)
					case it.SourceOwner == "":
						d.changeOwner(it, bi.Owner, true, false)
						d.note("%s (%s): the source assigned owner %s; previous owner was %s", it.Ref, it.ID, bi.Owner, it.Owner)
					default:
						d.changeOwner(it, bi.Owner, true, false)
						d.note("%s (%s): the source changed owner from %s to %s", it.Ref, it.ID, it.SourceOwner, bi.Owner)
					}
				}
			}
			switch it.Status {
			case ItemReady:
				switch {
				case rank == 0:
					d.emit(EvItemShelved, itemShelved{ItemID: it.ID, Reason: "missing"})
					d.note("%s (%s) is no longer in the source; shelved", it.Ref, it.ID)
					ready--
				case bi.ClaimedBy != "":
					d.emit(EvItemShelved, itemShelved{ItemID: it.ID, Reason: "claimed", ClaimedBy: bi.ClaimedBy})
					d.note("%s (%s) is claimed by %s in the source; shelved", it.Ref, it.ID, bi.ClaimedBy)
					ready--
				default:
					var takeover *Takeover
					if it.Takeover == nil {
						takeover = bi.Takeover
					}
					var imported *[]SliceSpec
					if importRefresh(it, bi) {
						specs := slices.Clone(bi.Slices)
						imported = &specs
					}
					if it.Rank != rank || it.Title != bi.Title || it.Intent != bi.Intent || it.Details != bi.Details || !slices.Equal(it.Criteria, bi.Criteria) || !slices.Equal(it.Labels, bi.Labels) || !slices.Equal(it.PRs, bi.PRs) || it.PRsComplete != bi.PRsComplete || !slices.Equal(it.After, bi.After) || it.Started != bi.Started || takeover != nil || imported != nil {
						d.emit(EvItemUpdated, itemUpdated{Criteria: bi.Criteria, ItemID: it.ID, Rank: rank, Title: bi.Title, Intent: bi.Intent, Details: bi.Details, Labels: bi.Labels, PRs: bi.PRs, PRsComplete: bi.PRsComplete, After: bi.After, Started: bi.Started, Takeover: takeover, ImportedSlices: imported})
					}
					if imported != nil {
						d.note("%s (%s): the source item's child work items changed; the imported plan follows them", it.Ref, it.ID)
					} else {
						d.noteBacklogDifferences(it, bi)
					}
				}
			case ItemShelved:
				if rank == 0 && it.ShelvedReason == "claimed" {
					d.emit(EvItemUnlisted, itemRef{ItemID: it.ID})
					d.note("%s (%s) is no longer in the source; shelved", it.Ref, it.ID)
				}
			case ItemPlanning, ItemExecuting, ItemAwaitingRelease, ItemReleasing:
				if rank != 0 && bi.ClaimedBy == "" && d.s.canRefreshInPlanning(it) && (it.Title != bi.Title || it.Intent != bi.Intent || it.Details != bi.Details || !slices.Equal(it.Criteria, bi.Criteria) || !slices.Equal(it.Labels, bi.Labels)) {
					d.emit(EvItemUpdated, itemUpdated{ItemID: it.ID, Title: bi.Title, Intent: bi.Intent, Details: bi.Details, Criteria: bi.Criteria, Labels: bi.Labels})
				}
				if rank != 0 {
					d.noteChildEdits(it, bi)
				}
				if rank != 0 && d.s.heldDependenciesChanged(it, bi.After, positions) {
					d.note("%s (%s, %s): the source changed after; intake updates after only on Ready items; a person must decide", it.Ref, it.ID, it.Status)
				}
				if rank == 0 && !d.directlyAdopted(it) {
					d.note("%s (%s, %s) is no longer in the source; Metronome keeps it; a person must decide", it.Ref, it.ID, it.Status)
				} else if bi.ClaimedBy != "" {
					d.note("%s (%s, %s) is claimed by %s in the source but held here; a person must decide", it.Ref, it.ID, it.Status, bi.ClaimedBy)
				}
			}
		}
		limit := ws.Limits().Ready
		below := d.cfg.Limits.readyRefillBelow(limit)
		refill := ready < below
		for _, bi := range items {
			it := known[bi.Ref]
			if it != nil && it.Workstream != workstream {
				d.note("%s is in workstream %s; not synced", bi.Ref, it.Workstream)
				continue
			}
			if it != nil && it.Source == source && it.SourceTarget != target {
				d.note("%s belongs to a different target of source %s; not synced", bi.Ref, source)
				continue
			}
			if it != nil && it.Source != source {
				if it.Source == "" {
					d.note("%s belongs to legacy intake; not synced", bi.Ref)
				} else {
					d.note("%s belongs to source %s; not synced", bi.Ref, it.Source)
				}
				continue
			}
			if it != nil && it.Status != ItemShelved {
				continue
			}
			if reason := held[bi.Ref]; reason != "" {
				d.note("%s is held: %s", bi.Ref, reason)
				continue
			}
			if bi.ClaimedBy != "" {
				d.note("%s is claimed by %s in the source; skipped", bi.Ref, bi.ClaimedBy)
				continue
			}
		}
		ready, waiting := d.refillItems(workstream, source, items, ready, limit, refill, true)
		if err := d.noteReleasedDependencies(workstream); err != nil {
			return err
		}
		if waiting > 0 {
			d.note("%d source items wait for Ready room (Ready %d of %d, refill below %d)", waiting, ready, limit, below)
		}
		return nil
	})
}

func (d *decider) noteBacklogDifferences(it *Item, bi BacklogItem) {
	tier := 1
	if bi.PredictedTier != nil {
		tier = *bi.PredictedTier
	}
	sameSlices := slices.EqualFunc(it.PlannedSlices, bi.Slices, equalSliceSpec)
	if it.Value != bi.Value || it.PredictedTier != tier || it.TierDefaulted != (bi.PredictedTier == nil) || !sameSlices {
		d.note("%s (%s): the source changed value, tier or slices; intake updates only rank, title, intent and labels, plus PR references, after and owner", it.Ref, it.ID)
	}
}

func (d *decider) notePRDifferences(it *Item, bi BacklogItem) {
	switch it.Status {
	case ItemPlanning, ItemExecuting, ItemAwaitingRelease, ItemReleasing:
	default:
		return
	}
	refs := slices.DeleteFunc(slices.Clone(bi.PRs), func(ref string) bool {
		if slices.Contains(it.PRs, ref) {
			return false
		}
		for _, id := range it.Slices {
			if pr := d.s.Slices[id].PR; pr != nil && strings.EqualFold(ref, fmt.Sprintf("%s#%d", pr.Repo, pr.Number)) {
				return true
			}
		}
		return false
	})
	if !slices.Equal(it.PRs, refs) {
		text := strings.Join(bi.PRs, ", ")
		if text == "" {
			text = "none"
		}
		d.note("%s (%s, %s): the source names PRs %s; intake updates PRs only on Ready items; a person must decide", it.Ref, it.ID, it.Status, text)
	}
}

func (d *decider) directlyAdopted(it *Item) bool {
	if len(it.PRs) > 0 {
		return false
	}
	for _, id := range it.Slices {
		if pr := d.s.Slices[id].Adopted; pr != nil && strings.EqualFold(it.Ref, fmt.Sprintf("%s#%d", pr.Repo, pr.Number)) {
			return true
		}
	}
	return false
}

func (e *Engine) StartPlan(ctx context.Context, actor, requestID, workstream, itemID string) (Result, error) {
	return e.StartPlanExpected(ctx, actor, requestID, workstream, itemID, PlanPreconditions{}, nil)
}

type PlanPreconditions struct {
	ExpectedStatus   *ItemStatus `json:"expected_status,omitempty"`
	ExpectedRevision *int64      `json:"expected_revision,omitempty"`
	ExpectedPlanRun  *string     `json:"expected_plan_run,omitempty"`
}

func (pre PlanPreconditions) hasAny() bool {
	return pre.ExpectedStatus != nil || pre.ExpectedRevision != nil || pre.ExpectedPlanRun != nil
}

func (pre PlanPreconditions) equal(other PlanPreconditions) bool {
	return equalOptional(pre.ExpectedStatus, other.ExpectedStatus) &&
		equalOptional(pre.ExpectedRevision, other.ExpectedRevision) &&
		equalOptional(pre.ExpectedPlanRun, other.ExpectedPlanRun)
}

func equalOptional[Value comparable](left, right *Value) bool {
	return left == right || left != nil && right != nil && *left == *right
}

func (pre PlanPreconditions) check(item *Item) error {
	if pre.ExpectedStatus != nil && item.Status != *pre.ExpectedStatus {
		return fail(CodeConflict, "item %s is %s, you confirmed %s", item.ID, item.Status, *pre.ExpectedStatus)
	}
	if pre.ExpectedRevision != nil && item.ProposalRevision != *pre.ExpectedRevision {
		return fail(CodeConflict, "the plan for %s changed: revision %d, you confirmed %d", item.ID, item.ProposalRevision, *pre.ExpectedRevision)
	}
	if pre.ExpectedPlanRun != nil && item.PlanRunID != *pre.ExpectedPlanRun {
		return fail(CodeConflict, "the planning run for %s changed: run %q, you confirmed %q", item.ID, item.PlanRunID, *pre.ExpectedPlanRun)
	}
	return nil
}

type PlanStartAuthored struct {
	Propose bool        `json:"propose"`
	Slices  []SliceSpec `json:"slices,omitempty"`
}

func (scope PlanStartAuthored) equal(other PlanStartAuthored) bool {
	return scope.Propose == other.Propose && slices.EqualFunc(scope.Slices, other.Slices, equalSliceSpec)
}

func equalSliceSpec(left, right SliceSpec) bool {
	return left.Title == right.Title && left.Repo == right.Repo && left.Notes == right.Notes &&
		slices.Equal(left.Criteria, right.Criteria) && slices.Equal(left.Approvers, right.Approvers) &&
		slices.Equal(left.After, right.After) && slices.Equal(left.AfterItems, right.AfterItems) &&
		left.SourceRef == right.SourceRef && slices.Equal(left.PRs, right.PRs) && left.Release == right.Release
}

func (e *Engine) StartPlanExpected(ctx context.Context, actor, requestID, workstream, itemID string, pre PlanPreconditions, expected *PlanStartAuthored) (Result, error) {
	ctx = e.requirePermission(ctx, "claim", Subject{Kind: SubjectItem, ID: itemID}, workstream)
	if (pre.hasAny() || expected != nil) && strings.TrimSpace(itemID) == "" {
		return Result{}, fail(CodeInvalid, "a conditioned plan start requires an item ID")
	}
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		if workstream != "" && d.s.Workstreams[workstream] == nil {
			return errUnknown("workstream", workstream)
		}
		fits := func(it *Item) error {
			lim := d.s.Workstreams[it.Workstream].Limits().Plan
			if d.s.StageUsage(it.Workstream).Plan >= lim {
				return fail(CodeNoCapacity, "Plan in workstream %s is at its limit of %d", it.Workstream, lim)
			}
			return nil
		}
		var it *Item
		if itemID == "" {
			var firstErr error
			for _, candidate := range d.s.readyItemsByPriority() {
				if !d.mayContribute(ctx, candidate.Workstream) {
					continue
				}
				if len(candidate.PRs) > 0 && !candidate.hasEarlierWork() {
					continue
				}
				if workstream != "" && candidate.Workstream != workstream {
					continue
				}
				if err := fits(candidate); err != nil {
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				it = candidate
				break
			}
			if it == nil {
				if firstErr != nil {
					return firstErr
				}
				return fail(CodeNoWork, "no ready items")
			}
		} else {
			it = d.s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if err := pre.check(it); err != nil {
				return err
			}
			if workstream != "" && it.Workstream != workstream {
				return fail(CodeConflict, "item %s is in workstream %s, not %s", it.ID, it.Workstream, workstream)
			}
			if it.Status != ItemReady {
				return fail(CodeConflict, "item %s is %s, not ready", it.ID, it.Status)
			}
			if len(it.PRs) > 0 && !it.hasEarlierWork() {
				return fail(CodeConflict, "item %s names PR %s; github poll adopts it rather than planning fresh work", it.ID, strings.Join(it.PRs, ", "))
			}
			if err := fits(it); err != nil {
				return err
			}
		}
		return d.startPlan(ctx, it, workstream, pre, expected, "")
	})
	if !pre.hasAny() {
		return res, err
	}
	return checkConditionReplay(res, err, actor, requestID, []string{EvPlanStarted}, func(payload planStarted) bool {
		return payload.ItemID == itemID && payload.Workstream == workstream && pre.equal(payload.PlanPreconditions) &&
			(expected == payload.ExpectedAuthored || expected != nil && payload.ExpectedAuthored != nil && expected.equal(*payload.ExpectedAuthored))
	})
}

func (d *decider) startPlan(ctx context.Context, it *Item, workstream string, pre PlanPreconditions, expected *PlanStartAuthored, reason string) error {
	var authored PlanStartAuthored
	source := proposalBacklog
	if it.backlogAuthored() && !it.hasEarlierWork() {
		authored = PlanStartAuthored{Propose: true, Slices: it.PlannedSlices}
	} else if it.pendingImport() {
		authored, source = PlanStartAuthored{Propose: true, Slices: it.PlannedSlices}, proposalImported
	}
	if expected != nil && !expected.equal(authored) {
		return fail(CodeConflict, "backlog-authored proposal scope changed; confirm the plan start again")
	}
	switch {
	case reason != "":
		d.emit(EvPlanStarted, planStarted{ItemID: it.ID, Workstream: it.Workstream, Reason: reason})
	case pre.hasAny():
		d.emit(EvPlanStarted, planStarted{ItemID: it.ID, Workstream: workstream, PlanPreconditions: pre, ExpectedAuthored: expected})
	default:
		d.emit(EvPlanStarted, itemRef{ItemID: it.ID})
	}
	approver := it.Owner
	if driver, ok := d.ownerDriver(it, d.actor, AuthFrom(ctx), d.runGrant.RunID != "", false, VerifiedAuth(ctx) != nil); ok {
		d.changeOwner(it, driver, false, true)
		approver = driver
	}
	if authored.Propose {
		d.proposePlan(it, authored.Slices, nil, approver, source, "")
		d.applyPlanGate(it, approver, len(authored.Slices), nil, "", source)
	}
	return nil
}

func (e *Engine) ProposePlan(ctx context.Context, actor, requestID, itemID string, slices []SliceSpec, approver string) (Result, error) {
	return e.ProposePlanWithDecisions(ctx, actor, requestID, itemID, slices, nil, approver)
}

func (e *Engine) ProposePlanWithDecisions(ctx context.Context, actor, requestID, itemID string, slices []SliceSpec, decisions []PlanDecision, approver string) (Result, error) {
	ctx = e.requirePermission(ctx, "contribute", Subject{Kind: SubjectItem, ID: itemID}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		slices = d.s.canonicalSpecs(slices)

		if it := d.s.Items[itemID]; it != nil && it.AmendPending() {
			if d.runGrant.RunID != "" || actor != it.Owner || it.Amend.ProposedBy != actor || it.Amend.Source == proposalRun || approver == "" || approver == actor {
				return fail(CodeForbidden, "only the owner who proposed the amend without a run token can replace it by naming another approver")
			}
			return d.proposeAmend(it, slices, decisions, approver, proposalHand, "", false)
		}
		it, err := d.planningItem(itemID)
		if err != nil {
			return err
		}
		if err := d.validateProposal(it, slices); err != nil {
			return err
		}
		if err := validateDecisions(decisions, len(slices)); err != nil {
			return err
		}
		if approver == "" {
			approver = it.Owner
		}
		if it.PlanRunID != "" {
			d.emit(EvRunClosed, runClosed{RunID: it.PlanRunID, Reason: CloseSuperseded})
		}
		d.proposePlan(it, slices, decisions, approver, proposalHand, "")
		return nil
	})
}

func validateImportedSpecs(ref string, specs []SliceSpec) error {
	seen := map[string]bool{}
	for index, spec := range specs {
		if spec.SourceRef == "" {
			if len(spec.PRs) > 0 || len(seen) > 0 {
				return fail(CodeInvalid, "backlog item %q slice %d: prs and source_ref come only from child work items, and every slice of an imported plan needs a source_ref", ref, index+1)
			}
			continue
		}
		if index > 0 && specs[0].SourceRef == "" {
			return fail(CodeInvalid, "backlog item %q slice %d: every slice of an imported plan needs a source_ref", ref, index+1)
		}
		if !validAdoptionRef(spec.SourceRef) || utf8.RuneCountInString(spec.SourceRef) > 200 || spec.SourceRef == ref || seen[spec.SourceRef] {
			return fail(CodeInvalid, "backlog item %q slice %d has an invalid or repeated source_ref", ref, index+1)
		}
		seen[spec.SourceRef] = true
		if _, err := NormalisePRs(spec.PRs); err != nil {
			return fail(CodeInvalid, "backlog item %q slice %d: %s", ref, index+1, err.(*Error).Message)
		}
	}
	return nil
}

func (d *decider) validateProposal(it *Item, slices []SliceSpec) error {
	if err := validateSpecs(slices); err != nil {
		return err
	}
	for index, spec := range slices {
		if spec.SourceRef != "" || len(spec.PRs) > 0 {
			return fail(CodeInvalid, "slice %d: source_ref and prs come only from the source item's child work items", index+1)
		}
	}
	graph := d.s.itemGraph(it.Workstream)
	for _, spec := range slices {
		if err := validateItemRefs(it.Ref, spec.AfterItems); err != nil {
			return err
		}
		for _, ref := range spec.AfterItems {
			if target := d.s.itemByRef(ref); target == nil || target.Workstream != it.Workstream {
				return fail(CodeInvalid, "item %s lists after %s, which is not in this workstream", it.Ref, ref)
			}
		}
		if len(it.PRs) > 0 && len(spec.AfterItems) > 0 && !it.hasEarlierWork() {
			return fail(CodeInvalid, "item %s names PRs and dependencies", it.Ref)
		}
	}
	graph[it.Ref] = allItemRefs(BacklogItem{After: it.After, Slices: slices})
	if err := validateItemGraph(graph); err != nil {
		return err
	}
	return nil
}

func validateSpecs(slices []SliceSpec) error {
	if len(slices) == 0 {
		return fail(CodeInvalid, "a plan needs at least one slice")
	}
	for i, sl := range slices {
		if sl.Replaces != 0 {
			return fail(CodeInvalid, "slice %d uses replaces outside an amend", i+1)
		}
		if !validNoteText(sl.Notes) {
			return fail(CodeInvalid, "slice %d has invalid notes", i+1)
		}
		if sl.Title == "" || sl.Repo == "" {
			return fail(CodeInvalid, "slice %d needs a title and a repo", i+1)
		}
	}
	return validateAfter(slices)
}

func validNoteText(text string) bool {
	return len(text) <= 8192 && utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) < 0
}

func validDetails(text string) bool {
	return utf8.ValidString(text) && utf8.RuneCountInString(text) <= 4000 && strings.IndexFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) < 0
}

func (d *decider) proposePlan(it *Item, slices []SliceSpec, decisions []PlanDecision, approver, source, runID string) {
	d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, "superseded by a new proposal")
	proposal := planProposed{Skill: d.runSkill(runID), RunID: runID, ItemID: it.ID, Slices: slices, Decisions: decisions, Approver: approver, Source: source}
	if source == proposalRun {
		proposal.RunnerID = d.s.Runs[runID].RunnerID
	}
	d.emit(EvPlanProposed, proposal)
	question := fmt.Sprintf("Approve the plan for %s (%d slices) and confirm tier %d?", it.Title, len(slices), it.PredictedTier)
	if it.TierDefaulted {
		question += " The backlog gave no tier, so tier 1 is the default."
	}
	if source == proposalBacklog {
		question += " The slices came from the backlog."
	}
	if source == proposalImported {
		question += " The slices came from the source item's child work items; send it back to have a planner plan it instead."
	}
	if runID != "" {
		question += fmt.Sprintf(" Runner %s proposed it under run %s.", d.s.Runs[runID].RunnerID, runID)
	}
	personalProposal := source == proposalHand || source == proposalClaimant
	if personalProposal {
		question += fmt.Sprintf(" %s proposed it and cannot approve or decline it.", d.actor)
	}
	if source != proposalBacklog && !it.backlogAuthored() && !(personalProposal && approver == d.actor) {
		question += fmt.Sprintf(" Approve with: metronome plan approve %s. Decline with: metronome plan send-back %s --reason TEXT.", it.ID, it.ID)
	}
	if len(decisions) != 0 {
		question += planDecisionText(decisions, false)
		question += fmt.Sprintf("\nFor an override: metronome plan approve %s --revision N --decide K=TEXT (use the proposal revision from the board or my_inbox).", it.ID)
	}
	d.raiseFlag(Subject{Kind: SubjectItem, ID: it.ID}, AskApprove, approver, question)
}

func joinedNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func validateAfter(specs []SliceSpec) error {
	for i, spec := range specs {
		seen := map[int]bool{}
		for _, position := range spec.After {
			switch {
			case position < 1 || position > len(specs):
				return fail(CodeInvalid, "slice %d lists after %d, but the plan has %d slices", i+1, position, len(specs))
			case position == i+1:
				return fail(CodeInvalid, "slice %d lists itself in after", i+1)
			case seen[position]:
				return fail(CodeInvalid, "slice %d lists %d in after more than once", i+1, position)
			}
			seen[position] = true
		}
	}
	visited := make([]bool, len(specs))
	active := make([]bool, len(specs))
	var path []int
	var visit func(int) error
	visit = func(index int) error {
		if active[index] {
			var cycle []string
			for _, step := range path {
				if step == index || len(cycle) > 0 {
					cycle = append(cycle, fmt.Sprint(step+1))
				}
			}
			return fail(CodeInvalid, "slices %s wait on each other in a cycle; after must not loop", joinedNames(cycle))
		}
		if visited[index] {
			return nil
		}
		active[index] = true
		path = append(path, index)
		for _, position := range specs[index].After {
			if err := visit(position - 1); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		active[index], visited[index] = false, true
		return nil
	}
	for index := range specs {
		if err := visit(index); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) ApprovePlan(ctx context.Context, actor, requestID, itemID string, confirmedTier *int) (Result, error) {
	return e.ApprovePlanAtRevision(ctx, actor, requestID, itemID, confirmedTier, nil)
}

func (e *Engine) ApprovePlanAtRevision(ctx context.Context, actor, requestID, itemID string, confirmedTier *int, revision *int64) (Result, error) {
	return e.ApprovePlanDecisions(ctx, actor, requestID, itemID, confirmedTier, revision, nil)
}

func (e *Engine) ApprovePlanDecisions(ctx context.Context, actor, requestID, itemID string, confirmedTier *int, revision *int64, overrides []DecisionOverride) (Result, error) {
	ctx = e.requirePermission(ctx, "approve", Subject{Kind: SubjectItem, ID: itemID}, "")
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot approve plans")
	}
	overrides = sortDecisionOverrides(overrides)
	for index := 1; index < len(overrides); index++ {
		if overrides[index-1].Decision == overrides[index].Decision {
			return Result{}, fail(CodeInvalid, "decision %d has more than one override", overrides[index].Decision)
		}
	}
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if it.AmendPending() {
			return d.approveAmend(it, revision, confirmedTier, overrides)
		}
		if len(overrides) > 0 && revision == nil {
			return fail(CodeInvalid, "decision overrides need the proposal revision")
		}
		if revision != nil && *revision > 0 && it.ApprovedRevision == *revision && it.PlanApprovedBy != "" {
			if (actor == it.Owner || actor == it.PlanApprovedBy || (it.Approver != "" && actor == it.Approver)) &&
				(confirmedTier == nil || *confirmedTier == it.ConfirmedTier) && slices.Equal(overrides, it.ApprovalOverrides) {
				d.note("plan for %s is already approved at revision %d", itemID, *revision)
				return nil
			}
			return fail(CodeConflict, "plan for %s is already approved at revision %d", itemID, *revision)
		}
		rev, err := proposalPrecondition(it, revision)
		if err != nil {
			return err
		}
		if it.Status != ItemPlanning {
			return fail(CodeConflict, "item %s is %s, not planning", it.ID, it.Status)
		}
		if len(it.Proposal) == 0 {
			return fail(CodeConflict, "item %s has no proposed plan", it.ID)
		}
		if err := d.s.planApprovalRefusal(it, actor); err != nil {
			return err
		}
		tier := it.PredictedTier
		if confirmedTier != nil {
			if *confirmedTier < 0 || *confirmedTier > 3 {
				return fail(CodeInvalid, "tier %d, want 0 to 3", *confirmedTier)
			}
			tier = *confirmedTier
		}
		if err := ValidateDecisionOverrides(it.ProposalDecisions, overrides); err != nil {
			return err
		}
		d.approvePlan(it, tier, rev, overrides, confirmedTier)
		if len(overrides) != 0 {
			answers := answerDecisions(it.ProposalDecisions, nil, actor, d.now)
			d.queueAmend(it, d.decisionChanges(it, answers, overrides), true)
		}
		return nil
	})
	if replayHas(res, EvAmendApproved) {
		return checkConditionReplay(res, err, actor, requestID, []string{EvAmendApproved}, func(payload amendConfirmation) bool {
			return revision != nil && *revision > 0 && payload.ItemID == itemID && payload.Revision == *revision && len(overrides) == 0 && equalTier(payload.Tier, confirmedTier)
		})
	}
	return checkConditionReplay(res, err, actor, requestID, []string{EvPlanApproved}, func(payload planApproved) bool {
		matchingPin := matchPlanPin(payload.Revision, revision) || (revision == nil && len(payload.Overrides) == 0)
		return matchingPin && payload.ItemID == itemID && slices.Equal(payload.Overrides, overrides) && equalTier(payload.RequestedTier, confirmedTier)
	})
}

func (s *State) planApprovalRefusal(it *Item, actor string) error {
	switch it.ProposalSource {
	case proposalRun:
		if actor != it.Owner {
			return fail(CodeConflict, "only the item owner can approve a plan proposed under run %s", it.ProposalRun)
		}
	case proposalClaimant:
		if actor == it.ProposedBy {
			return fail(CodeConflict, "a plan proposed without a run token needs a different actor to approve it")
		}
		if it.ProposedBy != it.Owner && actor != it.Owner {
			return fail(CodeConflict, "only the item owner can approve this plan proposed without a run token")
		}
	case proposalHand:
		if actor == it.HandProposer {
			return fail(CodeConflict, "a plan proposed by hand needs a different actor to approve it")
		}
	}
	return nil
}

func (d *decider) approvePlan(it *Item, tier int, revision int64, overrides []DecisionOverride, requestedTier *int) {
	ids := make([]string, len(it.Proposal))
	for i := range it.Proposal {
		ids[i] = fmt.Sprintf("%s.%d", it.ID, i+1)
	}
	d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "plan approved")
	d.emit(EvPlanApproved, planApproved{ItemID: it.ID, ConfirmedTier: tier, SliceIDs: ids, Revision: revision, Overrides: overrides, RequestedTier: requestedTier})
}

func (e *Engine) DropPlan(ctx context.Context, actor, requestID, itemID string) (Result, error) {
	return e.DropPlanExpected(ctx, actor, requestID, itemID, PlanPreconditions{})
}

func (e *Engine) DropPlanExpected(ctx context.Context, actor, requestID, itemID string, pre PlanPreconditions) (Result, error) {
	ctx = e.requirePermission(ctx, "contribute", Subject{Kind: SubjectItem, ID: itemID}, "")
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		it := d.s.Items[itemID]
		if it == nil {
			return errUnknown("item", itemID)
		}
		if err := pre.check(it); err != nil {
			return err
		}
		if it.Status != ItemPlanning {
			return fail(CodeConflict, "item %s is %s, not planning", it.ID, it.Status)
		}
		if it.PlanRunID != "" {
			d.emit(EvRunClosed, runClosed{RunID: it.PlanRunID, Reason: CloseSuperseded})
		}
		d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "plan dropped")
		d.closeItemMergeAsks(it, "item dropped")
		if pre.hasAny() {
			d.emit(EvPlanDropped, planDropped{ItemID: it.ID, PlanPreconditions: pre})
		} else {
			d.emit(EvPlanDropped, itemRef{ItemID: it.ID})
		}
		return nil
	})
	if !pre.hasAny() {
		return res, err
	}
	return checkConditionReplay(res, err, actor, requestID, []string{EvPlanDropped}, func(payload planDropped) bool {
		return payload.ItemID == itemID && pre.equal(payload.PlanPreconditions)
	})
}

func (e *Engine) RaiseFlag(ctx context.Context, actor, requestID string, subject Subject, ask AskType, question, owner string) (Result, error) {
	ctx = e.requirePermission(ctx, "contribute", subject, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		stream, _ := d.s.waitSubject(subject)
		if err := archivedConflict(d.s.Workstreams[stream]); err != nil {
			return err
		}
		if !ask.Valid() {
			return fail(CodeInvalid, "unknown ask type %q", ask)
		}
		if question == "" {
			return fail(CodeInvalid, "a flag needs a question")
		}
		var defaultOwner string
		switch subject.Kind {
		case SubjectItem:
			it := d.s.Items[subject.ID]
			if it == nil {
				return errUnknown("item", subject.ID)
			}
			defaultOwner = it.Owner
			if it.PlanRunID != "" {
				return fail(CodeConflict, "item %s has a planning run; flag it through run %s", it.ID, it.PlanRunID)
			}
		case SubjectSlice:
			sl := d.s.Slices[subject.ID]
			if sl == nil {
				return errUnknown("slice", subject.ID)
			}
			if sl.Status == SliceDropped {
				return fail(CodeConflict, "slice %s was dropped", sl.ID)
			}
			if sl.Status == SliceRunning {
				return fail(CodeConflict, "slice %s has a run; flag it through run %s", sl.ID, sl.RunID)
			}
			defaultOwner = d.s.Items[sl.ItemID].Owner
		default:
			return fail(CodeInvalid, "unknown subject kind %q", subject.Kind)
		}
		if owner == "" {
			owner = defaultOwner
		}
		d.raiseFlag(subject, ask, owner, question)
		return nil
	})
}

func (e *Engine) ResolveFlag(ctx context.Context, actor, requestID, flagID, answer string) (Result, error) {
	return e.ResolveFlagAsOwner(ctx, actor, requestID, flagID, answer, "")
}

func (e *Engine) ResolveFlagAsOwner(ctx context.Context, actor, requestID, flagID, answer, owner string) (Result, error) {
	ctx = e.requirePermission(ctx, "answer", Subject{ID: flagID}, "")
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkPermission(ctx, actor); err != nil {
		return Result{}, err
	}
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		if flag := e.state.Flags[flagID]; flag != nil && flag.UnconfirmedRemote != nil {
			return Result{}, fail(CodeForbidden, "a run token cannot resolve remote termination verification")
		}
		if flag := e.state.Flags[flagID]; flag != nil && flag.Subject.Kind == SubjectItem {
			if flag.DroppedPR != nil {
				return Result{}, fail(CodeForbidden, "a run token cannot resolve dropped PR merge flags")
			}
			if item := e.state.Items[flag.Subject.ID]; item != nil && item.ReleaseSignoff == flagID {
				return Result{}, fail(CodeForbidden, "a run token cannot sign off releases")
			}
		}
	}
	if err := e.state.checkRemoteHoldResolver(e.cfg, e.state.Flags[flagID], actor); err != nil {
		return Result{}, err
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	res, err := e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		f := d.s.Flags[flagID]
		if f == nil {
			return errUnknown("flag", flagID)
		}
		return d.resolveFlag(f, answer, owner)
	})
	if owner == "" {
		return res, err
	}
	return checkConditionReplay(res, err, actor, requestID, []string{EvFlagResolved}, func(payload flagResolved) bool {
		return payload.FlagID == flagID && payload.Owner == owner && payload.Resolution == flagAnswered
	})
}

func (d *decider) resolveFlag(f *Flag, answer, owner string) error {
	if err := d.s.checkRemoteHoldResolver(d.cfg, f, d.actor); err != nil {
		return err
	}
	if f.Closed {
		return fail(CodeConflict, "flag %s is already closed (%s)", f.ID, f.Outcome)
	}
	if owner != "" && f.Owner != owner {
		return fail(CodeConflict, "flag %s is owned by %s, not %s", f.ID, f.Owner, owner)
	}
	if sl := d.s.Slices[f.Subject.ID]; f.Subject.Kind == SubjectSlice && sl != nil && sl.TriageAsk != nil && sl.TriageAsk.FlagID == f.ID && !sl.TriageAsk.Closed {
		if sl.TriageAsk.HasThreads {
			return fail(CodeConflict, "%s", ReplyAskRefusal(d.s.Workstreams[sl.Workstream].ReviewSettings().Command))
		}
		d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: answer, Resolution: flagAnswered, Owner: owner})
		d.emit(EvTriageAskCleared, TriageAskRequest{SliceID: sl.ID, TriageAsk: *sl.TriageAsk})
		return nil
	}
	if f.Ask == AskApprove && f.Subject.Kind == SubjectItem {
		return fail(CodeConflict, "flag %s asks for plan approval; approve or drop the plan instead", f.ID)
	}
	if f.Ask == AskAutoMergeHold {
		return fail(CodeConflict, "auto-merge holds cannot be answered; use merge veto with a reason")
	}
	if f.Ask == AskMerge {
		return fail(CodeConflict, "merge asks close themselves when the PR merges, closes or stops being ready")
	}
	if f.Ask == AskReview {
		return fail(CodeConflict, "review asks close themselves when human review is no longer needed")
	}
	if f.Ask == AskReply {
		command := ""
		if sl := d.s.Slices[f.Subject.ID]; sl != nil {
			command = d.s.Workstreams[sl.Workstream].ReviewSettings().Command
		}
		return fail(CodeConflict, "%s", ReplyAskRefusal(command))
	}
	if f.Subject.Kind == SubjectItem {
		if it := d.s.Items[f.Subject.ID]; it != nil && it.ReleaseSignoff == f.ID {
			if !canActAsItemOwner(d.s, d.cfg, it, d.actor) {
				return fail(CodeConflict, "only the item owner can sign off a release")
			}
			if !it.ReleaseVerified && (d.actor == it.ReleaseReporter || d.actor == d.s.Runs[it.LastReleaseRun].Claimant) {
				return fail(CodeConflict, "a release reported without a run token needs an owner distinct from the reporter and claimant to sign off")
			}
			if !strings.EqualFold(strings.TrimSpace(answer), SignoffAnswer) {
				return fail(CodeInvalid, "sign-off %s needs the answer %q; rejecting a reported release is not supported yet, so the ask stays open (finish by hand with release-done)", f.ID, SignoffAnswer)
			}
			d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: answer, Resolution: flagAnswered, Owner: owner})
			d.finishRelease(it, it.LastReleaseRun, f.ID, nil)
			return nil
		}
	}
	d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: answer, Resolution: flagAnswered, Owner: owner})
	return nil
}

type Claim struct {
	SkillPin   *SkillPin `json:"skill_pin,omitempty"`
	BundleHash string    `json:"bundle_hash,omitempty"`
	RunAs      string    `json:"run_as"`
	AssignedTo string    `json:"assigned_to"`
	AssignedBy string    `json:"assigned_by"`
	Workstream string    `json:"workstream"`
	RunID      string    `json:"run_id"`
	SliceID    string    `json:"slice_id"`
	LeaseUntil time.Time `json:"lease_until"`
	StartedAt  time.Time `json:"started_at,omitzero"`
}

func ClaimFrom(r Result) (Claim, bool) {
	for _, ev := range r.Events {
		if ev.Type == EvSliceClaimed {
			var p sliceClaimed
			if err := json.Unmarshal(ev.Data, &p); err == nil {
				if p.Workstream == "" {
					p.Workstream = DefaultWorkstream
				}
				return Claim{SkillPin: p.SkillPin, BundleHash: p.BundleHash, RunID: p.RunID, SliceID: p.SliceID, LeaseUntil: p.LeaseUntil, Workstream: p.Workstream, RunAs: p.RunAs, AssignedTo: p.AssignedTo, AssignedBy: p.AssignedBy, StartedAt: ev.At}, true
			}
		}
	}
	return Claim{}, false
}

func (e *Engine) Claim(ctx context.Context, actor, requestID, runnerID, workstream, sliceID string, githubLogin ...string) (Result, error) {
	return e.claimSlice(ctx, actor, requestID, runnerID, workstream, sliceID, false, githubLogin...)
}

func (e *Engine) ClaimAssigned(ctx context.Context, actor, requestID, runnerID, workstream, sliceID string, githubLogin ...string) (Result, error) {
	return e.claimSlice(ctx, actor, requestID, runnerID, workstream, sliceID, true, githubLogin...)
}

func (e *Engine) claimSlice(ctx context.Context, actor, requestID, runnerID, workstream, sliceID string, assigned bool, githubLogin ...string) (Result, error) {
	ctx = e.requirePermission(ctx, "claim", Subject{Kind: SubjectSlice, ID: sliceID}, workstream)
	login := ""
	if len(githubLogin) > 0 {
		login = githubLogin[0]
	}
	login, err := NormalizeGitHubLogin(login)
	if err != nil {
		return Result{}, err
	}
	return e.executeClaim(ctx, actor, requestID, workstream, EvSliceClaimed, func(d *decider) error {
		if runnerID == "" {
			return fail(CodeInvalid, "a claim needs a runner id")
		}
		if workstream != "" && d.s.Workstreams[workstream] == nil {
			return errUnknown("workstream", workstream)
		}
		fits := func(sl *Slice) error {
			u := d.s.StageUsage(sl.Workstream)
			lim := d.s.Workstreams[sl.Workstream].Limits()
			if !sl.HoldsExecute && u.Execute >= lim.Execute {
				return fail(CodeNoCapacity, "Execute in workstream %s is at its limit of %d", sl.Workstream, lim.Execute)
			}
			if !sl.HoldsReview && u.Review >= lim.Review {
				return fail(CodeNoCapacity, "Review in workstream %s is at its limit of %d, counting reservations", sl.Workstream, lim.Review)
			}
			return nil
		}
		var chosen *Slice
		if sliceID != "" {
			chosen = d.s.Slices[sliceID]
			if chosen == nil {
				return errUnknown("slice", sliceID)
			}
			if workstream != "" && chosen.Workstream != workstream {
				return fail(CodeConflict, "slice %s is in workstream %s, not %s", chosen.ID, chosen.Workstream, workstream)
			}
			if message := assignmentBlock(d.s.Items[chosen.ItemID], runnerID, assigned); message != "" {
				return fail(CodeConflict, "slice %s: %s", chosen.ID, message)
			}
			if chosen.Status != SliceQueued && chosen.Status != SliceStalled {
				return fail(CodeConflict, "slice %s is %s, not claimable", chosen.ID, chosen.Status)
			}
			if message := d.s.blockMessage(chosen, true); message != "" {
				return fail(CodeConflict, "slice %s %s", chosen.ID, message)
			}
			if err := fits(chosen); err != nil {
				return err
			}
		} else {
			candidates := d.s.claimableByPriority(runnerID, assigned)
			var firstErr error
			for _, sl := range candidates {
				if !d.mayContribute(ctx, sl.Workstream) {
					continue
				}
				if workstream != "" && sl.Workstream != workstream {
					continue
				}
				err := fits(sl)
				if err == nil {
					chosen = sl
					break
				}
				if firstErr == nil {
					firstErr = err
				}
			}
			if chosen == nil {
				if firstErr == nil {
					var waiting []string
					for _, sl := range d.s.Slices {
						if !d.mayContribute(ctx, sl.Workstream) {
							continue
						}
						if (sl.Status == SliceQueued || sl.Status == SliceStalled) && (workstream == "" || sl.Workstream == workstream) {
							it := d.s.Items[sl.ItemID]
							if assignmentBlock(it, runnerID, assigned) != "" {
								if !assigned {
									waiting = append(waiting, fmt.Sprintf("%s is assigned to runner %s", sl.ID, it.Assignment.Runner))
								}
							} else if message := d.s.blockMessage(sl, false); message != "" {
								waiting = append(waiting, sl.ID+" "+message)
							}
						}
					}
					sort.Strings(waiting)
					message := "no claimable slices"
					if assigned {
						message += " assigned to runner " + runnerID
					}
					return fail(CodeNoWork, "%s", strings.Join(append([]string{message}, waiting...), "; "))
				}
				return firstErr
			}
		}
		if login != "" && chosen.hasReviewerLogin(login) {
			return fail(CodeInvalid, "github_login must not match a slice reviewer")
		}
		pin, err := e.claimSkill(ctx)
		if err != nil {
			return err
		}
		for _, dep := range d.s.ItemDependencies(chosen.ID) {
			if !dep.Waiting && dep.Reason != "" {
				d.note("%s does not wait on %s: %s", chosen.ID, dep.Ref, dep.Reason)
			}
		}
		runID := d.nextRunID()
		runAs, assignedTo, assignedBy := d.s.claimIdentity(d.s.Items[chosen.ItemID])
		d.closePlanGateNotice(d.s.Items[chosen.ItemID], "a slice was claimed; the plan can no longer be sent back")
		var reviewSettings *ReviewSettings
		if chosen.liveReviewEligible() {
			settings := d.s.liveReviewSettings(chosen)
			reviewSettings = &settings
		}
		pushRepo := chosen.PushRepo
		if pushRepo == "" {
			pushRepo = d.s.CanonicalRepo(d.cfg.Forks[strings.ToLower(chosen.Repo)])
		}
		if pushRepo == "" {
			pushRepo = chosen.Repo
		}
		d.emit(EvSliceClaimed, sliceClaimed{
			SkillPin: pin, BundleHash: claimBundleHash("execute", chosen.Workstream, chosen.ID, pin),
			GitHubLogin:    login,
			ReviewSettings: reviewSettings,
			PushRepo:       pushRepo,
			Dispatcher:     DispatcherFrom(ctx),
			TokenHash:      d.issueRunToken(runID),
			RunAs:          runAs,
			AssignedTo:     assignedTo,
			AssignedBy:     assignedBy,
			Workstream:     chosen.Workstream,
			RunID:          runID, SliceID: chosen.ID, RunnerID: runnerID,
			LeaseUntil: d.now.Add(d.cfg.Lease), TakesExecute: !chosen.HoldsExecute, TakesReview: !chosen.HoldsReview,
		})
		return nil
	})
}

func (e *Engine) Heartbeat(ctx context.Context, actor, requestID, runID, note string) (Result, error) {
	ctx = e.requirePermission(ctx, "run", Subject{ID: runID}, "")
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		d.noteCriteriaDrift(r)
		d.emit(EvHeartbeat, heartbeat{RunID: r.ID, LeaseUntil: d.now.Add(d.cfg.Lease), Note: note})
		return nil
	})
	return e.criteriaDriftResult(res, err, runID)
}

func (e *Engine) FlagRun(ctx context.Context, actor, requestID, runID string, ask AskType, question, owner string) (Result, error) {
	ctx = e.requirePermission(ctx, "run", Subject{ID: runID}, "")
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		d.noteCriteriaDrift(r)
		if !ask.Valid() {
			return fail(CodeInvalid, "unknown ask type %q", ask)
		}
		if question == "" {
			return fail(CodeInvalid, "a flag needs a question")
		}
		if r.Stage == "plan" || r.Stage == "release" {
			if ask == AskApprove {
				if r.Stage == "release" {
					return fail(CodeInvalid, "release sign-off is requested by reporting a release")
				}
				return fail(CodeInvalid, "planning approval is requested by proposing a plan")
			}
			owner := d.s.runAskOwner(r, r.ItemID, owner)
			d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseFlagged})
			d.raiseFlag(Subject{Kind: SubjectItem, ID: r.ItemID}, ask, owner, question)
			return nil
		}
		sl := d.s.Slices[r.SliceID]
		owner := d.s.runAskOwner(r, sl.ItemID, owner)
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseFlagged})
		d.raiseFlag(Subject{Kind: SubjectSlice, ID: sl.ID}, ask, owner, question)
		return nil
	})
	return e.criteriaDriftResult(res, err, runID)
}

func (s *State) runAskOwner(run *Run, itemID, owner string) string {
	if owner != "" {
		return owner
	}
	if run.AssignedBy != "" {
		return run.AssignedBy
	}
	return s.Items[itemID].Owner
}

func (e *Engine) Submit(ctx context.Context, actor, requestID, runID, branch string, replyLists ...[]ReviewReply) (Result, error) {
	var replies []ReviewReply
	if len(replyLists) > 0 {
		replies = replyLists[0]
	}
	return e.SubmitWith(ctx, actor, requestID, runID, branch, replies, LiveReplies{})
}

func (e *Engine) SubmitWith(ctx context.Context, actor, requestID, runID, branch string, replies []ReviewReply, live LiveReplies) (Result, error) {
	return e.SubmitHeadWithConfirmation(ctx, actor, requestID, runID, branch, "", replies, live, false)
}

func (e *Engine) SubmitWithConfirmation(ctx context.Context, actor, requestID, runID, branch string, replies []ReviewReply, live LiveReplies, remoteTerminated bool) (Result, error) {
	return e.SubmitHeadWithConfirmation(ctx, actor, requestID, runID, branch, "", replies, live, remoteTerminated)
}

func (e *Engine) SubmitHead(ctx context.Context, actor, requestID, runID, branch, head string, replies []ReviewReply, live LiveReplies) (Result, error) {
	return e.SubmitHeadWithConfirmation(ctx, actor, requestID, runID, branch, head, replies, live, false)
}

func (e *Engine) SubmitHeadWithConfirmation(ctx context.Context, actor, requestID, runID, branch, head string, replies []ReviewReply, live LiveReplies, remoteTerminated bool) (Result, error) {
	ctx = e.requirePermission(ctx, "run", Subject{ID: runID}, "")
	res, err := e.execute(ctx, actor, requestID, func(d *decider) error {
		live.Repo = d.s.CanonicalRepo(live.Repo)

		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		if r.Stage == "plan" {
			return fail(CodeConflict, "run %s is a planning run; use plan propose --run %s", r.ID, r.ID)
		}
		if r.Stage == "release" {
			return fail(CodeConflict, "release runs report with release report")
		}
		d.noteCriteriaDrift(r)
		if branch == "" {
			return fail(CodeInvalid, "submit needs the branch the work will be shipped to")
		}
		if head != "" && !validHeadSHA(head) {
			return fail(CodeInvalid, "submit head must be a full commit SHA in hexadecimal")
		}
		if HoldsRunToken(branch) {
			return fail(CodeInvalid, "submit branch must not contain a credential")
		}
		if adopted := d.s.Slices[r.SliceID].Adopted; adopted != nil && branch != adopted.Branch {
			return fail(CodeConflict, "slice %s follows adopted PR %s#%d; push to and submit branch %s", r.SliceID, adopted.Repo, adopted.Number, adopted.Branch)
		}
		var overflow []ReviewComment
		sl := d.s.Slices[r.SliceID]
		if live.Repo != "" {
			pr, scope := r.History.PR, r.History.reviewScope
			if pr == nil || pr.Repo != live.Repo || pr.Number != live.Number || scope == nil || !scope.Live ||
				scope.Repo != live.Repo || scope.Number != live.Number || !sl.MatchesPR(live.Repo, live.Number) {
				return fail(CodeConflict, "the run's PR changed during the live review read")
			}
		} else if len(live.Entries) > 0 {
			return fail(CodeConflict, "live review replies must identify the run's PR")
		}
		if pr := r.History.PR; pr != nil && sl.MatchesPR(pr.Repo, pr.Number) {
			overflow = r.History.Overflow
		}
		if err := ValidateReplyIDs(replies, r.History.ReviewComments, overflow, live.Entries); err != nil {
			return err
		}
		if err := ValidateReplyNotes(replies); err != nil {
			return err
		}
		known := map[string]ReviewReply{}
		for _, comment := range r.History.ReviewComments {
			known[comment.ID] = ReviewReply{Comment: comment.ID, Reason: UnreportedReplyReason}
		}
		for _, reply := range replies {
			if !reply.Addressed && strings.TrimSpace(reply.Reason) == "" {
				reply.Reason = MissingReplyReason
			}
			known[reply.Comment] = reply
		}
		comments := r.History.ReviewComments
		pending := PendingReplies{RunID: r.ID, Comments: comments[:len(comments):len(comments)]}
		if ws := d.s.Workstreams[d.s.Slices[r.SliceID].Workstream]; ws != nil {
			pending.Footer = ws.ReviewSettings().ReplyFooter
		}
		if r.History.PR != nil {
			pending.StartHead = r.History.PR.HeadSHA
			pending.Repo, pending.Number = r.History.PR.Repo, r.History.PR.Number
		}
		added := make(map[string]bool, len(pending.Comments))
		for _, comment := range pending.Comments {
			pending.Replies = append(pending.Replies, known[comment.ID])
			added[comment.ID] = true
		}
		for _, entries := range [][]ReviewComment{overflow, live.Entries} {
			for _, entry := range entries {
				if reply, ok := known[entry.ID]; ok && !added[entry.ID] {
					pending.Comments = append(pending.Comments, ReviewComment{Kind: entry.Kind, ID: entry.ID, URL: entry.URL, Path: entry.Path, Line: entry.Line})
					pending.Replies = append(pending.Replies, reply)
					added[entry.ID] = true
				}
			}
		}
		if (r.History.ReviewTrigger != "" || baseRework(r.History.ReworkReason) || r.History.ReworkReason == ResumeAutoMergeVeto) && r.History.Branch != "" && branch != r.History.Branch {
			return fail(CodeConflict, "rework must be submitted on the recorded PR branch")
		}
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseSubmitted, Branch: branch, Head: head, RemoteTerminated: confirmedDispatcherTermination(ctx, r, remoteTerminated, false)})
		if len(pending.Comments) > 0 {
			d.emit(EvReviewRepliesSubmitted, reviewRepliesSubmitted{r.SliceID, pending})
		}
		return nil
	})
	return e.criteriaDriftResult(res, err, runID)
}

func (e *Engine) ReleaseRun(ctx context.Context, actor, requestID, runID string, skillError ...string) (Result, error) {
	return e.ReleaseRunWith(ctx, actor, requestID, runID, false, skillError...)
}

func (e *Engine) ReleaseRunWith(ctx context.Context, actor, requestID, runID string, remoteTerminated bool, skillError ...string) (Result, error) {
	ctx = e.requirePermission(ctx, "run", Subject{ID: runID}, "")
	message := ""
	if len(skillError) > 0 {
		message = skillError[0]
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if message != "" {
		grant, ok := RunGrantFrom(ctx)
		if !ok || grant.RunID != runID {
			return Result{}, fail(CodeForbidden, "skill failure requires the run's own grant")
		}
		if len(message) > 500 || !utf8.ValidString(message) || strings.ContainsFunc(message, unicode.IsControl) || HoldsRunToken(message) || e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(message) {
			return Result{}, fail(CodeInvalid, "invalid skill fetch error")
		}
		if r := e.state.Runs[runID]; r == nil || r.SkillPin == nil {
			return Result{}, fail(CodeInvalid, "run has no bound skill")
		}
	}
	return e.executeLocked(ctx, actor, requestID, func(d *decider) error {
		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		if message != "" && !d.s.SkillFailures[r.SkillPin.Digest] {
			d.emit(EvSkillFetchFailed, skillFetchFailed{Pin: *r.SkillPin, Reason: message})
		}
		confirmed := remoteTerminated && r.Dispatcher == nil
		if ref := DispatcherFrom(ctx); remoteTerminated && ref != nil && r.Dispatcher != nil && *ref == *r.Dispatcher {
			confirmed = true
		}
		if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
			confirmed = false
		}
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseReleased, RemoteTerminated: confirmed})
		return nil
	})
}

func (d *decider) releaseRun(run *Run, via, itemID, handoffID, note string) {
	d.emit(EvRunClosed, runClosed{RunID: run.ID, Reason: CloseReleased, Via: via, ItemID: itemID, HandoffID: handoffID, Note: note})
}

func (e *Engine) PROpened(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA string) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl := d.s.Slices[sliceID]
		if sl == nil {
			return errUnknown("slice", sliceID)
		}
		if sl.Status == SliceMerged {
			return fail(CodeConflict, "slice %s has already merged", sl.ID)
		}
		if sl.Status == SliceDropped {
			return fail(CodeConflict, "slice %s was dropped", sl.ID)
		}
		if repo == "" || number <= 0 || headSHA == "" {
			return fail(CodeInvalid, "a PR needs a repo, a number and a head SHA")
		}
		if sl.Status == SliceApproved && repo == sl.PR.Repo && number == sl.PR.Number && headSHA == sl.PR.HeadSHA {
			return fail(CodeConflict, "slice %s is approved at %s; only a new head withdraws the approval", sl.ID, headSHA)
		}
		opened := prOpened{SliceID: sl.ID, Repo: repo, Number: number, HeadSHA: headSHA, AnyTime: true}
		if sl.Status == SliceSubmitted && !sl.SubmittedAt.IsZero() {
			opened.CommandsFrom = sl.SubmittedAt
		}
		reason := "PR checks reset"
		if sl.PR != nil && (sl.PR.Repo != repo || sl.PR.Number != number) {
			reason = "PR replaced"
		} else if sl.PR != nil && sl.PR.HeadSHA != headSHA {
			reason = "PR head changed"
		}
		d.closeReviewAsks(sl.ID, reason)
		d.closeReplyAsks(sl.ID, reason)
		if sl.PR != nil && (sl.PR.Repo != repo || sl.PR.Number != number || sl.PR.HeadSHA != headSHA) {
			if autoMergeInFlight(sl) {
				d.finishAutoMergeHold(sl, reason)
			}
			for _, id := range d.s.Items[sl.ItemID].Slices {
				d.cancelAutoMergeHold(d.s.Slices[id], reason)
			}
		}
		standing := sl.keptApproval
		approved := sl.Status == SliceApproved
		oldSHA := ""
		if sl.PR != nil {
			oldSHA = sl.PR.ApprovedSHA
		}
		if oldSHA == "" {
			oldSHA = standing.Head
		}
		changed := sl.PR != nil && (!sl.MatchesPR(repo, number) || sl.PR.HeadSHA != headSHA)
		d.closeTriageAsk(sl, reason)
		d.emit(EvPROpened, opened)
		unsuccessful := false
		for _, pending := range pendingRepliesAtHead(sl.PendingReplies, repo, number, headSHA) {
			if pending.Head != "" && !pending.AllEffectivelyAddressed() {
				unsuccessful = true
			}
		}
		if approved || (standing.Standing && (changed || unsuccessful)) {
			d.withdrawApproval(sl, headSHA, oldSHA, standing.Head)
		}
		return nil
	})
}

func (e *Engine) ChecksCompleted(ctx context.Context, actor, requestID, sliceID, headSHA string, success bool) (Result, error) {
	return e.ChecksCompletedWith(ctx, actor, requestID, sliceID, headSHA, success, false)
}

func (e *Engine) ChecksCompletedWith(ctx context.Context, actor, requestID, sliceID, headSHA string, success, ready bool) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if headSHA != sl.PR.HeadSHA {
			return fail(CodeConflict, "checks are for %s but the PR head is %s", headSHA, sl.PR.HeadSHA)
		}
		if !success {
			if sl.keptApproval.Standing {
				d.withdrawApproval(sl, headSHA)
			}
			d.closeItemMergeAsks(d.s.Items[sl.ItemID], "PR checks failed")
			d.closeReviewAsks(sl.ID, "PR checks failed")
			d.closeReplyAsks(sl.ID, "PR checks failed")
			d.closeTriageAsk(sl, "PR checks failed")
		}
		d.emit(EvChecksCompleted, checksCompleted{SliceID: sl.ID, HeadSHA: headSHA, Success: success, Ready: success && ready})
		return nil
	})
}

func (e *Engine) ReworkFixed(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA, by string) (Result, error) {
	return e.ReworkFixedWith(ctx, actor, requestID, sliceID, repo, number, headSHA, by, "")
}

func (e *Engine) ReworkFixedWith(ctx context.Context, actor, requestID, sliceID, repo string, number int, headSHA, by, reworkEvent string, decisions ...*string) (Result, error) {
	if err := e.CheckGitHubWrite(ctx, actor); err != nil {
		return Result{}, err
	}
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	var kept keptApproval
	var fence string
	var evidence []ApprovalEvidence
	var verificationErr error
	var inputsValid bool
	if !e.Seen(requestID) {
		e.View(func(s *State) {
			repo = s.CanonicalRepo(repo)
			if sl := s.Slices[sliceID]; sl != nil && sl.PR != nil && sl.PR.Repo == repo && sl.PR.Number == number && sl.PR.HeadSHA == headSHA && sl.ReworkReason == ResumeChecksFailedAfterApproval && (sl.Status == SliceQueued || sl.Status == SliceStalled) {
				kept = sl.keptApproval
				inputsValid = validateApprovalRestore(sl, headSHA, by, reworkEvent) == nil
			}
		})
		if kept.Kind == "human" && inputsValid && decisionAllowsApproval(decisions) {
			fence, evidence, verificationErr = e.liveApprovals(ctx, sliceID, kept.By)
		}
	}
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if kept.Kind == "human" && (sl.keptApproval != kept || (fence != "" && fence != string(approvalSnapshotJSON(d.s, sliceID)))) {
			return fail(CodeConflict, "approval evidence changed during verification")
		}
		if repo == "" || number <= 0 || headSHA == "" {
			return fail(CodeInvalid, "a PR needs a repo, a number and a head SHA")
		}
		if sl.Status != SliceQueued && sl.Status != SliceStalled {
			return fail(CodeConflict, "slice %s is %s; a fix outside a run returns a slice to review only while it waits for rework (queued or stalled)", sl.ID, sl.Status)
		}
		if !sl.Rework {
			return fail(CodeConflict, "slice %s is not waiting for rework", sl.ID)
		}
		if repo != sl.PR.Repo || number != sl.PR.Number {
			return fail(CodeConflict, "only the recorded PR can return slice %s to review", sl.ID)
		}
		if reworkEvent != "" {
			if sl.ReworkReason != ResumeChecksFailedAfterApproval {
				return fail(CodeConflict, "a rework event ID can only restore approval withdrawn for failed checks on slice %s", sl.ID)
			}
			if headSHA != sl.PR.HeadSHA {
				return fail(CodeConflict, "cannot restore approval at %s; the recorded PR head is %s", headSHA, sl.PR.HeadSHA)
			}
			return d.restoreApproval(sl, headSHA, by, reworkEvent, kept, evidence, verificationErr, decisions...)
		}
		if headSHA == sl.PR.HeadSHA {
			if sl.ReworkReason == ResumeChecksFailedAfterApproval {
				return d.restoreApproval(sl, headSHA, by, reworkEvent, kept, evidence, verificationErr, decisions...)
			}
			if sl.ReworkReason != ResumeChecksFailed || sl.FailedHead != headSHA {
				return fail(CodeConflict, "the head %s is the one sent back for rework", headSHA)
			}
			if by != "" {
				return fail(CodeConflict, "nothing was pushed to %s; a green rerun on the failed head returns slice %s to review without a pusher, so leave out --by", headSHA, sl.ID)
			}
			d.emit(EvChecksCompleted, checksCompleted{SliceID: sl.ID, HeadSHA: headSHA, Success: true})
			d.emit(EvReworkFixed, reworkFixed{SliceID: sl.ID, HeadSHA: headSHA, AnyTime: true})
			return nil
		}
		if sl.keptApproval.Standing {
			d.withdrawApproval(sl, headSHA)
		}
		d.closeTriageAsk(sl, "rework fixed")
		d.emit(EvPROpened, prOpened{SliceID: sl.ID, Repo: repo, Number: number, HeadSHA: headSHA, AnyTime: true})
		d.emit(EvChecksCompleted, checksCompleted{SliceID: sl.ID, HeadSHA: headSHA, Success: true})
		d.emit(EvReworkFixed, reworkFixed{SliceID: sl.ID, HeadSHA: headSHA, By: by})
		return nil
	})
}

func validateApprovalRestore(sl *Slice, headSHA, by, reworkEvent string) error {
	if sl.FailedHead != headSHA {
		return fail(CodeConflict, "the head %s is not the one sent back for rework", headSHA)
	}
	if sl.keptApproval.Head != headSHA {
		return fail(CodeConflict, "slice %s has no recorded approval at %s to restore", sl.ID, headSHA)
	}
	if by != "" {
		return fail(CodeConflict, "nothing was pushed to %s; restoring the recorded approval takes no pusher, so leave out --by", headSHA)
	}
	if reworkEvent != "" && reworkEvent != sl.ReworkEvent {
		return fail(CodeConflict, "rework event %s is not the current rework of slice %s", reworkEvent, sl.ID)
	}
	return nil
}

func (d *decider) restoreApproval(sl *Slice, headSHA, by, reworkEvent string, kept keptApproval, evidence []ApprovalEvidence, verificationErr error, decisions ...*string) error {
	if sl.keptApproval.Kind == "human" && sl.keptApproval != kept {
		return fail(CodeConflict, "approval evidence changed during verification")
	}
	if err := validateApprovalRestore(sl, headSHA, by, reworkEvent); err != nil {
		return err
	}
	if verificationErr != nil && !errors.Is(verificationErr, ErrApprovalDenied) {
		return fmt.Errorf("verify kept approval (retry): %w", verificationErr)
	}

	d.emit(EvChecksCompleted, checksCompleted{SliceID: sl.ID, HeadSHA: headSHA, Success: true})
	d.emit(EvReworkFixed, reworkFixed{SliceID: sl.ID, HeadSHA: headSHA, AnyTime: true})
	var latest RecordedCommand
	hasReplyEntry := false
	for _, cmd := range sl.ReviewCommands {
		if !sl.MatchesPR(cmd.Repo, cmd.Number) || cmd.CarriedBy != "" {
			continue
		}
		hasReplyEntry = hasReplyEntry || !cmd.Bare || cmd.Kind == "thread"
		if latest.CommandID == "" || CompareReviewCommands(cmd, latest) > 0 {
			latest = cmd
		}
	}
	if latest.CommandID != "" {
		request := ReviewReworkRequest{SliceID: sl.ID, HeadSHA: headSHA, Trigger: "command", By: latest.Author}
		if !hasReplyEntry {
			request.Comments = []ReviewComment{latest.Entry()}
		}
		d.emit(EvReviewReworkRequested, request)
		return nil
	}
	if !decisionAllowsApproval(decisions) {
		return nil
	}
	ws := d.s.Workstreams[sl.Workstream]
	authorType, canWrite := "", false
	if sl.keptApproval.Kind == "human" {
		if len(evidence) != 1 || evidence[0].Kind != "human" || evidence[0].By != sl.keptApproval.By || evidence[0].HeadSHA != headSHA || evidence[0].AuthorType != "User" || !evidence[0].CanWrite {
			return nil
		}
		authorType, canWrite = evidence[0].AuthorType, evidence[0].CanWrite
	}
	kind, allowed := ws.MergeSettings().ApprovalKind(*d.s.Items[sl.ItemID], ws.ReviewSettings(), sl.Approvers, sl.keptApproval.By, authorType, canWrite)
	if allowed && (sl.keptApproval.Kind != "delegate" || kind == "delegate") {
		d.approve(sl, headSHA, sl.keptApproval.By, kind)
	}
	return nil
}

func (e *Engine) ReadyForReview(ctx context.Context, actor, requestID, sliceID string) (Result, error) {
	return e.ReadyForReviewAt(ctx, actor, requestID, sliceID, "", 0, "")
}

func (e *Engine) ReadyForReviewAt(ctx context.Context, actor, requestID, sliceID, repo string, number int, head string) (Result, error) {
	return e.ReadyForReviewFenced(ctx, actor, requestID, sliceID, repo, number, head, nil)
}

func (e *Engine) ReadyForReviewFenced(ctx context.Context, actor, requestID, sliceID, repo string, number int, head string, gen *int, changesRequested ...bool) (Result, error) {
	return e.ReadyForReviewWithDecision(ctx, actor, requestID, sliceID, repo, number, head, gen, nil, changesRequested...)
}

func (e *Engine) ReadyForReviewWithDecision(ctx context.Context, actor, requestID, sliceID, repo string, number int, head string, gen *int, decision *string, changesRequested ...bool) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if gen != nil && *gen != sl.ReviewHoldGen {
			return fail(CodeConflict, "%s", ReviewHoldGenerationConflict)
		}
		if sl.Status != SlicePROpen {
			return fail(CodeConflict, "slice %s is %s; it moves into review from pr_open", sl.ID, sl.Status)
		}
		if (repo != "" && repo != sl.PR.Repo) || (number != 0 && number != sl.PR.Number) || (head != "" && head != sl.PR.HeadSHA) ||
			(gen != nil && !sl.onReviewHoldHead(repo, number, head)) {
			return fail(CodeConflict, "ready for review is for a different PR or head than %s#%d at %s", sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA)
		}
		if !sl.PR.ChecksGreen {
			return fail(CodeConflict, "slice %s has no green checks on %s", sl.ID, sl.PR.HeadSHA)
		}
		reason := "slice moved into review"
		if gen != nil {
			reason = noUnansweredReviewThread
		}
		d.closeReplyAsks(sl.ID, reason)
		d.closeTriageAsk(sl, reason)
		standing := sl.keptApproval
		if standing.Standing {
			for _, pending := range sl.PendingReplies {
				if pending.Head != "" && !pending.AllEffectivelyAddressed() {
					d.withdrawApproval(sl, sl.PR.HeadSHA)
					standing = keptApproval{}
					break
				}
			}
		}
		if standing.Standing && (standing.Head != sl.PR.HeadSHA || len(sl.PendingReplies) != 0) {
			return fail(CodeConflict, "standing approval requires completed replies on its original head")
		}
		for _, cmd := range sl.ReviewCommands {
			if standing.Standing && cmd.CarriedBy == "" {
				d.withdrawApproval(sl, sl.PR.HeadSHA)
				standing = keptApproval{}
				break
			}
		}
		if standing.Standing && (!decisionAllowsApproval([]*string{decision}) || (len(changesRequested) > 0 && changesRequested[0])) {
			d.withdrawApproval(sl, sl.PR.HeadSHA)
			standing = keptApproval{}
		}
		d.emit(EvPRReadyForReview, prReadyForReview{SliceID: sl.ID, AfterHold: gen != nil})
		if standing.Standing {
			d.approve(sl, sl.PR.HeadSHA, standing.By, standing.Kind)
		}
		return nil
	})
}

func (e *Engine) PRApproved(ctx context.Context, actor, requestID, sliceID, headSHA, by string) (Result, error) {
	return e.PRApprovedWith(ctx, actor, requestID, sliceID, headSHA, by, "", false)
}

func (e *Engine) PRApprovedWith(ctx context.Context, actor, requestID, sliceID, headSHA, by, authorType string, canWrite bool, decisions ...*string) (Result, error) {
	if err := e.CheckGitHubWrite(ctx, actor); err != nil {
		return Result{}, err
	}
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	var veto bool
	e.View(func(s *State) {
		if sl := s.Slices[sliceID]; sl != nil {
			veto = sl.AutoMergeVeto != nil && sl.PR != nil && sl.Status == SliceInReview && sl.PR.HeadSHA == headSHA
		}
	})
	var fence string
	var evidence []ApprovalEvidence
	var verificationErr error
	if veto && !e.Seen(requestID) {
		fence, evidence, verificationErr = e.liveApprovals(ctx, sliceID, by)
	}
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		if !decisionAllowsApproval(decisions) {
			return fail(CodeConflict, "GitHub review decision does not allow approval")
		}
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if sl.Status != SliceInReview {
			return fail(CodeConflict, "slice %s is %s, not in review", sl.ID, sl.Status)
		}
		if headSHA != sl.PR.HeadSHA {
			return fail(CodeConflict, "approval is for %s but the PR head is %s", headSHA, sl.PR.HeadSHA)
		}

		if sl.AutoMergeVeto != nil && verificationErr != nil && !errors.Is(verificationErr, ErrApprovalDenied) {
			return fmt.Errorf("verify approval (retry): %w", verificationErr)
		}
		ws := d.s.Workstreams[sl.Workstream]
		kind, allowed := ws.MergeSettings().ApprovalKind(*d.s.Items[sl.ItemID], ws.ReviewSettings(), sl.Approvers, by, authorType, canWrite)
		if !allowed {
			return fail(CodeConflict, "%s is not eligible to approve slice %s", by, sl.ID)
		}
		if sl.AutoMergeVeto != nil {
			if fence != string(approvalSnapshotJSON(d.s, sliceID)) || len(evidence) != 1 || evidence[0].Kind != "human" {
				return fail(CodeConflict, "standing veto requires a verified GitHub human approval")
			}
			kind = "human"
			d.emit(EvAutoMergeVetoCleared, autoMergeEvent{SliceID: sl.ID, HeadSHA: headSHA, Manual: true})
		}
		d.approve(sl, headSHA, by, kind)
		return nil
	})
}

func (e *Engine) PRChangesRequested(ctx context.Context, actor, requestID, sliceID, by string, commentLists ...[]ReviewComment) (Result, error) {
	var comments []ReviewComment
	if len(commentLists) > 0 {
		comments = commentLists[0]
	}
	return e.PRChangesRequestedWith(ctx, actor, requestID, sliceID, by, comments, ReviewOverflow{})
}

func (e *Engine) PRChangesRequestedWith(ctx context.Context, actor, requestID, sliceID, by string, comments []ReviewComment, overflow ReviewOverflow, runnerNotes ...[]ReviewComment) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if sl.Status != SliceInReview && sl.Status != SliceApproved {
			return fail(CodeConflict, "slice %s is %s, not in review or approved", sl.ID, sl.Status)
		}
		if err := validateComments(notesFrom(runnerNotes)); err != nil {
			return err
		}
		if err := validateComments(comments); err != nil {
			return err
		}
		if err := validateOverflow(comments, overflow.Entries, overflow.Omitted); err != nil {
			return err
		}
		if sl.Status == SliceApproved {
			d.withdrawApproval(sl, sl.PR.HeadSHA)
		}
		d.closeReviewAsks(sl.ID, "PR changes requested")
		d.closeTriageAsk(sl, "PR status changed")
		d.emit(EvPRChangesRequested, prChangesRequested{SliceID: sl.ID, By: by, Comments: comments, RunnerNotes: notesFrom(runnerNotes),
			Overflow: overflow.Entries, OverflowOmitted: overflow.Omitted})
		return nil
	})
}

type MergeDetails struct {
	AutoMerge   *AutoMergeRecord `json:"auto_merge,omitempty"`
	MergeCommit string           `json:"merge_commit,omitempty"`
	MergedAt    time.Time        `json:"merged_at,omitzero"`
}

type MergedPR struct {
	Repo        string
	Number      int
	HeadSHA     string
	PushedBy    string
	ChecksGreen bool
}

var mergeCommitSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (e *Engine) PRMerged(ctx context.Context, actor, requestID, sliceID, by string, details ...MergeDetails) (Result, error) {
	var merge MergeDetails
	if len(details) > 0 {
		merge = details[0]
	}
	return e.PRMergedWith(ctx, actor, requestID, sliceID, by, MergedPR{}, merge)
}

func (e *Engine) PRMergedWith(ctx context.Context, actor, requestID, sliceID, by string, pr MergedPR, merge MergeDetails) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		return d.recordPRMerged(sliceID, by, pr, merge, false)
	})
}

func (d *decider) recordPRMerged(sliceID, by string, pr MergedPR, merge MergeDetails, attempted bool) error {
	merge.AutoMerge = nil
	pr.Repo = d.s.CanonicalRepo(pr.Repo)

	if merge.MergeCommit != "" && !mergeCommitSHA.MatchString(merge.MergeCommit) {
		return fail(CodeInvalid, "merge commit must be a 40-hex SHA")
	}
	sl := d.s.Slices[sliceID]
	if !attempted {
		var err error
		sl, err = d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
	}
	if sl == nil || sl.PR == nil {
		return errUnknown("slice PR", sliceID)
	}
	if pr.Number < 0 {
		return fail(CodeInvalid, "merge PR number cannot be negative")
	}
	if (pr.Repo != "" && pr.Repo != sl.PR.Repo) || (pr.Number != 0 && pr.Number != sl.PR.Number) {
		return fail(CodeConflict, "merged PR %s#%d is not slice %s's recorded PR %s#%d", pr.Repo, pr.Number, sl.ID, sl.PR.Repo, sl.PR.Number)
	}
	effectiveHead := pr.HeadSHA
	if effectiveHead == "" && (sl.Status == SlicePROpen || sl.Status == SliceInReview || sl.Status == SliceApproved) {
		effectiveHead = sl.PR.HeadSHA
	}
	if attempt := sl.LastAutoMergeAttempt; attempt != nil && attempt.Outcome != "failed" && attempt.Repo == sl.PR.Repo && attempt.Number == sl.PR.Number && attempt.HeadSHA == sl.PR.HeadSHA && effectiveHead == attempt.HeadSHA {
		merge.AutoMerge = &attempt.Record
	}
	d.finishAutoMergeHold(sl, "PR merged")
	d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, "PR merged")
	d.closeReviewAsks(sl.ID, "PR merged")
	d.closeReplyAsks(sl.ID, "PR merged")
	switch sl.Status {
	case SlicePROpen, SliceInReview, SliceApproved:
		if pr.HeadSHA != "" && pr.HeadSHA != sl.PR.HeadSHA {
			return fail(CodeConflict, "merged head %s is not slice %s's recorded head %s", pr.HeadSHA, sl.ID, sl.PR.HeadSHA)
		}
	}
	entersRelease := false
	status := sl.Status
	if attempted && status != SliceMerged {
		if status != SliceApproved && d.s.Items[sl.ItemID].Status == ItemExecuting {
			entersRelease = d.approve(sl, sl.PR.HeadSHA, sl.LastAutoMergeAttempt.Record.ApprovedBy, sl.LastAutoMergeAttempt.Record.ApprovedKind)
		}
		status = SliceApproved
		if run := d.s.Runs[sl.RunID]; run != nil && !run.Closed {
			d.emit(EvRunClosed, runClosed{RunID: run.ID, Reason: CloseSuperseded})
		}
	}
	switch status {
	case SliceMerged:
		return nil
	case SliceApproved:
	case SlicePROpen, SliceInReview:
		if by == "" {
			return fail(CodeInvalid, "slice %s merged before approval; the merge needs the user who merged, who approves it", sl.ID)
		}
		if sl.Status == SlicePROpen {
			d.emit(EvPRReadyForReview, prReadyForReview{SliceID: sl.ID})
		}
		entersRelease = d.approve(sl, sl.PR.HeadSHA, by)
	case SliceQueued, SliceStalled, SliceRunning:
		run := d.s.Runs[sl.RunID]
		if !sl.Rework || (sl.Status == SliceRunning && (run == nil || run.Closed)) {
			return fail(CodeConflict, "slice %s is %s without waiting or active rework", sl.ID, sl.Status)
		}
		if by == "" || pr.Repo == "" || pr.Number == 0 || pr.HeadSHA == "" {
			return fail(CodeConflict, "slice %s is %s for rework; a merge is recorded only with the user who merged it and the recorded PR's repo, number and merged head", sl.ID, sl.Status)
		}
		if sl.Status == SliceRunning {
			d.emit(EvRunClosed, runClosed{RunID: sl.RunID, Reason: CloseSuperseded})
		}
		moved := pr.HeadSHA != sl.PR.HeadSHA
		if moved {
			d.emit(EvPROpened, prOpened{SliceID: sl.ID, Repo: pr.Repo, Number: pr.Number, HeadSHA: pr.HeadSHA, AnyTime: true})
		}
		if sl.Status != SliceRunning && moved && pr.ChecksGreen {
			d.emit(EvChecksCompleted, checksCompleted{SliceID: sl.ID, HeadSHA: pr.HeadSHA, Success: true})
			d.emit(EvReworkFixed, reworkFixed{SliceID: sl.ID, HeadSHA: pr.HeadSHA, By: pr.PushedBy})
		} else {
			d.emit(EvReworkMerged, reworkMerged{SliceID: sl.ID, HeadSHA: pr.HeadSHA, By: by})
		}
		entersRelease = d.approve(sl, pr.HeadSHA, by)
	default:
		return fail(CodeConflict, "slice %s is %s; a merge is recorded from pr_open, in_review or approved", sl.ID, sl.Status)
	}
	it := d.s.Items[sl.ItemID]
	finishesWithoutRelease := !entersRelease && it.Status == ItemExecuting
	releasePending := sl.Release && d.s.sliceGate(it.Workstream)
	if sl.AutoMergeVeto != nil {
		d.emit(EvAutoMergeVetoCleared, autoMergeEvent{SliceID: sl.ID})
	}
	d.closeTriageAsk(sl, "PR status changed")
	if releasePending {
		d.emit(EvSliceReleasePending, sliceRef{SliceID: sl.ID})
	}
	d.emit(EvPRMerged, prMerged{SliceID: sl.ID, FreesReview: finishesWithoutRelease, MergeDetails: merge})
	if releasePending && !entersRelease {
		d.holdReleaseSlot(it)
	}
	for _, waiting := range sortedSlices(d.s) {
		if waiting.ID == sl.ID {
			if waiting.MergeHold != nil || waiting.mergeHoldHandoff != nil {
				d.liftMergeHold(waiting, false, "PR merged")
			}
		} else if hold := waiting.MergeHold; hold != nil && hold.WaitsOnSlice == sl.ID && hold.Repo == sl.PR.Repo && hold.WaitsOnPR == sl.PR.Number {
			d.emit(EvMergeHoldLifted, mergeHoldLifted{SliceID: waiting.ID, KeepLifetime: true, Reason: "blocker PR merged"})
		}
	}
	if finishesWithoutRelease && !releasePending {
		finished := true
		for _, sib := range d.s.itemSlices(it.ID) {
			if sib.ID != sl.ID && ((sib.Status != SliceMerged && sib.Status != SliceDropped) || sib.ReleasePending) {
				finished = false
			}
		}
		if finished {
			d.emit(EvItemDone, itemDone{ItemID: it.ID, DroppedSlices: d.s.droppedSlices(it, "")})
			if it.HoldsRelease {
				d.fillReleaseSlot(it.Workstream)
			}
			return nil
		}
	}
	if !releasePending && !d.releaseRequired(it) && d.releaseSlotIdle(it, sl.ID) {
		d.freeReleaseSlot(it)
	}
	return nil
}

func (e *Engine) ReleaseDone(ctx context.Context, actor, requestID, itemID string) (Result, error) {
	return e.ReleaseDoneIf(ctx, actor, requestID, itemID, nil)
}

func (e *Engine) ReleaseDoneIf(ctx context.Context, actor, requestID, itemID string, expected *ReleaseWaitRef) (Result, error) {
	ctx = e.requirePermission(ctx, "release-done", Subject{Kind: SubjectItem, ID: itemID}, "")
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "a run token cannot finish a release by hand")
	}
	eventTypes := []string{EvReleaseDone}
	match := func(payload releaseDone) bool {
		return payload.ItemID == itemID && payload.RunID == "" && payload.Signoff == "" &&
			(expected == nil || (payload.ExpectedWait != nil && *payload.ExpectedWait == *expected))
	}
	check := commandCheck{
		precheck: func(s *State, actor string) error {
			it := s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if e.cfg.isOperator(actor) {
				return nil
			}
			if flag := s.Flags[it.ReleaseSignoff]; flag != nil && !flag.Closed {
				if flag.Owner != "" && actor == flag.Owner && (!e.cfg.SignIn || canActAsItemOwner(s, e.cfg, it, actor)) {
					return nil
				}
				return fail(CodeForbidden, "only the release sign-off owner or an instance operator can finish release of %s by hand", itemID)
			}
			if canActAsItemOwner(s, e.cfg, it, actor) || recordedDistinctApprover(it, actor) {
				return nil
			}
			return fail(CodeForbidden, "only the item owner, named approver or an instance operator can finish release of %s by hand", itemID)
		},
		matchRetry: func(events []Event, actor string) bool {
			return matchesCommandEvent(events, actor, eventTypes, match)
		},
	}
	res, err := e.executeChecked(ctx, actor, requestID, check, func(d *decider) error {
		it := d.s.Items[itemID]
		if expected != nil {
			wait := d.s.releaseWait(it)
			if wait == nil || wait.Ref() != *expected {
				return fail(CodeConflict, "the release wait for %s changed", itemID)
			}
		}
		if pending := d.s.pendingSliceReleases(it); len(pending) > 0 && (it.Status == ItemExecuting || it.Status == ItemReleasing) {
			return fail(CodeConflict, "item %s waits on the release of slice %s", it.ID, pending[0].ID)
		}
		if (it.Status == ItemExecuting || it.Status == ItemDone) && !it.needsRelease() {
			return fail(CodeConflict, "item %s is at tier %d, so it has no release: it is done when its last slice merges (it is %s)", it.ID, it.ConfirmedTier, it.Status)
		}
		if it.Status != ItemReleasing {
			return fail(CodeConflict, "item %s is %s, not releasing", it.ID, it.Status)
		}
		for _, sl := range d.s.itemSlices(it.ID) {
			if sl.Status != SliceMerged && sl.Status != SliceDropped {
				return fail(CodeConflict, "slice %s of item %s has not merged", sl.ID, it.ID)
			}
		}
		if it.ReleaseRunID != "" {
			d.emit(EvRunClosed, runClosed{RunID: it.ReleaseRunID, Reason: CloseSuperseded})
		}
		d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", "release finished by hand")
		d.finishRelease(it, "", "", expected)
		return nil
	})
	if expected == nil {
		return res, err
	}
	return checkConditionReplay(res, err, actor, requestID, eventTypes, match)
}

func (d *decider) fillReleaseSlot(ws string) {
	d.fillReleaseSlots(ws, d.s.Workstreams[ws].Limits().Release-d.s.StageUsage(ws).Release+1)
}

func (d *decider) fillReleaseSlots(ws string, free int) {
	if d.holdRelease || free <= 0 {
		return
	}
	var waiting []*Item
	for _, w := range d.s.Items {
		if w.Workstream == ws && (w.Status == ItemAwaitingRelease || d.wantsReleaseSlot(w)) {
			waiting = append(waiting, w)
		}
	}
	for _, item := range takeReleaseSlots(waiting, free) {
		d.takeReleaseSlot(item)
	}
}

func (d *decider) takeReleaseSlot(it *Item) {
	if it.Status == ItemAwaitingRelease {
		d.emit(EvReleaseSlotTaken, itemRef{ItemID: it.ID})
		return
	}
	if d.heldReleaseSlots == nil {
		d.heldReleaseSlots = map[string]bool{}
	}
	d.heldReleaseSlots[it.ID] = true
	d.emit(EvReleaseSlotHeld, itemRef{ItemID: it.ID})
}

func takeReleaseSlots(waiting []*Item, free int) []*Item {
	if free <= 0 {
		return nil
	}
	sort.Slice(waiting, func(i, j int) bool {
		if waiting[i].Rank != waiting[j].Rank {
			return waiting[i].Rank < waiting[j].Rank
		}
		return waiting[i].ID < waiting[j].ID
	})
	return waiting[:min(free, len(waiting))]
}

func (d *decider) approve(sl *Slice, headSHA, by string, kinds ...string) bool {
	kind := ""
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	d.closeReviewAsks(sl.ID, "PR approved")
	allApproved := true
	for _, sib := range d.s.itemSlices(sl.ItemID) {
		if sib.ID != sl.ID && sib.Status != SliceApproved && sib.Status != SliceMerged && sib.Status != SliceDropped {
			allApproved = false
		}
	}
	it := d.s.Items[sl.ItemID]
	switch {
	case it.Status == ItemReleasing:
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind})
	case it.Status == ItemAwaitingRelease:
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind, KeepsReview: true})
	case !allApproved:
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind})
		if d.mergeNeedsReleaseSlot(sl, it) {
			d.holdReleaseSlot(it)
		}
	case !d.releaseRequired(it):
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind, KeepsReview: true})
		if d.mergeNeedsReleaseSlot(sl, it) {
			d.holdReleaseSlot(it)
		}
	case d.holdsReleaseSlot(it):
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind, KeepsReview: true})
		d.emit(EvReleaseSlotTaken, itemRef{ItemID: sl.ItemID})
		return true
	case d.s.StageUsage(sl.Workstream).Release < d.s.Workstreams[sl.Workstream].Limits().Release:
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind, KeepsReview: true})
		d.emit(EvReleaseSlotTaken, itemRef{ItemID: sl.ItemID})
		return true
	default:
		d.emit(EvPRApproved, prApproved{SliceID: sl.ID, HeadSHA: headSHA, By: by, Kind: kind, KeepsReview: true})
		d.emit(EvItemAwaitsRelease, itemRef{ItemID: sl.ItemID})
		return true
	}
	return false
}

func (d *decider) tick() {
	for _, sl := range sortedSlices(d.s) {
		if ask := sl.TriageAsk; ask != nil && !ask.Closed && ((sl.Status != SliceApproved && sl.Status != SlicePROpen) || !sl.MatchesPR(ask.Repo, ask.Number) || sl.PR.HeadSHA != ask.HeadSHA) {
			d.closeTriageAsk(sl, "review triage target changed")
		}
	}
	for _, sl := range sortedSlices(d.s) {
		if sl.MergeHold != nil || sl.mergeHoldHandoff != nil {
			if item := d.s.Items[sl.ItemID]; sl.Status == SliceMerged || sl.Status == SliceDropped || item.Status == ItemDone || item.Status == ItemDropped {
				d.liftMergeHold(sl, false, "held PR is terminal")
				continue
			}
		}
		hold := sl.MergeHold
		if hold == nil && sl.mergeHoldPending() {
			hold = sl.mergeHoldHandoff
		}
		if hold != nil {
			cap := hold.HeldAt.Add(d.s.Workstreams[sl.Workstream].MergeSettings().HoldTimeoutDuration())
			if !d.now.Before(hold.ExpiresAt) || !d.now.Before(cap) {
				d.liftMergeHold(sl, true, "merge hold timed out")
			}
		}
	}
	parked := map[string]bool{}
	parkItem := func(it *Item) {
		if !parked[it.ID] && !d.remoteHoldPending(Subject{Kind: SubjectItem, ID: it.ID}) {
			parked[it.ID] = true
			d.closeOpenFlags(Subject{Kind: SubjectItem, ID: it.ID}, "", itemParkedAnswer)
			d.emit(EvItemParked, itemRef{ItemID: it.ID})
		}
	}
	parkAmend := func(it *Item, reason string) {
		if !parked[it.ID] && !d.remoteHoldPending(Subject{Kind: SubjectItem, ID: it.ID}) {
			parked[it.ID] = true
			d.closeAmendAsks(it, "closed: the amend was parked")
			d.emit(EvAmendParked, amendConfirmation{ItemID: it.ID, Reason: reason})
		}
	}
	park := func(sl *Slice) {
		if !parked[sl.ID] && !d.remoteHoldPending(Subject{Kind: SubjectSlice, ID: sl.ID}) {
			parked[sl.ID] = true
			d.closeReviewAsks(sl.ID, "slice parked")
			d.closeReplyAsks(sl.ID, "slice parked")
			d.cancelAutoMergeHold(sl, "slice parked")
			if sl.keptApproval.Standing {
				d.withdrawApproval(sl, sl.PR.HeadSHA)
			}
			d.closeTriageAsk(sl, "slice parked")
			d.emit(EvSliceParked, sliceRef{SliceID: sl.ID})
			d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, "slice parked")
		}
	}
	runs := sortedRuns(d.s)
	for _, r := range runs {
		if r.Closed || d.now.Before(r.LeaseUntil) {
			continue
		}
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseLeaseExpired, Note: r.remoteTaskNote("lease expired")})
		if r.Stage == "release" {
			continue
		}
		if r.Stage == "plan" {
			if !d.now.Before(r.LeaseUntil.Add(d.cfg.StallTimeout)) {
				it := d.s.Items[r.ItemID]
				if it.Amend == nil {
					parkItem(it)
				} else if len(d.s.amendAsks(it)) == 0 {
					parkAmend(it, "the amend run stalled")
				}
			}
			continue
		}
		if !d.now.Before(r.LeaseUntil.Add(d.cfg.StallTimeout)) {
			park(d.s.Slices[r.SliceID])
		}
	}
	for _, sl := range sortedSlices(d.s) {
		if sl.Status == SliceStalled && !d.now.Before(sl.StalledAt.Add(d.cfg.StallTimeout)) {
			park(sl)
		}
	}
	var stalledItems []*Item
	for _, it := range d.s.Items {
		if it.PlanRunID != "" || it.PlanStalledAt.IsZero() || d.now.Before(it.PlanStalledAt.Add(d.cfg.StallTimeout)) {
			continue
		}
		if (it.Status == ItemPlanning && len(it.Proposal) == 0 && len(d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})) == 0) ||
			(it.Status == ItemExecuting && it.Amend != nil && it.Amend.Phase == "queued" && len(d.s.amendAsks(it)) == 0) {
			stalledItems = append(stalledItems, it)
		}
	}
	sort.Slice(stalledItems, func(i, j int) bool { return stalledItems[i].ID < stalledItems[j].ID })
	for _, it := range stalledItems {
		if it.Amend != nil {
			parkAmend(it, "the amend run stalled")
		} else {
			parkItem(it)
		}
	}
	for _, f := range sortedFlags(d.s) {
		if !f.Closed && f.Ask == AskReply {
			sl := d.s.Slices[f.Subject.ID]
			if sl == nil || sl.Status != SlicePROpen || sl.ReviewHold == nil {
				d.closeReplyAsks(f.Subject.ID, "slice left pr_open")
			} else if d.s.Workstreams[sl.Workstream].ReviewSettings().HoldAskAfterSeconds == 0 {
				d.closeReplyAsks(sl.ID, holdAsksTurnedOff)
			}
		}
		if d.closedFlags[f.ID] || !f.answerTimedOut(d.now) {
			continue
		}
		d.markClosed(f.ID)
		d.emit(EvFlagTimedOut, flagRef{FlagID: f.ID})
		switch f.Subject.Kind {
		case SubjectSlice:
			if sl := d.s.Slices[f.Subject.ID]; sl != nil && sl.Status == SliceFlagged {
				park(sl)
			}
		case SubjectItem:
			it := d.s.Items[f.Subject.ID]
			if it != nil && it.Status == ItemExecuting && it.Amend != nil && !it.AmendPending() && !parked[it.ID] {
				if run := d.s.Runs[it.PlanRunID]; run != nil && d.now.Before(run.LeaseUntil) {
					d.emit(EvRunClosed, runClosed{RunID: run.ID, Reason: CloseSuperseded})
				}
				parkAmend(it, "an amend ask timed out")
			} else if it != nil && it.Status == ItemPlanning && !parked[it.ID] && !d.remoteHoldPending(f.Subject) {
				parked[it.ID] = true
				d.closeOpenFlags(f.Subject, "", itemParkedAnswer)
				d.emit(EvItemParked, itemRef{ItemID: it.ID})
			}
		}
	}
	if d.holdRelease {
		return
	}
	held := map[string]int{}
	waiting := map[string][]*Item{}
	for _, it := range d.s.Items {
		if d.holdsReleaseSlot(it) {
			held[it.Workstream]++
		} else if (it.Status == ItemAwaitingRelease || d.wantsReleaseSlot(it)) && !parked[it.ID] {
			waiting[it.Workstream] = append(waiting[it.Workstream], it)
		}
	}
	for _, ws := range slices.Sorted(maps.Keys(waiting)) {
		for _, it := range takeReleaseSlots(waiting[ws], d.s.Workstreams[ws].Limits().Release-held[ws]) {
			d.takeReleaseSlot(it)
		}
	}
}

func (d *decider) raiseFlag(subject Subject, ask AskType, owner, question string) string {
	var timeout time.Time
	if ask != AskAutoMergeHold && ask != AskReview && ask != AskReply {
		timeout = d.now.Add(d.cfg.AskTimeout)
	}
	return d.raiseFlagUntil(subject, ask, owner, question, timeout)
}

func (d *decider) raiseFlagUntil(subject Subject, ask AskType, owner, question string, timeout time.Time) string {
	var revision int64
	if ask == AskMerge || ask == AskVerify {
		_, _, meta, err := d.s.criteriaTarget(subject)
		if err == nil {
			revision = meta.CriteriaRevision
		}
	}
	id := d.nextFlagID()
	d.emit(EvFlagRaised, flagRaised{CriteriaRevision: revision,
		FlagID: id, Subject: subject, Ask: ask, Question: question,
		Owner: owner, TimeoutAt: timeout,
	})
	return id
}

func (d *decider) closeOpenFlags(subject Subject, ask AskType, answer string) {
	for _, f := range d.s.openFlagsFor(subject) {
		if f.UnconfirmedRemote != nil || f.DroppedPR != nil || d.closedFlags[f.ID] || (ask != "" && f.Ask != ask) {
			continue
		}
		d.markClosed(f.ID)
		d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: answer, Resolution: flagClosedWithoutAnswer})
	}
}

func (d *decider) markClosed(flagID string) {
	if d.closedFlags == nil {
		d.closedFlags = map[string]bool{}
	}
	d.closedFlags[flagID] = true
}

func (d *decider) planningItem(itemID string) (*Item, error) {
	it := d.s.Items[itemID]
	if it == nil {
		return nil, errUnknown("item", itemID)
	}
	if it.Status != ItemPlanning {
		return nil, fail(CodeConflict, "item %s is %s, not planning", it.ID, it.Status)
	}
	return it, nil
}

func (d *decider) openRun(runID string) (*Run, error) {
	if d.runGrant.RunID != "" && d.runGrant.RunID != runID {
		return nil, fail(CodeUnauthenticated, "invalid run token for this run")
	}
	r := d.s.Runs[runID]
	if r == nil {
		return nil, errUnknown("run", runID)
	}
	if r.Closed {
		return nil, fail(CodeConflict, "run %s is closed (%s)", r.ID, r.ClosedReason)
	}
	return r, nil
}

func (d *decider) sliceWithPR(sliceID string) (*Slice, error) {
	sl := d.s.Slices[sliceID]
	if sl == nil {
		return nil, errUnknown("slice", sliceID)
	}
	if sl.Status == SliceDropped {
		return nil, fail(CodeConflict, "slice %s was dropped", sl.ID)
	}
	if sl.PR == nil {
		return nil, fail(CodeConflict, "slice %s has no PR", sl.ID)
	}
	return sl, nil
}

func sortedRuns(s *State) []*Run {
	out := make([]*Run, 0, len(s.Runs))
	for _, r := range s.Runs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedSlices(s *State) []*Slice {
	out := make([]*Slice, 0, len(s.Slices))
	for _, sl := range s.Slices {
		out = append(out, sl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedFlags(s *State) []*Flag {
	out := make([]*Flag, 0, len(s.Flags))
	for _, f := range s.Flags {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func validHeadSHA(head string) bool {
	if len(head) != 40 && len(head) != 64 {
		return false
	}
	for _, c := range head {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
