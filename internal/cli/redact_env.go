package cli

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strconv"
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
	bot, application = a.redactSlackTokens(os.Getenv)
	botErr := os.Unsetenv(processenv.SlackBotToken)
	appErr := os.Unsetenv(processenv.SlackAppToken)
	if botErr != nil {
		return "", "", botErr
	}
	return bot, application, appErr
}

func (a *app) serveSlackTokens() (string, string) {
	return a.redactSlackTokens(a.serveGetenv)
}

func (a *app) redactSlackTokens(getenv func(string) string) (string, string) {
	a.envSecrets = a.environmentSecrets()
	read := func(name string) string {
		value := getenv(name)
		if strings.TrimSpace(value) == "" {
			return ""
		}
		a.envSecrets = append(a.envSecrets, value)
		return value
	}
	bot, application := read(processenv.SlackBotToken), read(processenv.SlackAppToken)
	sortSecrets(a.envSecrets)
	return bot, application
}

func (a *app) captureNotionTokens(profiles []instance.Connector, getenv func(string) string, connectorSecrets *[]string) map[string]string {
	tokens := map[string]string{}
	for _, profile := range profiles {
		if profile.Kind != "notion" {
			continue
		}
		name := profile.TokenEnv
		if _, seen := tokens[name]; seen {
			continue
		}
		value := getenv(name)
		tokens[name] = value
		if strings.TrimSpace(value) != "" {
			*connectorSecrets = append(*connectorSecrets, value)
		}
		if globalEnvSecret(value) {
			a.envSecrets = append(a.envSecrets, value)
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

// diagnosticSecretForms covers raw credentials and the encodings used by configuration errors.
func diagnosticSecretForms(value string) []string {
	var forms []string
	add := func(value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		quoted := strconv.Quote(value)
		encoded, _ := json.Marshal(value)
		forms = append(forms, value, quoted[1:len(quoted)-1], string(encoded[1:len(encoded)-1]))
	}
	add(value)
	if trimmed := strings.TrimSpace(value); trimmed != value {
		add(trimmed)
	}
	for _, line := range strings.Split(value, "\n") {
		if line != value && len(strings.TrimSpace(line)) >= 16 {
			add(strings.TrimSpace(line))
		}
	}
	return forms
}
