package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDispatcherAssignedOutcomeMatchesAcrossSurfaces(t *testing.T) {
	for _, test := range []struct {
		name        string
		from, to    bool
		outcome     string
		event       string
		pendingRuns []string
	}{
		{name: "loosen", from: true, to: false, outcome: "applied_in_place", event: flow.EvDispatcherTuned, pendingRuns: []string{}},
		{name: "tighten", from: false, to: true, outcome: "pending", event: flow.EvDispatcherUpdatePending, pendingRuns: []string{"R1"}},
	} {
		for _, surface := range []string{"cli", "http", "mcp"} {
			t.Run(test.name+"/"+surface, func(t *testing.T) {
				env, engine := newDispatcherEnv(t)
				must := mustDispatch(t)
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner, spec.Remote, spec.Poll, spec.Assigned = "build", "worker", "builder", true, "30s", test.from
				added := engine.LastSeq() + 1
				must(engine.AddDispatcher(t.Context(), "pat", "", "default", spec))
				must(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Build", Repo: "acme/app"}}}}))
				must(engine.StartPlan(t.Context(), "pat", "", "default", "I1"))
				must(engine.ApprovePlan(t.Context(), "pat", "", "I1", new(1)))
				hosted := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added})
				must(engine.Claim(hosted, "pat", "", "builder", "default", "I1.1"))

				var change *flow.DispatcherChange
				switch surface {
				case "cli":
					flag := "--assigned=false"
					if test.to {
						flag = "--assigned"
					}
					out, errOut, code := env.runOutput("pat", "dispatcher", "set", "default", "build", flag, "--json")
					var result flow.Result
					if code != 0 || json.Unmarshal([]byte(out), &result) != nil {
						t.Fatalf("exit %d: %s%s", code, out, errOut)
					}
					change = result.Dispatcher
				case "http":
					client := api.Client{BaseURL: "http://metronome.test", Actor: "pat", HTTP: env.http}
					var result flow.Result
					if err := client.Post(t.Context(), "/v1/workstreams/default/dispatchers/build", "", flow.DispatcherPatch{Assigned: new(test.to)}, &result); err != nil {
						t.Fatal(err)
					}
					change = result.Dispatcher
				case "mcp":
					peer := startMCPWith(t, env.deps(), confirmingClient(t, nil, nil), mcpArgs("pat", "--write")...)
					result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "set_dispatcher", Arguments: map[string]any{"workstream": "default", "name": "build", "assigned": test.to}})
					if err != nil || result.IsError {
						t.Fatalf("set_dispatcher: %+v, %v", result, err)
					}
					output, _ := result.StructuredContent.(map[string]any)
					raw, _ := json.Marshal(output["dispatcher_change"])
					if err := json.Unmarshal(raw, &change); err != nil {
						t.Fatal(err)
					}
				}
				want := &flow.DispatcherChange{Workstream: "default", Name: "build", Outcome: test.outcome, AffectedRuns: []string{"R1"}, CancelledRuns: []string{}, PendingRuns: test.pendingRuns}
				if !reflect.DeepEqual(change, want) {
					t.Fatalf("change = %+v, want %+v", change, want)
				}
				if last := engine.EventsAfter(engine.LastSeq()-1, 1); len(last) != 1 || last[0].Type != test.event {
					t.Fatalf("last event = %+v, want %s", last, test.event)
				}
				engine.View(func(s *flow.State) {
					d := s.Workstreams["default"].Dispatchers["build"]
					applied := d.Pending == nil && d.Assigned == test.to
					pending := d.Pending != nil && d.Pending.Spec.Assigned == test.to && d.Assigned == test.from
					if d.Revision != added || (test.outcome == "applied_in_place") != applied || (test.outcome == "pending") != pending {
						t.Fatalf("dispatcher = %+v", d)
					}
				})
			})
		}
	}
}

func TestServeStoredDispatcherClaimsUnassignedWorkAfterAssignedLoosening(t *testing.T) {
	dir := t.TempDir()
	data := remoteRestartConfig(dir, "stored", "5ms", "true", 1, []string{"sh", "-ec", `echo running`})
	client, logs, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	var items []flow.BacklogItem
	for _, ref := range []string{"ACME-1", "ACME-2", "ACME-3"} {
		items = append(items, flow.BacklogItem{Ref: ref, Title: "Example", Owner: "owner", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}})
	}
	post := func(path string, body any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	ready := func(item string) {
		t.Helper()
		post("/v1/plan/start", api.PlanStartRequest{ItemID: item})
		post("/v1/items/"+item+"/plan/approve", api.ApproveRequest{})
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: items})
	post("/v1/items/I1/assign", api.AssignRequest{Runner: "builder"})
	ready("I1")
	ready("I2")
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "build", "--command", "worker", "--runner", "builder", "--assigned", "--concurrency", "3", "--remote", "--poll", "5ms", "--idle", "5ms", "--max-idle", "10ms")
	submitted := func() []string {
		raw, _ := os.ReadFile(filepath.Join(dir, "submits"))
		return strings.Fields(string(raw))
	}
	waitFor(t, func() bool { return len(submitted()) == 1 })
	if got := remoteRestartRun(t, client, "R1"); got.SliceID != "I1.1" {
		t.Fatalf("assigned-only dispatcher claimed %+v", got)
	}
	waitFor(t, func() bool { return strings.Contains(logs.String(), "no work") })
	if len(submitted()) != 1 {
		t.Fatalf("assigned-only dispatcher claimed unassigned work: %v", submitted())
	}
	var defs []api.DispatcherView
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil {
		t.Fatal(err)
	}
	revision := defs[0].Revision
	before := remoteRestartRun(t, client, "R1")
	if out := runLoopCLI(t, client, 0, "dispatcher", "set", "default", "build", "--assigned=false"); !strings.Contains(out, "applied_in_place; affected runs: R1;") {
		t.Fatalf("set output = %q", out)
	}
	waitFor(t, func() bool { return len(submitted()) == 2 })
	if got := remoteRestartRun(t, client, "R2"); got.SliceID != "I2.1" {
		t.Fatalf("loosened dispatcher claimed %+v", got)
	}
	post("/v1/items/I3/assign", api.AssignRequest{Runner: "builder"})
	ready("I3")
	waitFor(t, func() bool { return len(submitted()) == 3 })
	if got := remoteRestartRun(t, client, "R3"); got.SliceID != "I3.1" {
		t.Fatalf("loosened dispatcher claimed %+v", got)
	}
	if got := remoteRestartRun(t, client, "R1"); got.Closed || got.LeaseUntil.Before(before.LeaseUntil) || got.SliceID != before.SliceID {
		t.Fatalf("held run changed: %+v", got)
	}
	if err := client.Get(t.Context(), "/v1/workstreams/default/dispatchers", &defs); err != nil || defs[0].Revision != revision || defs[0].Assigned || defs[0].Pending != nil {
		t.Fatalf("definition restarted: %+v, %v", defs, err)
	}
}
