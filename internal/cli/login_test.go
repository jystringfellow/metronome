package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestRunChildDoesNotInheritBearer(t *testing.T) {
	e := newBriefEnv(t)
	t.Setenv("METRONOME_TOKEN", "example-token")
	t.Setenv("METRONOME_RUN_TOKEN", "inherited-token")
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
	t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
	var out bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"--server", "https://metronome.example.com", "--as", "pat",
		"run", "--runner", "example", "--", "sh", "-ec",
		`test -z "${METRONOME_TOKEN-}"; test "$METRONOME_CREDENTIALS" = none; test "${METRONOME_SLACK_BOT_TOKEN-unset}:${METRONOME_SLACK_APP_TOKEN-unset}" = unset:unset
case "$METRONOME_RUN_TOKEN" in mrt_R1_*) ;; *) exit 2 ;; esac
printf '%s\n' "$METRONOME_RUN_TOKEN"
printf '%s\n' example > "$METRONOME_BRANCH_FILE"`},
		&out, &out, e.deps())
	if code != 0 || !strings.Contains(out.String(), "[REDACTED]") || strings.Contains(out.String(), "mrt_") || strings.Contains(out.String(), "example-token") {
		t.Fatalf("run child credentials: exit %d: %s", code, out.String())
	}
}

func TestRunnerTokenLifecycle(t *testing.T) {
	for _, tc := range []struct {
		mode, reason, branch string
		runs, reports, exit  int
	}{
		{"run", flow.CloseSubmitted, "example/local", 1, 1, 0},
		{"cache-ask", flow.CloseFlagged, "", 1, 1, 0},
		{"drop", flow.CloseReleased, "", 1, 1, 0},
		{"plan", flow.CloseProposed, "", 1, 1, 0},
		{"plan-remote", flow.CloseProposed, "", 1, 2, 0},
		{"plan-auth-off", flow.CloseProposed, "", 1, 1, 0},
		{"plan-remote-auth-off", flow.CloseProposed, "", 1, 2, 0},
		{"dispatch", flow.CloseSubmitted, "example/local", 2, 2, 0},
		{"remote", flow.CloseSubmitted, "example/remote", 1, 2, 0},
		{"remote-failure", flow.CloseReleased, "", 1, 2, 1},
		{"remote-malformed", flow.CloseReleased, "", 1, 1, 1},
		{"branch-token", flow.CloseReleased, "", 1, 1, 1},
		{"remote-branch-token", flow.CloseReleased, "", 1, 2, 1},
		{"dispatch-branch-token", flow.CloseReleased, "", 2, 2, 1},
		{"auth-off", flow.CloseSubmitted, "example/local", 1, 1, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode := tc.mode
			planning := strings.HasPrefix(mode, "plan")
			authOff := strings.HasSuffix(mode, "auth-off")
			refusedBranch := strings.HasSuffix(mode, "branch-token")
			dispatch := strings.HasPrefix(mode, "dispatch")
			t.Setenv("METRONOME_ACTOR", "")
			t.Setenv("METRONOME_CREDENTIALS", "")
			t.Setenv("METRONOME_RUN_TOKEN", "inherited-token")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			log, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "metronome.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), log, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
			if !planning {
				must(eng.StartPlan(ctx, "pat", "", "", "I1"))
				var specs []flow.SliceSpec
				for n := range tc.runs {
					specs = append(specs, flow.SliceSpec{Title: fmt.Sprintf("Example %d", n+1), Repo: "acme/app", Approvers: []string{"rev"}})
				}
				must(eng.ProposePlan(ctx, "planner", "", "I1", specs, ""))
				must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
			}

			issuer := oidctest.New(t)
			userToken := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
			})
			issuer.Token = func(url.Values) map[string]any {
				return map[string]any{"access_token": userToken, "expires_in": 3600}
			}
			auth := api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
				Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
			}}, Config: api.AuthConfig{Issuer: issuer.URL, ClientID: "example-cli", CLIToken: "access_token"}}
			if authOff {
				auth = api.AuthOptions{}
			}
			svc := api.NewService(auth)
			svc.Ready(eng, log)
			type report struct{ path, token string }
			reports := make(chan report, 16)
			proposals := make(chan report, 4)
			var claims, concurrentReports, submits atomic.Int32
			bothRunning := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/claims" {
					claims.Add(1)
				}
				token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
				if strings.HasSuffix(r.URL.Path, "/submit") {
					submits.Add(1)
				}
				if strings.HasSuffix(r.URL.Path, "/propose") {
					proposals <- report{r.URL.Path, token}
				}
				if strings.HasPrefix(token, "mrt_") && strings.HasSuffix(r.URL.Path, "/heartbeat") {
					rec := httptest.NewRecorder()
					svc.ServeHTTP(rec, r)
					if rec.Code == http.StatusOK {
						reports <- report{r.URL.Path, token}
						if dispatch {
							if concurrentReports.Add(1) == 2 {
								close(bothRunning)
							}
							select {
							case <-bothRunning:
							case <-ctx.Done():
								http.Error(w, "second runner did not report", http.StatusServiceUnavailable)
								return
							}
						}
					}
					for key, values := range rec.Header() {
						w.Header()[key] = values
					}
					w.WriteHeader(rec.Code)
					_, _ = rec.Body.WriteTo(w)
					return
				}
				svc.ServeHTTP(w, r)
			}))
			defer server.Close()
			command := "run"
			var flags []string
			child := []string{"run-token", "local"}
			deps := cli.Deps{ConfigDir: t.TempDir()}
			var prefix []string
			t.Setenv("METRONOME_TOKEN", userToken)
			switch mode {
			case "cache-ask":
				t.Setenv("METRONOME_TOKEN", "")
				var output bytes.Buffer
				login := deps
				login.Wait = func(context.Context, time.Duration) error { return nil }
				login.OpenBrowser = func(string) error { return nil }
				if code := cli.RunWithDeps(ctx, []string{"login", "--server", server.URL}, &output, &output, login); code != 0 {
					t.Fatalf("device sign-in failed: %s", output.String())
				}
				child[1] = "ask"
			case "drop":
				child[1] = "drop"
			case "plan", "plan-remote", "plan-auth-off", "plan-remote-auth-off":
				flags = []string{"--stage", "plan", "--item", "I1"}
				child[1] = "plan"
				if strings.Contains(mode, "remote") {
					flags = append(flags, "--remote", "--poll", "5ms")
					child[1] = "plan-remote"
				}
				if authOff {
					t.Setenv("METRONOME_TOKEN", "")
					prefix = []string{"--as", "pat"}
				}
			case "dispatch", "dispatch-branch-token":
				command = "dispatch"
				flags = []string{"--concurrency", "2"}
				child[1] = mode
				if refusedBranch {
					flags = append(flags, "--max-failures", "2")
					deps.Wait = func(ctx context.Context, _ time.Duration) error {
						<-ctx.Done()
						return ctx.Err()
					}
				} else {
					deps.Wait = func(context.Context, time.Duration) error { return context.Canceled }
				}
			case "remote", "remote-failure", "remote-malformed", "remote-branch-token":
				flags = []string{"--remote", "--poll", "5ms"}
				child[1] = mode
			case "branch-token":
				flags = []string{"--slice", "I1.1"}
				child[1] = mode
			case "auth-off":
				t.Setenv("METRONOME_TOKEN", "")
				prefix = []string{"--as", "pat"}
				child[1] = mode
			}
			args := append(append(prefix, "--server", server.URL, command, "--runner", "example"), flags...)
			args = append(append(args, "--"), helper(t, child...)...)
			var stdout, stderr bytes.Buffer
			code := cli.RunWithDeps(ctx, args, &stdout, &stderr, deps)
			output := stdout.String() + stderr.String()
			if len(reports) != tc.reports {
				t.Fatalf("got %d scoped reports, want %d", len(reports), tc.reports)
			}
			close(reports)
			tokens := map[string]string{}
			for report := range reports {
				run := strings.TrimSuffix(strings.TrimPrefix(report.path, "/v1/runs/"), "/heartbeat")
				if previous := tokens[run]; previous != "" && previous != report.token {
					t.Fatal("remote status did not receive the submit command's token")
				}
				tokens[run] = report.token
			}
			for _, token := range tokens {
				if strings.Contains(stdout.String(), token) || strings.Contains(stderr.String(), token) {
					t.Fatal("wrapper stdout or stderr contains a run token")
				}
			}
			if len(tokens) != tc.runs || !strings.Contains(output, "[REDACTED]") || strings.Contains(output, userToken) {
				t.Fatal("wrong number of run credentials or missing output redaction")
			}
			if code != tc.exit {
				t.Fatalf("exit %d, want %d: %s", code, tc.exit, output)
			}
			if refusedBranch {
				if submits.Load() != 0 || strings.Count(stderr.String(), "$METRONOME_BRANCH_FILE contains a credential") != tc.runs ||
					strings.Count(stderr.String(), "(branch file contained a credential)") != tc.runs {
					t.Fatal("wrapper did not refuse the branch before submit and explain the drop")
				}
				if dispatch {
					if strings.Count(stderr.String(), "failed (released, command exited 1)") != tc.runs {
						t.Fatal("dispatch did not report the failed runs")
					}
					const stop = "metronome dispatch: stopped dispatching for runner example (execute) after 2 consecutive failed runs"
					if count := strings.Count(stderr.String(), stop); count != 1 {
						t.Fatalf("got %d failure-limit stop messages, want 1: %s", count, output)
					}
					if count := claims.Load(); count != 2 {
						t.Fatalf("got %d POST /v1/claims requests, want 2: %s", count, output)
					}
				}
			}
			parent := api.Client{BaseURL: server.URL, Actor: "pat"}
			if !authOff {
				parent.Token = func(context.Context) (string, error) { return userToken, nil }
			}
			var board api.Board
			if err := parent.Get(ctx, "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			if len(board.Runs) != 0 || len(board.PlanRuns) != 0 {
				t.Fatal("closed runs must not appear in active board lists")
			}
			var lastRuns []string
			if planning {
				if len(board.Items) != 1 || board.Items[0].Status != flow.ItemPlanning || len(board.Items[0].Proposal) != 1 || len(board.Slices) != 0 ||
					len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskApprove || board.Flags[0].Owner != "pat" {
					t.Fatal("proposal must await separate approval")
				}
				lastRuns = append(lastRuns, board.Items[0].LastPlanRunID)
			} else {
				for _, slice := range board.Slices {
					lastRuns = append(lastRuns, slice.LastRunID)
				}
			}
			if mode == "cache-ask" && (len(board.Flags) != 1 || board.Flags[0].Owner != "pat" || board.Flags[0].Question != "CSV or JSON?") {
				t.Fatal("child's ask is missing from the owner's inbox")
			}
			if len(lastRuns) != tc.runs {
				t.Fatalf("got %d run references, want %d", len(lastRuns), tc.runs)
			}
			for _, id := range lastRuns {
				token := tokens[id]
				if token == "" {
					t.Fatal("missing run token")
				}
				var run flow.Run
				if err := parent.Get(ctx, "/v1/runs/"+id, &run); err != nil {
					t.Fatal(err)
				}
				if !run.Closed || run.ClosedReason != tc.reason {
					t.Fatalf("run %s: closed=%t, reason=%q, want %q", id, run.Closed, run.ClosedReason, tc.reason)
				}
				if mode == "remote-failure" && !strings.Contains(run.LastNote, "example failure") {
					t.Fatal("remote failure reason was not recorded")
				}
				client := api.Client{BaseURL: server.URL, Token: func(context.Context) (string, error) { return token, nil }}
				err := client.Post(ctx, "/v1/runs/"+id+"/heartbeat", "", api.ReportRequest{Note: "late"}, nil)
				var status *api.StatusError
				if !errors.As(err, &status) || status.Code != 401 {
					t.Fatal("child's token should be refused after close", err)
				}
			}
			events, err := log.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			scoped, tokenless := 0, 0
			closes := map[string]int{}
			for _, ev := range events {
				for _, token := range tokens {
					if bytes.Contains(ev.Data, []byte(token)) {
						t.Fatalf("event %d (%s) contains a run token", ev.Seq, ev.Type)
					}
				}
				if ev.Type == flow.EvHeartbeat && ev.Auth != nil && ev.Auth.RunToken != "" {
					scoped++
					if ev.Actor != "pat" || !authOff && ev.Auth.Subject != "pat-id" {
						t.Error("child report lost signed-in identity")
					}
				}
				if ev.Type == flow.EvHeartbeat && ev.Auth == nil && ev.Actor == "pat" {
					tokenless++
				}
				if ev.Type == flow.EvRunClosed {
					var closed struct {
						RunID  string `json:"run_id"`
						Branch string
					}
					if err := json.Unmarshal(ev.Data, &closed); err != nil {
						t.Fatal(err)
					}
					if closed.Branch != tc.branch {
						t.Errorf("closed on branch %q, want %q", closed.Branch, tc.branch)
					}
					closes[closed.RunID]++
				}
			}
			if scoped != tc.reports || mode == "auth-off" && tokenless == 0 {
				t.Errorf("recorded %d scoped and %d tokenless reports", scoped, tokenless)
			}
			if planning {
				if len(proposals) != 1 {
					t.Fatal("wrapper should send one plan proposal")
				}
				proposal := <-proposals
				if proposal.path != "/v1/runs/R1/propose" || proposal.token != tokens["R1"] {
					t.Fatal("proposal did not send the fresh token for its run")
				}
				var identity flow.EventAuth
				if !authOff {
					identity = flow.EventAuth{Issuer: issuer.URL, Subject: "pat-id"}
				}
				requirePlanProposalAudit(t, events, "R1", "example", "pat", identity, true)
				if err := parent.Post(ctx, "/v1/items/I1/plan/approve", "approve", api.ApproveRequest{}, nil); err != nil {
					t.Fatal("claimant could not approve separately", err)
				}
				if err := parent.Get(ctx, "/v1/board", &board); err != nil || len(board.Slices) != 1 || len(board.Flags) != 0 {
					t.Fatal("approval did not create the slice and close the ask", err)
				}
			}
			for _, id := range lastRuns {
				if closes[id] != 1 {
					t.Errorf("run %s closed %d times, want exactly once", id, closes[id])
				}
			}
		})
	}
}

func runWithClaimToken(mode string) (int, error) {
	token := os.Getenv("METRONOME_RUN_TOKEN")
	run := os.Getenv("METRONOME_RUN_ID")
	if !strings.HasPrefix(token, "mrt_"+run+"_") || os.Getenv("METRONOME_TOKEN") != "" || os.Getenv("METRONOME_CREDENTIALS") != "none" {
		return 0, fmt.Errorf("wrong runner credentials")
	}
	brief, err := os.ReadFile(os.Getenv("METRONOME_BRIEF"))
	if err != nil {
		return 0, err
	}
	if bytes.Contains(brief, []byte(token)) {
		return 0, fmt.Errorf("brief contains a run token")
	}
	if err := os.Setenv("METRONOME_TOKEN", "invalid-bearer"); err != nil {
		return 0, err
	}
	code := cli.Run(context.Background(), []string{"report", run, "--note", mode}, os.Stderr, os.Stderr)
	if err := os.Unsetenv("METRONOME_TOKEN"); err != nil {
		return 0, err
	}
	if code != 0 {
		return code, nil
	}
	fmt.Fprintln(os.Stderr, token)
	switch mode {
	case "branch-token", "dispatch-branch-token":
		return 0, os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte(token+"\n"), 0600)
	case "remote", "remote-failure", "remote-branch-token", "plan-remote":
		_, err := fmt.Fprintf(os.Stdout, `{"task":"T1","status":[%q,"run-token",%q]}`+"\n", os.Args[0], mode+"-status")
		return 0, err
	case "remote-malformed":
		_, err := fmt.Fprintln(os.Stdout, "not a task")
		return 0, err
	case "plan", "plan-remote-status":
		if err := os.WriteFile(os.Getenv("METRONOME_PLAN_FILE"), []byte(`[{"title":"Build","repo":"acme/app"}]`), 0600); err != nil {
			return 0, err
		}
		if mode == "plan-remote-status" {
			_, err := fmt.Fprintln(os.Stdout, "succeeded")
			return 0, err
		}
		return 0, nil
	case "remote-status", "remote-failure-status", "remote-branch-token-status":
		if os.Getenv("METRONOME_TASK") != "T1" {
			return 0, fmt.Errorf("missing task reference")
		}
		if mode == "remote-failure-status" {
			_, err := fmt.Fprintln(os.Stdout, "failed example failure")
			return 0, err
		}
		branch := "example/remote"
		if mode == "remote-branch-token-status" {
			branch = token
		}
		if err := os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte(branch+"\n"), 0600); err != nil {
			return 0, err
		}
		_, err := fmt.Fprintln(os.Stdout, "succeeded")
		return 0, err
	case "auth-off":
		if err := os.Unsetenv("METRONOME_RUN_TOKEN"); err != nil {
			return 0, err
		}
		if code := cli.Run(context.Background(), []string{"report", run, "--note", "tokenless"}, os.Stdout, os.Stderr); code != 0 {
			return code, nil
		}
		return 0, os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte("example/local\n"), 0600)
	}
	var terminal []string
	switch mode {
	case "local", "dispatch":
		var output bytes.Buffer
		if code := cli.Run(context.Background(), []string{"board"}, &output, &output); code != 1 || !strings.Contains(output.String(), "sign-in required") {
			return 0, fmt.Errorf("non-run command should ignore the run credential")
		}
		if mode == "dispatch" {
			peer := "R1"
			if run == "R1" {
				peer = "R2"
			}
			output.Reset()
			if code := cli.Run(context.Background(), []string{"report", peer}, &output, &output); code != 1 || !strings.Contains(output.String(), "cannot act on another run") {
				return 0, fmt.Errorf("dispatcher child must not report on its peer's run")
			}
		}
		replies := os.Getenv("METRONOME_REPLIES_FILE")
		if err := os.WriteFile(replies, []byte("[]\n"), 0600); err != nil {
			return 0, err
		}
		terminal = []string{"submit", run, "--branch", "example/local", "--replies", replies}
	case "ask":
		terminal = []string{"ask", "--run", run, "--type", "answer", "--question", "CSV or JSON?"}
	case "drop":
		terminal = []string{"drop", run}
	default:
		return 0, fmt.Errorf("unknown runner mode %q", mode)
	}
	if code := cli.Run(context.Background(), terminal, os.Stdout, os.Stderr); code != 0 {
		return code, nil
	}
	var output bytes.Buffer
	if code := cli.Run(context.Background(), []string{"report", run}, &output, &output); code != 1 || !strings.Contains(output.String(), "is closed") {
		return 0, fmt.Errorf("new reports must fail after the child closes the run")
	}
	return 0, nil
}

func TestRunTokenSubmitRetryWithReplies(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("METRONOME_RUN_TOKEN", "mrt_test")
	t.Setenv("METRONOME_URL", "http://127.0.0.1:7340")
	e := newEnv(t)
	replies := e.file("replies.json", []flow.ReviewReply{{Comment: "T1", Addressed: true}})
	posts := 0
	deps := cli.Deps{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/runs/R1/submit":
			posts++
			var body api.SubmitRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if r.Header.Get("Authorization") != "Bearer mrt_test" ||
				len(body.Replies) != 1 || body.Replies[0].Comment != "T1" {
				t.Error("submit did not preserve the credential and replies")
			}
			if r.Header.Get(api.HeaderRequestID) != "submit-one" {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintln(w, `{"code":"unauthenticated","message":"run R1 is closed"}`)
				break
			}
			fmt.Fprintln(w, `{"duplicate":true,"events":[]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
		return w.Result(), nil
	})}}
	command := []string{"submit", "R1", "--branch", "example/work", "--replies", replies}
	var out bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), append([]string{"--request-id", "submit-one"}, command...), &out, &out, deps); code != 0 ||
		posts != 1 || !strings.Contains(out.String(), "already recorded") {
		t.Fatalf("submit retry = %d, posts = %d: %s", code, posts, out.String())
	}
	out.Reset()
	if code := cli.RunWithDeps(t.Context(), command, &out, &out, deps); code != 1 || posts != 2 {
		t.Fatalf("submit without request ID = %d, posts = %d", code, posts)
	}
}

func TestLoginOpensVerificationPage(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	for _, test := range []struct {
		name       string
		noBrowser  bool
		openError  error
		invalidURI bool
	}{
		{name: "default"},
		{name: "manual", noBrowser: true},
		{name: "launcher error", openError: errors.New("launcher-diagnostic")},
		{name: "invalid URI", invalidURI: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			issuer := oidctest.New(t)
			base := issuer.URL + "/device?tenant=a&x=b%20c"
			if test.invalidURI {
				base = "http://example.com/verify"
			}
			complete := issuer.URL + "/device?tenant=a&x=b%20c&user_code=EXAMPLE"
			issuer.Device = func(url.Values) map[string]any {
				return map[string]any{"device_code": "example-secret-device", "user_code": "EXAMPLE", "verification_uri": base, "verification_uri_complete": complete, "expires_in": 600}
			}
			token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "preferred_username": "pat", "sub": "pat-id"})
			var polls atomic.Int64
			issuer.Token = func(values url.Values) map[string]any {
				if values.Get("grant_type") != "refresh_token" {
					switch polls.Add(1) {
					case 1:
						return map[string]any{"error": "authorization_pending"}
					case 2:
						return map[string]any{"error": "slow_down"}
					}
				}
				return map[string]any{"access_token": token, "refresh_token": "example-refresh", "expires_in": 3600}
			}
			service := api.NewService(api.AuthOptions{
				Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
				Config:        api.AuthConfig{Issuer: issuer.URL, Audience: "metronome", ClientID: "example-cli", CLIToken: "access_token"},
			})
			mem := store.NewMemory()
			engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), mem, nil)
			if err != nil {
				t.Fatal(err)
			}
			service.Ready(engine, mem)
			server := httptest.NewServer(service)
			defer server.Close()

			var stdout, stderr bytes.Buffer
			var targets, prompts []string
			var waits []time.Duration
			deps := cli.Deps{
				ConfigDir: t.TempDir(),
				Getenv:    func(string) string { return "" },
				Wait: func(_ context.Context, delay time.Duration) error {
					waits = append(waits, delay)
					return nil
				},
				OpenBrowser: func(target string) error {
					targets = append(targets, target)
					prompts = append(prompts, stderr.String())
					return test.openError
				},
			}
			run := func(want int, args ...string) {
				t.Helper()
				stdout.Reset()
				stderr.Reset()
				got := cli.RunWithDeps(t.Context(), args, &stdout, &stderr, deps)
				for _, secret := range []string{token, "example-refresh", "example-secret-device", "launcher-diagnostic"} {
					if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
						t.Fatal("output leaked credentials or launcher diagnostics")
					}
				}
				if got != want {
					t.Fatalf("%v = %d, want %d: %s", args, got, want, stderr.String())
				}
			}
			args := []string{"login", "--server", server.URL}
			if test.noBrowser {
				args = append(args, "--no-browser")
			}
			if test.invalidURI {
				run(1, args...)
				if len(targets) != 0 || len(waits) != 0 || !strings.Contains(stderr.String(), "invalid device authorization response") {
					t.Fatal("invalid verification URI was not rejected before launch and polling")
				}
				return
			}
			run(0, args...)
			prompt := "To sign in, open " + base + " and enter code EXAMPLE\nOr open " + complete + "\n"
			fallback := ""
			if !test.noBrowser {
				fallback = "Using device sign-in: server does not advertise browser code sign-in.\n"
			}
			wantStderr := fallback + prompt
			if test.openError != nil {
				wantStderr += "Could not open a browser; open the link above to continue.\n"
			}
			if stderr.String() != wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), wantStderr)
			}
			wantResult := "signed in to " + server.URL + " as pat\n"
			if stdout.String() != wantResult {
				t.Fatalf("stdout = %q, want %q", stdout.String(), wantResult)
			}
			if want := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}; !slices.Equal(waits, want) {
				t.Fatalf("poll delays = %v, want %v", waits, want)
			}
			if test.noBrowser {
				if len(targets) != 0 {
					t.Fatal("--no-browser invoked the launcher")
				}
				return
			}
			if !slices.Equal(targets, []string{base}) || !slices.Equal(prompts, []string{fallback + prompt}) {
				t.Fatal("expected one launch of the exact base URI after printing both instructions")
			}
			if test.openError != nil {
				return
			}
			waits = nil
			run(0, args...)
			if stdout.String() != wantResult || stderr.Len() != 0 || len(waits) != 0 || len(targets) != 1 {
				t.Fatal("cached refresh did not sign in without launching or polling")
			}
			run(2, "logout", "--server", server.URL, "--no-browser")
			run(0, "logout", "--server", server.URL)
			if !strings.Contains(stdout.String(), "signed out") || len(targets) != 1 {
				t.Fatal("logout did not sign out without launching")
			}
		})
	}
}

func TestDeviceLoginAndAuthenticatedService(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("METRONOME_TOKEN", "")
	t.Setenv("METRONOME_CREDENTIALS", "")
	i := oidctest.New(t)
	now := time.Now()
	makeToken := func(exp time.Time, aud string) string {
		return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": i.URL, "aud": aud, "exp": exp.Unix(), "preferred_username": "pat", "sub": "pat-id"})
	}
	first, next := makeToken(now.Add(time.Hour), "metronome"), makeToken(now.Add(3*time.Hour), "metronome")
	expired, wrongAudience := makeToken(now.Add(-time.Hour), "metronome"), makeToken(now.Add(time.Hour), "elsewhere")
	polls := 0
	i.Token = func(v url.Values) map[string]any {
		if v.Get("grant_type") == "refresh_token" {
			if v.Get("refresh_token") == "example-refresh" {
				return map[string]any{"access_token": next, "refresh_token": "example-rotated", "expires_in": 3600}
			}
			return map[string]any{"error": "invalid_grant", "error_description": "example-rotated"}
		}
		polls++
		switch polls {
		case 1:
			return map[string]any{"error": "authorization_pending"}
		case 2:
			return map[string]any{"error": "slow_down"}
		}
		return map[string]any{"access_token": first, "refresh_token": "example-refresh", "expires_in": 3600}
	}
	s := api.NewService(api.AuthOptions{
		Authenticator: oidc.Issuers{i.URL: {Keys: &oidc.KeySet{Issuer: i.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
		Config:        api.AuthConfig{Issuer: i.URL, Audience: "metronome", ClientID: "example-cli", CLIToken: "access_token"},
	})
	mem := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Ready(eng, mem)
	server := httptest.NewServer(s)
	defer server.Close()
	dir := t.TempDir()
	var waits []time.Duration
	deps := cli.Deps{ConfigDir: dir, Now: func() time.Time { return now }, Wait: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }, OpenBrowser: func(string) error { return nil }}
	run := func(want int, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		got := cli.RunWithDeps(t.Context(), args, &out, &out, deps)
		text := out.String()
		if got != want {
			t.Fatalf("%v = %d: %s", args, got, text)
		}
		for _, secret := range []string{first, next, "example-refresh", "example-rotated", "example-secret-device"} {
			if strings.Contains(text, secret) {
				t.Fatal("output leaked credentials")
			}
		}
		return text
	}
	check := func(path, token string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != want || token != "" && strings.Contains(rec.Body.String(), token) || want == 401 && rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("%s returned %d (want %d)", path, rec.Code, want)
		}
	}
	check("/healthz", "", 200)
	check("/readyz", "", 200)
	check("/", "", 200)
	check("/v1/board", "", 401)
	check("/v1/board", expired, 401)
	check("/v1/board", wrongAudience, 401)
	if got := run(1, "--server", server.URL, "board"); !strings.Contains(got, "metronome login --server") {
		t.Fatal(got)
	}
	if got := run(0, "login", "--server", server.URL); !strings.Contains(got, "as pat") {
		t.Fatal(got)
	}
	if len(waits) != 3 || waits[0] != 5*time.Second || waits[2] != 10*time.Second {
		t.Fatal(waits)
	}
	path := filepath.Join(dir, "metronome", "credentials")
	files, err := filepath.Glob(filepath.Join(path, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	for name, want := range map[string]os.FileMode{path: 0700, files[0]: 0600} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("credential permissions: %v, %v", info, err)
		}
	}
	run(0, "--server", server.URL, "board")
	run(0, "--server", server.URL, "workstream", "create", "example")
	events, err := mem.Load(t.Context())
	if err != nil || len(events) != 2 || events[1].Type != flow.EvOwnerAdded || events[1].Actor != "pat" || events[1].Auth == nil || events[1].Auth.Subject != "pat-id" || events[1].Auth.Issuer != i.URL {
		t.Fatalf("events: %+v, %v", events, err)
	}
	if got := run(1, "--server", server.URL, "--as", "acme", "board"); !strings.Contains(got, "does not match") {
		t.Fatal(got)
	}
	now = now.Add(time.Hour)
	run(0, "--server", server.URL, "board")
	data, err := os.ReadFile(files[0])
	if err != nil || !bytes.Contains(data, []byte("example-rotated")) {
		t.Fatal("refresh did not persist rotated credentials", err)
	}
	now = now.Add(time.Hour)
	if got := run(1, "--server", server.URL, "board"); !strings.Contains(got, "expired; run: metronome login") {
		t.Fatal(got)
	}
	t.Setenv("METRONOME_TOKEN", next)
	t.Setenv("METRONOME_RUN_TOKEN", "inherited-token")
	run(0, "--server", server.URL, "board")
	run(0, "--server", server.URL, "intake", "--workstream", "example", "--", "sh", "-ec",
		`test "${METRONOME_TOKEN-unset}:${METRONOME_RUN_TOKEN-unset}:${METRONOME_CREDENTIALS-}" = unset:unset:none; printf '%s\n' '{"items":[]}'`)
	run(1, "--server", "http://example.com", "board")
	t.Setenv("METRONOME_TOKEN", "")
	now = now.Add(-2 * time.Hour)
	if got := run(0, "--server", server.URL, "login"); !strings.Contains(got, "starting a new sign-in") {
		t.Fatal(got)
	}
	if err := os.Chmod(files[0], 0644); err != nil {
		t.Fatal(err)
	}
	if got := run(1, "--server", server.URL, "board"); !strings.Contains(got, "unsafe credential file permissions") {
		t.Fatal(got)
	}
	run(0, "logout", "--server", server.URL)
	if got := run(0, "logout", "--server", server.URL); !strings.Contains(got, "not signed in") {
		t.Fatal(got)
	}
	if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
