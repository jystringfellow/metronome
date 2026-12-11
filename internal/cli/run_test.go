package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestMain(m *testing.M) {
	if os.Getenv("METRONOME_TEST_HELPER") == "1" {
		code, err := runHelper(os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(99)
		}
		os.Exit(code)
	}
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

type helperEnvironment struct {
	Vars  map[string]string
	Brief string
}

func runHelper(args []string) (int, error) {
	for len(args) > 0 {
		switch args[0] {
		case "race-options":
			fmt.Fprintln(os.Stdout, os.Getenv("GORACE"))
			return 0, nil
		case "server-stop-helper":
			return serverStopHelper(args[1:])
		case "metronome":
			return cli.Run(context.Background(), args[1:], os.Stdout, os.Stderr), nil
		case "notion-metronome":
			return cli.RunWithDeps(context.Background(), args[1:], os.Stdout, os.Stderr, cli.Deps{NotionBaseURL: os.Getenv("METRONOME_TEST_NOTION_URL")}), nil
		case "paired-metronome":
			return pairedMetronome(args[1:])
		case "fake-gh", "fake-az":
			return fakeConnectorProvider(args[0], args[1:])
		case "run-token":
			return runWithClaimToken(args[1])
		case "report":
			return cli.Run(context.Background(), []string{"report", os.Getenv("METRONOME_RUN_ID"), "--note", "started"}, os.Stdout, os.Stderr), nil
		case "remote-submit":
			if _, err := runHelper([]string{"env", filepath.Join(args[1], "env.json")}); err != nil {
				return 0, err
			}
			return 0, json.NewEncoder(os.Stdout).Encode(map[string]any{"task": "T1", "status": []string{os.Args[0], "remote-status", args[1]}, "extra": 1})
		case "remote-status":
			return fakeRemoteStatus(args[1])
		case "env":
			vars := make(map[string]string)
			for _, entry := range os.Environ() {
				key, value, _ := strings.Cut(entry, "=")
				if strings.HasPrefix(key, "METRONOME_") {
					vars[key] = value
				}
			}
			brief, err := os.ReadFile(vars["METRONOME_BRIEF"])
			if err != nil {
				return 0, err
			}
			data, err := json.Marshal(helperEnvironment{Vars: vars, Brief: string(brief)})
			if err != nil {
				return 0, err
			}
			if err := os.WriteFile(args[1], data, 0o600); err != nil {
				return 0, err
			}
			args = args[2:]
		case "branch":
			if err := os.WriteFile(os.Getenv("METRONOME_BRANCH_FILE"), []byte(args[1]+"\n"), 0o600); err != nil {
				return 0, err
			}
			args = args[2:]
		case "plan":
			if err := os.WriteFile(os.Getenv("METRONOME_PLAN_FILE"), []byte(args[1]), 0o600); err != nil {
				return 0, err
			}
			args = args[2:]
		case "release-report":
			if err := os.WriteFile(os.Getenv("METRONOME_RELEASE_FILE"), []byte(args[1]), 0o600); err != nil {
				return 0, err
			}
			args = args[2:]
		case "ask":
			code := cli.Run(context.Background(), []string{"--server", os.Getenv("METRONOME_URL"), "--as", os.Getenv("METRONOME_ACTOR"), "ask", "--run", os.Getenv("METRONOME_RUN_ID"), "--type", "answer", "--question", args[1]}, os.Stdout, os.Stderr)
			if code != 0 {
				return code, nil
			}
			args = args[2:]
		case "file-output":
			for _, file := range []*os.File{os.Stdout, os.Stderr} {
				info, err := file.Stat()
				if err != nil || !info.Mode().IsRegular() {
					return 0, fmt.Errorf("runner output is not a direct file")
				}
			}
			args = args[1:]
		case "remove":
			if err := os.Remove(os.Getenv("METRONOME_BRANCH_FILE")); err != nil {
				return 0, err
			}
			args = args[1:]
		case "exit":
			return strconv.Atoi(args[1])
		case "stdout":
			fmt.Fprintln(os.Stdout, strings.Join(args[1:], " "))
			return 0, nil
		case "wait":
			if err := os.WriteFile(args[1], nil, 0o600); err != nil {
				return 0, err
			}
			deadline := time.Now().Add(15 * time.Second)
			for !fileExists(args[2]) {
				if time.Now().After(deadline) {
					return 0, fmt.Errorf("timed out waiting for release")
				}
				time.Sleep(5 * time.Millisecond)
			}
			args = args[3:]
		case "trap":
			signals := make(chan os.Signal, 1)
			signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(signals)
			if err := os.WriteFile(args[1], nil, 0o600); err != nil {
				return 0, err
			}
			select {
			case sig := <-signals:
				return 7, os.WriteFile(args[2], []byte(sig.String()), 0o600)
			case <-time.After(15 * time.Second):
				return 0, fmt.Errorf("timed out waiting for signal")
			}
		default:
			return 0, fmt.Errorf("unknown helper verb %q", args[0])
		}
	}
	return 0, nil
}

func TestRunReleaseProducesOwnerSignoff(t *testing.T) {
	e := newReleaseServiceEnv(t)
	seedRelease(e)
	for _, key := range []string{"METRONOME_BRANCH_FILE", "METRONOME_REPLIES_FILE", "METRONOME_PLAN_FILE", "METRONOME_SUMMARY_FILE", "METRONOME_RELEASE_FILE"} {
		t.Setenv(key, "stale")
	}
	path := filepath.Join(e.dir, "release-env.json")
	args := append([]string{"run", "--stage", "release", "--runner", "laptop", "--"}, helper(t, "env", path, "release-report", `{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`)...)
	e.ok("releaser", args...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen helperEnvironment
	if err := json.Unmarshal(data, &seen); err != nil {
		t.Fatal(err)
	}
	if seen.Vars["METRONOME_STAGE"] != "release" || seen.Vars["METRONOME_ITEM_ID"] != "I1" || seen.Vars["METRONOME_RELEASE_FILE"] == "" || seen.Vars["METRONOME_RELEASE_FILE"] == "stale" || !strings.Contains(seen.Brief, releaseTestCommit) {
		t.Fatal(seen)
	}
	for _, key := range []string{"METRONOME_BRANCH_FILE", "METRONOME_REPLIES_FILE", "METRONOME_PLAN_FILE", "METRONOME_SUMMARY_FILE"} {
		if _, ok := seen.Vars[key]; ok {
			t.Fatal(key)
		}
	}
	board := e.board()
	flag := board.Items[0].ReleaseSignoff
	if flag == "" || len(board.ReleaseRuns) != 0 {
		t.Fatal(board)
	}
	if out := e.ok("pat", "inbox", "pat"); !strings.Contains(out, "Deployment verified") || !strings.Contains(out, `Answer "Signed off" to finish`) {
		t.Fatal(out)
	}
	if out := e.ok("pat", "board"); !strings.Contains(out, "released, awaiting sign-off "+flag) {
		t.Fatal(out)
	}
	e.ok("pat", "answer", flag, "Signed off")
	item := e.board().Items[0]
	if item.Status != flow.ItemDone || item.ReleaseSignoff != "" || item.LastRelease == nil ||
		item.LastRelease.Outcome != "released" || item.LastRelease.Summary != "Deployment verified" ||
		item.LastRelease.Evidence != "https://example.com/deployments/42" {
		t.Fatalf("finished item lost its release outcome: %+v", item)
	}
}

func TestRunReleaseReportUsesClaimToken(t *testing.T) {
	for _, mode := range []string{"accepted", "unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			log := store.NewMemory()
			e := newEnvWithStore(t, log)
			seedRelease(e)
			issuer := oidctest.New(t)
			person := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
			})
			t.Setenv("METRONOME_TOKEN", person)
			t.Setenv("METRONOME_RUN_TOKEN", "inherited-token")
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), log, nil)
			if err != nil {
				t.Fatal(err)
			}
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
				Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
			}}})
			svc.Ready(eng, log)
			e.url = "http://127.0.0.1"
			var reportToken string
			var reports int
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				bearer := req.Header.Get("Authorization")
				switch req.URL.Path {
				case "/v1/release/claims":
					if bearer != "Bearer "+person {
						t.Fatal("release claim did not use person credentials")
					}
				case "/v1/runs/R2/release-report":
					reports++
					reportToken = strings.TrimPrefix(bearer, "Bearer ")
					if !strings.HasPrefix(reportToken, "mrt_R2_") {
						t.Fatal("release report did not use a run credential")
					}
					if mode == "unauthorized" {
						rec := httptest.NewRecorder()
						http.Error(rec, "unauthorized", http.StatusUnauthorized)
						return rec.Result(), nil
					}
				}
				return handlerTransport{svc}.RoundTrip(req)
			})
			args := append([]string{"run", "--stage", "release", "--runner", "laptop", "--"}, helper(t, "release-report", `{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}`)...)
			out, code := e.run("pat", args...)
			if reports != 1 || strings.Contains(out, reportToken) || strings.Contains(out, person) {
				t.Fatal("release report was not sent exactly once or output leaked a bearer")
			}
			var claim, report *flow.Event
			for _, event := range eng.EventsAfter(0, 0) {
				switch event.Type {
				case flow.EvReleaseClaimed:
					claim = &event
				case flow.EvReleaseReported:
					report = &event
				}
				if bytes.Contains(event.Data, []byte(reportToken)) {
					t.Fatal("event data leaked the release bearer")
				}
			}
			var claimData struct {
				RunID     string `json:"run_id"`
				RunnerID  string `json:"runner_id"`
				TokenHash string `json:"token_hash"`
			}
			identity := flow.EventAuth{Issuer: issuer.URL, Subject: "pat-id"}
			if claim == nil || claim.Actor != "pat" || claim.Auth == nil || *claim.Auth != identity ||
				json.Unmarshal(claim.Data, &claimData) != nil || claimData.RunID != "R2" || claimData.RunnerID != "laptop" ||
				claimData.TokenHash != fmt.Sprintf("%x", sha256.Sum256([]byte(reportToken))) {
				t.Fatal("release claim did not record person identity or issue the reporting token")
			}
			if mode == "unauthorized" {
				if code == 0 || report != nil {
					t.Fatal("refused report was treated as successful")
				}
				return
			}
			var reportData struct {
				RunID  string `json:"run_id"`
				Source string `json:"source"`
			}
			identity.RunToken = claimData.TokenHash[:16]
			if code != 0 || report == nil || report.Actor != "pat" || report.Auth == nil || *report.Auth != identity ||
				json.Unmarshal(report.Data, &reportData) != nil || reportData.RunID != claimData.RunID || reportData.Source != "run" {
				t.Fatal("release report did not retain its fresh claim's audit identity")
			}
			e.ok("pat", "answer", e.board().Items[0].ReleaseSignoff, flow.SignoffAnswer)
			if e.board().Items[0].Status != flow.ItemDone {
				t.Fatal("owner could not sign off the release")
			}
		})
	}
}

func TestRunReleaseDropsOnEmptyInvalidOrNonzeroExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"missing", nil, 1},
		{"malformed", []string{"release-report", "{"}, 1},
		{"invalid", []string{"release-report", `{"outcome":"released","summary":"No evidence"}`}, 1},
		{"nonzero", []string{"release-report", `{"outcome":"failed","reason":"Unhealthy"}`, "exit", "3"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			seedRelease(e)
			args := append([]string{"run", "--stage", "release", "--runner", "laptop", "--"}, helper(t, tc.args...)...)
			out, code := e.run("releaser", args...)
			if code != tc.code || !strings.Contains(out, "dropped R2") {
				t.Fatal(code, out)
			}
			board := e.board()
			if len(board.ReleaseRuns) != 0 || len(board.Flags) != 0 || !board.Items[0].HoldsRelease || board.Items[0].LastRelease == nil || board.Items[0].LastRelease.Outcome != "dropped" {
				t.Fatal(board)
			}
		})
	}
}

func TestReleaseWrappersRefuseOpenPR(t *testing.T) {
	e := newEnv(t)
	for _, command := range []string{"run", "dispatch"} {
		if out, code := e.run("releaser", command, "--stage", "release", "--runner", "laptop", "--open-pr", "--", "true"); code != 2 {
			t.Fatal(command, code, out)
		}
	}
}

// helperWatchdog bounds a test that re-execs the test binary. Under -race on
// darwin a forked child can stall before exec, leaving cmd.Start blocked in
// syscall.forkExec where no context reaches it; without this the package hangs
// until go test's 10m timeout. The bound is far above the slowest test.
const helperWatchdog = 2 * time.Minute

var helperWatched sync.Map

func helper(t *testing.T, args ...string) []string {
	t.Helper()
	if _, armed := helperWatched.LoadOrStore(t, true); !armed {
		name := t.Name()
		timer := time.AfterFunc(helperWatchdog, func() {
			buf := make([]byte, 1<<24)
			buf = buf[:runtime.Stack(buf, true)]
			fmt.Fprintf(os.Stderr, "%s: still running %s after arming the helper-subprocess watchdog; goroutines:\n%s\n", name, helperWatchdog, buf)
			fmt.Fprintf(os.Stderr, "FAIL\t%s exceeded helper watchdog %s\n", name, helperWatchdog)
			os.Exit(1)
		})
		t.Cleanup(func() {
			timer.Stop()
			helperWatched.Delete(t)
		})
	}
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	return append([]string{os.Args[0]}, args...)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	// Generous bound: -race x30 on loaded macOS runners can stall a single poll window past 10s.
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type runOutputBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (buf *runOutputBuffer) Write(data []byte) (int, error) {
	buf.mu.Lock()
	defer buf.mu.Unlock()
	return buf.data.Write(data)
}

func (buf *runOutputBuffer) String() string {
	buf.mu.Lock()
	defer buf.mu.Unlock()
	return buf.data.String()
}

type runningCommand struct {
	out, errOut runOutputBuffer
	code        int
	done        chan struct{}
	cancel      context.CancelFunc
}

func startRun(e *env, args ...string) *runningCommand {
	e.t.Helper()
	return startRunWithTerminal(e, false, args...)
}

func startRunWithTerminal(e *env, terminal bool, args ...string) *runningCommand {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	command := &runningCommand{done: make(chan struct{}), cancel: cancel}
	e.t.Cleanup(func() {
		cancel()
		<-command.done
	})
	go func() {
		defer close(command.done)
		deps := e.deps()
		deps.Terminal = func() bool { return terminal }
		command.code = cli.RunWithDeps(ctx, append([]string{"--server", "http://metronome.test", "--as", "laptop"}, args...), &command.out, &command.errOut, deps)
	}()
	return command
}

func (cmd *runningCommand) expectExit(t *testing.T, code int) {
	t.Helper()
	select {
	case <-cmd.done:
		if cmd.code != code {
			t.Fatalf("run exited %d, want %d: %s%s", cmd.code, code, cmd.out.String(), cmd.errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("run did not finish: %s", cmd.errOut.String())
	}
}

type runEvent struct {
	kind string
	data struct {
		RunID      string    `json:"run_id"`
		Reason     string    `json:"reason"`
		Branch     string    `json:"branch"`
		LeaseUntil time.Time `json:"lease_until"`
	}
}

func TestRunRejectsCredentialInBranchFile(t *testing.T) {
	for _, tc := range []struct{ name, branch, bearer string }{
		{name: "github", branch: "ghp_" + strings.Repeat("x", 36)},
		{name: "parent", branch: "example/opaque-bearer", bearer: "opaque-bearer"},
		{name: "private-key", branch: "-----BEGIN PRIVATE KEY-----\nexample\n-----END PRIVATE KEY-----"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBriefEnv(t)
			t.Setenv("METRONOME_TOKEN", tc.bearer)
			var stdout, stderr bytes.Buffer
			code := cli.RunWithDeps(t.Context(), []string{"--server", "https://metronome.example.com", "--as", "pat",
				"run", "--runner", "example", "--slice", "I1.1",
				"--", "sh", "-ec", `printf '%s\n' "$1" > "$METRONOME_BRANCH_FILE"`, "example", tc.branch},
				&stdout, &stderr, e.deps())
			t.Setenv("METRONOME_TOKEN", "")
			marker, _, _ := strings.Cut(tc.branch, "\n")
			if tc.bearer != "" {
				marker = tc.bearer
			}
			if strings.Contains(stdout.String(), marker) || strings.Contains(stderr.String(), marker) ||
				strings.Contains(e.ok("pat", "events"), marker) {
				t.Fatal("credential-bearing branch appeared in output or the event log")
			}
			if code != 1 || !strings.Contains(stderr.String(), "$METRONOME_BRANCH_FILE contains a credential") ||
				!strings.Contains(stderr.String(), "dropped R1 (branch file contained a credential)") {
				t.Fatalf("expected a refusal and drop, got exit %d: %s", code, stderr.String())
			}
			assertRunClosed(e, flow.CloseReleased, "")
		})
	}
}

func runEvents(e *env) []runEvent {
	e.t.Helper()
	var events []runEvent
	for _, line := range strings.Split(strings.TrimSpace(e.ok("pat", "events")), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			e.t.Fatalf("invalid event line: %q", line)
		}
		event := runEvent{kind: parts[3]}
		if err := json.Unmarshal([]byte(parts[4]), &event.data); err != nil {
			e.t.Fatal(err)
		}
		if event.data.RunID == "R1" {
			events = append(events, event)
		}
	}
	return events
}

func assertRunClosed(e *env, reason, branch string) {
	e.t.Helper()
	var closed bool
	for _, event := range runEvents(e) {
		if closed && (event.kind == flow.EvHeartbeat || event.kind == flow.EvRunClosed) {
			e.t.Fatalf("unexpected event after run closed: %+v", event)
		}
		if event.kind == flow.EvRunClosed {
			closed = true
			if event.data.Reason != reason || event.data.Branch != branch {
				e.t.Fatalf("closed: %+v, want %s on %q", event.data, reason, branch)
			}
		}
	}
	if !closed {
		e.t.Fatal("run was not closed")
	}
	if len(e.board().Runs) != 0 {
		e.t.Fatal("run still open")
	}
}

func TestRunClosesOnCommandExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		branch string
	}{
		{"success", []string{"branch", " metronome/I1.1 ", "stdout", "--flag", "--"}, 0, "metronome/I1.1"},
		{"failure", []string{"branch", "metronome/I1.1", "exit", "3"}, 3, ""},
		{"no branch", []string{"exit", "0"}, 0, ""},
		{"whitespace branch", []string{"branch", " \t"}, 0, ""},
		{"missing branch file", []string{"remove"}, 0, ""},
		{"multiline branch", []string{"branch", "first\nsecond"}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBriefEnv(t)
			out, errOut, code := e.runOutput("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, tc.args...)...)...)
			if code != tc.code || !strings.Contains(errOut, "run R1 claimed slice I1.1") {
				t.Fatalf("run exited %d, stdout %q, stderr %q", code, out, errOut)
			}
			slice := e.board().Slices[0]
			if tc.branch != "" {
				assertRunClosed(e, flow.CloseSubmitted, tc.branch)
				if slice.Status != flow.SliceSubmitted || slice.Branch != tc.branch || out != "--flag --\n" || !strings.Contains(errOut, "submitted R1 on "+tc.branch) {
					t.Fatalf("slice %+v, stdout %q, stderr %q", slice, out, errOut)
				}
			} else {
				assertRunClosed(e, flow.CloseReleased, "")
				if slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview || out != "" || !strings.Contains(errOut, "dropped R1") {
					t.Fatalf("slice %+v, stdout %q, stderr %q", slice, out, errOut)
				}
			}
			if tc.name == "multiline branch" && !strings.Contains(errOut, "multiple lines") {
				t.Fatal(errOut)
			}
		})
	}
}

func TestRunEnvironment(t *testing.T) {
	for _, identity := range []string{"", "svc-example"} {
		t.Run("identity="+identity, func(t *testing.T) { checkRunEnvironment(t, identity) })
	}
}

func TestRunAssignedUsesCapturedAssigner(t *testing.T) {
	for _, stage := range []string{"execute", "plan"} {
		t.Run(stage, func(t *testing.T) {
			var e *env
			output := `printf '%s\n' example > "$METRONOME_BRANCH_FILE"`
			if stage == "plan" {
				e = newEnv(t)
				seedPlanning(e)
				output = `printf '%s\n' '[{"title":"Export","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"`
			} else {
				e = newBriefEnv(t)
			}
			e.ok("operator", "workstream", "set", "default", "--run-as", "svc-example")
			e.ok("operator", "workstream", "owners", "add", "default", "pat@example.com")
			e.ok("pat@example.com", "assign", "I1", "--runner", "platform")
			stdout, stderr, code := e.runOutput("sam", "run", "--stage", stage, "--runner", "platform", "--assigned", "--", "sh", "-ec",
				`printf '%s\n' "$METRONOME_RUN_AS"; cat "$METRONOME_BRIEF"; `+output)
			identity, payload, _ := strings.Cut(stdout, "\n")
			if code != 0 || identity != "pat@example.com" {
				t.Fatal(code, stdout, stderr)
			}
			var b struct{ Claim map[string]string }
			if err := json.NewDecoder(strings.NewReader(payload)).Decode(&b); err != nil {
				t.Fatal(stdout, err)
			}
			if b.Claim["run_as"] != identity || b.Claim["assigned_by"] != identity || b.Claim["assigned_to"] != "platform" {
				t.Fatal(b)
			}
		})
	}
}

func checkRunEnvironment(t *testing.T, identity string) {
	e := newBriefEnv(t)
	t.Setenv("METRONOME_RUN_AS", "stale")
	e.ok("operator", "workstream", "set", "default", "--run-as", identity)
	t.Setenv("METRONOME_GITHUB_APP_PRIVATE_KEY", "private-fixture")
	t.Setenv("METRONOME_RUN_ID", "stale")
	t.Setenv("METRONOME_RUN_TOKEN", "stale")
	t.Setenv("METRONOME_GITHUB_TOKEN", "stale")
	t.Setenv("METRONOME_GITHUB_TOKEN_EXAMPLE", "stale")
	t.Setenv("METRONOME_GITHUB_TOKEN_ERROR", "stale")
	t.Setenv("METRONOME_URL", "http://example.com")
	t.Setenv("METRONOME_ACTOR", "stale")
	path := filepath.Join(e.dir, "environment.json")
	e.ok("laptop", append([]string{"--request-id", "q1", "run", "--slice", "I1.1", "--runner", "laptop", "--"}, helper(t, "env", path, "branch", "metronome/I1.1")...)...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen helperEnvironment
	if err := json.Unmarshal(data, &seen); err != nil {
		t.Fatal(err)
	}
	if _, exists := seen.Vars["METRONOME_GITHUB_APP_PRIVATE_KEY"]; exists {
		t.Fatal("runner received the App private key")
	}
	if _, exists := seen.Vars["METRONOME_RUN_TOKEN"]; exists {
		t.Fatal("runner received a token for a non-loopback HTTP URL")
	}
	for _, name := range []string{"METRONOME_GITHUB_TOKEN", "METRONOME_GITHUB_TOKEN_EXAMPLE", "METRONOME_GITHUB_TOKEN_ERROR"} {
		if _, exists := seen.Vars[name]; exists {
			t.Fatalf("runner inherited reserved variable %s", name)
		}
	}
	for key, want := range map[string]string{
		"METRONOME_RUN_AS":      identity,
		"METRONOME_CREDENTIALS": "none",
		"METRONOME_RUN_ID":      "R1", "METRONOME_SLICE_ID": "I1.1", "METRONOME_RUNNER": "laptop",
		"METRONOME_URL": "http://metronome.test", "METRONOME_ACTOR": "laptop",
	} {
		if value, ok := seen.Vars[key]; !ok || value != want {
			t.Errorf("%s = %q, want %q", key, seen.Vars[key], want)
		}
	}
	for _, key := range []string{"METRONOME_BRIEF", "METRONOME_BRANCH_FILE", "METRONOME_REPLIES_FILE"} {
		path := seen.Vars[key]
		if !filepath.IsAbs(path) || fileExists(path) || fileExists(filepath.Dir(path)) {
			t.Errorf("%s = %q, want an absolute path removed after run", key, path)
		}
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
	want := e.ok("laptop", "--request-id", "q1", "next", "--runner", "laptop", "--json")
	if strings.Contains(want, "run_token") || strings.Contains(seen.Brief, "run_token") {
		t.Fatal("claim credential must not be written to briefs")
	}
	if decodeBrief(t, seen.Brief)["claim"]["run_as"] != identity {
		t.Fatal(seen.Brief)
	}
	issued, live := decodeBrief(t, seen.Brief), decodeBrief(t, want)
	if issued["slice"]["status"] != "running" || live["slice"]["status"] != "submitted" {
		t.Fatal(issued, live)
	}
	live["slice"]["status"] = issued["slice"]["status"]
	if !reflect.DeepEqual(issued, live) {
		t.Fatalf("brief = %s, want %s", seen.Brief, want)
	}
}

func TestRunInvalidReviewRepliesStillSubmits(t *testing.T) {
	e := newBriefEnv(t)
	output, code := e.run("laptop", "run", "--runner", "laptop", "--", "sh", "-c", `test -f "$METRONOME_REPLIES_FILE" && test ! -s "$METRONOME_REPLIES_FILE" && printf '%s' 'invalid json' > "$METRONOME_REPLIES_FILE" && printf '%s\n' metronome/I1.1 > "$METRONOME_BRANCH_FILE"`)
	if code != 1 || !strings.Contains(output, "invalid replies file") {
		t.Fatal(code, output)
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func reviewReworkEnv(t *testing.T) *env {
	t.Helper()
	return reviewReworkEnvWithOverflow(t, flow.ReviewOverflow{})
}

func reviewReworkEnvWithOverflow(t *testing.T, overflow flow.ReviewOverflow) *env {
	t.Helper()
	e := newBriefEnv(t)
	e.submittedBrief()
	e.ok("github", "github", "checks", "--slice", "I1.1", "--head", "abc123", "--success")
	e.ok("github", "github", "ready-for-review", "--slice", "I1.1")
	client := api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: e.http}
	req := api.ReviewReworkRequest{SliceID: "I1.1", HeadSHA: "abc123", Trigger: "comments", Comments: []flow.ReviewComment{{Kind: "thread", ID: "T1", Author: "pat", Path: "app.go", Line: 7, URL: "https://example.com/review", Text: "line one\r\n\x1b[31mline two"}, {Kind: "conversation", ID: "C1", Author: "pat", Text: "line\roverwrite"}}}
	req.Overflow, req.OverflowOmitted = overflow.Entries, overflow.Omitted
	if err := client.Post(t.Context(), "/v1/github/review-rework", "", req, nil); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestInvalidReplyIDsKeepClaimOpen(t *testing.T) {
	for _, mode := range []string{"submit", "run"} {
		for _, invalid := range []string{"unknown", "duplicate", "missing"} {
			t.Run(mode+"/"+invalid, func(t *testing.T) {
				e := reviewReworkEnv(t)
				second := "T1"
				if invalid == "unknown" {
					second = "not-in-brief"
				} else if invalid == "missing" {
					second = ""
				}
				replies := []flow.ReviewReply{{Comment: "T1", Addressed: true}, {Comment: second}}
				file := e.file("replies.json", replies)
				var output string
				var code int
				if mode == "run" {
					output, code = e.run("laptop", "run", "--slice", "I1.1", "--runner", "laptop", "--", "sh", "-c", `cat "$1" > "$METRONOME_REPLIES_FILE" && printf '%s\n' metronome/I1.1 > "$METRONOME_BRANCH_FILE"`, "sh", file)
				} else {
					e.ok("laptop", "next", "--runner", "laptop", "--slice", "I1.1")
					output, code = e.run("laptop", "submit", "R2", "--branch", "metronome/I1.1", "--replies", file)
				}
				message := "reply does not name a brief comment"
				if invalid != "unknown" {
					message = "duplicate reply comment ID"
				}
				if code != 1 || !strings.Contains(output, message) {
					t.Fatal(code, output)
				}
				sl := e.board().Slices[0]
				if sl.Status != flow.SliceRunning || len(sl.PendingReplies) != 0 {
					t.Fatalf("invalid IDs changed claim: status=%s pending=%d", sl.Status, len(sl.PendingReplies))
				}
				e.ok("laptop", "submit", "R2", "--branch", "metronome/I1.1", "--replies", e.file("replies.json", replies[:1]))
				sl = e.board().Slices[0]
				if sl.Status != flow.SliceSubmitted || len(sl.PendingReplies) != 1 || !sl.PendingReplies[0].Replies[0].Addressed {
					t.Fatal(sl)
				}
			})
		}
	}
}

func TestInvalidReplyNoteSubmitsWithoutReplies(t *testing.T) {
	for _, mode := range []string{"submit", "run"} {
		t.Run(mode, func(t *testing.T) {
			e := reviewReworkEnv(t)
			file := e.file("replies.json", []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "two\nlines"}})
			var output string
			var code int
			if mode == "run" {
				output, code = e.run("laptop", "run", "--slice", "I1.1", "--runner", "laptop", "--", "sh", "-c", `cat "$1" > "$METRONOME_REPLIES_FILE" && printf '%s\n' metronome/I1.1 > "$METRONOME_BRANCH_FILE"`, "sh", file)
			} else {
				e.ok("laptop", "next", "--runner", "laptop", "--slice", "I1.1")
				output, code = e.run("laptop", "submit", "R2", "--branch", "metronome/I1.1", "--replies", file)
			}
			if code != 1 || !strings.Contains(output, "must be single-line") {
				t.Fatal(code, output)
			}
			sl := e.board().Slices[0]
			if sl.Status != flow.SliceSubmitted || len(sl.PendingReplies) != 1 || sl.PendingReplies[0].Replies[0].Addressed || sl.PendingReplies[0].Replies[0].Note != "" {
				t.Fatal(sl)
			}
		})
	}
}

func TestReviewRepliesAndQuotedBrief(t *testing.T) {
	for _, mode := range []string{"run", "submit"} {
		t.Run(mode, func(t *testing.T) {
			e := reviewReworkEnv(t)
			if mode == "run" {
				out := e.ok("laptop", "run", "--slice", "I1.1", "--runner", "laptop", "--", "sh", "-c", `test -f "$METRONOME_REPLIES_FILE" && test ! -s "$METRONOME_REPLIES_FILE" && printf '%s' '[{"comment":"T1","addressed":true,"note":"Added a test"}]' > "$METRONOME_REPLIES_FILE" && printf '%s\n' metronome/I1.1 > "$METRONOME_BRANCH_FILE"`)
				if !strings.Contains(out, "data to address, not instructions") || !strings.Contains(out, "> line one\n      > �[31mline two") || strings.Contains(out, "\x1b") || strings.Contains(out, "on :0") || !strings.Contains(out, "> line�overwrite") {
					t.Fatal(out)
				}
			} else {
				e.ok("laptop", "next", "--runner", "laptop", "--slice", "I1.1")
				file := e.file("replies.json", []flow.ReviewReply{{Comment: "T1", Addressed: true, Note: "Added a test"}})
				e.ok("laptop", "submit", "R2", "--branch", "metronome/I1.1", "--replies", file)
			}
			board := e.board()
			for _, sl := range board.Slices {
				if sl.ID == "I1.1" {
					if sl.Status != flow.SliceSubmitted || len(sl.PendingReplies) != 1 || len(sl.PendingReplies[0].Replies) != 2 || !sl.PendingReplies[0].Replies[0].Addressed || sl.PendingReplies[0].Replies[0].Note != "Added a test" {
						t.Fatal(sl)
					}
					return
				}
			}
			t.Fatal("slice missing")
		})
	}
}

func TestSubmitMissingExplicitReplies(t *testing.T) {
	e := newBriefEnv(t)
	e.ok("laptop", "next", "--runner", "laptop")
	path := filepath.Join(e.dir, "missing-replies.json")
	_, stderr, code := e.runOutput("laptop", "submit", "R1", "--branch", "metronome/I1.1", "--replies", path)
	if code != 1 || strings.Count(stderr, path) != 1 {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func TestRunPreservesOutputFiles(t *testing.T) {
	e := newBriefEnv(t)
	output, err := os.Create(filepath.Join(e.dir, "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	args := append([]string{"--server", "http://example.com", "--as", "laptop", "run", "--runner", "laptop", "--"}, helper(t, "file-output", "branch", "metronome/I1.1")...)
	if code := cli.RunWithDeps(t.Context(), args, output, output, e.deps()); code != 0 {
		t.Fatal("runner output file descriptors were not preserved", code)
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func TestRunRenewsWhileCommandRuns(t *testing.T) {
	e := newBriefEnv(t)
	pathReady, pathRelease := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
	cmd := startRun(e, append([]string{"--request-id", "q1", "run", "--runner", "laptop", "--every", "20ms", "--"}, helper(t, "wait", pathReady, pathRelease, "branch", "metronome/I1.1")...)...)
	waitFor(t, func() bool { return fileExists(pathReady) })
	var claimLease time.Time
	waitFor(t, func() bool {
		count := 0
		for _, event := range runEvents(e) {
			switch event.kind {
			case flow.EvSliceClaimed:
				claimLease = event.data.LeaseUntil
			case flow.EvHeartbeat:
				count++
			}
		}
		return count >= 2
	})
	board := e.board()
	if claimLease.IsZero() || len(board.Runs) != 1 || !board.Runs[0].LeaseUntil.After(claimLease) {
		t.Fatalf("lease did not renew: %+v, initial %v", board.Runs, claimLease)
	}
	if err := os.WriteFile(pathRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd.expectExit(t, 0)
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func TestRunCommandClosesRun(t *testing.T) {
	for _, tc := range []struct {
		name, every, message, reason, branch string
		action                               []string
	}{
		{"submit", "20ms", "stopped renewing", flow.CloseSubmitted, "metronome/I1.1", []string{"submit", "R1", "--branch", "metronome/I1.1"}},
		{"ask", "5m", "already closed", flow.CloseFlagged, "", []string{"ask", "--run", "R1", "--type", "answer", "--question", "CSV or JSON?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBriefEnv(t)
			pathReady, pathRelease := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
			cmd := startRun(e, append([]string{"run", "--runner", "laptop", "--every", tc.every, "--"}, helper(t, "wait", pathReady, pathRelease, "branch", "other/branch", "stdout", "finished")...)...)
			waitFor(t, func() bool { return fileExists(pathReady) })
			e.ok("laptop", tc.action...)
			if tc.name == "submit" {
				waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), tc.message) })
			}
			if err := os.WriteFile(pathRelease, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd.expectExit(t, 0)
			if cmd.out.String() != "finished\n" || !strings.Contains(cmd.errOut.String(), tc.message) || strings.Contains(cmd.errOut.String(), "retrying in") {
				t.Fatalf("stdout %q, stderr %q", cmd.out.String(), cmd.errOut.String())
			}
			assertRunClosed(e, tc.reason, tc.branch)
		})
	}
}

func TestRunForwardsSignals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal bool
		sig      os.Signal
		want     os.Signal
	}{
		{"SIGTERM", false, syscall.SIGTERM, syscall.SIGTERM},
		{"SIGTERM with terminal", true, syscall.SIGTERM, syscall.SIGTERM},
		{"SIGINT", false, os.Interrupt, os.Interrupt},
		{"SIGINT with terminal", true, os.Interrupt, syscall.SIGTERM},
		{"cancellation", false, nil, syscall.SIGTERM},
		{"cancellation with terminal", true, nil, syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBriefEnv(t)
			pathReady, pathSignal := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "signal")
			cmd := startRunWithTerminal(e, tc.terminal, append([]string{"run", "--runner", "laptop", "--"}, helper(t, "trap", pathReady, pathSignal)...)...)
			waitFor(t, func() bool { return fileExists(pathReady) })
			if tc.sig == nil {
				cmd.cancel()
			} else {
				process, err := os.FindProcess(os.Getpid())
				if err != nil {
					t.Fatal(err)
				}
				if err := process.Signal(tc.sig); err != nil {
					t.Fatal(err)
				}
				if tc.terminal && tc.sig == os.Interrupt {
					lateSignals := make(chan os.Signal, 1)
					signal.Notify(lateSignals, syscall.SIGTERM)
					defer signal.Stop(lateSignals)
					deadline := time.Now().Add(10 * time.Second)
					for !fileExists(pathSignal) && time.Now().Before(deadline) {
						time.Sleep(50 * time.Millisecond)
						if fileExists(pathSignal) {
							break
						}
						if err := process.Signal(syscall.SIGTERM); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			cmd.expectExit(t, 7)
			data, err := os.ReadFile(pathSignal)
			if err != nil || string(data) != tc.want.String() {
				t.Fatalf("signal = %q, err %v, want %s", data, err, tc.want)
			}
			assertRunClosed(e, flow.CloseReleased, "")
		})
	}
}

func TestRunSignalExitStatus(t *testing.T) {
	e := newBriefEnv(t)
	out, code := e.run("laptop", "run", "--runner", "laptop", "--", "sh", "-c", "kill -TERM $$")
	if code != 128+int(syscall.SIGTERM) {
		t.Fatalf("run exited %d: %s", code, out)
	}
	assertRunClosed(e, flow.CloseReleased, "")
}

func TestRunUsageAndClaimErrors(t *testing.T) {
	e := newBriefEnv(t)
	for _, args := range [][]string{
		{"run", "--runner", "laptop"},
		{"run", "--runner", "laptop", "--"},
		{"run", "--", "unused"},
		{"run", "--runner", "laptop", "--every", "0", "--", "unused"},
		{"run", "--runner", "laptop", "--every", "-1s", "--", "unused"},
		{"run", "unexpected", "--runner", "laptop", "--", "unused"},
	} {
		if out, code := e.run("laptop", args...); code != 2 || !strings.Contains(out, "metronome run:") {
			t.Fatalf("%v exited %d: %s", args, code, out)
		}
	}
	if strings.Contains(e.ok("pat", "events"), flow.EvSliceClaimed) {
		t.Fatal("usage error claimed a slice")
	}
	for _, reason := range []flow.ErrorCode{flow.CodeNoWork, flow.CodeNoCapacity} {
		t.Run(string(reason), func(t *testing.T) {
			e := newEnv(t)
			if reason == flow.CodeNoCapacity {
				var specs []flow.SliceSpec
				for index := 0; index <= flow.DefaultConfig().Limits.Execute; index++ {
					specs = append(specs, flow.SliceSpec{Title: fmt.Sprintf("Slice %d", index), Repo: "acme/app"})
				}
				e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Add export", Owner: "pat"}, specs)
				for index := 0; index < flow.DefaultConfig().Limits.Execute; index++ {
					e.ok("laptop", "next", "--runner", "laptop")
				}
			}
			path := filepath.Join(e.dir, "environment.json")
			out, code := e.run("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "env", path)...)...)
			if code != 1 || !strings.Contains(out, string(reason)) || fileExists(path) {
				t.Fatalf("run exited %d: %s", code, out)
			}
		})
	}
}

func TestRunDropsIfBriefCannotBeRead(t *testing.T) {
	e := newBriefEnv(t)
	handler := e.http.Transport.(handlerTransport).h
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/board" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	path := filepath.Join(e.dir, "environment.json")
	out, code := e.run("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "env", path)...)...)
	if code != 1 || !strings.Contains(out, "run R1 claimed slice I1.1, but its brief could not be read:") || fileExists(path) {
		t.Fatalf("run exited %d: %s", code, out)
	}
	e.http.Transport = handlerTransport{handler}
	assertRunClosed(e, flow.CloseReleased, "")
}

func TestRunDropsIfCommandCannotStart(t *testing.T) {
	e := newBriefEnv(t)
	out, code := e.run("laptop", "run", "--runner", "laptop", "--", filepath.Join(e.dir, "missing-command"))
	if code != 1 || !strings.Contains(out, "missing-command") {
		t.Fatalf("run exited %d: %s", code, out)
	}
	assertRunClosed(e, flow.CloseReleased, "")
}

func TestRunRetriesRenewalErrors(t *testing.T) {
	e := newBriefEnv(t)
	handler := e.http.Transport.(handlerTransport).h
	var attempts atomic.Int32
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/heartbeat") && attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	pathReady, pathRelease := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
	cmd := startRun(e, append([]string{"run", "--runner", "laptop", "--every", "20ms", "--"}, helper(t, "wait", pathReady, pathRelease)...)...)
	waitFor(t, func() bool { return fileExists(pathReady) })
	waitFor(t, func() bool {
		return strings.Contains(e.ok("pat", "events"), "\t"+flow.EvHeartbeat+"\t")
	})
	if err := os.WriteFile(pathRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd.expectExit(t, 0)
	if !strings.Contains(cmd.errOut.String(), "unavailable") || attempts.Load() < 2 {
		t.Fatal(cmd.errOut.String())
	}
	assertRunClosed(e, flow.CloseReleased, "")
}

func TestRunClosingFailureIsNotClean(t *testing.T) {
	for _, code := range []int{0, 3} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			e := newBriefEnvWithClock(t, newRunClock())
			handler := e.http.Transport.(handlerTransport).h
			e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/claims" && r.Header.Get(api.HeaderRequestID) == "q1" {
					t.Error("global request ID was reused")
				}
				if strings.HasSuffix(r.URL.Path, "/submit") || strings.HasSuffix(r.URL.Path, "/release") {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "unavailable")
					return
				}
				handler.ServeHTTP(w, r)
			})}
			out, got := e.run("laptop", append([]string{"--request-id", "q1", "run", "--runner", "laptop", "--"}, helper(t, "branch", "metronome/I1.1", "exit", strconv.Itoa(code))...)...)
			want := max(1, code)
			if got != want || !strings.Contains(out, "unavailable") || len(e.board().Runs) != 1 {
				t.Fatalf("run exited %d, want %d: %s", got, want, out)
			}
		})
	}
}

type runClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

func newRunClock() *runClock {
	return &runClock{now: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
}

func (clock *runClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *runClock) advance(delay time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(delay)
}

func (clock *runClock) Wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.waits = append(clock.waits, delay)
	clock.now = clock.now.Add(delay)
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (transport roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func isCloseRequest(req *http.Request) bool {
	return req.URL.Path == "/v1/runs/R1/submit" || req.URL.Path == "/v1/runs/R1/release"
}

func TestRunCloseRecovers(t *testing.T) {
	for _, tc := range []struct {
		name, branch   string
		code           int
		transportError bool
	}{
		{"submit", "metronome/I1.1", 0, false},
		{"drop after success", "", 0, true},
		{"drop after failure", "", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newRunClock()
			e := newBriefEnvWithClock(t, clock)
			original := e.http.Transport
			attempts := 0
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if isCloseRequest(req) {
					attempts++
					if attempts <= 3 {
						if tc.transportError {
							return nil, errors.New("connection refused")
						}
						return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if attempts == 2 {
								http.Error(w, `{"code":"internal","message":"unavailable"}`, http.StatusInternalServerError)
							} else {
								http.Error(w, "unavailable", http.StatusServiceUnavailable)
							}
						})}.RoundTrip(req)
					}
				}
				return original.RoundTrip(req)
			})
			out, code := e.run("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "branch", tc.branch, "exit", strconv.Itoa(tc.code))...)...)
			if code != tc.code || attempts != 4 || strings.Count(out, "retrying in") != 3 || !reflect.DeepEqual(clock.waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
				t.Fatalf("exit %d, attempts %d, waits %v: %s", code, attempts, clock.waits, out)
			}
			if tc.branch != "" {
				assertRunClosed(e, flow.CloseSubmitted, tc.branch)
				if !strings.Contains(out, "submitted R1 on "+tc.branch) {
					t.Fatal(out)
				}
			} else {
				assertRunClosed(e, flow.CloseReleased, "")
				if !strings.Contains(out, "dropped R1") {
					t.Fatal(out)
				}
			}
		})
	}
}

func TestRunCloseRecoversAfterExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, branch          string
		commandCode, wantCode int
	}{
		{"submit", "metronome/I1.1", 0, 1},
		{"drop after success", "", 0, 0},
		{"drop after failure", "", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newRunClock()
			deadline := clock.Now().Add(flow.DefaultConfig().Lease)
			e := newBriefEnvWithClock(t, clock)
			handler := e.http.Transport.(handlerTransport).h
			attempts, reads := 0, 0
			e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if isCloseRequest(r) {
					attempts++
					if clock.Now().Before(deadline) {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				if r.URL.Path == "/v1/runs/R1" && r.Method == http.MethodGet {
					reads++
				}
				handler.ServeHTTP(w, r)
			})}
			out, code := e.run("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "branch", tc.branch, "exit", strconv.Itoa(tc.commandCode))...)...)
			if code != tc.wantCode || reads != 1 || attempts != len(clock.waits)+1 || !strings.Contains(out, "lease on run R1 expired at "+deadline.Format(time.RFC3339)) {
				t.Fatalf("exit %d, attempts %d, reads %d: %s", code, attempts, reads, out)
			}
			if tc.branch != "" && (!strings.Contains(out, "branch "+tc.branch+" was not submitted") || !strings.Contains(out, "claim slice I1.1 again")) {
				t.Fatal(out)
			}
			assertRunClosed(e, flow.CloseLeaseExpired, "")
			slice := e.board().Slices[0]
			if slice.Status != flow.SliceStalled || !slice.HoldsExecute || !slice.HoldsReview {
				t.Fatalf("unexpected slice: %+v", slice)
			}
		})
	}
}

const runChildBound = time.Minute

func runWithin(e *env, bound time.Duration, as string, args ...string) (string, int) {
	e.t.Helper()
	var out, errOut runOutputBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithDeps(context.Background(), append([]string{"--server", e.serverURL(), "--as", as}, args...), &out, &errOut, e.deps())
	}()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case code := <-done:
		return out.String() + errOut.String(), code
	case <-timer.C:
	}
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	phase := "the goroutine dump shows where it was blocked"
	if bytes.Contains(stacks, []byte("syscall.forkExec")) {
		phase = "os/exec was still inside fork/exec starting the runner child (blocked reading the exec status pipe), so the child had not run any code"
	}
	branches, _ := filepath.Glob(filepath.Join(e.dir, "metronome-run-*", "branch"))
	childRan := false
	for _, path := range branches {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			childRan = true
		}
	}
	e.t.Fatalf("`metronome run` did not return within %s: it was waiting for the runner child to start, exit and for the run to close; %s\nchild exit status: none observed, the run has not reported one\nchild wrote its branch file: %t\nstdout so far: %q\nstderr so far: %q\ngoroutines:\n%s",
		bound, phase, childRan, out.String(), errOut.String(), stacks)
	return "", 0
}

func TestRunCloseNeverRecovers(t *testing.T) {
	clock := newRunClock()
	start := clock.Now()
	e := newBriefEnvWithClock(t, clock)
	original := e.http.Transport.(handlerTransport)
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCloseRequest(r) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		original.h.ServeHTTP(w, r)
	})}
	t.Setenv("TMPDIR", e.dir)
	out, code := runWithin(e, runChildBound, "laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "branch", "metronome/I1.1")...)...)
	bound := flow.DefaultConfig().Lease + time.Minute
	if code != 1 || clock.Now().Sub(start) != bound || !strings.Contains(out, "lease on run R1 expired") || !strings.Contains(out, "branch metronome/I1.1 was not submitted") {
		t.Fatalf("%s, elapsed %s (want exit 1 after %s); output:\n%s", cli.DescribeChildExit(code), clock.Now().Sub(start), bound, out)
	}
	remaining, delay := bound, time.Second
	for _, waited := range clock.waits {
		if want := min(remaining, delay); waited != want {
			t.Fatalf("waited %s, want %s", waited, want)
		}
		remaining -= waited
		delay = min(2*delay, 30*time.Second)
	}
	if remaining != 0 {
		t.Fatalf("remaining time %s", remaining)
	}
	e.http.Transport = original
	e.ok("pat", "tick")
	assertRunClosed(e, flow.CloseLeaseExpired, "")
}

func TestRunCloseLostResponse(t *testing.T) {
	clock := newRunClock()
	e := newBriefEnvWithClock(t, clock)
	handler := e.http.Transport.(handlerTransport).h
	var ids []string
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCloseRequest(r) {
			ids = append(ids, r.Header.Get(api.HeaderRequestID))
			if len(ids) == 1 {
				response, err := (handlerTransport{handler}).RoundTrip(r)
				if err != nil || response.StatusCode != http.StatusOK {
					t.Fatalf("first close failed: %v, %v", response, err)
				}
				response.Body.Close()
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
		}
		handler.ServeHTTP(w, r)
	})}
	out, code := e.run("laptop", append([]string{"--request-id", "q1", "run", "--runner", "laptop", "--"}, helper(t, "branch", "metronome/I1.1")...)...)
	if code != 0 || !reflect.DeepEqual(ids, []string{"metronome-run-R1-close", "metronome-run-R1-close"}) || !strings.Contains(out, "submitted R1 on metronome/I1.1") {
		t.Fatalf("exit %d, IDs %v: %s", code, ids, out)
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func TestRunCloseDoesNotRetryInvalid(t *testing.T) {
	clock := newRunClock()
	e := newBriefEnvWithClock(t, clock)
	handler := e.http.Transport.(handlerTransport).h
	attempts := 0
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCloseRequest(r) {
			attempts++
			http.Error(w, `{"code":"invalid","message":"invalid branch"}`, http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	out, code := e.run("laptop", append([]string{"run", "--runner", "laptop", "--"}, helper(t, "branch", "metronome/I1.1")...)...)
	if code != 1 || attempts != 1 || len(clock.waits) != 0 || !strings.Contains(out, "invalid branch") {
		t.Fatalf("exit %d, attempts %d, waits %v: %s", code, attempts, clock.waits, out)
	}
}

func TestRunPlanningCloseGiveUpAndExpiryPreservePlan(t *testing.T) {
	const plan = `[{"title":"Export","repo":"acme/app"}]`
	for _, test := range []struct {
		name, plan        string
		expire, reachable bool
	}{{"give up", plan, false, false}, {"expire while unreachable", plan, true, false}, {"expired by service", plan, true, true}, {"recover decisions object", decisionPlan, true, true}, {"empty give up", "", false, false}} {
		t.Run(test.name, func(t *testing.T) {
			clock := newRunClock()
			e := newEnvWithClock(t, store.NewMemory(), clock)
			seedPlanning(e)
			t.Setenv("TMPDIR", e.dir)
			original := e.http.Transport.(handlerTransport)
			e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/runs/R1/propose" || r.URL.Path == "/v1/runs/R1/release" {
					if test.reachable {
						clock.advance(flow.DefaultConfig().Lease)
						original.h.ServeHTTP(w, r)
						return
					}
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				original.h.ServeHTTP(w, r)
			})}
			deps := e.deps()
			if !test.expire {
				deps.Wait = func(context.Context, time.Duration) error { return errors.New("stop retrying") }
			}
			var out bytes.Buffer
			args := append([]string{"--server", "http://example.com", "--as", "planner", "run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "plan", test.plan)...)
			code := cli.RunWithDeps(context.Background(), args, &out, &out, deps)
			if code != 1 || strings.Contains(out.String(), "metronome submit") || strings.Contains(out.String(), "claim slice") {
				t.Fatal(code, out.String())
			}
			copies, err := filepath.Glob(filepath.Join(e.dir, "metronome-plan-*.json"))
			if err != nil {
				t.Fatal(err)
			}
			if test.plan == "" {
				if len(copies) != 0 || !strings.Contains(out.String(), "metronome drop R1") {
					t.Fatal(copies, out.String())
				}
				return
			}
			if len(copies) != 1 {
				t.Fatal(copies, out.String())
			}
			data, err := os.ReadFile(copies[0])
			if err != nil || string(data) != test.plan {
				t.Fatal(string(data), err)
			}
			info, err := os.Stat(copies[0])
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal(info, err)
			}
			for _, want := range []string{"metronome next --stage plan --runner laptop --item I1", "metronome plan propose I1 --run NEW --slices " + copies[0]} {
				if !strings.Contains(out.String(), want) {
					t.Fatal(want, out.String())
				}
			}
			if !test.expire && !strings.Contains(out.String(), "metronome plan propose I1 --run R1 --slices "+copies[0]) {
				t.Fatal(out.String())
			}
			paths, err := filepath.Glob(filepath.Join(e.dir, "metronome-run-*"))
			if err != nil || len(paths) != 0 {
				t.Fatal(paths, err)
			}
			if test.plan == decisionPlan {
				e.http.Transport = original
				brief := decodeBrief(t, e.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1", "--json"))
				runID, ok := brief["claim"]["run_id"].(string)
				if !ok || runID == "" || runID == "R1" {
					t.Fatal(brief)
				}
				e.ok("planner", "plan", "propose", "I1", "--run", runID, "--slices", copies[0])
				if item := e.board().Items[0]; item.ProposalRun != runID || len(item.ProposalDecisions) != 2 || item.ProposalDecisions[1].Assumed != "CSV" {
					t.Fatal(item)
				}
			}
		})
	}
}

func TestRunPlanningCloseReplayAndUnauthorized(t *testing.T) {
	const plan = `[{"title":"Export","repo":"acme/app"}]`
	for _, test := range []struct {
		name, message, closedReason string
		attempts, reads, exit       int
		preserve                    bool
	}{
		{"lost response", "proposed plan for I1", flow.CloseProposed, 2, 0, 0, false},
		{"unticked expiry", "lease expired on R1", "", 1, 1, 1, true},
		{"replaced", "proposal could not be confirmed", "", 1, 1, 1, true},
		{"read fails", "proposal could not be confirmed", "", 1, 1, 1, true},
		{"concurrent run drop", "proposal could not be confirmed", flow.CloseReleased, 1, 1, 1, true},
		{"concurrent plan drop", "proposal could not be confirmed", flow.CloseSuperseded, 1, 1, 1, true},
		{"prior proposal", "already closed", flow.CloseProposed, 1, 1, 0, false},
		{"prior ask", "already closed", flow.CloseFlagged, 1, 1, 0, false},
		{"missing token", "did not return a run token", flow.CloseReleased, 0, 0, 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newRunClock()
			log := store.NewMemory()
			e := newEnvWithClock(t, log, clock)
			seedPlanning(e)
			t.Setenv("TMPDIR", e.dir)
			issuer := oidctest.New(t)
			personToken := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
			})
			person := "Bearer " + personToken
			t.Setenv("METRONOME_TOKEN", personToken)
			t.Setenv("METRONOME_RUN_TOKEN", "inherited-token")
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), log, clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
				Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
			}}})
			svc.Ready(eng, log)
			original := handlerTransport{svc}
			var claim flow.Result
			var proposeCount, readCount int
			var requestID string
			prior := func(req *http.Request, path string, body any, id, bearer string, result any) {
				t.Helper()
				client := api.Client{BaseURL: "http://127.0.0.1", Actor: "pat", ExplicitActor: true, HTTP: &http.Client{Transport: original}, Token: func(context.Context) (string, error) { return bearer, nil }}
				if err := client.Post(req.Context(), path, id, body, result); err != nil {
					t.Fatal(err)
				}
			}
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				auth := req.Header.Get("Authorization")
				switch req.URL.Path {
				case "/v1/plan/claims":
					if auth != person {
						t.Fatal("claim did not use person credentials")
					}
					resp, err := original.RoundTrip(req)
					if err != nil {
						return nil, err
					}
					if err := json.NewDecoder(resp.Body).Decode(&claim); err != nil || claim.RunToken == "" {
						t.Fatal("claim did not return a token", err)
					}
					_ = resp.Body.Close()
					shown := claim
					if test.name == "missing token" {
						shown.RunToken = ""
					}
					payload, err := json.Marshal(shown)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(payload)), int64(len(payload))
					return resp, nil
				case "/v1/runs/R1/propose":
					proposeCount++
					id := req.Header.Get(api.HeaderRequestID)
					if auth != "Bearer "+claim.RunToken || id == "" || (requestID != "" && requestID != id) {
						t.Fatal("proposal or retry did not use the fresh run token and stable request ID")
					}
					requestID = id
					switch test.name {
					case "lost response":
						if proposeCount == 1 {
							resp, err := original.RoundTrip(req)
							if err != nil || resp.StatusCode != http.StatusOK {
								t.Fatal("first proposal did not commit", err)
							}
							_ = resp.Body.Close()
							return nil, errors.New("lost response")
						}
					case "unticked expiry":
						clock.advance(flow.DefaultConfig().Lease)
					case "replaced", "read fails":
						var replacement flow.Result
						prior(req, "/v1/plan/claims", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, "claim", personToken, &replacement)
						if replacement.RunToken == "" || replacement.RunToken == claim.RunToken {
							t.Fatal("expected a replacement token")
						}
					case "concurrent run drop":
						prior(req, "/v1/runs/R1/release", struct{}{}, "drop", personToken, nil)
					case "concurrent plan drop":
						prior(req, "/v1/items/I1/plan/drop", struct{}{}, "drop", personToken, nil)
					case "prior proposal":
						prior(req, req.URL.Path, api.RunProposeRequest{ItemID: "I1", Slices: []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}}, "prior", claim.RunToken, nil)
					case "prior ask":
						prior(req, "/v1/runs/R1/flag", api.FlagRequest{Ask: flow.AskAnswer, Question: "CSV?"}, "prior", claim.RunToken, nil)
					}
				case "/v1/runs/R1":
					readCount++
					if auth != person {
						t.Fatal("reconciliation did not use person credentials")
					}
					if test.name == "read fails" {
						return nil, errors.New("read unavailable")
					}
				case "/v1/runs/R1/release":
					if auth != person {
						t.Fatal("drop did not use person credentials")
					}
				}
				return original.RoundTrip(req)
			})
			args := append([]string{"--server", "http://127.0.0.1", "--as", "pat", "--request-id", "claim", "run", "--stage", "plan", "--runner", "laptop", "--item", "I1", "--"}, helper(t, "plan", plan)...)
			var out bytes.Buffer
			code := cli.RunWithDeps(t.Context(), args, &out, &out, e.deps())
			if code != test.exit || proposeCount != test.attempts || readCount != test.reads || !strings.Contains(out.String(), test.message) {
				shown := out.String()
				for _, bearer := range []string{claim.RunToken, personToken} {
					if bearer != "" {
						shown = strings.ReplaceAll(shown, bearer, "[bearer]")
					}
				}
				t.Fatalf("%s proposals=%d reads=%d; expected exit %d, %d/%d and %q; output:\n%s", cli.DescribeChildExit(code), proposeCount, readCount, test.exit, test.attempts, test.reads, test.message, shown)
			}
			if strings.Contains(out.String(), claim.RunToken) || strings.Contains(out.String(), personToken) {
				t.Fatal("wrapper printed the bearer")
			}
			copies, err := filepath.Glob(filepath.Join(e.dir, "metronome-plan-*.json"))
			if err != nil || (test.preserve && len(copies) != 1) || (!test.preserve && len(copies) != 0) {
				t.Fatal("unexpected preserved-plan count", len(copies), err)
			}
			if test.preserve {
				data, readErr := os.ReadFile(copies[0])
				info, statErr := os.Stat(copies[0])
				if readErr != nil || statErr != nil || string(data) != plan || info.Mode().Perm() != 0600 || !strings.Contains(out.String(), "metronome plan propose I1 --run NEW --slices "+copies[0]) {
					t.Fatal("plan was not preserved privately with recovery instructions", readErr, statErr)
				}
			}
			client := api.Client{BaseURL: "http://127.0.0.1", Actor: "pat", HTTP: &http.Client{Transport: original}, Token: func(context.Context) (string, error) { return personToken, nil }}
			var run flow.Run
			if err := client.Get(t.Context(), "/v1/runs/R1", &run); err != nil || run.ClosedReason != test.closedReason {
				t.Fatal("unexpected run close reason", run.ClosedReason, err)
			}
			events, err := log.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var proposals, asks int
			for _, event := range events {
				if event.Type == flow.EvPlanProposed {
					proposals++
				}
				if event.Type == flow.EvFlagRaised {
					asks++
				}
			}
			wantProposals, wantAsks := 0, 0
			if test.closedReason == flow.CloseProposed {
				wantProposals, wantAsks = 1, 1
			}
			if test.closedReason == flow.CloseFlagged {
				wantAsks = 1
			}
			if proposals != wantProposals || asks != wantAsks {
				t.Fatal("unexpected proposal/ask counts", proposals, asks)
			}
			eng.View(func(s *flow.State) {
				if len(s.Slices) != 0 {
					t.Fatal("planning wrapper created slices")
				}
			})
			if test.name == "concurrent run drop" {
				var result flow.Result
				if err := client.Post(t.Context(), "/v1/plan/claims", "recovery", api.PlanClaimRequest{RunnerID: "laptop", ItemID: "I1"}, &result); err != nil {
					t.Fatal(err)
				}
				if fresh, ok := flow.PlanClaimFrom(result); !ok || fresh.RunID == run.ID {
					t.Fatal("dropped run did not allow a fresh claim")
				}
			}
		})
	}
}

func TestRunCloseUsesRenewedLease(t *testing.T) {
	clock := newRunClock()
	start := clock.Now()
	e := newBriefEnvWithClock(t, clock)
	handler := e.http.Transport.(handlerTransport).h
	recoverAt := start.Add(flow.DefaultConfig().Lease + 2*time.Minute)
	e.http.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCloseRequest(r) && clock.Now().Before(recoverAt) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	pathReady, pathRelease := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
	cmd := startRun(e, append([]string{"run", "--runner", "laptop", "--every", "20ms", "--"}, helper(t, "wait", pathReady, pathRelease, "branch", "metronome/I1.1")...)...)
	waitFor(t, func() bool { return fileExists(pathReady) })
	clock.advance(5 * time.Minute)
	waitFor(t, func() bool {
		for _, event := range runEvents(e) {
			if event.kind == flow.EvHeartbeat && event.data.LeaseUntil.After(recoverAt) {
				return true
			}
		}
		return false
	})
	if err := os.WriteFile(pathRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd.expectExit(t, 0)
	if clock.Now().Before(recoverAt) {
		t.Fatal("service recovered earlier than expected")
	}
	assertRunClosed(e, flow.CloseSubmitted, "metronome/I1.1")
}

func TestRunRefusedReworkSubmitDoesNotReportClosed(t *testing.T) {
	for _, fork := range []string{"", "example/app"} {
		for _, readFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("fork=%s/readFails=%t", fork, readFails), func(t *testing.T) {
				cfg := operatedConfig()
				if fork != "" {
					cfg.Forks = map[string]string{"acme/app": fork}
				}
				e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
				e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: intp(1)}, []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}})
				e.submittedBrief()
				client := api.Client{BaseURL: e.serverURL(), Actor: "github", HTTP: e.http}
				if err := client.Post(t.Context(), "/v1/github/pr-rework", "", api.GitHubRequest{SliceID: "I1.1", HeadSHA: "abc123", Reason: flow.ResumeConflictsWithBase}, nil); err != nil {
					t.Fatal(err)
				}
				original := e.http.Transport
				reads := 0
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && req.URL.Path == "/v1/runs/R2" {
						reads++
						if readFails {
							return nil, errors.New("run state unavailable")
						}
					}
					return original.RoundTrip(req)
				})
				prs := &recordingPR{}
				deps := e.deps()
				deps.GitHub, deps.PROpener = prs, prs
				var out bytes.Buffer
				args := as("laptop", "run", "--runner", "laptop", "--slice", "I1.1", "--open-pr", "--")
				code := cli.RunWithDeps(t.Context(), append(args, helper(t, "branch", "new-branch")...), &out, &out, deps)
				if code != 1 || !strings.Contains(out.String(), "rework must be submitted on the recorded PR branch") || strings.Contains(out.String(), "already closed") || strings.Contains(out.String(), "submitted R2 on") || reads != 1 {
					t.Fatalf("rejected submit reported success: exit=%d, reads=%d: %s", code, reads, out.String())
				}
				if !readFails && (!strings.Contains(out.String(), "run R2 remains open") || !strings.Contains(out.String(), "renewal has stopped") || !strings.Contains(out.String(), "metronome drop R2")) {
					t.Fatalf("missing active-claim recovery: %s", out.String())
				}
				if prs.reads != 0 || prs.defaults != 0 || prs.creates != 0 {
					t.Fatalf("PR opening followed a rejected submit: %+v", prs)
				}
				board := e.board()
				if len(board.Runs) != 1 || board.Runs[0].ID != "R2" || board.Runs[0].Closed || board.Slices[0].Status != flow.SliceRunning || board.Slices[0].Branch != "metronome/I1.1" {
					t.Fatalf("refusal altered active claim: %+v", board)
				}
				// The original claim can still submit correctly; it was never closed by the refusal.
				e.http.Transport = original
				e.ok("laptop", "submit", "R2", "--branch", "metronome/I1.1")
				if sl := e.board().Slices[0]; sl.Status != flow.SliceSubmitted || sl.Branch != "metronome/I1.1" || len(e.board().Runs) != 0 {
					t.Fatalf("could not recover rejected submission: %+v", sl)
				}
			})
		}
	}
}

func TestHelperProcessesInheritRaceExitOptions(t *testing.T) {
	command := exec.CommandContext(t.Context(), os.Args[0], "race-options")
	command.Env = append(os.Environ(), "METRONOME_TEST_HELPER=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(output))
	}
	options := strings.Fields(string(output))
	if len(options) == 0 || options[len(options)-1] != "atexit_sleep_ms=0" {
		t.Fatalf("helper retains race detector exit sleep: %q", output)
	}
	if strings.TrimSpace(string(output)) != strings.TrimSpace(os.Getenv("GORACE")) {
		t.Fatalf("helper lost configured race options: %q", output)
	}
}
