package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

type slackLoopTransport func(*http.Request) (*http.Response, error)

func (transport slackLoopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestSlackLoopPrioritizesProposalsOverFailingAskBacklog(t *testing.T) {
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	const backlog = 40
	for index := range backlog {
		must(eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, fmt.Sprintf("Question %d", index), ""))
	}
	var writes []string
	app := app{slackTransport: slackLoopTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch req.URL.Path {
		case "/api/auth.test":
			body = `{"ok":true,"team_id":"T1"}`
		case "/api/users.lookupByEmail":
			body = `{"ok":true,"user":{"id":"UPAT","team_id":"T1","profile":{"email":"pat@example.com"},"is_email_confirmed":true,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false}}`
		case "/api/conversations.open":
			body = `{"ok":true,"channel":{"id":"DPAT"}}`
		case "/api/chat.postMessage":
			var message map[string]any
			if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
				return nil, err
			}
			text, _ := message["text"].(string)
			writes = append(writes, text)
			if strings.Contains(text, "?proposal=") {
				body = fmt.Sprintf(`{"ok":true,"channel":"DPAT","ts":"123.%06d"}`, len(writes))
			} else {
				status = http.StatusInternalServerError
			}
		default:
			return nil, fmt.Errorf("unexpected Slack method %s", req.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	loop := app.slackLoop(instance.Config{
		BoardURL: "https://board.example.com",
		Slack:    &instance.Slack{EmailDomains: []string{"example.com"}},
		Auth:     &instance.Auth{ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true},
	}, eng, "test-token")
	proposalCtx := flow.WithAuth(ctx, "https://issuer.example.com", "bot")
	for _, flag := range []string{"F1", "F2"} {
		must(eng.ProposeAction(proposalCtx, "bot", "", flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: flag, Args: json.RawMessage(`{"answer":"private proposal"}`)}))
		start := len(writes)
		if err := loop.Round(ctx); err != nil {
			t.Fatalf("ask failures failed the proposal round: %v", err)
		}
		round := writes[start:]
		if len(round) < 2 || len(round) >= backlog || !strings.Contains(round[0], "?proposal=") {
			t.Fatalf("expected a proposal before a bounded batch of failed asks: %v", round)
		}
		for _, text := range round[1:] {
			if !strings.Contains(text, "Question ") || strings.Contains(text, "?proposal=") {
				t.Fatalf("unexpected additional message: %q", text)
			}
		}
	}
}
