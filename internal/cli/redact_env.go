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

func (a *app) takeSlackTokens() (bot, application string, err error) {
	a.envSecrets = a.environmentSecrets()
	take := func(name string) (string, error) {
		value := os.Getenv(name)
		if strings.TrimSpace(value) == "" {
			value = ""
		} else {
			a.envSecrets = append(a.envSecrets, value)
		}
		return value, os.Unsetenv(name)
	}
	bot, botErr := take(processenv.SlackBotToken)
	application, appErr := take(processenv.SlackAppToken)
	sort.Slice(a.envSecrets, func(i, j int) bool { return len(a.envSecrets[i]) > len(a.envSecrets[j]) })
	if botErr != nil {
		return "", "", botErr
	}
	return bot, application, appErr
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
		value := a.secretLookup(name)
		tokens[name] = value
		if globalEnvSecret(value) {
			a.envSecrets = append(a.envSecrets, value)
			*connectorSecrets = append(*connectorSecrets, value)
		}
		if _, delivered := a.fileSecrets[name]; !delivered {
			_ = os.Unsetenv(name)
		}
	}
	sort.Slice(a.envSecrets, func(i, j int) bool { return len(a.envSecrets[i]) > len(a.envSecrets[j]) })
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
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return secrets
}

func redactSecrets(value string, secrets []string) string {
	var replacements []string
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			replacements = append(replacements, secret, "[redacted]")
		}
	}
	if len(replacements) != 0 {
		value = strings.NewReplacer(replacements...).Replace(value)
	}
	if strings.Contains(value, "://") {
		value = urlPassword.ReplaceAllString(value, "${1}[redacted]@")
	}
	return value
}

func redactEnvironmentSecrets(value string, environ []string) string {
	return redactSecrets(value, environmentSecrets(environ))
}
