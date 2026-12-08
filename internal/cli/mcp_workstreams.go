package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type collaboratorsInput struct {
	Workstream string `json:"workstream"`
}

type collaboratorInput struct {
	Workstream string `json:"workstream"`
	Actor      string `json:"actor"`
}

type collaboratorPin struct {
	Workstream    string
	Actor         string
	Action        string
	Collaborators []string
	Owners        []string
	Archived      bool
}

func (s *mcpSession) registerCollaborators(server *mcp.Server, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(server, &mcp.Tool{Name: "list_collaborators", Description: "List active collaborators in a workstream. Active collaborators can contribute and act as item drivers in this workstream.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, input collaboratorsInput) (*mcp.CallToolResult, any, error) {
			if !flow.ValidWorkstreamName(input.Workstream) {
				return s.fail(errors.New("invalid workstream name"))
			}
			var result api.CollaboratorsResponse
			if err := s.app.client.Get(ctx, workstreamPath(input.Workstream)+"/collaborators", &result); err != nil {
				return s.fail(err)
			}
			return s.reply(result)
		})
	if !s.write {
		return
	}
	for _, action := range []string{"add", "remove"} {
		prepare := func(ctx context.Context, client api.Client, actor string, input collaboratorInput) (confirmation[collaboratorPin], error) {
			if !flow.ValidMember(input.Actor) || s.clean(input.Actor) != input.Actor {
				return confirmation[collaboratorPin]{}, errors.New("invalid collaborator identity")
			}
			return prepareCollaborator(action)(ctx, client, actor, input)
		}
		mcp.AddTool(server, confirmedWriteTool(action+"_collaborator", "After the person confirms, "+action+" a workstream collaborator. Requires an owner or operator; active collaborators can contribute and act as item drivers."), confirmedTool(s, action+"_collaborator", prepare, commitCollaborator))
	}
}

func prepareCollaborator(action string) func(context.Context, api.Client, string, collaboratorInput) (confirmation[collaboratorPin], error) {
	return func(ctx context.Context, client api.Client, _ string, input collaboratorInput) (confirmation[collaboratorPin], error) {
		if !flow.ValidWorkstreamName(input.Workstream) {
			return confirmation[collaboratorPin]{}, errors.New("invalid workstream name")
		}
		if !flow.ValidMember(input.Actor) {
			return confirmation[collaboratorPin]{}, errors.New("invalid collaborator identity")
		}
		var streams []flow.WorkstreamView
		if err := client.Get(ctx, "/v1/workstreams?archived=true", &streams); err != nil {
			return confirmation[collaboratorPin]{}, err
		}
		for _, stream := range streams {
			if stream.Name != input.Workstream {
				continue
			}
			if stream.Archived {
				return confirmation[collaboratorPin]{}, &flow.Error{Code: flow.CodeConflict, Message: "workstream is archived"}
			}
			var active api.CollaboratorsResponse
			if err := client.Get(ctx, workstreamPath(input.Workstream)+"/collaborators", &active); err != nil {
				return confirmation[collaboratorPin]{}, err
			}
			collaborators, owners := slices.Clone(active.Collaborators), slices.Clone(stream.Owners)
			slices.Sort(collaborators)
			collaborators = slices.Compact(collaborators)
			slices.Sort(owners)
			owners = slices.Compact(owners)
			pin := collaboratorPin{Workstream: stream.Name, Actor: input.Actor, Action: action, Collaborators: collaborators, Owners: owners, Archived: stream.Archived}
			return confirmation[collaboratorPin]{pin: pin, message: fmt.Sprintf("%s collaborator %q in workstream %q?\nActive collaborators: %q\nOwners: %q\nArchived: %t\nActive collaborators can contribute and act as item drivers in this workstream; management remains restricted to owners and operators.", action, input.Actor, stream.Name, collaborators, owners, stream.Archived)}, nil
		}
		return confirmation[collaboratorPin]{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream"}
	}
}

func commitCollaborator(ctx context.Context, client api.Client, _ string, pin collaboratorPin, _, nonce string) (any, error) {
	return postInboxAction(ctx, client, workstreamPath(pin.Workstream)+"/collaborators/"+pin.Action, nonce, api.OwnerRequest{Actor: pin.Actor}, "")
}
