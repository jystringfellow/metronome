package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listDispatchersInput struct {
	Workstream string `json:"workstream"`
}

type dispatcherRefInput struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name" jsonschema:"dispatcher name"`
}

type dispatcherFields struct {
	Stage        *string            `json:"stage,omitempty" jsonschema:"plan, execute or release (execute by default)"`
	Params       *map[string]string `json:"params,omitempty" jsonschema:"parameters the registered command declares; on set, {} clears them"`
	Every        *string            `json:"every,omitempty" jsonschema:"lease interval as a positive whole-second Go duration (5m by default)"`
	Assigned     *bool              `json:"assigned,omitempty" jsonschema:"claim only work assigned to the runner"`
	Concurrency  *int               `json:"concurrency,omitempty" jsonschema:"simultaneous runs, 1 to 64 (1 by default)"`
	Remote       *bool              `json:"remote,omitempty" jsonschema:"poll a remote task instead of waiting for a local child"`
	Poll         *string            `json:"poll,omitempty" jsonschema:"remote poll interval as a positive whole-second Go duration; requires remote"`
	Idle         *string            `json:"idle,omitempty" jsonschema:"initial idle backoff as a positive whole-second Go duration (30s by default)"`
	MaxIdle      *string            `json:"max_idle,omitempty" jsonschema:"maximum idle backoff as a positive whole-second Go duration (5m by default)"`
	MaxFailures  *int               `json:"max_failures,omitempty" jsonschema:"consecutive failures before the dispatcher stops (3 by default)"`
	OpenPR       *bool              `json:"open_pr,omitempty" jsonschema:"open a pull request for submitted work; requires stage execute"`
	PRBase       *string            `json:"pr_base,omitempty" jsonschema:"pull request base branch; requires open_pr"`
	Draft        *bool              `json:"draft,omitempty" jsonschema:"open pull requests as drafts; requires open_pr"`
	LinkTemplate *string            `json:"link_template,omitempty" jsonschema:"remote task link template; empty clears it"`
}

type addDispatcherInput struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name" jsonschema:"dispatcher name"`
	Command    string `json:"command" jsonschema:"name of a command the operator registered for dispatch; raw command lines are not accepted"`
	Runner     string `json:"runner" jsonschema:"runner the dispatcher claims for"`
	dispatcherFields
}

type setDispatcherInput struct {
	Workstream string  `json:"workstream"`
	Name       string  `json:"name" jsonschema:"dispatcher name"`
	Command    *string `json:"command,omitempty" jsonschema:"name of a command the operator registered for dispatch; raw command lines are not accepted"`
	Runner     *string `json:"runner,omitempty" jsonschema:"runner the dispatcher claims for"`
	SkillRef   *string `json:"skill_ref,omitempty" jsonschema:"bind a skill by owner/repo//path@ref; registers the pin first if needed, subject to skill_sources"`
	dispatcherFields
}

type dispatcherPin struct {
	Workstream string
	Name       string
	Action     string
	Current    *api.DispatcherView
	Paused     bool
	Result     *flow.DispatcherSpec
	SkillRef   string
	Skill      *api.DispatcherSkillPreview
}

var dispatcherCLI = map[string]string{
	"add":    "metronome dispatcher add WORKSTREAM NAME --command REGISTERED_COMMAND --runner RUNNER",
	"set":    "metronome dispatcher set WORKSTREAM NAME",
	"remove": "metronome dispatcher remove WORKSTREAM NAME",
	"pause":  "metronome dispatcher pause WORKSTREAM NAME",
	"resume": "metronome dispatcher resume WORKSTREAM NAME",
}

func (s *mcpSession) registerDispatchers(server *mcp.Server, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_dispatchers", Annotations: readOnly,
		Description: "List a workstream's stored dispatchers with their stage, registered command, runner, params, limits, polling, PR options and paused state, as `metronome dispatcher list --json` shows them."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input listDispatchersInput) (*mcp.CallToolResult, any, error) {
			if !flow.ValidWorkstreamName(input.Workstream) {
				return s.fail(errors.New("invalid workstream name"))
			}
			var views []api.DispatcherView
			if err := s.app.client.Get(ctx, workstreamPath(input.Workstream)+"/dispatchers", &views); err != nil {
				return s.fail(err)
			}
			return s.reply(views)
		})
	mcp.AddTool(server, &mcp.Tool{Name: "dispatcher_status", Annotations: readOnly,
		Description: "Read a dispatcher's health: paused, open runs with a live lease and drained, as `metronome dispatcher status --json` shows it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input dispatcherRefInput) (*mcp.CallToolResult, any, error) {
			if !flow.ValidWorkstreamName(input.Workstream) || !flow.ValidWorkstreamName(input.Name) {
				return s.fail(errors.New("invalid workstream or dispatcher name"))
			}
			var status flow.DispatcherStatus
			if err := s.app.client.Get(ctx, dispatcherPath(input.Workstream, input.Name)+"/status", &status); err != nil {
				return s.fail(err)
			}
			return s.reply(status)
		})
	if !s.write {
		return
	}
	const owners = " Requires a workstream owner or operator."
	mcp.AddTool(server, confirmedWriteTool("add_dispatcher", "After the person confirms the full dispatcher, add a stored dispatcher that runs a registered command."+owners),
		confirmedToolWithCLI(s, "add_dispatcher", dispatcherCLI["add"], prepareAddDispatcher, commitDispatcher))
	mcp.AddTool(server, confirmedWriteTool("set_dispatcher", "After the person confirms the full resulting dispatcher, change a stored dispatcher. Omitted fields keep their values."+owners),
		confirmedToolWithCLI(s, "set_dispatcher", dispatcherCLI["set"], prepareSetDispatcher, commitDispatcher))
	for _, action := range []string{"remove", "pause", "resume"} {
		description := map[string]string{
			"remove": "After the person confirms, remove a stored dispatcher; its recorded runs are released.",
			"pause":  "After the person confirms, pause a dispatcher so it takes no new claims while its open runs finish.",
			"resume": "After the person confirms, resume a paused dispatcher so it takes new claims.",
		}[action]
		mcp.AddTool(server, confirmedWriteTool(action+"_dispatcher", description+owners),
			confirmedToolWithCLI(s, action+"_dispatcher", dispatcherCLI[action], prepareDispatcherRef(action), commitDispatcher))
	}
}

func wholeSeconds(field string, value *string) error {
	if value == nil {
		return nil
	}
	duration, err := time.ParseDuration(*value)
	if err != nil || duration <= 0 || duration%time.Second != 0 {
		return &flow.Error{Code: flow.CodeInvalid, Message: field + " must be a positive whole-second duration"}
	}
	return nil
}

func registeredCommand(command *string) error {
	if command != nil && *command == "" {
		return &flow.Error{Code: flow.CodeInvalid, Message: "command must name an operator-registered command"}
	}
	if command != nil && !flow.ValidWorkstreamName(*command) {
		return &flow.Error{Code: flow.CodeInvalid, Message: "raw commands are not accepted; name a command registered by the operator"}
	}
	return nil
}

func (o dispatcherFields) patch(command, runner *string) (flow.DispatcherPatch, error) {
	if err := registeredCommand(command); err != nil {
		return flow.DispatcherPatch{}, err
	}
	for field, value := range map[string]*string{"every": o.Every, "poll": o.Poll, "idle": o.Idle, "max_idle": o.MaxIdle} {
		if err := wholeSeconds(field, value); err != nil {
			return flow.DispatcherPatch{}, err
		}
	}
	patch := flow.DispatcherPatch{
		LinkTemplate: o.LinkTemplate, Runner: runner, Stage: o.Stage, Assigned: o.Assigned, Concurrency: o.Concurrency,
		Remote: o.Remote, Poll: o.Poll, Idle: o.Idle, MaxIdle: o.MaxIdle, MaxFailures: o.MaxFailures,
		OpenPR: o.OpenPR, PRBase: o.PRBase, Draft: o.Draft,
	}
	patch.Command, patch.Every = command, o.Every
	if o.Params != nil {
		params := maps.Clone(*o.Params)
		if params == nil {
			params = map[string]string{}
		}
		patch.Params = &params
	}
	return patch, nil
}

func readDispatcher(ctx context.Context, client api.Client, ws, name string) (*api.DispatcherView, error) {
	if !flow.ValidWorkstreamName(ws) || !flow.ValidWorkstreamName(name) {
		return nil, &flow.Error{Code: flow.CodeInvalid, Message: "invalid workstream or dispatcher name"}
	}
	if err := activeWorkstream(ctx, client, ws); err != nil {
		return nil, err
	}
	var views []api.DispatcherView
	if err := client.Get(ctx, workstreamPath(ws)+"/dispatchers", &views); err != nil {
		return nil, err
	}
	for _, view := range views {
		if view.Name == name {
			view.Params = maps.Clone(view.Params)
			return &view, nil
		}
	}
	return nil, nil
}

func activeWorkstream(ctx context.Context, client api.Client, ws string) error {
	var streams []flow.WorkstreamView
	if err := client.Get(ctx, "/v1/workstreams?archived=true", &streams); err != nil {
		return err
	}
	index := slices.IndexFunc(streams, func(stream flow.WorkstreamView) bool { return stream.Name == ws })
	if index < 0 {
		return &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"}
	}
	if streams[index].Archived {
		return &flow.Error{Code: flow.CodeConflict, Message: "workstream is archived"}
	}
	return nil
}

func prepareAddDispatcher(ctx context.Context, client api.Client, _ string, input addDispatcherInput) (confirmation[dispatcherPin], error) {
	patch, err := input.patch(&input.Command, &input.Runner)
	if err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	current, err := readDispatcher(ctx, client, input.Workstream, input.Name)
	if err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	if current != nil {
		return confirmation[dispatcherPin]{}, &flow.Error{Code: flow.CodeConflict, Message: "a stored loop with this name already exists"}
	}
	spec := flow.DefaultDispatcherSpec()
	spec.Name = input.Name
	patch.Apply(&spec)
	return dispatcherConfirmation("add", input.Workstream, nil, &spec, false)
}

func prepareSetDispatcher(ctx context.Context, client api.Client, _ string, input setDispatcherInput) (confirmation[dispatcherPin], error) {
	patch, err := input.patch(input.Command, input.Runner)
	if err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	current, err := readDispatcher(ctx, client, input.Workstream, input.Name)
	if err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	if current == nil {
		return confirmation[dispatcherPin]{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown dispatcher"}
	}
	spec := current.DispatcherSpec
	if current.Pending != nil {
		spec = current.Pending.Spec
	}
	spec.Params = maps.Clone(spec.Params)
	patch.Apply(&spec)
	if input.SkillRef == nil {
		return dispatcherConfirmation("set", input.Workstream, current, &spec, false)
	}
	var preview api.DispatcherSkillPreview
	if err := client.Post(ctx, dispatcherPath(input.Workstream, input.Name)+"/skill-preview", "", api.DispatcherSkillRequest{SkillRef: *input.SkillRef}, &preview); err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	spec.Skill = preview.Name
	confirm, err := dispatcherConfirmation("set", input.Workstream, current, &spec, preview.Status != api.SkillRefRegistered)
	if err != nil {
		return confirmation[dispatcherPin]{}, err
	}
	confirm.pin.SkillRef, confirm.pin.Skill = *input.SkillRef, &preview
	confirm.message += "\n" + skillPreviewText(preview)
	return confirm, nil
}

func skillPreviewText(preview api.DispatcherSkillPreview) string {
	source := preview.Repo + "//" + preview.Path + "@" + preview.Ref
	switch preview.Status {
	case api.SkillRefNew:
		return fmt.Sprintf("Skill: registers %s from %s at commit %s and binds it", preview.Name, source, preview.Commit)
	case api.SkillRefMoved:
		text := fmt.Sprintf("Skill: re-pins %s from %s to %s (%s moved) and binds it\nDiff:\n", preview.Name, preview.OldCommit, preview.Commit, source)
		if preview.Diff == "" {
			text += "no content changes"
		} else {
			text += strings.TrimSuffix(preview.Diff, "\n")
		}
		if preview.Truncated {
			text += "\n(diff truncated)"
		}
		return text
	default:
		return fmt.Sprintf("Skill: binds %s, already registered from %s at commit %s; the registry is unchanged", preview.Name, source, preview.Commit)
	}
}

func prepareDispatcherRef(action string) func(context.Context, api.Client, string, dispatcherRefInput) (confirmation[dispatcherPin], error) {
	return func(ctx context.Context, client api.Client, _ string, input dispatcherRefInput) (confirmation[dispatcherPin], error) {
		current, err := readDispatcher(ctx, client, input.Workstream, input.Name)
		if err != nil {
			return confirmation[dispatcherPin]{}, err
		}
		if action == "remove" {
			if current == nil {
				return confirmation[dispatcherPin]{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown dispatcher"}
			}
			return dispatcherConfirmation(action, input.Workstream, current, nil, false)
		}
		var status flow.DispatcherStatus
		if err := client.Get(ctx, dispatcherPath(input.Workstream, input.Name)+"/status", &status); err != nil {
			return confirmation[dispatcherPin]{}, err
		}
		if current == nil {
			pin := dispatcherPin{Workstream: input.Workstream, Name: input.Name, Action: action, Paused: status.Paused}
			return confirmation[dispatcherPin]{pin: pin, message: fmt.Sprintf("%s dispatcher %q in workstream %q?\nDefinition: instance configuration file (not stored)\nPaused: %t", action, input.Name, input.Workstream, status.Paused)}, nil
		}
		current.Paused = status.Paused
		return dispatcherConfirmation(action, input.Workstream, current, nil, false)
	}
}

func dispatcherConfirmation(action, ws string, current *api.DispatcherView, result *flow.DispatcherSpec, repin bool) (confirmation[dispatcherPin], error) {
	pin := dispatcherPin{Workstream: ws, Action: action, Current: current, Result: result}
	shown := result
	if current != nil {
		pin.Name, pin.Paused = current.Name, current.Paused
		if shown == nil {
			shown = &current.DispatcherSpec
		}
	}
	if result != nil {
		pin.Name = result.Name
		if err := result.DispatcherSettings.Validate(result.Every, result.Command != ""); err != nil {
			return confirmation[dispatcherPin]{}, &flow.Error{Code: flow.CodeInvalid, Message: err.Error()}
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s dispatcher %q in workstream %q?\n", action, pin.Name, ws)
	if result != nil && action != "add" {
		text.WriteString("Resulting dispatcher:\n")
	}
	text.WriteString(dispatcherText(*shown))
	if current != nil {
		fmt.Fprintf(&text, "\nCurrent revision: %d\nPaused: %t", current.Revision, current.Paused)
	}
	if action == "set" && current != nil {
		changed := dispatcherChanges(current.DispatcherSpec, *result)
		if repin && !slices.Contains(changed, "skill") {
			changed = append(changed, "skill")
		}
		if len(changed) != 0 {
			fmt.Fprintf(&text, "\nChanged: %s", strings.Join(changed, ", "))
		} else {
			text.WriteString("\nChanged: nothing")
		}
	}
	return confirmation[dispatcherPin]{pin: pin, message: text.String()}, nil
}

func dispatcherText(spec flow.DispatcherSpec) string {
	params := "none"
	if len(spec.Params) != 0 {
		params = loopParamsText(spec.Params)
	}
	return fmt.Sprintf("Stage: %s\nRegistered command: %s\nRunner: %s\nParams: %s\nAssigned only: %t\nConcurrency: %d\nLease interval (every): %s\nIdle: %s, max idle: %s\nMax failures: %d\nRemote: %t, poll: %s\nOpen PR: %t, PR base: %s, draft: %t\nLink template: %s",
		spec.Stage, spec.Command, spec.Runner, params, spec.Assigned, spec.Concurrency, spec.Every, spec.Idle, spec.MaxIdle,
		spec.MaxFailures, spec.Remote, dash(spec.Poll), spec.OpenPR, dash(spec.PRBase), spec.Draft, dash(spec.LinkTemplate))
}

func dispatcherChanges(before, after flow.DispatcherSpec) []string {
	var changed []string
	for _, field := range []struct {
		name string
		same bool
	}{
		{"stage", before.Stage == after.Stage}, {"command", before.Command == after.Command}, {"runner", before.Runner == after.Runner},
		{"params", maps.Equal(before.Params, after.Params)}, {"assigned", before.Assigned == after.Assigned},
		{"concurrency", before.Concurrency == after.Concurrency}, {"every", before.Every == after.Every},
		{"idle", before.Idle == after.Idle}, {"max_idle", before.MaxIdle == after.MaxIdle}, {"max_failures", before.MaxFailures == after.MaxFailures},
		{"remote", before.Remote == after.Remote}, {"poll", before.Poll == after.Poll}, {"open_pr", before.OpenPR == after.OpenPR},
		{"pr_base", before.PRBase == after.PRBase}, {"draft", before.Draft == after.Draft}, {"link_template", before.LinkTemplate == after.LinkTemplate},
		{"skill", before.Skill == after.Skill},
	} {
		if !field.same {
			changed = append(changed, field.name)
		}
	}
	return changed
}

func commitDispatcher(ctx context.Context, client api.Client, _ string, pin dispatcherPin, _, nonce string) (any, error) {
	path := dispatcherPath(pin.Workstream, pin.Name)
	var payload any = struct{}{}
	switch pin.Action {
	case "add":
		path, payload = workstreamPath(pin.Workstream)+"/dispatchers", *pin.Result
	case "set":
		spec := *pin.Result
		params := maps.Clone(spec.Params)
		if params == nil {
			params = map[string]string{}
		}
		patch := flow.DispatcherPatch{
			LinkTemplate: &spec.LinkTemplate, Runner: &spec.Runner, Stage: &spec.Stage, Assigned: &spec.Assigned,
			Concurrency: &spec.Concurrency, Remote: &spec.Remote, Poll: &spec.Poll, Idle: &spec.Idle, MaxIdle: &spec.MaxIdle,
			MaxFailures: &spec.MaxFailures, OpenPR: &spec.OpenPR, PRBase: &spec.PRBase, Draft: &spec.Draft,
		}
		patch.Command, patch.Every, patch.Params = &spec.Command, &spec.Every, &params
		payload = patch
		if pin.Skill != nil {
			payload = api.DispatcherSetRequest{DispatcherPatch: patch, SkillRef: &pin.SkillRef, SkillCommit: &pin.Skill.Commit}
		}
	default:
		path += "/" + pin.Action
	}
	var result flow.Result
	if err := client.Post(ctx, path, "mcp-confirm:"+nonce, payload, &result); err != nil {
		return nil, err
	}
	output := mcpCommitResult(result)
	if len(result.Events) != 0 {
		output["status"] = map[string]string{"add": "added", "set": "updated", "remove": "removed", "pause": "paused", "resume": "resumed"}[pin.Action]
	}
	switch pin.Action {
	case "add", "set":
		view, err := readDispatcher(ctx, client, pin.Workstream, pin.Name)
		if err != nil {
			return nil, err
		}
		output["dispatcher"] = view
		if result.Dispatcher != nil {
			output["dispatcher_change"] = result.Dispatcher
		}
		if result.Skill != nil {
			output["skill"] = result.Skill
		}
	case "pause", "resume":
		var status flow.DispatcherStatus
		if err := client.Get(ctx, dispatcherPath(pin.Workstream, pin.Name)+"/status", &status); err != nil {
			if pin.Action != "resume" || flow.CodeOf(err) != flow.CodeNotFound {
				return nil, err
			}
			output["dispatcher_status"] = nil
		} else {
			output["dispatcher_status"] = status
		}
	}
	return output, nil
}
