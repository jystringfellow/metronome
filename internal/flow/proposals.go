package flow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

const (
	ProposalAnswer        = "answer"
	ProposalPlanApprove   = "plan_approve"
	ProposalStaleTimedOut = "timed_out"

	proposalPending   = "pending"
	proposalConfirmed = "confirmed"
	proposalDeclined  = "declined"
	proposalWithdrawn = "withdrawn"
	proposalStale     = "stale"
)

type ProposalRequest struct {
	Kind   string          `json:"kind"`
	FlagID string          `json:"flag_id,omitempty"`
	ItemID string          `json:"item_id,omitempty"`
	Args   json.RawMessage `json:"args"`
	Note   string          `json:"note,omitempty"`
}

type ProposalActor struct {
	Actor   string `json:"actor"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type Proposal struct {
	revision    int64
	slack       SlackReceipt
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	ItemID      string          `json:"item_id"`
	FlagID      string          `json:"flag_id"`
	Addressee   string          `json:"addressee"`
	PlanSeq     int64           `json:"plan_seq,omitempty"`
	Args        json.RawMessage `json:"args,omitempty"`
	Note        string          `json:"note,omitempty"`
	Proposer    ProposalActor   `json:"proposer"`
	ProposedAt  time.Time       `json:"proposed_at"`
	Status      string          `json:"status"`
	StaleReason string          `json:"stale_reason,omitempty"`
	ClosedBy    string          `json:"closed_by,omitempty"`
	ClosedAt    *time.Time      `json:"closed_at,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Events      []string        `json:"events,omitempty"`
	Redacted    bool            `json:"redacted,omitempty"`
}

type proposalRef struct {
	ProposalID string `json:"proposal_id"`
	Kind       string `json:"kind"`
	ItemID     string `json:"item_id"`
	FlagID     string `json:"flag_id"`
	Addressee  string `json:"addressee"`
}

type actionProposed struct {
	proposalRef
	PlanSeq int64           `json:"plan_seq,omitempty"`
	Args    json.RawMessage `json:"args"`
	Note    string          `json:"note,omitempty"`
}

type actionConfirmed struct {
	proposalRef
	*SlackDecisionAudit
	Events []string `json:"events"`
}

type actionClosed struct {
	proposalRef
	*SlackDecisionAudit
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func (p *Proposal) ref() proposalRef {
	return proposalRef{ProposalID: p.ID, Kind: p.Kind, ItemID: p.ItemID, FlagID: p.FlagID, Addressee: p.Addressee}
}

func (p *Proposal) IsParty(actor string) bool {
	return actor == p.Proposer.Actor || actor == p.Addressee
}

func (s *State) Proposal(id string) *Proposal { return s.Proposals[id] }

func (s *State) ProposalForEvent(id string) *Proposal { return s.Proposals[s.proposalEvents[id]] }

func (s *State) AllProposals() []*Proposal {
	out := make([]*Proposal, 0, len(s.Proposals))
	for _, proposal := range s.Proposals {
		out = append(out, proposal)
	}
	slices.SortFunc(out, func(left, right *Proposal) int {
		if len(left.ID) != len(right.ID) {
			return cmp.Compare(len(left.ID), len(right.ID))
		}
		return cmp.Compare(left.ID, right.ID)
	})
	return out
}

func (s *State) ProposalsFor(actor string) []*Proposal {
	return slices.DeleteFunc(s.AllProposals(), func(p *Proposal) bool { return !p.IsParty(actor) })
}

func (s *State) ProposalStatus(p *Proposal, now time.Time) (string, string) {
	if p.Status != proposalPending {
		return p.Status, ""
	}
	flag := s.Flags[p.FlagID]
	if flag != nil && ((flag.Closed && flag.Outcome == "timed_out") || flag.answerTimedOut(now)) {
		return proposalStale, ProposalStaleTimedOut
	}
	if flag == nil || flag.Closed || flag.Owner != p.Addressee {
		return proposalStale, ""
	}
	if p.Kind == ProposalPlanApprove {
		it := s.Items[p.ItemID]
		if it == nil || it.Status != ItemPlanning || len(it.Proposal) == 0 || it.ProposalRevision != p.PlanSeq || it.ProposalFlag != p.FlagID {
			return proposalStale, ""
		}
	}
	return proposalPending, ""
}

func (s *State) applyProposal(e Event) error {
	if e.Type == EvActionProposed {
		var data actionProposed
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return err
		}
		if s.Proposals[data.ProposalID] != nil || e.Auth == nil || data.ProposalID == "" {
			return fail(CodeConflict, "invalid or repeated proposal %s", data.ProposalID)
		}
		s.Proposals[data.ProposalID] = &Proposal{
			ID: data.ProposalID, Kind: data.Kind, ItemID: data.ItemID, FlagID: data.FlagID,
			Addressee: data.Addressee, PlanSeq: data.PlanSeq, Args: data.Args, Note: data.Note,
			Proposer:   ProposalActor{Actor: e.Actor, Issuer: e.Auth.Issuer, Subject: e.Auth.Subject},
			ProposedAt: e.At, Status: proposalPending,
			revision: e.Seq,
		}
		s.proposalEvents[e.ID] = data.ProposalID
		return nil
	}
	var data struct {
		actionClosed
		Events []string `json:"events"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return err
	}
	p := s.Proposals[data.ProposalID]
	if p == nil {
		return errUnknown("proposal", data.ProposalID)
	}
	if p.Status != proposalPending {
		return fail(CodeConflict, "proposal %s is %s", p.ID, p.Status)
	}
	if e.Type == EvActionConfirmed {
		p.Status, p.Events = proposalConfirmed, data.Events
		for _, id := range data.Events {
			s.proposalEvents[id] = p.ID
		}
	} else {
		p.Status, p.Reason = data.Status, data.Reason
	}
	p.ClosedBy, p.ClosedAt = e.Actor, &e.At
	p.revision = e.Seq
	s.proposalEvents[e.ID] = p.ID
	return nil
}

type proposalOp struct {
	op         string
	proposalID string
}

func (e *Engine) proposalReplay(ctx context.Context, actor, requestID string, start int, op proposalOp) (string, error) {
	for index := start; index < len(e.events) && e.events[index].ID == eventID(requestID, index-start); index++ {
		ev := e.events[index]
		var marker string
		var data actionClosed
		switch ev.Type {
		case EvActionProposed:
			marker = "propose"
		case EvActionConfirmed:
			marker = "confirm"
		case EvActionClosed:
		default:
			continue
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return "", err
		}
		if ev.Type == EvActionClosed {
			switch data.Status {
			case proposalDeclined:
				marker = "decline"
			case proposalWithdrawn:
				marker = "withdraw"
			default:
				continue
			}
		}
		if op.op == "" {
			return "", fail(CodeConflict, "request ID belongs to a proposal operation")
		}
		auth := VerifiedAuth(ctx)
		if op.op == marker && auth != nil && ev.Auth != nil && auth.Issuer == ev.Auth.Issuer && auth.Subject == ev.Auth.Subject {
			if marker == "propose" && index == start {
				return data.ProposalID, nil
			}
			if marker != "propose" && op.proposalID == data.ProposalID && actor == ev.Actor {
				return "", nil
			}
		}
		break
	}
	if op.op == "" {
		return "", nil
	}
	return "", fail(CodeConflict, "request ID was already used by a different operation, proposal or caller")
}

func (e *Engine) executeProposal(ctx context.Context, actor, requestID string, op proposalOp, fn func(*decider) error) (Result, error) {
	if principal, ok := ctx.Value(slackDecisionKey{}).(SlackDecision); ok {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.executeSlackDecision(ctx, actor, requestID, op, principal, fn)
	}
	if VerifiedAuth(ctx) == nil {
		return Result{}, fail(CodeForbidden, "proposals need a verified sign-in")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executeScoped(ctx, actor, requestID, "", false, op, nil, fn)
}

type answerArgs struct {
	Answer string `json:"answer"`
}

type approvalArgs struct {
	Tier int `json:"tier"`
}

func decodeProposalArgs(raw json.RawMessage, target any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return fail(CodeInvalid, "proposal args must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fail(CodeInvalid, "proposal args: %v", err)
	}
	return nil
}

func (d *decider) nextProposalID() string { return fmt.Sprintf("P%d", len(d.s.Proposals)+1) }

func (e *Engine) ProposeAction(ctx context.Context, actor, requestID string, req ProposalRequest) (Result, error) {
	ctx = withPermission(ctx, func(st *State, actor string) error {
		if !e.cfg.SignIn || req.Kind != ProposalPlanApprove {
			return nil
		}
		if it := st.Items[req.ItemID]; it != nil {
			if flag := st.Flags[it.ProposalFlag]; flag != nil && !canApprovePlan(st, e.cfg, it, flag.Owner) {
				return fail(CodeForbidden, "plan approval addressee requires an active item-owner role or distinct named approver")
			}
		}
		return nil
	})
	return e.executeProposal(ctx, actor, requestID, proposalOp{op: "propose"}, func(d *decider) error {
		if !ValidActor(actor) || !validNoteText(req.Note) {
			return fail(CodeInvalid, "invalid proposer or proposal note")
		}
		data := actionProposed{proposalRef: proposalRef{ProposalID: d.nextProposalID(), Kind: req.Kind}, Note: req.Note}
		var err error
		switch req.Kind {
		case ProposalAnswer:
			err = d.prepareAnswer(req, &data)
		case ProposalPlanApprove:
			err = d.preparePlanApproval(req, &data)
		default:
			err = fail(CodeInvalid, "unknown proposal kind %q", req.Kind)
		}
		if err != nil {
			return err
		}
		d.emit(EvActionProposed, data)
		d.proposalID = data.ProposalID
		return nil
	})
}

func (d *decider) prepareAnswer(req ProposalRequest, data *actionProposed) error {
	if req.FlagID == "" || req.ItemID != "" {
		return fail(CodeInvalid, "answer proposals need flag_id, not item_id")
	}
	var args answerArgs
	if err := decodeProposalArgs(req.Args, &args); err != nil {
		return err
	}
	if args.Answer == "" || !validNoteText(args.Answer) {
		return fail(CodeInvalid, "invalid proposal answer")
	}
	f := d.s.Flags[req.FlagID]
	if f == nil {
		return errUnknown("flag", req.FlagID)
	}
	if f.Closed || f.Ask == AskApprove || f.Ask == AskAutoMergeHold || f.Ask == AskMerge || f.Ask == AskReview || f.Ask == AskReply {
		return fail(CodeConflict, "flag %s cannot take an answer proposal", f.ID)
	}
	itemID := f.Subject.ID
	switch f.Subject.Kind {
	case SubjectItem:
	case SubjectSlice:
		slice := d.s.Slices[f.Subject.ID]
		if slice == nil {
			return errUnknown("slice", f.Subject.ID)
		}
		itemID = slice.ItemID
	default:
		return fail(CodeConflict, "flag %s cannot take an answer proposal", f.ID)
	}
	if it := d.s.Items[itemID]; it != nil && it.ReleaseSignoff == f.ID {
		return fail(CodeConflict, "flag %s asks for release sign-off", f.ID)
	}
	data.ItemID, data.FlagID, data.Addressee = itemID, f.ID, f.Owner
	data.Args, _ = json.Marshal(args)
	return nil
}

func (d *decider) preparePlanApproval(req ProposalRequest, data *actionProposed) error {
	if req.ItemID == "" || req.FlagID != "" {
		return fail(CodeInvalid, "plan_approve proposals need item_id, not flag_id")
	}
	var input struct {
		Tier *int `json:"tier"`
	}
	if err := decodeProposalArgs(req.Args, &input); err != nil {
		return err
	}
	if input.Tier != nil && (*input.Tier < 0 || *input.Tier > 3) {
		return fail(CodeInvalid, "tier %d, want 0 to 3", *input.Tier)
	}
	it, err := d.planningItem(req.ItemID)
	if err != nil {
		return err
	}
	flag := d.s.Flags[it.ProposalFlag]
	if len(it.Proposal) == 0 || flag == nil || flag.Closed || flag.Ask != AskApprove || flag.Subject != (Subject{Kind: SubjectItem, ID: it.ID}) {
		return fail(CodeConflict, "item %s has no open approval ask for its current plan", it.ID)
	}
	if d.cfg.SignIn && !canApprovePlan(d.s, d.cfg, it, flag.Owner) {
		return fail(CodeForbidden, "plan approval requires an item owner with an active workstream role or a distinct named approver")
	}
	if err := d.s.planApprovalRefusal(it, flag.Owner); err != nil {
		return err
	}
	tier := it.PredictedTier
	if input.Tier != nil {
		tier = *input.Tier
	}
	data.ItemID, data.FlagID, data.Addressee, data.PlanSeq = it.ID, flag.ID, flag.Owner, it.ProposalRevision
	data.Args, _ = json.Marshal(approvalArgs{Tier: tier})
	return nil
}

func (e *Engine) ConfirmAction(ctx context.Context, actor, requestID, proposalID string) (Result, error) {
	baseCtx := ctx
	ctx = withPermission(ctx, func(st *State, actor string) error {
		p := st.Proposal(proposalID)
		if p == nil {
			return nil
		}
		if e.cfg.SignIn && actor != p.Addressee {
			return fail(CodeForbidden, "only the addressee can confirm a proposal")
		}
		kind, subject := "answer", Subject{ID: p.FlagID}
		if p.Kind == ProposalPlanApprove {
			kind, subject = "approve", Subject{Kind: SubjectItem, ID: p.ItemID}
		}
		return e.checkPermission(e.requirePermission(baseCtx, kind, subject, ""), actor)
	})
	return e.executeProposal(ctx, actor, requestID, proposalOp{op: "confirm", proposalID: proposalID}, func(d *decider) error {
		p := d.s.Proposal(proposalID)
		if p == nil {
			return errUnknown("proposal", proposalID)
		}
		if actor != p.Addressee {
			return fail(CodeForbidden, "only the addressee can confirm a proposal")
		}
		if status, _ := d.s.ProposalStatus(p, d.now); status != proposalPending {
			return fail(CodeConflict, "proposal %s is %s", p.ID, status)
		}
		if err := d.checkSlackTier(p); err != nil {
			return err
		}
		switch p.Kind {
		case ProposalAnswer:
			var args answerArgs
			if err := json.Unmarshal(p.Args, &args); err != nil {
				return err
			}
			if err := d.resolveFlag(d.s.Flags[p.FlagID], args.Answer, ""); err != nil {
				return err
			}
		case ProposalPlanApprove:
			var args approvalArgs
			if err := json.Unmarshal(p.Args, &args); err != nil {
				return err
			}
			it := d.s.Items[p.ItemID]
			if d.cfg.SignIn && !canApprovePlan(d.s, d.cfg, it, actor) {
				return fail(CodeForbidden, "plan approval requires an item owner with an active workstream role or a distinct named approver")
			}
			if err := d.s.planApprovalRefusal(it, actor); err != nil {
				return err
			}
			d.approvePlan(it, args.Tier, p.PlanSeq, nil, &args.Tier)
		default:
			return fail(CodeInvalid, "unknown proposal kind %q", p.Kind)
		}
		ids := make([]string, 0, len(d.events))
		for _, ev := range d.events {
			ids = append(ids, ev.ID)
		}
		d.emit(EvActionConfirmed, actionConfirmed{proposalRef: p.ref(), Events: ids, SlackDecisionAudit: d.slackDecision})
		return nil
	})
}

func (e *Engine) DeclineAction(ctx context.Context, actor, requestID, proposalID, reason string) (Result, error) {
	return e.closeProposal(ctx, actor, requestID, proposalOp{op: "decline", proposalID: proposalID}, proposalDeclined, reason)
}

func (e *Engine) WithdrawAction(ctx context.Context, actor, requestID, proposalID, reason string) (Result, error) {
	return e.closeProposal(ctx, actor, requestID, proposalOp{op: "withdraw", proposalID: proposalID}, proposalWithdrawn, reason)
}

func (e *Engine) closeProposal(ctx context.Context, actor, requestID string, op proposalOp, status, reason string) (Result, error) {
	ctx = withPermission(ctx, func(st *State, actor string) error {
		if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
			return fail(CodeForbidden, "proposal decline/withdraw requires the addressee, proposer or operator, without a run token")
		}
		p := st.Proposal(op.proposalID)
		if p == nil {
			return nil
		}
		allowed, role := p.Addressee, "addressee"
		if status == proposalWithdrawn {
			allowed, role = p.Proposer.Actor, "proposer"
		}
		if actor != allowed && !e.cfg.isOperator(actor) {
			return fail(CodeForbidden, "proposal %s requires its %s or an instance operator", op.op, role)
		}
		return nil
	})
	return e.executeProposal(ctx, actor, requestID, op, func(d *decider) error {
		p := d.s.Proposal(op.proposalID)
		if p == nil {
			return errUnknown("proposal", op.proposalID)
		}
		allowed := p.Addressee
		if status == proposalWithdrawn {
			allowed = p.Proposer.Actor
		}
		if actor != allowed && !d.cfg.isOperator(actor) {
			return fail(CodeForbidden, "cannot %s proposal %s", op.op, p.ID)
		}
		if current, _ := d.s.ProposalStatus(p, d.now); current != proposalPending {
			return fail(CodeConflict, "proposal %s is %s", p.ID, current)
		}
		if err := d.checkSlackTier(p); err != nil {
			return err
		}
		if !validNoteText(reason) {
			return fail(CodeInvalid, "invalid proposal close reason")
		}
		d.emit(EvActionClosed, actionClosed{proposalRef: p.ref(), Status: status, Reason: reason, SlackDecisionAudit: d.slackDecision})
		return nil
	})
}
