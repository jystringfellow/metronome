package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
)

const teamNotifyPath = "/v1/team-notify"
const maxTeamCarryRounds = 3

var (
	errTeamNotifyUnavailable = errors.New("GitHub PR reads are unavailable")
	errTeamNotifyRepos       = errors.New("could not read team notification repos")
	errTeamNotifyCandidates  = errors.New("could not read team notification candidates")
	errTeamNotifyReads       = errors.New("could not read any candidate PRs")
	errTeamNotifyEnded       = errors.New("could not record ended PRs")
	errTeamNotifyRecord      = errors.New("could not record team notices; pending PRs can be offered again")
	errTeamNoticeState       = errors.New("invalid team notice state; previous state retained")
	teamDeliveryErrors       = deliveryErrors{
		input:   errors.New("could not prepare team notice input"),
		command: errors.New("team notify command failed"),
		report:  errors.New("invalid team notify report"),
	}
	teamRouteErrors = deliveryErrors{
		input:   errors.New("could not prepare team route input"),
		command: errors.New("team route command failed"),
		report:  errors.New("invalid team route report"),
	}
)

type teamNoticeInput struct {
	// Gap lifecycle uses the validated live read independently of wire metadata.
	liveHead    string
	ID          string    `json:"id"`
	PR          string    `json:"pr"`
	Repo        string    `json:"repo"`
	Number      int       `json:"number"`
	URL         string    `json:"url"`
	Title       string    `json:"title"`
	Author      string    `json:"author"`
	AuthorIsBot bool      `json:"author_is_bot"`
	Team        string    `json:"team"`
	Channel     string    `json:"channel"`
	Mention     string    `json:"mention"`
	ObservedAt  time.Time `json:"observed_at"`
	Workstream  string    `json:"workstream"`
	ItemID      string    `json:"item_id"`
	Ref         string    `json:"ref"`
	ItemTitle   string    `json:"item_title"`
	ItemOwner   string    `json:"item_owner"`
	SourceOwner string    `json:"source_owner"`
	SliceID     string    `json:"slice_id"`
	SliceTitle  string    `json:"slice_title"`
	Stage       string    `json:"stage,omitempty"`
	HeadSHA     string    `json:"head_sha"`
	Thread      string    `json:"thread,omitempty"`
}

type teamNoticeBatch struct {
	Notices []teamNoticeInput `json:"notices"`
}

func teamNoticeMetadata(candidate flow.TeamCandidate, pr *github.PullRequest, team instance.Team, observedAt time.Time) teamNoticeInput {
	author, bot := pr.Author, pr.AuthorIsBot
	if author == "" || strings.EqualFold(author, "app/") {
		author, bot = "", false
	}
	return teamNoticeInput{
		PR: candidate.PR, Repo: candidate.Repo, Number: candidate.Number, URL: pr.URL,
		Title: pr.Title, Author: author, AuthorIsBot: bot,
		Team: team.Name, Channel: team.Channel, Mention: team.Mention, ObservedAt: observedAt,
		Workstream: candidate.Workstream, ItemID: candidate.ItemID, Ref: candidate.Ref, ItemTitle: candidate.ItemTitle,
		ItemOwner: candidate.ItemOwner, SourceOwner: candidate.SourceOwner,
		SliceID: candidate.SliceID, SliceTitle: candidate.SliceTitle, HeadSHA: pr.HeadSHA, liveHead: pr.HeadSHA,
	}
}

func teamNotifyRound(cfg instance.Config) func(context.Context, *app) error {
	staged := cfg.TeamStaged()
	var policy flow.TeamStagesPolicy
	if staged {
		policy = flow.TeamStagesPolicy{Stages: cfg.TeamStages(""), PerHead: cfg.TeamNotify.PerHead, StagesSince: cfg.TeamNotify.StagesSince,
			TeamStages: make(map[string][]string, len(cfg.Teams))}
		for _, team := range cfg.Teams {
			policy.TeamStages[team.Name] = cfg.TeamStages(team.Name)
		}
		policy.RoutePaths = cfg.TeamNotify.RoutePaths
	}
	teams := map[string]instance.Team{}
	var routes []flow.TeamRoute
	for _, team := range cfg.Teams {
		for _, repo := range team.Repos {
			teams[repo] = team
			routes = append(routes, flow.TeamRoute{Repo: repo, Since: team.Since})
		}
	}
	if policy.RoutePaths {
		return teamPathNotifyRound(cfg, teams, policy)
	}
	slices.SortFunc(routes, func(left, right flow.TeamRoute) int { return strings.Compare(left.Repo, right.Repo) })
	carry := map[string]int{}
	var cursor *flow.PRCursor
	var repoAfter string
	var pending []flow.TeamStageNotice
	var revisit []string
	routeMode := len(cfg.TeamNotify.RouteCommand) > 0
	scope := cfg.TeamNotify.Workstreams
	outcomes := newTeamOutcomes()
	return func(ctx context.Context, local *app) error {
		outcomes.begin(local.now().UTC())
		defer func() { outcomes.finish(ctx, local.now().UTC()) }()
		if len(pending) > 0 {
			if err := local.client.Post(ctx, teamNotifyPath+"/record", "", api.TeamNotifyRecordRequest{StageNotices: pending}, nil); err != nil {
				return errTeamNotifyRecord
			}
			for _, receipt := range pending {
				revisit = mergeTeamCarry(revisit, []string{receipt.PR})
			}
			pending = nil
		}
		if local.pullRequests == nil {
			return errTeamNotifyUnavailable
		}
		var roundCarry []string
		for pr, attempts := range carry {
			if attempts < maxTeamCarryRounds {
				roundCarry = append(roundCarry, pr)
			}
		}
		roundCarry = mergeTeamCarry(roundCarry, revisit, outcomes.deliveryCarry())
		roundRoutes, destinations := routes, teams
		var drainRepo string
		var repos flow.TeamRepos
		consumeRepos := func() {
			if repos.Exhausted {
				repoAfter, cursor = "", nil
			} else {
				repoAfter = *repos.Next
				cursor = &flow.PRCursor{Repo: repoAfter, Number: math.MaxInt}
			}
		}
		if routeMode {
			request := api.TeamNotifyReposRequest{Since: cfg.TeamRouteFloor(), After: repoAfter, Limit: 200, Workstreams: scope, TeamStagesPolicy: policy}
			submittedCarry := roundCarry
			checkCarry := len(scope) > 0 || len(outcomes.deliveryCarry()) > 0
			// Validate the whole retained set without exceeding the endpoint cap.
			// A sorted prefix of unrouted retries must not hide eligible keys.
			if checkCarry {
				for offset := 0; offset < len(submittedCarry) || offset == 0; offset += 100 {
					request.Carry = submittedCarry[offset:min(offset+100, len(submittedCarry))]
					var part flow.TeamRepos
					if err := local.client.Post(ctx, teamNotifyPath+"/repos", "", request, &part); err != nil {
						return errTeamNotifyRepos
					}
					if offset == 0 {
						repos = part
					} else {
						repos.Carry = mergeTeamCarry(repos.Carry, part.Carry)
					}
				}
				roundCarry = repos.Carry
			} else if err := local.client.Post(ctx, teamNotifyPath+"/repos", "", request, &repos); err != nil {
				return errTeamNotifyRepos
			}

			var err error
			roundRoutes, destinations, err = lookupTeamRoutes(ctx, local.secretFileEnv(local.inheritedEnviron()), cfg.TeamNotify, teams, repos.Repos, roundCarry, outcomes, local.now().UTC())
			if err != nil {
				return err
			}
			if checkCarry {
				revisit = slices.DeleteFunc(revisit, func(pr string) bool { return slices.Contains(submittedCarry, pr) && !slices.Contains(repos.Carry, pr) })
				for pr := range carry {
					if slices.Contains(submittedCarry, pr) && !slices.Contains(repos.Carry, pr) {
						delete(carry, pr)
					}
				}
				for key, retry := range outcomes.retries {
					if key.kind == teamDeliveryGap && slices.Contains(submittedCarry, retry.pr) && !slices.Contains(repos.Carry, retry.pr) {
						delete(outcomes.retries, key)
					}
				}
			}
			if len(roundRoutes) == 0 {
				consumeRepos()
				clear(carry)
				outcomes.summary = "no PRs to tell"
				return nil
			}
		}
		var draining []string
		for key, retry := range outcomes.retries {
			if key.kind == teamRepoGap && retry.draining && destinations[key.target].Name != "" {
				draining = append(draining, key.target)
			}
		}
		slices.Sort(draining)
		if len(draining) > 0 {
			drainRepo = draining[0]
			roundRoutes = slices.DeleteFunc(slices.Clone(roundRoutes), func(route flow.TeamRoute) bool { return route.Repo != drainRepo })
		}
		if staged {
			roundRoutes = slices.Clone(roundRoutes)
			for idx, route := range roundRoutes {
				roundRoutes[idx].Team = destinations[route.Repo].Name
				roundRoutes[idx].Stages = cfg.TeamStages(roundRoutes[idx].Team)
			}
		}
		for pr, attempts := range carry {
			if attempts >= maxTeamCarryRounds {
				delete(carry, pr)
			}
		}
		var page flow.TeamCandidates
		request := api.TeamNotifyCandidatesRequest{Routes: roundRoutes, After: cursor, Carry: roundCarry, Limit: cfg.TeamNotify.BatchSize(), Workstreams: scope, TeamStagesPolicy: policy}
		if drainRepo != "" {
			request.After = outcomes.retries[teamGapKey{teamRepoGap, drainRepo}].cursor
		}
		request.Carry = boundedTeamCarry(slices.DeleteFunc(slices.Clone(request.Carry), func(pr string) bool {
			repo, _, _ := strings.Cut(pr, "#")
			return destinations[repo].Name == "" || (drainRepo != "" && repo != drainRepo)
		}))
		if len(request.Carry) == 0 {
			request.Carry = nil
		}
		if err := local.client.Post(ctx, teamNotifyPath+"/candidates", "", request, &page); err != nil {
			return errTeamNotifyCandidates
		}
		revisit = slices.DeleteFunc(revisit, func(pr string) bool { return slices.Contains(request.Carry, pr) && teamCarryConsumed(page, pr) })
		if drainRepo != "" {
			key := teamGapKey{teamRepoGap, drainRepo}
			if page.Exhausted {
				delete(outcomes.retries, key)
			} else if page.Next != nil {
				retry := outcomes.retries[key]
				retry.cursor = page.Next
				outcomes.retries[key] = retry
			}
		} else if page.Exhausted {
			if routeMode {
				consumeRepos()
			} else {
				cursor = nil
			}
		} else if page.Next != nil {
			cursor = page.Next
		}
		previousCarry := maps.Clone(carry)
		failed, err := tellTeamCandidates(ctx, local, cfg, page, destinations, &pending, outcomes)
		// Only visited carry spends an ordinary retry. Keep keys excluded by a
		// repo drain or batch cap with their original counters.
		for _, pr := range request.Carry {
			if teamCarryConsumed(page, pr) {
				delete(carry, pr)
			}
		}
		explicit := outcomes.deliveryCarry()
		for _, pr := range failed {
			if slices.Contains(explicit, pr) {
				continue
			}
			attempts := 0
			if prior, ok := previousCarry[pr]; ok {
				attempts = prior + 1
			}
			carry[pr] = attempts
		}
		return err
	}
}

func lookupTeamRoutes(ctx context.Context, base []string, notify *instance.TeamNotify, teams map[string]instance.Team, repos, carry []string, outcomes *teamOutcomes, now time.Time) ([]flow.TeamRoute, map[string]instance.Team, error) {
	asked := make(map[string]bool, len(repos)+len(carry))
	for _, repo := range repos {
		asked[repo] = true
	}
	for _, key := range carry {
		repo, _, _ := strings.Cut(key, "#")
		asked[repo] = true
	}
	for key := range outcomes.retries {
		if key.kind == teamRepoGap {
			asked[key.target] = true
		}
	}
	for repo := range asked {
		if outcomes.blocked(teamRepoGap, repo) {
			delete(asked, repo)
		}
	}
	if len(asked) == 0 {
		return nil, nil, nil
	}
	payload := teamRouteInput{Repos: make([]string, 0, len(asked))}
	for repo := range asked {
		payload.Repos = append(payload.Repos, repo)
	}
	slices.Sort(payload.Repos)
	var reported []instance.RoutedTeam
	err := runReportCommand(ctx, base, notify.RouteCommand, "METRONOME_REPOS", "repos.json", payload, nil, teamRouteErrors, func(body []byte) bool {
		if len(body) >= maxNotifyReport {
			return false
		}
		var err error
		reported, err = instance.ParseRouteReport(body, asked)
		return err == nil
	})
	if err != nil {
		return nil, nil, err
	}
	destinations := make(map[string]instance.Team, len(asked))
	for _, route := range reported {
		if route.Gap != "" {
			outcomes.gap(now, teamRepoGap, route.Repo, "", "", route.Gap)
			continue
		}
		if route.Retry != "" {
			outcomes.retry(now, teamRepoGap, route.Repo, "", "", route.Retry)
			continue
		}
		since := notify.RouteSince
		if route.Since.After(since) {
			since = route.Since
		}
		destinations[route.Repo] = instance.Team{Name: route.Team, Channel: route.Channel, Mention: route.Mention, Since: since}
	}
	var routes []flow.TeamRoute
	for _, repo := range payload.Repos {
		key := teamGapKey{teamRepoGap, repo}
		if outcomes.blocked(teamRepoGap, repo) || slices.ContainsFunc(reported, func(route instance.RoutedTeam) bool { return route.Repo == repo && route.Retry != "" }) {
			continue
		}
		team, ok := destinations[repo]
		if !ok {
			team, ok = teams[repo]
		}
		if ok {
			destinations[repo] = team
			if retry, exists := outcomes.retries[key]; exists {
				retry.draining = true
				outcomes.retries[key] = retry
			}
			routes = append(routes, flow.TeamRoute{Repo: repo, Since: team.Since})
		} else {
			delete(outcomes.retries, key)
		}
	}
	return routes, destinations, nil
}

type teamRouteInput struct {
	Repos []string      `json:"repos"`
	PRs   []teamRoutePR `json:"prs,omitempty"`
}

func runTeamRouteReport(ctx context.Context, base []string, notify *instance.TeamNotify, input teamRouteInput) ([]instance.RoutedTeam, map[string]instance.PRRoute, error) {
	asked := make(map[string]bool, len(input.Repos))
	for _, repo := range input.Repos {
		asked[repo] = true
	}
	prs := make(map[string]bool, len(input.PRs))
	for _, pr := range input.PRs {
		prs[pr.PR] = true
	}
	var repoRoutes []instance.RoutedTeam
	var prRoutes map[string]instance.PRRoute
	err := runReportCommand(ctx, base, notify.RouteCommand, "METRONOME_REPOS", "repos.json", input, nil, teamRouteErrors, func(body []byte) bool {
		if len(body) >= maxNotifyReport {
			return false
		}
		var err error
		if notify.RoutePaths {
			repoRoutes, prRoutes, err = instance.ParsePathRouteReport(body, asked, prs)
		} else {
			repoRoutes, err = instance.ParseRouteReport(body, asked)
		}
		return err == nil
	})
	return repoRoutes, prRoutes, err
}

func tellTeamCandidates(ctx context.Context, local *app, cfg instance.Config, page flow.TeamCandidates, teams map[string]instance.Team, pending *[]flow.TeamStageNotice, outcomes *teamOutcomes) ([]string, error) {
	staged := cfg.TeamStaged()
	reader := newTeamReviewReader(ctx, local)
	var carry []string
	var batch teamNoticeBatch
	var record api.TeamNotifyRecordRequest
	issued := map[string]bool{}
	failedReads := 0
	var endErr error
	for _, candidate := range page.Candidates {
		pr, err := local.pullRequests.PR(ctx, candidate.Repo, candidate.Number)
		if err != nil || pr == nil {
			failedReads++
			continue
		}
		outcomes.live(candidate, pr)
		var stage, head, keyHead, thread string
		team := teams[candidate.Repo]
		switch pr.State {
		case github.PRClosed, github.PRMerged:
			ended := api.TeamNotifyEndedRequest{PR: candidate.PR, State: strings.ToLower(string(pr.State))}
			if staged {
				if candidate.Ended != nil && candidate.Ended.State == flow.TeamStageMerged && pr.State != github.PRMerged {
					continue
				}
				ended.Staged = true
				ended.Draft, ended.ReachAt = pr.Draft && pr.State == github.PRClosed, pr.ClosedAt
				if pr.State == github.PRMerged {
					ended.ReachAt = pr.MergedAt
				}
			}
			if err := local.client.Post(ctx, teamNotifyPath+"/ended", "", ended, nil); err != nil {
				endErr = errTeamNotifyEnded
				continue
			}
			if !staged {
				continue
			}
		case github.PROpen:
			if staged && candidate.Ended != nil {
				if candidate.Ended.State != flow.TeamStageClosed {
					continue
				}
				if err := local.client.Post(ctx, teamNotifyPath+"/reopened", "", api.TeamNotifyReopenedRequest{PR: candidate.PR}, nil); err != nil {
					endErr = errTeamNotifyEnded
					continue
				}
			}
			if pr.Draft {
				continue
			}
		default:
			failedReads++
			continue
		}
		id := candidate.ID
		receipt := flow.TeamNotice{PR: candidate.PR, Team: team.Name}
		if staged {
			stage = reader.selectStage(ctx, candidate, pr.Snapshot, cfg.TeamStages(team.Name), cfg.TeamNotify.PerHead, cfg.TeamNotify.StagesSince)
			if stage == "" {
				continue
			}
			head = pr.HeadSHA
			if !flow.ValidTeamNoticeHead(head) {
				failedReads++
				continue
			}
			if cfg.TeamNotify.PerHead && flow.TeamStagePerHead(stage) {
				keyHead = head
			}
			id = flow.TeamNoticeID(strings.Join([]string{candidate.PR, team.Name, stage, keyHead}, "|"))
			thread = candidate.Thread
			record.StageNotices = append(record.StageNotices, flow.TeamStageNotice{TeamNotice: receipt,
				TeamStageAck: flow.TeamStageAck{Stage: stage, KeyHead: keyHead, Head: head}})
		} else {
			if !reader.allowsNotice(ctx, candidate, &pr.Snapshot) {
				continue
			}
			record.Notices = append(record.Notices, receipt)
		}
		if outcomes.blocked(teamDeliveryGap, id) {
			if staged {
				record.StageNotices = record.StageNotices[:len(record.StageNotices)-1]
			} else {
				record.Notices = record.Notices[:len(record.Notices)-1]
			}
			continue
		}
		input := teamNoticeMetadata(candidate, pr, team, local.now().UTC())
		input.ID, input.Stage, input.Thread = id, stage, thread
		batch.Notices = append(batch.Notices, input)
		issued[id] = true
		carry = append(carry, candidate.PR)
	}
	if len(issued) == 0 {
		if failedReads > 0 && failedReads == len(page.Candidates) {
			return nil, errTeamNotifyReads
		}
		outcomes.summary = "no PRs to tell"
		return nil, endErr
	}
	report, state, stateErr, err := runTeamDelivery(ctx, local, local.secretFileEnv(local.inheritedEnviron()), cfg.TeamNotify, batch, issued)
	if err != nil {
		return carry, err
	}
	retryCarry := outcomes.delivery(report, batch, local.now().UTC())
	var deliveredPRs []string
	filtered := api.TeamNotifyRecordRequest{}
	for index, notice := range batch.Notices {
		thread, delivered := report.delivered[notice.ID]
		if !delivered {
			continue
		}
		deliveredPRs = append(deliveredPRs, notice.PR)
		if staged {
			receipt := record.StageNotices[index]
			if notice.Thread == "" {
				receipt.Thread = thread
			}
			filtered.StageNotices = append(filtered.StageNotices, receipt)
		} else {
			filtered.Notices = append(filtered.Notices, record.Notices[index])
		}
	}
	record = filtered
	outcomes.summary = fmt.Sprintf("told %d PR(s)", len(report.delivered))
	if len(report.delivered) == 0 {
		return retryCarry, joinTeamErrors(endErr, stateErr)
	}

	if endErr == nil {
		record.State = state
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := local.client.Post(commitCtx, teamNotifyPath+"/record", "", record, nil); err != nil {
		if staged {
			*pending = record.StageNotices
			return retryCarry, joinTeamErrors(errTeamNotifyRecord, stateErr, endErr)
		}
		return mergeTeamCarry(deliveredPRs, retryCarry), joinTeamErrors(errTeamNotifyRecord, stateErr, endErr)
	}
	return retryCarry, joinTeamErrors(endErr, stateErr)
}

func joinTeamErrors(errs ...error) error {
	var result error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if result == nil {
			result = err
		} else {
			result = fmt.Errorf("%w; %w", result, err)
		}
	}
	return result
}

type teamReviewReader struct {
	app         *app
	permissions map[string]bool
	board       func() *api.Board
	evidence    *teamReviewEvidence
}

type teamReviewEvidence struct {
	activity *github.ActivityRead
	ready    *github.HumanReviewEvaluation
	required *github.Snapshot
}

func newTeamReviewReader(ctx context.Context, local *app) teamReviewReader {
	return teamReviewReader{app: local, permissions: map[string]bool{}, board: sync.OnceValue(func() *api.Board {
		var board api.Board
		if err := local.client.Get(ctx, "/v1/board", &board); err != nil {
			return nil
		}
		return &board
	})}
}

func (reader teamReviewReader) forSnapshot() teamReviewReader {
	reader.evidence = &teamReviewEvidence{}
	return reader
}

func (reader teamReviewReader) activity(ctx context.Context, pr *github.Snapshot) *github.ActivityRead {
	if reader.evidence == nil {
		return github.ReadReviewActivity(ctx, reader.app.reviews, pr)
	}
	if reader.evidence.activity == nil {
		reader.evidence.activity = github.ReadReviewActivity(ctx, reader.app.reviews, pr)
	}
	return reader.evidence.activity
}

func (reader teamReviewReader) reviewContext(candidate flow.TeamCandidate, pr *github.Snapshot) (flow.Slice, flow.WorkstreamView, string, bool) {
	board := reader.board()
	if board != nil {
		sliceIndex := slices.IndexFunc(board.Slices, func(sl flow.Slice) bool { return sl.ID == candidate.SliceID && sl.Workstream == candidate.Workstream })
		streamIndex := slices.IndexFunc(board.Workstreams, func(ws flow.WorkstreamView) bool { return ws.Name == candidate.Workstream })
		if sliceIndex >= 0 && streamIndex >= 0 {
			sl := board.Slices[sliceIndex]
			if sl.PR != nil && strings.EqualFold(sl.PR.Repo, pr.Repo) && sl.PR.Number == pr.Number && sl.PR.HeadSHA == pr.HeadSHA {
				return sl, board.Workstreams[streamIndex], board.ItemOwner(sl.ItemID), true
			}
		}
	}
	return flow.Slice{}, flow.WorkstreamView{}, "", false
}

func (reader teamReviewReader) selectStage(ctx context.Context, candidate flow.TeamCandidate, pr github.Snapshot, stages []string, perHead bool, since time.Time) string {
	if reader.evidence == nil {
		reader = reader.forSnapshot()
	}
	stage, reach := teamStageReach(candidate, pr, stages)
	if pr.State == github.PROpen && !pr.Draft && candidate.Current && flow.ValidTeamNoticeHead(pr.HeadSHA) &&
		candidate.InReviewSHA != "" && candidate.InReviewSHA == pr.HeadSHA && slices.Contains(stages, flow.TeamStageInReview) &&
		flow.TeamStageRank(stage) < flow.TeamStageRank(flow.TeamStageInReview) && teamStageOwed(candidate, pr, flow.TeamStageInReview, perHead) {
		if reader.requiredChecks(ctx, pr, candidate.ApprovalChecks).HeadChecks == github.ChecksSuccess {
			stage, reach = flow.TeamStageInReview, candidate.InReviewAt
		}
	}
	green := pr.HeadChecks == github.ChecksSuccess
	if !green && len(candidate.ApprovalChecks) > 0 && pr.State == github.PROpen && !pr.Draft {
		// Pending approval gates hold the full rollup back; only a gate set aside by the re-read may stand in for it.
		required := reader.requiredChecks(ctx, pr, candidate.ApprovalChecks)
		green = required.HeadChecks == github.ChecksSuccess && len(required.ApprovalWaiting) > 0
	}
	if pr.State == github.PROpen && !pr.Draft && green && candidate.Current &&
		flow.ValidTeamNoticeHead(pr.HeadSHA) && slices.Contains(stages, flow.TeamStageReviewReady) && reader.app.reviews != nil &&
		flow.TeamStageRank(stage) < flow.TeamStageRank(flow.TeamStageReviewReady) &&
		teamStageOwed(candidate, pr, flow.TeamStageReviewReady, perHead) {
		decision := reader.reviewReady(ctx, candidate, pr)
		if decision.Readiness == github.ReadinessReady {
			stage, reach = flow.TeamStageReviewReady, decision.ReachAt
		}
	}
	if !slices.Contains(stages, stage) || flow.TeamStagePassed(candidate.FirstSeenAt, reach, since) || !teamStageOwed(candidate, pr, stage, perHead) ||
		!reader.allowsNotice(ctx, candidate, &pr) {
		return ""
	}
	return stage
}

func (reader teamReviewReader) requiredChecks(ctx context.Context, pr github.Snapshot, approvalChecks []string) github.Snapshot {
	if reader.evidence != nil && reader.evidence.required != nil {
		return *reader.evidence.required
	}
	observed := pr
	observed.ApprovalChecks = approvalChecks
	checks, ok := reader.app.prs.(github.RequiredCheckReader)
	if !ok {
		checks, ok = reader.app.pullRequests.(github.RequiredCheckReader)
	}
	if ok {
		if err := checks.RequiredChecks(ctx, &observed); err != nil {
			observed = pr
		}
	}
	if reader.evidence != nil {
		reader.evidence.required = &observed
	}
	return observed
}

func (reader teamReviewReader) reviewReady(ctx context.Context, candidate flow.TeamCandidate, pr github.Snapshot) github.HumanReviewEvaluation {
	if reader.evidence.ready != nil {
		return *reader.evidence.ready
	}
	decision := new(github.HumanReviewEvaluation)
	reader.evidence.ready = decision
	sl, ws, _, ok := reader.reviewContext(candidate, &pr)
	if !ok || sl.Status != flow.SliceInReview || len(ws.Review.RequiredAIReviewers) == 0 {
		return *decision
	}
	observed := pr
	observed.Repo = sl.PR.Repo
	observed.ApprovalChecks = ws.Review.ApprovalChecks
	if checks, ok := reader.app.prs.(github.RequiredCheckReader); ok {
		_ = checks.RequiredChecks(ctx, &observed)
	}
	merge := ws.Merge.Normalized()
	if github.HumanReviewReadiness(ws.Review, merge, &observed, nil).Readiness != github.ReadinessNotReady {
		read := reader.activity(ctx, &observed)
		github.CompleteReviewSnapshot(ctx, reader.app.prs, &observed, read)
		permission := github.CachedReviewPermission(ctx, reader.app.reviews, pr.Repo, reader.permissions)
		*decision = github.EvaluateHumanReview(sl, ws.Review, merge, &observed, read, reader.app.now(), permission)
	}
	return *decision
}

func (reader teamReviewReader) allowsNotice(ctx context.Context, candidate flow.TeamCandidate, pr *github.Snapshot) bool {
	if pr.State != github.PROpen {
		return true
	}
	switch candidate.ReadyRequires {
	case "", flow.ReadyRequiresChecks:
		return true
	case flow.ReadyRequiresCompleteActivity, flow.ReadyRequiresNoOpenThreads:
	default:
		return false
	}
	if reader.app.reviews == nil {
		return false
	}
	var sl flow.Slice
	var ws flow.WorkstreamView
	var owner string
	if candidate.ReadyRequires == flow.ReadyRequiresNoOpenThreads {
		var ok bool
		sl, ws, owner, ok = reader.reviewContext(candidate, pr)
		if !ok {
			return false
		}
	}
	read := reader.activity(ctx, pr)
	if candidate.ReadyRequires == flow.ReadyRequiresCompleteActivity {
		result, _ := github.ReviewActivityComplete(pr, read)
		return result.Readiness == github.ReadinessReady
	}
	permission := github.CachedReviewPermission(ctx, reader.app.reviews, pr.Repo, reader.permissions)
	observed := *pr
	observed.Repo = sl.PR.Repo
	result, _ := github.ReviewSettled(ws.Review, sl, owner, &observed, read, permission)
	return result.Readiness == github.ReadinessReady
}

func teamStageReach(candidate flow.TeamCandidate, pr github.Snapshot, stages []string) (string, time.Time) {
	if pr.Draft {
		return "", time.Time{}
	}
	var stage string
	var reach time.Time
	switch pr.State {
	case github.PRClosed:
		stage, reach = flow.TeamStageClosed, pr.ClosedAt
	case github.PRMerged:
		stage, reach = flow.TeamStageMerged, pr.MergedAt
	case github.PROpen:
		green := pr.HeadChecks == github.ChecksSuccess
		approved := candidate.Current && pr.HeadSHA != "" && candidate.ApprovedSHA == pr.HeadSHA
		switch {
		case slices.Contains(stages, flow.TeamStageMergeReady) && approved && candidate.MergeAsk != nil && candidate.MergeAsk.Open && green &&
			pr.Mergeable != "CONFLICTING" && pr.MergeState != "DIRTY" && pr.MergeState != "BEHIND":
			stage, reach = flow.TeamStageMergeReady, candidate.MergeAsk.RaisedAt
		case approved && slices.Contains(stages, flow.TeamStageApproved):
			stage, reach = flow.TeamStageApproved, candidate.ApprovedAt
		case green && slices.Contains(stages, flow.TeamStageChecksGreen):
			stage, reach = flow.TeamStageChecksGreen, pr.ChecksGreenAt
		default:
			stage = flow.TeamStageReady
		}
	}
	return stage, reach
}

func teamStageOwed(candidate flow.TeamCandidate, pr github.Snapshot, stage string, perHead bool) bool {
	rank := flow.TeamStageRank(stage)
	if stage == flow.TeamStageReady && candidate.LegacyReady {
		return false
	}
	for _, ack := range candidate.Acks {
		if (rank > 0 && flow.TeamStageRank(ack.Stage) > rank) || (ack.Stage == stage && ack.Counts(perHead, pr.HeadSHA)) {
			return false
		}
	}
	return true
}
