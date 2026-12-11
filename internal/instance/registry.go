package instance

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/validation"
)

type RegisteredCommand struct {
	GitHubToken       *GitHubToken `json:"github_token,omitempty"`
	Name              string       `json:"name"`
	Kind              string       `json:"kind"`
	Command           []string     `json:"command"`
	Cancel            []string     `json:"cancel,omitempty"`
	Actor             string       `json:"actor"`
	GitHubOwner       string       `json:"github_owner"`
	GitHubPermissions string       `json:"github_permissions,omitempty"`
	Params            []Parameter  `json:"params"`
}

type Parameter struct {
	Name     string `json:"name"`
	Pattern  string `json:"pattern"`
	Required bool   `json:"required"`
}

type registered struct {
	RegisteredCommand
	patterns map[string]*regexp.Regexp
}

var paramName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func (cfg Config) IntakeActors() []string {
	var actors []string
	for _, ws := range cfg.Workstreams {
		if ws.Intake != nil {
			actors = append(actors, ws.Intake.Actor)
		}
	}
	for _, cmd := range cfg.Commands {
		if cmd.Kind == "intake" {
			actors = append(actors, cmd.Actor)
		}
	}
	for _, connector := range cfg.Connectors {
		actors = append(actors, connector.Actor)
	}
	return actors
}

func checkActors(actors []string, issues *validation.Issues) {
	seen := map[string]bool{}
	for index, actor := range actors {
		if !flow.ValidActor(actor) || seen[actor] {
			if issues.Add(validation.Path("", index), fmt.Errorf("invalid or duplicate actor")) {
				return
			}
		}
		seen[actor] = true
	}
}

func (cfg Config) compileCommands(issues *validation.Issues) map[string]registered {
	out := make(map[string]registered, len(cfg.Commands))
	for index, cmd := range cfg.Commands {
		path := validation.Path("commands", index)
		if !flow.ValidWorkstreamName(cmd.Name) || out[cmd.Name].Name != "" {
			if issues.Add(path+".name", fmt.Errorf("invalid or duplicate registered command name")) {
				return nil
			}
		}
		if cmd.Kind != "intake" && cmd.Kind != "dispatch" && cmd.Kind != "publish" {
			if issues.Add(path+".kind", fmt.Errorf("registered command %s: kind must be intake, dispatch or publish", cmd.Name)) {
				return nil
			}
		}
		if cmd.GitHubToken != nil {
			var err error
			if cmd.Kind != "dispatch" {
				err = fmt.Errorf("github_token requires dispatch")
			} else {
				err = githubapp.DispatchPermissions(cmd.GitHubToken.Permissions)
			}
			if err != nil && issues.Add(path+".github_token", err) {
				return nil
			}
		}
		if !issues.All && cmd.Actor != "" && !flow.ValidActor(cmd.Actor) {
			if issues.Add(path+".actor", fmt.Errorf("registered command %s: invalid actor", cmd.Name)) {
				return nil
			}
		}
		if cmd.Kind == "dispatch" && cmd.GitHubOwner != "" {
			if issues.Add(path+".github_owner", fmt.Errorf("registered command %s: github_owner requires intake or publish", cmd.Name)) {
				return nil
			}
		}
		if cmd.Kind == "dispatch" && cmd.GitHubPermissions != "" {
			if issues.Add(path+".github_permissions", fmt.Errorf("registered command %s: github_permissions requires intake or publish", cmd.Name)) {
				return nil
			}
		}
		if cmd.Cancel != nil {
			var err error
			if cmd.Kind != "dispatch" {
				err = fmt.Errorf("registered command %s: cancel requires dispatch", cmd.Name)
			} else if len(cmd.Cancel) == 0 || cmd.Cancel[0] == "" {
				err = fmt.Errorf("registered command %s: cancel must have a nonempty executable", cmd.Name)
			}
			if err != nil && issues.Add(path+".cancel", err) {
				return nil
			}
		}
		(Command{Schedule: Schedule{Every: "5m"}, Command: cmd.Command, GitHubOwner: cmd.GitHubOwner, GitHubPermissions: cmd.GitHubPermissions}).check(issues.Scope(path, "registered command "+cmd.Name))
		if issues.Stopped() {
			return nil
		}
		entry := registered{RegisteredCommand: cmd, patterns: map[string]*regexp.Regexp{}}
		seen := map[string]bool{}
		for index, p := range cmd.Params {
			param := validation.Path(path, "params", index)
			if !paramName.MatchString(p.Name) || seen[p.Name] {
				if issues.Add(param+".name", fmt.Errorf("registered command %s: invalid or duplicate parameter name", cmd.Name)) {
					return nil
				}
			}
			seen[p.Name] = true
			pattern, err := regexp.Compile(`\A(?:` + p.Pattern + `)\z`)
			if p.Pattern == "" || err != nil {
				if issues.Add(param+".pattern", fmt.Errorf("registered command %s: invalid parameter pattern for %s", cmd.Name, p.Name)) {
					return nil
				}
			}
			if err == nil && p.Pattern != "" {
				entry.patterns[p.Name] = pattern
			}
		}
		out[cmd.Name] = entry
	}
	return out
}

type LoopRegistry struct {
	linkTemplates map[string]string
	githubApp     bool
	commands      map[string]registered
	connectors    map[string]Connector
	file          map[string]string
	redact        func(string) string
}

func (cfg Config) LoopPolicy(redact func(string) string, githubApp ...bool) (*LoopRegistry, error) {
	issues := &validation.Issues{}
	status := AppInactive
	if len(githubApp) > 0 && githubApp[0] {
		status = AppActive
	}
	result := cfg.CheckLoopPolicy(redact, status, issues)
	return result, issues.First()
}

type AppStatus int

const (
	AppInactive AppStatus = iota
	AppActive
	AppUnavailable
)

func (cfg Config) CheckLoopPolicy(redact func(string) string, status AppStatus, issues *validation.Issues) *LoopRegistry {
	before := issues.Count()
	if status == AppInactive {
		for i, cmd := range cfg.Commands {
			if cmd.GitHubToken != nil && issues.Add(validation.Path("commands", i)+".github_token", fmt.Errorf("github_token requires a GitHub App")) {
				return nil
			}
		}
		for i, ws := range cfg.Workstreams {
			for j, d := range ws.Dispatch {
				if d.GitHubToken != nil && issues.Add(validation.Path("workstreams", i, "dispatch", j)+".github_token", fmt.Errorf("github_token requires a GitHub App")) {
					return nil
				}
			}
		}
	}
	commands := cfg.compileCommands(issues)
	if issues.Stopped() {
		return nil
	}
	file := map[string]string{}
	linkTemplates := map[string]string{}
	for _, ws := range cfg.Workstreams {
		for _, p := range ws.Publish {
			file[ws.Name+"/"+p.Name] = "publish"
		}
		for _, d := range ws.Dispatch {
			file[ws.Name+"/"+d.Name] = "dispatch"
			linkTemplates[ws.Name+"/"+d.Name] = d.LinkTemplate
		}
	}
	p := &LoopRegistry{linkTemplates: linkTemplates, githubApp: status == AppActive, commands: commands, file: file, redact: redact, connectors: map[string]Connector{}}
	httpTokens := map[string]bool{}
	for index, connector := range cfg.Connectors {
		path := validation.Path("connectors", index)
		if !flow.ValidWorkstreamName(connector.Name) || !p.safe(connector.Name) || p.commands[connector.Name].Name != "" || p.connectors[connector.Name].Name != "" {
			if issues.Add(path+".name", fmt.Errorf("invalid or duplicate connector name")) {
				return nil
			}
		}
		p.checkConnector(&connector, status, issues.Scope(path, "connector "+connector.Name))
		if issues.Stopped() {
			return nil
		}
		p.connectors[connector.Name] = connector
		if connector.Kind == "http" {
			for _, name := range connector.TokenEnvs {
				httpTokens[name] = true
			}
		}
	}
	for index, connector := range cfg.Connectors {
		path := validation.Path("connectors", index)
		if connector.Kind == "notion" && httpTokens[connector.TokenEnv] {
			if issues.Add(path+".token_env", fmt.Errorf("connector %s: Notion token_env is also an HTTP token environment name", connector.Name)) {
				return nil
			}
		}
	}
	if issues.Count() != before {
		return nil
	}
	return p
}

func (cfg Config) CheckInstallationLimit(issues *validation.Issues) {
	refuse := func(path, owner string) bool {
		return githubapp.IsRepoOwner(owner) && issues.Add(path+".github_owner", fmt.Errorf("github_owner %s requires GitHub App installation discovery; unset METRONOME_GITHUB_APP_INSTALLATION_ID or set a fixed github_owner", githubapp.RepoOwner))
	}
	for i, ws := range cfg.Workstreams {
		if ws.Intake != nil && refuse(validation.Path("workstreams", i, "intake"), ws.Intake.GitHubOwner) {
			return
		}
		if ws.Manager != nil && refuse(validation.Path("workstreams", i, "manager"), ws.Manager.GitHubOwner) {
			return
		}
		for j, pub := range ws.Publish {
			if refuse(validation.Path("workstreams", i, "publish", j), pub.GitHubOwner) {
				return
			}
		}
	}
	for i, cmd := range cfg.Commands {
		if refuse(validation.Path("commands", i), cmd.GitHubOwner) {
			return
		}
	}
}

func (p *LoopRegistry) safe(value string) bool {
	return !flow.HoldsRunToken(value) && githubapp.Redact(value) == value && (p.redact == nil || p.redact(value) == value)
}

func (p *LoopRegistry) FileDispatcher(ws, name string) bool {
	return p.file[ws+"/"+name] == "dispatch"
}

func (p *LoopRegistry) ValidateLoop(ws, name, kind, command string, params map[string]string) error {
	if !flow.ValidWorkstreamName(name) || !flow.ValidWorkstreamName(command) || !p.safe(name) || !p.safe(command) {
		return fmt.Errorf("invalid loop or registered command name")
	}
	if p.file[ws+"/"+name] != "" {
		return fmt.Errorf("a configured loop named %s runs in workstream %s", name, ws)
	}
	if entry, ok := p.connectors[command]; ok {
		if kind != "intake" {
			return fmt.Errorf("connectors are registered for intake only")
		}
		_, err := p.connectorSource(entry, params)
		return err
	}
	entry, ok := p.commands[command]
	if !ok {
		return fmt.Errorf("command %s is not registered", command)
	}
	if entry.Kind != kind {
		return fmt.Errorf("command %s is not registered for %s", command, kind)
	}
	for name, value := range params {
		pattern := entry.patterns[name]
		if pattern == nil {
			return fmt.Errorf("command %s has an undeclared parameter", command)
		}
		if len(value) > 256 || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) ||
			!p.safe(value) || !pattern.MatchString(value) {
			return fmt.Errorf("command %s has an invalid parameter %s", command, name)
		}
	}
	for _, spec := range entry.Params {
		if _, ok := params[spec.Name]; spec.Required && !ok {
			return fmt.Errorf("command %s requires parameter %s", command, spec.Name)
		}
	}
	return nil
}

func (p *LoopRegistry) Resolve(ws, name, kind, command string, params map[string]string) (RegisteredCommand, error) {
	if err := p.ValidateLoop(ws, name, kind, command, params); err != nil {
		return RegisteredCommand{}, err
	}
	if _, ok := p.connectors[command]; ok {
		return RegisteredCommand{}, fmt.Errorf("use source resolution for connectors")
	}
	return p.commands[command].RegisteredCommand, nil
}

func (p *LoopRegistry) ValidatePublisherOwner(command, owner string) error {
	if !githubapp.ValidOwner(owner) {
		return fmt.Errorf("invalid github_owner")
	}
	pinned := p.commands[command].GitHubOwner
	if pinned == "" {
		return fmt.Errorf("command %s does not set github_owner; an operator sets it on the registered command", command)
	}
	if !strings.EqualFold(pinned, owner) {
		return fmt.Errorf("command %s pins github_owner %s", command, pinned)
	}
	return nil
}

func (p *LoopRegistry) FileDispatcherLinkTemplate(ws, name string) string {
	return p.linkTemplates[ws+"/"+name]
}
