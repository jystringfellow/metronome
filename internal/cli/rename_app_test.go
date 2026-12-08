package cli

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestRepoRenameGitHubAppChildOwner(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var paths []string
	getPaths := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(paths) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/orgs/acme/installation":
			fmt.Fprint(w, `{"id":11}`)
		case "/orgs/beta/installation":
			fmt.Fprint(w, `{"id":22}`)
		case "/app/installations/11", "/app/installations/22":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","organization_projects":"write"}}`)
		case "/app/installations/11/access_tokens", "/app/installations/22/access_tokens":
			var body struct{ Permissions map[string]string }
			if r.ContentLength != 0 {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
			}
			token := "fixture-acme"
			if strings.Contains(r.URL.Path, "/22/") {
				token = "fixture-beta"
			}
			if len(body.Permissions) > 0 {
				token += "-read"
			} else {
				token += "-full"
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": token, "permissions": body.Permissions, "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("unexpected App path", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	base := map[string]string{"METRONOME_GITHUB_APP_ID": "1", "METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), "METRONOME_GITHUB_API_URL": server.URL}
	for _, limit := range []bool{false, true} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("limit=%v/explicit=%v", limit, explicit), func(t *testing.T) {
				policy := func(repo, owner string) *instance.LoopRegistry {
					p, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Assignee: "pat", ClaimLogin: "example-app[bot]", Publish: true, Repos: []string{repo}, GitHubOwner: owner}}}).LoopPolicy(nil, true)
					if err != nil {
						t.Fatal(err)
					}
					return p
				}
				owner := ""
				if explicit {
					owner = "acme"
				}
				old := policy("acme/app", owner)
				cfg := flow.DefaultConfig()
				cfg.Operators = []string{"operator"}
				cfg.Loops = old
				eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := eng.AddSource(t.Context(), "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "issues", Params: map[string]string{"repo": "acme/app", "comment_claims": "write"}}); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				makeApp := func(id string) *app {
					return &app{out: io.Discard, errOut: io.Discard, client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: publishHealthTransport(func(req *http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
					})}}, auth: &appAuth{getenv: func(name string) string {
						if name == "METRONOME_GITHUB_APP_INSTALLATION_ID" {
							return id
						}
						return base[name]
					}, log: &logs}}
				}
				id := ""
				if limit {
					id = "11"
				}
				a := makeApp(id)
				check := func(a *app, owner string, args []string, kind githubapp.Kind, want string) {
					t.Helper()
					env, err := a.providerChildEnv(t.Context(), owner, kind, args, "github")
					if err != nil || !slices.Contains(env, "GH_TOKEN="+want) {
						t.Fatal("wrong owner token or provider error", err)
					}
					for _, entry := range env {
						if strings.HasPrefix(entry, "METRONOME_GITHUB_APP_") {
							t.Fatal("App settings leaked to child")
						}
					}
				}
				check(a, owner, []string{"metronome", "github", "issues", "--repo=acme/app"}, githubapp.ReadOnly, "fixture-acme-read")
				client := api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(eng))}
				if err := client.Post(t.Context(), "/v1/repos/rename", "", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil); err != nil {
					t.Fatal(err)
				}
				owner = ""
				if explicit {
					owner = "beta"
				}
				updated := policy("beta/newapp", owner)
				var source flow.StoredSource
				eng.View(func(st *flow.State) { source = *st.Workstreams["default"].Sources["incoming"] })
				resolved, err := updated.ResolveSource("default", source.Name, source.Command, source.Params)
				if err != nil {
					t.Fatal(err)
				}
				start := len(getPaths())
				if limit {
					a = makeApp("22")
				}
				check(a, owner, []string{"metronome", "github", "issues", "--repo=beta/newapp", "--project=beta/3"}, githubapp.ReadOnly, "fixture-beta-read")
				check(a, owner, []string{"metronome", "github", "publish", "--repo=beta/newapp", "--project=beta/3"}, githubapp.Full, "fixture-beta-full")
				check(a, resolved.Intake.GitHubOwner, append([]string{"metronome"}, resolved.Intake.Command...), githubapp.ReadOnly, "fixture-beta-read")
				args := append([]string{"sh", "-ec", `test "$GH_TOKEN" = fixture-beta-full; test "$METRONOME_PUBLISHER_REPO" = beta/newapp; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset; cat >/dev/null`}, resolved.Publish...)
				if _, committed, err := a.publishBatch(t.Context(), "/publisher", api.PublishBatch{Transitions: []flow.Transition{{Seq: 1}}}, owner, "", args, publishOptions{provider: resolved.Provider, repo: resolved.PublishRepo}); err != nil || !committed {
					t.Fatal(committed, err)
				}
				if !slices.Contains(getPaths()[start:], "/app/installations/22/access_tokens") || slices.Contains(getPaths()[start:], "/app/installations/11/access_tokens") {
					t.Fatal(getPaths()[start:])
				}
				if !limit && !explicit {
					if _, err := a.providerChildEnv(t.Context(), "", githubapp.ReadOnly, []string{"metronome", "github", "issues", "--repo=beta/newapp", "--project=acme/3"}, "github"); err == nil || !strings.Contains(err.Error(), "github_owner") {
						t.Fatal("mixed owners were accepted", err)
					}
				}
				if strings.Contains(logs.String(), "fixture-") {
					t.Fatal("token leaked to log")
				}
			})
		}
	}
}
