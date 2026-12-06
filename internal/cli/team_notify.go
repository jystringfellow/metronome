package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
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
		SliceID: candidate.SliceID, SliceTitle: candidate.SliceTitle, HeadSHA: pr.HeadSHA,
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
	var carry []string
	var cursor *flow.PRCursor
	var repoAfter string
	var pending []flow.TeamStageNotice
	carryRounds := 0
	routeMode := len(cfg.TeamNotify.RouteCommand) > 0
	scope := cfg.TeamNotify.Workstreams
	return func(ctx context.Context, local *app) error {
		var revisit []string
		if len(pending) > 0 {
			if err := local.client.Post(ctx, teamNotifyPath+"/record", "", api.TeamNotifyRecordRequest{StageNotices: pending}, nil); err != nil {
				return errTeamNotifyRecord
			}
			for _, receipt := range pending {
				revisit = append(revisit, receipt.PR)
			}
			pending = nil
		}
		if local.pullRequests == nil {
			return errTeamNotifyUnavailable
		}
		roundCarry, roundCarryRounds := carry, carryRounds
		if roundCarryRounds >= maxTeamCarryRounds {
			roundCarry, roundCarryRounds = nil, 0
		}
		if len(revisit) > 0 {
			roundCarry = revisit
		}
		roundRoutes, destinations := routes, teams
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
			if len(scope) > 0 {
				request.Carry = roundCarry
			}
			if err := local.client.Post(ctx, teamNotifyPath+"/repos", "", request, &repos); err != nil {
				return errTeamNotifyRepos
			}
			if len(scope) > 0 {
				roundCarry = repos.Carry
			}
			var err error
			roundRoutes, destinations, err = lookupTeamRoutes(ctx, local.secretFileEnv(local.inheritedEnviron()), cfg.TeamNotify, teams, repos.Repos, roundCarry)
			if err != nil {
				return err
			}
			if len(roundRoutes) == 0 {
				consumeRepos()
				carry, carryRounds = nil, 0
				supervise.ReporterFrom(ctx).Summarize("no PRs to tell")
				return nil
			}
		}
		if staged {
			roundRoutes = slices.Clone(roundRoutes)
			for idx, route := range roundRoutes {
				roundRoutes[idx].Team = destinations[route.Repo].Name
				roundRoutes[idx].Stages = cfg.TeamStages(roundRoutes[idx].Team)
			}
		}
		carry, carryRounds = roundCarry, roundCarryRounds
		var page flow.TeamCandidates
		request := api.TeamNotifyCandidatesRequest{Routes: roundRoutes, After: cursor, Carry: carry, Limit: cfg.TeamNotify.BatchSize(), Workstreams: scope, TeamStagesPolicy: policy}
		if err := local.client.Post(ctx, teamNotifyPath+"/candidates", "", request, &page); err != nil {
			return errTeamNotifyCandidates
		}
		if page.Exhausted {
			if routeMode {
				consumeRepos()
			} else {
				cursor = nil
			}
		} else if page.Next != nil {
			cursor = page.Next
		}
		if len(carry) > 0 && len(revisit) == 0 {
			carryRounds++
		}
		var err error
		carry, err = tellTeamCandidates(ctx, local, cfg, page, destinations, &pending)
		if len(carry) == 0 {
			carryRounds = 0
		}
		return err
	}
}

func lookupTeamRoutes(ctx context.Context, base []string, notify *instance.TeamNotify, teams map[string]instance.Team, repos, carry []string) ([]flow.TeamRoute, map[string]instance.Team, error) {
	asked := make(map[string]bool, len(repos)+len(carry))
	for _, repo := range repos {
		asked[repo] = true
	}
	for _, key := range carry {
		repo, _, _ := strings.Cut(key, "#")
		asked[repo] = true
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
		since := notify.RouteSince
		if route.Since.After(since) {
			since = route.Since
		}
		destinations[route.Repo] = instance.Team{Name: route.Team, Channel: route.Channel, Mention: route.Mention, Since: since}
	}
	var routes []flow.TeamRoute
	for _, repo := range payload.Repos {
		team, ok := destinations[repo]
		if !ok {
			team, ok = teams[repo]
		}
		if ok {
			destinations[repo] = team
			routes = append(routes, flow.TeamRoute{Repo: repo, Since: team.Since})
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

func tellTeamCandidates(ctx context.Context, local *app, cfg instance.Config, page flow.TeamCandidates, teams map[string]instance.Team, pending *[]flow.TeamStageNotice) ([]string, error) {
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
		supervise.ReporterFrom(ctx).Summarize("no PRs to tell")
		return nil, endErr
	}
	state, stateErr, err := deliverTeamNotices(ctx, local, local.secretFileEnv(local.inheritedEnviron()), cfg.TeamNotify, batch, issued, record.StageNotices)
	if err != nil {
		return carry, err
	}
	if endErr == nil {
		record.State = state
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := local.client.Post(commitCtx, teamNotifyPath+"/record", "", record, nil); err != nil {
		if staged {
			*pending = record.StageNotices
			return nil, joinTeamErrors(errTeamNotifyRecord, stateErr, endErr)
		}
		return carry, joinTeamErrors(errTeamNotifyRecord, stateErr, endErr)
	}
	supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("told %d PR(s)", len(batch.Notices)))
	return nil, joinTeamErrors(endErr, stateErr)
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

func deliverTeamNotices(ctx context.Context, local *app, base []string, notify *instance.TeamNotify, batch teamNoticeBatch, issued map[string]bool, receipts []flow.TeamStageNotice) (*string, error, error) {
	var response api.TeamNotifyStateResponse
	if err := local.client.Get(ctx, teamNotifyPath+"/state", &response); err != nil {
		return nil, nil, teamDeliveryErrors.input
	}
	state := noticeStateFile{initial: response.State, local: local}
	var threads map[string]string
	err := runReportWithStart(ctx, base, notify.Command, "METRONOME_TEAM_NOTICES", "notices.json", batch, nil, teamDeliveryErrors, func(body []byte) bool {
		if !notify.ThreadReports() {
			return validDeliveredReport(body, issued)
		}
		var ok bool
		threads, ok = parseThreadReport(body, issued)
		return ok
	}, nil, &state)
	if err != nil {
		return nil, nil, err
	}
	if notify.ThreadReports() {
		for index, notice := range batch.Notices {
			if notice.Thread == "" {
				receipts[index].Thread = threads[notice.ID]
			}
		}
	}
	return state.value, state.refusal, nil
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
		if reader.requiredChecks(ctx, pr).HeadChecks == github.ChecksSuccess {
			stage, reach = flow.TeamStageInReview, candidate.InReviewAt
		}
	}
	if pr.State == github.PROpen && !pr.Draft && pr.HeadChecks == github.ChecksSuccess && candidate.Current &&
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

func (reader teamReviewReader) requiredChecks(ctx context.Context, pr github.Snapshot) github.Snapshot {
	if reader.evidence != nil && reader.evidence.required != nil {
		return *reader.evidence.required
	}
	observed := pr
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
