package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/processenv"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/validation"
)

var errShortNotionBearer = fmt.Errorf("Notion token environment variable must contain at least %d bytes", minSecretLength)

func (a *app) configCheck(args []string) error {
	if len(args) == 0 || args[0] != "check" {
		return usagef("want config check FILE; run metronome help")
	}
	fs := newFlags("config check")
	startup := instanceStartupFlags(fs)
	if err := parse(fs, args[1:], 1); err != nil {
		return usagef("invalid arguments; run metronome help")
	}
	path := fs.Arg(0)
	startup.configPath = &path
	data, err := instance.ReadConfig(path)
	if err != nil {
		fmt.Fprintln(a.errOut, "<root>: cannot read target configuration file")
		return exitStatus(1)
	}
	startup.snapshot.Config, startup.snapshot.ConfigPresent = data, true
	startup.original = os.Environ()
	startup.checking = true
	startup.snapshot.Entries = make(map[string]secretenv.Entry, len(startup.original))
	for _, entry := range startup.original {
		name, value, found := strings.Cut(entry, "=")
		if found {
			startup.snapshot.Entries[name] = secretenv.Entry{Value: value, Set: true}
		}
	}
	a.startup = startup
	issues := &validation.Issues{All: true}
	a.fileSecrets = collectSecretFiles(startup.secretNames, func(name string) (string, bool) {
		entry := startup.snapshot.Entries[name]
		return entry.Value, entry.Set
	}, func(name string) (string, error) {
		return readSecretFile(name, startup.snapshot.Entries[name+"_FILE"].Value)
	}, issues)
	redactionEnv := append([]string(nil), startup.original...)
	for name, value := range a.fileSecrets {
		redactionEnv = append(redactionEnv, name+"="+value)
	}
	a.envSecrets = environmentSecrets(redactionEnv)
	a.useCapturedAppEnv()
	_, _ = a.validateBeforeDB(startup, issues)
	if len(issues.List) != 0 {
		redact := a.configDiagnosticRedactor(startup)
		for _, issue := range issues.List {
			if issue.Err == errShortNotionBearer {
				// Both the indexed path and this diagnostic are authored text.
				// Masking short bearers here can obscure the problem itself.
				fmt.Fprintf(a.errOut, "%s: %s\n", issue.Path, errShortNotionBearer)
				continue
			}
			message := issue.Safe
			if message == "" {
				message = issue.Err.Error()
			}
			fmt.Fprintf(a.errOut, "%s: %s\n", redact(issue.Path), redact(message))
		}
		return exitStatus(3)
	}
	var membersConfig struct {
		Workstreams []struct {
			Members []string `json:"members"`
		} `json:"workstreams"`
	}
	if json.Unmarshal(data, &membersConfig) == nil {
		for index, ws := range membersConfig.Workstreams {
			if len(ws.Members) > 0 {
				fmt.Fprintf(a.errOut, "warning: workstreams[%d].members no longer grants driver eligibility or permissions; use collaborators\n", index)
			}
		}
	}
	fmt.Fprintln(a.out, "configuration ok")
	return nil
}

func (a *app) configDiagnosticRedactor(startup *serveStartup) func(string) string {
	var secrets []string
	addForm := func(value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		quoted := strconv.Quote(value)
		encoded, _ := json.Marshal(value)
		secrets = append(secrets, value, quoted[1:len(quoted)-1], string(encoded[1:len(encoded)-1]))
	}
	add := func(value string) {
		addForm(value)
		if trimmed := strings.TrimSpace(value); trimmed != value {
			addForm(trimmed)
		}
		for _, line := range strings.Split(value, "\n") {
			if line != value && len(strings.TrimSpace(line)) >= 16 {
				addForm(strings.TrimSpace(line))
			}
		}
	}
	for _, entry := range startup.original {
		name, value, _ := strings.Cut(entry, "=")
		if knownServeCredential(name) || secretEnvName.MatchString(name) {
			add(value)
		}
	}
	var refs struct {
		Connectors []struct {
			TokenEnvs []string `json:"token_envs"`
			TokenEnv  string   `json:"token_env"`
		} `json:"connectors"`
	}
	_ = json.Unmarshal(startup.snapshot.Config, &refs)
	for _, profile := range refs.Connectors {
		for _, name := range append(profile.TokenEnvs, profile.TokenEnv) {
			add(a.serveGetenv(name))
		}
	}
	for _, name := range startup.secretNames {
		add(startup.snapshot.Entries[name].Value)
		add(startup.snapshot.Entries[name+"_FILE"].Value)
	}
	for _, value := range a.fileSecrets {
		add(value)
	}
	db := a.serveGetenv(*startup.dbEnv)
	add(db)
	direct, _ := dbFlagSelection(startup.fs, "db", "db-env")
	if direct {
		add(*startup.dbPath)
	}
	for _, value := range []string{db, *startup.dbPath} {
		if uri, err := url.Parse(value); err == nil && uri.User != nil {
			add(uri.User.Username())
			password, _ := uri.User.Password()
			add(password)
			add(uri.User.String())
		}
	}
	for _, name := range []string{appKeyEnv, appKeyEnv + "_FILE"} {
		add(a.auth.getenv(name))
	}
	for _, name := range []string{appKeyEnv, appKeyEnv + "_FILE", processenv.SlackBotToken, processenv.SlackAppToken} {
		add(a.serveGetenv(name))
	}
	for _, value := range startup.diagnosticSecrets {
		add(value)
	}
	slices.SortFunc(secrets, func(left, right string) int {
		if bySize := cmp.Compare(len(right), len(left)); bySize != 0 {
			return bySize
		}
		return strings.Compare(left, right)
	})
	secrets = slices.Compact(secrets)
	return func(value string) string {
		value = redactSecrets(value, secrets)
		return strings.Map(func(char rune) rune {
			if unicode.IsControl(char) || char == '\u2028' || char == '\u2029' {
				return ' '
			}
			return char
		}, value)
	}
}
