package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

type Profile struct {
	Version int           `json:"version"`
	Runner  string        `json:"runner"`
	Stages  ProfileStages `json:"stages"`
}

type ProfileStages struct {
	Plan    *ProfileStage `json:"plan"`
	Execute *ProfileStage `json:"execute"`
	Release *ProfileStage `json:"release"`
}

type ProfileStage struct {
	Command     []string `json:"command"`
	Workstream  string   `json:"workstream"`
	Assigned    bool     `json:"assigned"`
	Concurrency int      `json:"concurrency"`
	Idle        string   `json:"idle"`
	MaxIdle     string   `json:"max_idle"`
	MaxFailures int      `json:"max_failures"`
	Every       string   `json:"every"`
	Remote      bool     `json:"remote"`
	Poll        string   `json:"poll"`
	OpenPR      bool     `json:"open_pr"`
	PRBase      string   `json:"pr_base"`
	Draft       bool     `json:"draft"`
}

func (stages *ProfileStages) UnmarshalJSON(data []byte) error {
	var wire struct {
		Plan    json.RawMessage `json:"plan"`
		Execute json.RawMessage `json:"execute"`
		Release json.RawMessage `json:"release"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	for _, entry := range []struct {
		name string
		raw  json.RawMessage
		dest **ProfileStage
	}{
		{"plan", wire.Plan, &stages.Plan},
		{"execute", wire.Execute, &stages.Execute},
		{"release", wire.Release, &stages.Release},
	} {
		if len(entry.raw) == 0 {
			*entry.dest = nil
			continue
		}
		var stage *ProfileStage
		if err := json.Unmarshal(entry.raw, &stage); err != nil {
			return fmt.Errorf("stage %s: %w", entry.name, err)
		}
		if stage == nil {
			return fmt.Errorf("stage %s: expected a stage object, not null", entry.name)
		}
		*entry.dest = stage
	}
	return nil
}

func (stage *ProfileStage) UnmarshalJSON(data []byte) error {
	type wire ProfileStage
	defaults := DefaultDispatcher()
	*stage = ProfileStage{
		Concurrency: defaults.Concurrency, Idle: defaults.Idle, MaxIdle: defaults.MaxIdle,
		MaxFailures: defaults.MaxFailures, Every: defaults.Every,
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*wire)(stage))
}

func LoadProfile(path string) (Profile, error) {
	file, err := os.Open(path)
	if err != nil {
		return Profile{}, err
	}
	defer file.Close()
	return ParseProfile(file)
}

func ParseProfile(reader io.Reader) (Profile, error) {
	var profile Profile
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Profile{}, fmt.Errorf("expected exactly one JSON value")
	}
	if err := profile.Validate(); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func (p Profile) Validate() error {
	if p.Version != 1 {
		return fmt.Errorf("profile version must be 1")
	}
	if strings.TrimSpace(p.Runner) == "" || strings.ContainsFunc(p.Runner, unicode.IsControl) {
		return fmt.Errorf("runner must be nonempty without control characters")
	}
	dispatchers := p.Dispatchers()
	if len(dispatchers) == 0 {
		return fmt.Errorf("profile must configure at least one stage")
	}
	for _, dispatcher := range dispatchers {
		if strings.ContainsFunc(p.Workstream(dispatcher.Stage), unicode.IsControl) {
			return fmt.Errorf("stage %s: workstream must not contain control characters", dispatcher.Stage)
		}
		if err := dispatcher.validate(true); err != nil {
			return fmt.Errorf("stage %s: %w", dispatcher.Stage, err)
		}
	}
	if p.Stages.Release != nil {
		return fmt.Errorf("stage release: the tracker does not hand out release runs yet; remove the release stage")
	}
	return nil
}

func (p Profile) Dispatchers() []Dispatcher {
	var dispatchers []Dispatcher
	for _, entry := range []struct {
		name  string
		stage *ProfileStage
	}{
		{"plan", p.Stages.Plan},
		{"execute", p.Stages.Execute},
		{"release", p.Stages.Release},
	} {
		if s := entry.stage; s != nil {
			dispatchers = append(dispatchers, Dispatcher{
				Schedule: Schedule{Every: s.Every}, Runner: p.Runner, Stage: entry.name, Command: s.Command,
				Assigned: s.Assigned, Concurrency: s.Concurrency, Idle: s.Idle, MaxIdle: s.MaxIdle,
				MaxFailures: s.MaxFailures, Remote: s.Remote, Poll: s.Poll,
				OpenPR: s.OpenPR, PRBase: s.PRBase, Draft: s.Draft,
			})
		}
	}
	return dispatchers
}

func (p Profile) Workstream(stage string) string {
	var config *ProfileStage
	switch stage {
	case "plan":
		config = p.Stages.Plan
	case "execute":
		config = p.Stages.Execute
	case "release":
		config = p.Stages.Release
	}
	if config != nil {
		return config.Workstream
	}
	return ""
}
