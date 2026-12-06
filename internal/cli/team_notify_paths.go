package cli

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type teamRoutePR struct {
	PR             string   `json:"pr"`
	Repo           string   `json:"repo"`
	Number         int      `json:"number"`
	Head           string   `json:"head_sha"`
	Base           string   `json:"base_sha"`
	BaseRef        string   `json:"base_ref"`
	Workstream     string   `json:"workstream"`
	Item           string   `json:"item"`
	Ref            string   `json:"ref"`
	Owner          string   `json:"owner"`
	SourceOwner    string   `json:"source_owner"`
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"paths_truncated"`
}

type teamPathVisit struct {
	candidate flow.TeamCandidate
	pr        *github.PullRequest
	lookup    bool
}

type teamPathCarry struct {
	spill  bool
	failed map[string]int
}

func teamPathNotifyRound(cfg instance.Config, fileTeams map[string]instance.Team, policy flow.TeamStagesPolicy) func(context.Context, *app) error {
	var repoAfter string
	var cursor *flow.PRCursor
	var pending []flow.TeamStageNotice
	carry := map[string]teamPathCarry{}
	notify := cfg.TeamNotify
	floor, scope := cfg.TeamRouteFloor(), notify.Workstreams
	return func(ctx context.Context, local *app) error {
		if len(pending) > 0 {
			if err := recordPathReceipts(ctx, local, pending); err != nil {
				return err
			}
			pending = nil
			return nil
		}
		files := local.changedFiles
		if files == nil {
			files, _ = local.pullRequests.(github.ChangedFilesSource)
		}
		if local.pullRequests == nil || files == nil {
			return errTeamNotifyUnavailable
		}
		commandEnv := local.secretFileEnv(os.Environ())
		var repos flow.TeamRepos
		keys := slices.SortedFunc(maps.Keys(carry), compareTeamPRs)
		if err := local.client.Post(ctx, teamNotifyPath+"/repos", "", api.TeamNotifyReposRequest{
			Since: floor, After: repoAfter, Carry: keys, Limit: 200, Workstreams: scope, TeamStagesPolicy: policy,
		}, &repos); err != nil {
			return errTeamNotifyRepos
		}
		preview := repos.Unroutable
		supervise.ReporterFrom(ctx).TeamNotifyUnroutable(preview)
		asked := make(map[string]bool, len(repos.Repos))
		for _, repo := range repos.Repos {
			asked[repo] = true
		}
		var carryRepos []string
		for _, pr := range repos.Carry {
			repo, _, err := github.ParsePRRef(pr)
			if err == nil && !asked[repo] {
				carryRepos = append(carryRepos, repo)
				asked[repo] = true
			}
		}
		var page flow.TeamCandidates
		if err := local.client.Post(ctx, teamNotifyPath+"/candidates", "", api.TeamNotifyCandidatesRequest{
			Repos: &repos.Repos, CarryRepos: carryRepos, Since: floor, After: cursor, Carry: repos.Carry, Limit: min(notify.BatchSize(), 100), Workstreams: scope, TeamStagesPolicy: policy,
		}, &page); err != nil {
			return errTeamNotifyCandidates
		}
		nextCarry := map[string]teamPathCarry{}
		if !page.Exhausted && page.Next == nil && len(page.Candidates) > 0 {
			last := page.Candidates[len(page.Candidates)-1].PR
			if index := slices.Index(repos.Carry, last); index >= 0 {
				for _, pr := range repos.Carry[index+1:] {
					nextCarry[pr] = carry[pr]
				}
			}
		}
		visits := make([]teamPathVisit, 0, len(page.Candidates))
		input := teamRouteInput{}
		reader := newTeamReviewReader(ctx, local)
		for _, candidate := range page.Candidates {
			visit, routing, ok := readTeamPathVisit(ctx, reader, files, cfg, candidate)
			if !ok {
				continue
			}
			visits = append(visits, visit)
			if visit.lookup {
				input.PRs = append(input.PRs, routing)
			}
		}
		var prRoutes map[string]instance.PRRoute
		repoRoutes := map[string]instance.RoutedTeam{}
		if len(input.PRs) > 0 {
			input.Repos = slices.Sorted(maps.Keys(asked))
			slices.SortFunc(input.PRs, func(left, right teamRoutePR) int { return compareTeamPRs(left.PR, right.PR) })
			reported, byPR, err := runTeamRouteReport(ctx, slices.Clone(commandEnv), notify, input)
			if err != nil {
				return err
			}
			prRoutes = byPR
			for _, route := range reported {
				repoRoutes[route.Repo] = route
			}
		}
		var observations []flow.PRRouteObservation
		var batch teamNoticeBatch
		var receipts []flow.TeamStageNotice
		issued := map[string]bool{}
		for _, visit := range visits {
			obs := visit.observation()
			prior := carry[obs.PR]
			if visit.lookup {
				destinations := pathDestinations(notify, visit.candidate, prRoutes, repoRoutes, fileTeams)
				review := reader.forSnapshot()
				marker := &flow.PRRouted{PR: obs.PR, Head: obs.Head, Base: obs.Base, Teams: make([]string, 0, len(destinations))}
				marker.Unroutable = prRoutes[obs.PR].Unroutable
				obs.Routed = marker
				for _, team := range destinations {
					marker.Teams = append(marker.Teams, team.Name)
					stage := pathTeamStage(ctx, review, cfg, visit.candidate, visit.pr, team.Name)
					if stage == "" {
						continue
					}
					notice, receipt := visit.notice(local, team, stage, notify.PerHead)
					notice.Thread = visit.candidate.TeamThreads[team.Name]
					if prior.failed[notice.ID] > maxTeamCarryRounds {
						continue
					}
					if len(receipts) == min(notify.BatchSize(), 100) {
						nextCarry[obs.PR] = teamPathCarry{spill: true, failed: prior.failed}
						continue
					}
					batch.Notices = append(batch.Notices, notice)
					receipts = append(receipts, receipt)
					issued[notice.ID] = true
				}
			}
			if visit.lookup || obs.State != "open" || visit.candidate.Ended != nil {
				observations = append(observations, obs)
			}
		}
		if len(observations) > 0 && local.client.Post(ctx, teamNotifyPath+"/observe", "", api.TeamNotifyObserveRequest{Observations: observations}, nil) != nil {
			return errTeamNotifyEnded
		}
		if len(observations) > 0 {
			var refreshed flow.TeamUnroutablePage
			if err := local.client.Get(ctx, teamNotifyPath+"/unroutable?limit=20", &refreshed); err != nil {
				return errTeamNotifyRepos
			}
			preview = &refreshed
			supervise.ReporterFrom(ctx).TeamNotifyUnroutable(preview)
		}
		suffix := ""
		if preview != nil && preview.Count > 0 {
			suffix = fmt.Sprintf("; %d unroutable", preview.Count)
		}
		if page.Exhausted {
			cursor, repoAfter = nil, ""
			if !repos.Exhausted {
				repoAfter = *repos.Next
			}
		} else if page.Next != nil {
			cursor = page.Next
		}
		previousCarry := carry
		carry = nextCarry
		if len(issued) == 0 {
			if len(visits) == 0 && len(page.Candidates) > 0 {
				return errTeamNotifyReads
			}
			supervise.ReporterFrom(ctx).Summarize("no PRs to tell" + suffix)
			return nil
		}
		state, stateErr, deliveryErr := deliverTeamNotices(ctx, local, commandEnv, notify, batch, issued, receipts)
		if deliveryErr != nil {
			updated := map[string]bool{}
			for _, notice := range batch.Notices {
				retry := carry[notice.PR]
				if !updated[notice.PR] {
					retry.failed = maps.Clone(previousCarry[notice.PR].failed)
					if retry.failed == nil {
						retry.failed = map[string]int{}
					}
					updated[notice.PR] = true
				}
				retry.failed[notice.ID]++
				carry[notice.PR] = retry
			}
			for pr := range updated {
				retry := carry[pr]
				if !retry.spill && !slices.ContainsFunc(batch.Notices, func(notice teamNoticeInput) bool {
					return notice.PR == pr && retry.failed[notice.ID] <= maxTeamCarryRounds
				}) {
					delete(carry, pr)
				}
			}
			return deliveryErr
		}
		if err := recordPathReceipts(ctx, local, receipts, state); err != nil {
			pending = receipts
			return joinTeamErrors(err, stateErr)
		}
		supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("told %d team notice(s)", len(receipts)) + suffix)
		return stateErr
	}
}

func compareTeamPRs(left, right string) int {
	leftRepo, leftNumber, _ := strings.Cut(left, "#")
	rightRepo, rightNumber, _ := strings.Cut(right, "#")
	if order := cmp.Compare(leftRepo, rightRepo); order != 0 {
		return order
	}
	leftIndex, _ := strconv.Atoi(leftNumber)
	rightIndex, _ := strconv.Atoi(rightNumber)
	return cmp.Compare(leftIndex, rightIndex)
}

func recordPathReceipts(ctx context.Context, local *app, receipts []flow.TeamStageNotice, states ...*string) error {
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	record := api.TeamNotifyRecordRequest{StageNotices: receipts}
	if len(states) != 0 {
		record.State = states[0]
	}
	if err := local.client.Post(commitCtx, teamNotifyPath+"/record", "", record, nil); err != nil {
		return errTeamNotifyRecord
	}
	return nil
}

func validPathPR(candidate flow.TeamCandidate, pr *github.PullRequest) bool {
	return pr != nil && pr.Number == candidate.Number && flow.ValidTeamNoticeHead(pr.HeadSHA) && flow.ValidTeamNoticeHead(pr.BaseSHA) &&
		pr.BaseRef != "" && pr.ChangedFiles != nil && *pr.ChangedFiles >= 0 &&
		(pr.State == github.PROpen || pr.State == github.PRClosed || pr.State == github.PRMerged) &&
		(candidate.Ended == nil || candidate.Ended.State != flow.TeamStageMerged || pr.State == github.PRMerged)
}

func readTeamPathVisit(ctx context.Context, reader teamReviewReader, files github.ChangedFilesSource, cfg instance.Config, candidate flow.TeamCandidate) (teamPathVisit, teamRoutePR, bool) {
	pr, err := reader.app.pullRequests.PR(ctx, candidate.Repo, candidate.Number)
	if err != nil || !validPathPR(candidate, pr) {
		return teamPathVisit{}, teamRoutePR{}, false
	}
	visit := teamPathVisit{candidate: candidate, pr: pr}
	review := reader.forSnapshot()
	if candidate.Routed.Matches(pr.HeadSHA, pr.BaseSHA) && !slices.ContainsFunc(candidate.Routed.Teams, func(team string) bool {
		return pathTeamStage(ctx, review, cfg, candidate, pr, team) != ""
	}) {
		return visit, teamRoutePR{}, true
	}
	head, base, changed := pr.HeadSHA, pr.BaseSHA, *pr.ChangedFiles
	paths, truncated, err := files.PRChangedFiles(ctx, candidate.Repo, candidate.Number, changed)
	if err != nil {
		return teamPathVisit{}, teamRoutePR{}, false
	}
	final, err := reader.app.pullRequests.PR(ctx, candidate.Repo, candidate.Number)
	if err != nil || !validPathPR(candidate, final) || final.HeadSHA != head || final.BaseSHA != base || final.BaseRef != pr.BaseRef {
		return teamPathVisit{}, teamRoutePR{}, false
	}
	if !truncated && len(paths) < max(changed, *final.ChangedFiles) {
		return teamPathVisit{}, teamRoutePR{}, false
	}
	if paths == nil {
		paths = []string{}
	}
	visit.pr, visit.lookup = final, true
	return visit, teamRoutePR{PR: candidate.PR, Repo: candidate.Repo, Number: candidate.Number, Head: final.HeadSHA, Base: final.BaseSHA, BaseRef: final.BaseRef, Workstream: candidate.Workstream, Item: candidate.ItemID, Ref: candidate.Ref, Owner: candidate.ItemOwner, SourceOwner: candidate.SourceOwner, Paths: paths, PathsTruncated: truncated}, true
}

func pathTeamStage(ctx context.Context, reader teamReviewReader, cfg instance.Config, candidate flow.TeamCandidate, pr *github.PullRequest, team string) string {
	candidate.Acks, candidate.LegacyReady = candidate.TeamAcks[team], candidate.LegacyTeam == team
	return reader.selectStage(ctx, candidate, pr.Snapshot, cfg.TeamStages(team), cfg.TeamNotify.PerHead, cfg.TeamNotify.StagesSince)
}

func pathDestinations(notify *instance.TeamNotify, candidate flow.TeamCandidate, prRoutes map[string]instance.PRRoute, repoRoutes map[string]instance.RoutedTeam, fileTeams map[string]instance.Team) []instance.Team {
	entry, ok := prRoutes[candidate.PR]
	routes := entry.Teams
	if !ok {
		if route, ok := repoRoutes[candidate.Repo]; ok {
			routes = []instance.RoutedTeam{route}
		} else if team, ok := fileTeams[candidate.Repo]; ok && !candidate.FirstSeenAt.Before(team.Since) {
			return []instance.Team{team}
		}
	}
	var teams []instance.Team
	for _, route := range routes {
		since := notify.RouteSince
		if route.Since.After(since) {
			since = route.Since
		}
		if !candidate.FirstSeenAt.Before(since) {
			teams = append(teams, instance.Team{Name: route.Team, Channel: route.Channel, Mention: route.Mention})
		}
	}
	slices.SortFunc(teams, func(left, right instance.Team) int { return cmp.Compare(left.Name, right.Name) })
	return teams
}

func (visit teamPathVisit) observation() flow.PRRouteObservation {
	pr := visit.pr
	obs := flow.PRRouteObservation{PR: visit.candidate.PR, Head: pr.HeadSHA, Base: pr.BaseSHA, State: strings.ToLower(string(pr.State))}
	switch pr.State {
	case github.PRClosed:
		obs.Draft, obs.ReachAt = pr.Draft, pr.ClosedAt
	case github.PRMerged:
		obs.ReachAt = pr.MergedAt
	}
	return obs
}

func (visit teamPathVisit) notice(local *app, team instance.Team, stage string, perHead bool) (teamNoticeInput, flow.TeamStageNotice) {
	candidate, pr := visit.candidate, visit.pr
	var keyHead string
	if perHead && flow.TeamStagePerHead(stage) {
		keyHead = pr.HeadSHA
	}
	id := flow.TeamNoticeID(strings.Join([]string{candidate.PR, team.Name, stage, keyHead}, "|"))
	input := teamNoticeMetadata(candidate, pr, team, local.now().UTC())
	input.ID, input.Stage = id, stage
	notice := flow.TeamStageNotice{
		TeamNotice:   flow.TeamNotice{PR: candidate.PR, Team: team.Name},
		TeamStageAck: flow.TeamStageAck{Stage: stage, KeyHead: keyHead, Head: pr.HeadSHA},
	}
	return input, notice
}
