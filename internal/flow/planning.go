package flow

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

type PlanHistory struct {
	Baseline            []BaselineSlice  `json:"baseline,omitempty"`
	Decisions           []DecisionAnswer `json:"decisions,omitempty"`
	Changes             []DecisionChange `json:"changes,omitempty"`
	Affected            []int            `json:"affected,omitempty"`
	AmendReason         string           `json:"amend_reason,omitempty"`
	Handoff             *HistoryHandoff  `json:"handoff"`
	SendBackReason      string           `json:"send_back_reason,omitempty"`
	SendBackReasonStale bool             `json:"send_back_reason_stale,omitempty"`
	Reason              string           `json:"reason"`
	PreviousRun         string           `json:"previous_run"`
	Asks                []HistoryAsk     `json:"asks"`
}

func (s *State) PlanHistoryOf(runID string) (PlanHistory, bool) {
	if run := s.Runs[runID]; run != nil && run.Stage == "plan" {
		return run.PlanHistory, true
	}
	return PlanHistory{}, false
}

func (s *State) planHistory(it *Item) PlanHistory {
	h := PlanHistory{Reason: it.PlanResume, PreviousRun: it.LastPlanRunID, Asks: []HistoryAsk{}, SendBackReason: it.SendBackReason, SendBackReasonStale: it.SendBackReasonStale, Handoff: s.historyHandoff(it)}
	h.Decisions = slices.Clone(it.Decisions)
	if len(h.Decisions) == 0 {
		h.Decisions = slices.Clone(it.withdrawnDecisions)
	}
	for index := range h.Decisions {
		h.Decisions[index].Affects = slices.Clone(h.Decisions[index].Affects)
	}
	if amend := it.Amend; amend != nil {
		h.Reason, h.AmendReason = "amend", amend.Reason
		h.Baseline, h.Changes, h.Affected = s.amendBaseline(it), slices.Clone(amend.Changes), slices.Clone(amend.Affected)
	}
	flags := sortedFlags(s)
	sort.Slice(flags, func(i, j int) bool {
		left, right := flags[i], flags[j]
		if !left.RaisedAt.Equal(right.RaisedAt) {
			return left.RaisedAt.Before(right.RaisedAt)
		}
		if len(left.ID) != len(right.ID) {
			return len(left.ID) < len(right.ID)
		}
		return left.ID < right.ID
	})
	for _, f := range flags {
		if f.Subject == (Subject{Kind: SubjectItem, ID: it.ID}) && f.Outcome == "resolved" && f.Ask != AskApprove {
			h.Asks = append(h.Asks, HistoryAsk{ID: f.ID, Type: f.Ask, Question: f.Question, Answer: f.Answer, AnsweredBy: f.AnsweredBy, AnsweredAt: f.AnsweredAt.UTC()})
		}
	}
	return h
}

type itemClaimed struct {
	BundleHash string         `json:"bundle_hash,omitempty"`
	SkillPin   *SkillPin      `json:"skill_pin,omitempty"`
	Dispatcher *DispatcherRef `json:"dispatcher,omitempty"`
	TokenHash  string         `json:"token_hash,omitempty"`
	RunAs      string         `json:"run_as,omitempty"`
	AssignedTo string         `json:"assigned_to,omitempty"`
	AssignedBy string         `json:"assigned_by,omitempty"`
	Workstream string         `json:"workstream"`
	RunID      string         `json:"run_id"`
	ItemID     string         `json:"item_id"`
	SliceID    string         `json:"slice_id,omitempty"`
	RunnerID   string         `json:"runner_id"`
	LeaseUntil time.Time      `json:"lease_until"`
}

type ItemClaim struct {
	SkillPin   *SkillPin `json:"skill_pin,omitempty"`
	BundleHash string    `json:"bundle_hash,omitempty"`
	Stage      string    `json:"stage"`
	RunAs      string    `json:"run_as"`
	AssignedTo string    `json:"assigned_to"`
	AssignedBy string    `json:"assigned_by"`
	Workstream string    `json:"workstream"`
	RunID      string    `json:"run_id"`
	ItemID     string    `json:"item_id"`
	SliceID    string    `json:"slice_id,omitempty"`
	LeaseUntil time.Time `json:"lease_until"`
}

type PlanClaim = ItemClaim

func PlanClaimFrom(r Result) (PlanClaim, bool) {
	return itemClaimFrom(r, EvPlanClaimed, "plan")
}

func itemClaimFrom(r Result, eventType, stage string) (ItemClaim, bool) {
	for _, ev := range r.Events {
		if ev.Type == eventType {
			var p itemClaimed
			if json.Unmarshal(ev.Data, &p) == nil {
				if p.Workstream == "" {
					p.Workstream = DefaultWorkstream
				}
				return ItemClaim{SkillPin: p.SkillPin, BundleHash: p.BundleHash, Stage: stage, RunAs: p.RunAs, AssignedTo: p.AssignedTo, AssignedBy: p.AssignedBy, Workstream: p.Workstream, RunID: p.RunID, ItemID: p.ItemID, SliceID: p.SliceID, LeaseUntil: p.LeaseUntil.UTC()}, true
			}
		}
	}
	return ItemClaim{}, false
}

func (e *Engine) ClaimPlan(ctx context.Context, actor, requestID, runnerID, workstream, itemID string) (Result, error) {
	return e.claimPlan(ctx, actor, requestID, runnerID, workstream, itemID, false)
}

func (e *Engine) ClaimPlanAssigned(ctx context.Context, actor, requestID, runnerID, workstream, itemID string) (Result, error) {
	return e.claimPlan(ctx, actor, requestID, runnerID, workstream, itemID, true)
}

func (e *Engine) claimPlan(ctx context.Context, actor, requestID, runnerID, workstream, itemID string, assigned bool) (Result, error) {
	ctx = e.requirePermission(ctx, "claim", Subject{Kind: SubjectItem, ID: itemID}, workstream)
	return e.executeClaim(ctx, actor, requestID, workstream, EvPlanClaimed, func(d *decider) error {
		if runnerID == "" {
			return fail(CodeInvalid, "runner ID is required")
		}
		if workstream != "" && d.s.Workstreams[workstream] == nil {
			return errUnknown("workstream", workstream)
		}
		prerequisites := func(it *Item) error {
			if workstream != "" && it.Workstream != workstream {
				return fail(CodeConflict, "item %s is in workstream %s", it.ID, it.Workstream)
			}
			amend := it.Status == ItemExecuting && it.Amend != nil && it.Amend.Phase == "queued"
			if !amend && it.Status != ItemReady && it.Status != ItemPlanning {
				return fail(CodeConflict, "item %s is %s", it.ID, it.Status)
			}
			if !amend && (len(it.Proposal) > 0 || (!it.hasEarlierWork() && (it.backlogAuthored() || it.pendingImport() || len(it.PRs) > 0))) {
				return fail(CodeConflict, "item %s already has a plan or PR", it.ID)
			}
			if it.PlanRunID != "" {
				return fail(CodeConflict, "item %s has run %s", it.ID, it.PlanRunID)
			}
			asks := d.s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})
			if amend {
				asks = d.s.amendAsks(it)
			}
			if len(asks) > 0 {
				return fail(CodeConflict, "item %s waits on ask %s", it.ID, asks[0].ID)
			}
			return nil
		}
		fits := func(it *Item) error {
			if !it.HoldsPlan && d.s.StageUsage(it.Workstream).Plan >= d.s.Workstreams[it.Workstream].Limits().Plan {
				return fail(CodeNoCapacity, "Plan in workstream %s is at its limit", it.Workstream)
			}
			return nil
		}
		eligible := func(it *Item) error {
			if err := prerequisites(it); err != nil {
				return err
			}
			if message := assignmentBlock(it, runnerID, assigned); message != "" {
				return fail(CodeConflict, "%s", message)
			}
			return fits(it)
		}
		var it *Item
		if itemID != "" {
			it = d.s.Items[itemID]
			if it == nil {
				return errUnknown("item", itemID)
			}
			if err := eligible(it); err != nil {
				return err
			}
		} else {
			var candidates []*Item
			var waiting []string
			var capacity error
			for _, candidate := range d.s.Items {
				if !d.mayContribute(ctx, candidate.Workstream) {
					continue
				}
				if (candidate.Status == ItemPlanning || (candidate.Status == ItemExecuting && candidate.Amend != nil && candidate.Amend.Phase == "queued")) && (workstream == "" || candidate.Workstream == workstream) {
					if err := eligible(candidate); err == nil {
						candidates = append(candidates, candidate)
					} else if CodeOf(err) == CodeNoCapacity {
						if capacity == nil || err.Error() < capacity.Error() {
							capacity = err
						}
					} else if !assigned || assignmentBlock(candidate, runnerID, true) == "" {
						waiting = append(waiting, err.Error())
					}
				}
			}
			resumed := func(it *Item) bool { return it.LastPlanRunID != "" }
			priority := func(it *Item) int {
				if it.HoldsPlan {
					if it.Amend != nil || resumed(it) {
						return 0
					}
					return 1
				}
				if it.Amend != nil && it.Amend.Front {
					return 2
				}
				return 3
			}
			sort.Slice(candidates, func(i, j int) bool {
				left, right := candidates[i], candidates[j]
				if left.Workstream != right.Workstream {
					return left.Workstream < right.Workstream
				}
				if priority(left) != priority(right) {
					return priority(left) < priority(right)
				}
				if left.Rank != right.Rank {
					return left.Rank < right.Rank
				}
				return left.ID < right.ID
			})
			positions, indices := map[string]int{}, map[string]int{}
			for _, candidate := range candidates {
				if !d.mayContribute(ctx, candidate.Workstream) {
					continue
				}
				indices[candidate.ID] = positions[candidate.Workstream]
				positions[candidate.Workstream]++
			}
			sort.Slice(candidates, func(i, j int) bool {
				left, right := candidates[i], candidates[j]
				if priority(left) != priority(right) {
					return priority(left) < priority(right)
				}
				return crossLess(indices[left.ID], indices[right.ID], left, right, left.ID, right.ID)
			})
			if len(candidates) > 0 {
				it = candidates[0]
			} else {
				for _, candidate := range d.s.readyItemsByPriority() {
					if !d.mayContribute(ctx, candidate.Workstream) {
						continue
					}
					if prerequisites(candidate) != nil {
						continue
					}
					if message := assignmentBlock(candidate, runnerID, assigned); message != "" {
						if !assigned {
							waiting = append(waiting, message)
						}
						continue
					}
					if err := fits(candidate); err != nil {
						capacity = err
						continue
					}
					it = candidate
					break
				}
				if it == nil {
					if capacity != nil {
						return capacity
					}
					message := "no claimable planning items"
					if assigned {
						message += " assigned to runner " + runnerID
					}
					if len(waiting) > 0 {
						sort.Strings(waiting)
						message += ": " + strings.Join(waiting, "; ")
					}
					return fail(CodeNoWork, "%s", message)
				}
			}
		}
		pin, err := e.claimSkill(ctx)
		if err != nil {
			return err
		}
		if it.Status == ItemReady {
			d.emit(EvPlanStarted, itemRef{ItemID: it.ID})
			driverActor, auth, granted, selfClaim := d.actor, AuthFrom(ctx), d.runGrant.RunID != "", true
			requestVerified := it.Assignment == nil && VerifiedAuth(ctx) != nil
			if assignment := it.Assignment; assignment != nil {
				driverActor, auth, granted, selfClaim = assignment.By, nil, false, false
				if assignment.Issuer != "" && assignment.Subject != "" {
					auth = &EventAuth{Issuer: assignment.Issuer, Subject: assignment.Subject}
				}
			}
			if driver, ok := d.ownerDriver(it, driverActor, auth, granted, selfClaim, requestVerified); ok {
				d.changeOwner(it, driver, false, true)
			}
		}
		if it.Amend != nil {
			d.emit(EvAmendStarted, itemRef{ItemID: it.ID})
		}
		runID := d.nextRunID()
		runAs, assignedTo, assignedBy := d.s.claimIdentity(it)
		d.emit(EvPlanClaimed, itemClaimed{SkillPin: pin, BundleHash: claimBundleHash("plan", it.Workstream, it.ID, pin), Dispatcher: DispatcherFrom(ctx), TokenHash: d.issueRunToken(runID), RunAs: runAs, AssignedTo: assignedTo, AssignedBy: assignedBy, Workstream: it.Workstream, RunID: runID, ItemID: it.ID, RunnerID: runnerID, LeaseUntil: d.now.Add(d.cfg.Lease)})
		return nil
	})
}

var planRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type workstreamRepos struct {
	Workstream string   `json:"workstream"`
	Repos      []string `json:"repos"`
}

func NormaliseRepos(repos []string) ([]string, error) {
	var normal []string
	for _, repo := range repos {
		if !planRepoPattern.MatchString(repo) {
			return nil, fail(CodeInvalid, "invalid repo %q", repo)
		}
		repo = strings.ToLower(repo)
		if !slices.Contains(normal, repo) {
			normal = append(normal, repo)
		}
	}
	if len(normal) > 50 {
		return nil, fail(CodeInvalid, "at most 50 repositories")
	}
	sort.Strings(normal)
	return normal, nil
}

func (e *Engine) SetWorkstreamRepos(ctx context.Context, actor, requestID, workstream string, repos []string) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, _ *Workstream) error {
		repos = slices.Clone(repos)
		for i := range repos {
			repos[i] = d.s.CanonicalRepo(repos[i])
		}

		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		normal, err := NormaliseRepos(repos)
		if err != nil {
			return err
		}
		if !slices.Equal(ws.Repos, normal) {
			d.emit(EvWorkstreamReposSet, workstreamRepos{Workstream: workstream, Repos: normal})
		}
		return nil
	})
}

func (e *Engine) ProposePlanForRun(ctx context.Context, actor, requestID, runID, itemID string, specs []SliceSpec) (Result, error) {
	return e.ProposeRunPlan(ctx, actor, requestID, runID, itemID, specs, nil)
}

func (e *Engine) ProposeRunPlan(ctx context.Context, actor, requestID, runID, itemID string, specs []SliceSpec, decisions []PlanDecision) (Result, error) {
	return e.ProposeRunPlanWithConfirmation(ctx, actor, requestID, runID, itemID, specs, decisions, false)
}

func (e *Engine) ProposeRunPlanWithConfirmation(ctx context.Context, actor, requestID, runID, itemID string, specs []SliceSpec, decisions []PlanDecision, remoteTerminated bool) (Result, error) {
	ctx = e.requirePermission(ctx, "run-propose", Subject{ID: runID}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		specs = d.s.canonicalSpecs(specs)

		r, err := d.openRun(runID)
		if err != nil {
			return err
		}
		if r.Stage != "plan" {
			return fail(CodeConflict, "run %s is not a planning run", runID)
		}
		if itemID != "" && itemID != r.ItemID {
			return fail(CodeConflict, "run %s is for item %s, not %s", runID, r.ItemID, itemID)
		}
		it := d.s.Items[r.ItemID]
		if it.PlanRunID != r.ID {
			return fail(CodeConflict, "planning run %s no longer holds item %s", r.ID, it.ID)
		}
		source := proposalClaimant
		if d.runGrant.RunID == r.ID {
			source = proposalRun
		} else if d.actor != r.Claimant {
			return fail(CodeForbidden, "only run %s's claimant or its run token can propose through it", r.ID)
		}
		if it.Amend != nil && it.Amend.Phase == "running" {
			return d.proposeAmend(it, specs, decisions, it.Owner, source, r.ID, confirmedDispatcherTermination(ctx, r, remoteTerminated, true))
		}
		if _, err := d.planningItem(r.ItemID); err != nil {
			return err
		}
		if err := d.validateProposal(it, specs); err != nil {
			return err
		}
		if err := validateDecisions(decisions, len(specs)); err != nil {
			return err
		}
		allowed := d.s.Workstreams[it.Workstream].Repos
		for _, spec := range specs {
			if !planRepoPattern.MatchString(spec.Repo) || (len(allowed) > 0 && !slices.Contains(allowed, strings.ToLower(spec.Repo))) {
				return fail(CodeInvalid, "repo %q is invalid or not in allowed repos %v", spec.Repo, allowed)
			}
		}
		d.emit(EvRunClosed, runClosed{RunID: r.ID, Reason: CloseProposed, RemoteTerminated: confirmedDispatcherTermination(ctx, r, remoteTerminated, true)})
		d.proposePlan(it, specs, decisions, it.Owner, source, r.ID)
		d.applyPlanGate(it, len(specs), decisions, r.ID, source)
		return nil
	})
}
