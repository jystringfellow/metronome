package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestLoginRemembersDefaultServer(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("METRONOME_TOKEN", "")
	t.Setenv("METRONOME_RUN_TOKEN", "")
	t.Setenv("METRONOME_CREDENTIALS", "")
	t.Setenv("METRONOME_URL", "")
	i := oidctest.New(t)
	now := time.Now()
	token := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": i.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "preferred_username": "pat", "sub": "pat-id"})
	i.Token = func(url.Values) map[string]any {
		return map[string]any{"access_token": token, "expires_in": 3600}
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
	unreachable := httptest.NewServer(nil)
	unreachable.Close()

	dir := t.TempDir()
	deps := cli.Deps{ConfigDir: dir, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return nil }, OpenBrowser: func(string) error { return nil }, DefaultServer: unreachable.URL}
	run := func(want int, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if got := cli.RunWithDeps(t.Context(), args, &out, &out, deps); got != want {
			t.Fatalf("%v = %d, want %d: %s", args, got, want, &out)
		}
		return out.String()
	}
	defaults := filepath.Join(dir, "metronome", "defaults.json")

	if got := run(1, "board"); strings.Contains(got, "invalid saved defaults") {
		t.Fatalf("a missing defaults file must read as no saved server, not an error: %s", got)
	}
	if _, err := os.Stat(defaults); !os.IsNotExist(err) {
		t.Fatalf("defaults written before login: %v", err)
	}
	if got := run(0, "login", "--no-browser", "--server", server.URL); !strings.Contains(got, "signed in to "+server.URL+" as pat") {
		t.Fatal(got)
	}
	var saved map[string]string
	data, err := os.ReadFile(defaults)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved["server"] != server.URL || len(saved) != 1 {
		t.Fatalf("saved defaults %s: %v", data, err)
	}
	if got := run(0, "board"); strings.Contains(got, "metronome login") {
		t.Fatalf("board did not use the saved server: %s", got)
	}

	run(1, "--server", unreachable.URL, "board")
	t.Setenv("METRONOME_URL", unreachable.URL)
	run(1, "board")
	t.Setenv("METRONOME_URL", "")
	run(0, "board")

	t.Setenv("METRONOME_URL", unreachable.URL)
	run(0, "--server", server.URL, "login", "--no-browser")
	t.Setenv("METRONOME_URL", "")
	if data, err := os.ReadFile(defaults); err != nil || !bytes.Contains(data, []byte(server.URL)) {
		t.Fatalf("global --server login did not keep the default: %s %v", data, err)
	}

	if err := os.WriteFile(defaults, []byte(`{"server":"ftp://example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(1, "board"); !strings.Contains(got, "invalid saved defaults") {
		t.Fatalf("invalid defaults were not reported: %s", got)
	}
}
