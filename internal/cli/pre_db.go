package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/processenv"
	"github.com/jystringfellow/metronome/internal/validation"
)

type preparedServe struct {
	cfg                           instance.Config
	branding                      *brand.Assets
	registry                      *instance.LoopRegistry
	defaults                      flow.WorkstreamDefaults
	db, slackToken, slackAppToken string
	connectorSecrets              []string
	notionTokens                  map[string]string
	boardSessionKey               []byte
	safeIdentity                  func(string) bool
}

func loadInstanceBranding(cfg instance.Config, path string, issues *validation.Issues) *brand.Assets {
	return brand.LoadWith(cfg.Branding, filepath.Dir(path), issues)
}

func (a *app) connectorRedactor(cfg instance.Config, getenv func(string) string) ([]string, map[string]string, func(string) string) {
	a.envSecrets = a.environmentSecrets()
	var secrets []string
	for _, source := range cfg.SkillSources {
		if value := getenv(source.TokenEnv); source.TokenEnv != "" && strings.TrimSpace(value) != "" {
			secrets = append(secrets, value)
			a.envSecrets = append(a.envSecrets, value)
		}
	}
	for _, profile := range cfg.Connectors {
		for _, name := range profile.TokenEnvs {
			if value := getenv(name); value != "" {
				secrets = append(secrets, value)
			}
		}
	}
	notionTokens := a.captureNotionTokens(cfg.Connectors, getenv, &secrets)
	environment := slices.Clone(a.environmentSecrets())
	return secrets, notionTokens, func(value string) string {
		if slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(value, secret) }) {
			return ""
		}
		return a.redactWithSecrets(value, environment)
	}
}

func (a *app) validateBeforeDB(startup *serveStartup, issues *validation.Issues) (preparedServe, error) {
	if issues == nil {
		issues = &validation.Issues{}
	}
	fs, dbPath, dbEnv, configPath, mergeAuth := startup.fs, startup.dbPath, startup.dbEnv, startup.configPath, startup.mergeAuth
	filesOnly := *startup.filesOnly
	var prepared preparedServe
	var configErr error
	getenv := a.serveGetenv
	if issues.All {
		getenv = func(name string) string {
			if name == processenv.SlackBotToken || name == processenv.SlackAppToken {
				return ""
			}
			return a.serveGetenv(name)
		}
	}
	if !filesOnly {
		prepared.slackToken, prepared.slackAppToken = a.serveSlackTokens()
	}
	cfg := &prepared.cfg
	if startup.snapshot.ConfigPresent || *configPath != "" {
		err := startup.readErr
		if err == nil {
			if issues.All {
				*cfg, err = instance.Decode(startup.snapshot.Config, mergeAuth)
				if err != nil {
					path, message := instance.DecodeIssue(startup.snapshot.Config, err)
					issues.List = nil
					issues.Add(path, err, message)
					return prepared, err
				}
				cfg.Check(startup.snapshot.Config, issues)
			} else {
				*cfg, err = instance.ParseWith(startup.snapshot.Config, mergeAuth)
			}
		}
		if err == nil {
			actorIssues := issues
			if !issues.All {
				actorIssues = &validation.Issues{}
			}
			cfg.ResolveActorsWith(a.client.Actor, actorIssues)
			err = actorIssues.First()
		}
		if issues.All || err == nil {
			assetIssues := issues
			if !issues.All {
				assetIssues = &validation.Issues{}
			}
			prepared.branding = loadInstanceBranding(*cfg, *configPath, assetIssues)
			err = assetIssues.First()
		}
		if err != nil && !issues.All {
			configErr = usagef("config %s: %v", *configPath, err)
		}
	} else {
		cfg.Actor = a.client.Actor
		mergeAuth(cfg)
		if cfg.Auth != nil {
			if err := cfg.Auth.Validate(); err != nil {
				configErr = usagef("%v", err)
			}
		}
	}
	if filesOnly && configErr != nil {
		return prepared, configErr
	}
	a.configureSecretFilesWith(*dbEnv, cfg.SecretProfiles(), filesOnly, issues)
	if issues.Stopped() {
		return prepared, issues.First()
	}
	status := instance.AppInactive
	if issues.All {
		before := issues.Count()
		a.auth.source = githubapp.LoadWith(a.auth.getenv, func(path string) ([]byte, error) {
			data, err := os.ReadFile(path)
			if err == nil {
				startup.diagnosticSecrets = append(startup.diagnosticSecrets, path, string(data))
			}
			return data, err
		}, issues)
		if issues.Count() != before {
			status = instance.AppUnavailable
		} else if a.auth.source != nil {
			status = instance.AppActive
		} else {
			for i, source := range cfg.SkillSources {
				if source.GitHubApp {
					issues.Add(validation.Path("skill_sources", i)+".github_app", fmt.Errorf("requires the instance GitHub App to be configured"))
				}
			}
		}
	} else if err := a.loadGitHubApp(); err != nil {
		return prepared, err
	} else if a.auth != nil && a.auth.source != nil {
		status = instance.AppActive
		fmt.Fprintf(a.errOut, "github app: %s\n", a.auth.source)
	}
	if configErr != nil {
		return prepared, configErr
	}
	if startup.screenErr != nil {
		return prepared, startup.screenErr
	}
	if a.auth != nil && a.auth.source != nil && !a.auth.source.Discovering() {
		limitIssues := issues
		if !issues.All {
			limitIssues = &validation.Issues{}
		}
		cfg.CheckInstallationLimit(limitIssues)
		if err := limitIssues.First(); err != nil && !issues.All {
			return prepared, usagef("config %s: %v", *configPath, err)
		}
	}
	prepared.boardSessionKey = a.loadBoardSessionKey(startup, cfg.Auth, issues)
	if !issues.All && issues.Stopped() {
		return prepared, usagef("%v", issues.First())
	}
	if filesOnly {
		prepared.slackToken, prepared.slackAppToken = a.serveSlackTokens()
	}
	if cfg.Slack != nil && issues.All && filesOnly {
		issues.Add("slack", usagef("slack cannot be configured with --secret-files-only"))
	} else if cfg.Slack != nil && prepared.slackToken == "" {
		if issues.Add("slack."+processenv.SlackBotToken, usagef("slack requires METRONOME_SLACK_BOT_TOKEN")) {
			return prepared, issues.First()
		}
	}
	var redact func(string) string
	prepared.connectorSecrets, prepared.notionTokens, redact = a.connectorRedactor(*cfg, getenv)
	loopIssues := issues
	if !issues.All {
		loopIssues = &validation.Issues{}
	}
	prepared.registry = cfg.CheckLoopPolicy(redact, status, loopIssues)
	if loopIssues.Stopped() {
		return prepared, usagef("config %s: %v", *configPath, loopIssues.First())
	}
	collaboratorIssues := issues
	if !issues.All {
		collaboratorIssues = &validation.Issues{}
	}
	cfg.CheckCollaborators(collaboratorIssues)
	if collaboratorIssues.Stopped() {
		return prepared, usagef("config %s: %v", *configPath, collaboratorIssues.First())
	}
	identitySecrets := slices.Concat(a.environmentSecrets(), prepared.connectorSecrets)
	prepared.safeIdentity = func(value string) bool {
		return !slices.ContainsFunc(identitySecrets, func(secret string) bool {
			return secret != "" && strings.Contains(value, secret)
		}) && !flow.HoldsRunToken(value) && githubapp.Redact(value) == value && a.redact(value) == value
	}
	for index, ws := range cfg.Workstreams {
		for memberIndex, member := range ws.Members {
			if flow.ValidMember(member) && !prepared.safeIdentity(member) {
				if issues.Add(validation.Path("workstreams", index, "members", memberIndex), usagef("workstream %d members: invalid member identity", index+1), "invalid member identity") {
					return prepared, issues.First()
				}
			}
		}
	}
	for index, ws := range cfg.Workstreams {
		for collaboratorIndex, collaborator := range ws.Collaborators {
			if flow.ValidMember(collaborator) && !prepared.safeIdentity(collaborator) {
				if issues.Add(validation.Path("workstreams", index, "collaborators", collaboratorIndex), usagef("workstream %d collaborators: invalid collaborator identity", index+1), "invalid collaborator identity") {
					return prepared, issues.First()
				}
			}
		}
	}
	if !issues.All {
		defaults, err := cfg.WorkstreamDefaults.Flow()
		if err != nil {
			if issues.Add("workstream_defaults", usagef("config %s: workstream_defaults: %v", *configPath, err), err.Error()) {
				return prepared, issues.First()
			}
		}
		prepared.defaults = defaults
	}
	directSet, envSet := dbFlagSelection(fs, "db", "db-env")
	if issues.All {
		checkConnectorSecrets(*cfg, getenv, issues)
		startup.checkDBConfig(startup.snapshot.Config, issues)
	} else if startup.dbErr != nil {
		return prepared, startup.dbErr
	}
	db, err := resolveDBWith(fs, "db", *dbPath, "db-env", *dbEnv, getenv, issues.All)
	field := "--db"
	if envSet {
		field = "--db-env"
	}
	if err != nil {
		if !issues.All {
			return prepared, err
		}
		if !directSet && instance.ValidDBEnv(*dbEnv) {
			issues.Add(field, err, "referenced environment variable is unset or blank")
		}
	} else if issues.All && (directSet || envSet) && !isPostgres(db) {
		issues.Add(field, validateSQLitePath(db))
	}
	prepared.db = db
	return prepared, issues.First()
}

func checkConnectorSecrets(cfg instance.Config, getenv func(string) string, issues *validation.Issues) {
	for i, source := range cfg.SkillSources {
		if source.TokenEnv != "" && strings.TrimSpace(getenv(source.TokenEnv)) == "" {
			issues.Add(validation.Path("skill_sources", i)+".token_env", fmt.Errorf("referenced environment variable is unset or blank"))
		}
	}
	for index, profile := range cfg.Connectors {
		path := validation.Path("connectors", index)
		for tokenIndex, name := range profile.TokenEnvs {
			if strings.TrimSpace(getenv(name)) == "" {
				issues.Add(validation.Path(path, "token_envs", tokenIndex), fmt.Errorf("referenced environment variable is unset or blank"))
			}
		}
		if profile.TokenEnv != "" {
			value := getenv(profile.TokenEnv)
			if strings.TrimSpace(value) == "" {
				issues.Add(path+".token_env", fmt.Errorf("referenced environment variable is unset or blank"))
			} else if profile.Kind == "notion" && len(value) < minSecretLength {
				issues.Add(path+".token_env", errShortNotionBearer)
			}
		}
	}
}
