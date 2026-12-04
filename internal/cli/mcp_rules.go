package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listRulesInput struct {
	Workstream string `json:"workstream"`
	Shared     bool   `json:"shared,omitempty"`
}

type addRuleInput struct {
	Workstream   string `json:"workstream"`
	Trigger      string `json:"trigger"`
	ApproverOnly bool   `json:"approver_only,omitempty"`
}

type ruleIDInput struct {
	Workstream string `json:"workstream"`
	RuleID     string `json:"rule_id"`
}

type addRulePin struct {
	Path string
	Spec flow.RuleSpec
}

type ruleActionPin struct {
	Path, ID string
	Target   *ruleTarget
}

type ruleTarget struct {
	Owner, Trigger       string
	ApproverOnly, Shared bool
	AddedSeq             int64
}

func (s *mcpSession) registerRuleTools(server *mcp.Server, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_rules", Description: "List your personal rules, or the live shared rules in a workstream.", Annotations: readOnly}, s.listRules)
	mcp.AddTool(server, confirmedWriteTool("add_rule", "Add a personal rule after reviewing its trigger and approver filter."),
		verifiedConfirmedTool(s, "add_rule", prepareAddRule, commitAddRule))
	for _, op := range []string{"remove", "share", "unshare", "copy"} {
		name := op + "_rule"
		mcp.AddTool(server, confirmedWriteTool(name, "Confirm whether to "+op+" a rule in a workstream."),
			verifiedConfirmedTool(s, name, prepareRuleAction(op), commitRuleAction(op)))
	}
}

func ruleCollectionPath(workstream string) (string, error) {
	if !flow.ValidWorkstreamName(workstream) {
		return "", fmt.Errorf("a valid workstream is required")
	}
	return "/v1/workstreams/" + url.PathEscape(workstream) + "/rules", nil
}

func (s *mcpSession) listRules(ctx context.Context, _ *mcp.CallToolRequest, input listRulesInput) (*mcp.CallToolResult, any, error) {
	path, err := ruleCollectionPath(input.Workstream)
	if err != nil {
		return s.fail(err)
	}
	if input.Shared {
		path += "?shared=1"
	}
	var rules json.RawMessage
	if err := s.app.client.Get(ctx, path, &rules); err != nil {
		return s.verifiedToolError(err)
	}
	return s.reply(rules)
}

func prepareAddRule(ctx context.Context, client api.Client, _ string, input addRuleInput) (confirmation[addRulePin], error) {
	var preview confirmation[addRulePin]
	path, err := ruleCollectionPath(input.Workstream)
	if err != nil {
		return preview, err
	}
	if strings.TrimSpace(input.Trigger) == "" {
		return preview, fmt.Errorf("trigger is required")
	}
	if err := client.Get(ctx, path, nil); err != nil {
		return preview, err
	}
	spec := flow.RuleSpec{Trigger: input.Trigger, ApproverOnly: input.ApproverOnly}
	return confirmation[addRulePin]{pin: addRulePin{Path: path, Spec: spec},
		message: fmt.Sprintf("Add a personal rule in %s?\nTrigger: %s\nApprover only: %t", sourceMetadata(input.Workstream), sourceMetadata(spec.Trigger), spec.ApproverOnly)}, nil
}

func prepareRuleAction(op string) func(context.Context, api.Client, string, ruleIDInput) (confirmation[ruleActionPin], error) {
	return func(ctx context.Context, client api.Client, _ string, input ruleIDInput) (confirmation[ruleActionPin], error) {
		var preview confirmation[ruleActionPin]
		path, err := ruleCollectionPath(input.Workstream)
		if err != nil {
			return preview, err
		}
		segment, err := mcpRecordIDSegment(input.RuleID, "rule_id")
		if err != nil {
			return preview, err
		}
		preview.pin = ruleActionPin{Path: path + "/" + segment + "/" + op, ID: input.RuleID}
		preview.message = fmt.Sprintf("Confirm whether to %s rule %s in %s.", op, sourceMetadata(input.RuleID), sourceMetadata(input.Workstream))
		shared := op == "copy"
		if shared {
			path += "?shared=1"
		}
		var rules []flow.Rule
		if err := client.Get(ctx, path, &rules); err != nil {
			return preview, err
		}
		for _, rule := range rules {
			if rule.ID != input.RuleID || rule.RemovedSeq != 0 {
				continue
			}
			preview.pin.Target = &ruleTarget{Owner: rule.Owner, Trigger: rule.Trigger, ApproverOnly: rule.ApproverOnly, Shared: shared || rule.Shared, AddedSeq: rule.AddedSeq}
			preview.message += fmt.Sprintf("\nOwner: %s\nTrigger: %s\nApprover only: %t\nShared: %t",
				sourceMetadata(rule.Owner), sourceMetadata(rule.Trigger), rule.ApproverOnly, preview.pin.Target.Shared)
			break
		}
		return preview, nil
	}
}

func commitAddRule(ctx context.Context, client api.Client, _ string, pin addRulePin, _, nonce string) (any, error) {
	return postMCPRecord(ctx, client, pin.Path, nonce, pin.Spec, flow.EvRuleAdded, "rule_id", "")
}

func commitRuleAction(op string) func(context.Context, api.Client, string, ruleActionPin, string, string) (any, error) {
	eventType := map[string]string{"copy": flow.EvRuleAdded, "remove": flow.EvRuleRemoved, "share": flow.EvRuleShared, "unshare": flow.EvRuleUnshared}[op]
	return func(ctx context.Context, client api.Client, _ string, pin ruleActionPin, _, nonce string) (any, error) {
		var noChangeID string
		if op != "copy" {
			noChangeID = pin.ID
		}
		return postMCPRecord(ctx, client, pin.Path, nonce, struct{}{}, eventType, "rule_id", noChangeID)
	}
}
