package cli

import (
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/processenv"
)

var (
	secretEnvName = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|PRIVATE_KEY|API_KEY|CREDENTIAL|(^|_)PAT$)`)
	urlPassword   = regexp.MustCompile(`(://[^/\s:@]+:)[^@\s/]+@`)
)

const minSecretLength = 8

func globalEnvSecret(value string) bool {
	return len(value) >= minSecretLength && strings.TrimSpace(value) != ""
}

func (a *app) takeSlackToken() (string, error) {
	token := a.redactSlackToken(os.Getenv(processenv.SlackBotToken))
	if err := os.Unsetenv(processenv.SlackBotToken); err != nil {
		return "", err
	}
	return token, nil
}

func (a *app) serveSlackToken() string {
	return a.redactSlackToken(a.serveGetenv(processenv.SlackBotToken))
}

func (a *app) redactSlackToken(token string) string {
	if strings.TrimSpace(token) == "" {
		return ""
	}
	a.envSecrets = append(a.environmentSecrets(), token)
	sortSecrets(a.envSecrets)
	return token
}

func (a *app) captureNotionTokens(profiles []instance.Connector, connectorSecrets *[]string) map[string]string {
	tokens := map[string]string{}
	for _, profile := range profiles {
		if profile.Kind != "notion" {
			continue
		}
		name := profile.TokenEnv
		if _, seen := tokens[name]; seen {
			continue
		}
		value := a.serveGetenv(name)
		tokens[name] = value
		if globalEnvSecret(value) {
			a.envSecrets = append(a.envSecrets, value)
			*connectorSecrets = append(*connectorSecrets, value)
		}
	}
	sortSecrets(a.envSecrets)
	return tokens
}

func environmentSecrets(environ []string) []string {
	secrets := []string{}
	for _, entry := range environ {
		name, secret, ok := strings.Cut(entry, "=")
		if !ok || !secretEnvName.MatchString(name) || !globalEnvSecret(secret) {
			continue
		}
		secrets = append(secrets, secret)
		for _, line := range strings.Split(secret, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 2*minSecretLength && line != secret {
				secrets = append(secrets, line)
			}
		}
	}
	sortSecrets(secrets)
	return secrets
}

func sortSecrets(secrets []string) {
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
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
