package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
)

type Dispatcher struct {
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
	return Dispatcher{Schedule: Schedule{Every: "5m"}, Stage: "execute", Concurrency: 1, Idle: "30s", MaxIdle: "5m", MaxFailures: 3}
}

func (dispatcher *Dispatcher) UnmarshalJSON(data []byte) error {
	type wire Dispatcher
	*dispatcher = DefaultDispatcher()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*wire)(dispatcher))
}

func (dispatcher Dispatcher) Validate() error {
	return dispatcher.validate(false)
}

func (dispatcher Dispatcher) validate(allowReservedRelease bool) error {
	idle, _ := time.ParseDuration(dispatcher.Idle)
	maximum, _ := time.ParseDuration(dispatcher.MaxIdle)
	poll, _ := time.ParseDuration(dispatcher.Poll)
	switch {
	case strings.TrimSpace(dispatcher.Runner) == "" || strings.ContainsFunc(dispatcher.Runner, unicode.IsControl):
		return fmt.Errorf("runner must be nonempty without control characters")
	case dispatcher.Stage != "execute" && dispatcher.Stage != "plan" && !(allowReservedRelease && dispatcher.Stage == "release"):
		return fmt.Errorf("stage must be execute or plan")
	case len(dispatcher.Command) == 0 || dispatcher.Command[0] == "":
		return fmt.Errorf("command must have a nonempty executable")
	case dispatcher.Concurrency < 1 || dispatcher.Concurrency > 64:
		return fmt.Errorf("concurrency must be 1 to 64")
	case dispatcher.MaxFailures < 1:
		return fmt.Errorf("max-failures must be positive")
	case idle <= 0 || maximum < idle:
		return fmt.Errorf("idle and max-idle must be positive and idle <= max-idle")
	case dispatcher.Interval() <= 0:
		return fmt.Errorf("every must be a positive duration")
	case dispatcher.Poll != "" && (!dispatcher.Remote || poll <= 0):
		return fmt.Errorf("poll must be positive and requires remote")
	case dispatcher.OpenPR && dispatcher.Stage != "execute":
		return fmt.Errorf("open-pr requires stage execute")
	case !dispatcher.OpenPR && (dispatcher.Draft || dispatcher.PRBase != ""):
		return fmt.Errorf("pr-base and draft require open-pr")
	}
	return nil
}
