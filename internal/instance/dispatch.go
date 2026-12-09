package instance

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/validation"
)

type Dispatcher struct {
	GitHubToken *GitHubToken `json:"github_token,omitempty"`
	GitHubLogin *string      `json:"-"`
	Schedule
	Name        string   `json:"name"`
	Runner      string   `json:"runner"`
	Assigned    bool     `json:"assigned"`
	Stage       string   `json:"stage"`
	Command     []string `json:"command"`
	Concurrency int      `json:"concurrency"`
	Idle        string   `json:"idle"`
	MaxIdle     string   `json:"max_idle"`
	MaxFailures int      `json:"max_failures"`
	Remote      bool     `json:"remote"`
	Poll        string   `json:"poll"`
	OpenPR      bool     `json:"open_pr"`
	PRBase      string   `json:"pr_base"`
	Draft       bool     `json:"draft"`
}

func DefaultDispatcher() Dispatcher {
	return NewDispatcher(flow.DefaultDispatcherSpec(), RegisteredCommand{})
}

func NewDispatcher(spec flow.DispatcherSpec, cmd RegisteredCommand) Dispatcher {
	return Dispatcher{
		GitHubToken: cmd.GitHubToken, Schedule: Schedule{Every: spec.Every, Actor: cmd.Actor}, Name: spec.Name, Command: cmd.Command,
		Runner: spec.Runner, Stage: spec.Stage, Assigned: spec.Assigned, Concurrency: spec.Concurrency,
		Idle: spec.Idle, MaxIdle: spec.MaxIdle, MaxFailures: spec.MaxFailures, Remote: spec.Remote,
		Poll: spec.Poll, OpenPR: spec.OpenPR, PRBase: spec.PRBase, Draft: spec.Draft,
	}
}
func (dispatcher *Dispatcher) UnmarshalJSON(data []byte) error {
	type wire Dispatcher
	*dispatcher = DefaultDispatcher()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*wire)(dispatcher))
}

func (dispatcher Dispatcher) Validate() error {
	if dispatcher.GitHubLogin != nil {
		if dispatcher.Stage != "execute" {
			return fmt.Errorf("github_login requires stage execute")
		}
		if _, err := flow.NormalizeGitHubLogin(*dispatcher.GitHubLogin); err != nil {
			return err
		}
	}
	issues := &validation.Issues{}
	dispatcher.check(issues)
	return issues.First()
}

func (dispatcher Dispatcher) check(issues *validation.Issues) {
	if dispatcher.GitHubToken != nil {
		if err := githubapp.DispatchPermissions(dispatcher.GitHubToken.Permissions); err != nil && issues.Add("github_token", err) {
			return
		}
	}
	settings := flow.DispatcherSettings{
		Runner: dispatcher.Runner, Stage: dispatcher.Stage, Assigned: dispatcher.Assigned, Concurrency: dispatcher.Concurrency,
		Idle: dispatcher.Idle, MaxIdle: dispatcher.MaxIdle, MaxFailures: dispatcher.MaxFailures, Remote: dispatcher.Remote,
		Poll: dispatcher.Poll, OpenPR: dispatcher.OpenPR, PRBase: dispatcher.PRBase, Draft: dispatcher.Draft,
	}
	settings.Check(dispatcher.Every, len(dispatcher.Command) != 0 && dispatcher.Command[0] != "", issues)
}
