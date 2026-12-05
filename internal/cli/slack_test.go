package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSlackCommandDisabledWithoutEffectiveAuth(t *testing.T) {
	t.Setenv("USER", "")
	t.Setenv("METRONOME_ACTOR", "")
	const config = `{"version":1,"actor":"pat","board_url":"https://board.example.com/board","auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","require_email_verified":true},"slack":{"email_domains":["example.com"]}}`
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		args       []string
	}{
		{"auth override", "slack requires auth", []string{"serve", "--config", path, "--auth-issuer="}},
		{"blank token", "slack requires METRONOME_SLACK_BOT_TOKEN", []string{"serve", "--config", path}},
		{"diagnostic without app token", "slack check requires METRONOME_SLACK_APP_TOKEN", []string{"slack", "check", "--config", path, "--email", "pat@example.com"}},
		{"diagnostic without Slack", "slack check requires a slack block", nil},
		{"diagnostic without auth", "slack requires auth", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			if args == nil {
				data := `{"version":1}`
				if tc.name == "diagnostic without auth" {
					data = `{"version":1,"board_url":"https://board.example.com/board","slack":{"email_domains":["example.com"]}}`
				}
				probe := filepath.Join(t.TempDir(), "probe.json")
				if err := os.WriteFile(probe, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				args = []string{"slack", "check", "--config", probe, "--email", "pat@example.com"}
			}
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
			t.Setenv("METRONOME_SLACK_APP_TOKEN", "")
			if tc.name == "blank token" {
				t.Setenv("METRONOME_SLACK_BOT_TOKEN", "    ")
			}
			var diagnostics strings.Builder
			if code := Run(t.Context(), args, io.Discard, &diagnostics); code != 2 || !strings.Contains(diagnostics.String(), tc.want) {
				t.Fatalf("expected %q, got exit %d: %s", tc.want, code, diagnostics.String())
			}
		})
	}
	t.Run("legacy bot-only serve", func(t *testing.T) {
		t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
		t.Setenv("METRONOME_SLACK_APP_TOKEN", "")
		var diagnostics strings.Builder
		args := []string{"serve", "--config", path, "--db", filepath.Join(t.TempDir(), "test.db"), "--addr", "no-port"}
		if code := Run(t.Context(), args, io.Discard, &diagnostics); code != 1 || !strings.Contains(diagnostics.String(), "missing port in address") {
			t.Fatalf("bot-only configuration did not reach the listener: exit %d: %s", code, diagnostics.String())
		}
	})
}
