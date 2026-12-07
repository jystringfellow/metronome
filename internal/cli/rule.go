package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (a *app) rule(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("usage: rule add|list|remove|share|unshare|copy --workstream W")
	}
	operation, args := args[0], args[1:]
	fs := newFlags("rule " + operation)
	ws := fs.String("workstream", "", "workstream name")
	var spec flow.RuleSpec
	var shared bool
	var positional int
	switch operation {
	case "add":
		fs.StringVar(&spec.Trigger, "trigger", "", "event to match")
		fs.BoolVar(&spec.ApproverOnly, "approver-only", false, "match only when you are an approver")
	case "list":
		fs.BoolVar(&shared, "shared", false, "list live shared rules in the workstream")
	case "remove", "share", "unshare", "copy":
		positional = 1
	default:
		return usagef("unknown rule command %q", operation)
	}
	if err := parse(fs, args, positional); err != nil {
		return err
	}
	if !flow.ValidWorkstreamName(*ws) {
		return usagef("rule %s requires --workstream W", operation)
	}
	path := "/v1/workstreams/" + *ws + "/rules"
	switch operation {
	case "list":
		if shared {
			path += "?shared=1"
		}
		var rules []flow.Rule
		if err := a.client.Get(ctx, path, &rules); err != nil {
			return err
		}
		for _, rule := range rules {
			if shared {
				fmt.Fprintf(a.out, "%s\t%s\t%t\t%s\t%d\n", rule.ID, rule.Trigger, rule.ApproverOnly, rule.Owner, rule.CopyCount)
			} else {
				fmt.Fprintf(a.out, "%s\t%s\t%t\t%d\t%d\t%t\t%d\n", rule.ID, rule.Trigger, rule.ApproverOnly, rule.Dropped, rule.Pending, rule.Shared, rule.CopyCount)
			}
		}
	case "add", "copy":
		var body any = spec
		if operation == "copy" {
			path += "/" + url.PathEscape(fs.Arg(0)) + "/copy"
			body = nil
		} else if spec.Trigger == "" {
			return usagef("usage: rule add --workstream W --trigger T [--approver-only]")
		}
		var result flow.Result
		if err := a.client.Post(ctx, path, a.requestID, body, &result); err != nil {
			return err
		}
		var added struct {
			ID string `json:"rule_id"`
		}
		if len(result.Events) != 1 || json.Unmarshal(result.Events[0].Data, &added) != nil || added.ID == "" {
			return fmt.Errorf("server did not return the added rule ID")
		}
		if operation == "copy" {
			fmt.Fprintf(a.out, "%s copied from %s\n", added.ID, fs.Arg(0))
		} else {
			fmt.Fprintf(a.out, "%s added\n", added.ID)
		}
	case "remove", "share", "unshare":
		id := fs.Arg(0)
		if err := a.client.Post(ctx, path+"/"+url.PathEscape(id)+"/"+operation, a.requestID, nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "%s %sd\n", id, operation)
	}
	return nil
}
