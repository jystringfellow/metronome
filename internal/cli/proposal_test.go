package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestProposalCLIWithOIDC(t *testing.T) {
	now := time.Now()
	issuer := oidctest.New(t)
	sign := func(actor, subject string) string {
		return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": subject, "preferred_username": actor})
	}
	bot := sign("bot\u202e", "bot\x1b\r-id")
	pat := sign("pat", "pat-id")
	var usePat atomic.Bool
	issuer.Device = func(url.Values) map[string]any {
		return map[string]any{"device_code": "example-device", "user_code": "EXAMPLE", "verification_uri": issuer.URL + "/verify", "expires_in": 600}
	}
	issuer.Token = func(url.Values) map[string]any {
		token := bot
		if usePat.Load() {
			token = pat
		}
		return map[string]any{"access_token": token, "expires_in": 3600}
	}
	service := api.NewService(api.AuthOptions{
		Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
		Config:        api.AuthConfig{Issuer: issuer.URL, Audience: "metronome", ClientID: "example-cli", CLIToken: "access_token"},
	})
	mem := store.NewMemory()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), mem, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	seed := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	seed(eng.SyncBacklog(ctx, "planner", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	seed(eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	seed(eng.StartPlan(ctx, "planner", "", "", "I1"))
	seed(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "pat"))
	service.Ready(eng, mem)
	var confirmOut runOutputBuffer
	var requests []string
	var requestMu sync.Mutex
	var preview string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/proposals/P1") {
			requestMu.Lock()
			requests = append(requests, r.Method+" "+r.URL.Path)
			if r.Method == "POST" {
				preview = confirmOut.String()
			}
			requestMu.Unlock()
		}
		service.ServeHTTP(w, r)
	}))
	defer server.Close()
	deps := cli.Deps{ConfigDir: t.TempDir(), Getenv: func(string) string { return "" }, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }}
	patDeps := deps
	patDeps.ConfigDir = t.TempDir()
	login := func(deps cli.Deps) {
		t.Helper()
		var out bytes.Buffer
		if status := cli.RunWithDeps(ctx, []string{"login", "--server", server.URL, "--no-browser"}, &out, &out, deps); status != 0 {
			t.Fatalf("login failed: %s", &out)
		}
	}
	login(deps)
	usePat.Store(true)
	login(patDeps)
	run := func(deps cli.Deps, want string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		command := append([]string{"--server", server.URL, "proposal"}, args...)
		if status := cli.RunWithDeps(ctx, command, &out, &out, deps); status != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("%v = %d, output %q, want %q", args, status, out.String(), want)
		}
	}
	run(deps, "P1", "answer", "F1", "Use JSON", "--note", "draft\u202e")
	run(deps, "P2", "approve-plan", "I1", "--tier", "0")
	run(deps, "tier: 0", "list")
	run(patDeps, "answer: Use JSON", "show", "P1")
	run(patDeps, "action_closed", "decline", "P2", "--reason", "Needs work")
	run(deps, "P3", "approve-plan", "I1")
	run(deps, "action_closed", "withdraw", "P3", "--reason", "Reconsider")
	var stderr bytes.Buffer
	if status := cli.RunWithDeps(ctx, []string{"--server", server.URL, "proposal", "confirm", "P1"}, &confirmOut, &stderr, patDeps); status != 0 {
		t.Fatalf("confirm failed: %s", &stderr)
	}
	requestMu.Lock()
	defer requestMu.Unlock()
	if !reflect.DeepEqual(requests, []string{"GET /v1/proposals/P1", "GET /v1/proposals/P1", "POST /v1/proposals/P1/confirm"}) {
		t.Fatalf("unexpected request order: %v", requests)
	}
	for _, want := range []string{"proposer: bot� (", "bot��-id)", "answer: Use JSON", "note: draft�"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("before POST, missing %q in %q", want, preview)
		}
	}
	if strings.ContainsAny(preview, "\x1b\r\u202e") || !strings.Contains(confirmOut.String(), "action_confirmed") {
		t.Fatalf("unexpected confirmation output: %q", confirmOut.String())
	}
}
