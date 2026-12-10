package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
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

type approvePlanInput struct {
	ItemID    string                  `json:"item_id"`
	Revision  *int64                  `json:"revision,omitempty"`
	Decisions []flow.DecisionOverride `json:"decisions,omitempty" jsonschema:"baseline answer overrides by 1-based decision number; affecting overrides queue an amend; omit when approving an amend"`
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
	ItemID   string
	Revision int64
}

type approvalPin struct {
	ItemID    string
	Revision  int64
	Tier      int
	Amend     bool
	Overrides []flow.DecisionOverride
}

func (s *mcpSession) registerInboxWrites(server *mcp.Server) {
	mcp.AddTool(server, confirmedWriteTool("drop_slice", "Drop a slice and close its active run after the person confirms."),
		confirmedTool(s, "drop_slice", prepareDropSlice, commitDropSlice))
	destructive := true
	annotations := &mcp.ToolAnnotations{DestructiveHint: &destructive}
	mcp.AddTool(server, &mcp.Tool{Name: "answer_ask", Description: "Answer an open ask in my_inbox after the person confirms.", Annotations: annotations},
		confirmedTool(s, "answer_ask", prepareAnswer, commitAnswer))
	mcp.AddTool(server, &mcp.Tool{Name: "approve_plan", Description: "After the person confirms, approve a proposed plan at the displayed revision and tier or approve a pending patch at its exact amend revision.", Annotations: annotations},
		confirmedTool(s, "approve_plan", prepareApproval, commitApproval))
	mcp.AddTool(server, &mcp.Tool{Name: "send_back_plan", Description: "After the person confirms, decline a pending plan or decline and requeue a patch at its exact amend revision. With no pending patch, send back an automatically approved plan before any slice is claimed or has a PR.", Annotations: annotations},
		confirmedTool(s, "send_back_plan", prepareSendBack, commitSendBack))
	mcp.AddTool(server, &mcp.Tool{Name: "start_plan", Description: "Start planning an explicit ready item after the person confirms, without claiming a run.", Annotations: annotations}, s.startPlan)
	mcp.AddTool(server, &mcp.Tool{Name: "hand_off", Description: "Move your work to another runner and optionally release your source runs after confirmation.", Annotations: annotations}, s.handOff)
	mcp.AddTool(server, &mcp.Tool{Name: "take_back_handoff", Description: "Restore assignments from a handoff after confirmation.", Annotations: annotations}, s.takeBackHandoff)
	mcp.AddTool(server, &mcp.Tool{Name: "drop_plan", Description: "Drop a planning item after the person confirms.", Annotations: annotations},
		confirmedTool(s, "drop_plan", prepareDropPlan, commitDropPlan))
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
	item := boardItem(board, id)
	if item == nil {
		return board, nil, fmt.Errorf("unknown item %s", id)
	}
	current := item.ActionPlanRevision()
	if revision != nil && (*revision <= 0 || *revision != current) {
		return board, nil, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("the plan for %s changed: revision %d, you requested %d", id, current, *revision)}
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

func writeProposedSlices(message *strings.Builder, slices []flow.SliceSpec) {
	for index, slice := range slices {
		writeSlice(message, index, slice.Title, slice.Repo, slice.Criteria, slice.Notes, slice.Approvers,
			fmt.Sprintf("After: %v\nAfter items: %q", slice.After, slice.AfterItems))
	}
}

func writeAmend(message *strings.Builder, item *flow.Item, action string) {
	amend := item.Amend
	fmt.Fprintf(message, "%s amend for %q (%s)?\nRevision: %d\nAffected positions: %v", action, item.Title, item.ID, amend.Revision, amend.Affected)
	position := len(item.Slices)
	for _, spec := range amend.Patch {
		target, verb := spec.Replaces, "Replace"
		if target == 0 {
			position++
			target, verb = position, "Append"
		}
		fmt.Fprintf(message, "\n\n%s position %d:", verb, target)
		writeSlice(message, target-1, spec.Title, spec.Repo, spec.Criteria, spec.Notes, spec.Approvers,
			fmt.Sprintf("After: %v\nAfter items: %q", spec.After, spec.AfterItems))
	}
}

func prepareAnswer(ctx context.Context, client api.Client, actor string, input answerAskInput) (confirmation[askPin], error) {
	board, flag, err := boardAndAnswerableFlag(ctx, client, input.AskID)
	if err != nil {
		return confirmation[askPin]{}, err
	}
	item := boardItem(board, flag.Subject.ID)
	_, otherTools, revision := inboxTools(board, flag, item)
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

func prepareApproval(ctx context.Context, client api.Client, actor string, input approvePlanInput) (confirmation[approvalPin], error) {
	board, item, err := boardAndPlan(ctx, client, input.ItemID, input.Revision)
	if err != nil {
		return confirmation[approvalPin]{}, err
	}
	if item.AmendPending() {
		if len(input.Decisions) > 0 {
			return confirmation[approvalPin]{}, &flow.Error{Code: flow.CodeInvalid, Message: "amend approval cannot change decisions"}
		}
		if err := item.AmendApprovalRefusal(actor); err != nil {
			return confirmation[approvalPin]{}, err
		}
		var message strings.Builder
		writeAmend(&message, item, "Approve")
		for _, spec := range item.Amend.Patch {
			if spec.Replaces > 0 && spec.Replaces <= len(item.Slices) {
				for _, sl := range board.Slices {
					if sl.ID == item.Slices[spec.Replaces-1] {
						message.WriteString(sl.CriteriaReplacementWarning(spec.Criteria))
					}
				}
			}
		}
		return confirmation[approvalPin]{pin: approvalPin{ItemID: item.ID, Revision: item.Amend.Revision, Amend: true}, message: message.String()}, nil
	}
	if item.Status != flow.ItemPlanning || len(item.Proposal) == 0 || item.ProposalRevision <= 0 {
		return confirmation[approvalPin]{}, fmt.Errorf("item %s has no pending plan to approve", item.ID)
	}
	if err := flow.ValidateDecisionOverrides(item.ProposalDecisions, input.Decisions); err != nil {
		return confirmation[approvalPin]{}, err
	}
	overrides := slices.Clone(input.Decisions)
	slices.SortFunc(overrides, func(left, right flow.DecisionOverride) int { return cmp.Compare(left.Decision, right.Decision) })
	var message strings.Builder
	fmt.Fprintf(&message, "Approve plan for %q (%s)?\nRevision: %d\nTier: %d", item.Title, item.ID, item.ProposalRevision, item.PredictedTier)
	writeProposedSlices(&message, item.Proposal)
	for index, decision := range item.ProposalDecisions {
		fmt.Fprintf(&message, "\nDecision %d: %q\nAssumed: %q", index+1, decision.Question, decision.Assumed)
		for _, override := range overrides {
			if override.Decision == index+1 {
				fmt.Fprintf(&message, "\nAnswer: %q", override.Answer)
			}
		}
	}
	return confirmation[approvalPin]{pin: approvalPin{ItemID: item.ID, Revision: item.ProposalRevision, Tier: item.PredictedTier, Overrides: overrides}, message: message.String()}, nil
}

func backlogAuthoredView(item *flow.Item) bool {
	return len(item.PlannedSlices) > 0 && item.Started == "" && !flow.ImportedSlices(item.PlannedSlices)
}

func autoPlanSendBackSlices(board api.Board, item *flow.Item, actor string) (string, error) {
	if item.AmendPending() {
		return "", &flow.Error{Code: flow.CodeConflict, Message: "the baseline cannot be withdrawn while an amend proposal is pending"}
	}
	if item.AutoApproval == nil || item.Status != flow.ItemExecuting || item.ProposalRevision <= 0 || item.Owner != actor {
		return "", errors.New("only the item owner can send back an executing, automatically approved plan")
	}
	if backlogAuthoredView(item) || item.ProposalSource == "backlog" {
		return "", errors.New("an authored backlog plan cannot be sent back")
	}
	return materialisedSlices(board, item, true)
}

func prepareSendBack(ctx context.Context, client api.Client, actor string, input sendBackInput) (confirmation[planPin], error) {
	board, item, err := boardAndPlan(ctx, client, input.ItemID, input.Revision)
	if err != nil {
		return confirmation[planPin]{}, err
	}
	if item.AmendPending() {
		if !item.CanDeclineAmend(actor) {
			return confirmation[planPin]{}, &flow.Error{Code: flow.CodeForbidden, Message: "only the owner or named approver who did not propose the amend by hand can decline it"}
		}
		var message strings.Builder
		writeAmend(&message, item, "Decline")
		return confirmation[planPin]{pin: planPin{ItemID: item.ID, Revision: item.Amend.Revision}, message: message.String(), edit: "reason", value: input.Reason}, nil
	}
	if item.Status == flow.ItemPlanning && len(item.Proposal) != 0 {
		return preparePendingSendBack(board.Proposals[item.ID], item, actor, input.Reason)
	}
	slices, err := autoPlanSendBackSlices(board, item, actor)
	if err != nil {
		return confirmation[planPin]{}, err
	}
	message := fmt.Sprintf("Send back the automatically approved plan for %q (%s)?\nRevision: %d\nTier: %d%s", item.Title, item.ID, item.ProposalRevision, item.ConfirmedTier, slices)
	return confirmation[planPin]{pin: planPin{ItemID: item.ID, Revision: item.ProposalRevision}, message: message, edit: "reason", value: input.Reason}, nil
}

func pendingSendBackRefusal(proposal api.BoardProposal, item *flow.Item, actor string) error {
	if item.Status != flow.ItemPlanning || len(item.Proposal) == 0 || item.ProposalRevision <= 0 {
		return fmt.Errorf("item %s has no pending plan revision", item.ID)
	}
	if backlogAuthoredView(item) || proposal.Source == "backlog" {
		return &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("the plan for %s is the slices authored in its backlog item, so it cannot be declined or withdrawn; to change the plan, edit the backlog item", item.ID)}
	}
	if proposal.Source == "hand" && proposal.HandProposer == actor || proposal.Source == "claimant" && item.ProposedBy == actor {
		return &flow.Error{Code: flow.CodeForbidden, Message: fmt.Sprintf("%s proposed this plan and cannot decline it; ask another approver to decline it, or replace it with plan propose naming another approver", actor)}
	}
	if actor != item.Owner && (item.Approver == "" || actor != item.Approver) {
		return &flow.Error{Code: flow.CodeForbidden, Message: "only the item owner or the plan's named approver can decline it"}
	}
	return nil
}

func preparePendingSendBack(proposal api.BoardProposal, item *flow.Item, actor, reason string) (confirmation[planPin], error) {
	if err := pendingSendBackRefusal(proposal, item, actor); err != nil {
		return confirmation[planPin]{}, err
	}
	var message strings.Builder
	fmt.Fprintf(&message, "Decline the pending plan for %q (%s)?\nRevision: %d\nPredicted tier: %d", item.Title, item.ID, item.ProposalRevision, item.PredictedTier)
	writeProposedSlices(&message, item.Proposal)
	return confirmation[planPin]{pin: planPin{ItemID: item.ID, Revision: item.ProposalRevision}, message: message.String(), edit: "reason", value: reason}, nil
}

type startPlanPin struct {
	Target        api.PlanStartRequest
	Started       string
	EarlierWork   bool
	PRs           []string
	PlannedSlices []flow.SliceSpec
}

func (s *mcpSession) startPlan(ctx context.Context, req *mcp.CallToolRequest, input itemInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(input.ItemID) == "" {
		return s.fail(errors.New("item_id is required"))
	}
	return confirmedTool(s, "start_plan", prepareStartPlan, commitStartPlan)(ctx, req, input)
}

func prepareStartPlan(ctx context.Context, client api.Client, _ string, input itemInput) (confirmation[startPlanPin], error) {
	board, item, err := boardAndPlan(ctx, client, input.ItemID, nil)
	if err != nil {
		return confirmation[startPlanPin]{}, err
	}
	if item.Status != flow.ItemReady {
		return confirmation[startPlanPin]{}, planStatusError(item, flow.ItemReady)
	}
	if len(item.PRs) > 0 && !item.EarlierWork {
		return confirmation[startPlanPin]{}, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("item %s names PR %s; github poll adopts it rather than planning fresh work", item.ID, strings.Join(item.PRs, ", "))}
	}
	index := slices.IndexFunc(board.Workstreams, func(stream flow.WorkstreamView) bool { return stream.Name == item.Workstream })
	if index < 0 {
		return confirmation[startPlanPin]{}, fmt.Errorf("unknown workstream %s", item.Workstream)
	}
	stream := board.Workstreams[index]
	if stream.Usage.Plan >= stream.Limits.Plan {
		return confirmation[startPlanPin]{}, &flow.Error{Code: flow.CodeNoCapacity, Message: fmt.Sprintf("Plan in workstream %s is at its limit of %d", stream.Name, stream.Limits.Plan)}
	}
	var message strings.Builder
	fmt.Fprintf(&message, "Start planning %q (%s)?\nRef: %s\nWorkstream: %s\nOwner: %s\nPredicted tier: %d\nPlan usage: %d/%d",
		item.Title, item.ID, item.Ref, stream.Name, item.Owner, item.PredictedTier, stream.Usage.Plan, stream.Limits.Plan)
	authored := &flow.PlanStartAuthored{}
	if backlogAuthoredView(item) && !item.EarlierWork {
		authored.Propose, authored.Slices = true, item.PlannedSlices
		message.WriteString("\nStarting this item also proposes its backlog-authored slices:")
		writeProposedSlices(&message, item.PlannedSlices)
	} else if item.ImportPending {
		authored.Propose, authored.Slices = true, item.PlannedSlices
		message.WriteString("\nStarting this item also proposes the slices read from its source item's child work items, for approval:")
		writeProposedSlices(&message, item.PlannedSlices)
	}
	return confirmation[startPlanPin]{pin: startPlanPin{
		Target: api.PlanStartRequest{ItemID: item.ID, Workstream: stream.Name, ExpectedAuthored: authored,
			PlanPreconditions: flow.PlanPreconditions{ExpectedStatus: &item.Status, ExpectedRevision: &item.ProposalRevision, ExpectedPlanRun: &item.PlanRunID}},
		Started:     item.Started,
		EarlierWork: item.EarlierWork, PRs: item.PRs, PlannedSlices: item.PlannedSlices,
	}, message: message.String()}, nil
}

type dropPlanPin struct {
	ItemID   string
	Status   flow.ItemStatus
	Revision int64
	Pending  bool
	RunID    string
	Asks     []askWork
}

func prepareDropPlan(ctx context.Context, client api.Client, _ string, input itemInput) (confirmation[dropPlanPin], error) {
	board, item, err := boardAndPlan(ctx, client, input.ItemID, nil)
	if err != nil {
		return confirmation[dropPlanPin]{}, err
	}
	if item.Status != flow.ItemPlanning {
		return confirmation[dropPlanPin]{}, planStatusError(item, flow.ItemPlanning)
	}
	pin := dropPlanPin{ItemID: item.ID, Status: item.Status, Revision: item.ProposalRevision, Pending: len(item.Proposal) > 0, RunID: item.PlanRunID}
	var message strings.Builder
	fmt.Fprintf(&message, "Drop the plan for %q (%s)?", item.Title, item.ID)
	if pin.Pending {
		fmt.Fprintf(&message, "\nPending proposal revision: %d", pin.Revision)
	}
	if pin.RunID != "" {
		fmt.Fprintf(&message, "\nPlanning run to close: %s", pin.RunID)
	}
	for _, flag := range board.Flags {
		if flag.Closed || !(flag.Subject == (flow.Subject{Kind: flow.SubjectItem, ID: item.ID}) ||
			flag.Subject.Kind == flow.SubjectSlice && (flag.Ask == flow.AskMerge || flag.Ask == flow.AskAutoMergeHold) && slices.Contains(item.Slices, flag.Subject.ID)) {
			continue
		}
		pin.Asks = append(pin.Asks, askWork{ID: flag.ID, Type: flag.Ask, Owner: flag.Owner, Subject: flag.Subject, Question: flag.Question})
		fmt.Fprintf(&message, "\nAsk to close: %s (%s, %s/%s, owner %s): %q", flag.ID, flag.Ask, flag.Subject.Kind, flag.Subject.ID, flag.Owner, flag.Question)
	}
	return confirmation[dropPlanPin]{pin: pin, message: message.String()}, nil
}

func planStatusError(item *flow.Item, want flow.ItemStatus) error {
	return &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("item %s is %s, not %s", item.ID, item.Status, want)}
}

func prepareSignoff(ctx context.Context, client api.Client, actor string, input inboxAskInput) (confirmation[askPin], error) {
	board, flag, err := boardAndFlag(ctx, client, actor, input.AskID)
	if err != nil {
		return confirmation[askPin]{}, err
	}
	item := boardItem(board, flag.Subject.ID)
	if flag.Subject.Kind != flow.SubjectItem || item == nil || item.ReleaseSignoff != flag.ID || item.LastRelease == nil || flag.Ask != flow.AskVerify {
		return confirmation[askPin]{}, fmt.Errorf("ask %s is not the current release sign-off", flag.ID)
	}
	if flag.CriteriaOutOfDate || flag.CriteriaRevision != item.CriteriaRevision {
		return confirmation[askPin]{}, &flow.Error{Code: flow.CodeConflict, Message: "release sign-off criteria are out of date"}
	}
	message := fmt.Sprintf("Sign off release for %q (%s), ask %s?\nOutcome: %q\nSummary: %q\nEvidence: %q",
		item.Title, item.ID, flag.ID, item.LastRelease.Outcome, item.LastRelease.Summary, item.LastRelease.Evidence)
	message += fmt.Sprintf("\nCriteria revision %d: %q", item.CriteriaRevision, item.Criteria)
	if item.CriteriaRevisedBy != "" {
		message += fmt.Sprintf("\nRevised by %s: %s", item.CriteriaRevisedBy, item.CriteriaRevisedReason)
	}
	return confirmation[askPin]{pin: askPin{Flag: flag, Revision: item.CriteriaRevision}, message: message}, nil
}

func postInboxAction(ctx context.Context, client api.Client, path, nonce string, payload any, status string) (any, error) {
	var result flow.Result
	if err := client.Post(ctx, path, "mcp-confirm:"+nonce, payload, &result); err != nil {
		return nil, err
	}
	output := mcpCommitResult(result)
	if status != "" {
		output["status"] = status
	}
	return output, nil
}

func postMCPRecord(ctx context.Context, client api.Client, path, nonce string, payload any, eventType, idField, noChangeID string) (any, error) {
	var result flow.Result
	if err := client.Post(ctx, path, "mcp-confirm:"+nonce, payload, &result); err != nil {
		return nil, err
	}
	output := mcpCommitResult(result)
	switch {
	case len(result.Events) == 0 && noChangeID != "":
		output[idField] = noChangeID
		output["status"] = "no_change"
	case !slices.ContainsFunc(result.Events, func(event flow.Event) bool { return event.Type == eventType }) || output[idField] == nil:
		return nil, fmt.Errorf("server did not return %s in %s", idField, eventType)
	}
	return output, nil
}

func mcpCommitResult(result flow.Result) map[string]any {
	primary := map[string]string{
		flow.EvCollaboratorAdded: "collaborator_added", flow.EvCollaboratorRemoved: "collaborator_removed",
		flow.EvCriteriaRevised: "criteria_revised",
		flow.EvSliceDropped:    "dropped",
		flow.EvPlanDeclined:    "plan_declined", flow.EvPlanSentBack: "sent_back", flow.EvAmendDeclined: "amend_declined",
		flow.EvPlanStarted: "planning_started", flow.EvPlanDropped: "dropped",
		flow.EvItemHandedOff: "handed_off", flow.EvItemHandoffTakenBack: "taken_back",
		flow.EvItemOwnerChanged: "owner_changed", flow.EvReleaseDone: "released", flow.EvReleaseFixForward: "fix_forwarded",
		flow.EvItemAssigned: "assigned", flow.EvItemUnassigned: "unassigned",
		flow.EvActionProposed: "proposed", flow.EvActionConfirmed: "confirmed",
		flow.EvRuleAdded: "added", flow.EvRuleRemoved: "removed", flow.EvRuleShared: "shared", flow.EvRuleUnshared: "unshared",
	}
	var primaryStatus string
	for _, event := range result.Events {
		if status, ok := primary[event.Type]; ok && (primaryStatus == "" || event.Type == flow.EvActionConfirmed) {
			primaryStatus = status
		}
	}
	output := map[string]any{"changed": len(result.Events) != 0, "events": newChange("", result).Events}
	if primaryStatus != "" {
		output["status"] = primaryStatus
	}
	for _, event := range result.Events {
		if event.Type == flow.EvActionClosed && primaryStatus != "" {
			continue
		}
		switch event.Type {
		case flow.EvActionProposed, flow.EvActionConfirmed, flow.EvActionClosed,
			flow.EvRuleAdded, flow.EvRuleRemoved, flow.EvRuleShared, flow.EvRuleUnshared:
			var record struct {
				ProposalID string `json:"proposal_id"`
				RuleID     string `json:"rule_id"`
				Status     string `json:"status"`
			}
			if json.Unmarshal(event.Data, &record) == nil {
				if record.ProposalID != "" {
					output["proposal_id"] = record.ProposalID
				}
				if record.RuleID != "" {
					output["rule_id"] = record.RuleID
				}
				if event.Type == flow.EvActionClosed {
					output["status"] = record.Status
				}
			}
		}
		if event.Type == flow.EvRunClosed && primaryStatus == "" {
			var data struct {
				Via string `json:"via"`
			}
			if json.Unmarshal(event.Data, &data) == nil && data.Via == "handoff" {
				output["status"] = "runs_released"
			}
		}
	}
	if result.Duplicate {
		output["duplicate"] = true
	}
	return output
}

func commitAnswer(ctx context.Context, client api.Client, actor string, pin askPin, answer, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/flags/"+url.PathEscape(pin.Flag.ID)+"/resolve", nonce, api.AnswerRequest{Answer: answer, Owner: pin.Flag.Owner}, "answered")
}

func commitSignoff(ctx context.Context, client api.Client, actor string, pin askPin, _, nonce string) (any, error) {
	fresh, err := prepareSignoff(ctx, client, actor, inboxAskInput{AskID: pin.Flag.ID})
	if err != nil {
		return nil, err
	}
	if fresh.pin != pin {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: "confirmed release sign-off changed"}
	}
	return postInboxAction(ctx, client, "/v1/flags/"+url.PathEscape(pin.Flag.ID)+"/resolve", nonce, api.AnswerRequest{Answer: flow.SignoffAnswer, Owner: actor}, "signed_off")
}

func commitApproval(ctx context.Context, client api.Client, _ string, pin approvalPin, _, nonce string) (any, error) {
	request := api.ApproveRequest{Revision: &pin.Revision, Decisions: pin.Overrides}
	if !pin.Amend {
		request.Tier = &pin.Tier
	}
	return postInboxAction(ctx, client, "/v1/items/"+url.PathEscape(pin.ItemID)+"/plan/approve", nonce, request, "approved")
}

func commitSendBack(ctx context.Context, client api.Client, _ string, pin planPin, reason, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/items/"+url.PathEscape(pin.ItemID)+"/plan/send-back", nonce, api.SendBackRequest{Reason: reason, Revision: &pin.Revision}, "")
}

func commitStartPlan(ctx context.Context, client api.Client, _ string, pin startPlanPin, _, nonce string) (any, error) {
	return postInboxAction(ctx, client, "/v1/plan/start", nonce, pin.Target, "")
}

func commitDropPlan(ctx context.Context, client api.Client, _ string, pin dropPlanPin, _, nonce string) (any, error) {
	request := api.PlanDropRequest{PlanPreconditions: flow.PlanPreconditions{
		ExpectedStatus: &pin.Status, ExpectedRevision: &pin.Revision, ExpectedPlanRun: &pin.RunID,
	}}
	return postInboxAction(ctx, client, "/v1/items/"+url.PathEscape(pin.ItemID)+"/plan/drop", nonce, request, "")
}

func boardAndAnswerableFlag(ctx context.Context, client api.Client, id string) (api.Board, flow.Flag, error) {
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return board, flow.Flag{}, err
	}
	for _, f := range board.Flags {
		if f.ID == id && !f.Closed {
			return board, f, answerableFlagError(board, f)
		}
	}
	return board, flow.Flag{}, fmt.Errorf("ask %s is not open", id)
}

func answerableFlagError(board api.Board, flag flow.Flag) error {
	for _, sl := range board.Slices {
		if ask := sl.TriageAsk; ask != nil && !ask.Closed && ask.FlagID == flag.ID && ask.HasThreads {
			return errors.New("review triage has unresolved threads; reply or fix on GitHub before answering")
		}
	}
	if flag.Ask == flow.AskAutoMergeHold {
		return errors.New("auto-merge holds cannot be answered; use metronome merge veto SLICE --reason TEXT")
	}
	if flag.Ask == flow.AskReply {
		command := ""
		for _, sl := range board.Slices {
			if sl.ID == flag.Subject.ID {
				command = reviewHoldCommand(board, sl.Workstream)
			}
		}
		return errors.New(flow.ReplyAskRefusal(command))
	}
	item := boardItem(board, flag.Subject.ID)
	tool, otherTools, _ := inboxTools(board, flag, item)
	switch tool {
	case "":
		if flag.Ask == flow.AskApprove {
			return fmt.Errorf("this approval ask cannot be answered directly: %s", flag.Question)
		}
		return errors.New("this ask is a human review; review the PR on GitHub — it closes by itself")
	case "approve_plan":
		if slices.Contains(otherTools, "send_back_plan") {
			return errors.New("this ask is for plan approval; use approve_plan or send_back_plan")
		}
		return errors.New("this ask is for plan approval; use approve_plan")
	case "merge_pr", "send_back_plan", "sign_off_release":
		return fmt.Errorf("this ask cannot be answered directly; use %s", tool)
	}
	return nil
}
