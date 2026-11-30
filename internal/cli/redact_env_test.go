package cli

import (
	"strings"
	"testing"
)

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
