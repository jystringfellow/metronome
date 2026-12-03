package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type Team struct {
	Name    string    `json:"name"`
	Repos   []string  `json:"repos"`
	Channel string    `json:"channel"`
	Mention string    `json:"mention"`
	Since   time.Time `json:"since"`
}

var teamSinceFormat = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

func (team *Team) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("team must be valid UTF-8")
	}
	type wire Team
	value := struct {
		*wire
		Since string `json:"since"`
	}{wire: (*wire)(team)}
	if err := decodeTeamObject(data, &value); err != nil {
		return err
	}
	since := parseTeamSince(value.Since)
	if since.IsZero() {
		return fmt.Errorf("team since must be an RFC 3339 timestamp")
	}
	team.Since = since
	for idx, repo := range team.Repos {
		if !github.ValidRepo(repo) {
			return fmt.Errorf("team repos must be OWNER/NAME")
		}
		team.Repos[idx] = strings.ToLower(repo)
	}
	return nil
}

func parseTeamSince(value string) time.Time {
	since, err := time.Parse(time.RFC3339, value)
	if err != nil || !teamSinceFormat.MatchString(value) {
		return time.Time{}
	}
	return since
}

type TeamNotify struct {
	Schedule
	Command      []string  `json:"command"`
	Batch        *int      `json:"batch"`
	RouteCommand []string  `json:"route_command,omitempty"`
	RouteSince   time.Time `json:"route_since,omitzero"`
	Workstreams  []string  `json:"workstreams,omitempty"`
}

func (notify *TeamNotify) UnmarshalJSON(data []byte) error {
	type wire TeamNotify
	value := struct {
		*wire
		RouteCommand json.RawMessage `json:"route_command"`
		RouteSince   json.RawMessage `json:"route_since"`
		Workstreams  json.RawMessage `json:"workstreams"`
	}{wire: (*wire)(notify)}
	if err := decodeTeamObject(data, &value); err != nil {
		return err
	}
	if value.RouteCommand != nil {
		if err := json.Unmarshal(value.RouteCommand, &notify.RouteCommand); err != nil || len(notify.RouteCommand) == 0 || notify.RouteCommand[0] == "" {
			return fmt.Errorf("team_notify: route_command must be a nonempty argv")
		}
	}
	if value.RouteSince != nil {
		var since string
		if json.Unmarshal(value.RouteSince, &since) != nil {
			return fmt.Errorf("team_notify: route_since must be an RFC 3339 timestamp")
		}
		notify.RouteSince = parseTeamSince(since)
		if notify.RouteSince.IsZero() {
			return fmt.Errorf("team_notify: route_since must be an RFC 3339 timestamp")
		}
	}
	notify.Workstreams = nil
	if value.Workstreams != nil {
		invalid := fmt.Errorf("team_notify: workstreams must be a nonempty list of unique workstream names")
		if json.Unmarshal(value.Workstreams, &notify.Workstreams) != nil || len(notify.Workstreams) == 0 {
			return invalid
		}
		seen := make(map[string]bool, len(notify.Workstreams))
		for _, name := range notify.Workstreams {
			if !flow.ValidWorkstreamName(name) || seen[name] {
				return invalid
			}
			seen[name] = true
		}
	}
	return nil
}

func (cfg Config) TeamRouteFloor() time.Time {
	floor := cfg.TeamNotify.RouteSince
	for _, team := range cfg.Teams {
		if team.Since.Before(floor) {
			floor = team.Since
		}
	}
	return floor
}

type RoutedTeam struct {
	Repo, Team, Channel, Mention string
	Since                        time.Time
}

func ParseRouteReport(data []byte, asked map[string]bool) ([]RoutedTeam, error) {
	invalid := fmt.Errorf("invalid team route report")
	var report map[string]json.RawMessage
	if !utf8.Valid(data) || !json.Valid(data) || decodeTeamObject(data, &report) != nil || len(report) != 1 {
		return nil, invalid
	}
	var entries []json.RawMessage
	if json.Unmarshal(report["routes"], &entries) != nil || entries == nil {
		return nil, invalid
	}
	routes := make([]RoutedTeam, 0, len(entries))
	seen := make(map[string]bool, len(asked))
	for _, entry := range entries {
		var fields map[string]string
		if decodeTeamObject(entry, &fields) != nil {
			return nil, invalid
		}
		route := RoutedTeam{Repo: strings.ToLower(fields["repo"]), Team: fields["team"], Channel: fields["channel"], Mention: fields["mention"]}
		if !github.ValidRepo(fields["repo"]) || !asked[route.Repo] || seen[route.Repo] || !flow.ValidWorkstreamName(route.Team) ||
			!validTeamDestination(route.Channel) || !validTeamDestination(route.Mention) {
			return nil, invalid
		}
		if since, ok := fields["since"]; ok {
			route.Since = parseTeamSince(since)
			if route.Since.IsZero() || len(fields) != 5 {
				return nil, invalid
			}
		} else if len(fields) != 4 {
			return nil, invalid
		}
		seen[route.Repo] = true
		routes = append(routes, route)
	}
	return routes, nil
}

func (notify TeamNotify) BatchSize() int {
	if notify.Batch == nil {
		return 50
	}
	return *notify.Batch
}

func decodeTeamObject(data []byte, value any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	return rejectDuplicateKeys(data)
}

func rejectDuplicateKeys(data []byte, names ...string) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("expected a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		name := key.(string)
		check := len(names) == 0
		for _, field := range names {
			check = check || strings.EqualFold(name, field)
		}
		if check {
			for previous := range seen {
				if strings.EqualFold(name, previous) {
					return fmt.Errorf("duplicate configuration field %q", name)
				}
			}
			seen[name] = true
		}
		if err := dec.Decode(new(json.RawMessage)); err != nil {
			return err
		}
	}
	return nil
}

func validTeamDestination(value string) bool {
	return len(value) >= 1 && len(value) <= 256 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) == -1
}

func (cfg Config) validateTeams() error {
	if cfg.TeamNotify == nil {
		if len(cfg.Teams) > 0 {
			return fmt.Errorf("teams requires team_notify")
		}
		return nil
	}
	notify := cfg.TeamNotify
	hasRoute := len(notify.RouteCommand) > 0
	if hasRoute == notify.RouteSince.IsZero() {
		return fmt.Errorf("team_notify: route_command and route_since must be configured together")
	}
	if !hasRoute && len(cfg.Teams) == 0 {
		return fmt.Errorf("team_notify requires teams or route_command")
	}
	if notify.BatchSize() < 1 || notify.BatchSize() > 100 {
		return fmt.Errorf("team_notify: batch must be 1 to 100")
	}
	if notify.Actor != "" && !flow.ValidActor(notify.Actor) {
		return fmt.Errorf("team_notify: invalid actor")
	}
	if err := (Command{Schedule: notify.Schedule, Command: notify.Command}).validate(); err != nil {
		return fmt.Errorf("team_notify: %w", err)
	}
	names, repos := map[string]bool{}, map[string]bool{}
	for _, team := range cfg.Teams {
		if !flow.ValidWorkstreamName(team.Name) || names[team.Name] {
			return fmt.Errorf("teams: invalid or duplicate team name")
		}
		names[team.Name] = true
		if !validTeamDestination(team.Channel) || !validTeamDestination(team.Mention) {
			return fmt.Errorf("teams: invalid channel or mention")
		}
		if len(team.Repos) == 0 || team.Since.IsZero() {
			return fmt.Errorf("teams: each team requires repos and since")
		}
		for _, repo := range team.Repos {
			if !github.ValidRepo(repo) || strings.ToLower(repo) != repo || repos[repo] {
				return fmt.Errorf("teams: invalid or duplicate repo")
			}
			repos[repo] = true
			if len(repos) > 1000 {
				return fmt.Errorf("teams: at most 1000 repos are allowed")
			}
		}
	}
	return nil
}
