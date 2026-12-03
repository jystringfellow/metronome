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
	since, err := time.Parse(time.RFC3339, value.Since)
	if err != nil || !teamSinceFormat.MatchString(value.Since) || since.IsZero() {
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

type TeamNotify struct {
	Schedule
	Command []string `json:"command"`
	Batch   *int     `json:"batch"`
}

func (notify *TeamNotify) UnmarshalJSON(data []byte) error {
	type wire TeamNotify
	return decodeTeamObject(data, (*wire)(notify))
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
	if (len(cfg.Teams) > 0) != (cfg.TeamNotify != nil) {
		return fmt.Errorf("teams and team_notify must be configured together")
	}
	if cfg.TeamNotify == nil {
		return nil
	}
	notify := cfg.TeamNotify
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
