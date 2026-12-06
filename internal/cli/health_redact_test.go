package cli

import (
	"strings"
	"testing"
)

func TestHealthRedactorPreservesFullSecretsAndMarkers(t *testing.T) {
	credential := "example-xyz-red-RED-credential"
	local := &app{
		envSecrets:  []string{"example-xyz-connector-environment"},
		credentials: &credentials{getenv: func(string) string { return "" }},
	}
	local.credentials.remember(credential)
	redact := local.healthRedactor([]string{"xyz", "red", "RED", "example-xyz-connector", ""})
	githubToken := "ghp_" + strings.Repeat("a", 8) + "xyz" + strings.Repeat("b", 25)
	runToken := "mrt_R1_" + strings.Repeat("a", 8) + "xyz" + strings.Repeat("b", 32)
	input := strings.Join([]string{
		"example-xyz-connector-environment", "example-xyz-connector", credential,
		githubToken, runToken, "xyz", "red", "RED", "[redacted]", "[REDACTED]",
	}, " / ")
	want := strings.Join([]string{
		"[redacted]", "[redacted]", "[REDACTED]", "[redacted]", "[redacted]",
		"[redacted]", "[redacted]", "[redacted]", "[redacted]", "[REDACTED]",
	}, " / ")
	if got := redact(input); got != want {
		t.Fatal("health redaction split a full secret or corrupted an existing marker")
	}
	if redact(want) != want {
		t.Fatal("health redaction is not idempotent")
	}
}
