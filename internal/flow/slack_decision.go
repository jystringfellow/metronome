package flow

import (
	"context"
	"encoding/json"
)

func (s *State) slackTier(p *Proposal) (int, bool) {
	itemID, proposed := p.ItemID, 0
	switch p.Kind {
	case ProposalAnswer:
		flag := s.Flags[p.FlagID]
		if flag == nil {
			return 0, false
		}
		switch flag.Subject.Kind {
		case SubjectItem:
			itemID = flag.Subject.ID
		case SubjectSlice:
			slice := s.Slices[flag.Subject.ID]
			if slice == nil {
				return 0, false
			}
			itemID = slice.ItemID
		default:
			return 0, false
		}
		if itemID != p.ItemID {
			return 0, false
		}
	case ProposalPlanApprove:
		var args struct {
			Tier *int `json:"tier"`
		}
		if decodeProposalArgs(p.Args, &args) != nil || args.Tier == nil {
			return 0, false
		}
		proposed = *args.Tier
	default:
		return 0, false
	}
	return s.slackItemTier(itemID, proposed)
}

func (s *State) slackFlagTier(f *Flag) (int, bool) {
	_, item := s.waitSubject(f.Subject)
	if item == nil {
		return 0, false
	}
	return s.slackItemTier(item.ID, 0)
}

func (s *State) slackItemTier(itemID string, proposed int) (int, bool) {
	item := s.Items[itemID]
	if item == nil || (item.TierDefaulted && !item.tierConfirmed) {
		return 0, false
	}
	for _, tier := range []int{item.PredictedTier, item.ConfirmedTier, proposed} {
		if tier < 0 || tier > 3 {
			return 0, false
		}
	}
	return max(item.PredictedTier, item.ConfirmedTier, proposed), true
}

type SlackDecision struct {
	Team, User, Channel, TS string
}

type SlackDecisionAudit struct {
	Via       string `json:"via"`
	SlackTeam string `json:"slack_team_id"`
	SlackUser string `json:"slack_user_id"`
}

type slackDecisionKey struct{}

func WithSlackDecision(ctx context.Context, decision SlackDecision) context.Context {
	return context.WithValue(ctx, slackDecisionKey{}, decision)
}

func (e *Engine) executeSlackDecision(ctx context.Context, actor, requestID string, op proposalOp, principal SlackDecision, fn func(*decider) error) (Result, error) {
	if err := e.checkPermission(ctx, actor); err != nil {
		return Result{}, err
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if (op.op != "confirm" && op.op != "decline") || requestID != "slack:"+op.proposalID+":"+op.op || AuthFrom(ctx) != nil {
		return Result{}, fail(CodeForbidden, "invalid Slack decision")
	}
	p := e.state.Proposal(op.proposalID)
	if p == nil || actor != p.Addressee || !p.slack.Buttons || p.slack.Team != principal.Team ||
		p.slack.Recipient != principal.User || p.slack.Channel != principal.Channel || p.slack.TS != principal.TS {
		return Result{}, fail(CodeForbidden, "invalid Slack decision receipt")
	}
	audit := SlackDecisionAudit{Via: "slack", SlackTeam: principal.Team, SlackUser: principal.User}
	if start, exists := e.requestStart(requestID); exists {
		var prior []Event
		for index := start; index < len(e.events) && e.events[index].ID == eventID(requestID, index-start); index++ {
			ev := e.events[index]
			prior = append(prior, ev)
			var decision actionClosed
			if ((op.op == "confirm" && ev.Type == EvActionConfirmed) || (op.op == "decline" && ev.Type == EvActionClosed)) &&
				json.Unmarshal(ev.Data, &decision) == nil && ev.Actor == actor && decision.ProposalID == p.ID &&
				decision.SlackDecisionAudit != nil && *decision.SlackDecisionAudit == audit &&
				(op.op == "confirm" || decision.Status == proposalDeclined) {
				return Result{Events: prior, Duplicate: true}, nil
			}
		}
		return Result{}, fail(CodeConflict, "request ID belongs to a different decision")
	}
	d := e.newDecider(e.clock(), actor, requestID)
	d.slackDecision = &audit
	if err := fn(d); err != nil {
		return Result{}, err
	}
	return e.commit(ctx, d)
}

func (d *decider) checkSlackTier(p *Proposal) error {
	if d.slackDecision != nil {
		if tier, known := d.s.slackTier(p); !known || tier >= 3 {
			return fail(CodeForbidden, "proposal tier requires the board")
		}
	}
	return nil
}
