package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *mcpSession) checkWriteScope() error {
	s.mu.Lock()
	held := len(s.runs) != 0
	s.mu.Unlock()
	if held {
		return errors.New("inbox writes are not available while this MCP session holds a run")
	}
	if !s.write || s.runner != "" || s.app.credentials.getenv("METRONOME_RUNNER") != "" || s.app.credentials.getenv("METRONOME_RUN_TOKEN") != "" {
		return errors.New("inbox writes require metronome mcp --write without a runner or run token")
	}
	return nil
}

func (s *mcpSession) writeGuard(ctx context.Context) (api.Client, error) {
	if err := s.checkWriteScope(); err != nil {
		return api.Client{}, err
	}
	client := *s.app.client
	token, err := s.app.credentials.token(ctx, client.BaseURL)
	if err != nil {
		return api.Client{}, err
	}
	if strings.HasPrefix(token, flow.RunTokenPrefix) {
		return api.Client{}, errors.New("a run token cannot perform inbox writes")
	}
	client.Token = func(context.Context) (string, error) { return token, nil }
	return client, nil
}

type inboxAskInput struct {
	AskID string `json:"ask_id"`
}

type answerAskInput struct {
	AskID  string `json:"ask_id"`
	Answer string `json:"answer"`
}

type planInput struct {
	ItemID    string                  `json:"item_id"`
	Revision  *int64                  `json:"revision,omitempty"`
	Decisions []flow.DecisionOverride `json:"decisions,omitempty" jsonschema:"answer overrides by 1-based decision number; cannot change answers that affect slices"`
}

type sendBackInput struct {
	ItemID   string `json:"item_id"`
	Reason   string `json:"reason"`
	Revision *int64 `json:"revision,omitempty"`
}

type askPin struct {
	Flag     flow.Flag
	Revision int64
}

type planPin struct {
	ItemID    string
	Revision  int64
	Tier      int
	Overrides []flow.DecisionOverride
}

func (s *mcpSession) registerInboxWrites(server *mcp.Server) {
	destructive := true
	annotations := &mcp.ToolAnnotations{DestructiveHint: &destructive}
	mcp.AddTool(server, &mcp.Tool{Name: "answer_ask", Description: "Answer an open ask in my_inbox after the person confirms.", Annotations: annotations},
		confirmedTool(s, "answer_ask", prepareAnswer, commitAnswer))
	mcp.AddTool(server, &mcp.Tool{Name: "approve_plan", Description: "Approve a proposed plan at the displayed revision and tier after the person confirms.", Annotations: annotations},
		confirmedTool(s, "approve_plan", prepareApproval, commitApproval))
	mcp.AddTool(server, &mcp.Tool{Name: "send_back_plan", Description: "Send back an automatically approved plan before any slice is claimed or has a PR, after the person confirms.", Annotations: annotations},
		confirmedTool(s, "send_back_plan", prepareSendBack, commitSendBack))
	mcp.AddTool(server, &mcp.Tool{Name: "sign_off_release", Description: "Sign off the release named by an open ask after the person confirms.", Annotations: annotations},
		confirmedTool(s, "sign_off_release", prepareSignoff, commitSignoff))
	mcp.AddTool(server, &mcp.Tool{Name: "merge_pr", Description: "Merge a ready PR named by an open ask after the person confirms and the GitHub checks pass again.", Annotations: annotations},
		confirmedTool(s, "merge_pr", s.prepareMerge, s.commitMerge))
}

func boardAndFlag(ctx context.Context, client api.Client, actor, id string) (api.Board, flow.Flag, error) {
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return board, flow.Flag{}, err
	}
	for _, flag := range board.Flags {
		if flag.ID == id && !flag.Closed {
			if flag.Owner != actor {
				return board, flag, fmt.Errorf("ask %s is not owned by %s", id, actor)
			}
			return board, flag, nil
		}
	}
	return board, flow.Flag{}, fmt.Errorf("ask %s is not open", id)
}

func boardAndPlan(ctx context.Context, client api.Client, id string, revision *int64) (api.Board, *flow.Item, error) {
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return board, nil, err
	}
	item := inboxItem(board, id)
	if item == nil {
		return board, nil, fmt.Errorf("unknown item %s", id)
	}
	if revision != nil && *revision != item.ProposalRevision {
		return board, nil, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("the plan for %s changed: revision %d, you requested %d", id, item.ProposalRevision, *revision)}
	}
	return board, item, nil
}

func writeSlice(message *strings.Builder, index int, title, repo string, criteria []string, notes string, approvers []string, dependencies string) {
	fmt.Fprintf(message, "\n\nSlice %d: %q\nRepo: %s\nCriteria: %q\nNotes: %q\nApprovers: %q\n%s",
		index+1, title, repo, criteria, notes, approvers, dependencies)
}

func materialisedSlices(board api.Board, item *flow.Item, forSendBack bool) (string, error) {
	var message strings.Builder
	for index, id := range item.Slices {
		slice := inboxSlice(board, id)
		if slice == nil {
			return "", fmt.Errorf("slice %s is missing from the board", id)
		}
		if forSendBack && (slice.Status != flow.SliceQueued || slice.LastRunID != "") {
			return "", fmt.Errorf("slice %s has been claimed; the plan can no longer be sent back", id)
		}
		if forSendBack && (slice.PR != nil || slice.Adopted != nil) {
			return "", fmt.Errorf("slice %s has a PR; the plan can no longer be sent back", id)
		}
		writeSlice(&message, index, slice.Title, slice.Repo, slice.Criteria, slice.Notes, slice.Approvers,
			fmt.Sprintf("Waits on: %q\nWaits on items: %q", slice.WaitsOn, slice.WaitsOnItems))
	}
	return message.String(), nil
}

func prepareAnswer(ctx context.Context, client api.Client, actor string, input answerAskInput) (confirmation[askPin], error) {
	board, flag, err := boardAndFlag(ctx, client, actor, input.AskID)
	if err != nil {
		return confirmation[askPin]{}, err
	}
	item := inboxItem(board, flag.Subject.ID)
	tool, otherTools, revision := inboxTools(board, flag, item)
	switch tool {
	case "":
		return confirmation[askPin]{}, errors.New("this ask is a human review; review the PR on GitHub — it closes by itself")
	case "approve_plan":
		return confirmation[askPin]{}, errors.New("this ask is for plan approval; use approve_plan or send_back_plan")
	case "merge_pr", "sign_off_release":
		return confirmation[askPin]{}, fmt.Errorf("this ask cannot be answered directly; use %s", tool)
	}
	message := fmt.Sprintf("Answer ask %s?\nQuestion: %q", flag.ID, inboxQuestion(flag, item, otherTools))
	if revision != 0 {
		slices, err := materialisedSlices(board, item, false)
		if err != nil {
			return confirmation[askPin]{}, err
		}
		message += fmt.Sprintf("\nAutomatically approved plan for %q (%s), revision %d, tier %d.%s", item.Title, item.ID, revision, item.ConfirmedTier, slices)
	}
	return confirmation[askPin]{pin: askPin{Flag: flag, Revision: revision}, message: message, edit: "answer", value: input.Answer}, nil
}

func prepareApproval(ctx context.Context, client api.Client, _ string, input planInput) (confirmation[planPin], error) {
	_, item, err := boardAndPlan(ctx, client, input.ItemID, input.Revision)
	if err != nil {
		return confirmation[planPin]{}, err
	}
	if item.Status != flow.ItemPlanning || len(item.Proposal) == 0 || item.ProposalRevision <= 0 {
		return confirmation[planPin]{}, fmt.Errorf("item %s has no pending plan to approve", item.ID)
	}
	if err := flow.ValidateDecisionOverrides(item.ProposalDecisions, input.Decisions); err != nil {
		return confirmation[planPin]{}, err
	}
	overrides := append([]flow.DecisionOverride(nil), input.Decisions...)
	sort.Slice(overrides, func(left, right int) bool { return overrides[left].Decision < overrides[right].Decision })
	var message strings.Builder
	fmt.Fprintf(&message, "Approve plan for %q (%s)?\nRevision: %d\nTier: %d", item.Title, item.ID, item.ProposalRevision, item.PredictedTier)
	for index, slice := range item.Proposal {
		writeSlice(&message, index, slice.Title, slice.Repo, slice.Criteria, slice.Notes, slice.Approvers,
			fmt.Sprintf("After: %v\nAfter items: %q", slice.After, slice.AfterItems))
	}
	for index, decision := range item.ProposalDecisions {
		fmt.Fprintf(&message, "\nDecision %d: %s\nAssumed: %s", index+1, decision.Question, decision.Assumed)
		for _, override := range overrides {
			if override.Decision == index+1 {
				fmt.Fprintf(&message, "\nAnswer: %s", override.Answer)
			}
		}
	}
	return confirmation[planPin]{pin: planPin{ItemID: item.ID, Revision: item.ProposalRevision, Tier: item.PredictedTier, Overrides: overrides}, message: message.String()}, nil
}

func autoPlanSendBackSlices(board api.Board, item *flow.Item, actor string) (string, error) {
	if item.AutoApproval == nil || item.Status != flow.ItemExecuting || item.ProposalRevision <= 0 || item.Owner != actor {
		return "", errors.New("only the item owner can send back an executing, automatically approved plan")
	}
	if len(item.PlannedSlices) > 0 && item.Started == "" || item.ProposalSource == "backlog" {
		return "", errors.New("an authored backlog plan cannot be sent back")
	}
	return materialisedSlices(board, item, true)
}

func prepareSendBack(ctx context.Context, client api.Client, actor string, input sendBackInput) (confirmation[planPin], error) {
	board, item, err := boardAndPlan(ctx, client, input.ItemID, input.Revision)
	if err != nil {
		return confirmation[planPin]{}, err
	}
	if item.Status == flow.ItemPlanning && len(item.Proposal) != 0 {
		return confirmation[planPin]{}, errors.New("sending back a pending plan is not supported yet over MCP; use `metronome plan send-back` or the board")
	}
	slices, err := autoPlanSendBackSlices(board, item, actor)
	if err != nil {
		return confirmation[planPin]{}, err
	}
	message := fmt.Sprintf("Send back the automatically approved plan for %q (%s)?\nRevision: %d\nTier: %d%s", item.Title, item.ID, item.ProposalRevision, item.ConfirmedTier, slices)
	return confirmation[planPin]{pin: planPin{ItemID: item.ID, Revision: item.ProposalRevision}, message: message, edit: "reason", value: input.Reason}, nil
}

func prepareSignoff(ctx context.Context, client api.Client, actor string, input inboxAskInput) (confirmation[askPin], error) {
	board, flag, err := boardAndFlag(ctx, client, actor, input.AskID)
	if err != nil {
		return confirmation[askPin]{}, err
	}
	item := inboxItem(board, flag.Subject.ID)
	if flag.Subject.Kind != flow.SubjectItem || item == nil || item.ReleaseSignoff != flag.ID || item.LastRelease == nil {
		return confirmation[askPin]{}, fmt.Errorf("ask %s is not the current release sign-off", flag.ID)
	}
	message := fmt.Sprintf("Sign off release for %q (%s), ask %s?\nOutcome: %q\nSummary: %q\nEvidence: %q",
		item.Title, item.ID, flag.ID, item.LastRelease.Outcome, item.LastRelease.Summary, item.LastRelease.Evidence)
	return confirmation[askPin]{pin: askPin{Flag: flag}, message: message}, nil
}

func postInboxAction(ctx context.Context, client api.Client, path, nonce string, payload any, status string) (any, error) {
	var result flow.Result
	if err := client.Post(ctx, path, "mcp-confirm:"+nonce, payload, &result); err != nil {
		return nil, err
	}
	return map[string]any{"changed": true, "events": newChange("", result).Events, "status": status}, nil
}

func commitAnswer(ctx context.Context, client api.Client, actor string, pin askPin, answer, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/flags/"+url.PathEscape(pin.Flag.ID)+"/resolve", nonce, api.AnswerRequest{Answer: answer, Owner: actor}, "answered")
}

func commitSignoff(ctx context.Context, client api.Client, actor string, pin askPin, _, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/flags/"+url.PathEscape(pin.Flag.ID)+"/resolve", nonce, api.AnswerRequest{Answer: flow.SignoffAnswer, Owner: actor}, "signed_off")
}

func commitApproval(ctx context.Context, client api.Client, _ string, pin planPin, _, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/items/"+url.PathEscape(pin.ItemID)+"/plan/approve", nonce, api.ApproveRequest{Tier: &pin.Tier, Revision: &pin.Revision, Decisions: pin.Overrides}, "approved")
}

func commitSendBack(ctx context.Context, client api.Client, _ string, pin planPin, reason, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/items/"+url.PathEscape(pin.ItemID)+"/plan/send-back", nonce, api.SendBackRequest{Reason: reason, Revision: &pin.Revision}, "sent_back")
}
