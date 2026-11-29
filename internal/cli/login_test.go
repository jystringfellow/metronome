package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
	var out bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"--server", "https://metronome.example.com", "--as", "pat",
		"run", "--runner", "example", "--", "sh", "-ec",
		`printf '%s:%s\n' "${METRONOME_TOKEN-unset}" "${METRONOME_CREDENTIALS-}"; printf '%s\n' example > "$METRONOME_BRANCH_FILE"`},
		&out, &out, e.deps())
	if code != 0 || !strings.Contains(out.String(), "unset:none") || strings.Contains(out.String(), "example-token") {
		t.Fatalf("run child credentials: exit %d: %s", code, out.String())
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
	deps := cli.Deps{ConfigDir: dir, Now: func() time.Time { return now }, Wait: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }}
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
	if err != nil || len(events) != 1 || events[0].Actor != "pat" || events[0].Auth == nil || events[0].Auth.Subject != "pat-id" || events[0].Auth.Issuer != i.URL {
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
	run(0, "--server", server.URL, "board")
	run(0, "--server", server.URL, "intake", "--workstream", "example", "--", "sh", "-ec",
		`test "${METRONOME_TOKEN-unset}:${METRONOME_CREDENTIALS-}" = unset:none; printf '%s\n' '{"items":[]}'`)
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
