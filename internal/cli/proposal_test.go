package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	t.Parallel()
	now := time.Now()
	var clockOffset atomic.Int64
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
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), mem, func() time.Time { return now.Add(time.Duration(clockOffset.Load())) })
	if err != nil {
		t.Fatal(err)
	}
	seed := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	seed(eng.SyncBacklog(ctx, "planner", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export\u202e", Owner: "pat", PredictedTier: intp(2)},
		{Ref: "ACME-2\u202e", Title: "Import", Owner: "pat"},
	}))
	seed(eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	seed(eng.StartPlan(ctx, "planner", "", "", "I1"))
	seed(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{
		{Title: "Export\nrecords", Repo: "acme/app\x1b", Criteria: []string{"Save\tJSON", "Handle\r errors"}, Notes: "Use\u202e JSON", Approvers: []string{"team\u202e", "pat"}},
		{Title: "Document", Repo: "acme/docs", Criteria: []string{"Show example"}, Notes: "Public", Approvers: []string{"pat"}, After: []int{1}, AfterItems: []string{"ACME-2\u202e"}},
	}, "pat"))
	var revision int64
	eng.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
	service.Ready(eng, mem)
	var confirmOut runOutputBuffer
	var requests []string
	var requestMu sync.Mutex
	var preview string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/proposals/") || r.URL.Path == "/v1/board" {
			requestMu.Lock()
			requests = append(requests, r.Method+" "+r.URL.Path)
			if r.Method == "POST" && r.URL.Path == "/v1/proposals/P1/confirm" {
				preview = confirmOut.String()
			}
			requestMu.Unlock()
		}
		service.ServeHTTP(w, r)
	}))
	defer server.Close()
	deps := cli.Deps{ConfigDir: t.TempDir(), Getenv: func(string) string { return "" }, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }, Terminal: func() bool { return false }}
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
	takeRequests := func() []string {
		requestMu.Lock()
		defer requestMu.Unlock()
		got := requests
		requests = nil
		return got
	}
	takeRequests()
	interactive := patDeps
	interactive.Terminal = func() bool { return true }
	interactive.Stdin = strings.NewReader("n\n")
	var planOut, planErr bytes.Buffer
	if status := cli.RunWithDeps(ctx, []string{"--server", server.URL, "proposal", "confirm", "P2"}, &planOut, &planErr, interactive); status == 0 || planOut.Len() != 0 {
		t.Fatalf("declining the prompt = %d, stdout %q, stderr %q", status, &planOut, &planErr)
	}
	if got := takeRequests(); !reflect.DeepEqual(got, []string{"GET /v1/proposals/P2", "GET /v1/board"}) {
		t.Fatalf("unexpected requests: %v", got)
	}
	for _, want := range []string{
		"tier: 0\n", "item: Export� (I1)", fmt.Sprintf("revision: %d", revision),
		"slice 1: Export�records\n  repo: acme/app�\n  criteria:\n  - Save�JSON\n  - Handle� errors\n  notes: Use� JSON\n  approvers: team�, pat\n  after: []\n  after items:",
		"slice 2: Document\n  repo: acme/docs\n  criteria:\n  - Show example\n  notes: Public\n  approvers: pat\n  after: [1]\n  after items: ACME-2�\nConfirm proposal P2? [y/N] ",
	} {
		if !strings.Contains(planErr.String(), want) {
			t.Fatalf("plan preview missing %q in %q", want, &planErr)
		}
	}
	if strings.ContainsAny(strings.ReplaceAll(planErr.String(), "P2\tplan_approve\tpending", ""), "\x1b\t\r\u202e") {
		t.Fatalf("unsanitized plan preview: %q", &planErr)
	}
	t.Logf("plan preview:\n%s", &planErr)
	run(patDeps, "action_closed", "decline", "P2", "--reason", "Needs work")
	run(deps, "P3", "approve-plan", "I1")
	run(deps, "action_closed", "withdraw", "P3", "--reason", "Reconsider")
	run(deps, "P4", "approve-plan", "I1")
	takeRequests()
	var stderr bytes.Buffer
	if status := cli.RunWithDeps(ctx, []string{"--server", server.URL, "proposal", "confirm", "P1", "--yes"}, &confirmOut, &stderr, patDeps); status != 0 || stderr.Len() != 0 {
		t.Fatalf("confirm failed: %s", &stderr)
	}
	if got := takeRequests(); !reflect.DeepEqual(got, []string{"GET /v1/proposals/P1", "GET /v1/board", "POST /v1/proposals/P1/confirm"}) {
		t.Fatalf("unexpected request order: %v", got)
	}
	for _, want := range []string{"proposer: bot� (", "bot��-id)", "answer: Use JSON", "note: draft�", "question: Which format?"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("before POST, missing %q in %q", want, preview)
		}
	}
	if strings.ContainsAny(preview, "\x1b\r\u202e") || !strings.Contains(confirmOut.String(), "action_confirmed") {
		t.Fatalf("unexpected confirmation output: %q", confirmOut.String())
	}
	command := []string{"--server", server.URL, "--request-id", "confirm-plan", "proposal", "confirm", "P4", "--yes"}
	for _, replay := range []bool{false, true} {
		planOut.Reset()
		planErr.Reset()
		if status := cli.RunWithDeps(ctx, command, &planOut, &planErr, patDeps); status != 0 || planErr.Len() != 0 {
			t.Fatalf("plan confirm (replay=%t) = %d: %q", replay, status, &planErr)
		}
		wantRequests := []string{"GET /v1/proposals/P4", "GET /v1/board", "POST /v1/proposals/P4/confirm"}
		wantOutput := []string{"tier: 2\n", "slice 2: Document", "action_confirmed"}
		if replay {
			wantRequests = []string{"GET /v1/proposals/P4", "POST /v1/proposals/P4/confirm"}
			wantOutput = []string{"pinned plan no longer available", "already recorded; nothing changed"}
		}
		if got := takeRequests(); !reflect.DeepEqual(got, wantRequests) {
			t.Fatalf("plan confirm (replay=%t): got %v, want %v", replay, got, wantRequests)
		}
		for _, want := range wantOutput {
			if !strings.Contains(planOut.String(), want) {
				t.Fatalf("plan confirm (replay=%t): missing %q in %q", replay, want, &planOut)
			}
		}
	}
	seed(eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskAnswer, "Which input?", "pat"))
	var flagID string
	eng.View(func(state *flow.State) {
		for _, flag := range state.Flags {
			if flag.Question == "Which input?" {
				flagID = flag.ID
			}
		}
	})
	run(deps, "P5", "answer", flagID, "Use JSON")
	clockOffset.Store(int64(eng.Config().AskTimeout + time.Second))
	run(patDeps, "P5\tanswer\tstale (timed out)", "list")
	run(patDeps, "P5\tanswer\tstale (timed out)", "show", "P5")
}

type proposalInputFunc func([]byte) (int, error)

func (read proposalInputFunc) Read(data []byte) (int, error) { return read(data) }

func TestProposalConfirmPrompt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, input string
		terminal    bool
		yes, post   bool
	}{
		{name: "y", terminal: true, input: "y\n", post: true},
		{name: "yes", terminal: true, input: " YES \n", post: true},
		{name: "n", terminal: true, input: "n\n"},
		{name: "empty", terminal: true, input: "\n"},
		{name: "EOF", terminal: true},
		{name: "partial line at EOF", terminal: true, input: "y"},
		{name: "no terminal"},
		{name: "--yes", yes: true, post: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			proposal := flow.Proposal{ID: "P1", Kind: flow.ProposalAnswer, FlagID: "F1", Status: "pending", Proposer: flow.ProposalActor{Actor: "bot"}, Args: json.RawMessage(`{"answer":"JSON"}`)}
			board := api.Board{Flags: []flow.Flag{{ID: "F1", Question: "Format?\u202e"}}}
			baseRequests := []string{"GET /v1/proposals/P1", "GET /v1/board"}
			var out, stderr bytes.Buffer
			read := false
			const preview = "P1\tanswer\tpending\nproposer: bot ( )\naddressee: ; item: ; flag: F1\nanswer: JSON\nquestion: Format?�\n"
			const prompt = "Confirm proposal P1? [y/N] "
			deps, requests := proposalTestDeps(t, proposal, board)
			deps.Terminal = func() bool { return test.terminal }
			input := strings.NewReader(test.input)
			deps.Stdin = proposalInputFunc(func(data []byte) (int, error) {
				if !test.terminal || test.yes || !reflect.DeepEqual(*requests, baseRequests) || out.Len() != 0 || stderr.String() != preview+prompt {
					t.Fatalf("at input read: requests %v, stdout %q, stderr %q", *requests, &out, &stderr)
				}
				read = true
				return input.Read(data)
			})
			args := []string{"proposal", "confirm", "P1"}
			if test.yes {
				args = append(args, "--yes")
			}
			status := cli.RunWithDeps(t.Context(), args, &out, &stderr, deps)
			if (status == 0) != test.post || read != test.terminal {
				t.Fatalf("exit %d, read %t, stderr %q", status, read, &stderr)
			}
			wantRequests := baseRequests
			if test.post {
				wantRequests = append(wantRequests, "POST /v1/proposals/P1/confirm")
			}
			if !reflect.DeepEqual(*requests, wantRequests) {
				t.Fatalf("requests: got %v, want %v", *requests, wantRequests)
			}
			switch {
			case test.yes:
				if out.String() != preview || stderr.Len() != 0 {
					t.Fatalf("stdout %q, stderr %q", &out, &stderr)
				}
			case !test.terminal:
				if out.Len() != 0 || !strings.Contains(stderr.String(), "--yes") || strings.Contains(stderr.String(), prompt) {
					t.Fatalf("stdout %q, stderr %q", &out, &stderr)
				}
			case test.post:
				if stderr.String() != preview+prompt {
					t.Fatalf("stderr %q", &stderr)
				}
				t.Logf("interactive preview:\n%s", &stderr)
			}
		})
	}
}

func TestProposalConfirmRefusesUnavailablePins(t *testing.T) {
	t.Parallel()
	plan := flow.Proposal{ID: "P1", Kind: flow.ProposalPlanApprove, ItemID: "I1", Status: "pending", PlanSeq: 3}
	answer := flow.Proposal{ID: "P1", Kind: flow.ProposalAnswer, FlagID: "F1", Status: "pending"}
	redacted := answer
	redacted.Redacted = true
	for _, test := range []struct {
		name, message string
		proposal      flow.Proposal
		board         api.Board
	}{
		{name: "redacted", proposal: redacted, message: "redacted"},
		{name: "missing item", proposal: plan, message: "item I1 is not on the board"},
		{name: "no plan", proposal: plan, board: api.Board{Items: []flow.Item{{ID: "I1", ProposalRevision: 3}}}, message: "does not show pinned plan revision 3"},
		{name: "mismatched revision", proposal: plan, board: api.Board{Items: []flow.Item{{ID: "I1", ProposalRevision: 4, Proposal: []flow.SliceSpec{{Title: "Different"}}}}}, message: "board revision 4"},
		{name: "missing ask", proposal: answer, board: api.Board{Flags: []flow.Flag{{ID: "F2"}}}, message: "pinned ask F1 is not open"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			deps, requests := proposalTestDeps(t, test.proposal, test.board)
			deps.Terminal = func() bool { return true }
			deps.Stdin = proposalInputFunc(func([]byte) (int, error) {
				t.Fatal("read input for unavailable pin")
				return 0, nil
			})
			var out, stderr bytes.Buffer
			args := []string{"--request-id", "example-confirm", "proposal", "confirm", "P1", "--yes"}
			if status := cli.RunWithDeps(t.Context(), args, &out, &stderr, deps); status == 0 || !strings.Contains(stderr.String(), test.message) || strings.Contains(stderr.String(), "[y/N]") || out.Len() != 0 {
				t.Fatalf("exit %d, stdout %q, stderr %q", status, &out, &stderr)
			}
			want := []string{"GET /v1/proposals/P1"}
			if !test.proposal.Redacted {
				want = append(want, "GET /v1/board")
			}
			if !reflect.DeepEqual(*requests, want) {
				t.Fatalf("requests: got %v, want %v", *requests, want)
			}
			if test.proposal.Redacted {
				stderr.Reset()
				if status := cli.RunWithDeps(t.Context(), []string{"proposal", "show", "P1"}, &out, &stderr, deps); status != 0 || !strings.Contains(out.String(), "arguments redacted") || stderr.Len() != 0 {
					t.Fatalf("show: exit %d, stdout %q, stderr %q", status, &out, &stderr)
				}
				if !reflect.DeepEqual(*requests, append(want, "GET /v1/proposals/P1")) {
					t.Fatalf("unexpected requests after redacted show: %v", *requests)
				}
			}
		})
	}
}

func proposalTestDeps(t *testing.T, proposal flow.Proposal, board api.Board) (cli.Deps, *[]string) {
	var requests []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.Path
		requests = append(requests, request)
		var response any
		switch request {
		case "GET /v1/proposals/P1":
			response = proposal
		case "GET /v1/board":
			response = board
		case "POST /v1/proposals/P1/confirm":
			response = flow.Result{}
		default:
			t.Fatalf("unexpected request %s", request)
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Fatal(err)
		}
	})
	return cli.Deps{ConfigDir: t.TempDir(), Getenv: func(string) string { return "" }, HTTP: &http.Client{Transport: handlerTransport{h: handler}}}, &requests
}
