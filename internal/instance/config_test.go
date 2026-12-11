package instance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/notion"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/validation"
)

func TestNoticeStateReservedDBEnv(t *testing.T) {
	if ValidDBEnv("METRONOME_NOTICE_STATE") || ValidDBEnv("metronome_notice_state") {
		t.Fatal("notice state environment is not reserved")
	}
}

func TestDispatchTokenReservedDBEnv(t *testing.T) {
	for _, name := range []string{"METRONOME_GITHUB_TOKEN", "METRONOME_GITHUB_TOKEN_ERROR", "METRONOME_GITHUB_TOKEN_EXAMPLE"} {
		if ValidDBEnv(name) || ValidDBEnv(strings.ToLower(name)) {
			t.Fatalf("dispatch token environment is not reserved: %s", name)
		}
	}
}

func TestBoardSessionKeyReservedDBEnv(t *testing.T) {
	for _, name := range []string{"METRONOME_BOARD_SESSION_KEY", "METRONOME_BOARD_SESSION_KEY_FILE"} {
		if ValidDBEnv(name) || ValidDBEnv(strings.ToLower(name)) {
			t.Fatalf("board session key environment is not reserved: %s", name)
		}
	}
}

func TestForksConfig(t *testing.T) {
	for _, example := range []struct {
		body  string
		valid bool
	}{
		{`{}`, true},
		{`null`, true},
		{`{"Acme/App":"Example/APP"}`, true},
		{`{"acme/app":"acme/APP"}`, false},
		{`{"acme/app":"example/app","Acme/App":"example/other"}`, false},
		{`{"acme":"example/app"}`, false},
		{`{"acme/app":"invalid"}`, false},
		{`{"acme/app":null}`, false},
	} {
		cfg, err := ParseWith([]byte(`{"version":1,"actor":"example","forks":` + example.body + `}`))
		if (err == nil) != example.valid {
			t.Fatalf("%s: %v", example.body, err)
		}
		if example.valid && len(cfg.Forks) > 0 && cfg.Forks["acme/app"] != "example/app" {
			t.Fatal(cfg.Forks)
		}
	}
	for _, count := range []int{50, 51} {
		forks := map[string]string{}
		for index := range count {
			forks[fmt.Sprintf("acme/app%d", index)] = "example/app"
		}
		body, err := json.Marshal(Config{Version: 1, Actor: "example", Forks: forks})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ParseWith(body)
		if (err == nil) != (count == 50) {
			t.Fatalf("%d entries: %v", count, err)
		}
	}
}

func TestDecodeForksRejectsDuplicateKeys(t *testing.T) {
	for _, forks := range []string{
		`{"acme/app":"example/app","acme/app":"other/app"}`,
		`{"acme/app":"example/app","acme/app":"example/app"}`,
		`{"acme/app":"invalid","acme/app":"example/app"}`,
		`{"acme/app":"acme/app","acme/app":"example/app"}`,
		`{"acme/app":"example/app","Acme/App":"other/app"}`,
	} {
		t.Run(forks, func(t *testing.T) {
			_, err := Decode([]byte(`{"version":1,"actor":"example","forks":` + forks + `}`))
			if err == nil || !strings.Contains(err.Error(), "duplicate configuration field") {
				t.Fatalf("accepted duplicate fork mappings: %s: %v", forks, err)
			}
		})
	}
}

func TestReviewSemanticChecksFollowDecode(t *testing.T) {
	body := []byte(`{"version":1,"workstreams":[{"name":"example","review":{"quiet_period":"bad","trust":[],"fix_command":"bad"}}]}`)
	cfg, err := Decode(body)
	if err != nil {
		t.Fatal(err)
	}
	issues := &validation.Issues{All: true}
	cfg.Check(body, issues)
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !slices.Equal(paths, []string{"workstreams.0.review.quiet_period", "workstreams.0.review.trust", "workstreams.0.review.fix_command"}) {
		t.Fatalf("paths = %v", paths)
	}
	if _, err := ParseWith(body); err == nil || !strings.Contains(err.Error(), "invalid review quiet_period") {
		t.Fatalf("fail-fast parse: %v", err)
	}
}

func TestFoldedReviewFields(t *testing.T) {
	for _, test := range []struct{ fields, want string }{
		{`"workſtreams":[{"name":"example","review":{"quiet_period":"bad"}}]`, "invalid review quiet_period"},
		{`"workſtream_defaults":{"review":{"trust":[]}}`, "empty review trust list"},
		{`"worKstream_defaults":{"review":{"trust":[]}}`, "empty review trust list"},
		{`"workſtream_defaults":{"review":{"trust":[]}},"workstream_defaults":{"review":null}`, "empty review trust list"},
		{`"workſtreams":[{"name":"example","Review":{"quiet_period":"1s"}}],"workſtream_defaults":{"review":{"quiet_period":"2s"}}`, ""},
	} {
		cfg, err := ParseWith([]byte(`{"version":1,"actor":"example",` + test.fields + `}`))
		if test.want != "" {
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s: got %v, want %q", test.fields, err, test.want)
			}
		} else if err != nil || len(cfg.Workstreams) != 1 || cfg.Workstreams[0].Review == nil || cfg.WorkstreamDefaults.Review == nil {
			t.Fatalf("valid folded fields did not decode: %v", err)
		}
	}
}

func TestScopedLoopPolicyRefusesInvalidRegistry(t *testing.T) {
	issues := &validation.Issues{All: true}
	cfg := Config{Connectors: []Connector{{Name: "example", Kind: "invalid"}}}
	registry := cfg.CheckLoopPolicy(nil, AppInactive, issues.Scope("instance", ""))
	if registry != nil || issues.Count() != 1 || issues.List[0].Path != "instance.connectors.0.kind" {
		t.Fatalf("expected scoped connector issue and no registry, got %+v", issues.List)
	}
}

func TestWorkstreamMemberConfig(t *testing.T) {
	for _, test := range []struct {
		name    string
		members []string
		valid   bool
	}{
		{"omitted", nil, true},
		{"valid including service collision", []string{"pat@example.com", "metronome"}, true},
		{"empty", []string{""}, false},
		{"whitespace", []string{" example "}, false},
		{"too long", []string{strings.Repeat("é", 101)}, false},
		{"invalid UTF-8", []string{"\xff"}, false},
		{"control character", []string{"example\tactor"}, false},
		{"duplicates", []string{"example", "example"}, false},
		{"run credential", []string{"mrt_R1_" + strings.Repeat("x", 43)}, false},
		{"GitHub credential", []string{"ghp_" + strings.Repeat("x", 30)}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{Version: 1, Actor: "metronome", Workstreams: []Workstream{{Name: "default", Members: test.members}}}
			issues := &validation.Issues{}
			cfg.Check(nil, issues)
			err := issues.First()
			if test.valid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "workstream 1 members:") {
				t.Fatalf("expected member validation, got %v", err)
			}
			for _, actor := range test.members {
				if actor != "" && strings.Contains(err.Error(), actor) {
					t.Fatal("validation returned the rejected identity")
				}
			}
		})
	}
	if _, err := Parse(strings.NewReader("{\"workstreams\":[{\"members\":[\"\xff\"]}]}")); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid file encoding: %v", err)
	}
}

func TestBoardOriginConfig(t *testing.T) {
	for _, test := range []struct{ origin, client, invalid string }{
		{"https://board.example.com", "board", ""},
		{"https://board.example.com:8443", "board", ""},
		{"http://127.0.0.1:8080", "board", ""},
		{"http://[::1]", "board", ""},
		{"https://Board.example.com", "board", "lowercase host"},
		{"https://board.example.com:443", "board", "omit the scheme's default port"},
		{"https://board.example.com:0443", "board", "omit the scheme's default port"},
		{"http://127.0.0.1:80", "board", "omit the scheme's default port"},
		{"http://127.0.0.1:00080", "board", "omit the scheme's default port"},
		{"http://[::1]:80", "board", "omit the scheme's default port"},
		{"https://board.example.com:08443", "board", "without leading zeros"},
		{"https://board.example.com:70000", "board", "1–65535"},
		{"https://board.example.com:0", "board", "1–65535"},
		{"https://board.example.com:", "board", "remove the trailing colon"},
		{"https://board.example.com", "", "requires client_id"},
		{"http://board.example.com", "board", "must be an HTTPS origin"},
		{"ftp://board.example.com", "board", "must be an HTTPS origin"},
		{"https://board.example.com/", "board", "must be an HTTPS origin"},
		{"https://board.example.com/app", "board", "must be an HTTPS origin"},
		{"https://board.example.com?", "board", "must be an HTTPS origin"},
		{"https://board.example.com#fragment", "board", "must be an HTTPS origin"},
		{"https://person@board.example.com", "board", "must be an HTTPS origin"},
	} {
		t.Run(test.origin+"/"+test.client, func(t *testing.T) {
			config := fmt.Sprintf(`{"version":1,"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":%q,"board_origin":%q}}`, test.client, test.origin)
			cfg, err := Parse(strings.NewReader(config))
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), "board_origin") || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("got %v, want %q", err, test.invalid)
				}
			} else if err != nil || cfg.Auth == nil || cfg.Auth.BoardOrigin != test.origin {
				t.Fatalf("unexpected auth config: %+v, %v", cfg.Auth, err)
			}
		})
	}
}

func loadBoardAuth(t *testing.T, origin bool, fields string) (Config, error) {
	t.Helper()
	if origin {
		fields += `,"board_origin":"https://board.example.com"`
	}
	path := filepath.Join(t.TempDir(), "instance.json")
	config := `{"version":1,"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":"board"` + fields + `}}`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestBoardSignInTimeoutConfig(t *testing.T) {
	for _, test := range []struct {
		value string
		want  time.Duration
	}{
		{"", 15 * time.Minute}, {`"1m"`, time.Minute}, {`"15m"`, 15 * time.Minute}, {`"1h"`, time.Hour},
		{`"59s"`, 0}, {`"61m"`, 0}, {`"1m30.5s"`, 0}, {`"-1m"`, 0}, {`"invalid"`, 0}, {`""`, 0}, {`null`, 0}, {`60`, 0},
	} {
		t.Run(test.value, func(t *testing.T) {
			fields := ""
			if test.value != "" {
				fields = `,"board_sign_in_timeout":` + test.value
			}
			cfg, err := loadBoardAuth(t, true, fields)
			if test.want == 0 {
				if err == nil || !strings.Contains(err.Error(), "board_sign_in_timeout must be a whole-second duration from 1m to 1h") {
					t.Fatalf("expected timeout validation, got %v", err)
				}
			} else if err != nil || cfg.Auth.BoardSignInDuration() != test.want {
				t.Fatalf("expected %v, got %+v, %v", test.want, cfg.Auth, err)
			}
			if test.value != "" {
				if _, err := loadBoardAuth(t, false, fields); err == nil || !strings.Contains(err.Error(), "board_sign_in_timeout requires board_origin") {
					t.Fatalf("expected missing origin error, got %v", err)
				}
			}
		})
	}
}

func TestBoardDurableSessionsConfig(t *testing.T) {
	for _, test := range []struct {
		fields  string
		origin  bool
		durable bool
		want    time.Duration
		invalid string
	}{
		{"", true, false, 0, ""},
		{`,"board_durable_sessions":false`, true, false, 0, ""},
		{`,"board_durable_sessions":true`, true, true, 24 * time.Hour, ""},
		{`,"board_durable_sessions":true,"board_session_max_lifetime":"1m"`, true, true, time.Minute, ""},
		{`,"board_durable_sessions":true,"board_session_max_lifetime":"720h"`, true, true, 720 * time.Hour, ""},
		{`,"board_durable_sessions":true,"board_session_max_lifetime":"8h30m"`, true, true, 8*time.Hour + 30*time.Minute, ""},
		{`,"board_durable_sessions":true`, false, true, 0, "board_durable_sessions requires board_origin"},
		{`,"board_session_max_lifetime":"1h"`, true, false, 0, "board_session_max_lifetime requires board_durable_sessions: true"},
		{`,"board_durable_sessions":false,"board_session_max_lifetime":"1h"`, true, false, 0, "board_session_max_lifetime requires board_durable_sessions: true"},
	} {
		t.Run(test.fields, func(t *testing.T) {
			cfg, err := loadBoardAuth(t, test.origin, test.fields)
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("expected %q, got %v", test.invalid, err)
				}
				return
			}
			if err != nil || cfg.Auth.BoardDurableSessions != test.durable || cfg.Auth.BoardSessionLifetime() != test.want {
				t.Fatalf("expected durable=%t lifetime %v, got %+v, %v", test.durable, test.want, cfg.Auth, err)
			}
		})
	}
	for _, value := range []string{`"59s"`, `"721h"`, `"1h0.5s"`, `"-1h"`, `"invalid"`, `""`, `null`, `3600`} {
		t.Run(value, func(t *testing.T) {
			_, err := loadBoardAuth(t, true, `,"board_durable_sessions":true,"board_session_max_lifetime":`+value)
			if err == nil || !strings.Contains(err.Error(), "board_session_max_lifetime must be a whole-second duration from 1m to 720h") {
				t.Fatalf("expected lifetime validation, got %v", err)
			}
		})
	}
	if _, err := loadBoardAuth(t, true, `,"board_scopes":["openid"]`); err == nil {
		t.Fatal("accepted an auth.board_scopes field")
	}
}

func TestTrustedProxiesConfig(t *testing.T) {
	for _, test := range []struct {
		value   string
		origin  bool
		want    []netip.Prefix
		invalid string
	}{
		{`["127.0.0.1/32","::1/128","10.0.0.0/8"]`, true, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("10.0.0.0/8")}, ""},
		{`[]`, true, nil, ""}, {`[]`, false, nil, ""},
		{`["127.0.0.1"]`, true, nil, "CIDR network"}, {`["10.0.0.1/8"]`, true, nil, "CIDR network"},
		{`["::ffff:10.0.0.0/104"]`, true, nil, "CIDR network"}, {`[""]`, true, nil, "CIDR network"},
		{`["::1/128","0:0:0:0:0:0:0:1/128"]`, true, nil, "duplicate network"},
		{`["10.0.0.0/99"]`, true, nil, "CIDR network"}, {`["127.0.0.1/32"]`, false, nil, "requires board_origin"},
	} {
		t.Run(fmt.Sprintf("%t/%s", test.origin, test.value), func(t *testing.T) {
			cfg, err := loadBoardAuth(t, test.origin, `,"trusted_proxies":`+test.value)
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), "trusted_proxies") || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("expected trusted_proxies %q error, got %v", test.invalid, err)
				}
			} else if err != nil || !slices.Equal(cfg.Auth.TrustedProxyPrefixes(), test.want) {
				t.Fatalf("expected %v, got %+v, %v", test.want, cfg.Auth, err)
			}
		})
	}
}

func TestTeamNotifyConfig(t *testing.T) {
	const team = `{"name":"example","repos":["Acme/App"],"channel":"#example","mention":"@example","since":"2026-12-03T07:00:00Z"}`
	const schedule = `{"every":"1m","command":["./notify-team"]}`
	parseConfig := func(fields string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,` + fields + `}`))
	}
	both := func(teams, notify string) string { return `"teams":[` + teams + `],"team_notify":` + notify }
	for _, test := range []struct {
		fields string
		batch  int
		actor  string
	}{
		{schedule, 50, "instance"},
		{`{"every":"1m","command":["./notify-team"],"batch":1,"actor":"bot"}`, 1, "bot"},
		{`{"every":"1m","command":["./notify-team"],"batch":100}`, 100, "instance"},
	} {
		cfg, err := parseConfig(both(team, test.fields))
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ResolveActors("instance"); err != nil {
			t.Fatal(err)
		}
		if cfg.TeamNotify.BatchSize() != test.batch || cfg.TeamNotify.Actor != test.actor || cfg.GitHubPoll != nil ||
			!slices.Equal(cfg.Teams[0].Repos, []string{"acme/app"}) || cfg.Teams[0].Since.Format(time.RFC3339) != "2026-12-03T07:00:00Z" {
			t.Fatalf("unexpected config: %+v %+v", cfg.TeamNotify, cfg.Teams)
		}
	}
	var repos []string
	for idx := range 1001 {
		repos = append(repos, fmt.Sprintf("acme/repo%d", idx))
	}
	encoded, err := json.Marshal(repos)
	if err != nil {
		t.Fatal(err)
	}
	invalid := map[string]string{
		"teams only": `"teams":[` + team + `]`, "notify only": `"team_notify":` + schedule,
		"duplicate teams key": both(team, schedule) + `,"Teams":[]`, "duplicate notify key": both(team, schedule) + `,"Team_Notify":null`,
		"duplicate teams": both(team+`,`+strings.Replace(team, `Acme/App`, `acme/other`, 1), schedule),
		"shared repo":     both(team+`,`+strings.NewReplacer(`"example"`, `"team"`, `Acme/App`, `acme/app`).Replace(team), schedule),
	}
	for label, replacement := range map[string]string{
		"invalid name":          strings.Replace(team, `"name":"example"`, `"name":"Example"`, 1),
		"invalid repo":          strings.Replace(team, `Acme/App`, `acme/..`, 1),
		"duplicate repo":        strings.Replace(team, `["Acme/App"]`, `["Acme/App","acme/app"]`, 1),
		"too many repos":        strings.Replace(team, `["Acme/App"]`, string(encoded), 1),
		"missing since":         strings.Replace(team, `,"since":"2026-12-03T07:00:00Z"`, "", 1),
		"invalid since":         strings.Replace(team, `T07:00`, `T7:00`, 1),
		"empty since":           strings.Replace(team, `2026-12-03T07:00:00Z`, ``, 1),
		"missing mention":       strings.Replace(team, `,"mention":"@example"`, "", 1),
		"unknown team field":    strings.TrimSuffix(team, "}") + `,"unknown":true}`,
		"duplicate channel":     strings.TrimSuffix(team, "}") + `,"Channel":"#team"}`,
		"team is not an object": `[]`,
	} {
		invalid[label] = both(replacement, schedule)
	}
	for _, value := range []string{"", strings.Repeat("x", 257), "#team\n", "\u0085team", " team", "team "} {
		quoted, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, destination := range []string{`"#example"`, `"@example"`} {
			invalid[destination+string(quoted)] = both(strings.Replace(team, destination, string(quoted), 1), schedule)
		}
	}
	for label, replacement := range map[string]string{
		"batch zero": `,"batch":0`, "batch high": `,"batch":101`, "unknown notify field": `,"unknown":true`,
		"github owner": `,"github_owner":"acme"`, "duplicate every": `,"Every":"2m"`,
	} {
		invalid[label] = both(team, strings.TrimSuffix(schedule, "}")+replacement+`}`)
	}
	invalid["notify is not an object"] = both(team, `[]`)
	invalid["invalid duration"] = both(team, strings.Replace(schedule, "1m", "later", 1))
	invalid["empty command"] = both(team, strings.Replace(schedule, `["./notify-team"]`, `[]`, 1))
	for label, fields := range invalid {
		t.Run(label, func(t *testing.T) {
			if _, err := parseConfig(fields); err == nil {
				t.Fatal("accepted invalid team configuration")
			}
		})
	}
}

func TestTeamNotifyStageConfig(t *testing.T) {
	const repo = `{"name":"example","repos":["Acme/App"],"channel":"#example","mention":"@example","since":"2026-12-03T09:00:00Z","stages":["approved"]}`
	const override = `{"name":"routed","stages":["checks_green","closed","merged"]}`
	const route = `,"route_command":["./route-team"],"route_since":"2026-12-03T08:00:00Z"`
	parse := func(teams, fields string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,"teams":[` + teams + `],"team_notify":{"every":"1m","command":["./notify-team"]` + fields + `}}`))
	}
	for _, test := range []struct{ name, teams, fields, want string }{
		{"empty", repo, `,"stages":[]`, "team_notify: stages"},
		{"null", repo, `,"stages":null`, "team_notify: stages"},
		{"duplicate", repo, `,"stages":["ready","ready"]`, "team_notify: stages"},
		{"order", repo, `,"stages":["approved","checks_green"]`, "team_notify: stages"},
		{"after terminal", repo, `,"stages":["closed","ready"]`, "team_notify: stages"},
		{"unknown", repo, `,"stages":["example"]`, "team_notify: stages"},
		{"checks_failed", repo, `,"stages":["checks_failed"]`, "team_notify: stages"},
		{"review_ready order", strings.ReplaceAll(repo, `"approved"`, `"review_ready","checks_green"`), "", "teams: stages"},
		{"review_ready duplicate", repo, `,"stages":["review_ready","review_ready"]`, "team_notify: stages"},
		{"in_review before checks", repo, `,"stages":["in_review","checks_green"]`, "team_notify: stages"},
		{"in_review after review", repo, `,"stages":["review_ready","in_review"]`, "team_notify: stages"},
		{"team in_review duplicate", strings.ReplaceAll(repo, `"approved"`, `"in_review","in_review"`), "", "teams: stages"},
		{"team in_review before checks", strings.ReplaceAll(repo, `"approved"`, `"in_review","checks_green"`), "", "teams: stages"},
		{"in_review duplicate", repo, `,"stages":["in_review","in_review"]`, "team_notify: stages"},
		{"in_review order", strings.ReplaceAll(repo, `"approved"`, `"review_ready","in_review"`), "", "teams: stages"},
		{"not bool", repo, `,"per_head":"true"`, "per_head"},
		{"null bool", repo, `,"per_head":null`, "per_head"},
		{"zero cutoff", repo, `,"stages_since":"0001-01-01T00:00:00Z"`, "stages_since"},
		{"bad cutoff", repo, `,"stages_since":"2026-12-03"`, "stages_since"},
		{"repo missing since", strings.ReplaceAll(repo, `"since":"2026-12-03T09:00:00Z",`, ""), route, "requires repos and since"},
		{"override only", override, "", "requires team_notify.route_command"},
		{"override and repo without route", repo + "," + override, "", "requires team_notify.route_command"},
		{"duplicate name", repo + "," + strings.ReplaceAll(override, "routed", "example"), route, "duplicate team"},
		{"partial repo", strings.ReplaceAll(override, `"stages"`, `"repos":[],"stages"`), route, "invalid channel or mention"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parse(test.teams, test.fields); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
	if _, err := parse(strings.ReplaceAll(repo, `"approved"`, `"checks_green","in_review","review_ready"`), `,"stages":["checks_green","in_review","review_ready","approved"],"per_head":true`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ suffix, fallback string }{
		{``, "ready"},
		{`,"stages":["merge_ready"],"stages_since":"2026-12-03T09:00:00Z"`, "merge_ready"},
	} {
		cfg, err := parse(repo+","+override, route+` ,"per_head":true`+test.suffix)
		if err != nil || !cfg.TeamStaged() || !cfg.TeamNotify.PerHead || cfg.TeamRouteFloor().Format(time.RFC3339) != "2026-12-03T08:00:00Z" {
			t.Fatalf("invalid staged settings: %+v (%v)", cfg.TeamNotify, err)
		}
		for name, want := range map[string][]string{"example": {"approved"}, "routed": {"checks_green", "closed", "merged"}, "other": {test.fallback}} {
			if got := cfg.TeamStages(name); !slices.Equal(got, want) {
				t.Fatalf("%s stages = %v, want %v", name, got, want)
			}
		}
	}
	if cfg, err := parse(override, route); err != nil || !cfg.TeamStaged() {
		t.Fatalf("stage-only entry with routing failed: %v", err)
	}
	if cfg, err := parse("", route+`,"per_head":false`); err != nil || !cfg.TeamStaged() || cfg.TeamNotify.PerHead {
		t.Fatalf("explicit per_head:false did not opt in: %v", err)
	}
}

func TestTeamNotifyReportVersion(t *testing.T) {
	for _, version := range []string{"", "1", "2", "0", "3", "null", `"2"`, "2.0", "1.5"} {
		t.Run("version="+version, func(t *testing.T) {
			var field string
			if version != "" {
				field = `,"report_version":` + version
			}
			cfg, err := Parse(strings.NewReader(`{"version":1,"team_notify":{"every":"1m","command":["notice"],"route_command":["route"],"route_since":"2026-12-03T08:00:00Z"` + field + `}}`))
			switch version {
			case "", "1", "2":
				if err != nil || cfg.TeamStaged() != (version == "2") || cfg.TeamNotify.ThreadReports() != (version == "2") ||
					!slices.Equal(cfg.TeamStages("example"), []string{flow.TeamStageReady}) {
					t.Fatalf("bad report configuration: %+v (%v)", cfg.TeamNotify, err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "team_notify: report_version must be 1 or 2") {
					t.Fatalf("invalid version returned %v", err)
				}
			}
		})
	}
}

func TestTeamNotifyWorkstreamsConfig(t *testing.T) {
	for _, test := range []struct {
		value string
		want  []string
	}{
		{"", nil}, {`["default"]`, []string{"default"}}, {`["default","runtime-ws"]`, []string{"default", "runtime-ws"}},
		{`[]`, nil}, {`null`, nil}, {`["default","default"]`, nil}, {`["Bad Name"]`, nil}, {`[1]`, nil}, {`[null]`, nil}, {`"default"`, nil},
	} {
		t.Run(test.value, func(t *testing.T) {
			field := ""
			if test.value != "" {
				field = `,"workstreams":` + test.value
			}
			cfg, err := Parse(strings.NewReader(`{"version":1,"team_notify":{"every":"1m","command":["notice"],"route_command":["route"],"route_since":"2026-12-03T08:00:00Z"` + field + `}}`))
			if test.value != "" && test.want == nil {
				if err == nil || !strings.Contains(err.Error(), "workstreams must be a nonempty list of unique workstream names") {
					t.Fatalf("invalid workstreams: %v", err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(cfg.TeamNotify.Workstreams, test.want) {
				t.Fatalf("config: %+v (%v)", cfg.TeamNotify, err)
			}
			if cfg.TeamStaged() || !slices.Equal(cfg.TeamStages("example"), []string{flow.TeamStageReady}) {
				t.Fatal("workstream scope alone must keep legacy mode and default to ready")
			}
		})
	}
}

func TestTeamNotifyRouteConfig(t *testing.T) {
	const team = `{"name":"example","repos":["acme/app"],"channel":"#example","mention":"@example","since":"2026-12-03T07:00:00Z"}`
	const command = `,"route_command":["./route-team","lookup"]`
	const since = `,"route_since":"2026-12-03T08:00:00Z"`
	parse := func(teams, route string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,` + teams + `"team_notify":{"every":"1m","command":["./notify-team"]` + route + `}}`))
	}
	for _, test := range []struct{ teams, floor string }{
		{`"teams":[` + team + `],`, "2026-12-03T07:00:00Z"},
		{`"teams":[],`, "2026-12-03T08:00:00Z"},
		{"", "2026-12-03T08:00:00Z"},
	} {
		cfg, err := parse(test.teams, command+since)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cfg.TeamNotify.RouteCommand, []string{"./route-team", "lookup"}) ||
			cfg.TeamNotify.RouteSince.Format(time.RFC3339) != "2026-12-03T08:00:00Z" || cfg.TeamRouteFloor().Format(time.RFC3339) != test.floor {
			t.Fatalf("unexpected route config: %+v, floor %v", cfg.TeamNotify, cfg.TeamRouteFloor())
		}
	}
	for label, route := range map[string]string{
		"missing since": command, "missing command": since, "empty argv": `,"route_command":[]` + since,
		"empty executable": `,"route_command":[""]` + since, "null argv": `,"route_command":null` + since,
		"duplicate command": command + since + `,"Route_Command":["other"]`, "numeric since": command + `,"route_since":42`,
		"null since": command + `,"route_since":null`, "empty since": command + `,"route_since":""`,
		"zero since": command + `,"route_since":"0001-01-01T00:00:00Z"`, "malformed since": command + `,"route_since":"2026-12-03T8:00:00Z"`,
	} {
		t.Run(label, func(t *testing.T) {
			if _, err := parse(`"teams":[`+team+`],`, route); err == nil {
				t.Fatal("accepted invalid route config")
			}
		})
	}
}

func TestTeamNotifyRoutePaths(t *testing.T) {
	for _, test := range []struct {
		fields          string
		staged, invalid bool
	}{
		{}, {fields: `,"route_paths":false`}, {fields: `,"route_paths":true`, invalid: true},
		{fields: `,"route_paths":null`, invalid: true}, {fields: `,"route_paths":"true"`, invalid: true},
		{fields: `,"route_paths":true,"route_command":["route"],"route_since":"2026-12-03T00:00:00Z"`, staged: true},
		{fields: `,"route_paths":true,"route_command":["route"],"route_since":"2026-12-03T00:00:00Z","report_version":2`, staged: true},
		{fields: `,"route_paths":false,"report_version":2`, staged: true},
		{fields: `,"route_paths":true,"per_head":true,"route_command":["route"],"route_since":"2026-12-03T00:00:00Z"`, staged: true},
	} {
		var cfg Config
		body := `{"team_notify":{"every":"1m","command":["tell"]` + test.fields + `},"teams":[{"name":"example","repos":["acme/app"],"channel":"room","mention":"team","since":"2026-12-03T00:00:00Z"}]}`
		err := json.Unmarshal([]byte(body), &cfg)
		if err == nil {
			err = cfg.validateTeams()
		}
		if (err != nil) != test.invalid || err == nil && (cfg.TeamStaged() != test.staged || !slices.Equal(cfg.TeamStages("example"), []string{"ready"})) {
			t.Fatalf("%s: staged=%v err=%v", test.fields, cfg.TeamStaged(), err)
		}
		if err == nil && !slices.Equal(cfg.TeamStages("unconfigured"), []string{"ready"}) {
			t.Fatalf("%s: command-only team lost the ready default", test.fields)
		}
	}
}

func TestParsePathRouteReport(t *testing.T) {
	repos := map[string]bool{"acme/app": true}
	prs := map[string]bool{"acme/app#1": true, "acme/app#2": true}
	const team = `{"team":"example","channel":"room","mention":"team"}`
	const other = `{"team":"other","channel":"room","mention":"team","since":"2026-12-03T00:00:00Z"}`
	const route = `{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`
	entry := func(pr, teams string) string { return `{"pr":` + pr + `,"teams":` + teams + `}` }
	good := entry(`"acme/app#1"`, `[`+team+`,`+other+`]`)
	for _, suffix := range []string{"", `,"pr_routes":[]`, `,"pr_routes":[` + good + `]`} {
		routes, byPR, err := ParsePathRouteReport([]byte(`{"routes":[`+route+`]`+suffix+`}`), repos, prs)
		if err != nil || len(routes) != 1 || strings.Contains(suffix, good) && (len(byPR["acme/app#1"].Teams) != 2 || byPR["acme/app#1"].Teams[1].Since.IsZero()) {
			t.Fatalf("%s: %v %v %v", suffix, routes, byPR, err)
		}
	}
	second := func(value string) string { return good + "," + entry(`"acme/app#2"`, value) }
	var teams []string
	for index := range 11 {
		teams = append(teams, strings.Replace(team, `"example"`, fmt.Sprintf(`"team-%d"`, index), 1))
	}
	teamList := func(count int) string { return `[` + strings.Join(teams[:count], ",") + `]` }
	_, byPR, err := ParsePathRouteReport([]byte(`{"routes":[],"pr_routes":[`+second(teamList(10))+`]}`), repos, prs)
	if err != nil || len(byPR["acme/app#2"].Teams) != 10 {
		t.Fatalf("ten distinct teams: %v (%v)", byPR, err)
	}
	for _, list := range []string{
		`null`, `{}`, `[null]`, `[` + good + `,` + good + `]`,
		`[` + entry(`"Acme/app#1"`, `[`+team+`]`) + `]`, `[` + entry(`"acme/app#3"`, `[`+team+`]`) + `]`,
		`[` + strings.TrimSuffix(good, `}`) + `,"stages":["ready"]}]`,
		`[` + strings.TrimSuffix(good, `}`) + `,"workstreams":["default"]}]`,
		`[` + strings.TrimSuffix(good, `}`) + `,"pr":"acme/app#2"}]`,
		`[` + second(`[]`) + `]`, `[` + second(`null`) + `]`, `[` + second(`[`+team+`,`+team+`]`) + `]`,
		`[` + second(teamList(11)) + `]`,
		`[` + second(`[`+strings.TrimSuffix(team, `}`)+`,"repo":"acme/app"}]`) + `]`,
		`[` + second(`[`+strings.TrimSuffix(team, `}`)+`,"stages":["ready"]}]`) + `]`,
		`[` + second(`[`+strings.TrimSuffix(team, `}`)+`,"workstreams":["default"]}]`) + `]`,
		`[` + second(`[`+strings.TrimSuffix(team, `}`)+`,"team":"dup"}]`) + `]`,
		`[` + second(`[`+strings.TrimSuffix(team, `}`)+`,"since":"yesterday"}]`) + `]`,
		`[` + second(`[ {"team":"example","channel":null,"mention":"team"} ]`) + `]`,
	} {
		if routes, byPR, err := ParsePathRouteReport([]byte(`{"routes":[`+route+`],"pr_routes":`+list+`}`), repos, prs); err == nil || routes != nil || byPR != nil {
			t.Fatalf("accepted %s: %v %v %v", list, routes, byPR, err)
		}
	}
}

func TestParsePathRouteUnroutable(t *testing.T) {
	prs := map[string]bool{"acme/app#1": true, "acme/app#2": true}
	report := func(entry string) []byte {
		return []byte(`{"routes":[],"pr_routes":[{"pr":"acme/app#1",` + entry + `}]}`)
	}
	_, routes, err := ParsePathRouteReport(report(`"unroutable":{"reason":"No owner"}`), nil, prs)
	if err != nil || routes["acme/app#1"].Unroutable == nil || routes["acme/app#1"].Unroutable.Reason != "No owner" || len(routes) != 1 {
		t.Fatalf("explicit unroutable: %v (%v)", routes, err)
	}
	for _, entry := range []string{
		`"unroutable":{"reason":""}`, `"unroutable":{"reason":" padded"}`,
		`"unroutable":{"reason":"line\n break"}`, `"unroutable":{"reason":"line\u2028break"}`,
		`"unroutable":{"reason":"line\u2029break"}`, `"unroutable":{"reason":"one","reason":"two"}`,
		`"unroutable":{"reason":"No owner","extra":true}`, `"unroutable":null`,
		`"unroutable":{"reason":"No owner"},"teams":[]`,
		`"unroutable":{"reason":"\ud800"}`, `"unroutable":{"reason":"\udc00"}`,
		`"unroutable":{"reason":"trailing "}`, `"unroutable":{"reason":null}`, `"unroutable":{"reason":123}`,
		`"unroutable":{"reason":"` + "\xff" + `"}`,
		`"unroutable":{"reason":"mrt_example_` + strings.Repeat("a", 43) + `"}`,
		`"unroutable":{"reason":"No owner"},"teams":[{"team":"example","channel":"room","mention":"team"}]`,
		`"unknown":true`,
		`"unroutable":{"reason":"` + strings.Repeat("x", 257) + `"}`,
	} {
		if _, _, err := ParsePathRouteReport(report(entry), nil, prs); err == nil || err.Error() != "invalid team route report" {
			t.Fatalf("accepted invalid entry: %s", entry)
		}
	}
	for _, raw := range []string{
		`{"pr_routes":[{"pr":"acme/app#1","unroutable":{"reason":"No owner"}}]}`,
		`{"routes":[],"pr_routes":[{"pr":"acme/app#1"}]}`,
		`{"routes":[],"pr_routes":[{"pr":"acme/app#1","unroutable":{"reason":"No owner"}},{"pr":"acme/app#1","unroutable":{"reason":"No owner"}}]}`,
	} {
		if _, _, err := ParsePathRouteReport([]byte(raw), nil, prs); err == nil || err.Error() != "invalid team route report" {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, reason := range []string{strings.Repeat("x", 256), strings.Repeat("é", 128)} {
		if _, _, err := ParsePathRouteReport(report(`"unroutable":{"reason":"`+reason+`"}`), nil, prs); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParseRouteReport(t *testing.T) {
	const entry = `{"repo":"Acme/App","team":"example","channel":"#example","mention":"@example"}`
	report := func(entries string) string { return `{"routes":[` + entries + `]}` }
	asked := map[string]bool{"acme/app": true}
	if routes, err := ParseRouteReport([]byte(report("")), asked); err != nil || len(routes) != 0 {
		t.Fatalf("empty routes: %+v (%v)", routes, err)
	}
	for _, value := range []string{"", `,"since":"2026-12-03T08:00:00Z"`} {
		routes, err := ParseRouteReport([]byte(report(strings.TrimSuffix(entry, "}")+value+"}")), asked)
		if err != nil || len(routes) != 1 || routes[0].Repo != "acme/app" || routes[0].Team != "example" ||
			routes[0].Channel != "#example" || routes[0].Mention != "@example" || routes[0].Since.IsZero() != (value == "") {
			t.Fatalf("valid routes: %+v (%v)", routes, err)
		}
	}
	invalid := map[string]string{
		"UTF-8": report(strings.Replace(entry, "#example", "#\xff", 1)), "trailing": report(entry) + `{}`,
		"missing routes": `{}`, "null routes": `{"routes":null}`, "not an array": `{"routes":{}}`,
		"unknown report field": `{"routes":[],"other":0}`, "duplicate routes": `{"routes":[],"Routes":[]}`,
		"wrong case": `{"Routes":[]}`, "unasked": report(strings.Replace(entry, "Acme/App", "acme/other", 1)),
		"duplicate repo": report(entry + "," + strings.ToLower(entry)), "invalid team": report(strings.Replace(entry, `"example"`, `"Example"`, 1)),
	}
	for label, suffix := range map[string]string{
		"unknown entry field": `,"other":0`, "duplicate channel": `,"Channel":"#duplicate"`, "null since": `,"since":null`,
		"invalid since": `,"since":"2026-12-03T08:00:00,5Z"`,
	} {
		invalid[label] = report(strings.TrimSuffix(entry, "}") + suffix + "}")
	}
	for _, field := range []string{`"repo":"Acme/App",`, `"team":"example",`, `"channel":"#example",`, `,"mention":"@example"`} {
		invalid["missing "+field] = report(strings.Replace(entry, field, "", 1))
	}
	for _, channel := range []string{`#example\n`, " #example", strings.Repeat("x", 257)} {
		invalid["channel "+channel] = report(strings.Replace(entry, "#example", channel, 1))
	}
	for label, data := range invalid {
		t.Run(label, func(t *testing.T) {
			if routes, err := ParseRouteReport([]byte(data), asked); routes != nil || err == nil || err.Error() != "invalid team route report" {
				t.Fatalf("wanted fixed error, got %+v (%v)", routes, err)
			}
		})
	}
}

func TestParseWorkstreamDefaults(t *testing.T) {
	for _, trust := range []string{`["Team", "acme", "team"]`, `"Team,acme,team"`} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{
			"review":{"trusted_bots":[" Team-Bot[bot] ","acme-bot","team-bot"],"trust":` + trust + `,
				"quiet_period":"2m","reply_footer":"Example reply.","pr_footer":"Example PR."},
			"merge":{"on_conflict":"ignore","land_older_first":true,"hold_timeout":"240m"},"release":{"claim_tiers":"none"},
			"plan_gate":{"approval":"human_from_tier","human_from_tier":2},"limits":{"review":0}}}`))
		if err != nil {
			t.Fatal(err)
		}
		review := cfg.WorkstreamDefaults.Review
		if !slices.Equal(*review.TrustedBots, []string{"acme-bot", "team-bot"}) || *review.Trust != "logins" ||
			!slices.Equal(*review.Logins, []string{"acme", "team"}) || *review.QuietSeconds != 120 ||
			*review.ReplyFooter != "Example reply." || *review.PRFooter != "Example PR." {
			t.Fatalf("unexpected review defaults: %+v", review)
		}
		settings, err := cfg.WorkstreamDefaults.Flow()
		if err != nil {
			t.Fatal(err)
		}
		if *settings.Merge.OnConflict != "ignore" || !*settings.Merge.LandOlderFirst || *settings.Merge.HoldTimeout != "4h0m0s" || settings.Merge.OnBehind != nil || *settings.Release.ClaimTiers != "none" ||
			*settings.PlanGate != (flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}) || *settings.Limits.Review != 0 {
			t.Fatalf("unexpected defaults: %+v", settings)
		}
		engineConfig := flow.DefaultConfig()
		engineConfig.WorkstreamDefaults = settings
		if _, err := flow.NewEngine(t.Context(), engineConfig, store.NewMemory(), nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkstreamDefaultsUnknownFields(t *testing.T) {
	for _, test := range []struct{ field, block string }{
		{"run_as", `{"run_as":"team"}`},
		{"owners", `{"owners":[]}`},
		{"name", `{"name":"team"}`},
		{"adopt_label", `{"adopt_label":"team"}`},
		{"repos", `{"repos":[]}`},
		{"groups", `{"groups":[]}`},
		{"reveiw", `{"reveiw":{}}`},
		{"trusted_bot", `{"review":{"trusted_bot":[]}}`},
		{"on_conficts", `{"merge":{"on_conficts":"ignore"}}`},
	} {
		t.Run(test.field, func(t *testing.T) {
			_, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":` + test.block + `}`))
			if err == nil || !strings.Contains(err.Error(), "workstream_defaults:") || !strings.Contains(err.Error(), `unknown field "`+test.field+`"`) {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkstreamDefaultsInvalid(t *testing.T) {
	for _, test := range []struct{ name, fields string }{
		{"conflict", `"merge":{"on_conflict":"bad"}`},
		{"update behind", `"merge":{"update_behind":"bogus"}`},
		{"claim tiers", `"release":{"claim_tiers":"bad"}`},
		{"plan tier", `"plan_gate":{"approval":"human_from_tier","human_from_tier":4}`},
		{"missing tier", `"plan_gate":{"approval":"human_from_tier"}`},
		{"unexpected tier", `"plan_gate":{"approval":"always","human_from_tier":2}`},
		{"limit", `"limits":{"review":-1}`},
		{"bot", `"review":{"trusted_bots":["example_bot"]}`},
		{"trust", `"review":{"trust":[]}`},
		{"footer comment", `"review":{"reply_footer":"<!--"}`},
		{"footer whitespace", `"review":{"pr_footer":" trailing space "}`},
		{"footer UTF-8", "\"review\":{\"reply_footer\":\"\xff\"}"},
		{"quiet period", `"review":{"quiet_period":"bad"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(`{"version":1,"workstream_defaults":{`+test.fields+`}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "workstream_defaults:") {
				t.Fatal(err)
			}
		})
	}
}

func TestParseEmptyWorkstreamDefaults(t *testing.T) {
	for _, block := range []string{"", `,"workstream_defaults":null`, `,"workstream_defaults":{}`} {
		cfg, err := Parse(strings.NewReader(`{"version":1` + block + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := cfg.WorkstreamDefaults.Flow(); err != nil || !reflect.DeepEqual(got, flow.WorkstreamDefaults{}) {
			t.Fatal(got, err)
		}
	}
}

func TestParseOwnerOnClaim(t *testing.T) {
	for _, value := range []string{"keep", "driver", "", "other"} {
		cfg, err := Parse(strings.NewReader(fmt.Sprintf(`{"version":1,"workstreams":[{"name":"team","owner_on_claim":%q}]}`, value)))
		if value == "keep" || value == "driver" {
			if err != nil || cfg.Workstreams[0].OwnerOnClaim == nil || *cfg.Workstreams[0].OwnerOnClaim != value {
				t.Fatal(cfg, err)
			}
		} else if flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatal(value, err)
		}
	}
	if _, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"owner_on_claim":"driver"}}`)); err == nil {
		t.Fatal("owner_on_claim accepted in defaults")
	}
}

func TestParseWorkstreamPlanGate(t *testing.T) {
	for _, test := range []struct {
		gate string
		ok   bool
	}{
		{`{"approval":"human_from_tier","human_from_tier":2}`, true},
		{`{"approval":"human_from_tier","human_from_tier":4}`, false},
		{`{"approval":"bad"}`, false},
		{`{"approval":"never","extra":true}`, false},
	} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"plan_gate":` + test.gate + `,"name":"team"}]}`))
		if !test.ok {
			if err == nil || !strings.Contains(err.Error(), "workstream team") {
				t.Fatal(test.gate, err)
			}
			continue
		}
		if err != nil || *cfg.Workstreams[0].PlanGate != (flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}) {
			t.Fatal(cfg, err)
		}
	}
}

func TestNotifyConfig(t *testing.T) {
	for _, test := range []struct {
		name, fields string
		batch        int
		actor        string
	}{
		{"default", `"notify":{"every":"1m","command":["example"]}`, 100, "pat"},
		{"min", `"notify":{"every":"1m","command":["example"],"batch":1,"actor":"sam"}`, 1, "sam"},
		{"max", `"notify":{"every":"1m","command":["example"],"batch":1000}`, 1000, "pat"},
		{"zero", `"notify":{"every":"1m","command":["example"],"batch":0}`, 0, ""},
		{"too large", `"notify":{"every":"1m","command":["example"],"batch":1001}`, 0, ""},
		{"github owner", `"notify":{"every":"1m","command":["example"],"github_owner":"acme"}`, 0, ""},
		{"unknown field", `"notify":{"every":"1m","command":["example"],"extra":true}`, 0, ""},
		{"array", `"notify":[{"every":"1m","command":["example"]}]`, 0, ""},
		{"duplicate", `"notify":null,"Notify":{"every":"1m","command":["example"]}`, 0, ""},
		{"no executable", `"notify":{"every":"1m","command":[]}`, 0, ""},
		{"bad duration", `"notify":{"every":"0s","command":["example"]}`, 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse(strings.NewReader(`{"version":1,"actor":"pat","workstreams":[{"name":"default",` + test.fields + `}]} `))
			if test.batch == 0 {
				if err == nil {
					t.Fatal("invalid config accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.ResolveActors("other"); err != nil {
				t.Fatal(err)
			}
			if got := cfg.Workstreams[0].Notify; got.Actor != test.actor || got.BatchSize() != test.batch || got.Interval() != time.Minute {
				t.Fatal(got)
			}
		})
	}
}

func TestNotifyRulesConfig(t *testing.T) {
	for _, every := range []string{"1s", "9s"} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"default","notify":{"every":"` + every + `","command":["example"],"rules":true}}]}`))
		if err != nil || !cfg.Workstreams[0].Notify.Rules || cfg.Workstreams[0].Notify.Interval().String() != every {
			t.Fatal(cfg, err)
		}
	}
}

func TestNotifyRulesDecisionRecord(t *testing.T) {
	data, err := os.ReadFile("../../SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(data), "- Personal notify rules (2026-12-03):")
	if !found {
		t.Fatal("SPEC.md is missing the dated personal notify rules decision")
	}
	decision, _, _ := strings.Cut(rest, "\n\n")
	for _, required := range []string{"F159(7)", "Moderation remains Open", "proposed tier is 3"} {
		if !strings.Contains(decision, required) {
			t.Errorf("personal notify rules decision is missing %q", required)
		}
	}
}

func TestADOConnectorTakeAssigned(t *testing.T) {
	cfg := Config{Connectors: []Connector{{Name: "boards", Kind: "ado", Instance: "hosted", Org: "https://dev.azure.com/example", Projects: []string{"acme"}, Assignee: "team@example.com"}}}
	policy, err := cfg.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"project": "acme", "query": "12345678-1234-1234-1234-123456789abc"}
	legacy, err := policy.ResolveSource("example", "alpha", "boards", params)
	if err != nil {
		t.Fatal(err)
	}
	params["take_assigned"] = "pat@example.com,lee@example.com"
	resolved, err := policy.ResolveSource("example", "alpha", "boards", params)
	flag := "--take-assigned=" + params["take_assigned"]
	if err != nil || resolved.Target != legacy.Target || resolved.PublishTarget != legacy.PublishTarget || !slices.Equal(resolved.Intake.Command, append(slices.Clone(legacy.Intake.Command), flag)) || !slices.Equal(resolved.Publish, append(slices.Clone(legacy.Publish), flag)) {
		t.Fatal(resolved, legacy, err)
	}
	for _, invalid := range []string{"a,,b", " ", "a,\tb"} {
		params["take_assigned"] = invalid
		if _, err := policy.ResolveSource("example", "alpha", "boards", params); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestConnectorProfiles(t *testing.T) {
	const notionProfile = `"name":"notion-profile","kind":"notion"`
	const databases = `,"databases":["ABCDEF00000000000000000000000001"]`
	const token = `,"token_env":"ACME_NOTION_BEARER"`
	for _, tc := range []struct{ name, fields string }{
		{"instance", databases + token + `,"instance":"hosted"`},
		{"repos", databases + token + `,"repos":[]`},
		{"org", databases + token + `,"org":"https://example.com"`},
		{"http policy", databases + token + `,"token_envs":[]`},
		{"missing databases", token},
		{"empty databases", token + `,"databases":[]`},
		{"invalid database", token + `,"databases":["not-an-id"]`},
		{"missing token", databases},
		{"map without publish", databases + token + `,"status_map":{}`},
		{"null map", databases + token + `,"publish":true,"status_map":null`},
		{"list map", databases + token + `,"publish":true,"status_map":[]`},
		{"unknown transition", databases + token + `,"publish":true,"status_map":{"unknown":"Done"}`},
		{"empty status", databases + token + `,"publish":true,"status_map":{"done":""}`},
		{"leading space", databases + token + `,"publish":true,"status_map":{"done":" Done"}`},
		{"control character", databases + token + `,"publish":true,"status_map":{"done":"D\none"}`},
		{"planning without ready", databases + token + `,"publish":true,"status_map":{"planning":"Doing"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(`{"version":1,"connectors":[{` + notionProfile + tc.fields + `}]}`)); err == nil {
				t.Fatal("invalid Notion profile accepted")
			}
		})
	}
	for _, name := range []string{"lower_case", "METRONOME_TOKEN", "PATH", "HOME", "HTTPS_PROXY", "SSL_CERT_FILE", "LC_ALL",
		"XDG_CONFIG_HOME", "GIT_DIR", "GH_HOST", "GITHUB_TOKEN", "GODEBUG", "LD_PRELOAD", "DYLD_LIBRARY_PATH", "SSH_AUTH_SOCK", "BASH_ENV"} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(`{"version":1,"connectors":[{` + notionProfile + databases + fmt.Sprintf(`,"token_env":%q}]}`, name))); err == nil {
				t.Fatal("invalid Notion token name accepted")
			}
		})
	}
	if _, err := Parse(strings.NewReader(`{"version":1,"connectors":[{` + notionProfile + databases + token + `},{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api/"],"token_envs":["ACME_NOTION_BEARER"]}]}`)); err == nil {
		t.Fatal("shared HTTP and Notion token name accepted")
	}
	if cfg, err := Parse(strings.NewReader(`{"version":1,"connectors":[{` + notionProfile + databases + token + `,"publish":true,"status_map":{}}]}`)); err != nil || cfg.Connectors[0].StatusMap == nil {
		t.Fatalf("empty status_map did not survive parsing: %+v, %v", cfg.Connectors, err)
	}
	wiql := filepath.Join(t.TempDir(), "ready.wiql")
	if err := os.WriteFile(wiql, []byte("SELECT [System.Id] FROM WorkItems"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Connectors: []Connector{
		{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}},
		{Name: "boards", Kind: "ado", Instance: "hosted", Org: "https://dev.azure.com/example/", Projects: []string{"Team Project"}, Assignee: "team@example.com", WIQL: map[string]string{"ready": wiql}},
		{Name: "feed", Kind: "http", AllowedPrefixes: []string{"https://example.com/api/"}, TokenEnvs: []string{"EXAMPLE_BEARER"}},
	}}
	policy, err := cfg.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.LoopPolicy(nil, true); err == nil {
		t.Fatal("GitHub App publisher without assignee accepted")
	}
	githubPair := map[string]string{"repo": "acme/app", "project": "acme/3"}
	checkAssignee := func(policy *LoopRegistry, command string, params map[string]string, want string) {
		t.Helper()
		resolved, err := policy.ResolveSource("example", "alpha", command, params)
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{resolved.Intake.Command, resolved.Publish} {
			if len(args) == 0 {
				continue
			}
			index := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--assignee=") })
			if (want == "" && index >= 0) || (want != "" && (index < 0 || args[index] != "--assignee="+want)) {
				t.Errorf("%s: assignee in %v, want %q", command, args, want)
			}
		}
	}
	checkAssignee(policy, "issues", githubPair, "")
	checkAssignee(policy, "issues", map[string]string{"repo": "acme/app"}, "")
	cfg.Connectors[0].Assignee = "team"
	policy, err = cfg.LoopPolicy(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	checkAssignee(policy, "issues", githubPair, "team")
	checkAssignee(policy, "issues", map[string]string{"repo": "acme/app"}, "team")
	checkAssignee(policy, "boards", map[string]string{"project": "Team Project", "wiql": "ready"}, "team@example.com")
	for _, tt := range []struct {
		command       string
		params        map[string]string
		target        string
		publishTarget string
	}{
		{"issues", map[string]string{"repo": "acme/app", "project": "acme/3"}, "github acme/app instance=hosted", "github acme/app instance=hosted project=acme/3"},
		{"issues", map[string]string{"repo": "acme/app", "project": "acme/3", "label": "another", "rank_field": "Priority", "status_field": "State"}, "github acme/app instance=hosted", "github acme/app instance=hosted project=acme/3"},
		{"issues", map[string]string{"repo": "acme/app"}, "github acme/app instance=hosted", ""},
		{"boards", map[string]string{"project": "Team Project", "wiql": "ready"}, "ado https://dev.azure.com/example Team Project instance=hosted", "ado https://dev.azure.com/example Team Project instance=hosted"},
		{"feed", map[string]string{"url": "https://EXAMPLE.com/api/items?limit=50", "token_env": "EXAMPLE_BEARER"}, "", ""},
	} {
		target, publishTarget, err := policy.SourceTarget("example", "alpha", tt.command, tt.params)
		if err != nil || target != tt.target || publishTarget != tt.publishTarget {
			t.Errorf("%s: target %q, publish target %q, error %v", tt.command, target, publishTarget, err)
		}
		if err := policy.ValidateLoop("example", "alpha", "dispatch", tt.command, tt.params); err == nil {
			t.Errorf("%s allowed as a dispatcher", tt.command)
		}
	}
	for _, tt := range []struct {
		command, parameter, value string
	}{
		{"issues", "repo", "acme/lib"}, {"issues", "project", "acme/4"}, {"issues", "instance", "example"},
		{"issues", "label", "one,two"}, {"issues", "label", "-arg"}, {"issues", "label", "invalid\n"},
		{"issues", "label", strings.Repeat("x", 257)}, {"issues", "label", "\xff"},
		{"issues", "label", "ghs_" + strings.Repeat("x", 30)}, {"issues", "label", "mrt_R1_" + strings.Repeat("x", 43)},
		{"issues", "rank_field", "Priority"}, {"issues", "github_owner", "example"},
		{"boards", "org", "https://example.com"}, {"boards", "assignee", "team@example.com"}, {"boards", "process", "scrum"},
		{"issues", "ready_statuses", "Ready"},
		{"boards", "wiql", "/operator/query.wiql"}, {"boards", "query", "not-a-guid"}, {"boards", "ready_states", "Ready,,New"},
		{"feed", "token_env", "OTHER_BEARER"}, {"feed", "publish", "anything"},
		{"feed", "url", "https://example.com/api-x"}, {"feed", "url", "https://example.com.evil.example/api/items"},
		{"feed", "url", "https://example.com/api/../items"}, {"feed", "url", "https://example.com/api/%2E%2E/items"},
		{"feed", "url", "https://example.com/api/a%2Fb"}, {"feed", "url", "https://example.com/api/a%5cb"},
		{"feed", "url", "https://user@example.com/api/items"}, {"feed", "url", "http://example.com/api/items"},
	} {
		t.Run(tt.command+"/"+tt.parameter+"/"+tt.value, func(t *testing.T) {
			params := map[string]string{}
			switch tt.command {
			case "issues":
				params["repo"] = "acme/app"
			case "boards":
				params["project"], params["wiql"] = "Team Project", "ready"
				if tt.parameter == "query" {
					delete(params, "wiql")
				}
			case "feed":
				params["url"] = "https://example.com/api/items"
			}
			params[tt.parameter] = tt.value
			if err := policy.ValidateLoop("example", "alpha", "intake", tt.command, params); err == nil {
				t.Fatal("invalid parameter accepted")
			}
		})
	}
	for _, spec := range []string{
		`{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api"]}`,
		`{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api/"],"token_envs":["GH_TOKEN"]}`,
		`{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api/"],"instance":"hosted"}`,
		`{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api/"],"extra":true}`,
		`{"name":"feed","kind":"ado","org":"https://dev.azure.com/example","instance":"hosted","projects":["team"]}`,
		`{"name":"feed","kind":"github","instance":"hosted","repos":["invalid"]}`,
	} {
		if _, err := Parse(strings.NewReader(`{"version":1,"connectors":[` + spec + `]}`)); err == nil {
			t.Errorf("invalid profile accepted: %s", spec)
		}
	}
	cfg.Commands = []RegisteredCommand{{Name: "feed", Kind: "intake", Command: []string{"example"}}}
	if _, err := cfg.LoopPolicy(nil); err == nil {
		t.Fatal("connector and command share a registry name")
	}
}

func TestNotionConnectorSource(t *testing.T) {
	const database = "abcdef00-0000-0000-0000-000000000001"
	profile := Connector{Name: "notion-profile", Kind: "notion", Actor: "connector-bot", Databases: []string{"ABCDEF00000000000000000000000001"}, TokenEnv: "ACME_NOTION_BEARER"}
	params := func() map[string]string {
		return map[string]string{"database": "ABCDEF00000000000000000000000001", "ready_statuses": "Ready,New", "owner": "owner"}
	}
	for _, tc := range []struct{ key, value string }{
		{"token_env", "OTHER"}, {"publish", "true"}, {"status_map", "{}"}, {"foo", "bar"}, {"links_property", "Links"},
		{"database", ""}, {"database", "00000000000000000000000000000002"}, {"ready_statuses", ""},
		{"ready_statuses", "Ready,,New"}, {"done_statuses", "Done, "}, {"owner", ""}, {"context_properties", "Spec,,Docs"},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			policy, err := (Config{Connectors: []Connector{profile}}).LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			values := params()
			if tc.value == "" {
				delete(values, tc.key)
			} else {
				values[tc.key] = tc.value
			}
			if _, err := policy.ResolveSource("example", "alpha", profile.Name, values); err == nil {
				t.Fatal("invalid parameter accepted")
			}
		})
	}
	for _, tc := range []struct {
		name    string
		publish bool
		mapping map[string]string
		flags   []string
	}{
		{"intake only", false, nil, nil},
		{"defaults", true, nil, nil},
		{"empty replacement", true, map[string]string{}, []string{"--no-default-map"}},
		{"sorted replacement", true, map[string]string{"done": "Done", "claimed": "Doing"}, []string{"--no-default-map", "--map=claimed=Doing", "--map=done=Done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile.Publish, profile.StatusMap = tc.publish, tc.mapping
			policy, err := (Config{Connectors: []Connector{profile}}).LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			values := params()
			for key, value := range map[string]string{"done_statuses": "Done", "status_property": "State", "title_property": "Title", "intent_property": "Intent",
				"criteria_property": "Criteria", "owner_property": "People", "rank_property": "Rank", "labels_property": "Labels", "after_property": "After", "context_properties": "Spec,Docs"} {
				values[key] = value
			}
			var publish []string
			target, publishTarget := "notion "+database, ""
			if tc.publish {
				values["links_property"] = "Links"
				publishTarget = target
				publish = append([]string{"notion", "publish", "--database=" + database, "--token-env=ACME_NOTION_BEARER", "--status-property=State", "--links-property=Links"}, tc.flags...)
			}
			want := ResolvedSource{Provider: "notion", TokenEnv: profile.TokenEnv, Target: target, PublishTarget: publishTarget, Publish: publish,
				Intake: RegisteredCommand{Name: profile.Name, Kind: "intake", Actor: profile.Actor, Command: []string{
					"notion", "items", "--database=" + database, "--token-env=ACME_NOTION_BEARER", "--ready-statuses=Ready,New", "--done-statuses=Done",
					"--status-property=State", "--title-property=Title", "--intent-property=Intent", "--criteria-property=Criteria", "--owner-property=People",
					"--rank-property=Rank", "--labels-property=Labels", "--after-property=After", "--context-properties=Spec,Docs", "--owner=owner",
				}}}
			if tc.publish {
				want.StateMap = tc.mapping
				if tc.mapping == nil {
					want.StateMap = notion.DefaultMapping()
				}
			}
			actual, err := policy.ResolveSource("example", "alpha", profile.Name, values)
			if err != nil || !reflect.DeepEqual(actual, want) {
				t.Fatalf("resolved = %+v, %v; want %+v", actual, err, want)
			}
			delete(values, "owner")
			if _, err := policy.ResolveSource("example", "alpha", profile.Name, values); err != nil {
				t.Fatalf("owner_property without owner: %v", err)
			}
		})
	}
}

func TestADOConnectorStateMaps(t *testing.T) {
	const profile = `{"name":"boards","kind":"ado","org":"https://dev.azure.com/example","instance":"team","assignee":"team@example.com","projects":["Team"]`
	params := map[string]string{"project": "Team", "query": "00000000-0000-0000-0000-000000000001"}
	legacy := []string{"ado", "publish", "--org=https://dev.azure.com/example", "--project=Team", "--instance=team", "--assignee=team@example.com", "--process=scrum"}
	for _, tc := range []struct {
		name, config, fallback string
		flags                  []string
	}{
		{"omitted", "", "Committed", nil},
		{"empty", `,"state_map":{}`, "", []string{"--no-default-map"}},
		{"flat", `,"state_map":{"done":"Done","claimed":"In Progress","adopted":"In Progress"}`, "In Progress", []string{"--no-default-map", "--map=adopted=In Progress", "--map=claimed=In Progress", "--map=done=Done"}},
		{"type only", `,"state_map":{"Task":{},"Feature":{"done":"Done","claimed":"In Progress"}}`, "Committed", []string{"--map=Feature:claimed=In Progress", "--map=Feature:done=Done", "--map=Task:="}},
		{"combined", `,"state_map":{"Feature":{"done":"Done"},"claimed":"Active"}`, "Active", []string{"--no-default-map", "--map=claimed=Active", "--map=Feature:done=Done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connector, restored Connector
			if err := json.Unmarshal([]byte(profile+tc.config+"}"), &connector); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(connector)
			if err != nil || json.Unmarshal(encoded, &restored) != nil || !reflect.DeepEqual(connector.StateMap, restored.StateMap) {
				t.Fatal(string(encoded), restored.StateMap, err)
			}
			policy, err := (Config{Connectors: []Connector{restored}}).LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := policy.ResolveSource("example", "board", connector.Name, params)
			if err != nil || !slices.Equal(resolved.Publish, append(slices.Clone(legacy), tc.flags...)) || resolved.StateMap == nil ||
				resolved.StateMap["claimed"] != tc.fallback || !reflect.DeepEqual(resolved.TypeStateMaps, restored.StateMap.ByType) {
				t.Fatal(resolved, err)
			}
			for _, pair := range []struct {
				paired                bool
				target, publishTarget string
				valid                 bool
			}{
				{true, resolved.Target, resolved.PublishTarget, true},
				{false, resolved.Target, resolved.PublishTarget, false},
				{true, "previous intake", resolved.PublishTarget, false},
				{true, resolved.Target, "previous publish", false},
			} {
				src := flow.StoredSource{SourceSpec: flow.SourceSpec{Name: "board", Command: connector.Name, Params: params},
					Paired: pair.paired, Target: pair.target, PublishTarget: pair.publishTarget}
				mapping := policy.SourceStateMap("example", src)
				if pair.valid && (!reflect.DeepEqual(mapping.Fallback, resolved.StateMap) || !reflect.DeepEqual(mapping.ByType, resolved.TypeStateMaps)) ||
					!pair.valid && (mapping.Fallback != nil || mapping.ByType != nil) {
					t.Fatal(pair, mapping)
				}
			}
		})
	}
	for _, value := range []string{
		`null`, `[]`, `"Done"`, `42`, `{"claimed":null}`, `{"Feature":null}`, `{"Feature":{"done":[]}}`,
		`{"claimed":"Done","claimed":"Ready"}`, `{"Feature":{},"Feature":{}}`, `{"Feature":{"done":"Done","done":"Ready"}}`,
		`{},"STATE_MAP":{}`, `{"Feature":{},"feature":{}}`, `{"Taſk":{},"Task":{}}`, `{"Claimed":{}}`, `{"aſked":{}}`,
		`{"unknown":"Done"}`, `{"Feature":{"unknown":"Done"}}`, `{"claimed":""}`, `{"claimed":" Done"}`,
		`{"Feature":{"claimed":"Done\u0000"}}`, `{"claimed":"example-secret"}`, `{"example-secret":{}}`,
		`{"":{}}`, `{" ":{}}`, `{"Feature ":{}}`, `{"Fea\nture":{}}`, `{"Feature:Task":{}}`, `{"Feature=Task":{}}`,
	} {
		var connector Connector
		err := json.Unmarshal([]byte(profile+`,"state_map":`+value+"}"), &connector)
		if err == nil {
			_, err = (Config{Connectors: []Connector{connector}}).LoopPolicy(func(text string) string {
				return strings.ReplaceAll(text, "example-secret", "[redacted]")
			})
		}
		if err == nil || strings.Contains(err.Error(), "example-secret") {
			t.Errorf("state map %s: %v", value, err)
		}
	}
	for _, kind := range []string{"github", "http", "notion"} {
		var connector Connector
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"kind":%q,"state_map":{}}`, kind)), &connector); err == nil {
			t.Errorf("state_map accepted on %s", kind)
		}
	}
}

func TestPairedConnectorConfiguredLoopCollision(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{
		"version":1,"actor":"owner",
		"workstreams":[
			{"name":"acme","dispatch":[{"name":"pair","runner":"example","command":["example"]}]},
			{"name":"team","publish":[{"name":"pair","every":"1m","command":["example"]}]},
			{"name":"example"}
		],
		"connectors":[{"name":"issues","kind":"github","instance":"hosted","repos":["acme/app"],"projects":["acme/3"]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := cfg.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"repo": "acme/app", "project": "acme/3"}
	for _, tc := range []struct{ kind, workstream string }{{"dispatch", "acme"}, {"publish", "team"}} {
		t.Run(tc.kind, func(t *testing.T) {
			want := "configured loop named pair runs in workstream " + tc.workstream
			resolved, err := policy.ResolveSource(tc.workstream, "pair", "issues", params)
			if err == nil || !strings.Contains(err.Error(), want) || len(resolved.Intake.Command) != 0 || len(resolved.Publish) != 0 {
				t.Errorf("ResolveSource: got %+v, %v; want no commands and %q", resolved, err, want)
			}
			target, publishTarget, err := policy.SourceTarget(tc.workstream, "pair", "issues", params)
			if err == nil || !strings.Contains(err.Error(), want) || target != "" || publishTarget != "" {
				t.Errorf("SourceTarget: got %q, publish target %q, %v; want no targets and %q", target, publishTarget, err, want)
			}
		})
	}
	target, publishTarget, err := policy.SourceTarget("example", "pair", "issues", params)
	if err != nil || target != "github acme/app instance=hosted" || publishTarget != "github acme/app instance=hosted project=acme/3" {
		t.Fatalf("pair should resolve in another workstream: target %q, publish target %q, %v", target, publishTarget, err)
	}
}

func TestIntakeActors(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{
		"version":1,
		"workstreams":[
			{"name":"default","intake":{"actor":"file-bot","every":"1m","command":["example"]}},
			{"name":"team","intake":{"every":"1m","command":["example"]}},
			{"name":"example"}
		],
		"commands":[
			{"name":"backlog","kind":"intake","actor":"source-bot","command":["example"]},
			{"name":"other-backlog","kind":"intake","command":["example"]},
			{"name":"worker","kind":"dispatch","actor":"dispatch-bot","command":["example"]}
		],
		"connectors":[
			{"name":"issues","kind":"github","actor":"connector-bot","instance":"hosted","repos":["acme/app"]},
			{"name":"feed","kind":"http","allowed_prefixes":["https://example.com/api/"]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveActors("instance-bot"); err != nil {
		t.Fatal(err)
	}
	want := []string{"file-bot", "instance-bot", "source-bot", "instance-bot", "connector-bot", "instance-bot"}
	if got := cfg.IntakeActors(); !reflect.DeepEqual(got, want) {
		t.Fatalf("intake actors = %v, want %v", got, want)
	}
}

func TestRegisteredLoopValidation(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{
		"version":1,"actor":"owner","operators":["operator"],
		"workstreams":[
			{"name":"default","owners":["owner"],"publish":[{"name":"reserved","every":"1m","command":["false"]}],
			 "dispatch":[{"name":"worker-loop","runner":"example","command":["example"]}]},
			{"name":"example"}
		],
		"commands":[
			{"name":"backlog","kind":"intake","command":["example"],"params":[{"name":"project","pattern":"[a-zA-Z0-9_]+","required":true}]},
			{"name":"worker","kind":"dispatch","command":["example"]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := cfg.LoopPolicy(func(s string) string { return strings.ReplaceAll(s, "localSecret", "[redacted]") })
	if err != nil {
		t.Fatal(err)
	}
	check := func(name, kind, cmd string, params map[string]string, want string) {
		t.Helper()
		err := policy.ValidateLoop("default", name, kind, cmd, params)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s %s: got %v, want %q", name, cmd, err, want)
		}
	}
	good := map[string]string{"project": "team"}
	check("alpha", "intake", "backlog", good, "")
	check("INVALID", "intake", "backlog", good, "invalid loop")
	check("reserved", "intake", "backlog", good, "configured loop")
	check("worker-loop", "dispatch", "worker", nil, "configured loop")
	if err := policy.ValidateLoop("example", "worker-loop", "dispatch", "worker", nil); err != nil {
		t.Errorf("dispatcher name should be allowed in another workstream: %v", err)
	}
	check("alpha", "intake", "missing", good, "not registered")
	check("alpha", "dispatch", "backlog", good, "not registered for dispatch")
	check("alpha", "intake", "backlog", nil, "requires parameter")
	check("alpha", "intake", "backlog", map[string]string{"extra": "team"}, "undeclared")
	for _, value := range []string{"team && example", "team\n", "\xff", "localSecret",
		strings.Repeat("x", 257), "ghs_" + strings.Repeat("x", 30), "mrt_R1_" + strings.Repeat("x", 43)} {
		check("alpha", "intake", "backlog", map[string]string{"project": value}, "invalid parameter")
	}
}

func TestConfig(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"actor":"pat","workstreams":[{"name":"example","limits":{"execute":0},"adopt_label":"adopt","intake":{"every":"2s","command":["cat","backlog.json"]},"publish":[{"name":"board","every":"1m","command":["cat"],"actor":"github"}]}],"github_poll":{"every":"3s","adopt_repos":["acme/app"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveActors("fallback"); err != nil {
		t.Fatal(err)
	}
	ws := cfg.Workstreams[0]
	if ws.Name != "example" || ws.Limits.Plan != nil || ws.Limits.Execute == nil || *ws.Limits.Execute != 0 || *ws.AdoptLabel != "adopt" || ws.Intake.Actor != "pat" || ws.Intake.Interval() != 2*time.Second || ws.Intake.Command[1] != "backlog.json" || ws.Publish[0].BatchSize() != 100 || ws.Publish[0].Actor != "github" || cfg.GitHubPoll.Actor != "pat" || cfg.GitHubPoll.AdoptRepos[0] != "acme/app" {
		t.Fatalf("bad config: %+v", cfg)
	}
	data, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(data), "```json\n")
	if !found {
		t.Fatal("missing example")
	}
	example, _, found := strings.Cut(rest, "```")
	if !found {
		t.Fatal("unterminated example")
	}
	if _, err := Parse(strings.NewReader(example)); err != nil {
		t.Fatal(err)
	}
	minimal, err := Parse(strings.NewReader(`{"version":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := minimal.ResolveActors(""); err == nil {
		t.Fatal("missing actor accepted")
	}
	if err := minimal.ResolveActors("pat"); err != nil || minimal.Actor != "pat" {
		t.Fatal(minimal, err)
	}
}

func TestGitHubPollReviewPageBudget(t *testing.T) {
	for _, test := range []struct {
		field string
		want  int
	}{
		{"", 50}, {`,"review_page_budget":1`, 1}, {`,"review_page_budget":0`, 0}, {`,"review_page_budget":-5`, 0},
	} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"github_poll":{"every":"1m"` + test.field + `}}`))
		if test.want == 0 {
			if err == nil || !strings.Contains(err.Error(), "github_poll: review_page_budget must be at least 1") {
				t.Fatal(test.field, err)
			}
		} else if err != nil || cfg.GitHubPoll.Budget() != test.want {
			t.Fatal(test.field, cfg.GitHubPoll, err)
		}
	}
}

func TestManagerConfig(t *testing.T) {
	parse := func(fields string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","manager":{` + fields + `}}]}`))
	}
	const valid = `"every":"1h","command":["example"]`
	for _, tt := range []struct {
		extra, actor, owner string
		limit               int
	}{
		{`,"actor":"bot","github_owner":"acme","max_failures":5`, "bot", "acme", 5},
		{"", "pat", "", 3},
	} {
		cfg, err := parse(valid + tt.extra)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ResolveActors("pat"); err != nil {
			t.Fatal(err)
		}
		m := cfg.Workstreams[0].Manager
		if m == nil || m.Interval() != time.Hour || !reflect.DeepEqual(m.Command.Command, []string{"example"}) ||
			m.Actor != tt.actor || m.GitHubOwner != tt.owner || m.MaxFailures != tt.limit {
			t.Fatalf("unexpected manager config: %+v", m)
		}
	}
	for _, tt := range []struct{ fields, message string }{
		{valid + `,"max_failures":0`, "max_failures must be positive"},
		{valid + `,"max_failures":-1`, "max_failures must be positive"},
		{`"every":"bad","command":["example"]`, "every must be a positive duration"},
		{`"command":["example"]`, "every must be a positive duration"},
		{`"every":"1h","command":[]`, "command must have a nonempty executable"},
		{`"every":"1h","command":[""]`, "command must have a nonempty executable"},
		{valid + `,"unknown":1`, `unknown field "unknown"`},
	} {
		if _, err := parse(tt.fields); err == nil || !strings.Contains(err.Error(), tt.message) {
			t.Errorf("%s: got %v, want %q", tt.fields, err, tt.message)
		}
	}
}

func TestConfigCombinesOwnersReleaseAndManager(t *testing.T) {
	const fields = `"manager":{"every":"1h","command":["example"]},"owners":["pat"],"release":{"claim_tiers":"all"},"name":"example"`
	parse := func(fields string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,"workstreams":[{` + fields + `}]}`))
	}
	cfg, err := parse(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveActors("operator"); err != nil {
		t.Fatal(err)
	}
	ws := cfg.Workstreams[0]
	if !reflect.DeepEqual(ws.Owners, []string{"pat"}) || ws.Release == nil || *ws.Release.ClaimTiers != "all" ||
		ws.Manager == nil || ws.Manager.Actor != "operator" || ws.Manager.Interval() != time.Hour {
		t.Fatalf("unexpected workstream config: %+v", ws)
	}
	if _, err := parse(fields + `,"unknown":true`); err == nil || !strings.Contains(err.Error(), `unknown field "unknown"`) {
		t.Fatalf("expected unknown field rejection, got %v", err)
	}
}

func TestBrandingConfig(t *testing.T) {
	data, err := os.ReadFile("../../docs/theming.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, _ := strings.Cut(string(data), "```json\n")
	example, _, _ := strings.Cut(after, "```")
	cfg, err := Parse(strings.NewReader(example))
	b := cfg.Branding
	if err != nil || b == nil || b.Name == nil || *b.Name != "Acme Delivery" || !b.ShowMark() ||
		b.Logo != "brand/logo.svg" || b.LogoDark != "brand/logo-dark.svg" || b.Favicon != "brand/icon.png" || b.Theme != "brand/theme.css" {
		t.Fatalf("branding: %+v, %v", b, err)
	}
	parse := func(fields string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,"branding":{` + fields + `}}`))
	}
	for _, tt := range []struct {
		fields string
		show   bool
	}{{"", true}, {`"show_metronome_mark":false`, false}} {
		cfg, err := parse(tt.fields)
		if err != nil || cfg.Branding == nil || cfg.Branding.ShowMark() != tt.show {
			t.Fatalf("%s: %+v, %v", tt.fields, cfg.Branding, err)
		}
	}
	for _, tt := range []struct{ fields, message string }{
		{`"name":""`, "1 to 64"},
		{`"name":"` + strings.Repeat("x", 65) + `"`, "1 to 64"},
		{`"name":" Acme"`, "trimmed"},
		{`"name":"Acme\u202e"`, "format"},
		{`"name":"Acme\n"`, "control"},
		{`"name":"` + "\xff" + `"`, "UTF-8"},
		{`"logo_dark":"dark.svg"`, "requires logo"},
		{`"logo":"bad\u0000.svg"`, "path contains control"},
		{`"unexpected":true`, "unknown field"},
	} {
		if _, err := parse(tt.fields); err == nil || !strings.Contains(err.Error(), tt.message) {
			t.Errorf("%s: want %q, got %v", tt.fields, tt.message, err)
		}
	}
}

func TestDispatcherConfig(t *testing.T) {
	parse := func(dispatch string) (Config, error) {
		return Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","dispatch":[` + dispatch + `]}]}`))
	}
	base := `{"name":"build","runner":"example","command":["example"]`
	cfg, err := parse(base + `,"assigned":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveActors("pat"); err != nil {
		t.Fatal(err)
	}
	got := cfg.Workstreams[0].Dispatch[0]
	if got.Actor != "pat" || !got.Assigned || got.Concurrency != 1 || got.MaxFailures != 3 || got.Stage != "execute" || got.Interval() != 5*time.Minute || got.Idle != "30s" || got.MaxIdle != "5m" {
		t.Fatal(got)
	}
	release, err := parse(base + `,"stage":"release","remote":true}`)
	if err != nil || release.Workstreams[0].Dispatch[0].Stage != "release" || !release.Workstreams[0].Dispatch[0].Remote {
		t.Fatal(release, err)
	}
	for _, extra := range []string{`"concurrency":0`, `"concurrency":65`, `"max_failures":0`, `"every":"bad"`, `"idle":"0s"`, `"max_idle":"1s"`, `"poll":"2s"`, `"remote":true,"poll":"bad"`, `"stage":"plan","open_pr":true`, `"stage":"release","open_pr":true`, `"stage":"other"`, `"pr_base":"trunk"`, `"draft":true`, `"unknown":1`} {
		if _, err := parse(base + "," + extra + "}"); err == nil {
			t.Fatal(extra)
		}
	}
	for _, invalid := range []string{base + "}," + base + "}", `{"name":"bad/name","runner":"example","command":["ok"]}`, `{"name":"build","runner":"bad\n","command":["ok"]}`, `{"name":"build","runner":"example"}`} {
		if _, err := parse(invalid); err == nil {
			t.Fatal(invalid)
		}
	}
}

func TestReleaseSettingsConfig(t *testing.T) {
	for _, value := range []string{"all", "2_and_3", "none", "unknown"} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","release":{"claim_tiers":"` + value + `"}}]}`))
		if value == "unknown" {
			if err == nil {
				t.Fatal("accepted unknown claim tier setting")
			}
		} else if err != nil || *cfg.Workstreams[0].Release.ClaimTiers != value {
			t.Fatal(cfg, err)
		}
	}
}

func TestReleaseSliceGateConfigRefusesTrue(t *testing.T) {
	for _, tc := range []struct{ prefix, path string }{
		{`"workstream_defaults":{"release":%s}`, "workstream_defaults.release.slice_gate"},
		{`"workstreams":[{"name":"example","release":%s}]`, "workstreams.0.release.slice_gate"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body := []byte(`{"version":1,"actor":"example",` + fmt.Sprintf(tc.prefix, `{"slice_gate":true}`) + `}`)
			cfg, err := Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			issues := &validation.Issues{All: true}
			cfg.Check(body, issues)
			if len(issues.List) != 1 || issues.List[0].Path != tc.path || !strings.Contains(issues.List[0].Err.Error(), "not yet implemented") {
				t.Fatalf("config check accepted slice_gate true: %+v", issues.List)
			}
			if _, err := ParseWith(body); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
				t.Fatal("startup accepted slice_gate true", err)
			}
			body = []byte(`{"version":1,"actor":"example",` + fmt.Sprintf(tc.prefix, `{"claim_tiers":"all","slice_gate":false}`) + `}`)
			if _, err := ParseWith(body); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPlanningReposConfig(t *testing.T) {
	for _, test := range []struct {
		json  string
		want  *[]string
		valid bool
	}{
		{``, nil, true},
		{`,"repos":[]`, &[]string{}, true},
		{`,"repos":["Acme/App","acme/web"]`, &[]string{"Acme/App", "acme/web"}, true},
		{`,"repos":["invalid"]`, nil, false},
		{`,"repos":"acme/app"`, nil, false},
	} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example"` + test.json + `}]} `))
		if (err == nil) != test.valid {
			t.Fatal(test.json, err)
		}
		if test.valid && !reflect.DeepEqual(cfg.Workstreams[0].Repos, test.want) {
			t.Fatal(test.json, cfg.Workstreams[0].Repos)
		}
	}
}

func TestReviewConfig(t *testing.T) {
	for _, trust := range []string{`"auto"`, `["Pat","Sam"]`} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"changes_requested":false,"fix_command":"","quiet_period":"0","trust":` + trust + `,"trusted_bots":["example[bot]"],"required_ai_reviewers":["acme-reviewer[bot]"],"fallback_approvers":["pat"],"reply_footer":"Written by an agent"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		review := cfg.Workstreams[0].Review
		if review == nil || *review.ChangesRequested || *review.Command != "" || *review.QuietSeconds != 0 || len(*review.TrustedBots) != 1 || review.ReplyFooter == nil || *review.ReplyFooter != "Written by an agent" {
			t.Fatal(review)
		}
		if review.RequiredAIReviewers == nil || !slices.Equal(*review.RequiredAIReviewers, []string{"acme-reviewer[bot]"}) || review.FallbackApprovers == nil || !slices.Equal(*review.FallbackApprovers, []string{"pat"}) {
			t.Fatal(review)
		}
	}
	cleared, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"reply_footer":""}}]}`))
	if err != nil || cleared.Workstreams[0].Review.ReplyFooter == nil || *cleared.Workstreams[0].Review.ReplyFooter != "" {
		t.Fatal(cleared, err)
	}
	for _, policy := range []string{flow.ReadyRequiresChecks, flow.ReadyRequiresCompleteActivity, flow.ReadyRequiresNoOpenThreads} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"ready_requires":"` + policy + `"}}]}`))
		if err != nil || cfg.Workstreams[0].Review.ReadyRequires == nil || *cfg.Workstreams[0].Review.ReadyRequires != policy {
			t.Fatal(policy, cfg, err)
		}
	}
	for _, policy := range []string{flow.PromoteDraftsOff, flow.PromoteDraftsChecksGreen} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":{"promote_drafts":"` + policy + `"}},"workstreams":[{"name":"example","review":{"promote_drafts":"` + policy + `"}}]}`))
		if err != nil || cfg.Workstreams[0].Review.PromoteDrafts == nil || *cfg.Workstreams[0].Review.PromoteDrafts != policy {
			t.Fatal(policy, cfg, err)
		}
	}
	for _, invalid := range []string{`{"promote_drafts":"bogus"}`, `{"promote_drafts":""}`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":` + invalid + `}]}`)); err == nil || !strings.Contains(err.Error(), "promote_drafts") {
			t.Fatalf("accepted %s: %v", invalid, err)
		}
	}
	for _, invalid := range []string{`{"unexpected":true}`, `{"quiet_period":"-1s"}`, `{"trust":[]}`, `{"trusted_bots":["!bad"]}`, `{"required_ai_reviewers":["!bad"]}`, `{"fallback_approvers":[" pat"]}`, `{"fallback_approvers":[""]}`, `{"ready_requires":"invalid"}`, `{"reply_footer":"a\u0000b"}`, `{"reply_footer":"<!-- x"}`, `{"reply_footer":"` + strings.Repeat("x", 1001) + `"}`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":` + invalid + `}]}`)); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
}

func TestHoldAskAfterConfig(t *testing.T) {
	for _, input := range []string{`0`, `"-1s"`, `"1ms"`, `"169h"`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"hold_ask_after":` + input + `}}]}`)); err == nil || !strings.Contains(err.Error(), "hold_ask_after") {
			t.Fatal(input, err)
		}
	}
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":{"hold_ask_after":"30m"}},"workstreams":[{"name":"example","review":{"hold_ask_after":"0"}}]}`))
	if err != nil || *cfg.Workstreams[0].Review.HoldAskAfterSeconds != 0 {
		t.Fatal(cfg, err)
	}
}

func TestPRFooterConfig(t *testing.T) {
	for _, footer := range []string{"Attribution", ""} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"pr_footer":"` + footer + `"}}]}`))
		if err != nil || cfg.Workstreams[0].Review.PRFooter == nil || string(*cfg.Workstreams[0].Review.PRFooter) != footer {
			t.Fatal(cfg, err)
		}
	}
	for _, invalid := range []string{"<!--", string([]byte{0xff})} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"pr_footer":"` + invalid + `"}}]}`)); err == nil {
			t.Fatal("accepted invalid footer")
		}
	}
}

func TestMergeConfig(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","merge":{"on_behind":"ignore","land_older_first":false,"hold_timeout":"90m"}},{"name":"team","merge":{}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	merge := cfg.Workstreams[0].Merge
	if merge == nil || merge.OnBehind == nil || *merge.OnBehind != "ignore" || merge.OnConflict != nil || merge.LandOlderFirst == nil || *merge.LandOlderFirst || merge.HoldTimeout == nil || *merge.HoldTimeout != "90m" {
		t.Fatal(merge)
	}
	if omitted := cfg.Workstreams[1].Merge; *omitted != (flow.PartialMergeSettings{}) {
		t.Fatal(omitted)
	}
	for _, invalid := range []string{`{"unknown":true}`, `{"on_conflict":"update"}`, `{"on_red_after_approval":"ignore"}`, `{"on_behind":"always"}`,
		`{"land_older_first":"false"}`, `{"hold_timeout":3600}`, `{"hold_timeout":""}`, `{"hold_timeout":"1.5s"}`, `{"hold_timeout":"169h"}`} {
		for _, config := range []string{
			`{"version":1,"workstreams":[{"name":"example","merge":` + invalid + `}]}`,
			`{"version":1,"workstream_defaults":{"merge":` + invalid + `}}`,
		} {
			if _, err := Parse(strings.NewReader(config)); err == nil {
				t.Fatal(config)
			}
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, test := range []struct{ input, message string }{
		{`{"version":1,"operators":[""]}`, "operator"},
		{`{"version":1,"operators":[" op"]}`, "operator"},
		{`{"version":1,"operators":["a\nb"]}`, "operator"},
		{`{"version":1,"operators":["` + "\xff" + `"]}`, "operator"},
		{`{"version":1,"operators":["ops","ops"]}`, "operator"},
		{`{"version":1,"workstreams":[{"name":"example","run_as":"a\nb"}]}`, "run_as"},
		{`{}`, "version"}, {`{"version":2}`, "version"}, {`{"version":1,"token":"example"}`, "token"},
		{`{"version":1,"workstreams":[{"name":"example","intake":{"env":{}}}]}`, "env"},
		{`{"version":1,"workstreams":[{"name":"example"},{"name":"example"}]}`, "name"},
		{`{"version":1,"workstreams":[{"name":"Example"}]}`, "name"},
		{`{"version":1,"workstreams":[{"name":"example","limits":{"execute":-1}}]}`, "execute"},
		{`{"version":1,"github_poll":{}}`, "every"}, {`{"version":1,"github_poll":{"every":"0s"}}`, "every"},
		{`{"version":1,"github_poll":{"every":"-1m"}}`, "every"}, {`{"version":1,"github_poll":{"every":"soon"}}`, "every"},
		{`{"version":1,"workstreams":[{"name":"example","intake":{"every":"1s","command":[]}}]}`, "command"},
		{`{"version":1,"workstreams":[{"name":"example","intake":{"every":"1s","command":[""]}}]}`, "command"},
		{`{"version":1,"workstreams":[{"name":"example","publish":[{"name":"board","every":"1s","command":["cat"]},{"name":"board","every":"1s","command":["cat"]}]}]}`, "name"},
		{`{"version":1,"workstreams":[{"name":"example","publish":[{"name":"board","every":"1s","command":["cat"],"batch":0}]}]}`, "batch"},
		{`{"version":1,"workstreams":[{"name":"example","publish":[{"name":"board","every":"1s","command":["cat"],"batch":1001}]}]}`, "batch"},
		{`{"version":1,"github_poll":{"every":"1s","adopt_repos":["acme/.."]}}`, "adopt_repos"},
		{`{"version":1,"workstreams":[{"name":"example","adopt_label":"Ready"},{"name":"team","adopt_label":" ready "}]}`, "adopt_label"},
		{`{"version":1} {}`, "exactly one"}, {``, "EOF"},
	} {
		if _, err := Parse(strings.NewReader(test.input)); err == nil || !strings.Contains(err.Error(), test.message) {
			t.Errorf("%s: wanted %q, got %v", test.input, test.message, err)
		}
	}
}

func TestOperators(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"operators":["ops","ops@example.com"]}`))
	if err != nil || !reflect.DeepEqual(cfg.Operators, []string{"ops", "ops@example.com"}) {
		t.Fatal(cfg.Operators, err)
	}
}

func TestGitHubOwner(t *testing.T) {
	input := `{"version":1,"workstreams":[{"name":"example","intake":{"every":"1s","command":["cat"],"github_owner":"acme"},"publish":[{"name":"board","every":"1s","command":["cat"],"github_owner":"example"}]}]}`
	cfg, err := Parse(strings.NewReader(input))
	if err != nil || cfg.Workstreams[0].Intake.GitHubOwner != "acme" || cfg.Workstreams[0].Publish[0].GitHubOwner != "example" {
		t.Fatal("owner not parsed", err)
	}
	if _, err := Parse(strings.NewReader(strings.Replace(input, `"acme"`, `"acme/app"`, 1))); err == nil || !strings.Contains(err.Error(), "github_owner") {
		t.Fatal("invalid owner accepted", err)
	}
}

func TestGitHubPermissions(t *testing.T) {
	for _, entry := range []string{
		`"intake":{"every":"1s","command":["cat"],"github_permissions":%q}`,
		`"manager":{"every":"1s","command":["cat"],"github_permissions":%q}`,
		`"publish":[{"name":"board","every":"1s","command":["cat"],"github_permissions":%q}]`,
	} {
		for _, setting := range []string{"", "read", "write", "admin"} {
			input := fmt.Sprintf(`{"version":1,"workstreams":[{"name":"example",%s}]}`, fmt.Sprintf(entry, setting))
			if _, err := Parse(strings.NewReader(input)); (err != nil) != (setting == "admin") {
				t.Errorf("%s: %v", input, err)
			}
		}
	}
	for _, tc := range []struct {
		kind, setting string
		valid         bool
	}{
		{"intake", "", true}, {"intake", "read", true}, {"intake", "write", true}, {"intake", "admin", false},
		{"dispatch", "read", false}, {"dispatch", "write", false},
		{"publish", "", true}, {"publish", "read", true}, {"publish", "write", true}, {"publish", "admin", false},
	} {
		input := fmt.Sprintf(`{"version":1,"commands":[{"name":"example","kind":%q,"command":["cat"],"github_permissions":%q}]}`, tc.kind, tc.setting)
		if _, err := Parse(strings.NewReader(input)); (err == nil) != tc.valid {
			t.Errorf("%s: %v", input, err)
		}
	}
	for _, input := range []string{
		`{"version":1,"workstreams":[{"name":"example","notify":{"every":"1s","command":["cat"],"github_permissions":"write"}}]}`,
		`{"version":1,"connectors":[{"name":"example","kind":"github","repos":["acme/app"],"github_permissions":"write"}]}`,
	} {
		if _, err := Parse(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "github_permissions") {
			t.Errorf("%s: %v", input, err)
		}
	}
}

func TestBoardClientIDConfig(t *testing.T) {
	for _, test := range []struct {
		name, fields, invalid string
	}{
		{name: "redirect with client_id", fields: `"client_id":"cli","board_client_id":"board-web","board_origin":"https://board.example.com"`},
		{name: "redirect without client_id", fields: `"board_client_id":"board-web","board_origin":"https://board.example.com"`},
		{name: "auto sign-in", fields: `"board_client_id":"board-web","board_auto_sign_in":true,"board_origin":"https://board.example.com"`},
		{name: "default scopes include openid", fields: `"board_client_id":"board-web","board_origin":"https://board.example.com","scopes":null`},
		{name: "explicit openid", fields: `"board_client_id":"board-web","board_origin":"https://board.example.com","scopes":["email","openid"]`},
		{name: "device mode without client_id", fields: `"board_origin":"https://board.example.com"`, invalid: "auth board_origin requires client_id"},
		{name: "no board_origin", fields: `"client_id":"cli","board_client_id":"board-web"`, invalid: "auth board_client_id requires board_origin"},
		{name: "no openid", fields: `"board_client_id":"board-web","board_origin":"https://board.example.com","scopes":["email"]`, invalid: "auth board_client_id requires the openid scope"},
		{name: "equal to audience", fields: `"board_client_id":"metronome","board_origin":"https://board.example.com"`, invalid: "auth board_client_id must differ from audience"},
		{name: "equal to client_id", fields: `"client_id":"board-web","board_client_id":"board-web","board_origin":"https://board.example.com"`, invalid: "auth board_client_id must differ from client_id"},
		{name: "blank", fields: `"client_id":"cli","board_client_id":" ","board_origin":"https://board.example.com"`, invalid: "auth board_client_id must not contain spaces"},
		{name: "control", fields: `"client_id":"cli","board_client_id":"board\u0007","board_origin":"https://board.example.com"`, invalid: "auth board_client_id must not contain spaces"},
		{name: "auto without board_client_id", fields: `"client_id":"cli","board_auto_sign_in":true,"board_origin":"https://board.example.com"`, invalid: "auth board_auto_sign_in requires board_client_id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse(strings.NewReader(`{"version":1,"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email",` + test.fields + `}}`))
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("got %v, want %q", err, test.invalid)
				}
				return
			}
			if err != nil || cfg.Auth.BoardClientID != "board-web" || !slices.Contains(cfg.Auth.Scopes, "openid") {
				t.Fatalf("unexpected auth config: %+v, %v", cfg.Auth, err)
			}
		})
	}
}

func TestGitHubCommentClaimConnector(t *testing.T) {
	for _, project := range []string{"", "acme/3"} {
		for _, mode := range []string{"", "read", "write", "invalid"} {
			for _, authorized := range []bool{false, true} {
				profile := Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}, Publish: authorized}
				encoded, err := json.Marshal(profile)
				var restored Connector
				if err != nil || json.Unmarshal(encoded, &restored) != nil || restored.Publish != authorized {
					t.Fatal(string(encoded), err)
				}
				policy, err := (Config{Connectors: []Connector{restored}}).LoopPolicy(nil)
				if err != nil {
					t.Fatal(err)
				}
				params := map[string]string{"repo": "acme/app"}
				if project != "" {
					params["project"] = project
					params["rank_field"] = "Priority"
					params["status_field"] = "State"
				}
				if mode != "" {
					params["comment_claims"] = mode
				}
				resolved, err := policy.ResolveSource("default", "app", "issues", params)
				if mode == "invalid" || mode == "write" && !authorized {
					if err == nil {
						t.Fatal("unauthorized mode", project, mode, authorized)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				intake := []string{"github", "issues", "--repo=acme/app", "--label=metronome", "--instance=team", "--assignee=pat"}
				var publish []string
				target := "github acme/app instance=team"
				publishTarget := ""
				if project != "" {
					intake = append(intake, "--project=acme/3", "--rank-field=Priority")
					publish = []string{"github", "publish", "--project=acme/3", "--instance=team", "--status-field=State", "--assignee=pat"}
					publishTarget = target + " project=acme/3"
				}
				if mode != "" {
					intake = append(intake, "--claim-comments")
				}
				if mode == "write" {
					publish = []string{"github", "publish", "--claim=comment", "--instance=team", "--label=metronome"}
					if project != "" {
						publish = append(publish, "--project=acme/3")
					}
					publish = append(publish, "--assignee=pat")
					if publishTarget == "" {
						publishTarget = target
					}
					publishTarget += " claims=comment"
					if resolved.StateMap == nil || len(resolved.StateMap) != 0 {
						t.Fatal(resolved.StateMap)
					}
				}
				if !slices.Equal(resolved.Intake.Command, intake) || !slices.Equal(resolved.Publish, publish) || resolved.Target != target || resolved.PublishTarget != publishTarget || len(publish) > 0 && resolved.PublishRepo != "acme/app" || len(publish) == 0 && resolved.PublishRepo != "" {
					t.Fatal(project, mode, resolved)
				}
				for key, value := range map[string]string{"repo": "other/app", "project": "other/3", "assignee": "other", "publish": "true"} {
					altered := maps.Clone(params)
					altered[key] = value
					if _, err := policy.ResolveSource("default", "app", "issues", altered); err == nil {
						t.Fatal("allowlist or operator field bypass", key)
					}
				}
			}
		}
	}
	cfg := Config{Connectors: []Connector{{Name: "issues", Kind: "github", Instance: "team", Repos: []string{"acme/app"}, Publish: true}}}
	if _, err := cfg.LoopPolicy(nil, true); err == nil {
		t.Fatal("App comment publisher accepted without assignee")
	}
	cfg.Connectors[0].Publish = false
	if _, err := cfg.LoopPolicy(nil, true); err != nil {
		t.Fatal("read-only App profile rejected", err)
	}
}

func TestGitHubReadyStatusesConnector(t *testing.T) {
	profile := Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}
	policy, err := (Config{Connectors: []Connector{profile}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"github", "issues", "--repo=acme/app", "--label=metronome", "--instance=team", "--assignee=pat", "--project=acme/3"}
	for _, tt := range []struct {
		params map[string]string
		want   []string
	}{
		{map[string]string{"ready_statuses": "Ready,In Review"}, append(slices.Clone(base), "--ready-statuses=Ready,In Review")},
		{map[string]string{"ready_statuses": "Ready", "status_field": "State"}, append(slices.Clone(base), "--ready-statuses=Ready", "--status-field=State")},
		{map[string]string{"status_field": "State"}, base},
	} {
		params := map[string]string{"repo": "acme/app", "project": "acme/3"}
		maps.Copy(params, tt.params)
		resolved, err := policy.ResolveSource("default", "app", "issues", params)
		if err != nil || !slices.Equal(resolved.Intake.Command, tt.want) || resolved.Target != "github acme/app instance=team" {
			t.Fatal(tt.params, resolved.Intake.Command, resolved.Target, err)
		}
	}
	for _, params := range []map[string]string{
		{"repo": "acme/app", "ready_statuses": "Ready"},
		{"repo": "acme/app", "project": "acme/3", "ready_statuses": "Ready,,Done"},
	} {
		if _, err := policy.ResolveSource("default", "app", "issues", params); err == nil {
			t.Fatal("accepted", params)
		}
	}
}

func TestGitHubAppCommentClaimIdentity(t *testing.T) {
	for _, appActive := range []bool{false, true} {
		for _, login := range []string{"", "example-app[bot]"} {
			for _, mode := range []string{"", "read", "write"} {
				t.Run(fmt.Sprintf("app=%v/login=%s/mode=%s", appActive, login, mode), func(t *testing.T) {
					profile := Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", ClaimLogin: login, Repos: []string{"acme/app"}, Publish: true}
					encoded, err := json.Marshal(profile)
					var restored Connector
					if err != nil || json.Unmarshal(encoded, &restored) != nil || restored.ClaimLogin != login {
						t.Fatal(string(encoded), err)
					}
					policy, err := (Config{Connectors: []Connector{restored}}).LoopPolicy(nil, appActive)
					if err != nil {
						t.Fatal(err)
					}
					params := map[string]string{"repo": "acme/app"}
					if mode != "" {
						params["comment_claims"] = mode
					}
					resolved, err := policy.ResolveSource("default", "app", "issues", params)
					if appActive && mode != "" && login == "" {
						if err == nil || !strings.Contains(err.Error(), "claim_login") {
							t.Fatal("App comment mode accepted without author identity", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					wantFlag := mode != "" && login != ""
					if slices.Contains(resolved.Intake.Command, "--claim-login="+login) != wantFlag {
						t.Fatal(resolved.Intake.Command)
					}
					if slices.Contains(resolved.Publish, "--claim-login="+login) != (wantFlag && mode == "write") {
						t.Fatal(resolved.Publish)
					}
					params["claim_login"] = "another-app[bot]"
					if _, err := policy.ResolveSource("default", "app", "issues", params); err == nil {
						t.Fatal("source could override claim identity")
					}
				})
			}
		}
	}
	for _, login := range []string{" ", "bad\nlogin", "-argument"} {
		cfg := Config{Connectors: []Connector{{Name: "issues", Kind: "github", Instance: "team", Repos: []string{"acme/app"}, ClaimLogin: login}}}
		if _, err := cfg.LoopPolicy(nil); err == nil {
			t.Fatal("invalid operator identity accepted", login)
		}
	}
	for _, kind := range []string{"notion", "ado", "http"} {
		var profile Connector
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"name":"example","kind":%q,"claim_login":"example-app[bot]"}`, kind)), &profile); err == nil {
			t.Fatal("claim_login accepted for", kind)
		}
	}
}

func TestConnectorProviderFieldBoundaries(t *testing.T) {
	ado := Connector{Name: "boards", Kind: "ado", Instance: "team", Org: "https://dev.azure.com/example", Assignee: "team@example.com", Projects: []string{"Team"}, SliceTypes: []string{"Task"}}
	github := Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", Repos: []string{"acme/app"}, Publish: true, ClaimLogin: "example-app[bot]"}
	for _, test := range []struct {
		name    string
		profile Connector
		change  func(*Connector)
		paths   []string
	}{
		{"valid ADO", ado, func(*Connector) {}, nil},
		{"valid GitHub", github, func(*Connector) {}, nil},
		{"ADO publish", ado, func(c *Connector) { c.Publish = true }, []string{"publish"}},
		{"ADO claim identity", ado, func(c *Connector) { c.ClaimLogin = "pat" }, []string{"claim_login"}},
		{"GitHub slice types", github, func(c *Connector) { c.SliceTypes = []string{"Task"} }, []string{"slice_types"}},
		{"independent errors", ado, func(c *Connector) {
			c.Publish = true
			c.ClaimLogin = "pat"
			c.SliceTypes = []string{"Task", "TASK"}
		}, []string{"publish", "claim_login", "slice_types.1"}},
	} {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/all=%v", test.name, all), func(t *testing.T) {
				profile := test.profile
				test.change(&profile)
				issues := &validation.Issues{All: all}
				policy := (Config{Connectors: []Connector{profile}}).CheckLoopPolicy(nil, AppInactive, issues)
				want := test.paths
				if !all && len(want) > 1 {
					want = want[:1]
				}
				if issues.Count() != len(want) || (policy != nil) != (len(want) == 0) {
					t.Fatalf("policy=%v issues=%v; want paths %v", policy, issues.List, want)
				}
				for index, path := range want {
					if issues.List[index].Path != "connectors.0."+path {
						t.Fatalf("issue=%v; want %s", issues.List[index], path)
					}
				}
			})
		}
	}
}

func TestCommentPublisherCustomIntakeLabel(t *testing.T) {
	policy, err := (Config{Connectors: []Connector{{Name: "issues", Kind: "github", Instance: "a", Publish: true, Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "acme/3"} {
		params := map[string]string{"repo": "acme/app", "comment_claims": "write", "label": "work: ready & next"}
		if project != "" {
			params["project"] = project
		}
		resolved, err := policy.ResolveSource("default", "incoming", "issues", params)
		if err != nil || !slices.Contains(resolved.Intake.Command, "--label=work: ready & next") || !slices.Contains(resolved.Publish, "--label=work: ready & next") {
			t.Fatal(resolved, err)
		}
	}
}

func TestGitHubPollDroppedPRClosedWindow(t *testing.T) {
	for _, test := range []struct {
		value string
		want  time.Duration
	}{
		{"omitted", 168 * time.Hour}, {"168h", 168 * time.Hour}, {"2h30m", 150 * time.Minute}, {"1s", time.Second}, {"1000ms", time.Second}, {"1.5m", 90 * time.Second},
		{"", 0}, {"bad", 0}, {"999999999999999h", 0}, {"0s", 0}, {"-1s", 0}, {"1ms", 0}, {"1500ms", 0},
	} {
		t.Run(test.value, func(t *testing.T) {
			field := ""
			if test.value != "omitted" {
				field = fmt.Sprintf(`,"dropped_pr_closed_window":%q`, test.value)
			}
			cfg, err := Parse(strings.NewReader(`{"version":1,"github_poll":{"every":"1m"` + field + `}}`))
			if test.want == 0 {
				if err == nil || !strings.Contains(err.Error(), "dropped_pr_closed_window must be a positive whole-second Go duration") {
					t.Fatal(err)
				}
			} else if err != nil || cfg.GitHubPoll.ClosedWindow() != test.want {
				t.Fatal(cfg.GitHubPoll, err)
			}
		})
	}
}

func TestGitHubConnectorRepoCaseAuthorization(t *testing.T) {
	cfg, err := Decode([]byte(`{"version":1,"connectors":[{"name":"issues","kind":"github","instance":"hosted","repos":["acme/newapp","acme/sku"],"projects":["acme/3"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := cfg.LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		repo, project string
		allowed       bool
	}{
		{"acme/newapp", "acme/3", true},
		{"Acme/NewApp", "acme/3", true},
		{"ACME/NEWAPP", "acme/3", true},
		{"acme/newapp-extra", "acme/3", false},
		{"other/newapp", "acme/3", false},
		{"acme/app", "acme/3", false},
		{"Acme/NewApp", "acme/4", false},
		{"acme/ſku", "acme/3", false},
		{"acme/sKu", "acme/3", false},
	} {
		t.Run(test.repo+"/"+test.project, func(t *testing.T) {
			params := map[string]string{"repo": test.repo, "project": test.project}
			before := maps.Clone(params)
			resolved, err := policy.ResolveSource("default", "source", "issues", params)
			if test.allowed {
				if err != nil || resolved.Target != "github acme/newapp instance=hosted" || resolved.PublishRepo != test.repo || !slices.Contains(resolved.Intake.Command, "--repo="+test.repo) {
					t.Fatal("allowed repo lost its spelling or failed to resolve", resolved, err)
				}
			} else if err == nil {
				t.Fatal("connector authorization broadened", resolved)
			}
			if !maps.Equal(params, before) {
				t.Fatal("input params mutated")
			}
		})
	}
}

func TestBoardSignInPolicy(t *testing.T) {
	for _, value := range []string{"", "anyone", "roles", "unknown", " anyone", "roles ", "Anyone", " "} {
		for _, origin := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/origin=%t", value, origin), func(t *testing.T) {
				cfg, err := loadBoardAuth(t, origin, `,"board_sign_in":`+strconv.Quote(value))
				valid := value == "" || origin && (value == "anyone" || value == "roles")
				if valid {
					if err != nil || cfg.Auth.BoardSignIn != value {
						t.Fatalf("policy: %+v %v", cfg.Auth, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "board_sign_in") {
					t.Fatalf("accepted invalid policy: %v", err)
				}
			})
		}
	}
}

func TestReviewApprovalCoversBotSummaries(t *testing.T) {
	defaults := flow.DefaultReviewSettings()
	encoded, err := json.Marshal(defaults)
	if err != nil || defaults.ApprovalCoversBotSummaries || strings.Contains(string(encoded), "approval_covers_bot_summaries") {
		t.Fatalf("default review settings: %s %v", encoded, err)
	}
	enabled := defaults
	enabled.ApprovalCoversBotSummaries = true
	encoded, err = json.Marshal(enabled)
	var decoded flow.ReviewSettings
	if err != nil || !strings.Contains(string(encoded), `"approval_covers_bot_summaries":true`) || json.Unmarshal(encoded, &decoded) != nil || !decoded.ApprovalCoversBotSummaries {
		t.Fatalf("enabled review settings: %s %v %+v", encoded, err, decoded)
	}
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":{"approval_covers_bot_summaries":true}},
		"workstreams":[{"name":"example","review":{"approval_covers_bot_summaries":false}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if own := cfg.Workstreams[0].Review.ApprovalCoversBotSummaries; own == nil || *own {
		t.Fatalf("workstream value: %v", own)
	}
	settings, err := cfg.WorkstreamDefaults.Flow()
	if err != nil || settings.Review.ApprovalCoversBotSummaries == nil || !*settings.Review.ApprovalCoversBotSummaries {
		t.Fatalf("defaults value: %+v %v", settings.Review, err)
	}
	engineConfig := flow.DefaultConfig()
	engineConfig.WorkstreamDefaults = settings
	engine, err := flow.NewEngine(t.Context(), engineConfig, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.View(func(state *flow.State) {
		ws := state.Workstreams["default"]
		if !ws.ReviewSettings().ApprovalCoversBotSummaries || ws.SourcesForSettings()["review.approval_covers_bot_summaries"] != flow.SettingSourceDefaults {
			t.Fatalf("inherited value: %+v %v", ws.ReviewSettings(), ws.SourcesForSettings())
		}
	})
}

func TestApprovalChecksConfig(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"approval_checks":["Approval count","Required review"]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	review := cfg.Workstreams[0].Review
	if review == nil || review.ApprovalChecks == nil || !slices.Equal(*review.ApprovalChecks, []string{"Approval count", "Required review"}) {
		t.Fatal(review)
	}
	defaults, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":{"approval_checks":["Approval count"]}},"workstreams":[{"name":"example"}]}`))
	if err != nil || defaults.WorkstreamDefaults.Review == nil || !slices.Equal(*defaults.WorkstreamDefaults.Review.ApprovalChecks, []string{"Approval count"}) {
		t.Fatal(defaults, err)
	}
	for _, invalid := range []string{`[""]`, `["Approval count","Approval count"]`, `[" Approval count"]`, `["` + strings.Repeat("x", 256) + `"]`, `"Approval count"`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"approval_checks":` + invalid + `}}]}`)); err == nil || !strings.Contains(strings.ReplaceAll(err.Error(), "_", " "), "approval check") {
			t.Fatalf("accepted %s: %v", invalid, err)
		}
	}
}
