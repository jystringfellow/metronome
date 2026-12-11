package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestServeStoredPublisherLifecycle(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "published.jsonl")
	leak := "ghs_" + strings.Repeat("x", 24)
	data := map[string]any{
		"version": 1, "actor": "operator", "operators": []string{"operator"},
		"commands": []any{map[string]any{
			"name": "chat", "kind": "publish",
			"command": []string{"sh", "-ec", `cat >> "$1"; echo "$2" >&2`, "sh", out, leak},
		}},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	client, logs, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	ctx := t.Context()
	published := func(ref string) int {
		body, _ := os.ReadFile(out)
		return bytes.Count(body, []byte(`"ref":"`+ref+`"`))
	}
	storedLoop := func() (supervise.LoopStatus, bool) {
		var board api.Board
		if client.Get(ctx, "/v1/board", &board) != nil {
			return supervise.LoopStatus{}, false
		}
		index := slices.IndexFunc(board.Loops, func(row supervise.LoopStatus) bool { return row.Name == "stored publisher default/chat" })
		if index < 0 {
			return supervise.LoopStatus{}, false
		}
		return board.Loops[index], true
	}
	start := func(ref, item string) {
		t.Helper()
		backlog := filepath.Join(dir, ref+".json")
		body, err := json.Marshal(api.BacklogRequest{Items: []flow.BacklogItem{{Ref: ref, Title: "Example", Owner: "owner"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backlog, body, 0o600); err != nil {
			t.Fatal(err)
		}
		runLoopCLI(t, client, 0, "backlog", "sync", "--workstream", "default", backlog)
		runLoopCLI(t, client, 0, "plan", "start", "--workstream", "default", item)
	}
	start("ACME-1", "I1")
	runLoopCLI(t, client, 0, "publisher", "add", "default", "chat", "--command", "chat", "--every", "10ms")
	waitFor(t, func() bool {
		loop, ok := storedLoop()
		return ok && loop.Kind == "publish" && loop.Origin == "stored" && loop.State == "healthy" && published("ACME-1") > 0
	})
	first := published("ACME-1")

	runLoopCLI(t, client, 0, "publisher", "pause", "default", "chat")
	waitFor(t, func() bool { _, ok := storedLoop(); return !ok })
	start("ACME-2", "I2")
	time.Sleep(200 * time.Millisecond)
	if published("ACME-2") != 0 {
		t.Fatal("paused publisher kept publishing")
	}

	runLoopCLI(t, client, 0, "publisher", "resume", "default", "chat")
	waitFor(t, func() bool { return published("ACME-2") > 0 })
	if got := published("ACME-1"); got != first {
		t.Fatalf("resumed publisher started over: ACME-1 published %d times, want %d", got, first)
	}

	runLoopCLI(t, client, 0, "publisher", "set", "default", "chat", "--batch", "1")
	waitFor(t, func() bool { return strings.Contains(logs.String(), "stored publisher default/chat replaced") })
	var since time.Time
	waitFor(t, func() bool {
		loop, ok := storedLoop()
		if ok && since.IsZero() {
			since = loop.LastRunAt
		}
		return ok && !since.IsZero() && loop.LastRunAt.After(since)
	})
	if published("ACME-1") != first || published("ACME-2") != 1 {
		t.Fatalf("changed publisher lost its position: ACME-1 %d, ACME-2 %d", published("ACME-1"), published("ACME-2"))
	}

	runLoopCLI(t, client, 0, "publisher", "remove", "default", "chat")
	waitFor(t, func() bool { _, ok := storedLoop(); return !ok })
	stop()
	if text := logs.String(); strings.Contains(text, leak) || !strings.Contains(text, "stored publisher default/chat stopped") {
		t.Fatalf("service log leaked a credential or missed the stop:\n%s", text)
	}
}

func TestServeStoredPublisherGitHubCredentials(t *testing.T) {
	appFixture(t)
	dir := t.TempDir()
	output := func(name string) string { return filepath.Join(dir, name+".jsonl") }
	script := func(token, name string) []string {
		return []string{"sh", "-ec", `test "$GH_TOKEN" = "$1"; test "${METRONOME_GITHUB_APP_PRIVATE_KEY-unset}" = unset; cat >> "$2"`, "sh", token, output(name)}
	}
	data := map[string]any{
		"version": 1, "actor": "operator", "operators": []string{"operator"},
		"commands": []any{
			map[string]any{"name": "reader", "kind": "publish", "command": script("app-read-fixture", "reader")},
			map[string]any{"name": "writer", "kind": "publish", "github_permissions": "write", "command": script("app-fixture", "writer")},
			map[string]any{"name": "leaker", "kind": "publish", "command": []string{"sh", "-ec", `cat >/dev/null; printf '"%s"' "$GH_TOKEN" > "$METRONOME_PUBLISHER_STATE"; echo "$GH_TOKEN" >&2`}},
		},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"},
			"publish": []any{
				map[string]any{"name": "board", "every": "10ms", "command": script("app-read-fixture", "board")},
				map[string]any{"name": "board-writer", "every": "10ms", "github_permissions": "write", "command": script("app-fixture", "board-writer")},
			}}},
	}
	client, logs, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	ctx := t.Context()
	backlog := filepath.Join(dir, "backlog.json")
	body, err := json.Marshal(api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backlog, body, 0o600); err != nil {
		t.Fatal(err)
	}
	runLoopCLI(t, client, 0, "backlog", "sync", "--workstream", "default", backlog)
	runLoopCLI(t, client, 0, "plan", "start", "--workstream", "default", "I1")
	for _, name := range []string{"reader", "writer", "leaker"} {
		runLoopCLI(t, client, 0, "publisher", "add", "default", name, "--command", name, "--every", "10ms")
	}
	published := func(name string) bool {
		body, _ := os.ReadFile(output(name))
		return bytes.Contains(body, []byte(`"ref":"ACME-1"`))
	}
	var leaker supervise.LoopStatus
	waitFor(t, func() bool {
		var board api.Board
		if client.Get(ctx, "/v1/board", &board) != nil {
			return false
		}
		index := slices.IndexFunc(board.Loops, func(row supervise.LoopStatus) bool { return row.Name == "stored publisher default/leaker" })
		if index < 0 {
			return false
		}
		leaker = board.Loops[index]
		return published("board") && published("board-writer") && published("reader") && published("writer") && leaker.LastError != ""
	})
	if !strings.Contains(leaker.LastError, "state contains the GitHub App token; cursor stays at 0") || strings.Contains(leaker.LastError, "app-read-fixture") {
		t.Fatalf("leaking publisher error = %q", leaker.LastError)
	}
	var batch api.PublishBatch
	if err := client.Get(ctx, "/v1/workstreams/default/publishers/leaker/batch?limit=100", &batch); err != nil || batch.Cursor != 0 || bytes.Contains(batch.State, []byte("app-read-fixture")) {
		t.Fatalf("leaking publisher advanced or stored the token: %+v, %v", batch, err)
	}
	listing := runLoopCLI(t, client, 0, "publisher", "list", "default", "--json")
	stop()
	for _, text := range []string{logs.String(), listing} {
		if strings.Contains(text, "app-read-fixture") || strings.Contains(text, "app-fixture") {
			t.Fatalf("GitHub App token leaked:\n%s", text)
		}
	}
}

func TestServeStoredPublisherRechecksGitHubOwnerPin(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	command := map[string]any{"name": "chat", "kind": "publish", "github_owner": "acme", "command": []string{"sh", "-ec", `cat >/dev/null`}}
	data := map[string]any{
		"version": 1, "actor": "operator", "operators": []string{"operator"},
		"commands":    []any{command},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	runLoopCLI(t, client, 0, "publisher", "add", "default", "chat", "--command", "chat", "--every", "1h", "--github-owner", "acme")
	stop()
	for pin, want := range map[string]string{"other": "command chat pins github_owner other", "": "command chat does not set github_owner"} {
		if pin == "" {
			delete(command, "github_owner")
		} else {
			command["github_owner"] = pin
		}
		client, logs, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
		var row supervise.LoopStatus
		waitFor(t, func() bool {
			var board api.Board
			if client.Get(t.Context(), "/v1/board", &board) != nil {
				return false
			}
			index := slices.IndexFunc(board.Loops, func(loop supervise.LoopStatus) bool { return loop.Name == "stored publisher default/chat" })
			if index < 0 {
				return false
			}
			row = board.Loops[index]
			return true
		})
		stop()
		if row.State != "stopped" || !row.LastRunAt.IsZero() || !strings.Contains(row.LastError, want) {
			t.Fatalf("pin %q: stored publisher with a stale owner = %+v", pin, row)
		}
		if strings.Contains(logs.String(), "stored publisher default/chat started") {
			t.Fatalf("pin %q: stored publisher started with a stale owner:\n%s", pin, logs.String())
		}
	}
}
