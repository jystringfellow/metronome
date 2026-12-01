package instance

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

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
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveActors("instance-bot"); err != nil {
		t.Fatal(err)
	}
	want := []string{"file-bot", "instance-bot", "source-bot", "instance-bot"}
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
	if !reflect.DeepEqual(ws.Owners, []string{"pat"}) || ws.Release == nil || ws.Release.ClaimTiers != "all" ||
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
	release, err := parse(base + `,"stage":"release"}`)
	if err != nil || release.Workstreams[0].Dispatch[0].Stage != "release" {
		t.Fatal(release, err)
	}
	for _, extra := range []string{`"concurrency":0`, `"concurrency":65`, `"max_failures":0`, `"every":"bad"`, `"idle":"0s"`, `"max_idle":"1s"`, `"poll":"2s"`, `"remote":true,"poll":"bad"`, `"stage":"plan","open_pr":true`, `"stage":"release","open_pr":true`, `"stage":"release","remote":true`, `"stage":"other"`, `"pr_base":"trunk"`, `"draft":true`, `"unknown":1`} {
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
	for _, value := range []string{"all", "2_and_3", "unknown"} {
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","release":{"claim_tiers":"` + value + `"}}]}`))
		if value == "unknown" {
			if err == nil {
				t.Fatal("accepted unknown claim tier setting")
			}
		} else if err != nil || cfg.Workstreams[0].Release.ClaimTiers != value {
			t.Fatal(cfg, err)
		}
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
		cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"changes_requested":false,"fix_command":"","quiet_period":"0","trust":` + trust + `,"trusted_bots":["example[bot]"],"reply_footer":"Written by an agent"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		review := cfg.Workstreams[0].Review
		if review == nil || *review.ChangesRequested || *review.Command != "" || *review.QuietSeconds != 0 || len(*review.TrustedBots) != 1 || review.ReplyFooter == nil || *review.ReplyFooter != "Written by an agent" {
			t.Fatal(review)
		}
	}
	cleared, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":{"reply_footer":""}}]}`))
	if err != nil || cleared.Workstreams[0].Review.ReplyFooter == nil || *cleared.Workstreams[0].Review.ReplyFooter != "" {
		t.Fatal(cleared, err)
	}
	for _, invalid := range []string{`{"unexpected":true}`, `{"quiet_period":"-1s"}`, `{"trust":[]}`, `{"trusted_bots":["!bad"]}`, `{"reply_footer":"a\u0000b"}`, `{"reply_footer":"<!-- x"}`, `{"reply_footer":"` + strings.Repeat("x", 1001) + `"}`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":` + invalid + `}]}`)); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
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
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","merge":{"on_behind":"ignore"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	merge := cfg.Workstreams[0].Merge
	if merge == nil || merge.OnBehind == nil || *merge.OnBehind != "ignore" || merge.OnConflict != nil {
		t.Fatal(merge)
	}
	for _, invalid := range []string{`{"unknown":true}`, `{"on_conflict":"update"}`, `{"on_red_after_approval":"ignore"}`, `{"on_behind":"always"}`} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","merge":` + invalid + `}]}`)); err == nil {
			t.Fatal(invalid)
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
