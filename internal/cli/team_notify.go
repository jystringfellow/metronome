package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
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
	ID         string    `json:"id"`
	PR         string    `json:"pr"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	URL        string    `json:"url"`
	Team       string    `json:"team"`
	Channel    string    `json:"channel"`
	Mention    string    `json:"mention"`
	ObservedAt time.Time `json:"observed_at"`
	Workstream string    `json:"workstream"`
	ItemID     string    `json:"item_id"`
	Ref        string    `json:"ref"`
	ItemTitle  string    `json:"item_title"`
	SliceID    string    `json:"slice_id"`
	SliceTitle string    `json:"slice_title"`
}

type teamNoticeBatch struct {
	Notices []teamNoticeInput `json:"notices"`
}

func teamNotifyRound(cfg instance.Config) func(context.Context, *app) error {
	teams := map[string]instance.Team{}
	var routes []flow.TeamRoute
	for _, team := range cfg.Teams {
		for _, repo := range team.Repos {
			teams[repo] = team
			routes = append(routes, flow.TeamRoute{Repo: repo, Since: team.Since})
		}
	}
	slices.SortFunc(routes, func(left, right flow.TeamRoute) int { return strings.Compare(left.Repo, right.Repo) })
	var carry []string
	var cursor *flow.PRCursor
	var repoAfter string
	carryRounds := 0
	routeMode := len(cfg.TeamNotify.RouteCommand) > 0
	scope := cfg.TeamNotify.Workstreams
	return func(ctx context.Context, local *app) error {
		if local.pullRequests == nil {
			return errTeamNotifyUnavailable
		}
		roundCarry, roundCarryRounds := carry, carryRounds
		if roundCarryRounds >= maxTeamCarryRounds {
			roundCarry, roundCarryRounds = nil, 0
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
			request := api.TeamNotifyReposRequest{Since: cfg.TeamRouteFloor(), After: repoAfter, Limit: 200, Workstreams: scope}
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
			roundRoutes, destinations, err = lookupTeamRoutes(ctx, cfg.TeamNotify, teams, repos.Repos, roundCarry)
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
		carry, carryRounds = roundCarry, roundCarryRounds
		var page flow.TeamCandidates
		request := api.TeamNotifyCandidatesRequest{Routes: roundRoutes, After: cursor, Carry: carry, Limit: cfg.TeamNotify.BatchSize(), Workstreams: scope}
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
		if len(carry) > 0 {
			carryRounds++
		}
		var err error
		carry, err = tellTeamCandidates(ctx, local, cfg.TeamNotify.Command, page, destinations)
		if len(carry) == 0 {
			carryRounds = 0
		}
		return err
	}
}

func lookupTeamRoutes(ctx context.Context, notify *instance.TeamNotify, teams map[string]instance.Team, repos, carry []string) ([]flow.TeamRoute, map[string]instance.Team, error) {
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
	payload := struct {
		Repos []string `json:"repos"`
	}{Repos: make([]string, 0, len(asked))}
	for repo := range asked {
		payload.Repos = append(payload.Repos, repo)
	}
	slices.Sort(payload.Repos)
	var reported []instance.RoutedTeam
	err := runReportCommand(ctx, notify.RouteCommand, "METRONOME_REPOS", "repos.json", payload, nil, teamRouteErrors, func(body []byte) bool {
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

func tellTeamCandidates(ctx context.Context, local *app, command []string, page flow.TeamCandidates, teams map[string]instance.Team) ([]string, error) {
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
		switch pr.State {
		case github.PRClosed, github.PRMerged:
			ended := api.TeamNotifyEndedRequest{PR: candidate.PR, State: strings.ToLower(string(pr.State))}
			if err := local.client.Post(ctx, teamNotifyPath+"/ended", "", ended, nil); err != nil {
				endErr = errTeamNotifyEnded
			}
		case github.PROpen:
			if pr.Draft {
				continue
			}
			team := teams[candidate.Repo]
			batch.Notices = append(batch.Notices, teamNoticeInput{
				ID: candidate.ID, PR: candidate.PR, Repo: candidate.Repo, Number: candidate.Number, URL: pr.URL,
				Team: team.Name, Channel: team.Channel, Mention: team.Mention, ObservedAt: local.now().UTC(),
				Workstream: candidate.Workstream, ItemID: candidate.ItemID, Ref: candidate.Ref, ItemTitle: candidate.ItemTitle,
				SliceID: candidate.SliceID, SliceTitle: candidate.SliceTitle,
			})
			record.Notices = append(record.Notices, flow.TeamNotice{PR: candidate.PR, Team: team.Name})
			issued[candidate.ID] = true
			carry = append(carry, candidate.PR)
		default:
			failedReads++
		}
	}
	if len(issued) == 0 {
		if failedReads > 0 && failedReads == len(page.Candidates) {
			return nil, errTeamNotifyReads
		}
		supervise.ReporterFrom(ctx).Summarize("no PRs to tell")
		return nil, endErr
	}
	if err := runDeliveryCommand(ctx, command, "METRONOME_TEAM_NOTICES", "notices.json", batch, nil, issued, teamDeliveryErrors); err != nil {
		return carry, err
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := local.client.Post(commitCtx, teamNotifyPath+"/record", "", record, nil); err != nil {
		return carry, errTeamNotifyRecord
	}
	supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("told %d PR(s)", len(record.Notices)))
	return nil, endErr
}
