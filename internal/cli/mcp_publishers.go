package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type publisherRefInput struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name" jsonschema:"publisher name"`
}

type publisherFields struct {
	Params      *map[string]string `json:"params,omitempty" jsonschema:"parameters the registered command declares; on set, {} clears them"`
	Every       *string            `json:"every,omitempty" jsonschema:"publishing interval as a positive whole-second Go duration (5m by default)"`
	Batch       *int               `json:"batch,omitempty" jsonschema:"transitions offered per command run, 1 to 1000 (100 by default)"`
	GitHubOwner *string            `json:"github_owner,omitempty" jsonschema:"GitHub owner whose App installation token the command receives; must match the registered command's github_owner when it sets one; empty clears it"`
}

type addPublisherInput struct {
	Workstream string `json:"workstream"`
	Name       string `json:"name" jsonschema:"publisher name"`
	Command    string `json:"command" jsonschema:"name of a command the operator registered for publish; raw command lines are not accepted"`
	publisherFields
}

type setPublisherInput struct {
	Workstream string  `json:"workstream"`
	Name       string  `json:"name" jsonschema:"publisher name"`
	Command    *string `json:"command,omitempty" jsonschema:"name of a command the operator registered for publish; raw command lines are not accepted"`
	publisherFields
}

type publisherPin struct {
	Workstream string
	Name       string
	Action     string
	Current    *flow.StoredPublisher
	Result     *flow.PublisherSpec
}

var publisherCLI = map[string]string{
	"add":    "metronome publisher add WORKSTREAM NAME --command REGISTERED_COMMAND",
	"set":    "metronome publisher set WORKSTREAM NAME",
	"remove": "metronome publisher remove WORKSTREAM NAME",
	"pause":  "metronome publisher pause WORKSTREAM NAME",
	"resume": "metronome publisher resume WORKSTREAM NAME",
}

func (s *mcpSession) registerPublishers(server *mcp.Server, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_publishers", Annotations: readOnly,
		Description: "List a workstream's stored publishers with their registered command, params, interval, batch, GitHub owner and paused state, as `metronome publisher list --json` shows them."},
		func(ctx context.Context, _ *mcp.CallToolRequest, input listDispatchersInput) (*mcp.CallToolResult, any, error) {
			if !flow.ValidWorkstreamName(input.Workstream) {
				return s.fail(errors.New("invalid workstream name"))
			}
			var views []flow.StoredPublisher
			if err := s.app.client.Get(ctx, workstreamPath(input.Workstream)+"/publishers", &views); err != nil {
				return s.fail(err)
			}
			return s.reply(views)
		})
	if !s.write {
		return
	}
	const owners = " Requires a workstream owner or operator."
	mcp.AddTool(server, confirmedWriteTool("add_publisher", "After the person confirms the full publisher, add a stored publisher that runs a registered command; it starts at the beginning of the workstream's transition stream."+owners),
		confirmedToolWithCLI(s, "add_publisher", publisherCLI["add"], prepareAddPublisher, commitPublisher))
	mcp.AddTool(server, confirmedWriteTool("set_publisher", "After the person confirms the full resulting publisher, change a stored publisher. Omitted fields keep their values and the publisher keeps its position in the stream."+owners),
		confirmedToolWithCLI(s, "set_publisher", publisherCLI["set"], prepareSetPublisher, commitPublisher))
	for _, action := range []string{"remove", "pause", "resume"} {
		description := map[string]string{
			"remove": "After the person confirms, remove a stored publisher.",
			"pause":  "After the person confirms, pause a stored publisher; it keeps its position in the stream.",
			"resume": "After the person confirms, resume a paused stored publisher from where it stopped.",
		}[action]
		mcp.AddTool(server, confirmedWriteTool(action+"_publisher", description+owners),
			confirmedToolWithCLI(s, action+"_publisher", publisherCLI[action], preparePublisherRef(action), commitPublisher))
	}
}

func (o publisherFields) patch(command *string) (flow.PublisherPatch, error) {
	if err := registeredCommand(command); err != nil {
		return flow.PublisherPatch{}, err
	}
	if err := wholeSeconds("every", o.Every); err != nil {
		return flow.PublisherPatch{}, err
	}
	patch := flow.PublisherPatch{Batch: o.Batch, GitHubOwner: o.GitHubOwner}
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

func readPublisher(ctx context.Context, client api.Client, ws, name string) (*flow.StoredPublisher, error) {
	if !flow.ValidWorkstreamName(ws) || !flow.ValidWorkstreamName(name) {
		return nil, &flow.Error{Code: flow.CodeInvalid, Message: "invalid workstream or publisher name"}
	}
	if err := activeWorkstream(ctx, client, ws); err != nil {
		return nil, err
	}
	var views []flow.StoredPublisher
	if err := client.Get(ctx, workstreamPath(ws)+"/publishers", &views); err != nil {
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

func prepareAddPublisher(ctx context.Context, client api.Client, _ string, input addPublisherInput) (confirmation[publisherPin], error) {
	patch, err := input.patch(&input.Command)
	if err != nil {
		return confirmation[publisherPin]{}, err
	}
	current, err := readPublisher(ctx, client, input.Workstream, input.Name)
	if err != nil {
		return confirmation[publisherPin]{}, err
	}
	if current != nil {
		return confirmation[publisherPin]{}, &flow.Error{Code: flow.CodeConflict, Message: "a stored loop with this name already exists"}
	}
	spec := flow.DefaultPublisherSpec()
	spec.Name = input.Name
	patch.Apply(&spec)
	return publisherConfirmation("add", input.Workstream, nil, &spec)
}

func prepareSetPublisher(ctx context.Context, client api.Client, _ string, input setPublisherInput) (confirmation[publisherPin], error) {
	patch, err := input.patch(input.Command)
	if err != nil {
		return confirmation[publisherPin]{}, err
	}
	current, err := readPublisher(ctx, client, input.Workstream, input.Name)
	if err != nil {
		return confirmation[publisherPin]{}, err
	}
	if current == nil {
		return confirmation[publisherPin]{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown publisher"}
	}
	spec := current.PublisherSpec
	spec.Params = maps.Clone(spec.Params)
	patch.Apply(&spec)
	return publisherConfirmation("set", input.Workstream, current, &spec)
}

func preparePublisherRef(action string) func(context.Context, api.Client, string, publisherRefInput) (confirmation[publisherPin], error) {
	return func(ctx context.Context, client api.Client, _ string, input publisherRefInput) (confirmation[publisherPin], error) {
		current, err := readPublisher(ctx, client, input.Workstream, input.Name)
		if err != nil {
			return confirmation[publisherPin]{}, err
		}
		if current == nil {
			return confirmation[publisherPin]{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown publisher"}
		}
		return publisherConfirmation(action, input.Workstream, current, nil)
	}
}

func publisherConfirmation(action, ws string, current *flow.StoredPublisher, result *flow.PublisherSpec) (confirmation[publisherPin], error) {
	pin := publisherPin{Workstream: ws, Action: action, Current: current, Result: result}
	shown := result
	if current != nil {
		pin.Name = current.Name
		if shown == nil {
			shown = &current.PublisherSpec
		}
	}
	if result != nil {
		pin.Name = result.Name
		if result.Batch < 1 || result.Batch > 1000 {
			return confirmation[publisherPin]{}, &flow.Error{Code: flow.CodeInvalid, Message: "batch must be 1 to 1000"}
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s publisher %q in workstream %q?\n", action, pin.Name, ws)
	if result != nil && action != "add" {
		text.WriteString("Resulting publisher:\n")
	}
	text.WriteString(publisherText(*shown))
	if action == "add" {
		text.WriteString("\nStarts at the beginning of the workstream's transition stream")
	}
	if current != nil {
		fmt.Fprintf(&text, "\nCurrent revision: %d\nPaused: %t", current.Revision, current.Paused)
	}
	if action == "set" && current != nil {
		changed := publisherChanges(current.PublisherSpec, *result)
		if len(changed) != 0 {
			fmt.Fprintf(&text, "\nChanged: %s", strings.Join(changed, ", "))
		} else {
			text.WriteString("\nChanged: nothing")
		}
	}
	return confirmation[publisherPin]{pin: pin, message: text.String()}, nil
}

func publisherText(spec flow.PublisherSpec) string {
	params := "none"
	if len(spec.Params) != 0 {
		params = loopParamsText(spec.Params)
	}
	return fmt.Sprintf("Registered command: %s\nParams: %s\nInterval (every): %s\nBatch: %d\nGitHub owner: %s",
		spec.Command, params, spec.Every, spec.Batch, dash(spec.GitHubOwner))
}

func publisherChanges(before, after flow.PublisherSpec) []string {
	var changed []string
	for _, field := range []struct {
		name string
		same bool
	}{
		{"command", before.Command == after.Command}, {"params", maps.Equal(before.Params, after.Params)},
		{"every", before.Every == after.Every}, {"batch", before.Batch == after.Batch}, {"github_owner", before.GitHubOwner == after.GitHubOwner},
	} {
		if !field.same {
			changed = append(changed, field.name)
		}
	}
	return changed
}

func commitPublisher(ctx context.Context, client api.Client, _ string, pin publisherPin, _, nonce string) (any, error) {
	path := workstreamPath(pin.Workstream) + "/publishers/" + escapePathSegment(pin.Name)
	var payload any = struct{}{}
	switch pin.Action {
	case "add":
		path, payload = workstreamPath(pin.Workstream)+"/publishers", *pin.Result
	case "set":
		spec := *pin.Result
		params := maps.Clone(spec.Params)
		if params == nil {
			params = map[string]string{}
		}
		patch := flow.PublisherPatch{Batch: &spec.Batch, GitHubOwner: &spec.GitHubOwner}
		patch.Command, patch.Every, patch.Params = &spec.Command, &spec.Every, &params
		payload = patch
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
	if pin.Action != "remove" {
		view, err := readPublisher(ctx, client, pin.Workstream, pin.Name)
		if err != nil {
			return nil, err
		}
		output["publisher"] = view
	}
	return output, nil
}
