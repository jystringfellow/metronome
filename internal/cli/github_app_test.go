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
	"github.com/jystringfellow/metronome/internal/instance"
)

func appFixture(t *testing.T) *atomic.Int32 {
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
	var projectReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/2" && r.Method == "GET" {
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","organization_projects":"write"}}`)
			return
		}
		if r.URL.Path != "/app/installations/2/access_tokens" || r.Method != "POST" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("unexpected token request")
		}
		if mintFixture(t, w, r, "app-fixture", "app-read-fixture")["organization_projects"] == "read" {
			projectReads.Add(1)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	return &projectReads
}

func mintFixture(t *testing.T, w http.ResponseWriter, r *http.Request, full, read string) map[string]string {
	t.Helper()
	result := map[string]any{"token": full, "expires_at": time.Now().Add(time.Hour)}
	var body struct{ Permissions map[string]string }
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Permissions) == 0 {
			t.Error("expected scoped token request", err)
		}
		result["token"], result["permissions"] = read, body.Permissions
	}
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(result)
	return body.Permissions
}

func TestGitHubAppIntakeAndPublish(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	appFixture(t)
	base := []string{"intake", "--workstream", "example", "--", "sh", "-c"}
	shape := "ghs_" + strings.Repeat("x", 20) + " eyJexample.payload.signature"
	output := e.ok("pat", append(base, `test "$GH_TOKEN" = app-read-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; echo "$GH_TOKEN" >&2; printf '{"items":[{"ref":"ACME-1","title":"%s","owner":"pat"}]}' "$1"`, "sh", shape)...)
	if strings.Contains(output, "app-read-fixture") || !strings.Contains(output, "[redacted]") {
		t.Fatal("intake output leaked or missing redaction")
	}
	if items := e.board().Items; len(items) != 1 || items[0].Title != shape {
		t.Fatal("unrelated token-shaped intake content was not preserved")
	}
	before := e.ok("pat", "events")
	output, code := e.run("pat", append(base, `printf '{"items":[{"ref":"ACME-2","title":"%s","owner":"pat"}]}' "$GH_TOKEN"`)...)
	if code != 1 || strings.Contains(output, "app-read-fixture") || !strings.Contains(output, "nothing synced") || e.ok("pat", "events") != before {
		t.Fatal("intake accepted secret output")
	}
	e.ok("pat", "plan", "start", "--workstream", "example")
	publish := []string{"publish", "--workstream", "example", "--name", "board", "--", "sh", "-c"}
	output, code = e.run("pat", append(publish, `test "$GH_TOKEN" = app-read-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset || exit 9; printf '%s' "$GH_TOKEN" >&2; printf '"%s"' "$GH_TOKEN" > "$METRONOME_PUBLISHER_STATE"`)...)
	if code != 1 || strings.Contains(output, "app-read-fixture") || !strings.Contains(output, "cursor stays") || !strings.Contains(output, "[redacted]") {
		t.Fatal("publisher accepted secret state or leaked output")
	}
	var batch api.PublishBatch
	client := api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: e.http}
	if err := client.Get(context.Background(), "/v1/workstreams/example/publishers/board/batch?limit=100", &batch); err != nil || batch.Cursor != 0 || len(batch.Transitions) == 0 || bytes.Contains(batch.State, []byte("app-read-fixture")) {
		t.Fatal("publisher state or cursor changed", err)
	}
	e.ok("pat", append(publish, `test "$GH_TOKEN" = app-read-fixture && test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset && cat >/dev/null`)...)
	e.ok("pat", "intake", "--workstream", "example", "--github-permissions", "write", "--", "sh", "-ec", `test "$GH_TOKEN" = app-fixture; printf '%s' '{"items":[]}'`)
	e.ok("pat", "publish", "--workstream", "example", "--name", "writer", "--github-permissions", "write", "--", "sh", "-ec", `test "$GH_TOKEN" = app-fixture; cat >/dev/null`)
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
	e.ok("pat", append(slices.Clone(base), `test "$GH_TOKEN" = app-read-fixture; test "$GITHUB_TOKEN" = app-read-fixture; test "$GH_ENTERPRISE_TOKEN" = app-read-fixture; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset`)...)
	e.ok("pat", "manage", "--workstream", "default", "--github-permissions", "write", "--", "sh", "-ec", `test "$GH_TOKEN" = app-fixture; test "$GITHUB_TOKEN" = app-fixture`)
	for _, script := range []string{
		`printf '{"summary":"%s"}' "$GH_TOKEN"`,
		`test "$GH_TOKEN" = app-read-fixture; printf '%s' '{"notes":["\u0061pp-read-fixture"]}'`,
	} {
		output, code := e.run("pat", append(slices.Clone(base), script)...)
		if code != 1 || strings.Contains(output, "app-read-fixture") || !strings.Contains(output, "command output contains the GitHub App token") {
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
	scheduled := scheduledManager("example", "1h", 3, script, "fixture-acme-read")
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
		{"--github-owner", "example", "--", "sh", "-ec", script, "sh", "fixture-example-read"},
		{"--", "sh", "-ec", `test "${GH_TOKEN-unset}" = unset; test "${GITHUB_TOKEN-unset}" = unset`},
		{"--github-permissions", "write", "--", "sh", "-ec", `test "${GH_TOKEN-unset}" = unset; test "${GITHUB_TOKEN-unset}" = unset`},
		{"--github-owner", "example", "--github-permissions", "write", "--", "sh", "-ec", script, "sh", "fixture-example-full"},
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
		case "/app/installations/11", "/app/installations/22":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write"}}`)
		case "/app/installations/11/access_tokens", "/app/installations/22/access_tokens":
			token := "fixture-acme-read"
			if strings.Contains(r.URL.Path, "/22/") {
				token = "fixture-example-read"
			}
			mintFixture(t, w, r, strings.TrimSuffix(token, "-read")+"-full", token)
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
		{"intake", "--workstream", "example", "--", "sh", "-c", script, "sh", "fixture-acme-read", "--repo=ACME/app"},
		{"intake", "--workstream", "example", "--github-owner", "example", "--", "sh", "-c", script, "sh", "fixture-example-read"},
	} {
		output := e.ok("pat", args...)
		if !strings.Contains(output, "[redacted]") || strings.Contains(output, "fixture-acme-read") || strings.Contains(output, "fixture-example-read") {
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
	e.ok("pat", "publish", "--workstream", "example", "--name", "board", "--", "sh", "-c", `test "$GH_TOKEN" = fixture-example-read && cat >/dev/null`, "sh", "--project", "example/3")
}

func TestGitHubAppDiscoveryServe(t *testing.T) {
	for _, permissions := range []string{"read", "write"} {
		t.Run(permissions, func(t *testing.T) {
			setting := permissions
			if setting == "read" {
				setting = ""
			}
			testGitHubAppDiscoveryServe(t, setting, permissions)
		})
	}
}

func TestGitHubAppServeSecretFile(t *testing.T) {
	appFixture(t)
	const name = "METRONOME_GITHUB_APP_PRIVATE_KEY"
	key := os.Getenv(name)
	dir := t.TempDir()
	config := map[string]any{"version": 1, "actor": "operator"}
	appLine := func(log string) string {
		for _, line := range strings.Split(log, "\n") {
			if strings.HasPrefix(line, "github app:") {
				return line
			}
		}
		t.Fatal("missing GitHub App startup line")
		return ""
	}
	client, log, stop := startStoredLoopService(t, filepath.Join(dir, "env.db"), filepath.Join(dir, "config.json"), config, cli.Deps{})
	waitServeReady(t, client)
	stop()
	want := appLine(log.String())
	serveSecretFile(t, name, key)
	client, log, stop = startStoredLoopService(t, filepath.Join(dir, "file.db"), filepath.Join(dir, "config.json"), config, cli.Deps{}, "--secret-file", name)
	waitServeReady(t, client)
	stop()
	if appLine(log.String()) != want || strings.Contains(log.String(), key) {
		t.Fatal("file-delivered key changed App startup or was logged")
	}
}

func testGitHubAppDiscoveryServe(t *testing.T, setting, suffix string) {
	appFixture(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	server, discoveryPaths := discoveryServer(t)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	dir := t.TempDir()
	db, config, published := filepath.Join(dir, "metronome.db"), filepath.Join(dir, "instance.json"), filepath.Join(dir, "published")
	if suffix == "write" {
		suffix = "full"
	}
	intake, _ := json.Marshal([]string{"sh", "-ec", `test "$GH_TOKEN" = "fixture-acme-$1"; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset; printf '%s' '{"items":[{"ref":"ACME-1","title":"example","owner":"pat"}]}'`, "sh", suffix})
	manager, _ := json.Marshal([]string{"sh", "-ec", `test "$GH_TOKEN" = "fixture-acme-$1"; test "$GITHUB_TOKEN" = "$GH_TOKEN"; touch "$2"`, "sh", suffix, published + ".manager"})
	publish, _ := json.Marshal([]string{"sh", "-ec", `test "$GH_TOKEN" = "fixture-example-$2"; cat >> "$1"`, "sh", published, suffix})
	text := fmt.Sprintf(`{"version":1,"actor":"pat","workstreams":[{"name":"example","intake":{"every":"10ms","github_owner":"acme","github_permissions":%q,"command":%s},"manager":{"every":"10ms","github_owner":"acme","github_permissions":%q,"command":%s},"publish":[{"name":"board","every":"10ms","github_owner":"example","github_permissions":%q,"command":%s}]}]}`, setting, intake, setting, manager, setting, publish)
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
		waitFor("manager did not receive the requested token", func() bool {
			_, err := os.Stat(published + ".manager")
			return err == nil
		})
	}()
	if logs := out.String() + errOut.String(); strings.Contains(logs, "fixture-acme-"+suffix) || strings.Contains(logs, "fixture-example-"+suffix) {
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

func TestGitHubAppRegisteredIntake(t *testing.T) {
	appFixture(t)
	dir := t.TempDir()
	var commands []any
	for _, setting := range []string{"", "write"} {
		name, want := "reader", "app-read-fixture"
		if setting == "write" {
			name, want = "writer", "app-fixture"
		}
		commands = append(commands, map[string]any{"name": name, "kind": "intake", "github_permissions": setting,
			"command": []string{"sh", "-ec", `test "$GH_TOKEN" = "$1"; touch "$2"; printf '%s' '{"items":[]}'`, "sh", want, filepath.Join(dir, name)}})
	}
	data := map[string]any{"version": 1, "actor": "operator", "commands": commands,
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "instance.json"), data, cli.Deps{})
	for _, name := range []string{"reader", "writer"} {
		runLoopCLI(t, client, 0, "source", "add", "default", name, "--command", name, "--every", "1h")
		waitFor(t, func() bool {
			_, err := os.Stat(filepath.Join(dir, name))
			return err == nil
		})
	}
}

func TestGitHubAppBuiltinPublisherIdentity(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	e.ok("pat", "intake", "--workstream", "example", "--", "printf", "%s", `{"items":[{"ref":"ACME-1","title":"example","owner":"pat"}]}`)
	e.ok("pat", "plan", "start", "--workstream", "example")
	appFixture(t)
	dir := t.TempDir()
	self := filepath.Join(dir, "self")
	other := filepath.Join(dir, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{self, filepath.Join(other, "metronome")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\ntest \"$GH_TOKEN\" = \"$WANT_TOKEN\"\ncat >/dev/null\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(self, filepath.Join(dir, "metronome")); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	for _, tc := range []struct {
		name, dir, permissions string
		self, command          []string
		full                   bool
	}{
		{"prefix", dir, "", []string{self, "helper"}, []string{self, "helper", "github", "publish"}, true},
		{"global", dir, "", []string{self, "helper"}, []string{self, "helper", "--server", "http://example.com", "--as=pat", "--request-id", "request", "github", "publish"}, true},
		{"bare", dir, "", []string{self}, []string{"metronome", "github", "publish"}, true},
		{"different", other, "", []string{self}, []string{"metronome", "github", "publish"}, false},
		{"partial", dir, "", []string{self, "helper"}, []string{self, "github", "publish"}, false},
		{"shell", dir, "", []string{self}, []string{"sh", "-c", "metronome github publish"}, false},
		{"explicit", dir, "read", []string{self}, []string{self, "github", "publish"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.dir+string(os.PathListSeparator)+path)
			want := "app-read-fixture"
			if tc.full {
				want = "app-fixture"
			}
			t.Setenv("WANT_TOKEN", want)
			deps := e.deps()
			deps.Self = tc.self
			args := []string{"--server", e.serverURL(), "--as", "pat", "publish", "--workstream", "example", "--name", tc.name, "--github-permissions=" + tc.permissions, "--"}
			var out bytes.Buffer
			if code := cli.RunWithDeps(t.Context(), append(args, tc.command...), &out, &out, deps); code != 0 {
				t.Fatalf("publisher exited %d: %s", code, out.String())
			}
		})
	}
	for _, command := range []string{"follow-ups", "flakes"} {
		t.Setenv("WANT_TOKEN", "app-read-fixture")
		deps := e.deps()
		deps.Self = []string{self}
		var out bytes.Buffer
		if code := cli.RunWithDeps(t.Context(), as("pat", "manage", "--workstream", "example", "--", self, "github", command), &out, &out, deps); code != 0 {
			t.Fatalf("manager exited %d: %s", code, out.String())
		}
	}
}

func TestGitHubPermissionsFlagValidation(t *testing.T) {
	for _, command := range []string{"intake", "manage", "publish"} {
		var out bytes.Buffer
		if code := cli.Run(t.Context(), []string{command, "--workstream", "default", "--github-permissions", "admin", "--", "true"}, &out, &out); code != 2 || !strings.Contains(out.String(), "invalid --github-permissions") {
			t.Errorf("%s: code %d, %s", command, code, out.String())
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

func TestGitHubAppProjectlessCommentPairDiscovery(t *testing.T) {
	appFixture(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "")
	server, paths := discoveryServer(t)
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	dir := t.TempDir()
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_COMMENT_CLAIM", filepath.Join(dir, "claim"))
	script := `#!/bin/sh
set -eu
case "$2" in
 --paginate)
  case "$3" in
   repos/acme/app/issues\?*)
    test "$GH_TOKEN" = fixture-acme-read
    printf '%s' '[{"number":1,"title":"Example","comments":0}]'
    ;;
   repos/acme/app/issues/1/comments\?*)
    test "$GH_TOKEN" = fixture-acme-full
    printf '%s' '[]'
    ;;
   *) exit 9;;
  esac
  ;;
 graphql)
  test "$GH_TOKEN" = fixture-acme-read
  printf '%s' '{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}'
  ;;
 repos/acme/app/issues/1)
  test "$GH_TOKEN" = fixture-acme-full
  printf '%s' '{"number":1,"state":"open"}'
  ;;
 repos/acme/app/issues/1/comments)
  test "$GH_TOKEN" = fixture-acme-full
  test "$4" = 'body=/metronome claim team'
  printf '%s' 'claimed' > "$EXAMPLE_COMMENT_CLAIM"
  printf '%s' '{"user":{"login":"example-app[bot]"}}'
  ;;
 *) exit 9;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	profile := instance.Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", ClaimLogin: "example-app[bot]", Publish: true, Repos: []string{"acme/app"}}
	data := map[string]any{"version": 1, "actor": "operator", "connectors": []instance.Connector{profile}, "workstreams": []any{map[string]any{"name": "default", "owners": []string{"pat"}}}}
	client, log, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{Self: []string{os.Args[0], "metronome"}})
	defer stop()
	client.Actor = "pat"
	runLoopCLI(t, client, 0, "source", "add", "default", "incoming", "--command", "issues", "--every", "50ms", "--param", "repo=acme/app", "--param", "owner=pat", "--param", "comment_claims=write")
	waitFor(t, func() bool {
		var board api.Board
		return client.Get(t.Context(), "/v1/board", &board) == nil && len(board.Items) == 1
	})
	runLoopCLI(t, client, 0, "plan", "start", "I1")
	planner := client
	planner.Actor = "planner"
	if err := planner.Post(t.Context(), "/v1/items/I1/plan/propose", "", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}, nil); err != nil {
		t.Fatal(err)
	}
	runLoopCLI(t, client, 0, "plan", "approve", "I1", "--tier", "1")
	runLoopCLI(t, client, 0, "next", "--runner", "team", "--slice", "I1.1")
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "claim")) })
	stop()
	if !slices.Contains(paths(), "/orgs/acme/installation") || strings.Contains(log.String(), "fixture-acme-") {
		t.Fatal("incorrect discovery or credential leak", paths(), log.String())
	}
}
