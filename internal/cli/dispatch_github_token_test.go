package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/store"
)

func dispatchAppFixture(t *testing.T, failOwner string) (*app, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			id := "1"
			if strings.Contains(r.URL.Path, "example/") {
				id = "2"
			}
			fmt.Fprintf(w, `{"id":%s}`, id)
			return
		}
		n := posts.Add(1)
		owner := "acme"
		if strings.Contains(r.URL.Path, "/2/") {
			owner = "example"
		}
		if owner == failOwner {
			w.WriteHeader(422)
			fmt.Fprint(w, `{"secret":"do-not-echo-response"}`)
			return
		}
		var body struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid request")
		}
		repos := []map[string]string{}
		for _, repo := range body.Repositories {
			repos = append(repos, map[string]string{"full_name": owner + "/" + repo})
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("opaque-invocation-secret-%d", n), "expires_at": time.Now().Add(time.Hour), "permissions": body.Permissions, "repository_selection": "selected", "repositories": repos})
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"METRONOME_GITHUB_APP_ID": "123", "METRONOME_GITHUB_API_URL": server.URL, "METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	source, err := githubapp.Load(func(name string) string { return vars[name] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := &appAuth{source: source}
	auth.once.Do(func() {})
	return &app{auth: auth, dispatchSecrets: &dispatchSecrets{}, out: io.Discard, errOut: io.Discard, wait: func(context.Context, time.Duration) error { return nil }}, &posts
}

func envValue(env []string, name string) string {
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if key == name {
			return value
		}
	}
	return ""
}

func TestDispatchTokenEnvironment(t *testing.T) {
	policy := &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
	b := brief{Brief: api.Brief{Slice: api.BriefSlice{Repo: "Acme/app", PushRepo: "ACME/fork"}}}
	a, posts := dispatchAppFixture(t, "")
	base := []string{"GH_TOKEN=ambient", "GITHUB_TOKEN=ambient", "GH_ENTERPRISE_TOKEN=ambient", "GITHUB_ENTERPRISE_TOKEN=ambient", "METRONOME_GITHUB_TOKEN=stale", "METRONOME_GITHUB_TOKEN_ERROR=stale", "METRONOME_GITHUB_API_URL=https://stale.example.com", "KEEP=value"}
	env := a.dispatchTokenEnv(t.Context(), b, policy, base)
	first := envValue(env, "METRONOME_GITHUB_TOKEN")
	if first == "" || envValue(env, "GH_TOKEN") != "" || envValue(env, "METRONOME_GITHUB_TOKEN_ERROR") != "" || envValue(env, "KEEP") != "value" || envValue(env, "METRONOME_GITHUB_API_URL") == "https://stale.example.com" || posts.Load() != 1 {
		t.Fatal("incorrect opt-in environment")
	}
	again := a.dispatchTokenEnv(t.Context(), b, policy, base)
	if envValue(again, "METRONOME_GITHUB_TOKEN") == first || posts.Load() != 2 {
		t.Fatal("invocation reused a token")
	}
	if envValue(a.dispatchTokenEnv(t.Context(), b, nil, base), "GH_TOKEN") != "ambient" {
		t.Fatal("ambient token behavior changed")
	}
	for _, bad := range []brief{{}, {Brief: api.Brief{Slice: api.BriefSlice{Repo: "acme/app", PushRepo: "error/app"}}}, {Brief: api.Brief{Slice: api.BriefSlice{Repo: "invalid"}}}} {
		before := posts.Load()
		failed := a.dispatchTokenEnv(t.Context(), bad, policy, base)
		if envValue(failed, "METRONOME_GITHUB_TOKEN_ERROR") == "" || posts.Load() != before || envValue(failed, "METRONOME_GITHUB_TOKEN") != "" {
			t.Fatal("preflight minted or delivered a token")
		}
	}
	b.Slice.PushRepo = "example/app"
	env = a.dispatchTokenEnv(t.Context(), b, policy, base)
	if envValue(env, "METRONOME_GITHUB_TOKEN_ACME") == "" || envValue(env, "METRONOME_GITHUB_TOKEN_EXAMPLE") == "" || envValue(env, "METRONOME_GITHUB_TOKEN") != "" {
		t.Fatal("multi-owner environment")
	}
	a, posts = dispatchAppFixture(t, "example")
	env = a.dispatchTokenEnv(t.Context(), b, policy, base)
	if posts.Load() != 2 || envValue(env, "METRONOME_GITHUB_TOKEN_ERROR") == "" || strings.Contains(strings.Join(env, "\n"), "opaque-invocation-secret") || strings.Contains(strings.Join(env, "\n"), "do-not-echo-response") {
		t.Fatal("partial mint escaped atomic delivery")
	}
}

func TestDispatchRepositoryExtraction(t *testing.T) {
	plan := api.PlanningBrief{Workstream: api.PlanningWorkstream{Repos: []string{"acme/one"}, KnownRepos: []string{"example/unrelated"}}, Item: api.PlanningItem{Slices: []flow.SliceSpec{{Repo: "acme/two"}}, EarlierPRs: []flow.PRObservation{{Ref: "example/three#7"}}}}
	b := brief{Brief: api.Brief{Plan: &plan}}
	if got := dispatchRepositories(b); !reflect.DeepEqual(got, []string{"acme/one", "acme/two", "example/three"}) {
		t.Fatal(got)
	}
	b = brief{Brief: api.Brief{Release: &api.ReleaseBrief{PRs: []api.ReleasePR{{Repo: "acme/one"}, {Repo: "example/two"}}}}}
	if !slices.Equal(dispatchRepositories(b), []string{"acme/one", "example/two"}) {
		t.Fatal("release scope")
	}
}

func TestDispatchPollFreshTokensAndResumedContext(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprint(resumed), func(t *testing.T) {
			a, posts := dispatchAppFixture(t, "")
			b := brief{Brief: api.Brief{Slice: api.BriefSlice{Repo: "acme/app"}}, resumed: resumed}
			policy := &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
			ctx := context.WithValue(t.Context(), dispatchInvocationKey{}, dispatchInvocation{brief: b, token: policy})
			base := []string{"PATH=" + os.Getenv("PATH")}
			submit := a.invocationEnv(ctx, base)
			if envValue(submit, "METRONOME_GITHUB_TOKEN") == "" {
				t.Fatal("submit has no token")
			}
			script := `test "$METRONOME_GITHUB_TOKEN" != opaque-invocation-secret-1 || exit 4
if test "$METRONOME_GITHUB_TOKEN" = opaque-invocation-secret-2; then printf running; else printf succeeded; fi`
			result := a.pollRemote(ctx, remoteTask{Task: "task", Status: []string{"sh", "-ec", script}}, base, time.Second, resumed)
			if !result.succeeded || posts.Load() != 3 {
				t.Fatal("status polling failed to mint afresh", result, posts.Load())
			}
		})
	}
}

func TestDispatchSecretOutputAndArtifacts(t *testing.T) {
	a, _ := dispatchAppFixture(t, "")
	secret := "opaque-invocation-secret-1"
	a.dispatchSecrets.remember(secret)
	for split := 0; split <= len(secret); split++ {
		var out bytes.Buffer
		w := &runTokenOutput{out: &out, tokens: a.dispatchSecrets.snapshot(), redact: a.redact}
		_, _ = w.Write([]byte("before " + secret[:split]))
		_, _ = w.Write([]byte(secret[split:] + " after"))
		_ = w.flush()
		if strings.Contains(out.String(), secret) || !strings.Contains(out.String(), "before ") || !strings.Contains(out.String(), " after") {
			t.Fatal("stream leaked secret", split)
		}
	}
	tail := &stderrTail{unsafe: a.unsafeArtifact}
	_, _ = tail.Write([]byte("failed " + secret[:8]))
	_, _ = tail.Write([]byte(secret[8:]))
	if tail.finish() != "" {
		t.Fatal("health tail leaked secret")
	}
	for _, escaped := range []bool{false, true} {
		value := secret
		if escaped {
			value = strings.ReplaceAll(value, "o", `\u006f`)
		}
		for _, tc := range []struct {
			name, data string
			read       func(string) error
		}{
			{"plan", `[{"repo":"acme/app","title":"` + value + `"}]`, func(p string) error { _, err := readPlan(p, a.unsafeArtifact); return err }},
			{"release", `{"outcome":"released","summary":"` + value + `"}`, func(p string) error { _, err := readReleaseReport(p, a.unsafeArtifact); return err }},
			{"replies", `[{"note":"` + value + `"}]`, func(p string) error { _, err := readReplies(p, a.unsafeArtifact); return err }},
		} {
			path := filepath.Join(t.TempDir(), tc.name)
			if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := tc.read(path); err == nil || strings.Contains(err.Error(), secret) {
				t.Fatal("unsafe artifact accepted", tc.name, escaped)
			}
			if tc.name == "plan" && a.copyPlan(path) != "" {
				t.Fatal("unsafe plan preserved")
			}
		}
	}
	task := remoteTask{Task: "safe", Status: []string{"sh", "-c", `printf 'failed ` + secret + `'`}}
	if _, reason, err := a.remoteStatus(t.Context(), task, nil, false); err != nil || strings.Contains(reason, secret) {
		t.Fatal("secret-bearing remote status leaked")
	}
}

func TestDispatchChildReceivesTokenAndRefusesArtifacts(t *testing.T) {
	const sourceName = "EXAMPLE_SOURCE"
	const sourceSecret = "example-source-sentinel"
	t.Setenv(sourceName, sourceSecret)
	for _, artifact := range []string{"branch", "replies", "none"} {
		t.Run(artifact, func(t *testing.T) {
			engine := diagnosticEngine(t, time.Now, true)
			a, posts := dispatchAppFixture(t, "")
			a.startup = &serveStartup{snapshot: secretenv.Snapshot{Entries: map[string]secretenv.Entry{
				sourceName: {Set: true, Value: sourceSecret},
			}}}
			a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
			a.now = time.Now
			a.wait = waitDelay
			var output bytes.Buffer
			a.out, a.errOut = &output, &output
			b, err := a.claimWork(t.Context(), "execute", "example", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			options := runOptions{runner: "example", every: time.Minute, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `
   test -n "$METRONOME_GITHUB_TOKEN"
   test -z "${EXAMPLE_SOURCE+x}"
   test -z "${GH_TOKEN-}"
   ! cat "$METRONOME_BRIEF" | grep -F "$METRONOME_GITHUB_TOKEN"
   printf '%s\n' "$METRONOME_GITHUB_TOKEN"
   printf '%s\n' "$METRONOME_GITHUB_TOKEN" >&2
   case "$1" in
    branch) printf '%s' "$METRONOME_GITHUB_TOKEN" > "$METRONOME_BRANCH_FILE";;
    replies) printf safe/branch > "$METRONOME_BRANCH_FILE"; printf '[{"note":"%s"}]' "$METRONOME_GITHUB_TOKEN" > "$METRONOME_REPLIES_FILE";;
    none) printf safe/branch > "$METRONOME_BRANCH_FILE";;
   esac`, "sh", artifact}}
			result := a.dispatchChild(t.Context(), b, options)
			if posts.Load() != 1 || strings.Contains(output.String(), "opaque-invocation-secret") {
				t.Fatal("child token delivery or output redaction failed", output.String())
			}
			if artifact == "none" && result.err != nil {
				t.Fatal(result.err)
			}
			var events []flow.Event
			if err := a.client.Get(t.Context(), "/v1/events", &events); err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if strings.Contains(string(event.Data), "opaque-invocation-secret") {
					t.Fatal("secret persisted")
				}
				if artifact != "none" && event.Type == flow.EvRunClosed && strings.Contains(string(event.Data), `"reason":"submitted"`) {
					t.Fatal("credential-bearing artifact submitted")
				}
			}
		})
	}
}

func TestDispatchResumesWithFreshScopedToken(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	a, posts := dispatchAppFixture(t, "")
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
	a.now = time.Now
	a.wait = waitDelay
	b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	policy := &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
	if envValue(a.dispatchTokenEnv(ctx, b, policy, nil), "METRONOME_GITHUB_TOKEN") == "" {
		t.Fatal("missing submit token")
	}
	status := []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"; test -z "${METRONOME_RUN_TOKEN-}"; printf safe/branch > "$METRONOME_BRANCH_FILE"; printf succeeded`}
	if _, err := engine.RecordRemoteTask(ctx, "pat", "", b.Claim.RunID, "T1", status); err != nil {
		t.Fatal(err)
	}
	records := engine.RecoverableRuns(*flow.DispatcherFrom(ctx), "pat", "execute", time.Now())
	if len(records) != 1 {
		t.Fatal("missing recoverable run")
	}
	options := runOptions{runner: "example", every: time.Minute, poll: time.Millisecond, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}}
	result := a.dispatchRun(ctx, b.Claim.RunID, func(child *app) (runResult, error) { return child.resumeClaim(ctx, records[0], options) })
	if result.err != nil || posts.Load() != 2 || result.reason != flow.CloseSubmitted {
		t.Fatal("resume did not mint for status", result, posts.Load())
	}
}

func TestDispatchMintDoesNotBlockRenewal(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, _ := dispatchAppFixture(t, "")
	heartbeat := make(chan struct{})
	var once sync.Once
	local := api.LocalHTTP(api.Handler(engine))
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: &http.Client{Transport: closeSignalTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			once.Do(func() { close(heartbeat) })
		}
		return local.Transport.RoundTrip(req)
	})}}
	a.auth.source.HTTP.Transport = closeSignalTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			select {
			case <-heartbeat:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	a.now = time.Now
	a.wait = waitDelay
	b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{runner: "example", every: time.Millisecond, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"; printf safe/branch > "$METRONOME_BRANCH_FILE"`}}
	result := a.dispatchChild(ctx, b, options)
	if result.err != nil || result.reason != flow.CloseSubmitted {
		t.Fatal("minting blocked renewal", result)
	}
	select {
	case <-heartbeat:
	default:
		t.Fatal("mint completed without a heartbeat")
	}
}

func TestDispatchRemoteSubmitAndPollMintSeparately(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	a, posts := dispatchAppFixture(t, "")
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
	a.now = time.Now
	a.wait = waitDelay
	var log bytes.Buffer
	a.out, a.errOut = &log, &log
	b, err := a.claimWork(t.Context(), "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	status := []string{"sh", "-ec", `printf '%s\n' "$METRONOME_GITHUB_TOKEN" >&2
 case ${METRONOME_GITHUB_TOKEN##*-} in 2) printf running;; 3) printf safe/branch > "$METRONOME_BRANCH_FILE"; printf succeeded;; *) exit 7;; esac`}
	task, err := json.Marshal(remoteTask{Task: "T1", Status: status})
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{runner: "example", every: time.Minute, poll: time.Millisecond, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `test "${METRONOME_GITHUB_TOKEN##*-}" = 1; printf '%s\n' "$METRONOME_GITHUB_TOKEN" >&2; printf '%s' "$1"`, "sh", string(task)}}
	result := a.dispatchChild(t.Context(), b, options)
	if result.err != nil || result.reason != flow.CloseSubmitted || posts.Load() != 3 {
		t.Fatal("remote invocations did not mint separately", result, posts.Load(), log.String())
	}
	if strings.Contains(log.String(), "opaque-invocation-secret") {
		t.Fatal("remote output leaked a token")
	}
}

func TestDispatchUnsafeSummaryCannotOpenPR(t *testing.T) {
	a, _ := dispatchAppFixture(t, "")
	secret := "opaque-dispatch-summary-secret"
	a.dispatchSecrets.remember(secret)
	dir := t.TempDir()
	path := filepath.Join(dir, "summary")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxPRSummary+1)+secret), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	result := runResult{branch: "safe/branch", wrapperErr: validateRunArtifacts(brief{}, filepath.Join(dir, "branch"), "", a)}
	var runErr error
	a.finishRunPR(t.Context(), brief{}, runOptions{openPR: true}, runFiles{summary: file}, &result, &runErr)
	if runErr == nil || !errors.Is(result.wrapperErr, errArtifactCredential) {
		t.Fatal("unsafe summary could open a PR")
	}
}

func TestDispatcherTokenAndLogin(t *testing.T) {
	explicit, empty := "another-runner", ""
	for _, tc := range []struct {
		name  string
		login *string
		want  string
	}{
		{name: "inherited", want: "example-runner"},
		{name: "explicit", login: &explicit, want: "another-runner"},
		{name: "cleared", login: &empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("METRONOME_GITHUB_LOGIN", "example-runner")
			t.Setenv("GH_TOKEN", "ambient-credential")
			engine := diagnosticEngine(t, time.Now, true)
			a, posts := dispatchAppFixture(t, "")
			a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
			a.now, a.wait = time.Now, waitDelay
			d := instance.DefaultDispatcher()
			d.Runner = "example"
			d.GitHubLogin = tc.login
			d.GitHubToken = &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
			d.Command = []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"; test -z "${GH_TOKEN-}"; printf safe/branch > "$METRONOME_BRANCH_FILE"`}
			options := dispatcherOptions(d, "default")
			if options.githubLogin != tc.want || options.githubToken != d.GitHubToken {
				t.Fatal("dispatcher lost token policy or login selection")
			}
			b, err := a.claimWork(t.Context(), options.stage, options.runner, "", options.workstream, "", options.assigned, options.githubLogin)
			if err != nil {
				t.Fatal(err)
			}
			var run flow.Run
			if err := a.client.Get(t.Context(), "/v1/runs/"+b.Claim.RunID, &run); err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want, _ = flow.NormalizeGitHubLogin(b.Claim.RunAs)
			}
			if run.GitHubLogin != want {
				t.Fatalf("claim login = %q, want %q", run.GitHubLogin, want)
			}
			result := a.dispatchChild(t.Context(), b, options)
			if result.err != nil || result.reason != flow.CloseSubmitted || posts.Load() != 1 {
				t.Fatal("scoped child did not submit", result, posts.Load())
			}
		})
	}
}

func TestDispatchMintFailureStillRunsChild(t *testing.T) {
	for _, failure := range []string{"missing App", "not installed", "invalid grant", "422", "500", "transport timeout", "empty scope", "ERROR collision", "partial mint"} {
		t.Run(failure, func(t *testing.T) {
			for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "METRONOME_GITHUB_TOKEN", "METRONOME_GITHUB_TOKEN_EXAMPLE"} {
				t.Setenv(name, "ambient-secret-value")
			}
			engine := diagnosticEngine(t, time.Now, true)
			failOwner := ""
			if failure == "partial mint" {
				failOwner = "example"
			}
			a, posts := dispatchAppFixture(t, failOwner)
			a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
			a.now, a.wait = time.Now, waitDelay
			a.auth.source.Wait = func(context.Context, time.Duration) error { return nil }
			var attempts atomic.Int32
			transport := http.DefaultTransport
			a.auth.source.HTTP.Transport = closeSignalTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					attempts.Add(1)
				}
				status := 0
				switch failure {
				case "not installed":
					status = http.StatusNotFound
				case "invalid grant":
					if r.Method == http.MethodPost {
						status = http.StatusCreated
					}
				case "422":
					if r.Method == http.MethodPost {
						status = http.StatusUnprocessableEntity
					}
				case "500":
					if r.Method == http.MethodPost {
						status = http.StatusInternalServerError
					}
				case "transport timeout":
					if r.Method == http.MethodPost {
						return nil, context.DeadlineExceeded
					}
				}
				if status != 0 {
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"token":"do-not-echo-response"}`)), Request: r}, nil
				}
				return transport.RoundTrip(r)
			})
			if failure == "missing App" {
				a.auth = nil
			}
			var output bytes.Buffer
			a.out, a.errOut = &output, &output
			b, err := a.claimWork(t.Context(), "execute", "example", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			switch failure {
			case "empty scope":
				b.Slice.Repo, b.Slice.PushRepo = "", ""
			case "ERROR collision":
				b.Slice.PushRepo = "error/app"
			case "partial mint":
				b.Slice.PushRepo = "example/app"
			}
			options := runOptions{runner: "example", every: time.Minute, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `
 test -n "$METRONOME_GITHUB_TOKEN_ERROR"
 test "$(env | grep -c '^METRONOME_GITHUB_TOKEN')" = 1
 test -z "${GH_TOKEN-}${GITHUB_TOKEN-}${GH_ENTERPRISE_TOKEN-}${GITHUB_ENTERPRISE_TOKEN-}"
 test "$(printf '%s' "$METRONOME_GITHUB_TOKEN_ERROR" | wc -l)" -eq 0
 printf 'child ran after mint failure\n'
 printf safe/branch > "$METRONOME_BRANCH_FILE"`}}
			result := a.dispatchChild(t.Context(), b, options)
			if result.err != nil || result.reason != flow.CloseSubmitted || !strings.Contains(output.String(), "child ran after mint failure") {
				t.Fatal("mint failure prevented child completion", result, output.String())
			}
			if strings.Contains(output.String(), "do-not-echo-response") || strings.Contains(output.String(), "opaque-invocation-secret") || strings.Contains(output.String(), "ambient-secret-value") {
				t.Fatal("mint failure disclosed secret material")
			}
			want := int32(0)
			switch failure {
			case "invalid grant", "422":
				want = 1
			case "500", "transport timeout", "partial mint":
				want = 2
			}
			if attempts.Load() != want || (failure == "partial mint" && posts.Load() != 2) {
				t.Fatal("unexpected mint request count", attempts.Load())
			}
			if failure == "partial mint" && !a.auth.source.Holds([]byte("opaque-invocation-secret-1")) {
				t.Fatal("partially minted token lost redaction protection")
			}
		})
	}
}

func TestDispatchExpiredTokensRemainProtected(t *testing.T) {
	a, _ := dispatchAppFixture(t, "")
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(diagnosticEngine(t, time.Now, true)))}
	var output bytes.Buffer
	a.out, a.errOut = &output, &output
	policy := &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
	b := brief{Brief: api.Brief{Slice: api.BriefSlice{Repo: "acme/app"}}}
	result := a.dispatchRun(t.Context(), "R1", func(child *app) (runResult, error) {
		child.dispatchSecrets = &dispatchSecrets{}
		first := child.dispatchTokenEnv(t.Context(), b, policy, nil)
		old := envValue(first, "METRONOME_GITHUB_TOKEN")
		if old == "" {
			t.Fatal("missing first token")
		}
		child.auth.source.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
		transport := child.auth.source.HTTP.Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		child.auth.source.HTTP.Transport = closeSignalTransport(func(r *http.Request) (*http.Response, error) {
			response, err := transport.RoundTrip(r)
			if err != nil || r.Method != http.MethodPost {
				return response, err
			}
			defer response.Body.Close()
			var grant map[string]any
			if err := json.NewDecoder(response.Body).Decode(&grant); err != nil {
				return nil, err
			}
			grant["expires_at"] = time.Now().Add(3 * time.Hour)
			data, err := json.Marshal(grant)
			response.Body = io.NopCloser(bytes.NewReader(data))
			return response, err
		})
		second := child.dispatchTokenEnv(t.Context(), b, policy, nil)
		if envValue(second, "METRONOME_GITHUB_TOKEN") == "" || child.auth.source.Holds([]byte(old)) {
			t.Fatal("second mint did not prune expired source token")
		}
		fmt.Fprintln(child.errOut, old)
		tail := &stderrTail{unsafe: child.unsafeArtifact}
		_, _ = tail.Write([]byte(old))
		if tail.finish() != "" || !child.unsafeArtifact(old) {
			t.Fatal("expired run secret lost diagnostic or artifact protection")
		}
		var out bytes.Buffer
		stream := &runTokenOutput{out: &out, tokens: child.dispatchSecrets.snapshot(), redact: child.redact}
		_, _ = stream.Write([]byte(old[:8]))
		_, _ = stream.Write([]byte(old[8:]))
		_ = stream.flush()
		if strings.Contains(out.String(), old) {
			t.Fatal("expired run secret leaked through split output")
		}
		return runResult{leftOpen: true}, nil
	})
	if !result.leftOpen || strings.Contains(output.String(), "opaque-invocation-secret") {
		t.Fatal("dispatcher wrapper lost run-local redaction")
	}
}

func TestDispatchSlowStatusMintKeepsRenewing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	engine := diagnosticEngine(t, time.Now, true)
	a, posts := dispatchAppFixture(t, "")
	var statusMinting atomic.Bool
	var attempts atomic.Int32
	heartbeat := make(chan struct{})
	var once sync.Once
	local := api.LocalHTTP(api.Handler(engine))
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: &http.Client{Transport: closeSignalTransport(func(r *http.Request) (*http.Response, error) {
		if statusMinting.Load() && strings.HasSuffix(r.URL.Path, "/heartbeat") {
			once.Do(func() { close(heartbeat) })
		}
		return local.Transport.RoundTrip(r)
	})}}
	a.auth.source.HTTP.Transport = closeSignalTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && attempts.Add(1) > 1 {
			statusMinting.Store(true)
			select {
			case <-heartbeat:
				return nil, context.DeadlineExceeded
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	a.auth.source.Wait = func(context.Context, time.Duration) error { return nil }
	a.now, a.wait = time.Now, waitDelay
	b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	status := []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN_ERROR"; test -z "${METRONOME_GITHUB_TOKEN-}"; printf safe/branch > "$METRONOME_BRANCH_FILE"; printf succeeded`}
	task, err := json.Marshal(remoteTask{Task: "T1", Status: status})
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{runner: "example", every: time.Millisecond, poll: time.Millisecond, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"; printf '%s' "$1"`, "sh", string(task)}}
	result := a.dispatchChild(ctx, b, options)
	if result.err != nil || result.reason != flow.CloseSubmitted || attempts.Load() != 3 || posts.Load() != 1 || ctx.Err() != nil {
		t.Fatal("slow status mint blocked renewal or exceeded retry budget", result, attempts.Load())
	}
	select {
	case <-heartbeat:
	default:
		t.Fatal("no heartbeat during status mint")
	}
}

func TestDispatchRestartProtectsEarlierOpaqueTokens(t *testing.T) {
	for _, origin := range []string{"submit", "status"} {
		for _, scenario := range []struct{ artifact, failMint, removePolicy bool }{{}, {artifact: true}, {failMint: true}, {artifact: true, failMint: true}, {removePolicy: true}, {artifact: true, removePolicy: true}} {
			artifact, failMint := scenario.artifact, scenario.failMint
			t.Run(fmt.Sprintf("%s/branch=%t/mint_failure=%t/policy_removed=%t", origin, artifact, failMint, scenario.removePolicy), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.db")
				disk, err := store.OpenSQLite(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				seed := diagnosticEngine(t, time.Now, true)
				if _, err := disk.Append(t.Context(), seed.EventsAfter(0, 1000)); err != nil {
					t.Fatal(err)
				}
				engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), disk, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
				lifetime, stop := context.WithCancel(t.Context())
				defer stop()
				ctx := flow.WithDispatcher(withServiceLifetime(lifetime), ref)
				oldPath := filepath.Join(t.TempDir(), "private-injection")
				resumePath := filepath.Join(t.TempDir(), "platform-resumed")
				a, _ := dispatchAppFixture(t, "")
				a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
				a.now = time.Now
				polls := 0
				a.wait = func(context.Context, time.Duration) error {
					polls++
					if origin == "status" && polls == 1 {
						return nil
					}
					stop()
					return context.Canceled
				}
				b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
				if err != nil {
					t.Fatal(err)
				}
				script := `if test ! -f "$2"; then printf '%s' "$METRONOME_GITHUB_TOKEN" > "$1"; printf running; exit; fi
 value=$(cat "$1"); printf 'before %s after\n' "$value" >&2
 if test "$3" = true; then printf '%s' "$value" > "$METRONOME_BRANCH_FILE"; else printf safe/branch > "$METRONOME_BRANCH_FILE"; fi
 printf succeeded`
				status := []string{"sh", "-ec", script, "sh", oldPath, resumePath, fmt.Sprint(artifact)}
				payload, err := json.Marshal(remoteTask{Task: "T1", Status: status, Resumable: json.RawMessage("true")})
				if err != nil {
					t.Fatal(err)
				}
				options := runOptions{runner: "example", every: time.Minute, poll: time.Millisecond, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `printf '%s' "$METRONOME_GITHUB_TOKEN" > "$1"; printf '%s' "$2"`, "sh", oldPath, string(payload)}}
				first := a.dispatchChild(ctx, b, options)
				if !first.leftOpen {
					t.Fatal("original run was not left recoverable", first)
				}
				old, err := os.ReadFile(oldPath)
				if err != nil || len(old) == 0 {
					t.Fatal("missing private injection fixture", err)
				}
				if err := disk.Close(); err != nil {
					t.Fatal(err)
				}
				disk, err = store.OpenSQLite(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				defer disk.Close()
				engine, err = flow.NewEngine(t.Context(), flow.DefaultConfig(), disk, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				records := engine.RecoverableRuns(ref, "pat", "execute", time.Now())
				if len(records) != 1 {
					t.Fatal("run did not survive SQLite restart")
				}
				if err := os.WriteFile(resumePath, nil, 0600); err != nil {
					t.Fatal(err)
				}
				failOwner := ""
				if failMint {
					failOwner = "acme"
				}
				fresh, posts := dispatchAppFixture(t, failOwner)
				fresh.auth.source.HTTP.Transport = closeSignalTransport(func(r *http.Request) (*http.Response, error) {
					response, err := http.DefaultTransport.RoundTrip(r)
					if err != nil || r.Method != http.MethodPost {
						return response, err
					}
					defer response.Body.Close()
					var grant map[string]any
					if err := json.NewDecoder(response.Body).Decode(&grant); err != nil {
						return nil, err
					}
					grant["token"] = "fresh-after-restart-secret"
					data, err := json.Marshal(grant)
					response.Body = io.NopCloser(bytes.NewReader(data))
					return response, err
				})
				fresh.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
				fresh.now, fresh.wait = time.Now, waitDelay
				var output bytes.Buffer
				fresh.out, fresh.errOut = &output, &output
				recoveredOptions := options
				if scenario.removePolicy {
					recoveredOptions.githubToken = nil
				}
				recoveredCtx := flow.WithDispatcher(t.Context(), ref)
				result := fresh.dispatchRun(recoveredCtx, b.Claim.RunID, func(child *app) (runResult, error) {
					return child.resumeClaim(recoveredCtx, records[0], recoveredOptions)
				})
				expectedPosts := int32(1)
				if scenario.removePolicy {
					expectedPosts = 0
				}
				if posts.Load() != expectedPosts {
					t.Error("resume did not mint a fresh status token")
				}
				if !artifact && result.err != nil {
					t.Error("safe control did not complete", result.err)
				}
				want := flow.CloseSubmitted
				if artifact {
					want = flow.CloseReleased
				}
				if result.reason != want {
					t.Error("earlier opaque credential was accepted as an artifact", result.reason)
				}
				if bytes.Contains(output.Bytes(), old) {
					t.Error("earlier opaque credential leaked through restarted output")
				}
				var board any
				if err := fresh.client.Get(t.Context(), "/v1/board", &board); err != nil {
					t.Fatal(err)
				}
				boardData, _ := json.Marshal(board)
				if bytes.Contains(boardData, old) {
					t.Error("earlier opaque credential exposed in public board")
				}
				var publicEvents []flow.Event
				if err := fresh.client.Get(t.Context(), "/v1/events", &publicEvents); err != nil {
					t.Fatal(err)
				}
				publicData, _ := json.Marshal(publicEvents)
				if bytes.Contains(publicData, old) {
					t.Error("earlier opaque credential exposed in public events")
				}
				for _, event := range engine.EventsAfter(0, 1000) {
					if bytes.Contains(event.Data, old) {
						t.Error("earlier opaque credential persisted in tracker events")
						break
					}
				}
				for _, name := range []string{path, path + "-wal"} {
					data, err := os.ReadFile(name)
					if err == nil && bytes.Contains(data, old) {
						t.Error("earlier opaque credential persisted in SQLite")
					}
				}
			})
		}
	}
}

func TestRecoveredDispatchFingerprintStreamsAndArtifacts(t *testing.T) {
	short := "opaque-earlier-credential"
	long := short + "-overlapping"
	secrets := &dispatchSecrets{}
	for _, token := range []string{short, long} {
		secrets.addFingerprint(dispatchFingerprint(token))
	}
	a := &app{dispatchSecrets: secrets, envSecrets: []string{}}
	for _, token := range []string{short, long} {
		for split := 0; split <= len(token); split++ {
			var out bytes.Buffer
			writer := &runTokenOutput{out: &out, redact: a.redact, holdback: secrets.maxLength() - 1, boundary: secrets.safeBoundary}
			_, _ = writer.Write([]byte("before " + token[:split]))
			_, _ = writer.Write([]byte(token[split:] + " after"))
			if err := writer.flush(); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), short) || strings.Contains(out.String(), "-overlapping") || !strings.Contains(out.String(), "before ") || !strings.Contains(out.String(), " after") {
				t.Fatal("recovered stream protection failed", split)
			}
		}
		escaped := strings.ReplaceAll(token, "o", `\u006f`)
		if err := checkArtifact([]byte(`{"note":"`+escaped+`"}`), a.unsafeArtifact); !errors.Is(err, errArtifactCredential) {
			t.Fatal("escaped earlier credential accepted")
		}
	}
}

func TestDispatchFingerprintPersistenceFailure(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	a, posts := dispatchAppFixture(t, "")
	local := api.LocalHTTP(api.Handler(engine))
	var records atomic.Int32
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: &http.Client{Transport: closeSignalTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/dispatch-tokens") && records.Add(1) > 1 {
			return nil, errors.New("private persistence error")
		}
		return local.Transport.RoundTrip(r)
	})}}
	a.now, a.wait = time.Now, waitDelay
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{runner: "example", every: time.Minute, githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, args: []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN_ERROR"; test -z "${METRONOME_GITHUB_TOKEN-}"; printf safe/branch > "$METRONOME_BRANCH_FILE"`}}
	result := a.dispatchChild(ctx, b, options)
	if result.err != nil || result.reason != flow.CloseSubmitted || posts.Load() != 1 {
		t.Fatal("failed persistence did not withhold token and run child", result)
	}
}

func TestDispatchResumeRefusesMissingProtection(t *testing.T) {
	a, posts := dispatchAppFixture(t, "")
	_, err := a.resumeClaim(t.Context(), flow.RecoverableRun{RunID: "R1"}, runOptions{githubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}})
	if err == nil || posts.Load() != 0 {
		t.Fatal("unprotected historical run resumed")
	}
}

func TestDispatchMissingProtectionCannotRecordRemoteTask(t *testing.T) {
	a, _ := dispatchAppFixture(t, "")
	a.group = true
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	ctx = context.WithValue(ctx, dispatchInvocationKey{}, dispatchInvocation{token: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}})
	task := remoteTask{Task: "T1", Status: []string{"status"}, Resumable: json.RawMessage("true")}
	for _, secrets := range []*dispatchSecrets{a.dispatchSecrets, nil} {
		a.dispatchSecrets = secrets
		if a.recordRemoteTask(ctx, brief{}, &task, t.TempDir()) {
			t.Fatal("task without durable protection recorded as resumable")
		}
	}
}

func TestDispatchStaggeredOverlappingStreams(t *testing.T) {
	first, second := "first-secret-shared", "shared-second-secret"
	joined := "first-secret-shared-second-secret"
	for _, mode := range []string{"live", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			secrets := &dispatchSecrets{}
			for _, token := range []string{first, second} {
				if mode == "live" {
					secrets.remember(token)
				} else {
					secrets.addFingerprint(dispatchFingerprint(token))
				}
			}
			a := &app{dispatchSecrets: secrets, envSecrets: []string{}}
			for split := 0; split <= len(joined); split++ {
				var out bytes.Buffer
				writer := &runTokenOutput{out: &out, tokens: secrets.snapshot(), redact: a.redact, holdback: secrets.maxLength() - 1}
				if mode == "recovered" {
					writer.boundary = secrets.safeBoundary
				}
				for _, part := range []string{"before " + joined[:split], joined[split:] + " after"} {
					if _, err := writer.Write([]byte(part)); err != nil {
						t.Fatal(err)
					}
				}
				if err := writer.flush(); err != nil {
					t.Fatal(err)
				}
				if out.String() != "before [redacted] after" {
					t.Fatalf("staggered overlap was not fully redacted at split %d", split)
				}
			}
		})
	}
}

func TestDispatchNilSecretsHostedMint(t *testing.T) {
	a, posts := dispatchAppFixture(t, "")
	a.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(diagnosticEngine(t, time.Now, true)))}
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	b, err := a.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	a.dispatchSecrets = nil
	env := a.dispatchTokenEnv(ctx, b, &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}, nil)
	if posts.Load() != 1 || envValue(env, "METRONOME_GITHUB_TOKEN") == "" {
		t.Fatal("hosted mint with nil secrets did not complete")
	}
}

func TestDispatchFingerprintBoundaryPreservesHoldback(t *testing.T) {
	secrets := &dispatchSecrets{}
	for _, token := range []string{"abcdefghij", "ijKLMNOPQR"} {
		secrets.addFingerprint(dispatchFingerprint(token))
	}
	const value = "before abcdefghijKLMNOPQR after"
	for cut := len("before ") + 1; cut < len(value)-len(" after"); cut++ {
		if got := secrets.safeBoundary(value, cut); got != len("before ") {
			t.Fatalf("cut %d moved to %d instead of before the overlapping matches", cut, got)
		}
	}
}

func TestDispatchSecretsTracking(t *testing.T) {
	var missing *dispatchSecrets
	missing.markTracked()
	if missing.isTracked() {
		t.Fatal("nil secrets reported durable tracking")
	}
	secrets := &dispatchSecrets{}
	if secrets.isTracked() {
		t.Fatal("new secrets reported durable tracking")
	}
	var workers sync.WaitGroup
	for i := 0; i < 4; i++ {
		workers.Go(func() {
			for j := 0; j < 1000; j++ {
				secrets.markTracked()
				if !secrets.isTracked() {
					t.Error("committed tracking was lost")
					return
				}
			}
		})
	}
	workers.Wait()
}
