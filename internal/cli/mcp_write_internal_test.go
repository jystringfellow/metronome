package cli

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type forbiddenInboxTransport struct{ t *testing.T }

func (transport forbiddenInboxTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.t.Fatalf("held run reached tracker: %s %s", request.Method, request.URL.Path)
	return nil, nil
}

func TestMCPHeldRunRefusesEveryInboxWrite(t *testing.T) {
	session := &mcpSession{
		app:   &app{client: &api.Client{HTTP: &http.Client{Transport: forbiddenInboxTransport{t}}}},
		write: true, runs: map[string]*heldRun{"R1": {}}, mergeGitHub: github.GH{Run: func(context.Context, ...string) ([]byte, error) {
			t.Fatal("held run called gh")
			return nil, nil
		}},
	}
	ctx := t.Context()
	request := &mcp.CallToolRequest{}
	check := func(result *mcp.CallToolResult, _ any, err error) {
		t.Helper()
		if err != nil || result == nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "holds a run") {
			t.Fatalf("got %+v, %v; want held-run refusal", result, err)
		}
	}
	check(confirmedTool(session, "answer_ask", prepareAnswer, commitAnswer)(ctx, request, answerAskInput{}))
	check(confirmedTool(session, "approve_plan", prepareApproval, commitApproval)(ctx, request, planInput{}))
	check(confirmedTool(session, "send_back_plan", prepareSendBack, commitSendBack)(ctx, request, sendBackInput{}))
	check(confirmedTool(session, "sign_off_release", prepareSignoff, commitSignoff)(ctx, request, inboxAskInput{}))
	check(confirmedTool(session, "merge_pr", session.prepareMerge, session.commitMerge)(ctx, request, mergeInput{}))
}
