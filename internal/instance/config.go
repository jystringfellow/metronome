package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/validation"
)

type Config struct {
	SkillSources       []SkillSource       `json:"skill_sources,omitempty"`
	Skills             []SkillEntry        `json:"skills,omitempty"`
	SkillResolver      *SkillResolver      `json:"skill_resolver,omitempty"`
	SkillMaxBytes      *int64              `json:"skill_max_bytes,omitempty"`
	SkillRetention     *string             `json:"skill_retention,omitempty"`
	WorkstreamCreation string              `json:"workstream_creation,omitempty"`
	Forks              map[string]string   `json:"forks,omitempty"`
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
	Review   *ReviewConfig                `json:"review"`
	Merge    *flow.PartialMergeSettings   `json:"merge"`
	Release  *flow.PartialReleaseSettings `json:"release"`
	PlanGate *flow.PlanGate               `json:"plan_gate"`
	Limits   flow.PartialLimits           `json:"limits"`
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
	settings := flow.WorkstreamDefaults{PlanGate: defaults.PlanGate, Limits: defaults.Limits}
	if defaults.Release != nil {
		settings.Release = *defaults.Release
	}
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
	result := &WorkstreamDefaults{PlanGate: settings.PlanGate, Limits: settings.Limits}
	if defaults.Release != nil {
		result.Release = &settings.Release
	}
	if defaults.Review != nil {
		result.Review = &ReviewConfig{PartialReviewSettings: settings.Review}
	}
	if defaults.Merge != nil {
		result.Merge = &settings.Merge
	}
	return result, nil
}

type Workstream struct {
	Collaborators []string                     `json:"collaborators"`
	Owners        []string                     `json:"owners"`
	Members       []string                     `json:"members"`
	Release       *flow.PartialReleaseSettings `json:"release"`
	Repos         *[]string                    `json:"repos"`
	Groups        *[]string                    `json:"groups"`
	Merge         *flow.PartialMergeSettings   `json:"merge"`
	Review        *ReviewConfig                `json:"review"`
	PlanGate      *flow.PlanGate               `json:"plan_gate"`
	RunAs         *string                      `json:"run_as"`
	OwnerOnClaim  *string                      `json:"owner_on_claim"`
	Name          string                       `json:"name"`
	Limits        flow.PartialLimits           `json:"limits"`
	AdoptLabel    *string                      `json:"adopt_label"`
	Intake        *Command                     `json:"intake"`
	Manager       *Manager                     `json:"manager"`
	Notify        *Notify                      `json:"notify,omitempty"`
	Publish       []Publisher                  `json:"publish"`
	Dispatch      []Dispatcher                 `json:"dispatch"`
}

func (ws *Workstream) UnmarshalJSON(data []byte) error {
	type workstream Workstream
	// Decode the manager after the name is known, regardless of field order.
	wire := struct {
		*workstream
		Manager       json.RawMessage `json:"manager"`
		Members       json.RawMessage `json:"members"`
		Collaborators json.RawMessage `json:"collaborators"`
		PlanGate      json.RawMessage `json:"plan_gate"`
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
			return &memberDecodeError{ws.Name, "identities must be valid UTF-8"}
		}
		if err := json.Unmarshal(wire.Members, &ws.Members); err != nil {
			return &memberDecodeError{ws.Name, "expected a list of identities"}
		}
	}
	if wire.Collaborators != nil {
		if !utf8.Valid(wire.Collaborators) {
			return &collaboratorDecodeError{ws.Name, "identities must be valid UTF-8"}
		}
		if err := json.Unmarshal(wire.Collaborators, &ws.Collaborators); err != nil {
			return &collaboratorDecodeError{ws.Name, "expected a list of identities"}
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

type ReviewConfig struct {
	flow.PartialReviewSettings
	invalidQuiet        bool
	invalidHoldAskAfter bool
	emptyTrust          bool
}

type reviewWire struct {
	ReadyRequires       *string           `json:"ready_requires"`
	PromoteDrafts       *string           `json:"promote_drafts"`
	ChangesRequested    *bool             `json:"changes_requested"`
	ApprovalCovers      *bool             `json:"approval_covers_bot_summaries"`
	Command             *string           `json:"fix_command"`
	Quiet               *string           `json:"quiet_period"`
	HoldAskAfter        *string           `json:"hold_ask_after"`
	Trust               json.RawMessage   `json:"trust"`
	TrustedBots         *[]string         `json:"trusted_bots"`
	RequiredAIReviewers *[]string         `json:"required_ai_reviewers"`
	FallbackApprovers   *[]string         `json:"fallback_approvers"`
	ApprovalChecks      *[]string         `json:"approval_checks"`
	ReplyFooter         *flow.ReplyFooter `json:"reply_footer"`
	PRFooter            *flow.ReplyFooter `json:"pr_footer"`

	AIReviewerAliases *map[string][]string `json:"ai_reviewer_aliases"`
}

func (config *ReviewConfig) UnmarshalJSON(data []byte) error {
	var wire reviewWire
	*config = ReviewConfig{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	partial := flow.PartialReviewSettings{
		ReadyRequires:    wire.ReadyRequires,
		PromoteDrafts:    wire.PromoteDrafts,
		ChangesRequested: wire.ChangesRequested, ApprovalCoversBotSummaries: wire.ApprovalCovers, Command: wire.Command, TrustedBots: wire.TrustedBots,
		RequiredAIReviewers: wire.RequiredAIReviewers, AIReviewerAliases: wire.AIReviewerAliases, FallbackApprovers: wire.FallbackApprovers,
		ReplyFooter: wire.ReplyFooter, PRFooter: wire.PRFooter, ApprovalChecks: wire.ApprovalChecks,
	}
	if wire.Quiet != nil {
		duration, err := time.ParseDuration(*wire.Quiet)
		if err != nil || duration < 0 || duration > 7*24*time.Hour || duration%time.Second != 0 {
			config.invalidQuiet = true
		} else {
			seconds := int(duration / time.Second)
			partial.QuietSeconds = &seconds
		}
	}
	if wire.HoldAskAfter != nil {
		duration, err := time.ParseDuration(*wire.HoldAskAfter)
		if err != nil || duration < 0 || duration > 7*24*time.Hour || duration%time.Second != 0 {
			config.invalidHoldAskAfter = true
		} else {
			seconds := int(duration / time.Second)
			partial.HoldAskAfterSeconds = &seconds
		}
	}
	if len(wire.Trust) > 0 {
		var trust string
		if err := json.Unmarshal(wire.Trust, &trust); err != nil {
			var logins []string
			if err := json.Unmarshal(wire.Trust, &logins); err != nil {
				return err
			}
			if len(logins) == 0 {
				config.emptyTrust = true
			} else {
				partial.Logins = &logins
			}
			trust = "logins"
		}
		if !config.emptyTrust {
			partial.Trust = &trust
		}
	}
	config.PartialReviewSettings = partial
	return nil
}

func (config *ReviewConfig) check(issues *validation.Issues, path string) {
	if config == nil {
		return
	}
	if config.invalidQuiet && issues.Add(path+".quiet_period", fmt.Errorf("invalid review quiet_period")) {
		return
	}
	if config.invalidHoldAskAfter && issues.Add(path+".hold_ask_after", fmt.Errorf("invalid review hold_ask_after")) {
		return
	}
	if config.emptyTrust && issues.Add(path+".trust", fmt.Errorf("empty review trust list")) {
		return
	}
	config.PartialReviewSettings.MergeWith(flow.DefaultReviewSettings(), issues, path)
}

func checkReviews(data []byte, issues *validation.Issues) {
	check := func(raw json.RawMessage, scope *validation.Issues) {
		_ = readObject(raw, func(key string, value json.RawMessage) error {
			if strings.EqualFold(key, "review") {
				var review *ReviewConfig
				if json.Unmarshal(value, &review) == nil {
					review.check(scope, "review")
				}
			}
			if scope.Stopped() {
				return scope.First()
			}
			return nil
		})
	}
	_ = readObject(data, func(key string, value json.RawMessage) error {
		switch {
		case strings.EqualFold(key, "workstream_defaults"):
			check(value, issues.Scope("workstream_defaults", "workstream_defaults"))
		case strings.EqualFold(key, "workstreams"):
			var entries []json.RawMessage
			if json.Unmarshal(value, &entries) == nil {
				for index, entry := range entries {
					check(entry, issues.Scope(validation.Path("workstreams", index), ""))
					if issues.Stopped() {
						break
					}
				}
			}
		}
		if issues.Stopped() {
			return issues.First()
		}
		return nil
	})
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
	AdoptRepos            []string `json:"adopt_repos"`
	ReviewPageBudget      *int     `json:"review_page_budget"`
	DroppedPRClosedWindow *string  `json:"dropped_pr_closed_window"`
}

// ClosedWindow returns the validated closed retained-PR polling window.
func (poll Poll) ClosedWindow() time.Duration {
	if poll.DroppedPRClosedWindow == nil {
		return github.DefaultDroppedPRClosedWindow
	}
	window, _ := time.ParseDuration(*poll.DroppedPRClosedWindow)
	return window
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
	cfg, err := Decode(data, override...)
	if err != nil {
		return Config{}, err
	}
	issues := &validation.Issues{}
	cfg.Check(data, issues)
	if err := issues.First(); err != nil {
		return Config{}, err
	}
	defaults, err := cfg.WorkstreamDefaults.canonical()
	if err != nil {
		return Config{}, fmt.Errorf("workstream_defaults: %w", err)
	}
	cfg.WorkstreamDefaults = defaults
	forks := make(map[string]string, len(cfg.Forks))
	for repo, fork := range cfg.Forks {
		forks[strings.ToLower(repo)] = strings.ToLower(fork)
	}
	cfg.Forks = forks
	return cfg, nil
}

func Decode(data []byte, override ...func(*Config)) (Config, error) {
	var cfg Config
	wire := struct {
		*Config
		Operators json.RawMessage `json:"operators"`
		Forks     json.RawMessage `json:"forks"`
	}{Config: &cfg}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return Config{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return Config{}, fmt.Errorf("expected exactly one JSON value: %w", err)
		}
		return Config{}, fmt.Errorf("expected exactly one JSON value")
	}
	if err := rejectDuplicateKeys(data, "teams", "team_notify", "board_url", "slack", "forks"); err != nil {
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
	if wire.Forks != nil {
		if err := json.Unmarshal(wire.Forks, &cfg.Forks); err != nil {
			return Config{}, fmt.Errorf("forks: %w", err)
		}
		if !bytes.Equal(bytes.TrimSpace(wire.Forks), []byte("null")) {
			if err := rejectDuplicateKeys(wire.Forks); err != nil {
				return Config{}, fmt.Errorf("forks: %w", err)
			}
		}
	}
	for _, apply := range override {
		apply(&cfg)
	}
	return cfg, nil
}

func (defaults *WorkstreamDefaults) check(issues *validation.Issues) {
	if defaults == nil {
		return
	}
	checks := issues.Scope("workstream_defaults", "workstream_defaults")
	if issues.All {
		settings := flow.WorkstreamDefaults{PlanGate: defaults.PlanGate, Limits: defaults.Limits}
		if defaults.Release != nil {
			settings.Release = *defaults.Release
		}
		if defaults.Merge != nil {
			settings.Merge = *defaults.Merge
		}
		settings.CanonicalWith(checks)
		return
	}
	if defaults.Merge != nil {
		defaults.Merge.MergeWith(flow.DefaultMergeSettings(), checks, "merge")
		if issues.Stopped() {
			return
		}
	}
	if defaults.Release != nil {
		if key, err := defaults.Release.Check(); checks.Add(key, err) {
			return
		}
	}
	if defaults.PlanGate != nil {
		defaults.PlanGate.Check(checks.Scope("plan_gate", ""))
		if issues.Stopped() {
			return
		}
	}
	defaults.Limits.Check(checks)
}

func (cfg Config) Check(data []byte, issues *validation.Issues) {
	cfg.checkSkills(issues)
	if issues.Stopped() {
		return
	}
	if cfg.WorkstreamCreation != "" && cfg.WorkstreamCreation != "anyone" && cfg.WorkstreamCreation != "operators" {
		if issues.Add("workstream_creation", fmt.Errorf("workstream_creation must be anyone or operators")) {
			return
		}
	}
	cfg.CheckCollaborators(issues)
	if issues.Stopped() {
		return
	}

	if len(cfg.Forks) > 50 && issues.Add("forks", fmt.Errorf("forks: at most 50 entries are allowed")) {
		return
	}
	seenForks := map[string]bool{}
	for _, repo := range slices.Sorted(maps.Keys(cfg.Forks)) {
		fork := cfg.Forks[repo]
		key := strings.ToLower(repo)
		if !github.ValidRepo(repo) || !github.ValidRepo(fork) || strings.EqualFold(repo, fork) || seenForks[key] {
			if issues.Add("forks", fmt.Errorf("forks: invalid or duplicate mapping %q to %q", repo, fork)) {
				return
			}
		}
		seenForks[key] = true
	}
	checkReviews(data, issues)
	if issues.Stopped() {
		return
	}
	if cfg.Version != 1 && issues.Add("version", fmt.Errorf("version must be 1")) {
		return
	}
	operators := map[string]bool{}
	for index, who := range cfg.Operators {
		if who == "" || !flow.ValidIdentity(who) || operators[who] {
			if issues.Add(validation.Path("operators", index), fmt.Errorf("invalid or duplicate operator identity %q", who), "invalid or duplicate operator identity") {
				return
			}
		}
		operators[who] = true
	}
	for index, who := range cfg.Operators {
		if flow.ValidIdentity(who) && !flow.ValidActor(who) && issues.Add(validation.Path("operators", index), fmt.Errorf("operators: invalid or duplicate actor")) {
			return
		}
	}
	if !issues.All {
		cfg.CheckLoopPolicy(nil, AppUnavailable, issues)
		if issues.Stopped() {
			return
		}
	}
	if cfg.Auth != nil {
		cfg.Auth.Check(issues)
		if issues.Stopped() {
			return
		}
	}
	cfg.checkSlack(issues)
	if issues.Stopped() {
		return
	}
	if cfg.Branding != nil {
		cfg.Branding.Check(issues)
		if issues.Stopped() {
			return
		}
	}
	cfg.WorkstreamDefaults.check(issues)
	if issues.Stopped() {
		return
	}
	cfg.checkTeams(issues)
	if issues.Stopped() {
		return
	}
	names := map[string]bool{}
	var labels []string
	for index, ws := range cfg.Workstreams {
		path := validation.Path("workstreams", index)
		checks := issues.Scope(path, "workstream "+ws.Name)
		if !flow.ValidWorkstreamName(ws.Name) || names[ws.Name] {
			if issues.Add(validation.Path(path, "name"), fmt.Errorf("invalid or duplicate workstream name %q", ws.Name)) {
				return
			}
		}
		names[ws.Name] = true
		checkActors(ws.Owners, issues.Scope(path+".owners", "workstream "+ws.Name+" owners"))
		if issues.Stopped() {
			return
		}
		members := map[string]bool{}
		for memberIndex, member := range ws.Members {
			if !flow.ValidMember(member) || members[member] {
				if issues.Add(validation.Path(path, "members", memberIndex), fmt.Errorf("workstream %d members: invalid or duplicate member identity", index+1), "invalid or duplicate member identity") {
					return
				}
			}
			members[member] = true
		}
		if ws.Release != nil {
			if key, err := ws.Release.Check(); err != nil {
				if issues.Add(validation.Path(path, key), fmt.Errorf("workstream %s: %w", ws.Name, err)) {
					return
				}
			}
		}
		if ws.Merge != nil {
			ws.Merge.MergeWith(flow.DefaultMergeSettings(), checks, "merge")
			if issues.Stopped() {
				return
			}
		}
		if ws.PlanGate != nil {
			ws.PlanGate.Check(checks.Scope("plan_gate", ""))
			if issues.Stopped() {
				return
			}
		}
		ws.Limits.Check(checks)
		if issues.Stopped() {
			return
		}
		if ws.RunAs != nil && strings.ContainsFunc(*ws.RunAs, unicode.IsControl) {
			if issues.Add(validation.Path(path, "run_as"), fmt.Errorf("workstream %s: invalid run_as", ws.Name)) {
				return
			}
		}
		if ws.OwnerOnClaim != nil {
			if err := flow.ValidateOwnerOnClaim(*ws.OwnerOnClaim); err != nil {
				if issues.Add(validation.Path(path, "owner_on_claim"), fmt.Errorf("workstream %s: %w", ws.Name, err)) {
					return
				}
			}
		}
		if ws.Repos != nil {
			if _, err := flow.NormaliseRepos(*ws.Repos); err != nil {
				if issues.Add(validation.Path(path, "repos"), fmt.Errorf("workstream %s: %w", ws.Name, err)) {
					return
				}
			}
		}
		if ws.Groups != nil {
			if _, err := flow.NormaliseGroups(*ws.Groups); err != nil {
				if issues.Add(validation.Path(path, "groups"), fmt.Errorf("workstream %s: %w", ws.Name, err)) {
					return
				}
			}
		}
		if ws.AdoptLabel != nil {
			label := strings.TrimSpace(*ws.AdoptLabel)
			if utf8.RuneCountInString(label) > 50 || strings.Contains(label, ",") {
				if issues.Add(validation.Path(path, "adopt_label"), fmt.Errorf("workstream %s: invalid adopt_label", ws.Name)) {
					return
				}
			}
			if label != "" {
				for _, existing := range labels {
					if strings.EqualFold(label, existing) {
						if issues.Add(validation.Path(path, "adopt_label"), fmt.Errorf("workstream %s: duplicate adopt_label", ws.Name)) {
							return
						}
					}
				}
				labels = append(labels, label)
			}
		}
		if ws.Intake != nil {
			loop := issues.Scope(path+".intake", "workstream "+ws.Name+" intake")

			(*ws.Intake).check(loop)
			if issues.Stopped() {
				return
			}
		}
		if ws.Manager != nil {
			loop := issues.Scope(path+".manager", "workstream "+ws.Name+" manager")
			if ws.Manager.MaxFailures < 1 && loop.Add("max_failures", fmt.Errorf("max_failures must be positive")) {
				return
			}
			(ws.Manager.Command).check(loop)
			if issues.Stopped() {
				return
			}
		}
		if ws.Notify != nil {
			loop := issues.Scope(path+".notify", "workstream "+ws.Name+" notify")
			if (ws.Notify.BatchSize() < 1 || ws.Notify.BatchSize() > 1000) && loop.Add("batch", fmt.Errorf("batch must be 1 to 1000")) {
				return
			}
			(Command{Schedule: ws.Notify.Schedule, Command: ws.Notify.Command}).check(loop)
			if issues.Stopped() {
				return
			}
		}
		publishers := map[string]bool{}
		dispatchers := map[string]bool{}
		for index, dispatcher := range ws.Dispatch {
			field := validation.Path("dispatch", index)
			if !flow.ValidWorkstreamName(dispatcher.Name) || dispatchers[dispatcher.Name] {
				if issues.Add(validation.Path(path, field+".name"), fmt.Errorf("workstream %s: invalid or duplicate dispatcher name %q", ws.Name, dispatcher.Name)) {
					return
				}
			}
			dispatchers[dispatcher.Name] = true
			dispatcher.check(issues.Scope(validation.Path(path, field), "dispatch "+ws.Name+"/"+dispatcher.Name))
			if issues.Stopped() {
				return
			}
		}
		for index, pub := range ws.Publish {
			field := validation.Path("publish", index)
			if !flow.ValidWorkstreamName(pub.Name) || publishers[pub.Name] || dispatchers[pub.Name] {
				if issues.Add(validation.Path(path, field+".name"), fmt.Errorf("workstream %s: invalid or duplicate publisher name %q", ws.Name, pub.Name)) {
					return
				}
			}
			publishers[pub.Name] = true
			if pub.BatchSize() < 1 || pub.BatchSize() > 1000 {
				if issues.Add(validation.Path(path, field+".batch"), fmt.Errorf("publish %s/%s: batch must be 1 to 1000", ws.Name, pub.Name)) {
					return
				}
			}
			pub.Command.check(issues.Scope(validation.Path(path, field), "publish "+ws.Name+"/"+pub.Name))
			if issues.Stopped() {
				return
			}
		}
	}
	if cfg.GitHubPoll != nil {
		if raw := cfg.GitHubPoll.DroppedPRClosedWindow; raw != nil {
			window, err := time.ParseDuration(*raw)
			if err != nil || window <= 0 || window%time.Second != 0 {
				if issues.Add("github_poll.dropped_pr_closed_window", fmt.Errorf("github_poll: dropped_pr_closed_window must be a positive whole-second Go duration")) {
					return
				}
			}
		}
		if cfg.GitHubPoll.Budget() < 1 {
			if issues.Add("github_poll.review_page_budget", fmt.Errorf("github_poll: review_page_budget must be at least 1")) {
				return
			}
		}
		if err := cfg.GitHubPoll.Schedule.validate(); err != nil {
			if issues.Add("github_poll.every", fmt.Errorf("github_poll: %w", err)) {
				return
			}
		}
		for index, repo := range cfg.GitHubPoll.AdoptRepos {
			if !github.ValidRepo(repo) {
				if issues.Add(validation.Path("github_poll.adopt_repos", index), fmt.Errorf("github_poll: adopt_repos must be OWNER/NAME")) {
					return
				}
			}
		}
	}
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

func (c Command) check(issues *validation.Issues) {
	if c.GitHubOwner != "" && !githubapp.ValidOwner(c.GitHubOwner) {
		if issues.Add("github_owner", fmt.Errorf("invalid github_owner")) {
			return
		}
	}
	if !ValidGitHubPermissions(c.GitHubPermissions) {
		if issues.Add("github_permissions", fmt.Errorf("invalid github_permissions; use read or write")) {
			return
		}
	}
	if issues.Add("every", c.Schedule.validate()) {
		return
	}
	if len(c.Command) == 0 || c.Command[0] == "" {
		issues.Add("command", fmt.Errorf("command must have a nonempty executable"))
	}
}

func (cfg *Config) ResolveActors(fallback string) error {
	issues := &validation.Issues{}
	cfg.ResolveActorsWith(fallback, issues)
	return issues.First()
}

func (cfg *Config) ResolveActorsWith(fallback string, issues *validation.Issues) {
	if cfg.Actor == "" {
		cfg.Actor = fallback
	}
	if cfg.Actor == "" {
		if issues.Add("actor", fmt.Errorf("actor must not be empty")) {
			return
		}
	}
	for i := range cfg.Commands {
		if cfg.Commands[i].Actor == "" {
			cfg.Commands[i].Actor = cfg.Actor
		}
		if !flow.ValidActor(cfg.Commands[i].Actor) && (!issues.All || cfg.Commands[i].Actor != "") {
			if issues.Add(validation.Path("commands", i, "actor"), fmt.Errorf("registered command %s has an invalid actor", cfg.Commands[i].Name), "invalid actor") {
				return
			}
		}
	}
	for i := range cfg.Connectors {
		if cfg.Connectors[i].Actor == "" {
			cfg.Connectors[i].Actor = cfg.Actor
		}
		if !flow.ValidActor(cfg.Connectors[i].Actor) && (!issues.All || cfg.Connectors[i].Actor != "") {
			if issues.Add(validation.Path("connectors", i, "actor"), fmt.Errorf("connector %s has an invalid actor", cfg.Connectors[i].Name), "invalid actor") {
				return
			}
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
}

// ServiceActors matches the identities reserved by engine startup, including actor defaults.
func (cfg Config) ServiceActors() map[string]bool {
	actors := map[string]bool{}
	reserve := func(actor string) {
		if actor == "" {
			actor = cfg.Actor
		}
		if actor != "" {
			actors[actor] = true
		}
	}
	reserve(cfg.Actor)
	if cfg.GitHubPoll != nil {
		reserve(cfg.GitHubPoll.Actor)
	}
	if cfg.TeamNotify != nil {
		reserve(cfg.TeamNotify.Actor)
	}
	if cfg.Slack != nil {
		reserve(flow.SystemActor)
	}
	for _, actor := range cfg.IntakeActors() {
		reserve(actor)
	}
	for _, command := range cfg.Commands {
		reserve(command.Actor)
	}
	for _, ws := range cfg.Workstreams {
		if ws.Manager != nil {
			reserve(ws.Manager.Actor)
		}
		if ws.Notify != nil {
			reserve(ws.Notify.Actor)
		}
		for _, publisher := range ws.Publish {
			reserve(publisher.Actor)
		}
		for _, dispatcher := range ws.Dispatch {
			reserve(dispatcher.Actor)
		}
	}
	return actors
}

func (cfg Config) CheckCollaborators(issues *validation.Issues) {
	reserved := cfg.ServiceActors()
	for _, ws := range cfg.Workstreams {
		if ws.RunAs != nil && *ws.RunAs != "" {
			reserved[*ws.RunAs] = true
		}
	}
	for index, ws := range cfg.Workstreams {
		seen := map[string]bool{}
		for entry, actor := range ws.Collaborators {
			if !flow.ValidMember(actor) || seen[actor] || reserved[actor] {
				if issues.Add(validation.Path("workstreams", index, "collaborators", entry), fmt.Errorf("workstream %d collaborators: invalid, duplicate or reserved collaborator identity", index+1), "invalid, duplicate or reserved collaborator identity") {
					return
				}
			}
			seen[actor] = true
		}
	}
}
