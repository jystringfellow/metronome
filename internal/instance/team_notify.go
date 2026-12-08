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
	"github.com/jystringfellow/metronome/internal/validation"
)

type Team struct {
	Name       string    `json:"name"`
	Repos      []string  `json:"repos,omitempty"`
	Channel    string    `json:"channel,omitempty"`
	Mention    string    `json:"mention,omitempty"`
	Since      time.Time `json:"since,omitzero"`
	Stages     []string  `json:"stages,omitempty"`
	repoFields bool
}

var teamSinceFormat = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

func (team *Team) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("team must be valid UTF-8")
	}
	type wire Team
	value := struct {
		*wire
		Since  json.RawMessage `json:"since"`
		Stages json.RawMessage `json:"stages"`
	}{wire: (*wire)(team)}
	if err := decodeTeamObject(data, &value); err != nil {
		return err
	}
	if value.Since != nil {
		if !decodeTeamTime(value.Since, &team.Since) {
			return fmt.Errorf("team since must be an RFC 3339 timestamp")
		}
	}
	if err := decodeStages(value.Stages, &team.Stages, "teams: stages"); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(data, &fields)
	for name := range fields {
		switch strings.ToLower(name) {
		case "repos", "channel", "mention", "since":
			team.repoFields = true
		}
	}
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
	Command       []string  `json:"command"`
	Batch         *int      `json:"batch"`
	RouteCommand  []string  `json:"route_command,omitempty"`
	RoutePaths    bool      `json:"route_paths,omitempty"`
	RouteSince    time.Time `json:"route_since,omitzero"`
	Stages        []string  `json:"stages,omitempty"`
	PerHead       bool      `json:"per_head,omitempty"`
	StagesSince   time.Time `json:"stages_since,omitzero"`
	Workstreams   []string  `json:"workstreams,omitempty"`
	ReportVersion int       `json:"report_version,omitempty"`
	perHeadSet    bool
}

func (notify *TeamNotify) UnmarshalJSON(data []byte) error {
	type wire TeamNotify
	value := struct {
		*wire
		RouteCommand  json.RawMessage `json:"route_command"`
		RoutePaths    json.RawMessage `json:"route_paths"`
		RouteSince    json.RawMessage `json:"route_since"`
		Stages        json.RawMessage `json:"stages"`
		PerHead       json.RawMessage `json:"per_head"`
		StagesSince   json.RawMessage `json:"stages_since"`
		Workstreams   json.RawMessage `json:"workstreams"`
		ReportVersion json.RawMessage `json:"report_version"`
	}{wire: (*wire)(notify)}
	if err := decodeTeamObject(data, &value); err != nil {
		return err
	}
	notify.ReportVersion = 1
	switch string(value.ReportVersion) {
	case "", "1":
	case "2":
		notify.ReportVersion = 2
	default:
		return fmt.Errorf("team_notify: report_version must be 1 or 2")
	}
	if value.RouteCommand != nil {
		if err := json.Unmarshal(value.RouteCommand, &notify.RouteCommand); err != nil || len(notify.RouteCommand) == 0 || notify.RouteCommand[0] == "" {
			return fmt.Errorf("team_notify: route_command must be a nonempty argv")
		}
	}
	if value.RouteSince != nil && !decodeTeamTime(value.RouteSince, &notify.RouteSince) {
		return fmt.Errorf("team_notify: route_since must be an RFC 3339 timestamp")
	}
	if value.RoutePaths != nil {
		var enabled *bool
		if json.Unmarshal(value.RoutePaths, &enabled) != nil || enabled == nil {
			return fmt.Errorf("team_notify: route_paths must be a bool")
		}
		notify.RoutePaths = *enabled
	}
	if value.StagesSince != nil && !decodeTeamTime(value.StagesSince, &notify.StagesSince) {
		return fmt.Errorf("team_notify: stages_since must be a nonzero RFC 3339 timestamp")
	}
	if value.PerHead != nil {
		var perHead *bool
		if json.Unmarshal(value.PerHead, &perHead) != nil || perHead == nil {
			return fmt.Errorf("team_notify: per_head must be a bool")
		}
		notify.PerHead, notify.perHeadSet = *perHead, true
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
	return decodeStages(value.Stages, &notify.Stages, "team_notify: stages")
}

func decodeTeamTime(data json.RawMessage, target *time.Time) bool {
	var value string
	if json.Unmarshal(data, &value) != nil {
		return false
	}
	*target = parseTeamSince(value)
	return !target.IsZero()
}

func decodeStages(data json.RawMessage, target *[]string, field string) error {
	if data != nil && (json.Unmarshal(data, target) != nil || !flow.ValidTeamStages(*target)) {
		return fmt.Errorf("%s must be a nonempty ordered list of distinct notice stages", field)
	}
	return nil
}

func (notify *TeamNotify) ThreadReports() bool { return notify != nil && notify.ReportVersion == 2 }

func (cfg Config) TeamStaged() bool {
	notify := cfg.TeamNotify
	if notify == nil {
		return false
	}
	if notify.RoutePaths || notify.ThreadReports() || notify.Stages != nil || notify.PerHead || notify.perHeadSet || !notify.StagesSince.IsZero() {
		return true
	}
	for _, team := range cfg.Teams {
		if team.Stages != nil {
			return true
		}
	}
	return false
}

func (cfg Config) TeamStages(name string) []string {
	for _, team := range cfg.Teams {
		if team.Name == name && len(team.Stages) > 0 {
			return team.Stages
		}
	}
	if cfg.TeamNotify != nil && len(cfg.TeamNotify.Stages) > 0 {
		return cfg.TeamNotify.Stages
	}
	return []string{flow.TeamStageReady}
}

func (cfg Config) TeamRouteFloor() time.Time {
	floor := cfg.TeamNotify.RouteSince
	for _, team := range cfg.Teams {
		if !team.Since.IsZero() && (floor.IsZero() || team.Since.Before(floor)) {
			floor = team.Since
		}
	}
	return floor
}

// RoutedTeam is either a destination or an explicit Gap/Retry reason. Outcome
// entries have no destination fields; parsers enforce this exclusive choice.
type RoutedTeam struct {
	Repo, Team, Channel, Mention string
	Gap, Retry                   string
	Since                        time.Time
}

type PRRoute struct {
	Gap, Retry string
	Teams      []RoutedTeam
	Unroutable *flow.PRUnroutable
}

func ParseRouteReport(data []byte, asked map[string]bool) ([]RoutedTeam, error) {
	routes, _, err := parseRouteReport(data, asked, nil)
	return routes, err
}

func ParsePathRouteReport(data []byte, asked, prs map[string]bool) ([]RoutedTeam, map[string]PRRoute, error) {
	if prs == nil {
		prs = map[string]bool{}
	}
	return parseRouteReport(data, asked, prs)
}

func parseRouteReport(data []byte, asked, prs map[string]bool) ([]RoutedTeam, map[string]PRRoute, error) {
	invalid := fmt.Errorf("invalid team route report")
	var report map[string]json.RawMessage
	if !utf8.Valid(data) || !json.Valid(data) || decodeTeamObject(data, &report) != nil {
		return nil, nil, invalid
	}
	for name := range report {
		if name != "routes" && (name != "pr_routes" || prs == nil) {
			return nil, nil, invalid
		}
	}
	var entries []json.RawMessage
	if json.Unmarshal(report["routes"], &entries) != nil || entries == nil {
		return nil, nil, invalid
	}
	routes := make([]RoutedTeam, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		route, ok := parseRoutedTeam(entry, true)
		if !ok {
			var fields map[string]json.RawMessage
			var repo string
			if decodeTeamObject(entry, &fields) == nil && json.Unmarshal(fields["repo"], &repo) == nil && github.ValidRepo(repo) {
				route.Repo = strings.ToLower(repo)
				route.Gap, route.Retry, ok = DecodeTeamOutcome(entry, "repo")
			}
		}
		if !ok || !asked[route.Repo] || seen[route.Repo] {
			return nil, nil, invalid
		}
		seen[route.Repo] = true
		routes = append(routes, route)
	}
	prRoutes := map[string]PRRoute{}
	if raw := report["pr_routes"]; raw != nil {
		if json.Unmarshal(raw, &entries) != nil || entries == nil {
			return nil, nil, invalid
		}
		for _, entry := range entries {
			var fields map[string]json.RawMessage
			var pr string
			var teams []json.RawMessage
			if decodeTeamObject(entry, &fields) != nil || len(fields) != 2 || json.Unmarshal(fields["pr"], &pr) != nil ||
				!prs[pr] {
				return nil, nil, invalid
			}
			if _, duplicate := prRoutes[pr]; duplicate {
				return nil, nil, invalid
			}
			repo, number, err := github.ParsePRRef(pr)
			if err != nil || github.FormatPRRef(repo, number) != pr {
				return nil, nil, invalid
			}
			if gap, retry, ok := DecodeTeamOutcome(entry, "pr"); ok {
				prRoutes[pr] = PRRoute{Gap: gap, Retry: retry}
				continue
			}
			if raw := fields["unroutable"]; raw != nil {
				var reason map[string]json.RawMessage
				if decodeTeamObject(raw, &reason) != nil || len(reason) != 1 {
					return nil, nil, invalid
				}
				value, ok := flow.DecodeTeamThread(reason["reason"])
				if !ok || !flow.ValidUnroutableReason(value) {
					return nil, nil, invalid
				}
				prRoutes[pr] = PRRoute{Unroutable: &flow.PRUnroutable{Reason: value}}
				continue
			}
			if json.Unmarshal(fields["teams"], &teams) != nil || len(teams) < 1 || len(teams) > 10 {
				return nil, nil, invalid
			}
			var route PRRoute
			seenTeams := map[string]bool{}
			for _, rawTeam := range teams {
				team, ok := parseRoutedTeam(rawTeam, false)
				if !ok || seenTeams[team.Team] {
					return nil, nil, invalid
				}
				seenTeams[team.Team] = true
				route.Teams = append(route.Teams, team)
			}
			prRoutes[pr] = route
		}
	}
	return routes, prRoutes, nil
}

// DecodeTeamOutcome accepts exactly an identity and one explicit team-report outcome.
// The identity itself is validated by the caller against its issued input.
func DecodeTeamOutcome(data []byte, identity string) (gap, retry string, ok bool) {
	var fields map[string]json.RawMessage
	if !utf8.Valid(data) || !json.Valid(data) || decodeTeamObject(data, &fields) != nil || len(fields) != 2 || fields[identity] == nil {
		return
	}
	var raw json.RawMessage
	isGap := fields["gap"] != nil
	if isGap {
		raw = fields["gap"]
	} else {
		raw = fields["retry"]
	}
	var reasonFields map[string]json.RawMessage
	if decodeTeamObject(raw, &reasonFields) != nil || len(reasonFields) != 1 || reasonFields["reason"] == nil {
		return
	}
	var reason string
	if json.Unmarshal(reasonFields["reason"], &reason) != nil || !validTeamDestination(reason) {
		return
	}
	// encoding/json replaces malformed surrogate escapes. Only explicitly supplied
	// replacement characters may survive decoding (as with flow.DecodeTeamThread).
	raw = reasonFields["reason"]
	if replacements := strings.Count(reason, "\uFFFD"); replacements > 0 {
		explicit := bytes.Count(raw, []byte("\uFFFD"))
		for offset := 0; offset < len(raw); offset++ {
			if raw[offset] == '\\' {
				offset++
				if offset+5 <= len(raw) && bytes.EqualFold(raw[offset:offset+5], []byte("ufffd")) {
					explicit++
				}
			}
		}
		if replacements != explicit {
			return
		}
	}
	if isGap {
		return reason, "", true
	}
	return "", reason, true
}

func parseRoutedTeam(data []byte, repoEntry bool) (RoutedTeam, bool) {
	var fields map[string]string
	if decodeTeamObject(data, &fields) != nil {
		return RoutedTeam{}, false
	}
	team := RoutedTeam{Team: fields["team"], Channel: fields["channel"], Mention: fields["mention"]}
	if repoEntry {
		if !github.ValidRepo(fields["repo"]) {
			return RoutedTeam{}, false
		}
		team.Repo = strings.ToLower(fields["repo"])
		delete(fields, "repo")
	}
	if since, ok := fields["since"]; ok {
		team.Since = parseTeamSince(since)
		if team.Since.IsZero() {
			return RoutedTeam{}, false
		}
		delete(fields, "since")
	}
	return team, len(fields) == 3 && flow.ValidWorkstreamName(team.Team) && validTeamDestination(team.Channel) && validTeamDestination(team.Mention)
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
	issues := &validation.Issues{}
	cfg.checkTeams(issues)
	return issues.First()
}

func (cfg Config) checkTeams(issues *validation.Issues) {
	notify := cfg.TeamNotify
	hasRoute := notify != nil && len(notify.RouteCommand) > 0
	if notify == nil {
		if len(cfg.Teams) > 0 && issues.Add("teams", fmt.Errorf("teams requires team_notify")) {
			return
		}
	} else {
		if notify.RoutePaths && !hasRoute {
			if issues.Add("team_notify.route_paths", fmt.Errorf("team_notify: route_paths requires route_command")) {
				return
			}
		}
		if hasRoute == notify.RouteSince.IsZero() {
			field := "team_notify.route_since"
			if !hasRoute {
				field = "team_notify.route_command"
			}
			if issues.Add(field, fmt.Errorf("team_notify: route_command and route_since must be configured together")) {
				return
			}
		}
		if !hasRoute && len(cfg.Teams) == 0 {
			if issues.Add("team_notify.route_command", fmt.Errorf("team_notify requires teams or route_command")) {
				return
			}
		}
		if notify.BatchSize() < 1 || notify.BatchSize() > 100 {
			if issues.Add("team_notify.batch", fmt.Errorf("team_notify: batch must be 1 to 100")) {
				return
			}
		}
		if notify.Actor != "" && !flow.ValidActor(notify.Actor) {
			if issues.Add("team_notify.actor", fmt.Errorf("team_notify: invalid actor")) {
				return
			}
		}
		(Command{Schedule: notify.Schedule, Command: notify.Command}).check(issues.Scope("team_notify", "team_notify"))
		if issues.Stopped() {
			return
		}
		if notify.Stages != nil && !flow.ValidTeamStages(notify.Stages) {
			if issues.Add("team_notify.stages", fmt.Errorf("team_notify: invalid stages")) {
				return
			}
		}
	}
	names, repos := map[string]bool{}, map[string]bool{}
	for index, team := range cfg.Teams {
		path := validation.Path("teams", index)
		if !flow.ValidWorkstreamName(team.Name) || names[team.Name] {
			if issues.Add(path+".name", fmt.Errorf("teams: invalid or duplicate team name")) {
				return
			}
		}
		names[team.Name] = true
		if team.Stages != nil && !flow.ValidTeamStages(team.Stages) {
			if issues.Add(path+".stages", fmt.Errorf("teams: invalid stages")) {
				return
			}
		}
		if !team.repoFields && team.Repos == nil && team.Channel == "" && team.Mention == "" && team.Since.IsZero() && len(team.Stages) > 0 {
			if notify != nil && !hasRoute {
				if issues.Add(path+".stages", fmt.Errorf("teams: a stage-only team requires team_notify.route_command")) {
					return
				}
			}
			continue
		}
		for _, field := range []struct{ name, value string }{{"channel", team.Channel}, {"mention", team.Mention}} {
			if !validTeamDestination(field.value) && issues.Add(validation.Path(path, field.name), fmt.Errorf("teams: invalid channel or mention")) {
				return
			}
		}
		if len(team.Repos) == 0 && issues.Add(path+".repos", fmt.Errorf("teams: each team requires repos and since")) {
			return
		}
		if team.Since.IsZero() && issues.Add(path+".since", fmt.Errorf("teams: each team requires repos and since")) {
			return
		}
		for index, repo := range team.Repos {
			if !github.ValidRepo(repo) || strings.ToLower(repo) != repo || repos[repo] {
				if issues.Add(validation.Path(path, "repos", index), fmt.Errorf("teams: invalid or duplicate repo")) {
					return
				}
			}
			repos[repo] = true
			if len(repos) > 1000 {
				if issues.Add(path+".repos", fmt.Errorf("teams: at most 1000 repos are allowed")) {
					return
				}
			}
		}
	}
}
