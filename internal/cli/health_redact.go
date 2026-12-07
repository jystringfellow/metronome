package cli

import (
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

// healthRedactor masks full secrets and token patterns before short connector
// bearers can split them. Short bearers must also leave redaction markers intact.
func (a *app) healthRedactor(connectorSecrets []string) func(string) string {
	secrets := slices.Clone(a.environmentSecrets())
	var short []string
	for _, secret := range connectorSecrets {
		if len(secret) >= minSecretLength {
			secrets = append(secrets, secret)
		} else if secret != "" {
			short = append(short, secret)
		}
	}
	sortSecrets(secrets)
	sortSecrets(short)
	pairs := []string{"[redacted]", "[redacted]", "[REDACTED]", "[REDACTED]"}
	for _, secret := range short {
		pairs = append(pairs, secret, "[redacted]")
	}
	replacer := strings.NewReplacer(pairs...)
	return func(text string) string {
		return replacer.Replace(flow.RedactRunTokens(a.redactWithSecrets(text, secrets)))
	}
}
