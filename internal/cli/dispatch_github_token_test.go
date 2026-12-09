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
	for _, artifact := range []string{"branch", "replies", "none"} {
		t.Run(artifact, func(t *testing.T) {
			engine := diagnosticEngine(t, time.Now, true)
			a, posts := dispatchAppFixture(t, "")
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
	if result.err != nil || posts.Load() != 1 || result.reason != flow.CloseSubmitted {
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
