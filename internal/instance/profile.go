package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"unicode"
)

type Profile struct {
	Version     int           `json:"version"`
	Runner      string        `json:"runner"`
	Stages      ProfileStages `json:"stages"`
	OnStageStop *string       `json:"on_stage_stop"`
}

type ProfileStages struct {
	Plan    *ProfileStage `json:"plan"`
	Execute *ProfileStage `json:"execute"`
	Release *ProfileStage `json:"release"`
}

type ProfileStage struct {
	GitHubLogin *string  `json:"github_login,omitempty"`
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
	var data bytes.Buffer
	decoder := json.NewDecoder(io.TeeReader(reader, &data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Profile{}, fmt.Errorf("expected exactly one JSON value")
	}
	if err := checkProfileKeys(data.Bytes()); err != nil {
		return Profile{}, err
	}
	if err := profile.Validate(); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

type profileMember struct {
	key   string
	value json.RawMessage
}

func objectMembers(data json.RawMessage, visit func(profileMember) error) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return err
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		member := profileMember{key: key.(string)}
		if err := decoder.Decode(&member.value); err != nil {
			return err
		}
		if err := visit(member); err != nil {
			return err
		}
	}
	return nil
}

func jsonKeys(typ reflect.Type) map[string]bool {
	keys := make(map[string]bool, typ.NumField())
	for field := range typ.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		keys[name] = true
	}
	return keys
}

func checkProfileKeys(data []byte) error {
	rootKeys := jsonKeys(reflect.TypeFor[Profile]())
	stageNames := jsonKeys(reflect.TypeFor[ProfileStages]())
	stageKeys := jsonKeys(reflect.TypeFor[ProfileStage]())
	return objectMembers(data, func(root profileMember) error {
		if !rootKeys[root.key] {
			return fmt.Errorf("json: unknown field %q", root.key)
		}
		if root.key != "stages" {
			return nil
		}
		seen := make(map[string]bool)
		return objectMembers(root.value, func(stage profileMember) error {
			if !stageNames[stage.key] {
				return fmt.Errorf("json: unknown field %q", stage.key)
			}
			if seen[stage.key] {
				return fmt.Errorf("duplicate stage %q", stage.key)
			}
			seen[stage.key] = true
			return objectMembers(stage.value, func(field profileMember) error {
				if !stageKeys[field.key] {
					return fmt.Errorf("stage %s: json: unknown field %q", stage.key, field.key)
				}
				return nil
			})
		})
	})
}

func (p Profile) ExitOnStageStop() bool {
	return p.OnStageStop != nil && *p.OnStageStop == "exit"
}

func (p Profile) Validate() error {
	if p.Version != 1 {
		return fmt.Errorf("profile version must be 1")
	}
	if strings.TrimSpace(p.Runner) == "" || strings.ContainsFunc(p.Runner, unicode.IsControl) {
		return fmt.Errorf("runner must be nonempty without control characters")
	}
	if p.OnStageStop != nil && *p.OnStageStop != "continue" && *p.OnStageStop != "exit" {
		return fmt.Errorf(`on_stage_stop must be "continue" or "exit"`)
	}
	dispatchers := p.Dispatchers()
	if len(dispatchers) == 0 {
		return fmt.Errorf("profile must configure at least one stage")
	}
	for _, dispatcher := range dispatchers {
		if strings.ContainsFunc(p.Workstream(dispatcher.Stage), unicode.IsControl) {
			return fmt.Errorf("stage %s: workstream must not contain control characters", dispatcher.Stage)
		}
		if err := dispatcher.Validate(); err != nil {
			return fmt.Errorf("stage %s: %w", dispatcher.Stage, err)
		}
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
				GitHubLogin: s.GitHubLogin, Schedule: Schedule{Every: s.Every}, Runner: p.Runner, Stage: entry.name, Command: s.Command,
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
