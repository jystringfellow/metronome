package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type SlackReceipt struct {
	Team      string `json:"team_id"`
	Channel   string `json:"channel"`
	TS        string `json:"ts"`
	Revision  int64  `json:"revision"`
	Recipient string `json:"recipient_id,omitempty"`
	Buttons   bool   `json:"buttons,omitempty"`
}

type SlackProposal struct {
	ID, Addressee, Status string
	Revision              int64
	Applied               bool
	ButtonsEligible       bool
	Receipt               SlackReceipt
}

type slackDelivery struct {
	ProposalID string `json:"proposal_id"`
	Operation  string `json:"operation"`
	SlackReceipt
}

func (s *State) slackProposal(proposal *Proposal, now time.Time) SlackProposal {
	status, reason := s.ProposalStatus(proposal, now)
	revision := proposal.revision
	if status == proposalStale && proposal.Status == proposalPending {
		if flag := s.Flags[proposal.FlagID]; flag != nil {
			revision = max(revision, flag.closedRevision)
		}
		if proposal.Kind == ProposalPlanApprove {
			if item := s.Items[proposal.ItemID]; item != nil {
				revision = max(revision, item.ProposalRevision)
			}
		}
	}
	if reason == ProposalStaleTimedOut {
		status = "expired"
	}
	tier, known := s.slackTier(proposal)
	return SlackProposal{ID: proposal.ID, Addressee: proposal.Addressee, Status: status, Revision: revision, Receipt: proposal.slack,
		ButtonsEligible: status == proposalPending && known && tier < 3}
}

func (e *Engine) slackProposal(proposal *Proposal, now time.Time) SlackProposal {
	view := e.state.slackProposal(proposal, now)
	for _, id := range proposal.Events {
		if index, ok := e.byID[id]; ok {
			event := e.events[index]
			if (proposal.Kind == ProposalAnswer && event.Type == EvFlagResolved) ||
				(proposal.Kind == ProposalPlanApprove && event.Type == EvPlanApproved) {
				view.Applied = true
				view.Revision = max(view.Revision, event.Seq)
			}
		}
	}
	return view
}

func (e *Engine) SlackProposals() []SlackProposal {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.uncertainSlackReceipt != nil {
		return nil
	}
	var views []SlackProposal
	now := e.clock()
	for _, proposal := range e.state.AllProposals() {
		view := e.slackProposal(proposal, now)
		if (view.Receipt == (SlackReceipt{}) && view.Status == proposalPending) ||
			(view.Receipt != (SlackReceipt{}) && view.Revision > view.Receipt.Revision) {
			views = append(views, view)
		}
	}
	return views
}

func (e *Engine) SlackProposal(id string) (SlackProposal, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	proposal := e.state.Proposal(id)
	if proposal == nil {
		return SlackProposal{}, false
	}
	return e.slackProposal(proposal, e.clock()), true
}

func (e *Engine) SlackProposalDeliveryCurrent(candidate SlackProposal) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.uncertainSlackReceipt != nil {
		return false
	}
	proposal := e.state.Proposal(candidate.ID)
	return proposal != nil && candidate == e.slackProposal(proposal, e.clock())
}

func SlackRequestID(id string, update bool, revision int64) string {
	if update {
		return fmt.Sprintf("slack:update:%s:%d", id, revision)
	}
	return "slack:post:" + id
}

func (e *Engine) RecordSlackDelivery(ctx context.Context, id string, update bool, receipt SlackReceipt) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	operation := "post"
	if update {
		operation = "update"
	}
	requestID := SlackRequestID(id, update, receipt.Revision)
	delivery := slackDelivery{ProposalID: id, Operation: operation, SlackReceipt: receipt}
	if index, ok := e.requestStart(requestID); ok {
		event := e.events[index]
		var prior slackDelivery
		if event.Type != EvSlackDelivery || json.Unmarshal(event.Data, &prior) != nil || prior != delivery ||
			(index+1 < len(e.events) && e.events[index+1].ID == eventID(requestID, 1)) {
			return Result{}, fail(CodeConflict, "Slack delivery key belongs to a different receipt")
		}
		return Result{Duplicate: true, Events: []Event{event}}, nil
	}
	proposal := e.state.Proposal(id)
	now := e.clock()
	if proposal == nil || receipt.Revision > e.slackProposal(proposal, now).Revision || !validSlackReceipt(proposal, delivery) {
		return Result{}, fail(CodeConflict, "Slack delivery receipt does not match the proposal")
	}
	decider := e.newDecider(now, "metronome", requestID)
	decider.emit(EvSlackDelivery, delivery)
	return e.commit(context.WithValue(ctx, authContextKey{}, (*EventAuth)(nil)), decider)
}

func validSlackReceipt(proposal *Proposal, delivery slackDelivery) bool {
	prior, next := proposal.slack, delivery.SlackReceipt
	if next.Team == "" || next.Channel == "" || next.TS == "" || next.Revision <= 0 || next.Revision <= prior.Revision || (next.Buttons && next.Recipient == "") {
		return false
	}
	if delivery.Operation == "post" {
		return prior == (SlackReceipt{}) && next.Revision <= proposal.revision
	}
	prior.Revision = next.Revision
	return delivery.Operation == "update" && prior == next
}

func (s *State) applySlackDelivery(event Event) error {
	var delivery slackDelivery
	if err := json.Unmarshal(event.Data, &delivery); err != nil {
		return err
	}
	proposal := s.Proposal(delivery.ProposalID)
	if proposal == nil || !validSlackReceipt(proposal, delivery) || delivery.Revision >= event.Seq {
		return fail(CodeConflict, "invalid Slack delivery receipt")
	}
	proposal.slack = delivery.SlackReceipt
	return nil
}
