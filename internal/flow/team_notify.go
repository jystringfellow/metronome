package flow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type RegisteredPR struct {
	Repo                 string
	Number               int
	FirstSeenAt          time.Time
	EndedAt              time.Time
	EndState             string
	NoticedAt            time.Time
	Workstream           string
	ItemID               string
	SliceID              string
	SliceTitle           string
	LegacyTeam           string
	EndReachAt           time.Time
	EndDraft             bool
	Staged               bool
	endRead              bool
	endHead, endBase     string
	routed               *PRRouted
	acks                 map[string]map[stageKey]stageAck
	threads              map[string]string
	recordedMergeAt      time.Time
	recordedMergeReachAt time.Time
}

const (
	TeamStageReady       = "ready"
	TeamStageChecksGreen = "checks_green"
	TeamStageInReview    = "in_review"
	TeamStageReviewReady = "review_ready"
	TeamStageApproved    = "approved"
	TeamStageMergeReady  = "merge_ready"
	TeamStageMerged      = "merged"
	TeamStageClosed      = "closed"
)

func TeamStageRank(stage string) int {
	switch stage {
	case TeamStageReady:
		return 1
	case TeamStageChecksGreen:
		return 2
	case TeamStageInReview:
		return 3
	case TeamStageReviewReady:
		return 4
	case TeamStageApproved:
		return 5
	case TeamStageMergeReady:
		return 6
	case TeamStageMerged, TeamStageClosed:
		return 0
	default:
		return -1
	}
}

func TeamStagePerHead(stage string) bool {
	return stage == TeamStageChecksGreen || stage == TeamStageInReview || stage == TeamStageReviewReady
}

func ValidTeamStages(stages []string) bool {
	seen := map[string]bool{}
	floor := 0
	terminal := false
	for _, stage := range stages {
		rank := TeamStageRank(stage)
		if rank < 0 || seen[stage] || (rank > 0 && (terminal || rank <= floor)) {
			return false
		}
		seen[stage] = true
		floor, terminal = rank, rank == 0
	}
	return len(stages) > 0
}

func TeamStagePassed(first, reach, since time.Time) bool {
	if since.IsZero() {
		return false
	}
	if reach.IsZero() {
		reach = first
	}
	return reach.Before(since)
}

func prKey(repo string, number int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(number)
}

func TeamNoticeID(key string) string {
	return fmt.Sprintf("t-%x", sha256.Sum256([]byte(key)))
}

func (s *State) RegisteredPR(key string) (RegisteredPR, bool) {
	pr, ok := s.prRegistry[key]
	return pr, ok
}

func (s *State) registerPR(slice *Slice, at time.Time) {
	key := prKey(slice.PR.Repo, slice.PR.Number)
	pr, exists := s.prRegistry[key]
	if !exists {
		pr = RegisteredPR{Repo: strings.ToLower(slice.PR.Repo), Number: slice.PR.Number, FirstSeenAt: at}
	}
	pr.Workstream, pr.ItemID, pr.SliceID, pr.SliceTitle = slice.Workstream, slice.ItemID, slice.ID, slice.Title
	s.prRegistry[key] = pr
}

func (s *State) endRegisteredPR(end prEnded, at time.Time) {
	pr, ok := s.prRegistry[end.PR]
	if !ok || !end.changes(pr) {
		return
	}
	if pr.EndedAt.IsZero() {
		pr.EndedAt = at
	}
	if pr.EndState != end.State || !end.ReachAt.IsZero() || end.Head != "" {
		pr.EndReachAt = end.ReachAt
	}
	pr.endRead = end.Staged
	pr.endHead, pr.endBase = end.Head, end.Base
	pr.EndState, pr.EndDraft = end.State, end.Draft
	pr.Staged = pr.Staged || end.Staged
	s.prRegistry[end.PR] = pr
}

func (s *State) recordRegisteredPRMerge(key string, at, reach time.Time) {
	pr, ok := s.prRegistry[key]
	if !ok {
		return
	}
	pr.recordedMergeAt, pr.recordedMergeReachAt = at, reach
	s.prRegistry[key] = pr
	s.endRegisteredPR(prEnded{PR: key, State: TeamStageMerged, ReachAt: reach}, at)
}

func (pr RegisteredPR) withStagedEnd() RegisteredPR {
	if pr.EndState == TeamStageClosed && !pr.recordedMergeAt.IsZero() {
		pr.EndState, pr.EndReachAt, pr.EndDraft, pr.endRead = TeamStageMerged, pr.recordedMergeReachAt, false, false
		pr.endHead, pr.endBase = "", ""
	}
	return pr
}

type TeamRoute struct {
	Repo      string    `json:"repo"`
	Since     time.Time `json:"since"`
	Team      string    `json:"team,omitempty"`
	Stages    []string  `json:"stages,omitempty"`
	carryOnly bool
}

type TeamStagesPolicy struct {
	RoutePaths  bool                `json:"route_paths,omitempty"`
	Stages      []string            `json:"stages,omitempty"`
	TeamStages  map[string][]string `json:"team_stages,omitempty"`
	PerHead     bool                `json:"per_head,omitempty"`
	StagesSince time.Time           `json:"stages_since,omitzero"`
}

func (p TeamStagesPolicy) staged() bool { return p.Stages != nil }

func (p TeamStagesPolicy) valid() bool {
	if !p.staged() {
		return !p.RoutePaths && p.TeamStages == nil && !p.PerHead && p.StagesSince.IsZero()
	}
	if !ValidTeamStages(p.Stages) {
		return false
	}
	for team, stages := range p.TeamStages {
		if !ValidWorkstreamName(team) || !ValidTeamStages(stages) {
			return false
		}
	}
	return true
}

func (p TeamStagesPolicy) stagesFor(team string) []string {
	if stages, ok := p.TeamStages[team]; ok {
		return stages
	}
	return p.Stages
}

func (p TeamStagesPolicy) union() []string {
	stages := slices.Clone(p.Stages)
	for _, teamStages := range p.TeamStages {
		for _, stage := range teamStages {
			if !slices.Contains(stages, stage) {
				stages = append(stages, stage)
			}
		}
	}
	return stages
}

type PRCursor struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func comparePRCursor(left, right PRCursor) int {
	if order := cmp.Compare(left.Repo, right.Repo); order != 0 {
		return order
	}
	return cmp.Compare(left.Number, right.Number)
}

type TeamCandidate struct {
	ReadyRequires  string                    `json:"ready_requires,omitempty"`
	ApprovalChecks []string                  `json:"approval_checks,omitempty"`
	ID             string                    `json:"id"`
	PR             string                    `json:"pr"`
	Repo           string                    `json:"repo"`
	Number         int                       `json:"number"`
	FirstSeenAt    time.Time                 `json:"first_seen_at"`
	Workstream     string                    `json:"workstream"`
	ItemID         string                    `json:"item_id"`
	Ref            string                    `json:"ref"`
	ItemTitle      string                    `json:"item_title"`
	ItemOwner      string                    `json:"item_owner,omitempty"`
	SourceOwner    string                    `json:"source_owner,omitempty"`
	SliceID        string                    `json:"slice_id"`
	SliceTitle     string                    `json:"slice_title"`
	ApprovedSHA    string                    `json:"approved_sha,omitempty"`
	ApprovedAt     time.Time                 `json:"approved_at,omitzero"`
	InReviewSHA    string                    `json:"in_review_sha,omitempty"`
	InReviewAt     time.Time                 `json:"in_review_at,omitzero"`
	MergeAsk       *TeamMergeAsk             `json:"merge_ask,omitempty"`
	Current        bool                      `json:"current,omitempty"`
	SliceMerged    bool                      `json:"slice_merged,omitempty"`
	ItemDropped    bool                      `json:"item_dropped,omitempty"`
	Ended          *TeamCandidateEnd         `json:"ended,omitempty"`
	Acks           []TeamStageAck            `json:"acks,omitempty"`
	LegacyReady    bool                      `json:"legacy_ready,omitempty"`
	Routed         *PRRouted                 `json:"pr_routed,omitempty"`
	TeamAcks       map[string][]TeamStageAck `json:"team_acks,omitempty"`
	LegacyTeam     string                    `json:"legacy_team,omitempty"`
	Thread         string                    `json:"thread,omitempty"`
	TeamThreads    map[string]string         `json:"team_threads,omitempty"`
}

type TeamMergeAsk struct {
	Open     bool      `json:"open"`
	RaisedAt time.Time `json:"raised_at"`
}

type TeamCandidateEnd struct {
	State   string    `json:"state"`
	Draft   bool      `json:"draft,omitempty"`
	ReachAt time.Time `json:"reach_at,omitzero"`
}

type TeamStageAck struct {
	Stage   string `json:"stage"`
	KeyHead string `json:"key_head"`
	Head    string `json:"head"`
}

func (a TeamStageAck) Counts(perHead bool, liveHead string) bool {
	if !TeamStagePerHead(a.Stage) || !perHead {
		return true
	}
	if a.KeyHead != "" {
		return a.KeyHead == liveHead
	}
	return a.Head == liveHead
}

func (s *State) teamStageEvidence(pr RegisteredPR) TeamCandidate {
	var evidence TeamCandidate
	if sl := s.Slices[pr.SliceID]; sl != nil {
		evidence.SliceMerged = sl.Status == SliceMerged
		evidence.Current = sl.Status != SliceDropped && sl.PR != nil && prKey(sl.PR.Repo, sl.PR.Number) == prKey(pr.Repo, pr.Number)
		if evidence.Current && sl.Status == SliceApproved {
			evidence.ApprovedSHA, evidence.ApprovedAt = sl.PR.ApprovedSHA, sl.PR.ApprovedAt
		}
		if evidence.Current && sl.Status != SliceMerged && sl.Status != SlicePROpen && sl.PR.inReviewSHA != "" && sl.PR.inReviewSHA == sl.PR.HeadSHA {
			evidence.InReviewSHA, evidence.InReviewAt = sl.PR.inReviewSHA, sl.PR.inReviewAt
		}
	}
	if item := s.Items[pr.ItemID]; item != nil {
		evidence.ItemDropped = item.Status == ItemDropped
	}
	return evidence
}

func (pr RegisteredPR) teamStageFloor(team string) int {
	floor := 0
	if team != "" && pr.LegacyTeam == team {
		floor = TeamStageRank(TeamStageReady)
	}
	for key := range pr.acks[team] {
		floor = max(floor, TeamStageRank(key.Stage))
	}
	return floor
}

func (s *State) owesTeamAck(pr RegisteredPR, route TeamRoute, policy TeamStagesPolicy) bool {
	if pr.FirstSeenAt.Before(route.Since) {
		return false
	}
	if !policy.staged() {
		return pr.EndedAt.IsZero() && pr.NoticedAt.IsZero() && len(pr.acks) == 0
	}
	pr = pr.withStagedEnd()
	if policy.RoutePaths {
		return s.pathTeamCandidate(pr, policy)
	}
	evidence := s.teamStageEvidence(pr)
	floor, acks := pr.teamStageFloor(route.Team), pr.acks[route.Team]
	for _, stage := range route.Stages {
		var reach time.Time
		switch pr.EndState {
		case TeamStageMerged:
			observed := pr.EndedAt
			if !pr.recordedMergeAt.IsZero() {
				observed = pr.recordedMergeAt
			}
			if stage != TeamStageMerged || pr.EndDraft || (pr.EndReachAt.IsZero() && !policy.StagesSince.IsZero() && observed.Before(policy.StagesSince)) {
				continue
			}
			reach = pr.EndReachAt
		case TeamStageClosed:
			if stage == TeamStageClosed {
				if pr.EndDraft {
					continue
				}
				reach = pr.EndReachAt
			} else if !evidence.Current || evidence.SliceMerged || evidence.ItemDropped {
				continue
			}
		}
		known := stage == TeamStageReady || !reach.IsZero() || (stage == pr.EndState && pr.endRead)
		if stage == TeamStageApproved && !evidence.ApprovedAt.IsZero() {
			reach, known = evidence.ApprovedAt, true
		}
		if stage == TeamStageInReview && !evidence.InReviewAt.IsZero() {
			reach, known = evidence.InReviewAt, true
		}
		if known && TeamStagePassed(pr.FirstSeenAt, reach, policy.StagesSince) {
			continue
		}
		rank := TeamStageRank(stage)
		if rank > 0 {
			if rank > floor || (rank == floor && TeamStagePerHead(stage) && policy.PerHead) {
				return true
			}
			continue
		}
		if _, told := acks[stageKey{Stage: stage}]; !told {
			return true
		}
	}
	return pr.EndState == TeamStageClosed && s.watchClosedTeamPR(pr, route.Stages) && slices.ContainsFunc(route.Stages, func(stage string) bool {
		rank := TeamStageRank(stage)
		if stage == TeamStageReady && TeamStagePassed(pr.FirstSeenAt, time.Time{}, policy.StagesSince) {
			return false
		}
		return stage == TeamStageMerged || rank > floor || TeamStagePerHead(stage) && rank == floor && policy.PerHead
	})
}

func (s *State) watchClosedTeamPR(pr RegisteredPR, stages []string) bool {
	evidence := s.teamStageEvidence(pr)
	return evidence.Current && !evidence.SliceMerged && !evidence.ItemDropped &&
		slices.ContainsFunc(stages, func(stage string) bool { return stage != TeamStageClosed })
}

func (s *State) watchClosedPathPR(pr RegisteredPR, policy TeamStagesPolicy) bool {
	evidence := s.teamStageEvidence(pr)
	if !evidence.Current || evidence.SliceMerged || evidence.ItemDropped {
		return false
	}
	for _, team := range pr.routed.Teams {
		floor := pr.teamStageFloor(team)
		for _, stage := range policy.stagesFor(team) {
			switch stage {
			case TeamStageMerged:
				if _, told := pr.acks[team][stageKey{Stage: stage}]; !told {
					return true
				}
			case TeamStageClosed:
				continue
			default:
				if stage == TeamStageReady && TeamStagePassed(pr.FirstSeenAt, time.Time{}, policy.StagesSince) {
					continue
				}
				rank := TeamStageRank(stage)
				if rank > floor || TeamStagePerHead(stage) && rank == floor && policy.PerHead {
					return true
				}
			}
		}
	}
	return false
}

func (s *State) pathTeamCandidate(pr RegisteredPR, policy TeamStagesPolicy) bool {
	if pr.EndState == "" || pr.routed == nil || !pr.routed.Matches(pr.endHead, pr.endBase) {
		return true
	}
	if pr.EndState == TeamStageClosed && s.watchClosedPathPR(pr, policy) {
		return true
	}
	if pr.EndDraft || TeamStagePassed(pr.FirstSeenAt, pr.EndReachAt, policy.StagesSince) {
		return false
	}
	for _, team := range pr.routed.Teams {
		if _, told := pr.acks[team][stageKey{Stage: pr.EndState}]; !told && slices.Contains(policy.stagesFor(team), pr.EndState) {
			return true
		}
	}
	return false
}

type TeamCandidates struct {
	Candidates []TeamCandidate `json:"candidates"`
	Next       *PRCursor       `json:"next,omitempty"`
	Exhausted  bool            `json:"exhausted"`
}

func validTeamPRKey(key string) bool {
	if key != strings.ToLower(key) || !prPattern.MatchString(key) {
		return false
	}
	repo, number, _ := strings.Cut(key, "#")
	_, err := strconv.Atoi(number)
	return err == nil && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func validTeamRepo(repo string) bool {
	return validTeamPRKey(repo + "#1")
}

type TeamRepos struct {
	Repos      []string            `json:"repos"`
	Next       *string             `json:"next,omitempty"`
	Exhausted  bool                `json:"exhausted"`
	Carry      []string            `json:"carry,omitempty"`
	Unroutable *TeamUnroutablePage `json:"unroutable,omitempty"`
}

const TeamNotifyUnroutablePreviewLimit = 20

type UnroutablePR struct {
	PR     string `json:"pr"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	Reason string `json:"reason"`
}

type TeamUnroutablePage struct {
	Count     int            `json:"count"`
	PRs       []UnroutablePR `json:"prs"`
	Next      *PRCursor      `json:"next,omitempty"`
	Exhausted bool           `json:"exhausted"`
}

func (e *Engine) TeamNotifyUnroutable(since time.Time, workstreams []string, after *PRCursor, limit int) (TeamUnroutablePage, error) {
	if limit < 1 || limit > 100 || after != nil && (!validTeamRepo(after.Repo) || after.Number < 1) {
		return TeamUnroutablePage{}, fail(CodeInvalid, "invalid unroutable page query")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamUnroutablePage{}, err
	}
	var result TeamUnroutablePage
	e.View(func(s *State) { result = s.teamNotifyUnroutable(since, scope, after, limit, NotifyRecordBudget) })
	return result, nil
}

func (s *State) teamNotifyUnroutable(since time.Time, scope map[string]bool, after *PRCursor, limit, budget int) TeamUnroutablePage {
	type entry struct {
		cursor PRCursor
		value  UnroutablePR
	}
	result := TeamUnroutablePage{PRs: []UnroutablePR{}, Exhausted: true}
	var entries []entry
	for key, pr := range s.prRegistry {
		if pr.routed == nil || pr.routed.Unroutable == nil || pr.withStagedEnd().EndState != "" || pr.FirstSeenAt.Before(since) || !inTeamScope(pr, scope) {
			continue
		}
		result.Count++
		cursor := PRCursor{Repo: pr.Repo, Number: pr.Number}
		if after != nil && comparePRCursor(cursor, *after) <= 0 {
			continue
		}
		entries = append(entries, entry{cursor, UnroutablePR{PR: key, Head: pr.routed.Head, Base: pr.routed.Base, Reason: pr.routed.Unroutable.Reason}})
	}
	slices.SortFunc(entries, func(left, right entry) int { return comparePRCursor(left.cursor, right.cursor) })
	for _, row := range entries {
		if len(result.PRs) == limit {
			result.Exhausted = false
			break
		}
		trial := result
		trial.PRs = append(trial.PRs, row.value)
		trial.Next = &row.cursor
		trial.Exhausted = false
		encoded, _ := json.Marshal(trial)
		if len(encoded) > budget {
			result.Exhausted = false
			break
		}
		result.PRs, result.Next = trial.PRs, trial.Next
	}
	if result.Exhausted {
		result.Next = nil
	}
	return result
}

func teamScope(workstreams []string) (map[string]bool, error) {
	if len(workstreams) == 0 {
		return nil, nil
	}
	scope := make(map[string]bool, len(workstreams))
	for _, name := range workstreams {
		if !ValidWorkstreamName(name) || scope[name] {
			return nil, fail(CodeInvalid, "invalid or duplicate team workstream")
		}
		scope[name] = true
	}
	return scope, nil
}

func inTeamScope(pr RegisteredPR, scope map[string]bool) bool {
	return scope == nil || scope[pr.Workstream]
}

func (e *Engine) TeamNotifyRepos(since time.Time, after string, carry, workstreams []string, limit int, policy TeamStagesPolicy) (TeamRepos, error) {
	if since.IsZero() || (after != "" && !validTeamRepo(after)) || len(carry) > 100 || limit < 1 || limit > 200 || !policy.valid() {
		return TeamRepos{}, fail(CodeInvalid, "repos requires a since timestamp, a valid optional repo cursor, at most 100 carry keys and a limit of 1 to 200")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamRepos{}, err
	}
	var result TeamRepos
	e.View(func(s *State) { result = s.teamNotifyRepos(since, after, carry, scope, limit, policy) })
	return result, nil
}

func (s *State) teamNotifyRepos(since time.Time, after string, carry []string, scope map[string]bool, limit int, policy TeamStagesPolicy) TeamRepos {
	seen := map[string]bool{}
	result := TeamRepos{Repos: []string{}, Exhausted: true}
	route := TeamRoute{Since: since, Stages: policy.union()}
	for _, pr := range s.prRegistry {
		if pr.Repo > after && !seen[pr.Repo] && inTeamScope(pr, scope) && s.owesTeamAck(pr, route, policy) {
			seen[pr.Repo] = true
			result.Repos = append(result.Repos, pr.Repo)
		}
	}
	slices.Sort(result.Repos)
	if len(result.Repos) > limit {
		result.Repos = result.Repos[:limit]
		result.Next = &result.Repos[limit-1]
		result.Exhausted = false
	}
	seenCarry := make(map[string]bool, len(carry))
	carryRoute := TeamRoute{Stages: route.Stages}
	if policy.RoutePaths {
		carryRoute.Since = since
	}
	for _, key := range carry {
		if pr, ok := s.prRegistry[key]; ok && !seenCarry[key] && inTeamScope(pr, scope) && s.owesTeamAck(pr, carryRoute, policy) {
			seenCarry[key] = true
			result.Carry = append(result.Carry, key)
		}
	}
	if policy.RoutePaths {
		encoded, _ := json.Marshal(result)
		preview := s.teamNotifyUnroutable(since, scope, nil, TeamNotifyUnroutablePreviewLimit, NotifyRecordBudget-len(encoded)-len(`,"unroutable":`))
		result.Unroutable = &preview
	}
	return result
}

func (e *Engine) TeamNotifyCandidates(routes []TeamRoute, after *PRCursor, carry, workstreams []string, limit int, policy TeamStagesPolicy) (TeamCandidates, error) {
	if len(routes) < 1 || len(routes) > 1000 || len(carry) > 100 || limit < 1 || limit > 100 || !policy.valid() || policy.RoutePaths {
		return TeamCandidates{}, fail(CodeInvalid, "candidates requires 1 to 1000 routes, at most 100 carry keys and a limit of 1 to 100")
	}
	if after != nil && (!validTeamRepo(after.Repo) || after.Number < 1) {
		return TeamCandidates{}, fail(CodeInvalid, "invalid PR cursor")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamCandidates{}, err
	}
	routed := make(map[string]TeamRoute, len(routes))
	for _, route := range routes {
		if !validTeamRepo(route.Repo) || route.Since.IsZero() || !routed[route.Repo].Since.IsZero() {
			return TeamCandidates{}, fail(CodeInvalid, "invalid or duplicate team route")
		}
		if policy.staged() {
			if !ValidWorkstreamName(route.Team) || !ValidTeamStages(route.Stages) {
				return TeamCandidates{}, fail(CodeInvalid, "staged routes require a valid team and stages")
			}
		} else if route.Team != "" || route.Stages != nil {
			return TeamCandidates{}, fail(CodeInvalid, "team and stages require staged mode")
		}
		routed[route.Repo] = route
	}
	var result TeamCandidates
	e.View(func(s *State) { result = s.teamNotifyCandidates(routed, after, carry, scope, limit, policy) })
	return result, nil
}

func (e *Engine) TeamNotifyPathCandidates(repos, carryRepos []string, since time.Time, after *PRCursor, carry, workstreams []string, limit int, policy TeamStagesPolicy) (TeamCandidates, error) {
	if repos == nil || len(repos) > 200 || len(carryRepos) > 100 || since.IsZero() || len(carry) > 100 || limit < 1 || limit > 100 || !policy.RoutePaths || !policy.valid() ||
		after != nil && (!validTeamRepo(after.Repo) || after.Number < 1) {
		return TeamCandidates{}, fail(CodeInvalid, "invalid path candidates request")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamCandidates{}, err
	}
	routes := make(map[string]TeamRoute, len(repos)+len(carryRepos))
	for _, repo := range repos {
		if !validTeamRepo(repo) || !routes[repo].Since.IsZero() {
			return TeamCandidates{}, fail(CodeInvalid, "invalid or duplicate candidate repo")
		}
		routes[repo] = TeamRoute{Since: since}
	}
	for _, repo := range carryRepos {
		if !validTeamRepo(repo) || !routes[repo].Since.IsZero() {
			return TeamCandidates{}, fail(CodeInvalid, "invalid or duplicate carry repo")
		}
		routes[repo] = TeamRoute{Since: since, carryOnly: true}
	}
	var result TeamCandidates
	e.View(func(s *State) { result = s.teamNotifyCandidates(routes, after, carry, scope, limit, policy) })
	return result, nil
}

func (s *State) teamNotifyCandidates(routes map[string]TeamRoute, after *PRCursor, carry []string, scope map[string]bool, limit int, policy TeamStagesPolicy) TeamCandidates {
	result := TeamCandidates{Candidates: []TeamCandidate{}}
	eligible := func(pr RegisteredPR) bool {
		route, routed := routes[pr.Repo]
		return routed && inTeamScope(pr, scope) && s.owesTeamAck(pr, route, policy)
	}
	seen := make(map[string]bool, len(carry))
	const envelope = len(`{"candidates":[],"exhausted":false}`) + 1
	used := envelope
	cursorBytes := 0
	add := func(key string, pr RegisteredPR, fresh bool) bool {
		var candidate TeamCandidate
		if policy.staged() {
			pr = pr.withStagedEnd()
			candidate = s.teamStageEvidence(pr)
			if candidate.Current {
				if ask := s.lastAsk(pr.SliceID, AskMerge); ask != nil {
					candidate.MergeAsk = &TeamMergeAsk{Open: !ask.Closed, RaisedAt: ask.RaisedAt}
				}
			}
			if policy.RoutePaths {
				if pr.routed != nil {
					marker := *pr.routed
					marker.Teams = slices.Clone(marker.Teams)
					if marker.Unroutable != nil {
						marker.Unroutable = new(*marker.Unroutable)
					}
					candidate.Routed = &marker
				}
				candidate.LegacyTeam = pr.LegacyTeam
				candidate.TeamThreads = maps.Clone(pr.threads)
				candidate.TeamAcks = make(map[string][]TeamStageAck, len(pr.acks))
				for team, acks := range pr.acks {
					candidate.TeamAcks[team] = teamStageAcks(acks)
				}
			} else {
				team := routes[pr.Repo].Team
				candidate.Thread = pr.threads[team]
				candidate.LegacyReady = pr.LegacyTeam == team
				candidate.Acks = teamStageAcks(pr.acks[team])
			}
			if pr.EndState != "" {
				candidate.Ended = &TeamCandidateEnd{State: pr.EndState, Draft: pr.EndDraft, ReachAt: pr.EndReachAt}
			}
		}
		candidate.ID, candidate.PR, candidate.Repo, candidate.Number = TeamNoticeID(key), key, pr.Repo, pr.Number
		candidate.FirstSeenAt, candidate.Workstream, candidate.ItemID = pr.FirstSeenAt, pr.Workstream, pr.ItemID
		if ws := s.Workstreams[pr.Workstream]; ws != nil {
			settings := ws.ReviewSettings()
			if policy := settings.ReadyRequires; policy != ReadyRequiresChecks {
				candidate.ReadyRequires = policy
			}
			candidate.ApprovalChecks = settings.ApprovalChecks
		}
		candidate.SliceID, candidate.SliceTitle = pr.SliceID, pr.SliceTitle
		if item := s.Items[pr.ItemID]; item != nil {
			candidate.Ref, candidate.ItemTitle = item.Ref, item.Title
			candidate.ItemOwner, candidate.SourceOwner = item.Owner, item.SourceOwner
		}
		data, err := json.Marshal(candidate)
		next := PRCursor{Repo: pr.Repo, Number: pr.Number}
		nextBytes := cursorBytes
		if fresh {
			encoded, _ := json.Marshal(next)
			nextBytes = len(`,"next":`) + len(encoded)
		}
		oversized := err != nil || envelope+len(data)+1+nextBytes > NotifyRecordBudget
		if oversized {
			if fresh && envelope+nextBytes <= NotifyRecordBudget {
				if used+nextBytes > NotifyRecordBudget {
					return false
				}
				result.Next, cursorBytes = &next, nextBytes
			}
			return true
		}
		if len(result.Candidates) == limit || used+len(data)+1+nextBytes > NotifyRecordBudget {
			return false
		}
		if fresh {
			result.Next, cursorBytes = &next, nextBytes
		}
		used += len(data) + 1
		result.Candidates = append(result.Candidates, candidate)
		seen[key] = true
		return true
	}
	for _, key := range carry {
		pr, ok := s.prRegistry[key]
		if !ok || seen[key] {
			continue
		}
		if eligible(pr) && !add(key, pr, false) {
			return result
		}
	}
	var fresh []PRCursor
	for key, pr := range s.prRegistry {
		position := PRCursor{Repo: pr.Repo, Number: pr.Number}
		if !seen[key] && !routes[pr.Repo].carryOnly && eligible(pr) && (after == nil || comparePRCursor(position, *after) > 0) {
			fresh = append(fresh, position)
		}
	}
	slices.SortFunc(fresh, comparePRCursor)
	for _, position := range fresh {
		key := prKey(position.Repo, position.Number)
		if !add(key, s.prRegistry[key], true) {
			return result
		}
	}
	result.Exhausted = true
	return result
}

func teamStageAcks(acks map[stageKey]stageAck) []TeamStageAck {
	var result []TeamStageAck
	for key, ack := range acks {
		result = append(result, TeamStageAck{Stage: key.Stage, KeyHead: key.Head, Head: ack.Head})
	}
	slices.SortFunc(result, func(left, right TeamStageAck) int {
		if order := cmp.Compare(left.Stage, right.Stage); order != 0 {
			return order
		}
		return cmp.Compare(left.KeyHead, right.KeyHead)
	})
	return result
}

type prEnded struct {
	PR      string    `json:"pr"`
	State   string    `json:"state"`
	Staged  bool      `json:"staged,omitempty"`
	Draft   bool      `json:"draft,omitempty"`
	ReachAt time.Time `json:"reach_at,omitzero"`
	Head    string    `json:"head,omitempty"`
	Base    string    `json:"base,omitempty"`
}

type TeamNotice struct {
	PR   string `json:"pr"`
	Team string `json:"team"`
}

type prNoticesRecorded struct {
	Notices []TeamNotice `json:"notices"`
}

type TeamStageNotice struct {
	TeamNotice
	TeamStageAck
	Thread string `json:"thread,omitempty"`
}

func (notice *TeamStageNotice) UnmarshalJSON(data []byte) error {
	type wire TeamStageNotice
	value := struct {
		*wire
		KeyHead *string         `json:"key_head"`
		Thread  json.RawMessage `json:"thread"`
	}{wire: (*wire)(notice)}
	if err := decodeTeamEvent(data, &value); err != nil {
		return err
	}
	if value.KeyHead == nil {
		return fmt.Errorf("stage receipt requires key_head")
	}
	notice.KeyHead = *value.KeyHead
	notice.Thread = ""
	if value.Thread != nil {
		var ok bool
		if notice.Thread, ok = DecodeTeamThread(value.Thread); !ok {
			return fmt.Errorf("invalid team thread")
		}
	}
	return nil
}

func ValidTeamThread(thread string) bool {
	return len(thread) > 0 && len(thread) <= 512 && utf8.ValidString(thread) && strings.IndexFunc(thread, unicode.IsControl) < 0
}

func DecodeTeamThread(raw json.RawMessage) (string, bool) {
	thread, ok := decodeTeamText(raw)
	return thread, ok && ValidTeamThread(thread)
}

const MaxTeamNoticeState = 256 * 1024

func ValidTeamNoticeState(state string) bool {
	return len(state) <= MaxTeamNoticeState && utf8.ValidString(state) && !strings.ContainsRune(state, 0)
}

func DecodeTeamNoticeState(raw json.RawMessage) (string, bool) {
	state, ok := decodeTeamText(raw)
	return state, ok && ValidTeamNoticeState(state)
}

func decodeTeamText(raw json.RawMessage) (string, bool) {
	var thread string
	if !utf8.Valid(raw) || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &thread) != nil {
		return "", false
	}
	if replacements := strings.Count(thread, "\uFFFD"); replacements > 0 {
		explicit := bytes.Count(raw, []byte("\uFFFD"))
		for offset := 0; offset < len(raw); offset++ {
			if raw[offset] == '\\' {
				offset++
				if offset+5 <= len(raw) && bytes.EqualFold(raw[offset:offset+5], []byte("ufffd")) {
					explicit++
				}
			}
		}
		if replacements != explicit {
			return "", false
		}
	}
	return thread, true
}

type stageKey struct{ Stage, Head string }

type stageAck struct {
	Head string
	At   time.Time
}

type prStageNoticesRecorded struct {
	Notices []TeamStageNotice `json:"notices"`
}

type prReopened struct {
	PR string `json:"pr"`
}

func validPREnd(state string) bool {
	return state == "closed" || state == "merged"
}

func (e *Engine) RecordPREnded(ctx context.Context, actor, key, state string, staged, draft bool, reach time.Time) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		key = d.s.canonicalLowerRef(key)

		end := prEnded{PR: key, State: state, Staged: staged, Draft: draft, ReachAt: reach}
		if !end.valid() {
			return fail(CodeInvalid, "invalid PR identity or end state")
		}
		pr, ok := d.s.prRegistry[key]
		if !ok {
			return fail(CodeNotFound, "unknown PR identity")
		}
		if (staged || pr.EndedAt.IsZero()) && end.changes(pr) {
			d.emit(EvPREnded, end)
		}
		return nil
	})
}

func (e *Engine) RecordTeamNotices(ctx context.Context, actor string, notices []TeamNotice, state *string) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		notices = slices.Clone(notices)
		for i := range notices {
			notices[i].PR = d.s.canonicalLowerRef(notices[i].PR)
		}

		if state != nil && !ValidTeamNoticeState(*state) {
			return fail(CodeInvalid, "invalid team notice state")
		}
		if len(notices) < 1 || len(notices) > 100 {
			return fail(CodeInvalid, "record requires 1 to 100 PR notices")
		}
		event := prNoticesRecorded{}
		seen := make(map[string]bool, len(notices))
		for _, notice := range notices {
			pr, ok := d.s.prRegistry[notice.PR]
			if !ok || !validTeamPRKey(notice.PR) || !ValidWorkstreamName(notice.Team) {
				return fail(CodeInvalid, "invalid PR notice identity or team")
			}
			if !seen[notice.PR] && pr.NoticedAt.IsZero() && pr.EndedAt.IsZero() && len(pr.acks) == 0 {
				seen[notice.PR] = true
				event.Notices = append(event.Notices, notice)
			}
		}
		if len(event.Notices) > 0 {
			d.emit(EvPRNoticesRecorded, event)
		}
		d.updateTeamNoticeState(state)
		return nil
	})
}

func (end prEnded) valid() bool {
	return validTeamPRKey(end.PR) && validPREnd(end.State) && (end.Staged || !end.Draft && end.ReachAt.IsZero()) && (!end.Draft || end.State == TeamStageClosed) &&
		(end.Head == "" && end.Base == "" || end.Staged && ValidTeamNoticeHead(end.Head) && ValidTeamNoticeHead(end.Base))
}

func (end prEnded) changes(pr RegisteredPR) bool {
	return pr.EndedAt.IsZero() ||
		pr.EndState == TeamStageClosed && end.State == TeamStageMerged && (end.Staged || pr.Staged) ||
		end.Staged && end.State == pr.EndState &&
			(!pr.endRead || pr.EndDraft != end.Draft || pr.EndReachAt.IsZero() && !end.ReachAt.IsZero() ||
				end.Head != "" && (end.Head != pr.endHead || end.Base != pr.endBase || !end.ReachAt.Equal(pr.EndReachAt)))
}

func (s *State) validStageNotice(notice TeamStageNotice) bool {
	_, exists := s.prRegistry[notice.PR]
	return exists && validTeamPRKey(notice.PR) && ValidWorkstreamName(notice.Team) && TeamStageRank(notice.Stage) >= 0 &&
		ValidTeamNoticeHead(notice.Head) && (notice.KeyHead == "" || TeamStagePerHead(notice.Stage) && notice.KeyHead == notice.Head) &&
		(notice.Thread == "" || ValidTeamThread(notice.Thread))
}

func ValidTeamNoticeHead(head string) bool { return mergeCommitSHA.MatchString(head) }

func (e *Engine) RecordStageNotices(ctx context.Context, actor string, notices []TeamStageNotice, state *string) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		notices = slices.Clone(notices)
		for i := range notices {
			notices[i].PR = d.s.canonicalLowerRef(notices[i].PR)
		}

		if state != nil && !ValidTeamNoticeState(*state) {
			return fail(CodeInvalid, "invalid team notice state")
		}
		if len(notices) < 1 || len(notices) > 100 {
			return fail(CodeInvalid, "record requires 1 to 100 PR stage notices")
		}
		event := prStageNoticesRecorded{}
		seen := map[[4]string]bool{}
		threaded := map[[2]string]bool{}
		for _, notice := range notices {
			if !d.s.validStageNotice(notice) {
				return fail(CodeInvalid, "invalid PR stage notice")
			}
			key := [4]string{notice.PR, notice.Team, notice.Stage, notice.KeyHead}
			pr := d.s.prRegistry[notice.PR]
			_, recorded := pr.acks[notice.Team][stageKey{notice.Stage, notice.KeyHead}]
			if !recorded && !seen[key] {
				seen[key] = true
				if notice.Thread != "" {
					pair := [2]string{notice.PR, notice.Team}
					if pr.threads[notice.Team] != "" || threaded[pair] {
						notice.Thread = ""
					} else {
						threaded[pair] = true
					}
				}
				event.Notices = append(event.Notices, notice)
			}
		}
		if len(event.Notices) > 0 {
			d.emit(EvPRStageNoticesRecorded, event)
		}
		d.updateTeamNoticeState(state)
		return nil
	})
}

type teamNoticeStateUpdated struct {
	State string `json:"state"`
}

func (e *Engine) TeamNoticeState() string {
	var state string
	e.View(func(s *State) { state = s.teamNoticeState })
	return state
}

func (d *decider) updateTeamNoticeState(state *string) {
	if state != nil && *state != d.s.teamNoticeState {
		d.emit(EvTeamNoticeStateUpdated, teamNoticeStateUpdated{State: *state})
	}
}

func (s *State) applyTeamNoticeStateUpdated(event Event) error {
	var payload struct {
		State json.RawMessage `json:"state"`
	}
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	state, ok := DecodeTeamNoticeState(payload.State)
	if !ok {
		return fmt.Errorf("invalid team notice state")
	}
	s.teamNoticeState = state
	return nil
}

func (e *Engine) RecordPRReopened(ctx context.Context, actor, key string) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		key = d.s.canonicalLowerRef(key)

		if !validTeamPRKey(key) {
			return fail(CodeInvalid, "invalid PR identity")
		}
		pr, exists := d.s.prRegistry[key]
		if !exists {
			return fail(CodeNotFound, "unknown PR identity")
		}
		if pr.withStagedEnd().EndState != TeamStageClosed {
			return fail(CodeConflict, "only a closed PR can be reopened")
		}
		d.emit(EvPRReopened, prReopened{PR: key})
		return nil
	})
}

func decodeTeamEvent(data json.RawMessage, payload any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected one team event payload")
	}
	return nil
}

func (s *State) applyPREnded(event Event) error {
	var payload prEnded
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	if _, ok := s.prRegistry[payload.PR]; !ok || !payload.valid() {
		return fmt.Errorf("invalid pr_ended payload")
	}
	s.endRegisteredPR(payload, event.At)
	return nil
}

func (s *State) applyPRNoticesRecorded(event Event) error {
	var payload prNoticesRecorded
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	if len(payload.Notices) < 1 || len(payload.Notices) > 100 {
		return fmt.Errorf("invalid pr_notices_recorded payload")
	}
	for _, notice := range payload.Notices {
		if _, ok := s.prRegistry[notice.PR]; !ok || !ValidWorkstreamName(notice.Team) {
			return fmt.Errorf("invalid pr_notices_recorded entry")
		}
	}
	for _, notice := range payload.Notices {
		pr := s.prRegistry[notice.PR]
		if pr.NoticedAt.IsZero() {
			pr.NoticedAt, pr.LegacyTeam = event.At, notice.Team
			s.prRegistry[notice.PR] = pr
		}
	}
	return nil
}

func (s *State) applyPRStageNoticesRecorded(event Event) error {
	var payload prStageNoticesRecorded
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	if len(payload.Notices) < 1 || len(payload.Notices) > 100 {
		return fmt.Errorf("invalid pr_stage_notices_recorded payload")
	}
	for _, notice := range payload.Notices {
		if !s.validStageNotice(notice) {
			return fmt.Errorf("invalid pr_stage_notices_recorded entry")
		}
	}
	for _, notice := range payload.Notices {
		pr := s.prRegistry[notice.PR]
		if pr.acks == nil {
			pr.acks = make(map[string]map[stageKey]stageAck)
		}
		if pr.acks[notice.Team] == nil {
			pr.acks[notice.Team] = make(map[stageKey]stageAck)
		}
		key := stageKey{notice.Stage, notice.KeyHead}
		if _, exists := pr.acks[notice.Team][key]; !exists {
			pr.acks[notice.Team][key] = stageAck{Head: notice.Head, At: event.At}
			if notice.Thread != "" && pr.threads[notice.Team] == "" {
				if pr.threads == nil {
					pr.threads = make(map[string]string)
				}
				pr.threads[notice.Team] = notice.Thread
			}
		}
		if pr.NoticedAt.IsZero() && TeamStageRank(notice.Stage) > 0 {
			pr.NoticedAt = event.At
		}
		pr.Staged = true
		s.prRegistry[notice.PR] = pr
	}
	return nil
}

func (s *State) applyPRReopened(event Event) error {
	var payload prReopened
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	pr, exists := s.prRegistry[payload.PR]
	if !exists || pr.EndState != TeamStageClosed {
		return fmt.Errorf("invalid pr_reopened payload")
	}
	pr.EndedAt, pr.EndReachAt, pr.EndState, pr.EndDraft = time.Time{}, time.Time{}, "", false
	pr.endRead = false
	pr.endHead, pr.endBase = "", ""
	pr.recordedMergeAt, pr.recordedMergeReachAt = time.Time{}, time.Time{}
	pr.Staged = true
	s.prRegistry[payload.PR] = pr
	return nil
}
