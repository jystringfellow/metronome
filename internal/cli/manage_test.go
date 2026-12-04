package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/cli"
)

func TestManageOneRound(t *testing.T) {
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
	t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	path := filepath.Join(e.dir, "context-path")
	token := "ghs_" + strings.Repeat("x", 24)
	out, stderr, code := e.runOutput("pat", "manage", "--workstream", "example", "--", "sh", "-ec", `
		test "${METRONOME_SLACK_BOT_TOKEN-unset}" = unset
		test "${METRONOME_SLACK_APP_TOKEN-unset}" = unset
		test "$METRONOME_WORKSTREAM" = example
		test "$(cat "$METRONOME_CONTEXT")" = '{"workstream":"example","repos":[],"items":[]}'
		printf '%s' "$METRONOME_CONTEXT" > "$1"
		printf '{"summary":"ready","notes":["first\\nnote","second %s"]}' "$2"
	`, "sh", path, token)
	if code != 0 || stderr != "" || out != "summary: ready\nnote: first note\nnote: second [redacted]\n" {
		t.Fatal(code, out, stderr)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(file)); !os.IsNotExist(err) {
		t.Fatalf("context file was not removed: %v", err)
	}
}

func TestManageRoundAndUsageErrors(t *testing.T) {
	e := newEnv(t)
	base := []string{"manage", "--workstream", "default", "--", "sh", "-c"}
	for _, tt := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"exit", append(slices.Clone(base), "exit 3"), 1, "command exited 3"},
		{"trailing", append(slices.Clone(base), `printf '%s' '{} {}'`), 1, "expected exactly one JSON value"},
		{"null", append(slices.Clone(base), `printf '%s' '{"notes":[null]}'`), 1, "notes must be an array of strings"},
		{"request ID", append([]string{"--request-id", "x"}, append(slices.Clone(base), "exit 0")...), 2, "does not accept --request-id"},
		{"no separator", []string{"manage", "--workstream", "default", "true"}, 2, "give -- CMD"},
		{"no workstream", []string{"manage", "--", "true"}, 2, "--workstream NAME is required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, stderr, code := e.runOutput("pat", tt.args...)
			if code != tt.code || out != "" || !strings.Contains(stderr, tt.want) {
				t.Fatal(code, out, stderr)
			}
		})
	}
}

func TestManageRefusesScheduledManager(t *testing.T) {
	client, _ := startManagerServe(t, ":memory:",
		scheduledManager("example", "1h", 1, "exit 1"),
		scheduledManager("team", "1h", 3, "exit 0"),
	)
	path := filepath.Join(t.TempDir(), "ran")
	for _, tt := range []struct{ ws, state string }{{"example", "stopped"}, {"team", "healthy"}} {
		waitManagerState(t, client, tt.ws, tt.state)
		base := []string{"--server", client.BaseURL, "--as", "pat", "manage", "--workstream", tt.ws}
		command := []string{"--", "sh", "-ec", `echo run >> "$1"`, "sh", path}
		var out, stderr bytes.Buffer
		if code := cli.Run(t.Context(), append(slices.Clone(base), command...), &out, &stderr); code != 1 ||
			!strings.Contains(stderr.String(), "manager "+tt.ws) || !strings.Contains(stderr.String(), tt.state) {
			t.Fatal(code, out.String(), stderr.String())
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("refused child ran: %v", err)
		}
	}
	var out, stderr bytes.Buffer
	if code := cli.Run(t.Context(), []string{"--server", client.BaseURL, "--as", "pat", "manage", "--workstream", "example", "--force",
		"--", "sh", "-ec", `echo run >> "$1"`, "sh", path}, &out, &stderr); code != 0 {
		t.Fatal(code, out.String(), stderr.String())
	}
	if runs, err := os.ReadFile(path); err != nil || string(runs) != "run\n" {
		t.Fatalf("forced child did not run exactly once: %q, %v", runs, err)
	}
}
