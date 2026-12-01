package instance_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/instance"
)

func TestProfileStagesAndDefaults(t *testing.T) {
	const execute = `"execute":{"command":["./run-agent","--flag"],"workstream":"example","assigned":true,
		"concurrency":2,"idle":"15s","max_idle":"1m","max_failures":4,"every":"1m","remote":true,
		"poll":"5s","open_pr":true,"pr_base":"main","draft":true}`
	const plan = `"plan":{"command":["./plan-item"]}`
	const release = `"release":{"command":["./watch-deploy"]}`
	wantExecute := instance.Dispatcher{
		Schedule: instance.Schedule{Every: "1m"}, Runner: "laptop", Stage: "execute",
		Command: []string{"./run-agent", "--flag"}, Assigned: true, Concurrency: 2,
		Idle: "15s", MaxIdle: "1m", MaxFailures: 4, Remote: true, Poll: "5s", OpenPR: true, PRBase: "main", Draft: true,
	}
	wantPlan := instance.DefaultDispatcher()
	wantPlan.Stage, wantPlan.Runner, wantPlan.Command = "plan", "laptop", []string{"./plan-item"}
	wantRelease := instance.DefaultDispatcher()
	wantRelease.Stage, wantRelease.Runner, wantRelease.Command = "release", "laptop", []string{"./watch-deploy"}
	for _, tc := range []struct {
		stages string
		want   []instance.Dispatcher
	}{
		{execute, []instance.Dispatcher{wantExecute}},
		{execute + "," + plan, []instance.Dispatcher{wantPlan, wantExecute}},
		{execute + "," + plan + "," + release, []instance.Dispatcher{wantPlan, wantExecute, wantRelease}},
	} {
		profile, err := instance.ParseProfile(strings.NewReader(`{"version":1,"runner":"laptop","stages":{` + tc.stages + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := profile.Dispatchers(); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("dispatchers = %+v, want %+v", got, tc.want)
		}
		if profile.Workstream("execute") != "example" || profile.Workstream("plan") != "" {
			t.Fatalf("unexpected stage workstreams: %+v", profile.Stages)
		}
	}
}

func TestProfileValidation(t *testing.T) {
	const plan = `"plan":{"command":["true"]}`
	file := func(stages string) string {
		return `{"version":1,"runner":"laptop","stages":{` + stages + `}}`
	}
	for _, tc := range []struct{ name, json, want string }{
		{"missing version", `{"runner":"laptop","stages":{` + plan + `}}`, "version must be 1"},
		{"future version", strings.Replace(file(plan), `"version":1`, `"version":2`, 1), "version must be 1"},
		{"unknown root field", `{"actor":"pat",` + file(plan)[1:], `unknown field "actor"`},
		{"unknown stage", file(`"review":{"command":["true"]}`), `unknown field "review"`},
		{"null stage", file(`"execute":null,` + plan), "stage execute: expected a stage object"},
		{"no stages", file(""), "at least one stage"},
		{"null stages", `{"version":1,"runner":"laptop","stages":null}`, "at least one stage"},
		{"missing stages", `{"version":1,"runner":"laptop"}`, "at least one stage"},
		{"empty runner", strings.Replace(file(plan), `"laptop"`, `""`, 1), "runner must be nonempty"},
		{"control in runner", strings.Replace(file(plan), `"laptop"`, `"lap\ntop"`, 1), "runner must be nonempty"},
		{"control in workstream", file(`"execute":{"command":["true"],"workstream":"ex\tample"}`), "stage execute: workstream"},
		{"no command", file(`"execute":{}`), "stage execute: command"},
		{"empty executable", file(`"execute":{"command":["","true"]}`), "stage execute: command"},
		{"concurrency too low", file(`"execute":{"command":["true"],"concurrency":0}`), "stage execute: concurrency"},
		{"concurrency too high", file(`"execute":{"command":["true"],"concurrency":65}`), "stage execute: concurrency"},
		{"failures not positive", file(`"execute":{"command":["true"],"max_failures":0}`), "stage execute: max-failures"},
		{"lease renewal not positive", file(`"execute":{"command":["true"],"every":"0s"}`), "stage execute: every"},
		{"open PR on plan", file(`"plan":{"command":["true"],"open_pr":true}`), "stage plan: open-pr requires stage execute"},
		{"draft without open PR", file(`"execute":{"command":["true"],"draft":true}`), "stage execute: pr-base and draft require open-pr"},
		{"poll without remote", file(`"execute":{"command":["true"],"poll":"2s"}`), "stage execute: poll"},
		{"reversed idle bounds", file(`"execute":{"command":["true"],"idle":"2m","max_idle":"1m"}`), "stage execute: idle"},
		{"trailing value", file(plan) + ` {}`, "expected exactly one JSON value"},
		{"remote on release", file(`"release":{"command":["true"],"remote":true}`), "stage release: remote is not supported for stage release"},
		{"open PR on release", file(`"release":{"command":["true"],"open_pr":true}`), "stage release: open-pr requires stage execute"},
		{"invalid release", file(`"release":{"command":["true"],"concurrency":0}`), "stage release: concurrency"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := instance.ParseProfile(strings.NewReader(tc.json)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	for _, field := range []string{"name", "runner", "stage", "actor"} {
		t.Run("unknown stage field "+field, func(t *testing.T) {
			data := file(fmt.Sprintf(`"plan":{"command":["true"],%q:"example"}`, field))
			want := fmt.Sprintf("stage plan: json: unknown field %q", field)
			if _, err := instance.ParseProfile(strings.NewReader(data)); err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}
