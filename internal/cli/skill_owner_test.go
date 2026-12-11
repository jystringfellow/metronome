package cli

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

const ownerCommit = "0123456789abcdef0123456789abcdef01234567"

type installationRequest struct {
	Path         string
	Repositories []string
	Permissions  map[string]string
}

type skillAppRecorder struct {
	mu       sync.Mutex
	requests []installationRequest
	lookups  []string
	hosts    []string
}

func (r *skillAppRecorder) tokens() []installationRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]installationRequest(nil), r.requests...)
}

func skillAppFixture(t *testing.T, installations map[string]string) (*app, *skillAppRecorder) {
	t.Helper()
	return skillAppFixtureAt(t, installations, "")
}

// skillAppFixtureAt loads the App against apiURL, routing its requests to a local fake.
func skillAppFixtureAt(t *testing.T, installations map[string]string, apiURL string) (*app, *skillAppRecorder) {
	t.Helper()
	rec := &skillAppRecorder{}
	owners := map[string]string{}
	for owner, id := range installations {
		owners[id] = owner
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.hosts = append(rec.hosts, r.Host)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method == http.MethodGet {
			rec.lookups = append(rec.lookups, r.URL.Path)
			if len(parts) >= 2 && (parts[0] == "repos" || parts[0] == "orgs") {
				if id, ok := installations[strings.ToLower(parts[1])]; ok {
					fmt.Fprintf(w, `{"id":%s}`, id)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		owner := owners[parts[2]]
		var body struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid token request")
		}
		rec.requests = append(rec.requests, installationRequest{Path: r.URL.Path, Repositories: body.Repositories, Permissions: body.Permissions})
		repos := []map[string]string{}
		for _, repo := range body.Repositories {
			repos = append(repos, map[string]string{"full_name": owner + "/" + repo})
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("install-secret-%s-%d", owner, len(rec.requests)), "expires_at": time.Now().Add(time.Hour), "permissions": body.Permissions, "repository_selection": "selected", "repositories": repos})
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if apiURL == "" {
		apiURL = server.URL
	}
	vars := map[string]string{"METRONOME_GITHUB_APP_ID": "123", "METRONOME_GITHUB_API_URL": apiURL, "METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	source, err := githubapp.Load(func(name string) string { return vars[name] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if apiURL != server.URL {
		target, _ := url.Parse(server.URL)
		base, _ := url.Parse(apiURL)
		source.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Host = r.URL.Host
			r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
			r.URL.Path = strings.TrimPrefix(r.URL.Path, strings.TrimRight(base.Path, "/"))
			return http.DefaultTransport.RoundTrip(r)
		})
	}
	auth := &appAuth{source: source}
	auth.once.Do(func() {})
	return &app{auth: auth, dispatchSecrets: &dispatchSecrets{}, wait: func(context.Context, time.Duration) error { return nil }}, rec
}

type fetchRecorder struct {
	mu    sync.Mutex
	calls []skill.FetchOptions
}

func stubSkillFetch(t *testing.T, blob skill.Blob) *fetchRecorder {
	t.Helper()
	rec := &fetchRecorder{}
	old := fetchSkill
	t.Cleanup(func() { fetchSkill = old })
	fetchSkill = func(_ context.Context, opts skill.FetchOptions) (skill.Blob, error) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.calls = append(rec.calls, opts)
		return blob, nil
	}
	return rec
}

func ownerHydrationConfig(blob skill.Blob, sources []instance.SkillSource, entries ...instance.SkillEntry) instance.Config {
	for i := range entries {
		entries[i].Commit, entries[i].Digest = ownerCommit, blob.Digest
		if entries[i].Path == "" {
			entries[i].Path = "review"
		}
	}
	return instance.Config{Version: 1, Actor: "example", SkillResolver: &instance.SkillResolver{Command: []string{"resolver"}}, SkillSources: sources, Skills: entries}
}

func ownerInstance(sources, resolver string) string {
	return fmt.Sprintf(`{"version": 1, "actor": "example", "skill_sources": %s, "skill_resolver": {"command": [%q]}}`, sources, resolver)
}

func TestOwnerEntryAcceptsResolverRepoAndPinsExactCommit(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	t.Setenv("EXAMPLE_ACME_READ", "static-read-token-value")
	script, marker := writeResolver(t, "acme/anything//review@"+strings.ToUpper(ownerCommit))
	h := newSkillHarness(t, store.NewMemory(), ownerInstance(`[{"repo": "acme", "resolver_trusted": true, "token_env": "EXAMPLE_ACME_READ"}]`, script))
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("resolver was not invoked", err)
	}
	if len(fetches.calls) != 1 {
		t.Fatalf("fetches %d", len(fetches.calls))
	}
	opts := fetches.calls[0]
	if opts.URL != "https://github.com/acme/anything.git" || opts.Commit != ownerCommit || opts.TokenEnv != "EXAMPLE_ACME_READ" || opts.Token != "" || opts.Getenv("EXAMPLE_ACME_READ") != "static-read-token-value" {
		t.Fatalf("fetch options %+v", opts)
	}
	entries := h.entries()
	if len(entries) != 1 || entries[0].Repo != "acme/anything" || entries[0].Commit != ownerCommit || entries[0].Digest != blob.Digest {
		t.Fatalf("entries %+v", entries)
	}
	if strings.Contains(out+h.file(), "static-read-token-value") {
		t.Fatal("credential leaked")
	}
	if _, err := h.st.GetSkillVerifiedPin(t.Context(), store.SkillVerifiedPin{SourceURL: "https://github.com/acme/anything.git", Path: "review", CommitSHA: ownerCommit, Digest: blob.Digest}); err != nil {
		t.Fatal("pin was not recorded", err)
	}
	pins, err := hydrateSkills(t.Context(), h.svcCfgReloaded(t), h.st, os.Getenv, nil)
	if err != nil || pins["review"].Commit != ownerCommit || pins["review"].Digest != blob.Digest || pins["review"].SourceURL != "https://github.com/acme/anything.git" {
		t.Fatalf("hydrated pin %+v: %v", pins["review"], err)
	}
}

func (h *skillHarness) svcCfgReloaded(t *testing.T) instance.Config {
	t.Helper()
	cfg, err := instance.Load(h.config)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestOwnerEntryRefusesOtherOwnerBeforeFetching(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	script, _ := writeResolver(t, "other/skills//review@"+ownerCommit)
	h := newSkillHarness(t, store.NewMemory(), ownerInstance(`[{"repo": "acme", "resolver_trusted": true, "token_env": "EXAMPLE_ACME_READ"}]`, script))
	before := h.file()
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code == 0 || !strings.Contains(out, `owner "other"`) || !strings.Contains(out, "not allowlisted") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if len(fetches.calls) != 0 || h.file() != before {
		t.Fatal("refused repository was fetched or recorded")
	}
	admin := &skillAdmin{cfg: h.svcCfg, storage: store.NewMemory()}
	if _, err := admin.PinSkill(t.Context(), api.SkillPinRequest{Repo: "other/skills", Path: "review", Ref: ownerCommit}); err == nil || !strings.Contains(err.Error(), `owner "other"`) {
		t.Fatal("server accepted another owner", err)
	}
	if len(fetches.calls) != 0 {
		t.Fatal("server fetched another owner")
	}
}

func TestOwnerEntryUsesThatOwnersCredential(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	sources := []instance.SkillSource{
		{Repo: "acme", ResolverTrusted: true, TokenEnv: "EXAMPLE_ACME_READ"},
		{Repo: "example", ResolverTrusted: true, TokenEnv: "EXAMPLE_OTHER_READ"},
	}
	cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "acme/a"}, instance.SkillEntry{Name: "two", Repo: "Example/b"})
	if _, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	if len(fetches.calls) != 2 || fetches.calls[0].TokenEnv != "EXAMPLE_ACME_READ" || fetches.calls[1].TokenEnv != "EXAMPLE_OTHER_READ" || fetches.calls[1].URL != "https://github.com/Example/b.git" {
		t.Fatalf("fetch options %+v", fetches.calls)
	}
}

func TestOwnerEntryMissingCredentialFailsClosed(t *testing.T) {
	blob := hydrationBlob(t, false)
	t.Setenv("EXAMPLE_ACME_READ", "")
	sources := []instance.SkillSource{{Repo: "acme", ResolverTrusted: true, TokenEnv: "EXAMPLE_ACME_READ"}}
	cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "acme/a"})
	st := store.NewMemory()
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil || !strings.Contains(err.Error(), "token is unavailable") {
		t.Fatal("hydration fetched without the owner credential", err)
	}
	admin := &skillAdmin{cfg: cfg, storage: st, getenv: os.Getenv}
	if _, err := admin.PinSkill(t.Context(), api.SkillPinRequest{Repo: "acme/a", Path: "review", Ref: ownerCommit}); err == nil || !strings.Contains(err.Error(), "token is unavailable") {
		t.Fatal("pin fetched without the owner credential", err)
	}
	t.Setenv("GH_TOKEN", "ambient-token-value")
	t.Setenv("GITHUB_TOKEN", "ambient-token-value")
	if _, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, nil); err == nil {
		t.Fatal("an ambient credential stood in for the owner credential")
	}
}

func TestOwnerEntryMintsScopedInstallationToken(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	a, rec := skillAppFixture(t, map[string]string{"acme": "11", "example": "22"})
	sources := []instance.SkillSource{{Repo: "acme", ResolverTrusted: true, GitHubApp: true}, {Repo: "example", ResolverTrusted: true, GitHubApp: true}}
	cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "acme/a"}, instance.SkillEntry{Name: "two", Repo: "example/b"})
	pins, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, a.skillTokenMinter())
	if err != nil {
		t.Fatal(err)
	}
	requests := rec.tokens()
	if len(requests) != 2 || len(fetches.calls) != 2 {
		t.Fatalf("requests %+v fetches %d", requests, len(fetches.calls))
	}
	want := []struct{ path, repo, owner string }{{"/app/installations/11/access_tokens", "a", "acme"}, {"/app/installations/22/access_tokens", "b", "example"}}
	for i, w := range want {
		r := requests[i]
		if r.Path != w.path || len(r.Repositories) != 1 || r.Repositories[0] != w.repo || len(r.Permissions) != 1 || r.Permissions["contents"] != "read" {
			t.Fatalf("request %d: %+v", i, r)
		}
		opts := fetches.calls[i]
		if !strings.HasPrefix(opts.Token, "install-secret-"+w.owner+"-") || opts.TokenEnv != "" || opts.Getenv != nil {
			t.Fatalf("fetch %d used %+v", i, opts)
		}
	}
	for _, pin := range pins {
		if data, _ := json.Marshal(pin); strings.Contains(string(data), "install-secret") {
			t.Fatal("pin carries a token")
		}
	}
}

func TestOwnerEntryFetchesFromTheGitHubAppHost(t *testing.T) {
	for _, tc := range []struct{ api, mintHost, web string }{
		{"https://api.github.com", "api.github.com", "https://github.com"},
		{"https://ghe.example.com/api/v3", "ghe.example.com", "https://ghe.example.com"},
		{"https://api.acme.ghe.com", "api.acme.ghe.com", "https://acme.ghe.com"},
	} {
		t.Run(tc.mintHost, func(t *testing.T) {
			blob := hydrationBlob(t, false)
			fetches := stubSkillFetch(t, blob)
			a, rec := skillAppFixtureAt(t, map[string]string{"acme": "11"}, tc.api)
			sources := []instance.SkillSource{{Repo: "acme", ResolverTrusted: true, GitHubApp: true}, {Repo: "example", ResolverTrusted: true, TokenEnv: "EXAMPLE_OTHER_READ"}}
			cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "acme/a"}, instance.SkillEntry{Name: "two", Repo: "example/b"})
			st := store.NewMemory()
			pins, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, a.skillTokenMinter())
			if err != nil {
				t.Fatal(err)
			}
			if len(fetches.calls) != 2 || len(rec.tokens()) != 1 {
				t.Fatalf("fetches %+v tokens %+v", fetches.calls, rec.tokens())
			}
			for _, host := range rec.hosts {
				if host != tc.mintHost {
					t.Fatalf("App request went to %q, want %q", host, tc.mintHost)
				}
			}
			app := fetches.calls[0]
			if app.URL != tc.web+"/acme/a.git" || !strings.HasPrefix(app.Token, "install-secret-acme-") || strings.Contains(app.URL, "install-secret") {
				t.Fatalf("github_app fetch %+v", app)
			}
			if fetches.calls[1].URL != "https://github.com/example/b.git" || fetches.calls[1].Token != "" {
				t.Fatalf("token_env fetch changed: %+v", fetches.calls[1])
			}
			if pins["one"].SourceURL != "https://github.com/acme/a.git" {
				t.Fatalf("pin source changed with the App host: %+v", pins["one"])
			}
			if _, err := st.GetSkillVerifiedPin(t.Context(), store.SkillVerifiedPin{SourceURL: "https://github.com/acme/a.git", Path: "review", CommitSHA: ownerCommit, Digest: blob.Digest}); err != nil {
				t.Fatal("verified pin was not keyed by the config source", err)
			}
			again, err := hydrateSkills(t.Context(), cfg, st, os.Getenv, a.skillTokenMinter())
			if err != nil || again["one"] != pins["one"] || len(fetches.calls) != 2 {
				t.Fatalf("replay refetched or changed the pin: %+v %d %v", again["one"], len(fetches.calls), err)
			}

			script, _ := writeResolver(t, "acme/skills//review@"+ownerCommit)
			h := newSkillHarness(t, store.NewMemory(), ownerInstance(`[{"repo": "acme", "resolver_trusted": true, "github_app": true}]`, script))
			h.mint = a.skillTokenMinter()
			out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			add := fetches.calls[len(fetches.calls)-1]
			if add.URL != tc.web+"/acme/skills.git" || !strings.HasPrefix(add.Token, "install-secret-acme-") {
				t.Fatalf("skill add fetch %+v", add)
			}
			if strings.Contains(out+h.file(), "install-secret") {
				t.Fatal("installation token reached output or the instance file")
			}
			if _, err := h.st.GetSkillVerifiedPin(t.Context(), store.SkillVerifiedPin{SourceURL: "https://github.com/acme/skills.git", Path: "review", CommitSHA: ownerCommit, Digest: blob.Digest}); err != nil {
				t.Fatal("skill add did not key the pin by the config source", err)
			}
		})
	}
}

func TestOwnerEntryWithoutInstallationIsRefusedAtHydrationAndAdd(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	a, rec := skillAppFixture(t, map[string]string{"acme": "11"})
	sources := []instance.SkillSource{{Repo: "ghost", ResolverTrusted: true, GitHubApp: true}}
	cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "ghost/a"})
	_, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, a.skillTokenMinter())
	if err == nil || !strings.Contains(err.Error(), `"ghost"`) || !strings.Contains(err.Error(), "no installation") {
		t.Fatal("hydration error", err)
	}
	script, _ := writeResolver(t, "ghost/skills//review@"+ownerCommit)
	h := newSkillHarness(t, store.NewMemory(), ownerInstance(`[{"repo": "ghost", "resolver_trusted": true, "github_app": true}]`, script))
	h.mint = a.skillTokenMinter()
	before := h.file()
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code == 0 || !strings.Contains(out, `"ghost"`) || !strings.Contains(out, "no installation") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if len(fetches.calls) != 0 || len(rec.tokens()) != 0 || h.file() != before {
		t.Fatal("something was fetched or recorded")
	}
	if _, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, nil); err == nil || !strings.Contains(err.Error(), `"ghost"`) {
		t.Fatal("hydration without the app configured must fail closed", err)
	}
}

func TestOwnerEntryNeverPrintsInstallationToken(t *testing.T) {
	blob := hydrationBlob(t, false)
	stubSkillFetch(t, blob)
	a, rec := skillAppFixture(t, map[string]string{"acme": "11"})
	script, _ := writeResolver(t, "acme/skills//review@"+ownerCommit)
	h := newSkillHarness(t, store.NewMemory(), ownerInstance(`[{"repo": "acme", "resolver_trusted": true, "github_app": true}]`, script))
	h.mint = a.skillTokenMinter()
	out, code := h.run("skill", "add", "review", "catalog-review", "--config", h.config)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	requests := rec.tokens()
	if len(requests) != 1 || len(requests[0].Permissions) != 1 || requests[0].Permissions["contents"] != "read" {
		t.Fatalf("requests %+v", requests)
	}
	if strings.Contains(out+h.file(), "install-secret") {
		t.Fatal("installation token reached output or the instance file")
	}
	leaky := func(context.Context, string, string) (string, string, error) {
		return "", "", errors.New("upstream said ghs_abcdefghijklmnopqrstuvwxyz0123456789")
	}
	cfg := ownerHydrationConfig(blob, []instance.SkillSource{{Repo: "acme", ResolverTrusted: true, GitHubApp: true}}, instance.SkillEntry{Name: "one", Repo: "acme/a"})
	if _, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, leaky); err == nil || strings.Contains(err.Error(), "ghs_abc") || !strings.Contains(err.Error(), `"acme"`) {
		t.Fatal("mint error", err)
	}
}

func TestExactEntryWinsOverOwnerEntry(t *testing.T) {
	blob := hydrationBlob(t, false)
	fetches := stubSkillFetch(t, blob)
	sources := []instance.SkillSource{
		{Repo: "acme", ResolverTrusted: true, TokenEnv: "EXAMPLE_OWNER_READ"},
		{Repo: "acme/skills", URL: "https://example.com/mirror/skills.git", TokenEnv: "EXAMPLE_EXACT_READ", PathPrefix: "review"},
	}
	cfg := ownerHydrationConfig(blob, sources, instance.SkillEntry{Name: "one", Repo: "acme/skills"}, instance.SkillEntry{Name: "two", Repo: "acme/other"})
	if _, err := hydrateSkills(t.Context(), cfg, store.NewMemory(), os.Getenv, nil); err != nil {
		t.Fatal(err)
	}
	if len(fetches.calls) != 2 || fetches.calls[0].URL != "https://example.com/mirror/skills.git" || fetches.calls[0].TokenEnv != "EXAMPLE_EXACT_READ" || fetches.calls[1].URL != "https://github.com/acme/other.git" || fetches.calls[1].TokenEnv != "EXAMPLE_OWNER_READ" {
		t.Fatalf("fetch options %+v", fetches.calls)
	}
	if source, ok := cfg.SkillSource("acme/skills"); !ok || source.PathPrefix != "review" || source.ResolverTrusted {
		t.Fatalf("exact entry lost: %+v", source)
	}
	if _, ok := (instance.Config{SkillSources: sources[:1]}).SkillSource("acme/skills"); !ok {
		t.Fatal("owner entry did not cover the repository")
	}
	if _, ok := (instance.Config{SkillSources: []instance.SkillSource{{Repo: "acme", TokenEnv: "EXAMPLE_OWNER_READ"}}}).SkillSource("acme/skills"); ok {
		t.Fatal("an owner entry without resolver_trusted allowlisted a repository")
	}
}

func TestConfigCheckValidatesOwnerEntriesOffline(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	t.Setenv("EXAMPLE_ACME_READ", "static-read-token-value")
	dir := t.TempDir()
	marker := dir + "/ran"
	resolver := dir + "/resolve.sh"
	if err := os.WriteFile(resolver, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("config check contacted %s", r.URL)
		return nil, errors.New("network")
	})
	check := func(sources, extra string) (int, string, string) {
		t.Helper()
		path := writeCheckFile(t, fmt.Sprintf(`{"version":1,"actor":"example","skill_sources":%s%s}`, sources, extra))
		var stdout, stderr strings.Builder
		code := RunWithDeps(t.Context(), []string{"config", "check", path}, &stdout, &stderr, Deps{HTTP: &http.Client{Transport: transport}})
		return code, stdout.String(), stderr.String()
	}
	withResolver := fmt.Sprintf(`,"skill_resolver":{"command":[%q]}`, resolver)
	if code, out, diag := check(`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ"},{"repo":"example/skills"}]`, withResolver); code != 0 || !strings.Contains(out, "configuration ok") {
		t.Fatalf("valid owner entry: %d %q %q", code, out, diag)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("config check ran the resolver")
	}
	setCheckApp(t)
	if code, _, diag := check(`[{"repo":"acme","resolver_trusted":true,"github_app":true}]`, withResolver); code != 0 {
		t.Fatalf("app owner entry: %d %q", code, diag)
	}
	clearCheckApp(t)
	for name, tc := range map[string]struct{ sources, extra, want string }{
		"both credentials":       {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ","github_app":true}]`, withResolver, "skill_sources.0.github_app"},
		"no credential":          {`[{"repo":"acme","resolver_trusted":true}]`, withResolver, "skill_sources.0.token_env"},
		"untrusted owner":        {`[{"repo":"acme","token_env":"EXAMPLE_ACME_READ"}]`, withResolver, "skill_sources.0.resolver_trusted"},
		"no resolver":            {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ"}]`, "", "skill_sources.0.resolver_trusted"},
		"bad token name":         {`[{"repo":"acme","resolver_trusted":true,"token_env":"METRONOME_TOKEN"}]`, withResolver, "skill_sources.0.token_env"},
		"unset token":            {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_UNSET_READ"}]`, withResolver, "skill_sources.0.token_env"},
		"app not configured":     {`[{"repo":"acme","resolver_trusted":true,"github_app":true}]`, withResolver, "skill_sources.0.github_app"},
		"duplicate owner":        {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ"},{"repo":"ACME","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ"}]`, withResolver, "skill_sources.1.repo"},
		"invalid owner":          {`[{"repo":"-acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ"}]`, withResolver, "skill_sources.0.repo"},
		"exact entry trusted":    {`[{"repo":"acme/skills","resolver_trusted":true}]`, withResolver, "skill_sources.0.resolver_trusted"},
		"exact entry app":        {`[{"repo":"acme/skills","github_app":true}]`, withResolver, "skill_sources.0.github_app"},
		"app owner url":          {`[{"repo":"acme","resolver_trusted":true,"github_app":true,"url":"https://mirror.example.com"}]`, withResolver, `owner "acme" sets github_app`},
		"insecure owner url":     {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ","url":"http://example.com"}]`, withResolver, "skill_sources.0.url"},
		"owner url carries auth": {`[{"repo":"acme","resolver_trusted":true,"token_env":"EXAMPLE_ACME_READ","url":"https://user:pw@example.com"}]`, withResolver, "skill_sources.0.url"},
	} {
		t.Run(name, func(t *testing.T) {
			code, _, diag := check(tc.sources, tc.extra)
			if code != 3 || !strings.Contains(diag, tc.want) {
				t.Fatalf("exit %d: %q", code, diag)
			}
			if strings.Contains(diag, "static-read-token-value") || strings.Contains(diag, "pw@") {
				t.Fatal("diagnostic leaked a credential")
			}
		})
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("config check ran the resolver")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
