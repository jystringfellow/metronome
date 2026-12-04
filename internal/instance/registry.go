package instance

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type RegisteredCommand struct {
	Name              string      `json:"name"`
	Kind              string      `json:"kind"`
	Command           []string    `json:"command"`
	Actor             string      `json:"actor"`
	GitHubOwner       string      `json:"github_owner"`
	GitHubPermissions string      `json:"github_permissions,omitempty"`
	Params            []Parameter `json:"params"`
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

func validateActors(actors []string) error {
	seen := map[string]bool{}
	for _, actor := range actors {
		if !flow.ValidActor(actor) || seen[actor] {
			return fmt.Errorf("invalid or duplicate actor")
		}
		seen[actor] = true
	}
	return nil
}

func (cfg Config) compileCommands() (map[string]registered, error) {
	out := make(map[string]registered, len(cfg.Commands))
	for _, cmd := range cfg.Commands {
		if !flow.ValidWorkstreamName(cmd.Name) || out[cmd.Name].Name != "" {
			return nil, fmt.Errorf("invalid or duplicate registered command name")
		}
		if cmd.Kind != "intake" && cmd.Kind != "dispatch" {
			return nil, fmt.Errorf("registered command %s: kind must be intake or dispatch", cmd.Name)
		}
		if cmd.Actor != "" && !flow.ValidActor(cmd.Actor) {
			return nil, fmt.Errorf("registered command %s: invalid actor", cmd.Name)
		}
		if cmd.Kind != "intake" && cmd.GitHubOwner != "" {
			return nil, fmt.Errorf("registered command %s: github_owner requires intake", cmd.Name)
		}
		if cmd.Kind != "intake" && cmd.GitHubPermissions != "" {
			return nil, fmt.Errorf("registered command %s: github_permissions requires intake", cmd.Name)
		}
		if err := (Command{Schedule: Schedule{Every: "5m"}, Command: cmd.Command, GitHubOwner: cmd.GitHubOwner, GitHubPermissions: cmd.GitHubPermissions}).validate(); err != nil {
			return nil, fmt.Errorf("registered command %s: %w", cmd.Name, err)
		}
		entry := registered{RegisteredCommand: cmd, patterns: map[string]*regexp.Regexp{}}
		for _, p := range cmd.Params {
			if !paramName.MatchString(p.Name) || entry.patterns[p.Name] != nil {
				return nil, fmt.Errorf("registered command %s: invalid or duplicate parameter name", cmd.Name)
			}
			pattern, err := regexp.Compile(`\A(?:` + p.Pattern + `)\z`)
			if p.Pattern == "" || err != nil {
				return nil, fmt.Errorf("registered command %s: invalid parameter pattern for %s", cmd.Name, p.Name)
			}
			entry.patterns[p.Name] = pattern
		}
		out[cmd.Name] = entry
	}
	return out, nil
}

type LoopRegistry struct {
	commands   map[string]registered
	connectors map[string]Connector
	file       map[string]string
	redact     func(string) string
}

func (cfg Config) LoopPolicy(redact func(string) string, githubApp ...bool) (*LoopRegistry, error) {
	commands, err := cfg.compileCommands()
	if err != nil {
		return nil, err
	}
	file := map[string]string{}
	for _, ws := range cfg.Workstreams {
		for _, p := range ws.Publish {
			file[ws.Name+"/"+p.Name] = "publish"
		}
		for _, d := range ws.Dispatch {
			file[ws.Name+"/"+d.Name] = "dispatch"
		}
	}
	p := &LoopRegistry{commands: commands, file: file, redact: redact, connectors: map[string]Connector{}}
	httpTokens := map[string]bool{}
	for _, connector := range cfg.Connectors {
		if !flow.ValidWorkstreamName(connector.Name) || !p.safe(connector.Name) || p.commands[connector.Name].Name != "" || p.connectors[connector.Name].Name != "" {
			return nil, fmt.Errorf("invalid or duplicate connector name")
		}
		if err := p.validateConnector(&connector, len(githubApp) > 0 && githubApp[0]); err != nil {
			return nil, fmt.Errorf("connector %s: %w", connector.Name, err)
		}
		p.connectors[connector.Name] = connector
		if connector.Kind == "http" {
			for _, name := range connector.TokenEnvs {
				httpTokens[name] = true
			}
		}
	}
	for _, connector := range cfg.Connectors {
		if connector.Kind == "notion" && httpTokens[connector.TokenEnv] {
			return nil, fmt.Errorf("connector %s: Notion token_env is also an HTTP token environment name", connector.Name)
		}
	}
	return p, nil
}

func (p *LoopRegistry) safe(value string) bool {
	return !flow.HoldsRunToken(value) && githubapp.Redact(value) == value && (p.redact == nil || p.redact(value) == value)
}

func (p *LoopRegistry) SafeIdentity(value string) bool { return p.safe(value) }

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
