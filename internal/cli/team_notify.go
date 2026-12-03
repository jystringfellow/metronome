package cli

import (
	"context"
	"errors"
	"fmt"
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
	errTeamNotifyCandidates  = errors.New("could not read team notification candidates")
	errTeamNotifyReads       = errors.New("could not read any candidate PRs")
	errTeamNotifyEnded       = errors.New("could not record ended PRs")
	errTeamNotifyRecord      = errors.New("could not record team notices; pending PRs can be offered again")
	teamDeliveryErrors       = deliveryErrors{
		input:   errors.New("could not prepare team notice input"),
		command: errors.New("team notify command failed"),
		report:  errors.New("invalid team notify report"),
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
	carryRounds := 0
	return func(ctx context.Context, local *app) error {
		if local.pullRequests == nil {
			return errTeamNotifyUnavailable
		}
		if carryRounds >= maxTeamCarryRounds {
			carry, carryRounds = nil, 0
		}
		var page flow.TeamCandidates
		request := api.TeamNotifyCandidatesRequest{Routes: routes, After: cursor, Carry: carry, Limit: cfg.TeamNotify.BatchSize()}
		if err := local.client.Post(ctx, teamNotifyPath+"/candidates", "", request, &page); err != nil {
			return errTeamNotifyCandidates
		}
		if page.Exhausted {
			cursor = nil
		} else if page.Next != nil {
			cursor = page.Next
		}
		if len(carry) > 0 {
			carryRounds++
		}
		carry = nil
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
			carryRounds = 0
			if failedReads > 0 && failedReads == len(page.Candidates) {
				return errTeamNotifyReads
			}
			supervise.ReporterFrom(ctx).Summarize("no PRs to tell")
			return endErr
		}
		if err := runDeliveryCommand(ctx, cfg.TeamNotify.Command, "METRONOME_TEAM_NOTICES", "notices.json", batch, nil, issued, teamDeliveryErrors); err != nil {
			return err
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := local.client.Post(commitCtx, teamNotifyPath+"/record", "", record, nil); err != nil {
			return errTeamNotifyRecord
		}
		carry, carryRounds = nil, 0
		supervise.ReporterFrom(ctx).Summarize(fmt.Sprintf("told %d PR(s)", len(record.Notices)))
		return endErr
	}
}
