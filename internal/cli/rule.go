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
		return usagef("usage: rule add|list|remove --workstream W")
	}
	operation, args := args[0], args[1:]
	fs := newFlags("rule " + operation)
	ws := fs.String("workstream", "", "workstream name")
	var spec flow.RuleSpec
	var all bool
	var positional int
	switch operation {
	case "add":
		fs.StringVar(&spec.Trigger, "trigger", "", "event to match")
		fs.BoolVar(&spec.ApproverOnly, "approver-only", false, "match only when you are an approver")
		fs.StringVar(&spec.CopiedFrom, "copy", "", "copy a live rule by ID")
	case "list":
		fs.BoolVar(&all, "all", false, "list all shareable rules in the workstream")
	case "remove":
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
		if all {
			path += "?all=1"
		}
		var rules []flow.Rule
		if err := a.client.Get(ctx, path, &rules); err != nil {
			return err
		}
		for _, rule := range rules {
			if all {
				fmt.Fprintf(a.out, "%s\t%s\t%t\t%s\n", rule.ID, rule.Trigger, rule.ApproverOnly, rule.Owner)
			} else {
				fmt.Fprintf(a.out, "%s\t%s\t%t\t%d\t%d\n", rule.ID, rule.Trigger, rule.ApproverOnly, rule.Dropped, rule.Pending)
			}
		}
	case "add":
		if (spec.Trigger == "") == (spec.CopiedFrom == "") || (spec.CopiedFrom != "" && spec.ApproverOnly) {
			return usagef("usage: rule add --workstream W (--trigger T [--approver-only] | --copy ID)")
		}
		var result flow.Result
		if err := a.client.Post(ctx, path, a.requestID, spec, &result); err != nil {
			return err
		}
		var added struct {
			ID string `json:"rule_id"`
		}
		if len(result.Events) != 1 || json.Unmarshal(result.Events[0].Data, &added) != nil || added.ID == "" {
			return fmt.Errorf("server did not return the added rule ID")
		}
		fmt.Fprintf(a.out, "%s added\n", added.ID)
	case "remove":
		id := fs.Arg(0)
		if err := a.client.Post(ctx, path+"/"+url.PathEscape(id)+"/remove", a.requestID, nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "%s removed\n", id)
	}
	return nil
}
