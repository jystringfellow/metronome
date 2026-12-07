package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/supervise"
)

// Exercise serve's captured connector secrets, not just a reporter supplied
// with a test redactor. EXAMPLE_FEED does not match the global secret-name rule.
func TestServeTeamNotifyCapturedBearerGapRedaction(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		for _, test := range []struct {
			name, bearer string
			overlaps     bool
		}{
			{"long", "example-health-bearer", false},
			{"short", "xyz", false},
			{"short overlaps", "xyz", true},
			{"marker overlaps", "red", true},
			{"long overlaps", "example-health-bearer", true},
		} {
			t.Run(fmt.Sprintf("mounted=%t/%s", mounted, test.name), func(t *testing.T) {
				bearer := test.bearer
				const name = "EXAMPLE_FEED"
				var extraArgs []string
				if mounted {
					serveSecretFile(t, name, bearer)
					extraArgs = []string{"--secret-file", name}
				} else {
					t.Setenv(name, bearer)
				}
				reason, safeReason := "Owner review "+bearer, "Owner review [redacted]"
				secrets := []string{bearer}
				if test.overlaps {
					environment := "example-" + bearer + "-secret-value"
					t.Setenv("EXAMPLE_TOKEN", environment)
					tokenPart := bearer
					if strings.Contains(tokenPart, "-") {
						tokenPart = "xyz"
					}
					githubToken := "ghp_" + strings.Repeat("a", 8) + tokenPart + strings.Repeat("b", 28-len(tokenPart))
					runToken := "mrt_R1_" + strings.Repeat("a", 8) + tokenPart + strings.Repeat("b", 35-len(tokenPart))
					secrets = append(secrets, environment, githubToken, runToken)
					reason = "Owner review " + strings.Join(append(append([]string(nil), secrets...), "[redacted]"), " / ")
					safeReason = "Owner review " + strings.TrimSuffix(strings.Repeat("[redacted] / ", 5), " / ")
				}
				dir := t.TempDir()
				report, err := json.Marshal(map[string]any{"routes": []any{map[string]any{
					"repo": "acme/app", "gap": map[string]string{"reason": reason},
				}}})
				if err != nil {
					t.Fatal(err)
				}
				reportPath := filepath.Join(dir, "route-report.json")
				if err := os.WriteFile(reportPath, report, 0600); err != nil {
					t.Fatal(err)
				}
				config := map[string]any{
					"version": 1, "actor": "owner", "operators": []string{"owner"},
					"connectors": []any{map[string]any{"name": "feed", "kind": "http", "allowed_prefixes": []string{"https://example.com/feed/"}, "token_envs": []string{name}}},
					"team_notify": map[string]any{
						"every": "20ms", "route_since": "2020-01-01T00:00:00Z",
						"route_command": []string{"cat", reportPath}, "command": []string{"false"},
					},
				}
				client, log, stop := startStoredLoopService(t, filepath.Join(dir, "tracker.db"), filepath.Join(dir, "config.json"), config, cli.Deps{}, extraArgs...)
				waitServeReady(t, client)
				if err := client.Post(t.Context(), "/v1/github/adopt", "", api.AdoptRequest{
					Repo: "acme/app", Number: 12, HeadRepo: "acme/app", Branch: "example", HeadSHA: strings.Repeat("a", 40), Author: "pat", Title: "Example",
				}, nil); err != nil {
					t.Fatal(err)
				}
				anonymous := api.Client{BaseURL: client.BaseURL}
				var status supervise.LoopStatus
				waitFor(t, func() bool {
					var board api.Board
					if err := anonymous.Get(t.Context(), "/v1/board", &board); err != nil {
						t.Fatal(err)
					}
					for _, loop := range board.Loops {
						if loop.Kind == "team_notify" && len(loop.Gaps) == 1 && loop.State == "healthy" && !loop.Running {
							status = loop
							return true
						}
					}
					return false
				})
				if status.Gaps[0].Reason != safeReason || !strings.HasSuffix(status.Summary, safeReason) {
					t.Fatal("captured connector bearer was not masked in gap reason and summary")
				}
				boardJSON := runLoopCLI(t, anonymous, 0, "board", "--json")
				if !strings.Contains(boardJSON, safeReason) {
					t.Fatal("CLI board exposed captured connector bearer or lost sanitized reason")
				}
				stop()
				for _, secret := range secrets {
					// Short values can occur in unrelated JSON keys or log text;
					// exact reason and summary assertions above cover those.
					if len(secret) < 8 {
						continue
					}
					for _, surface := range []string{boardJSON, log.String()} {
						if strings.Contains(strings.ReplaceAll(surface, "[redacted]", ""), secret) {
							t.Fatal("public health or serve logs exposed a secret outside redaction markers")
						}
					}
				}
			})
		}
	}
}
