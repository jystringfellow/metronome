package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type pendingConfirm struct {
	tool, actor string
	args        []byte
	pinned      any
	message     string
	expires     time.Time
}

type confirmation[Pin any] struct {
	pin     Pin
	message string
	edit    string
	value   string
}

type confirmProperty struct {
	Type    string  `json:"type"`
	Title   string  `json:"title"`
	Default *string `json:"default,omitempty"`
}

type confirmSchema struct {
	Type       string                     `json:"type"`
	Properties map[string]confirmProperty `json:"properties"`
	Required   []string                   `json:"required"`
}

func (s *mcpSession) failCode(code string, status int, err error) (*mcp.CallToolResult, any, error) {
	message := s.clean(err.Error())
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}},
		StructuredContent: map[string]any{"error": map[string]any{"code": code, "status": status, "message": message}}}, nil, nil
}

func (s *mcpSession) writeError(err error) (*mcp.CallToolResult, any, error) {
	var refusal *api.StatusError
	var detail *flow.Error
	if (errors.As(err, &refusal) && refusal.Code == 409) || (errors.As(err, &detail) && detail.Code == flow.CodeConflict) {
		return s.failCode("conflict", 409, err)
	}
	return s.fail(err)
}

func (s *mcpSession) invalidConfirmation() (*mcp.CallToolResult, any, error) {
	return s.failCode("invalid_confirmation", 400, errors.New("invalid or expired confirmation; start a new tool call"))
}

func (s *mcpSession) takeConfirmation(nonce string) (pendingConfirm, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, found := s.pending[nonce]
	delete(s.pending, nonce)
	return pending, found && time.Now().Before(pending.expires)
}

func (s *mcpSession) rememberConfirmation(pending pendingConfirm) (string, error) {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	nonce := base64.RawURLEncoding.EncodeToString(entropy[:])
	now := time.Now()
	pending.expires = now.Add(10 * time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[string]pendingConfirm)
	}
	for key, previous := range s.pending {
		if !now.Before(previous.expires) {
			delete(s.pending, key)
		}
	}
	if len(s.pending) >= 256 {
		return "", errors.New("too many pending confirmations; finish an open confirmation before starting another")
	}
	s.pending[nonce] = pending
	return nonce, nil
}

func confirmedTool[Input, Pin any](s *mcpSession, name string,
	prepare func(context.Context, api.Client, string, Input) (confirmation[Pin], error),
	commit func(context.Context, api.Client, string, Pin, string, string) (any, error),
) mcp.ToolHandlerFor[Input, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, input Input) (*mcp.CallToolResult, any, error) {
		client, err := s.writeGuard(ctx)
		if err != nil {
			return s.fail(err)
		}
		caps := req.ClientCapabilities()
		if caps == nil || caps.Elicitation == nil || (caps.Elicitation.Form == nil && caps.Elicitation.URL != nil) {
			return s.fail(errors.New("this MCP client cannot ask you to confirm; use the metronome CLI or the board"))
		}
		args, err := json.Marshal(input)
		if err != nil {
			return s.fail(err)
		}
		nonce, responses := req.Params.RequestState, req.Params.InputResponses
		var pending pendingConfirm
		var reply *mcp.ElicitResult
		if nonce != "" || responses != nil {
			var found bool
			pending, found = s.takeConfirmation(nonce)
			reply, _ = responses["confirm"].(*mcp.ElicitResult)
			if !found || pending.tool != name || !bytes.Equal(pending.args, args) || len(responses) != 1 || reply == nil {
				return s.invalidConfirmation()
			}
		}
		actor, err := inboxActor(ctx, client)
		if err != nil {
			return s.fail(err)
		}
		if reply != nil {
			if pending.actor != actor {
				return s.invalidConfirmation()
			}
			switch reply.Action {
			case "decline":
				return s.reply(map[string]any{"changed": false, "outcome": "declined"})
			case "cancel":
				return s.reply(map[string]any{"changed": false, "outcome": "cancelled"})
			case "accept":
				if confirmed, ok := reply.Content["confirm"].(bool); !ok || !confirmed {
					return s.invalidConfirmation()
				}
			default:
				return s.invalidConfirmation()
			}
		}
		current, err := prepare(ctx, client, actor, input)
		if err != nil {
			if reply != nil {
				return s.failCode("conflict", 409, fmt.Errorf("cannot apply the confirmed action: %w", err))
			}
			return s.writeError(err)
		}
		if reply == nil {
			properties := map[string]confirmProperty{"confirm": {Type: "boolean", Title: "Confirm"}}
			if current.edit != "" {
				value := s.clean(current.value)
				properties[current.edit] = confirmProperty{Type: "string", Title: current.edit, Default: &value}
			}
			nonce, err := s.rememberConfirmation(pendingConfirm{tool: name, actor: actor, args: args, pinned: current.pin, message: current.message})
			if err != nil {
				return s.fail(err)
			}
			return &mcp.CallToolResult{RequestState: nonce, InputRequests: mcp.InputRequestMap{"confirm": &mcp.ElicitParams{
				Mode: "form", Message: s.clean(current.message), RequestedSchema: confirmSchema{Type: "object", Properties: properties, Required: []string{"confirm"}},
			}}}, nil, nil
		}
		if !reflect.DeepEqual(pending.pinned, current.pin) || current.message != pending.message {
			return s.failCode("conflict", 409, errors.New("the confirmed details changed; review them in a new tool call"))
		}
		value := s.clean(current.value)
		if edited, exists := reply.Content[current.edit]; exists && current.edit != "" {
			var ok bool
			value, ok = edited.(string)
			if !ok {
				return s.invalidConfirmation()
			}
		}
		if err := s.checkWriteScope(); err != nil {
			return s.fail(err)
		}
		result, err := commit(ctx, client, actor, current.pin, value, nonce)
		if err != nil {
			return s.writeError(err)
		}
		return s.reply(result)
	}
}
