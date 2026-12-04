package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listProposalsInput struct {
	All bool `json:"all,omitempty"`
}

type proposalIDInput struct {
	ProposalID string `json:"proposal_id"`
}

type proposeActionInput struct {
	Kind   string  `json:"kind" jsonschema:"answer or plan_approve"`
	FlagID *string `json:"flag_id,omitempty"`
	ItemID *string `json:"item_id,omitempty"`
	Answer *string `json:"answer,omitempty"`
	Tier   *int    `json:"tier,omitempty"`
	Note   string  `json:"note,omitempty"`
}

type closeProposalInput struct {
	proposalIDInput
	Reason string `json:"reason,omitempty"`
}

type actionTarget struct {
	ItemID, Title string
	Flag          flow.Flag
	Revision      int64
	Tier          int
	Slices        []flow.SliceSpec
	Decisions     []flow.PlanDecision
}

type proposeActionPin struct {
	Request flow.ProposalRequest
	Target  actionTarget
}

type confirmProposalPin struct {
	Proposal flow.Proposal
	Target   actionTarget
}

func (s *mcpSession) registerProposalTools(server *mcp.Server, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_proposals", Description: "List your action proposals; operators can include redacted non-party records.", Annotations: readOnly}, s.listProposals)
	mcp.AddTool(server, &mcp.Tool{Name: "get_proposal", Description: "Read an action proposal by ID.", Annotations: readOnly}, s.getProposal)
	mcp.AddTool(server, confirmedWriteTool("propose_action", "Draft an answer or plan-approval proposal after reviewing the resolved target."),
		verifiedConfirmedTool(s, "propose_action", prepareProposeAction, commitProposeAction))
	mcp.AddTool(server, confirmedWriteTool("confirm_proposal", "Review and apply a pending action proposal as its authorized addressee."),
		verifiedConfirmedTool(s, "confirm_proposal", prepareConfirmProposal, commitConfirmProposal))
	for _, op := range []string{"decline", "withdraw"} {
		name := op + "_proposal"
		mcp.AddTool(server, confirmedWriteTool(name, "Confirm whether to "+op+" an action proposal, with an editable reason."),
			verifiedConfirmedTool(s, name, prepareCloseProposal(op), commitCloseProposal(op)))
	}
}

func (s *mcpSession) listProposals(ctx context.Context, _ *mcp.CallToolRequest, input listProposalsInput) (*mcp.CallToolResult, any, error) {
	path := proposalPath
	if input.All {
		path += "?all=1"
	}
	var proposals json.RawMessage
	if err := s.app.client.Get(ctx, path, &proposals); err != nil {
		return s.verifiedToolError(err)
	}
	return s.reply(proposals)
}

func proposalByIDPath(id string) (string, error) {
	segment, err := mcpRecordIDSegment(id, "proposal_id")
	if err != nil {
		return "", err
	}
	return proposalPath + "/" + segment, nil
}

func (s *mcpSession) getProposal(ctx context.Context, _ *mcp.CallToolRequest, input proposalIDInput) (*mcp.CallToolResult, any, error) {
	path, err := proposalByIDPath(input.ProposalID)
	if err != nil {
		return s.fail(err)
	}
	var proposal json.RawMessage
	if err := s.app.client.Get(ctx, path, &proposal); err != nil {
		return s.verifiedToolError(err)
	}
	return s.reply(proposal)
}

func openProposalFlag(board api.Board, id string) (flow.Flag, error) {
	index := slices.IndexFunc(board.Flags, func(flag flow.Flag) bool { return flag.ID == id && !flag.Closed })
	if index < 0 {
		return flow.Flag{}, proposalConflict("the pinned ask %s is not open on the board", sourceMetadata(id))
	}
	return board.Flags[index], nil
}

func proposalConflict(format string, args ...any) error {
	return &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf(format, args...)}
}

func (input proposeActionInput) proposalRequest() (flow.ProposalRequest, error) {
	req := flow.ProposalRequest{Kind: input.Kind, Note: input.Note}
	switch req.Kind {
	case flow.ProposalAnswer:
		if input.FlagID == nil || strings.TrimSpace(*input.FlagID) == "" || input.Answer == nil || strings.TrimSpace(*input.Answer) == "" || input.ItemID != nil || input.Tier != nil {
			return req, fmt.Errorf("answer proposals need flag_id and answer, not item_id or tier")
		}
		req.FlagID = *input.FlagID
		req.Args, _ = json.Marshal(map[string]string{"answer": *input.Answer})
	case flow.ProposalPlanApprove:
		if input.ItemID == nil || strings.TrimSpace(*input.ItemID) == "" || input.FlagID != nil || input.Answer != nil {
			return req, fmt.Errorf("plan_approve proposals need item_id and optional tier, not flag_id or answer")
		}
		req.ItemID = *input.ItemID
		req.Args = json.RawMessage(`{}`)
		if input.Tier != nil {
			if *input.Tier < 0 || *input.Tier > 3 {
				return req, fmt.Errorf("tier must be between 0 and 3")
			}
			req.Args, _ = json.Marshal(map[string]int{"tier": *input.Tier})
		}
	default:
		return req, fmt.Errorf("kind must be answer or plan_approve")
	}
	return req, nil
}

func prepareProposeAction(ctx context.Context, client api.Client, _ string, input proposeActionInput) (confirmation[proposeActionPin], error) {
	var preview confirmation[proposeActionPin]
	req, err := input.proposalRequest()
	if err != nil {
		return preview, err
	}
	if err := client.Get(ctx, proposalPath, nil); err != nil {
		return preview, err
	}
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return preview, err
	}
	var target actionTarget
	var message strings.Builder
	fmt.Fprintf(&message, "Propose %s?\n", req.Kind)
	if req.Kind == flow.ProposalAnswer {
		target.Flag, err = openProposalFlag(board, req.FlagID)
		if err != nil {
			return preview, err
		}
		target.ItemID = target.Flag.Subject.ID
		if target.Flag.Subject.Kind == flow.SubjectSlice {
			slice := inboxSlice(board, target.Flag.Subject.ID)
			if slice == nil {
				return preview, proposalConflict("the pinned ask's slice %s is not on the board", sourceMetadata(target.Flag.Subject.ID))
			}
			target.ItemID = slice.ItemID
		}
		fmt.Fprintf(&message, "Question: %s\nAnswer: %s\n", sourceMetadata(target.Flag.Question), sourceMetadata(*input.Answer))
	} else {
		item := boardItem(board, req.ItemID)
		if item == nil || item.Status != flow.ItemPlanning || len(item.Proposal) == 0 {
			return preview, proposalConflict("item %s has no pending plan on the board", sourceMetadata(req.ItemID))
		}
		plan := board.Proposals[item.ID]
		if plan.FlagID == "" || plan.Revision != item.ProposalRevision {
			return preview, proposalConflict("item %s has no open approval ask for its current plan on the board", sourceMetadata(req.ItemID))
		}
		flag, err := openProposalFlag(board, plan.FlagID)
		if err != nil {
			return preview, err
		}
		if flag.Ask != flow.AskApprove || flag.Subject != (flow.Subject{Kind: flow.SubjectItem, ID: item.ID}) {
			return preview, proposalConflict("the approval ask for %s does not match its current plan on the board", sourceMetadata(item.ID))
		}
		target = actionTarget{ItemID: item.ID, Title: item.Title, Flag: flag, Revision: item.ProposalRevision, Tier: item.PredictedTier, Slices: item.Proposal}
		if input.Tier != nil {
			target.Tier = *input.Tier
		}
		fmt.Fprintf(&message, "Plan: %s\nRevision: %d\nTier: %d\n", sourceMetadata(target.Title), target.Revision, target.Tier)
	}
	fmt.Fprintf(&message, "Item: %s\nAsk: %s (%s %s)\nAddressee: %s\nNote: %s",
		sourceMetadata(target.ItemID), sourceMetadata(target.Flag.ID), sourceMetadata(target.Flag.Subject.Kind), sourceMetadata(target.Flag.Subject.ID),
		sourceMetadata(target.Flag.Owner), sourceMetadata(req.Note))
	return confirmation[proposeActionPin]{pin: proposeActionPin{Request: req, Target: target}, message: message.String()}, nil
}

func prepareConfirmProposal(ctx context.Context, client api.Client, _ string, input proposalIDInput) (confirmation[confirmProposalPin], error) {
	var preview confirmation[confirmProposalPin]
	path, err := proposalByIDPath(input.ProposalID)
	if err != nil {
		return preview, err
	}
	var proposal flow.Proposal
	if err := client.Get(ctx, path, &proposal); err != nil {
		return preview, err
	}
	if proposal.Redacted {
		return preview, proposalConflict("proposal %s is redacted; only the addressee can confirm it", sourceMetadata(proposal.ID))
	}
	if proposal.Status != "pending" {
		return preview, proposalConflict("proposal %s is not pending (%s)", sourceMetadata(proposal.ID), sourceMetadata(proposal.Status))
	}
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return preview, err
	}
	var target actionTarget
	var ask *flow.Flag
	var item *flow.Item
	switch proposal.Kind {
	case flow.ProposalAnswer:
		target.Flag, err = openProposalFlag(board, proposal.FlagID)
		if err != nil {
			return preview, err
		}
		ask = &target.Flag
	case flow.ProposalPlanApprove:
		item = boardItem(board, proposal.ItemID)
		if item == nil {
			return preview, proposalConflict("item %s is not on the board for pinned plan revision %d", sourceMetadata(proposal.ItemID), proposal.PlanSeq)
		}
		if len(item.Proposal) == 0 || item.ProposalRevision != proposal.PlanSeq {
			return preview, proposalConflict("item %s does not show pinned plan revision %d (board revision %d)", sourceMetadata(proposal.ItemID), proposal.PlanSeq, item.ProposalRevision)
		}
		target = actionTarget{ItemID: item.ID, Title: item.Title, Revision: item.ProposalRevision, Slices: item.Proposal, Decisions: item.ProposalDecisions}
	default:
		return preview, fmt.Errorf("cannot preview proposal kind %q", sourceMetadata(proposal.Kind))
	}
	var message strings.Builder
	message.WriteString("Confirm and apply this proposal?\n")
	writeConfirmPreview(&message, proposal, ask, item)
	return confirmation[confirmProposalPin]{pin: confirmProposalPin{Proposal: proposal, Target: target}, message: message.String()}, nil
}

func prepareCloseProposal(op string) func(context.Context, api.Client, string, closeProposalInput) (confirmation[string], error) {
	return func(ctx context.Context, client api.Client, _ string, input closeProposalInput) (confirmation[string], error) {
		path, err := proposalByIDPath(input.ProposalID)
		if err != nil {
			return confirmation[string]{}, err
		}
		if err := client.Get(ctx, proposalPath, nil); err != nil {
			return confirmation[string]{}, err
		}
		return confirmation[string]{pin: path, message: fmt.Sprintf("Confirm whether to %s proposal %s.", op, sourceMetadata(input.ProposalID)), edit: "reason", value: input.Reason}, nil
	}
}

func commitProposeAction(ctx context.Context, client api.Client, _ string, pin proposeActionPin, _, nonce string) (any, error) {
	return postMCPRecord(ctx, client, proposalPath, nonce, pin.Request, flow.EvActionProposed, "proposal_id", "")
}

func commitConfirmProposal(ctx context.Context, client api.Client, _ string, pin confirmProposalPin, _, nonce string) (any, error) {
	path, err := proposalByIDPath(pin.Proposal.ID)
	if err != nil {
		return nil, err
	}
	return postMCPRecord(ctx, client, path+"/confirm", nonce, struct{}{}, flow.EvActionConfirmed, "proposal_id", "")
}

func commitCloseProposal(op string) func(context.Context, api.Client, string, string, string, string) (any, error) {
	return func(ctx context.Context, client api.Client, _ string, path, reason, nonce string) (any, error) {
		return postMCPRecord(ctx, client, path+"/"+op, nonce, map[string]string{"reason": reason}, flow.EvActionClosed, "proposal_id", "")
	}
}
