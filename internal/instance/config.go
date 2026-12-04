package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type Config struct {
	Operators          []string            `json:"operators"`
	Commands           []RegisteredCommand `json:"commands"`
	Connectors         []Connector         `json:"connectors"`
	Auth               *Auth               `json:"auth,omitempty"`
	Slack              *Slack              `json:"slack,omitempty"`
	BoardURL           string              `json:"board_url,omitempty"`
	Branding           *brand.Config       `json:"branding,omitempty"`
	Version            int                 `json:"version"`
	Actor              string              `json:"actor"`
	Workstreams        []Workstream        `json:"workstreams"`
	GitHubPoll         *Poll               `json:"github_poll"`
	Teams              []Team              `json:"teams,omitempty"`
	TeamNotify         *TeamNotify         `json:"team_notify,omitempty"`
	WorkstreamDefaults *WorkstreamDefaults `json:"workstream_defaults,omitempty"`
}

type WorkstreamDefaults struct {
	Review   *ReviewConfig              `json:"review"`
	Merge    *flow.PartialMergeSettings `json:"merge"`
	Release  *flow.ReleaseSettings      `json:"release"`
	PlanGate *flow.PlanGate             `json:"plan_gate"`
	Limits   flow.PartialLimits         `json:"limits"`
}

func (defaults *WorkstreamDefaults) UnmarshalJSON(data []byte) error {
	type wire WorkstreamDefaults
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode((*wire)(defaults)); err != nil {
		return fmt.Errorf("workstream_defaults: %w", err)
	}
	return nil
}

func (defaults *WorkstreamDefaults) Flow() (flow.WorkstreamDefaults, error) {
	if defaults == nil {
		return flow.WorkstreamDefaults{}, nil
	}
	settings := flow.WorkstreamDefaults{Release: defaults.Release, PlanGate: defaults.PlanGate, Limits: defaults.Limits}
	if defaults.Review != nil {
		settings.Review = defaults.Review.PartialReviewSettings
	}
	if defaults.Merge != nil {
		settings.Merge = *defaults.Merge
	}
	return settings.Canonical()
}

func (defaults *WorkstreamDefaults) canonical() (*WorkstreamDefaults, error) {
	if defaults == nil {
		return nil, nil
	}
	settings, err := defaults.Flow()
	if err != nil {
		return nil, err
	}
	result := &WorkstreamDefaults{Release: settings.Release, PlanGate: settings.PlanGate, Limits: settings.Limits}
	if defaults.Review != nil {
		result.Review = &ReviewConfig{settings.Review}
	}
	if defaults.Merge != nil {
		result.Merge = &settings.Merge
	}
	return result, nil
}

type Workstream struct {
	Owners       []string                   `json:"owners"`
	Members      []string                   `json:"members"`
	Release      *flow.ReleaseSettings      `json:"release"`
	Repos        *[]string                  `json:"repos"`
	Groups       *[]string                  `json:"groups"`
	Merge        *flow.PartialMergeSettings `json:"merge"`
	Review       *ReviewConfig              `json:"review"`
	PlanGate     *flow.PlanGate             `json:"plan_gate"`
	RunAs        *string                    `json:"run_as"`
	OwnerOnClaim *string                    `json:"owner_on_claim"`
	Name         string                     `json:"name"`
	Limits       flow.PartialLimits         `json:"limits"`
	AdoptLabel   *string                    `json:"adopt_label"`
	Intake       *Command                   `json:"intake"`
	Manager      *Manager                   `json:"manager"`
	Notify       *Notify                    `json:"notify,omitempty"`
	Publish      []Publisher                `json:"publish"`
	Dispatch     []Dispatcher               `json:"dispatch"`
}

func (ws *Workstream) UnmarshalJSON(data []byte) error {
	type workstream Workstream
	// Decode the manager after the name is known, regardless of field order.
	wire := struct {
		*workstream
		Manager  json.RawMessage `json:"manager"`
		Members  json.RawMessage `json:"members"`
		PlanGate json.RawMessage `json:"plan_gate"`
	}{workstream: (*workstream)(ws)}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err == nil && token == json.Delim('{') {
		seenNotify := false
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			if strings.EqualFold(key.(string), "notify") {
				if seenNotify {
					return fmt.Errorf("workstream %s: duplicate notify", ws.Name)
				}
				seenNotify = true
			}
			if err := decoder.Decode(new(json.RawMessage)); err != nil {
				return err
			}
		}
	}
	if wire.Manager != nil {
		if err := json.Unmarshal(wire.Manager, &ws.Manager); err != nil {
			return fmt.Errorf("workstream %s manager: %w", ws.Name, err)
		}
	}
	if wire.Members != nil {
		if !utf8.Valid(wire.Members) {
			return fmt.Errorf("workstream %s members: identities must be valid UTF-8", ws.Name)
		}
		if err := json.Unmarshal(wire.Members, &ws.Members); err != nil {
			return fmt.Errorf("workstream %s members: expected a list of identities", ws.Name)
		}
	}
	if wire.PlanGate != nil {
		decoder := json.NewDecoder(bytes.NewReader(wire.PlanGate))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&ws.PlanGate); err != nil {
			return fmt.Errorf("workstream %s plan_gate: %w", ws.Name, err)
		}
	}
	return nil
}

type ReviewConfig struct{ flow.PartialReviewSettings }

func (config *ReviewConfig) UnmarshalJSON(data []byte) error {
	var wire struct {
		ReadyRequires       *string           `json:"ready_requires"`
		ChangesRequested    *bool             `json:"changes_requested"`
		Command             *string           `json:"fix_command"`
		Quiet               *string           `json:"quiet_period"`
		HoldAskAfter        *string           `json:"hold_ask_after"`
		Trust               json.RawMessage   `json:"trust"`
		TrustedBots         *[]string         `json:"trusted_bots"`
		RequiredAIReviewers *[]string         `json:"required_ai_reviewers"`
		FallbackApprovers   *[]string         `json:"fallback_approvers"`
		ReplyFooter         *flow.ReplyFooter `json:"reply_footer"`
		PRFooter            *flow.ReplyFooter `json:"pr_footer"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	partial := flow.PartialReviewSettings{
		ReadyRequires:    wire.ReadyRequires,
		ChangesRequested: wire.ChangesRequested, Command: wire.Command, TrustedBots: wire.TrustedBots,
		RequiredAIReviewers: wire.RequiredAIReviewers, FallbackApprovers: wire.FallbackApprovers,
		ReplyFooter: wire.ReplyFooter, PRFooter: wire.PRFooter,
	}
	if wire.Quiet != nil {
		duration, err := time.ParseDuration(*wire.Quiet)
		if err != nil || duration < 0 || duration > 7*24*time.Hour || duration%time.Second != 0 {
			return fmt.Errorf("invalid review quiet_period")
		}
		seconds := int(duration / time.Second)
		partial.QuietSeconds = &seconds
	}
	if wire.HoldAskAfter != nil {
		duration, err := time.ParseDuration(*wire.HoldAskAfter)
		if err != nil || duration < 0 || duration > 7*24*time.Hour || duration%time.Second != 0 {
			return fmt.Errorf("invalid review hold_ask_after")
		}
		seconds := int(duration / time.Second)
		partial.HoldAskAfterSeconds = &seconds
	}
	if len(wire.Trust) > 0 {
		var trust string
		if err := json.Unmarshal(wire.Trust, &trust); err != nil {
			var logins []string
			if err := json.Unmarshal(wire.Trust, &logins); err != nil {
				return err
			}
			if len(logins) == 0 {
				return fmt.Errorf("empty review trust list")
			}
			partial.Logins = &logins
			trust = "logins"
		}
		partial.Trust = &trust
	}
	if _, err := partial.Merge(flow.DefaultReviewSettings()); err != nil {
		return err
	}
	config.PartialReviewSettings = partial
	return nil
}

type Schedule struct {
	Every string `json:"every"`
	Actor string `json:"actor"`
}

func (s Schedule) Interval() time.Duration {
	duration, _ := time.ParseDuration(s.Every)
	return duration
}

type Command struct {
	Schedule
	Command           []string `json:"command"`
	GitHubOwner       string   `json:"github_owner,omitempty"`
	GitHubPermissions string   `json:"github_permissions,omitempty"`
}

type Notify struct {
	Schedule
	Command []string `json:"command"`
	Batch   *int     `json:"batch"`
	Rules   bool     `json:"rules,omitempty"`
}

func (n *Notify) UnmarshalJSON(data []byte) error {
	type wire Notify
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*wire)(n))
}

func (n Notify) BatchSize() int {
	if n.Batch == nil {
		return 100
	}
	return *n.Batch
}

func (n Notify) validate() error {
	if n.BatchSize() < 1 || n.BatchSize() > 1000 {
		return fmt.Errorf("batch must be 1 to 1000")
	}
	return (Command{Schedule: n.Schedule, Command: n.Command}).validate()
}

type Manager struct {
	Command
	MaxFailures int `json:"max_failures"`
}

func (m *Manager) UnmarshalJSON(data []byte) error {
	type wire Manager
	*m = Manager{MaxFailures: 3}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*wire)(m))
}

func (m Manager) validate() error {
	if m.MaxFailures < 1 {
		return fmt.Errorf("max_failures must be positive")
	}
	return m.Command.validate()
}

type Publisher struct {
	Command
	Name  string `json:"name"`
	Batch *int   `json:"batch"`
}

func (p Publisher) BatchSize() int {
	if p.Batch == nil {
		return 100
	}
	return *p.Batch
}

type Poll struct {
	Schedule
	AdoptRepos       []string `json:"adopt_repos"`
	ReviewPageBudget *int     `json:"review_page_budget"`
}

func (poll Poll) Budget() int {
	if poll.ReviewPageBudget == nil {
		return github.DefaultReviewPageBudget
	}
	return *poll.ReviewPageBudget
}

func Load(path string, override ...func(*Config)) (Config, error) {
	data, err := ReadConfig(path)
	if err != nil {
		return Config{}, err
	}
	return ParseWith(data, override...)
}

func ReadConfig(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func Parse(reader io.Reader) (Config, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return Config{}, err
	}
	return ParseWith(data)
}

func ParseWith(data []byte, override ...func(*Config)) (Config, error) {
	var cfg Config
	wire := struct {
		*Config
		Operators json.RawMessage `json:"operators"`
	}{Config: &cfg}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return Config{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("expected exactly one JSON value")
	}
	if err := rejectDuplicateKeys(data, "teams", "team_notify", "board_url", "slack"); err != nil {
		return Config{}, err
	}
	if wire.Operators != nil {
		if !utf8.Valid(wire.Operators) {
			return Config{}, fmt.Errorf("operator identities must be valid UTF-8")
		}
		if err := json.Unmarshal(wire.Operators, &cfg.Operators); err != nil {
			return Config{}, fmt.Errorf("operators: %w", err)
		}
	}
	for _, apply := range override {
		apply(&cfg)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	defaults, err := cfg.WorkstreamDefaults.canonical()
	if err != nil {
		return Config{}, fmt.Errorf("workstream_defaults: %w", err)
	}
	cfg.WorkstreamDefaults = defaults
	return cfg, nil
}

func validateLimits(limits flow.PartialLimits) error {
	for name, value := range map[string]*int{"ready": limits.Ready, "plan": limits.Plan, "execute": limits.Execute, "review": limits.Review, "release": limits.Release} {
		if value != nil && *value < 0 {
			return fmt.Errorf("limits.%s must be nonnegative", name)
		}
	}
	return nil
}

func (defaults *WorkstreamDefaults) validate() error {
	if defaults == nil {
		return nil
	}
	if defaults.Merge != nil {
		if _, err := defaults.Merge.Merge(flow.DefaultMergeSettings()); err != nil {
			return err
		}
	}
	if defaults.Release != nil {
		if err := defaults.Release.Validate(); err != nil {
			return err
		}
	}
	if defaults.PlanGate != nil {
		if err := defaults.PlanGate.Validate(); err != nil {
			return err
		}
	}
	return validateLimits(defaults.Limits)
}

func (cfg Config) validate() error {
	if cfg.Version != 1 {
		return fmt.Errorf("version must be 1")
	}
	operators := map[string]bool{}
	for _, who := range cfg.Operators {
		if who == "" || !flow.ValidIdentity(who) || operators[who] {
			return fmt.Errorf("invalid or duplicate operator identity %q", who)
		}
		operators[who] = true
	}
	if err := validateActors(cfg.Operators); err != nil {
		return fmt.Errorf("operators: %w", err)
	}
	if _, err := cfg.LoopPolicy(nil); err != nil {
		return err
	}
	if cfg.Auth != nil {
		if err := cfg.Auth.Validate(); err != nil {
			return err
		}
	}
	if err := cfg.validateSlack(); err != nil {
		return err
	}
	if cfg.Branding != nil {
		if err := cfg.Branding.Validate(); err != nil {
			return err
		}
	}
	if err := cfg.WorkstreamDefaults.validate(); err != nil {
		return fmt.Errorf("workstream_defaults: %w", err)
	}
	if err := cfg.validateTeams(); err != nil {
		return err
	}
	names := map[string]bool{}
	var labels []string
	for index, ws := range cfg.Workstreams {
		if !flow.ValidWorkstreamName(ws.Name) || names[ws.Name] {
			return fmt.Errorf("invalid or duplicate workstream name %q", ws.Name)
		}
		names[ws.Name] = true
		if err := validateActors(ws.Owners); err != nil {
			return fmt.Errorf("workstream %s owners: %w", ws.Name, err)
		}
		members := map[string]bool{}
		for _, member := range ws.Members {
			if !flow.ValidMember(member) || members[member] {
				return fmt.Errorf("workstream %d members: invalid or duplicate member identity", index+1)
			}
			members[member] = true
		}
		if ws.Release != nil {
			if err := ws.Release.Validate(); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if ws.Merge != nil {
			if _, err := ws.Merge.Merge(flow.DefaultMergeSettings()); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if ws.PlanGate != nil {
			if err := ws.PlanGate.Validate(); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if err := validateLimits(ws.Limits); err != nil {
			return fmt.Errorf("workstream %s: %w", ws.Name, err)
		}
		if ws.RunAs != nil && strings.ContainsFunc(*ws.RunAs, unicode.IsControl) {
			return fmt.Errorf("workstream %s: invalid run_as", ws.Name)
		}
		if ws.OwnerOnClaim != nil {
			if err := flow.ValidateOwnerOnClaim(*ws.OwnerOnClaim); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if ws.Repos != nil {
			if _, err := flow.NormaliseRepos(*ws.Repos); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if ws.Groups != nil {
			if _, err := flow.NormaliseGroups(*ws.Groups); err != nil {
				return fmt.Errorf("workstream %s: %w", ws.Name, err)
			}
		}
		if ws.AdoptLabel != nil {
			label := strings.TrimSpace(*ws.AdoptLabel)
			if utf8.RuneCountInString(label) > 50 || strings.Contains(label, ",") {
				return fmt.Errorf("workstream %s: invalid adopt_label", ws.Name)
			}
			if label != "" {
				for _, existing := range labels {
					if strings.EqualFold(label, existing) {
						return fmt.Errorf("workstream %s: duplicate adopt_label", ws.Name)
					}
				}
				labels = append(labels, label)
			}
		}
		if ws.Intake != nil {
			if err := ws.Intake.validate(); err != nil {
				return fmt.Errorf("workstream %s intake: %w", ws.Name, err)
			}
		}
		if ws.Manager != nil {
			if err := ws.Manager.validate(); err != nil {
				return fmt.Errorf("workstream %s manager: %w", ws.Name, err)
			}
		}
		if ws.Notify != nil {
			if err := ws.Notify.validate(); err != nil {
				return fmt.Errorf("workstream %s notify: %w", ws.Name, err)
			}
		}
		publishers := map[string]bool{}
		dispatchers := map[string]bool{}
		for _, dispatcher := range ws.Dispatch {
			if !flow.ValidWorkstreamName(dispatcher.Name) || dispatchers[dispatcher.Name] {
				return fmt.Errorf("workstream %s: invalid or duplicate dispatcher name %q", ws.Name, dispatcher.Name)
			}
			dispatchers[dispatcher.Name] = true
			if err := dispatcher.Validate(); err != nil {
				return fmt.Errorf("dispatch %s/%s: %w", ws.Name, dispatcher.Name, err)
			}
		}
		for _, pub := range ws.Publish {
			if !flow.ValidWorkstreamName(pub.Name) || publishers[pub.Name] || dispatchers[pub.Name] {
				return fmt.Errorf("workstream %s: invalid or duplicate publisher name %q", ws.Name, pub.Name)
			}
			publishers[pub.Name] = true
			if pub.BatchSize() < 1 || pub.BatchSize() > 1000 {
				return fmt.Errorf("publish %s/%s: batch must be 1 to 1000", ws.Name, pub.Name)
			}
			if err := pub.Command.validate(); err != nil {
				return fmt.Errorf("publish %s/%s: %w", ws.Name, pub.Name, err)
			}
		}
	}
	if cfg.GitHubPoll != nil {
		if cfg.GitHubPoll.Budget() < 1 {
			return fmt.Errorf("github_poll: review_page_budget must be at least 1")
		}
		if err := cfg.GitHubPoll.Schedule.validate(); err != nil {
			return fmt.Errorf("github_poll: %w", err)
		}
		for _, repo := range cfg.GitHubPoll.AdoptRepos {
			if !github.ValidRepo(repo) {
				return fmt.Errorf("github_poll: adopt_repos must be OWNER/NAME")
			}
		}
	}
	return nil
}

func (s Schedule) validate() error {
	if s.Interval() <= 0 {
		return fmt.Errorf("every must be a positive duration")
	}
	return nil
}

func ValidGitHubPermissions(setting string) bool {
	return setting == "" || setting == "read" || setting == "write"
}

func (c Command) validate() error {
	if c.GitHubOwner != "" && !githubapp.ValidOwner(c.GitHubOwner) {
		return fmt.Errorf("invalid github_owner")
	}
	if !ValidGitHubPermissions(c.GitHubPermissions) {
		return fmt.Errorf("invalid github_permissions; use read or write")
	}
	if err := c.Schedule.validate(); err != nil {
		return err
	}
	if len(c.Command) == 0 || c.Command[0] == "" {
		return fmt.Errorf("command must have a nonempty executable")
	}
	return nil
}

func (cfg *Config) ResolveActors(fallback string) error {
	if cfg.Actor == "" {
		cfg.Actor = fallback
	}
	if cfg.Actor == "" {
		return fmt.Errorf("actor must not be empty")
	}
	for i := range cfg.Commands {
		if cfg.Commands[i].Actor == "" {
			cfg.Commands[i].Actor = cfg.Actor
		}
		if !flow.ValidActor(cfg.Commands[i].Actor) {
			return fmt.Errorf("registered command %s has an invalid actor", cfg.Commands[i].Name)
		}
	}
	for i := range cfg.Connectors {
		if cfg.Connectors[i].Actor == "" {
			cfg.Connectors[i].Actor = cfg.Actor
		}
		if !flow.ValidActor(cfg.Connectors[i].Actor) {
			return fmt.Errorf("connector %s has an invalid actor", cfg.Connectors[i].Name)
		}
	}
	resolve := func(s *Schedule) {
		if s.Actor == "" {
			s.Actor = cfg.Actor
		}
	}
	for idx := range cfg.Workstreams {
		ws := &cfg.Workstreams[idx]
		if ws.Intake != nil {
			resolve(&ws.Intake.Schedule)
		}
		if ws.Manager != nil {
			resolve(&ws.Manager.Schedule)
		}
		if ws.Notify != nil {
			resolve(&ws.Notify.Schedule)
		}
		for idx := range ws.Publish {
			resolve(&ws.Publish[idx].Schedule)
		}
		for idx := range ws.Dispatch {
			resolve(&ws.Dispatch[idx].Schedule)
		}
	}
	if cfg.GitHubPoll != nil {
		resolve(&cfg.GitHubPoll.Schedule)
	}
	if cfg.TeamNotify != nil {
		resolve(&cfg.TeamNotify.Schedule)
	}
	return nil
}
