package instance

import (
	"strings"
	"testing"
	"time"
)

func TestSlackConfig(t *testing.T) {
	const valid = `{"version":1,"board_url":"https://board.example.com/board","auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","actor_domain":"EXAMPLE.COM","require_email_verified":true},"slack":{"email_domains":["example.com"]}}`
	for _, tc := range []struct{ name, old, replacement, wantError string }{
		{name: "valid"},
		{"loopback", "https://board.example.com/board", "http://[::1]:7340/board", ""},
		{"auth off", `"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","actor_domain":"EXAMPLE.COM","require_email_verified":true}`, `"auth":null`, "slack requires auth"},
		{"actor claim", `"actor_claim":"email"`, `"actor_claim":"preferred_username"`, "slack requires auth"},
		{"unverified", `"require_email_verified":true`, `"require_email_verified":false`, "slack requires auth"},
		{"empty domains", `["example.com"]`, `[]`, "email_domains must not be empty"},
		{"different domain", `["example.com"]`, `["example.net"]`, "must match auth actor_domain"},
		{"extra domain", `["example.com"]`, `["example.com","example.net"]`, "must match auth actor_domain"},
		{"uppercase domain", `["example.com"]`, `["EXAMPLE.COM"]`, "lowercase bare domains"},
		{"invalid domain", `["example.com"]`, `["example..com"]`, "lowercase bare domains"},
		{"invalid interval", `"email_domains":`, `"every":"0s","email_domains":`, "positive duration"},
		{"missing board", `"board_url":"https://board.example.com/board",`, "", "slack requires board_url"},
		{"non-loopback HTTP", "https://board.example.com/board", "http://board.example.com/board", "board_url must"},
		{"query", "/board\"", "/board?x=1\"", "board_url must"},
		{"empty query", "/board\"", "/board?\"", "board_url must"},
		{"fragment", "/board\"", "/board#\"", "board_url must"},
		{"credentials", "https://board.example.com/board", "https://pat@board.example.com/board", "board_url must"},
		{"unsafe path", "/board\"", "/a/../board\"", "board_url must"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := valid
			if tc.old != "" {
				input = strings.Replace(valid, tc.old, tc.replacement, 1)
			}
			cfg, err := Parse(strings.NewReader(input))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("wanted %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || cfg.Slack.Interval() != time.Minute || !strings.HasSuffix(cfg.BoardURL, "/board") {
				t.Fatalf("unexpected config: %+v, %v", cfg, err)
			}
		})
	}
	if _, err := parse(strings.NewReader(valid), []func(*Config){func(cfg *Config) { cfg.Auth = nil }}); err == nil {
		t.Fatal("an override that disables authentication must reject Slack config")
	}
}
