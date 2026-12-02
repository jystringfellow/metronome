package cli

import (
	"regexp"
	"sort"
	"strings"
)

var (
	secretEnvName = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|PRIVATE_KEY|API_KEY|CREDENTIAL|(^|_)PAT$)`)
	urlPassword   = regexp.MustCompile(`(://[^/\s:@]+:)[^@\s/]+@`)
)

const minSecretLength = 8

func environmentSecrets(environ []string) []string {
	secrets := []string{}
	for _, entry := range environ {
		name, secret, ok := strings.Cut(entry, "=")
		if !ok || len(secret) < minSecretLength || !secretEnvName.MatchString(name) {
			continue
		}
		secrets = append(secrets, secret)
		for _, line := range strings.Split(secret, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 2*minSecretLength && line != secret {
				secrets = append(secrets, line)
			}
		}
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return secrets
}

func redactSecrets(value string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			value = strings.ReplaceAll(value, secret, "[redacted]")
		}
	}
	if strings.Contains(value, "://") {
		value = urlPassword.ReplaceAllString(value, "${1}[redacted]@")
	}
	return value
}

func redactEnvironmentSecrets(value string, environ []string) string {
	return redactSecrets(value, environmentSecrets(environ))
}
