package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
	loop := app.slackLoops(instance.Config{
		BoardURL: "https://board.example.com",
		Slack:    &instance.Slack{EmailDomains: []string{"example.com"}},
		Auth:     &instance.Auth{ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true},
	}, eng, "test-token", "")[0]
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

func TestSlackLoopSharesMethodCooldownBetweenProposalAndAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
		must(eng.RaiseFlag(ctx, "bot", "", subject, flow.AskAnswer, "First question", ""))
		proposalCtx := flow.WithAuth(ctx, "https://issuer.example.com", "bot")
		must(eng.ProposeAction(proposalCtx, "bot", "", flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: "F1", Args: json.RawMessage(`{"answer":"private proposal"}`)}))
		var posts, updates int
		app := app{slackTransport: slackLoopTransport(func(req *http.Request) (*http.Response, error) {
			response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
			var body string
			switch req.URL.Path {
			case "/api/auth.test":
				body = `{"ok":true,"team_id":"T1"}`
			case "/api/users.lookupByEmail":
				body = `{"ok":true,"user":{"id":"UPAT","team_id":"T1","profile":{"email":"pat@example.com"},"is_email_confirmed":true,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false}}`
			case "/api/conversations.open":
				body = `{"ok":true,"channel":{"id":"DPAT"}}`
			case "/api/chat.postMessage":
				posts++
				body = fmt.Sprintf(`{"ok":true,"channel":"DPAT","ts":"123.%06d"}`, posts)
			case "/api/chat.update":
				updates++
				if updates == 1 {
					response.StatusCode = http.StatusTooManyRequests
					response.Header.Set("Retry-After", "15")
				} else {
					var message struct{ TS string }
					if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
						return nil, err
					}
					body = fmt.Sprintf(`{"ok":true,"channel":"DPAT","ts":%q}`, message.TS)
				}
			default:
				return nil, fmt.Errorf("unexpected Slack method %s", req.URL.Path)
			}
			response.Body = io.NopCloser(strings.NewReader(body))
			return response, nil
		})}
		loop := app.slackLoops(instance.Config{
			BoardURL: "https://board.example.com",
			Slack:    &instance.Slack{EmailDomains: []string{"example.com"}},
			Auth:     &instance.Auth{ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true},
		}, eng, "test-token", "")[0]
		if err := loop.Round(ctx); err != nil || posts != 2 {
			t.Fatalf("initial proposal and ask posts: posts=%d, err=%v", posts, err)
		}
		must(eng.ResolveFlag(ctx, "pat", "", "F1", "private answer"))
		must(eng.RaiseFlag(ctx, "bot", "", subject, flow.AskAnswer, "Second question", ""))
		if err := loop.Round(ctx); err == nil || posts != 3 || updates != 1 {
			t.Fatalf("proposal update limit must block the ask edit, not the ask post: posts=%d, updates=%d, err=%v", posts, updates, err)
		}
		time.Sleep(14 * time.Second)
		if err := loop.Round(ctx); err == nil || posts != 3 || updates != 1 {
			t.Fatalf("update reached Slack before Retry-After: posts=%d, updates=%d, err=%v", posts, updates, err)
		}
		time.Sleep(time.Second)
		if err := loop.Round(ctx); err != nil || posts != 3 || updates != 3 {
			t.Fatalf("proposal and ask did not both edit after Retry-After: posts=%d, updates=%d, err=%v", posts, updates, err)
		}
	})
}
