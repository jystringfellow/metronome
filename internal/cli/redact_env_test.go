package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestServeRedactsSlackTokensAlongsideFileSecretWithoutChangingEnvironment(t *testing.T) {
	const token = "slack-token-sentinel"
	const appToken = "slack"
	const fileToken = "example-file-secret"
	clearSecretTestEnv(t)
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", token)
	t.Setenv("METRONOME_SLACK_APP_TOKEN", appToken)
	writeSecretTestFile(t, "GH_TOKEN", fileToken)
	var logs bytes.Buffer
	app := &app{errOut: &logs, now: time.Now, auth: &appAuth{getenv: func(string) string { return "" }}}
	if err := app.dispatch(t.Context(), "serve", []string{"--secret-file", "GH_TOKEN", "--config", filepath.Join(t.TempDir(), "missing.json")}); err == nil || !strings.Contains(err.Error(), "missing.json") {
		t.Fatal("serve unexpectedly accepted a missing configuration file")
	}
	if os.Getenv("METRONOME_SLACK_BOT_TOKEN") != token || slices.Contains(app.inheritedEnviron(), "METRONOME_SLACK_BOT_TOKEN="+token) {
		t.Fatal("serve changed its host environment or exposed the Slack token to children")
	}
	if os.Getenv("METRONOME_SLACK_APP_TOKEN") != appToken || slices.Contains(app.inheritedEnviron(), "METRONOME_SLACK_APP_TOKEN="+appToken) {
		t.Fatal("serve changed its host environment or exposed the Slack app token to children")
	}
	health := supervise.NewHealth(time.Now, app.redact)
	supervise.Run(t.Context(), []supervise.Loop{{
		Name: "example", Redact: app.redact, Every: time.Minute,
		Round: func(context.Context) error {
			return errors.New("diagnostic: " + token + "/" + appToken + "/" + fileToken)
		},
	}}, supervise.Options{
		Health: health, Err: &logs,
		Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	report, err := json.Marshal(health.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []string{string(report), logs.String()} {
		if strings.Contains(result, token) || strings.Contains(result, appToken) || strings.Contains(result, fileToken) ||
			!strings.Contains(result, "diagnostic: [redacted]/[redacted]/[redacted]") {
			t.Fatal("supervised health or log did not redact the Slack and file tokens")
		}
	}
}

func TestRedactSecretsDoesNotRewriteItsOwnMarker(t *testing.T) {
	if got := redactSecrets("example-bot-token and redact", []string{"example-bot-token", "redact"}); got != "[redacted] and [redacted]" {
		t.Fatalf("redaction rewrote its marker: %q", got)
	}
}

func TestEnvironmentSecretsAreRedacted(t *testing.T) {
	key := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"
	environ := []string{
		"ACME_TOKEN=tok-1234567890",
		"AZURE_DEVOPS_EXT_PAT=pat-abcdefghij",
		"EXAMPLE_PRIVATE_KEY=" + key,
		"DB_PASSWORD=hunter2hunter2",
		"SHORT_TOKEN=abc",
		"HOME=/home/pat/project",
	}
	in := "intake failed: tok-1234567890 pat-abcdefghij MIIEvQIBADANBgkqhkiG9w0BAQEFAASC hunter2hunter2 abc /home/pat/project postgres://acme:s3cret@db.example:5432/app"
	got := redactEnvironmentSecrets(in, environ)
	for _, secret := range []string{"tok-1234567890", "pat-abcdefghij", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "hunter2hunter2", "s3cret"} {
		if strings.Contains(got, secret) {
			t.Errorf("%q still contains %q", got, secret)
		}
	}
	for _, kept := range []string{" abc ", "/home/pat/project", "postgres://acme:[redacted]@db.example:5432/app"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q lost %q", got, kept)
		}
	}
}

func TestAppRedactCoversTheProcessEnvironment(t *testing.T) {
	t.Setenv("ACME_SERVICE_TOKEN", "acme-secret-value-42")
	if got := (&app{}).redact("intake failed: acme-secret-value-42"); strings.Contains(got, "acme-secret-value-42") {
		t.Fatalf("redact kept the secret: %q", got)
	}
}
