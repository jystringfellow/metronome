package slack

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

type PassCounts struct {
	Posted, Updated, Failed int
	Skipped                 map[string]int
}

func (counts PassCounts) String() string {
	return fmt.Sprintf("posted=%d updated=%d failed=%d skipped=%v", counts.Posted, counts.Updated, counts.Failed, counts.Skipped)
}

func actorEmail(actor, actorDomain string, domains []string) (string, string) {
	if actor == "" || actor != strings.ToLower(actor) || (actorDomain != "" && strings.Contains(actor, "@")) {
		return "", "invalid-actor"
	}
	if actorDomain != "" {
		actor += "@" + strings.ToLower(actorDomain)
	}
	_, domain, _ := strings.Cut(actor, "@")
	if !allowedEmail(actor, []string{domain}) {
		return "", "invalid-actor"
	}
	if !allowedEmail(actor, domains) {
		return "", "domain-denied"
	}
	return actor, ""
}

func messageText(board *url.URL, proposal flow.SlackProposal) string {
	link := *board
	link.RawQuery = url.Values{"proposal": {proposal.ID}}.Encode()
	status := "Pending confirmation."
	switch proposal.Status {
	case "confirmed":
		status = "Confirmed."
		if proposal.Applied {
			status = "Confirmed and applied."
		}
	case "declined":
		status = "Declined."
	case "withdrawn":
		status = "Withdrawn."
	case "expired":
		status = "Expired."
	case "stale":
		status = "No longer actionable."
	}
	return "Metronome: " + status + " <" + strings.ReplaceAll(link.String(), "&", "&amp;") + "|Open on the board>"
}

func (c *Client) Deliver(ctx context.Context, eng *flow.Engine, cfg instance.Config) (PassCounts, error) {
	counts := PassCounts{Skipped: make(map[string]int)}
	if cfg.Slack == nil {
		counts.Skipped["unconfigured"]++
		return counts, nil
	}
	if cfg.Auth == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		counts.Skipped["auth-off"]++
		return counts, nil
	}
	board, err := url.Parse(cfg.BoardURL)
	if err != nil || board.Host == "" {
		return counts, fmt.Errorf("invalid Slack board URL")
	}
	var team string
	var firstError error
	for _, proposal := range eng.SlackProposals() {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		update := proposal.Receipt != (flow.SlackReceipt{})
		email, reason := actorEmail(proposal.Addressee, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
		if reason != "" {
			counts.Skipped[reason]++
			continue
		}
		if team == "" {
			team, err = c.workspace(ctx)
			if err != nil {
				counts.Failed++
				return counts, err
			}
		}
		if update && team != proposal.Receipt.Team {
			counts.Skipped["workspace-changed"]++
			continue
		}
		reason, err = c.deliverOne(ctx, eng, proposal, team, email, board, update)
		if err != nil {
			counts.Failed++
			var limited rateLimitError
			if errors.As(err, &limited) {
				return counts, err
			}
			if firstError == nil {
				firstError = err
			}
		} else if reason != "" {
			counts.Skipped[reason]++
		} else if update {
			counts.Updated++
		} else {
			counts.Posted++
		}
	}
	return counts, firstError
}

func (c *Client) deliverOne(ctx context.Context, eng *flow.Engine, proposal flow.SlackProposal, team, email string, board *url.URL, update bool) (string, error) {
	if !eng.SlackProposalDeliveryCurrent(proposal) {
		return "proposal-changed", nil
	}
	if eng.Seen(flow.SlackRequestID(proposal.ID, update, proposal.Revision)) {
		return "", fmt.Errorf("Slack delivery key already exists without a matching projection")
	}
	receipt := proposal.Receipt
	channel, ts := receipt.Channel, receipt.TS
	var buttonsFor string
	if !update {
		member, err := c.lookup(ctx, email)
		if err != nil {
			return "", err
		}
		if reason := checkUser(func(string) {}, member, email, team); reason != "" {
			return reason, nil
		}
		if !eng.SlackProposalDeliveryCurrent(proposal) {
			return "proposal-changed", nil
		}
		channel, err = c.openDM(ctx, member.ID)
		if err != nil {
			return "", err
		}
		receipt.Recipient = member.ID
		receipt.Buttons = proposal.ButtonsEligible && c.buttons.Load()
		if receipt.Buttons {
			buttonsFor = proposal.ID
		}
	}
	text := messageText(board, proposal)
	if !eng.SlackProposalDeliveryCurrent(proposal) {
		return "proposal-changed", nil
	}
	ts, err := c.writeDM(ctx, channel, ts, text, dmButtons{value: buttonsFor})
	if err != nil {
		return "", err
	}
	receipt.Team, receipt.Channel, receipt.TS, receipt.Revision = team, channel, ts, proposal.Revision
	if _, err := eng.RecordSlackDelivery(ctx, proposal.ID, update, receipt); err != nil {
		return "", fmt.Errorf("could not record Slack delivery receipt")
	}
	return "", nil
}
