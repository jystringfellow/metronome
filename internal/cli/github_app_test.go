package cli_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

func appFixture(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_GITHUB_APP_ID", "1")
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "2")
	t.Setenv("METRONOME_GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	t.Setenv("METRONOME_GITHUB_APP_PRIVATE_KEY_FILE", "")
	t.Setenv("GH_TOKEN", "operator-fixture")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/2/access_tokens" || r.Method != "POST" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("unexpected token request")
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"token": "app-fixture", "expires_at": time.Now().Add(time.Hour)})
	}))
	t.Cleanup(server.Close)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
}

func TestGitHubAppIntakeAndPublish(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	appFixture(t)
	base := []string{"intake", "--workstream", "example", "--", "sh", "-c"}
	shape := "ghs_" + strings.Repeat("x", 20) + " eyJexample.payload.signature"
	output := e.ok("pat", append(base, `test "$GH_TOKEN" = app-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; echo "$GH_TOKEN" >&2; printf '{"items":[{"ref":"ACME-1","title":"%s","owner":"pat"}]}' "$1"`, "sh", shape)...)
	if strings.Contains(output, "app-fixture") || !strings.Contains(output, "[redacted]") {
		t.Fatal("intake output leaked or missing redaction")
	}
	if items := e.board().Items; len(items) != 1 || items[0].Title != shape {
		t.Fatal("unrelated token-shaped intake content was not preserved")
	}
	before := e.ok("pat", "events")
	output, code := e.run("pat", append(base, `printf '{"items":[{"ref":"ACME-2","title":"%s","owner":"pat"}]}' "$GH_TOKEN"`)...)
	if code != 1 || strings.Contains(output, "app-fixture") || !strings.Contains(output, "nothing synced") || e.ok("pat", "events") != before {
		t.Fatal("intake accepted secret output")
	}
	e.ok("pat", "plan", "start", "--workstream", "example")
	publish := []string{"publish", "--workstream", "example", "--name", "board", "--", "sh", "-c"}
	output, code = e.run("pat", append(publish, `test "$GH_TOKEN" = app-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; printf '%s' "$GH_TOKEN" >&2; printf '"%s"' "$GH_TOKEN" > "$METRONOME_PUBLISHER_STATE"`)...)
	if code != 1 || strings.Contains(output, "app-fixture") || !strings.Contains(output, "cursor stays") || !strings.Contains(output, "[redacted]") {
		t.Fatal("publisher accepted secret state or leaked output")
	}
	var batch api.PublishBatch
	client := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: e.http}
	if err := client.Get(context.Background(), "/v1/workstreams/example/publishers/board/batch?limit=100", &batch); err != nil || batch.Cursor != 0 || len(batch.Transitions) == 0 || bytes.Contains(batch.State, []byte("app-fixture")) {
		t.Fatal("publisher state or cursor changed", err)
	}
	e.ok("pat", append(publish, `test "$GH_TOKEN" = app-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset && cat >/dev/null`)...)
	for _, name := range []string{"ID", "INSTALLATION_ID", "PRIVATE_KEY", "PRIVATE_KEY_FILE"} {
		t.Setenv("METRONOME_GITHUB_APP_"+name, "")
	}
	e.ok("pat", append(base, `test "$GH_TOKEN" = operator-fixture && printf '%s' '{"items":[]}'`)...)
	e.ok("pat", "publish", "--workstream", "example", "--name", "other", "--", "sh", "-c", `test "$GH_TOKEN" = operator-fixture && cat >/dev/null`)
}

func TestGitHubAppManage(t *testing.T) {
	e := newEnv(t)
	appFixture(t)
	base := []string{"manage", "--workstream", "default", "--", "sh", "-ec"}
	e.ok("pat", append(slices.Clone(base), `test "$GH_TOKEN" = app-fixture; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset`)...)
	for _, script := range []string{
		`printf '{"summary":"%s"}' "$GH_TOKEN"`,
		`test "$GH_TOKEN" = app-fixture; printf '%s' '{"notes":["\u0061pp-fixture"]}'`,
	} {
		output, code := e.run("pat", append(slices.Clone(base), script)...)
		if code != 1 || strings.Contains(output, "app-fixture") || !strings.Contains(output, "command output contains the GitHub App token") {
			t.Fatal("manager accepted secret output or leaked a token")
		}
	}
}

func TestGitHubAppManagerDiscovery(t *testing.T) {
	appFixture(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	t.Setenv("GITHUB_TOKEN", "operator-alias-fixture")
	server, _ := discoveryServer(t)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	script := `test "$GH_TOKEN" = "$1"; test "$GITHUB_TOKEN" = "$1"; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset`
	scheduled := scheduledManager("example", "1h", 3, script, "fixture-acme")
	scheduled["manager"].(map[string]any)["github_owner"] = "acme"
	client, log := startManagerServe(t, ":memory:", scheduled)
	var board api.Board
	waitFor(t, func() bool {
		return client.Get(t.Context(), "/v1/board?workstream=example", &board) == nil &&
			len(board.Loops) == 1 && (board.Loops[0].State == "healthy" || board.Loops[0].State == "failing")
	})
	if board.Loops[0].State != "healthy" {
		t.Error("scheduled manager did not receive both token variables:", board.Loops[0].LastError, log.String())
	}

	for _, args := range [][]string{
		{"--github-owner", "example", "--", "sh", "-ec", script, "sh", "fixture-example"},
		{"--", "sh", "-ec", `test "${GH_TOKEN-unset}" = unset; test "${GITHUB_TOKEN-unset}" = unset`},
	} {
		var out, errOut bytes.Buffer
		base := []string{"--server", client.BaseURL, "--as", "pat", "manage", "--workstream", "default"}
		if code := cli.Run(t.Context(), append(base, args...), &out, &errOut); code != 0 {
			t.Error("one-shot manager token environment:", code, out.String(), errOut.String())
		}
	}
}

func discoveryServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/orgs/acme/installation":
			json.NewEncoder(w).Encode(map[string]int{"id": 11})
		case "/orgs/example/installation":
			json.NewEncoder(w).Encode(map[string]int{"id": 22})
		case "/orgs/nobody/installation", "/users/nobody/installation":
			w.WriteHeader(404)
		case "/app/installations/11/access_tokens", "/app/installations/22/access_tokens":
			token := "fixture-acme"
			if strings.Contains(r.URL.Path, "/22/") {
				token = "fixture-example"
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("unexpected discovery path", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
}

func TestGitHubAppDiscoveryChildren(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	appFixture(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	server, _ := discoveryServer(t)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	script := `test "$GH_TOKEN" = "$1" && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; printf '%s\n' "$GH_TOKEN" >&2; printf '%s' '{"items":[{"ref":"ACME-1","title":"example","owner":"pat"}]}'`
	for _, args := range [][]string{
		{"intake", "--workstream", "example", "--", "sh", "-c", script, "sh", "fixture-acme", "--repo=ACME/app"},
		{"intake", "--workstream", "example", "--github-owner", "example", "--", "sh", "-c", script, "sh", "fixture-example"},
	} {
		output := e.ok("pat", args...)
		if !strings.Contains(output, "[redacted]") || strings.Contains(output, "fixture-acme") || strings.Contains(output, "fixture-example") {
			t.Fatal("child output leaked")
		}
	}
	t.Setenv("GH_TOKEN", "ambient-person-token")
	tokenless := `test "${GH_TOKEN-unset}" = unset && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset && test "${METRONOME_GITHUB_APP_ID-unset}" = unset || exit 9; printf '%s' '{"items":[{"ref":"ACME-2","title":"no github","owner":"pat"}]}'`
	if output := e.ok("pat", "intake", "--workstream", "example", "--", "sh", "-c", tokenless); !strings.Contains(output, "ACME-2") {
		t.Fatal("a command that names no GitHub owner should run without a token", output)
	}
	before := e.ok("pat", "events")
	for _, test := range []struct {
		args    []string
		message string
	}{
		{[]string{"--repo", "acme/app", "--project=example/3"}, "names GitHub owners"},
		{[]string{"--repo", "nobody/app"}, "not installed for nobody"},
	} {
		args := append([]string{"intake", "--workstream", "example", "--", "sh", "-c", "exit 9", "sh"}, test.args...)
		output, code := e.run("pat", args...)
		if code != 1 || !strings.Contains(output, test.message) || !strings.Contains(output, "nothing synced") || e.ok("pat", "events") != before {
			t.Fatal("bad intake failure", output, code)
		}
	}
	e.ok("pat", "plan", "start", "--workstream", "example")
	output, code := e.run("pat", "publish", "--workstream", "example", "--name", "board", "--", "sh", "-c", "exit 9", "sh", "--project", "nobody/3")
	if code != 1 || !strings.Contains(output, "cursor stays at 0") {
		t.Fatal("bad publish failure", output, code)
	}
	e.ok("pat", "publish", "--workstream", "example", "--name", "board", "--", "sh", "-c", `test "$GH_TOKEN" = fixture-example && cat >/dev/null`, "sh", "--project", "example/3")
}

func TestGitHubAppDiscoveryServe(t *testing.T) {
	appFixture(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	server, discoveryPaths := discoveryServer(t)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	dir := t.TempDir()
	db, config, published := filepath.Join(dir, "metronome.db"), filepath.Join(dir, "instance.json"), filepath.Join(dir, "published")
	intake, _ := json.Marshal([]string{"sh", "-c", `test "$GH_TOKEN" = fixture-acme && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; printf '%s' '{"items":[{"ref":"ACME-1","title":"example","owner":"pat"}]}'`})
	publish, _ := json.Marshal([]string{"sh", "-c", `test "$GH_TOKEN" = fixture-example || exit 9; cat >> "$1"`, "sh", published})
	text := fmt.Sprintf(`{"version":1,"actor":"pat","workstreams":[{"name":"example","intake":{"every":"10ms","github_owner":"acme","command":%s},"publish":[{"name":"board","every":"10ms","github_owner":"example","command":%s}]}]}`, intake, publish)
	if err := os.WriteFile(config, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	started := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithDeps(ctx, []string{"--as", "pat", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h"}, serveOutput{&out, started}, &errOut, cli.Deps{})
	}()
	func() {
		defer func() {
			cancel()
			if code := <-done; code != 0 {
				t.Errorf("serve: %d", code)
			}
			if t.Failed() {
				t.Logf("serve logs: %.2000s\n%.2000s", out.String(), errOut.String())
			}
		}()
		var client *api.Client
		select {
		case address := <-started:
			client = &api.Client{BaseURL: address, Actor: "pat"}
		case <-ctx.Done():
			t.Fatal("serve did not start")
		}
		waitFor := func(description string, condition func() bool) {
			t.Helper()
			for !condition() {
				select {
				case <-ctx.Done():
					t.Fatal(description)
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		waitFor("intake did not sync an item", func() bool {
			var board api.Board
			return client.Get(ctx, "/v1/board?workstream=example", &board) == nil && len(board.Items) == 1
		})
		if err := client.Post(ctx, "/v1/plan/start", "", api.PlanStartRequest{Workstream: "example"}, nil); err != nil {
			t.Fatal(err)
		}
		waitFor("publisher did not receive the planning transition", func() bool {
			data, _ := os.ReadFile(published)
			return strings.Contains(string(data), `"ref":"ACME-1"`) && strings.Contains(string(data), `"transition":"planning"`)
		})
	}()
	if logs := out.String() + errOut.String(); strings.Contains(logs, "fixture-acme") || strings.Contains(logs, "fixture-example") {
		t.Fatal("serve output leaked a token")
	}
	if logs := errOut.String(); strings.Contains(logs, "cannot tell which GitHub owner") || strings.Contains(logs, "round 1 failed") {
		t.Fatal(logs)
	}
	paths := discoveryPaths()
	for _, path := range []string{"/orgs/acme/installation", "/orgs/example/installation"} {
		if !slices.Contains(paths, path) {
			t.Fatalf("missing discovery path %q: %v", path, paths)
		}
	}
}

func TestGitHubAppPoll(t *testing.T) {
	e := newEnv(t)
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "example", Owner: "pat", PredictedTier: intp(1)}}})
	e.ok("pat", "backlog", "sync", backlog)
	e.ok("pat", "plan", "start")
	slices := e.file("slices.json", []flow.SliceSpec{{Title: "example", Repo: "acme/app"}})
	e.ok("planner", "plan", "propose", "I1", "--slices", slices)
	e.ok("pat", "plan", "approve", "I1", "--tier", "1")
	e.ok("pat", "next", "--runner", "example")
	e.ok("pat", "submit", "R1", "--branch", "example")
	appFixture(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	marker := filepath.Join(dir, "called")
	t.Setenv("GH_FIXTURE_MARKER", marker)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntest \"$GH_TOKEN\" = app-fixture && test \"$GH_ENTERPRISE_TOKEN\" = app-fixture && test \"${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}\" = unset || exit 9\ntouch \"$GH_FIXTURE_MARKER\"\nprintf '[]'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	apiURL := os.Getenv("METRONOME_GITHUB_API_URL")
	t.Setenv("METRONOME_GITHUB_API_URL", "https://api.github.com")
	deps := e.deps()
	deps.Getenv = func(name string) string {
		if name == "METRONOME_GITHUB_API_URL" {
			return apiURL
		}
		return os.Getenv(name)
	}
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), []string{"--server", "http://example.com", "--as", "pat", "github", "poll"}, &out, &notes, deps); code != 0 {
		t.Fatal("poll failed", code, notes.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("poll did not call gh", err)
	}
}

func TestGitHubAppEndpointFailure(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	appFixture(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
		json.NewEncoder(w).Encode(map[string]string{"message": r.Header.Get("Authorization") + " app-fixture"})
	}))
	defer server.Close()
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	before := e.ok("pat", "events")
	output, code := e.run("pat", "intake", "--workstream", "example", "--", "sh", "-c", `printf '%s' '{"items":[]}'`)
	if code != 1 || calls.Load() != 4 || !strings.Contains(output, "HTTP 500") || !strings.Contains(output, "nothing synced") || strings.Contains(output, "app-fixture") || strings.Contains(output, "eyJ") || e.ok("pat", "events") != before {
		t.Fatal("failed token round was not safely rejected")
	}
}

func TestGitHubAppInvalidSettings(t *testing.T) {
	e := newEnv(t)
	t.Setenv("METRONOME_GITHUB_APP_ID", "1")
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	output, code := e.run("pat", "serve", "--config", filepath.Join(e.dir, "instance.json"), "--db", filepath.Join(e.dir, "db"))
	if code != 2 || !strings.Contains(output, "METRONOME_GITHUB_APP_PRIVATE_KEY") {
		t.Fatal("partial configuration did not fail at startup")
	}
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "2")
	t.Setenv("METRONOME_GITHUB_APP_PRIVATE_KEY", "invalid-private-fixture")
	output, code = e.run("pat", "serve", "--db", filepath.Join(e.dir, "db"))
	if code != 2 || strings.Contains(output, "invalid-private-fixture") {
		t.Fatal("invalid key configuration leaked")
	}
	e.ok("pat", "board")
}
