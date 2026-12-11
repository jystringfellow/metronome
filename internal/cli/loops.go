package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func escapePathSegment(value string) string {
	switch value {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	default:
		return url.PathEscape(value)
	}
}

func workstreamPath(name string) string {
	return "/v1/workstreams/" + escapePathSegment(name)
}

func dispatcherPath(ws, name string) string {
	return workstreamPath(ws) + "/dispatchers/" + escapePathSegment(name)
}

func (a *app) workstreamOwners(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "list" {
		var result api.OwnersResponse
		if err := a.client.Get(ctx, workstreamPath(args[1])+"/owners", &result); err != nil {
			return err
		}
		for _, owner := range result.Owners {
			fmt.Fprintln(a.out, owner)
		}
		return nil
	}
	if len(args) == 3 && (args[0] == "add" || args[0] == "remove") {
		return a.post(ctx, workstreamPath(args[1])+"/owners/"+args[0], api.OwnerRequest{Actor: args[2]})
	}
	return usagef("usage: workstream owners list|add|remove WORKSTREAM [ACTOR]")
}

func (a *app) workstreamCollaborators(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "list" {
		var result api.CollaboratorsResponse
		if err := a.client.Get(ctx, workstreamPath(args[1])+"/collaborators", &result); err != nil {
			return err
		}
		for _, owner := range result.Collaborators {
			fmt.Fprintln(a.out, owner)
		}
		return nil
	}
	if len(args) == 3 && (args[0] == "add" || args[0] == "remove") {
		return a.post(ctx, workstreamPath(args[1])+"/collaborators/"+args[0], api.OwnerRequest{Actor: args[2]})
	}
	return usagef("usage: workstream collaborators list|add|remove WORKSTREAM [ACTOR]")
}

func (a *app) workstreamAccess(ctx context.Context, args []string) error {
	path := func() string { return workstreamPath(args[1]) + "/access" }
	switch {
	case len(args) == 2 && args[0] == "list":
		var result api.AccessRequestsResponse
		if err := a.client.Get(ctx, path(), &result); err != nil {
			return err
		}
		w := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tSTATUS\tREQUESTER\tREQUESTED\tDECIDED BY\tTEXT")
		for _, request := range result.Requests {
			text := request.Message
			if request.Reason != "" {
				text = request.Reason
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", request.ID, request.Status, request.Requester, request.RequestedAt.UTC().Format("2006-01-02T15:04:05Z"),
				request.DecidedBy, strings.ReplaceAll(text, "\n", " "))
		}
		return w.Flush()
	case (len(args) == 2 || len(args) == 3) && args[0] == "request":
		body := api.AccessRequestBody{}
		if len(args) == 3 {
			body.Message = args[2]
		}
		return a.post(ctx, path()+"/request", body)
	case len(args) == 3 && args[0] == "withdraw":
		return a.post(ctx, path()+"/"+escapePathSegment(args[2])+"/withdraw", struct{}{})
	case (len(args) == 3 || len(args) == 4) && (args[0] == "approve" || args[0] == "decline"):
		body := api.AccessDecisionBody{}
		if len(args) == 4 {
			body.Reason = args[3]
		}
		return a.post(ctx, path()+"/"+escapePathSegment(args[2])+"/"+args[0], body)
	}
	return usagef("usage: workstream access list|request|withdraw|approve|decline WORKSTREAM [ID] [MESSAGE|REASON]")
}

func (a *app) workstreamMembers(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "list" {
		var result api.MembersResponse
		if err := a.client.Get(ctx, workstreamPath(args[1])+"/members", &result); err != nil {
			return err
		}
		for _, member := range result.Members {
			fmt.Fprintln(a.out, memberText(member))
		}
		return nil
	}
	if len(args) == 3 && (args[0] == "add" || args[0] == "remove") {
		return a.post(ctx, workstreamPath(args[1])+"/members/"+args[0], api.OwnerRequest{Actor: args[2]})
	}
	return usagef("usage: workstream members list|add|remove WORKSTREAM [ACTOR]")
}

func memberText(member flow.MemberView) string {
	if member.Active {
		return member.Actor
	}
	return fmt.Sprintf("%s (inactive: %s)", member.Actor, member.Reason)
}

func (a *app) workstreamShow(ctx context.Context, args []string) error {
	fs := newFlags("workstream show")
	asJSON := fs.Bool("json", false, "")
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	var views []flow.WorkstreamView
	if err := a.client.Get(ctx, "/v1/workstreams?archived=true", &views); err != nil {
		return err
	}
	for _, view := range views {
		if view.Name != fs.Arg(0) {
			continue
		}
		if *asJSON {
			return writeJSON(a.out, view)
		}
		if view.Archived {
			fmt.Fprintln(a.out, "Archived (read-only)")
		}
		fmt.Fprintf(a.out, "Workstream: %s\nOwners: %s\n", view.Name, dash(strings.Join(view.Owners, ", ")))
		members := make([]string, 0, len(view.Members))
		for _, member := range view.Members {
			members = append(members, memberText(member))
		}
		fmt.Fprintf(a.out, "Collaborators: %s\n", dash(strings.Join(view.Collaborators, ", ")))
		fmt.Fprintf(a.out, "Members: %s\n", dash(strings.Join(members, ", ")))
		return nil
	}
	return &flow.Error{Code: flow.CodeNotFound, Message: fmt.Sprintf("unknown workstream %q", fs.Arg(0))}
}

func loopFlag[T any](fs *flag.FlagSet, bind func(string, T, string) *T, name string) func() *T {
	var zero T
	value := bind(name, zero, "")
	return func() *T {
		var present bool
		fs.Visit(func(f *flag.Flag) { present = present || f.Name == name })
		if present {
			return value
		}
		return nil
	}
}

func (a *app) manageLoop(ctx context.Context, kind string, args []string) error {
	if slices.Contains(args, "--") {
		return usagef("raw commands are not accepted; name a registered command with --command")
	}
	if len(args) == 0 {
		return usagef("usage: %s add|set|list|remove WORKSTREAM [NAME]", kind)
	}
	action, args := args[0], args[1:]
	collection := kind + "s"
	fs := newFlags(kind + " " + action)
	switch action {
	case "adopt":
		if kind != "source" {
			return usagef("only stored sources support adoption")
		}
		return a.adoptSource(ctx, fs, args)
	case "list":
		asJSON := fs.Bool("json", false, "")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		return a.listLoops(ctx, workstreamPath(fs.Arg(0))+"/"+collection, kind, *asJSON)
	case "remove":
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		return a.post(ctx, workstreamPath(fs.Arg(0))+"/"+collection+"/"+url.PathEscape(fs.Arg(1))+"/remove", nil)
	case "pause", "resume", "status":
		if kind == "dispatcher" {
			return a.dispatcherStatusCommand(ctx, action, fs, args)
		}
		if kind == "publisher" && action != "status" {
			if err := parse(fs, args, 2); err != nil {
				return err
			}
			if !flow.ValidWorkstreamName(fs.Arg(0)) || !flow.ValidWorkstreamName(fs.Arg(1)) {
				return usagef("invalid workstream or publisher name")
			}
			return a.post(ctx, workstreamPath(fs.Arg(0))+"/publishers/"+escapePathSegment(fs.Arg(1))+"/"+action, struct{}{})
		}
		return usagef("usage: %s add|set|list|remove WORKSTREAM [NAME]", kind)
	case "add", "set":
	default:
		return usagef("usage: %s add|set|list|remove WORKSTREAM [NAME]", kind)
	}

	asJSON, configPath, yes := new(bool), new(string), new(bool)
	if kind == "dispatcher" && action == "set" {
		asJSON = fs.Bool("json", false, "")
		configPath = fs.String("config", "", "")
		yes = fs.Bool("yes", false, "")
	}
	command := loopFlag(fs, fs.String, "command")
	every := loopFlag(fs, fs.String, "every")
	noParams := fs.Bool("no-params", false, "")
	params := map[string]string{}
	fs.Func("param", "", func(pair string) error {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return errors.New("expected KEY=VALUE")
		}
		if _, exists := params[key]; exists {
			return errors.New("duplicate parameter")
		}
		params[key] = value
		return nil
	})
	dispatchPatch := func() flow.DispatcherPatch { return flow.DispatcherPatch{} }
	publishPatch := func() flow.PublisherPatch { return flow.PublisherPatch{} }
	if kind == "publisher" {
		batch := loopFlag(fs, fs.Int, "batch")
		githubOwner := loopFlag(fs, fs.String, "github-owner")
		publishPatch = func() flow.PublisherPatch { return flow.PublisherPatch{Batch: batch(), GitHubOwner: githubOwner()} }
	}
	if kind == "dispatcher" {
		skill := loopFlag(fs, fs.String, "skill")
		sandboxed := loopFlag(fs, fs.Bool, "sandboxed")
		linkTemplate := loopFlag(fs, fs.String, "link-template")
		runner := loopFlag(fs, fs.String, "runner")
		stage := loopFlag(fs, fs.String, "stage")
		assigned := loopFlag(fs, fs.Bool, "assigned")
		concurrency := loopFlag(fs, fs.Int, "concurrency")
		remote := loopFlag(fs, fs.Bool, "remote")
		poll := loopFlag(fs, fs.String, "poll")
		idle := loopFlag(fs, fs.String, "idle")
		maxIdle := loopFlag(fs, fs.String, "max-idle")
		maxFailures := loopFlag(fs, fs.Int, "max-failures")
		openPR := loopFlag(fs, fs.Bool, "open-pr")
		prBase := loopFlag(fs, fs.String, "pr-base")
		draft := loopFlag(fs, fs.Bool, "draft")
		dispatchPatch = func() flow.DispatcherPatch {
			return flow.DispatcherPatch{
				Skill: skill(), Sandboxed: sandboxed(), LinkTemplate: linkTemplate(), Runner: runner(), Stage: stage(), Assigned: assigned(), Concurrency: concurrency(),
				Remote: remote(), Poll: poll(), Idle: idle(), MaxIdle: maxIdle(), MaxFailures: maxFailures(),
				OpenPR: openPR(), PRBase: prBase(), Draft: draft(),
			}
		}
	}
	if err := parse(fs, args, 2); err != nil {
		return err
	}
	if *noParams && len(params) != 0 {
		return usagef("--param and --no-params cannot be used together")
	}
	ws, name := fs.Arg(0), fs.Arg(1)
	if !flow.ValidWorkstreamName(ws) || !flow.ValidWorkstreamName(name) {
		return usagef("invalid workstream or loop name")
	}
	path := workstreamPath(ws) + "/" + collection
	patch := dispatchPatch()
	patch.Command, patch.Every = command(), every()
	if *noParams || len(params) != 0 {
		patch.Params = &params
	}
	if kind == "publisher" {
		publisher := publishPatch()
		publisher.SourcePatch = patch.SourcePatch
		if action == "set" {
			return a.post(ctx, path+"/"+escapePathSegment(name), publisher)
		}
		if publisher.Command == nil || *publisher.Command == "" {
			return usagef("--command must name an operator-registered command")
		}
		spec := flow.DefaultPublisherSpec()
		spec.Name = name
		publisher.Apply(&spec)
		return a.post(ctx, path, spec)
	}
	if action == "set" {
		path += "/" + escapePathSegment(name)
		if kind == "source" {
			return a.post(ctx, path, patch.SourcePatch)
		}
		req := api.DispatcherSetRequest{DispatcherPatch: patch}
		if patch.Skill != nil && *patch.Skill != "" {
			notes := a.out
			if *asJSON {
				notes = a.errOut
			}
			ref, err := a.dispatcherSkillRef(ctx, notes, *patch.Skill, *configPath)
			if err != nil {
				return err
			}
			if ref != "" {
				preview, err := a.previewDispatcherSkill(ctx, notes, path, ref, *yes)
				if err != nil {
					return err
				}
				req.Skill, req.SkillRef, req.SkillCommit = nil, &ref, &preview.Commit
			}
		}
		var result flow.Result
		if err := a.client.Post(ctx, path, a.requestID, req, &result); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(a.out, result)
		}
		if binding := result.Skill; binding != nil {
			printSkillBinding(a.out, *binding, result.Dispatcher)
		}
		if change := result.Dispatcher; change != nil {
			fmt.Fprintf(a.out, "dispatcher %s/%s: %s; affected runs: %s; cancelled runs: %s; pending runs: %s\n", change.Workstream, change.Name, change.Outcome,
				dash(strings.Join(change.AffectedRuns, ", ")), dash(strings.Join(change.CancelledRuns, ", ")), dash(strings.Join(change.PendingRuns, ", ")))
			return nil
		}
		return writeJSON(a.out, result)
	}
	if patch.Command == nil || *patch.Command == "" {
		return usagef("--command must name an operator-registered command")
	}
	spec := flow.DefaultDispatcherSpec()
	spec.Name = name
	patch.Apply(&spec)
	if kind == "source" {
		return a.post(ctx, path, spec.SourceSpec)
	}
	if err := spec.DispatcherSettings.Validate(spec.Every, true); err != nil {
		return usagef("%s", err)
	}
	return a.post(ctx, path, spec)
}

func (a *app) adoptSource(ctx context.Context, fs *flag.FlagSet, args []string) error {
	dryRun := fs.Bool("dry-run", false, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := positionalArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 3 {
		return usagef("usage: source adopt WORKSTREAM NAME [--dry-run] [--json] REF...")
	}
	path := workstreamPath(pos[0]) + "/sources/" + url.PathEscape(pos[1]) + "/adopt"
	var result flow.SourceAdoptResult
	if err := a.client.Post(ctx, path, "", api.SourceAdoptRequest{Refs: pos[2:], DryRun: *dryRun}, &result); err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.out, result)
	}
	for _, move := range result.Moves {
		action := "adopted"
		if result.DryRun {
			action = "would adopt"
		}
		if move.Unchanged {
			action = "unchanged"
		}
		from := move.FromSource
		if from == "" {
			from = "legacy"
		}
		if move.FromTargetID != "" {
			from += "/" + move.FromTargetID
		}
		to := move.Source
		if move.SourceTargetID != "" {
			to += "/" + move.SourceTargetID
		}
		fmt.Fprintf(a.out, "%s %s (%s): %s -> %s\n", action, move.Ref, move.ItemID, from, to)
	}
	return nil
}

func (a *app) dispatcherStatusCommand(ctx context.Context, action string, fs *flag.FlagSet, args []string) error {
	asJSON := fs.Bool("json", false, "")
	if err := parse(fs, args, 2); err != nil {
		return err
	}
	ws, name := fs.Arg(0), fs.Arg(1)
	if !flow.ValidWorkstreamName(ws) || !flow.ValidWorkstreamName(name) {
		return usagef("invalid workstream or dispatcher name")
	}
	path := dispatcherPath(ws, name)
	if action != "status" {
		if err := a.client.Post(ctx, path+"/"+action, a.requestID, struct{}{}, nil); err != nil {
			return err
		}
	}
	var status flow.DispatcherStatus
	if err := a.client.Get(ctx, path+"/status", &status); err != nil {
		if action == "resume" && flow.CodeOf(err) == flow.CodeNotFound {
			if *asJSON {
				return writeJSON(a.out, nil)
			}
			_, err := fmt.Fprintln(a.out, "dispatcher resumed; no current definition")
			return err
		}
		return err
	}
	if *asJSON {
		return writeJSON(a.out, status)
	}
	_, err := fmt.Fprintf(a.out, "paused: %t\nopen runs: %d\ndrained: %t\n", status.Paused, status.OpenRuns, status.Drained)
	return err
}

func (a *app) listLoops(ctx context.Context, path, kind string, asJSON bool) error {
	tw := tabwriter.NewWriter(a.out, 0, 2, 2, ' ', 0)
	if kind == "source" {
		var views []api.SourceView
		if err := a.client.Get(ctx, path, &views); err != nil {
			return err
		}
		if asJSON {
			return writeJSON(a.out, views)
		}
		fmt.Fprintln(tw, "NAME\tCOMMAND\tPARAMS\tEVERY")
		for _, v := range views {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", v.Name, v.Command, loopParamsText(v.Params), v.Every)
		}
	} else if kind == "publisher" {
		var views []api.PublisherView
		if err := a.client.Get(ctx, path, &views); err != nil {
			return err
		}
		if asJSON {
			return writeJSON(a.out, views)
		}
		fmt.Fprintln(tw, "NAME\tCOMMAND\tPARAMS\tEVERY\tBATCH\tGITHUB OWNER\tPAUSED")
		for _, v := range views {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%t\n", v.Name, v.Command, loopParamsText(v.Params), v.Every, v.Batch, dash(v.GitHubOwner), v.Paused)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, v := range views {
			for _, note := range v.Notes {
				fmt.Fprintf(a.out, "%s: %s\n", v.Name, a.redact(note))
			}
		}
		return nil
	} else {
		var views []api.DispatcherView
		if err := a.client.Get(ctx, path, &views); err != nil {
			return err
		}
		if asJSON {
			return writeJSON(a.out, views)
		}
		fmt.Fprintln(tw, "NAME\tCOMMAND\tPARAMS\tRUNNER\tSTAGE\tEVERY")
		for _, v := range views {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.Name, v.Command, loopParamsText(v.Params), v.Runner, v.Stage, v.Every)
		}
	}
	return tw.Flush()
}

func loopParamsText(params map[string]string) string {
	var fields []string
	for _, k := range slices.Sorted(maps.Keys(params)) {
		fields = append(fields, k+"="+params[k])
	}
	return strings.Join(fields, ",")
}
