package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newDispatcherEnv(t *testing.T) (*env, *flow.Engine) {
	t.Helper()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "worker", Kind: "dispatch", Command: []string{"true"}, Params: []instance.Parameter{{Name: "target", Pattern: "[a-z]+"}}},
		{Name: "backlog", Kind: "intake", Command: []string{"true"}},
	}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	config.Loops = registry
	storage := store.NewMemory()
	engine, err := flow.NewEngine(t.Context(), config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustDispatch(t)(engine.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"pat"}}))
	service := api.NewService()
	service.Ready(engine, storage)
	return &env{t: t, http: &http.Client{Transport: handlerTransport{service}}, dir: t.TempDir()}, engine
}

func addBuildDispatcher(t *testing.T, engine *flow.Engine) {
	t.Helper()
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Params = "build", "worker", "builder", map[string]string{"target": "app"}
	spec.Remote, spec.Poll, spec.OpenPR, spec.PRBase, spec.Draft = true, "30s", true, "stable", true
	mustDispatch(t)(engine.AddDispatcher(t.Context(), "pat", "", "default", spec))
}

func decodeAny(t *testing.T, data string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(data), &value); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	return value
}

func confirmingClient(t *testing.T, check func(*mcp.ElicitRequest), reply func() *mcp.ElicitResult) mcpClientOptions {
	return mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}, elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if check != nil {
			check(req)
		}
		if reply != nil {
			return reply(), nil
		}
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}}
}

func TestMCPDispatcherReadsMatchCLI(t *testing.T) {
	env, engine := newDispatcherEnv(t)
	addBuildDispatcher(t, engine)
	mustDispatch(t)(engine.PauseDispatcher(t.Context(), "pat", "", "default", "build"))
	peer := startMCP(t, env.deps(), mcpArgs("reader")...)

	list := peer.ok("list_dispatchers", map[string]any{"workstream": "default"}, nil)
	cliList := env.ok("reader", "dispatcher", "list", "default", "--json")
	if !reflect.DeepEqual(decodeAny(t, list), decodeAny(t, cliList)) {
		t.Fatalf("list_dispatchers differs from the CLI:\nMCP: %s\nCLI: %s", list, cliList)
	}
	var views []api.DispatcherView
	if err := json.Unmarshal([]byte(list), &views); err != nil || len(views) != 1 {
		t.Fatal(list, err)
	}
	view := views[0]
	if view.Stage != "execute" || view.Command != "worker" || view.Runner != "builder" || view.Params["target"] != "app" ||
		view.Concurrency != 1 || view.Idle != "30s" || view.MaxIdle != "5m" || view.MaxFailures != 3 || !view.Remote ||
		view.Poll != "30s" || !view.OpenPR || view.PRBase != "stable" || !view.Draft || !view.Paused || view.Revision == 0 {
		t.Fatalf("list_dispatchers lost fields: %s", list)
	}

	status := peer.ok("dispatcher_status", map[string]any{"workstream": "default", "name": "build"}, nil)
	cliStatus := env.ok("reader", "dispatcher", "status", "default", "build", "--json")
	if !reflect.DeepEqual(decodeAny(t, status), decodeAny(t, cliStatus)) {
		t.Fatalf("dispatcher_status differs from the CLI:\nMCP: %s\nCLI: %s", status, cliStatus)
	}
	for _, field := range []string{`"paused":true`, `"open_runs":0`, `"drained":true`} {
		if !strings.Contains(status, field) {
			t.Fatalf("dispatcher_status missing %s: %s", field, status)
		}
	}
	peer.fails("dispatcher_status", map[string]any{"workstream": "default", "name": "missing"}, "unknown dispatcher")
	peer.fails("list_dispatchers", map[string]any{"workstream": "bad/name"}, "invalid workstream name")
}

func TestMCPDispatcherReadsRedactSecrets(t *testing.T) {
	const secret = "opaque-example-dispatcher-credential"
	t.Setenv("METRONOME_EXAMPLE_TOKEN", secret)
	env, engine := newDispatcherEnv(t)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "builder-"+secret
	mustDispatch(t)(engine.AddDispatcher(t.Context(), "pat", "", "default", spec))
	peer := startMCP(t, env.deps(), mcpArgs("reader")...)
	if list := peer.ok("list_dispatchers", map[string]any{"workstream": "default"}, nil); strings.Contains(list, secret) || !strings.Contains(list, "[redacted]") {
		t.Fatalf("secret not redacted: %s", list)
	}
}

func TestMCPDispatcherWriteGating(t *testing.T) {
	writes := []string{"add_dispatcher", "set_dispatcher", "remove_dispatcher", "pause_dispatcher", "resume_dispatcher"}
	for _, write := range []bool{false, true} {
		env, engine := newDispatcherEnv(t)
		addBuildDispatcher(t, engine)
		args := mcpArgs("pat")
		if write {
			args = mcpArgs("pat", "--write")
		}
		peer := startMCP(t, env.deps(), args...)
		result, err := peer.session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
			if (tool.Name == "list_dispatchers" || tool.Name == "dispatcher_status") && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
				t.Errorf("%s is not read-only", tool.Name)
			}
			if slices.Contains(writes, tool.Name) && (tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
				t.Errorf("%s must advertise destructiveHint", tool.Name)
			}
			if tool.Name == "add_dispatcher" {
				schema, _ := json.Marshal(tool.InputSchema)
				for _, field := range []string{`"command"`, `"runner"`, `"stage"`, `"params"`, `"every"`, `"poll"`, `"idle"`, `"max_idle"`, `"max_failures"`, `"concurrency"`, `"open_pr"`, `"pr_base"`, `"draft"`, `"link_template"`, `"assigned"`, `"remote"`, "raw command lines are not accepted", "whole-second"} {
					if !strings.Contains(string(schema), field) {
						t.Errorf("add_dispatcher schema missing %s: %s", field, schema)
					}
				}
			}
		}
		for _, name := range append([]string{"list_dispatchers", "dispatcher_status"}, writes...) {
			if slices.Contains(names, name) != (write || !slices.Contains(writes, name)) {
				t.Errorf("write=%t: tool %s exposed=%t", write, name, slices.Contains(names, name))
			}
		}
		if !write {
			before := engine.LastSeq()
			res, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "pause_dispatcher", Arguments: map[string]any{"workstream": "default", "name": "build"}})
			if err == nil && (res == nil || !res.IsError) {
				t.Fatal("write tool callable without --write", res)
			}
			if engine.LastSeq() != before {
				t.Fatal("read-only session wrote")
			}
		}
	}
}

type dispatcherWriteCase struct {
	tool    string
	setup   func(*testing.T, *flow.Engine)
	args    map[string]any
	message []string
	check   func(*testing.T, *flow.Engine)
	status  string
}

func dispatcherWriteCases() []dispatcherWriteCase {
	stored := func(t *testing.T, engine *flow.Engine) *flow.StoredDispatcher {
		t.Helper()
		var found *flow.StoredDispatcher
		engine.View(func(st *flow.State) {
			if d := st.Workstreams["default"].Dispatchers["build"]; d != nil {
				copy := *d
				found = &copy
			}
		})
		return found
	}
	paused := func(t *testing.T, engine *flow.Engine) bool {
		var value bool
		engine.View(func(st *flow.State) { value = st.Workstreams["default"].Paused["build"] })
		return value
	}
	return []dispatcherWriteCase{
		{
			tool: "add_dispatcher",
			args: map[string]any{"workstream": "default", "name": "build", "command": "worker", "runner": "planner", "stage": "plan",
				"params": map[string]any{"target": "app"}, "every": "2m", "concurrency": 2, "idle": "10s", "max_idle": "1m", "max_failures": 4,
				"remote": true, "poll": "15s"},
			message: []string{`add dispatcher "build" in workstream "default"?`, "Stage: plan", "Registered command: worker", "Runner: planner",
				"Params: target=app", "Concurrency: 2", "Lease interval (every): 2m", "Idle: 10s, max idle: 1m", "Max failures: 4",
				"Remote: true, poll: 15s", "Open PR: false"},
			check: func(t *testing.T, engine *flow.Engine) {
				d := stored(t, engine)
				if d == nil || d.Stage != "plan" || d.Runner != "planner" || d.Params["target"] != "app" || d.Concurrency != 2 || d.Every != "2m" ||
					d.Idle != "10s" || d.MaxIdle != "1m" || d.MaxFailures != 4 || !d.Remote || d.Poll != "15s" {
					t.Fatalf("added dispatcher: %+v", d)
				}
			},
			status: "added",
		},
		{
			tool:  "set_dispatcher",
			setup: addBuildDispatcher,
			args:  map[string]any{"workstream": "default", "name": "build", "concurrency": 3, "params": map[string]any{}},
			message: []string{`set dispatcher "build" in workstream "default"?`, "Resulting dispatcher:", "Concurrency: 3", "Params: none",
				"Runner: builder", "Open PR: true, PR base: stable, draft: true", "Current revision:", "Changed: params, concurrency"},
			check: func(t *testing.T, engine *flow.Engine) {
				d := stored(t, engine)
				if d == nil || d.Concurrency != 3 || len(d.Params) != 0 || d.Runner != "builder" || !d.OpenPR || d.PRBase != "stable" {
					t.Fatalf("set dispatcher: %+v", d)
				}
			},
			status: "updated",
		},
		{
			tool:    "remove_dispatcher",
			setup:   addBuildDispatcher,
			args:    map[string]any{"workstream": "default", "name": "build"},
			message: []string{`remove dispatcher "build" in workstream "default"?`, "Runner: builder", "Registered command: worker", "Current revision:", "Paused: false"},
			check: func(t *testing.T, engine *flow.Engine) {
				if stored(t, engine) != nil {
					t.Fatal("dispatcher not removed")
				}
			},
			status: "removed",
		},
		{
			tool:    "pause_dispatcher",
			setup:   addBuildDispatcher,
			args:    map[string]any{"workstream": "default", "name": "build"},
			message: []string{`pause dispatcher "build" in workstream "default"?`, "Runner: builder", "Stage: execute", "Paused: false"},
			check: func(t *testing.T, engine *flow.Engine) {
				if !paused(t, engine) {
					t.Fatal("dispatcher not paused")
				}
			},
			status: "paused",
		},
		{
			tool: "resume_dispatcher",
			setup: func(t *testing.T, engine *flow.Engine) {
				addBuildDispatcher(t, engine)
				mustDispatch(t)(engine.PauseDispatcher(t.Context(), "pat", "", "default", "build"))
			},
			args:    map[string]any{"workstream": "default", "name": "build"},
			message: []string{`resume dispatcher "build" in workstream "default"?`, "Runner: builder", "Paused: true"},
			check: func(t *testing.T, engine *flow.Engine) {
				if paused(t, engine) {
					t.Fatal("dispatcher still paused")
				}
			},
			status: "resumed",
		},
	}
}

func TestMCPDispatcherWrites(t *testing.T) {
	for _, test := range dispatcherWriteCases() {
		for _, variant := range []string{"accept", "decline", "stale", "no form", "non-owner", "collaborator"} {
			t.Run(test.tool+"/"+variant, func(t *testing.T) {
				env, engine := newDispatcherEnv(t)
				if test.setup != nil {
					test.setup(t, engine)
				}
				var forms, posts atomic.Int32
				transport := env.http.Transport
				env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost {
						posts.Add(1)
					}
					return transport.RoundTrip(req)
				})
				options := confirmingClient(t, func(req *mcp.ElicitRequest) {
					forms.Add(1)
					for _, part := range test.message {
						if !strings.Contains(req.Params.Message, part) {
							t.Errorf("confirmation missing %q:\n%s", part, req.Params.Message)
						}
					}
					if variant == "stale" {
						if test.tool == "add_dispatcher" {
							spec := flow.DefaultDispatcherSpec()
							spec.Name, spec.Command, spec.Runner = "build", "worker", "other"
							mustDispatch(t)(engine.AddDispatcher(t.Context(), "pat", "", "default", spec))
						} else {
							runner := "changed"
							mustDispatch(t)(engine.SetDispatcher(t.Context(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: &runner}))
						}
					}
				}, func() *mcp.ElicitResult {
					if variant == "decline" {
						return &mcp.ElicitResult{Action: "decline"}
					}
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
				})
				actor := "pat"
				if variant == "non-owner" || variant == "collaborator" {
					actor = "sam"
				}
				if variant == "collaborator" {
					mustDispatch(t)(engine.AddCollaborator(t.Context(), "pat", "", "default", actor))
				}
				if variant == "no form" {
					options = mcpClientOptions{}
				}
				peer := startMCPWith(t, env.deps(), options, mcpArgs(actor, "--write")...)
				before := engine.LastSeq()
				result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool, Arguments: test.args})
				if err != nil {
					t.Fatal(err)
				}
				text := ""
				if len(result.Content) == 1 {
					text = result.Content[0].(*mcp.TextContent).Text
				}
				switch variant {
				case "accept":
					output, _ := result.StructuredContent.(map[string]any)
					if result.IsError || forms.Load() != 1 || posts.Load() != 1 || output["changed"] != true || output["status"] != test.status {
						t.Fatalf("accept: %s (forms %d, posts %d)", text, forms.Load(), posts.Load())
					}
					test.check(t, engine)
				case "decline":
					if result.IsError || !strings.Contains(text, "declined") || posts.Load() != 0 || engine.LastSeq() != before {
						t.Fatalf("decline: %s", text)
					}
				case "stale":
					assertToolError(t, result, err, "conflict", 409)
					if posts.Load() != 0 || engine.LastSeq() != before+1 {
						t.Fatalf("stale confirmation wrote: %s (posts %d)", text, posts.Load())
					}
				case "no form":
					cliName := "metronome dispatcher " + strings.TrimSuffix(test.tool, "_dispatcher")
					if !result.IsError || !strings.Contains(text, cliName) || posts.Load() != 0 || engine.LastSeq() != before {
						t.Fatalf("no form: %s", text)
					}
				case "non-owner", "collaborator":
					assertToolError(t, result, err, "forbidden", 403)
					if !strings.Contains(text, "owner or operator") || engine.LastSeq() != before {
						t.Fatalf("non-owner: %s", text)
					}
				}
			})
		}
	}
}

func TestMCPDispatcherOperatorWrites(t *testing.T) {
	env, engine := newDispatcherEnv(t)
	addBuildDispatcher(t, engine)
	peer := startMCPWith(t, env.deps(), confirmingClient(t, nil, nil), mcpArgs("operator", "--write")...)
	var output map[string]any
	peer.ok("pause_dispatcher", map[string]any{"workstream": "default", "name": "build"}, &output)
	status, _ := output["dispatcher_status"].(map[string]any)
	if output["status"] != "paused" || status["paused"] != true || status["drained"] != true {
		t.Fatal(output)
	}
}

func TestMCPDispatcherValidation(t *testing.T) {
	env, engine := newDispatcherEnv(t)
	addBuildDispatcher(t, engine)
	var forms atomic.Int32
	peer := startMCPWith(t, env.deps(), confirmingClient(t, func(*mcp.ElicitRequest) { forms.Add(1) }, nil), mcpArgs("pat", "--write")...)
	base := func(extra map[string]any) map[string]any {
		args := map[string]any{"workstream": "default", "name": "deploy", "command": "worker", "runner": "builder"}
		for key, value := range extra {
			args[key] = value
		}
		return args
	}
	before := engine.LastSeq()
	for _, test := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"add_dispatcher", base(map[string]any{"command": "true --flag"}), "raw commands are not accepted"},
		{"add_dispatcher", base(map[string]any{"command": ""}), "operator-registered command"},
		{"add_dispatcher", base(map[string]any{"stage": "deploy"}), "stage must be execute, plan or release"},
		{"add_dispatcher", base(map[string]any{"every": "1500ms"}), "every must be a positive whole-second duration"},
		{"add_dispatcher", base(map[string]any{"remote": true, "poll": "500ms"}), "poll must be a positive whole-second duration"},
		{"add_dispatcher", base(map[string]any{"idle": "0s"}), "idle must be a positive whole-second duration"},
		{"add_dispatcher", base(map[string]any{"max_idle": "soon"}), "max_idle must be a positive whole-second duration"},
		{"add_dispatcher", base(map[string]any{"stage": "plan", "open_pr": true}), "open-pr requires stage execute"},
		{"add_dispatcher", base(map[string]any{"concurrency": 65}), "concurrency must be 1 to 64"},
		{"add_dispatcher", base(map[string]any{"runner": " "}), "runner must be nonempty"},
		{"add_dispatcher", base(map[string]any{"name": "build"}), "already exists"},
		{"set_dispatcher", map[string]any{"workstream": "default", "name": "build", "command": "./run agent"}, "raw commands are not accepted"},
		{"set_dispatcher", map[string]any{"workstream": "default", "name": "build", "poll": "2.5s"}, "whole-second"},
		{"set_dispatcher", map[string]any{"workstream": "default", "name": "missing"}, "unknown dispatcher"},
		{"remove_dispatcher", map[string]any{"workstream": "default", "name": "missing"}, "unknown dispatcher"},
		{"pause_dispatcher", map[string]any{"workstream": "default", "name": "missing"}, "unknown dispatcher"},
		{"add_dispatcher", base(map[string]any{"workstream": "missing"}), "unknown workstream"},
	} {
		peer.fails(test.tool, test.args, test.want)
	}
	if forms.Load() != 0 || engine.LastSeq() != before {
		t.Fatalf("invalid input opened %d forms or wrote", forms.Load())
	}
	res, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "add_dispatcher", Arguments: base(map[string]any{"command": []string{"sh", "-c", "true"}})})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("raw command argv accepted", res)
	}
	peer.fails("add_dispatcher", base(map[string]any{"command": "backlog"}), "not registered for dispatch")
	peer.fails("add_dispatcher", base(map[string]any{"command": "unknown"}), "not registered")
	if engine.LastSeq() != before {
		t.Fatal("unregistered command was stored")
	}
}

func TestMCPDispatcherRunTokenRefused(t *testing.T) {
	env, engine := newDispatcherEnv(t)
	addBuildDispatcher(t, engine)
	mustDispatch(t)(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim, err := engine.ClaimPlan(t.Context(), "pat", "", "builder", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_TOKEN", claim.RunToken)
	before := engine.LastSeq()

	var out, diagnostics bytes.Buffer
	deps := env.deps()
	deps.Stdin = strings.NewReader("")
	if code := cli.RunWithDeps(t.Context(), []string{"--server", "http://127.0.0.1", "mcp", "--write"}, &out, &diagnostics, deps); code != 2 || out.Len() != 0 || !strings.Contains(diagnostics.String(), "run token") {
		t.Fatalf("mcp --write with a run token: exit %d, %s", code, diagnostics.String())
	}

	peer := startMCP(t, env.deps(), "--server", "http://127.0.0.1", "mcp")
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"list_dispatchers", map[string]any{"workstream": "default"}},
		{"dispatcher_status", map[string]any{"workstream": "default", "name": "build"}},
	} {
		text := peer.fails(call.tool, call.args, "a run token can only report, ask, submit, propose, drop or read its own run")
		if strings.Contains(text, claim.RunToken) {
			t.Fatal("run token echoed")
		}
	}
	res, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "add_dispatcher", Arguments: map[string]any{"workstream": "default", "name": "deploy", "command": "worker", "runner": "builder"}})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("run-token session reached a dispatcher write", res)
	}
	if engine.LastSeq() != before {
		t.Fatal("run token wrote")
	}
}

func mustDispatch(t *testing.T) func(flow.Result, error) {
	return func(result flow.Result, err error) {
		t.Helper()
		mustWrite(t, result, err)
	}
}

func TestMCPDispatcherSetDuringPendingDrain(t *testing.T) {
	for _, variant := range []string{"accept", "pending changed", "tuning changed"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newDispatcherEnv(t)
			addBuildDispatcher(t, engine)
			must := mustDispatch(t)
			must(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Build", Repo: "acme/app"}}}}))
			must(engine.StartPlan(t.Context(), "pat", "", "default", "I1"))
			must(engine.ApprovePlan(t.Context(), "pat", "", "I1", new(1)))
			var revision int64
			engine.View(func(s *flow.State) { revision = s.Workstreams["default"].Dispatchers["build"].Revision })
			hosted := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: revision})
			must(engine.Claim(hosted, "pat", "", "builder", "default", "I1.1"))
			must(engine.SetDispatcher(t.Context(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("desired")}))
			var posts atomic.Int32
			transport := env.http.Transport
			env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					posts.Add(1)
				}
				return transport.RoundTrip(req)
			})
			options := confirmingClient(t, func(req *mcp.ElicitRequest) {
				for _, part := range []string{"Runner: desired", "Concurrency: 2"} {
					if !strings.Contains(req.Params.Message, part) {
						t.Errorf("confirmation missing %q: %s", part, req.Params.Message)
					}
				}
				switch variant {
				case "pending changed":
					must(engine.SetDispatcher(t.Context(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("later")}))
				case "tuning changed":
					must(engine.SetDispatcher(t.Context(), "pat", "", "default", "build", flow.DispatcherPatch{Concurrency: new(3)}))
				}
			}, nil)
			peer := startMCPWith(t, env.deps(), options, mcpArgs("pat", "--write")...)
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "set_dispatcher", Arguments: map[string]any{"workstream": "default", "name": "build", "concurrency": 2}})
			if variant != "accept" {
				assertToolError(t, result, err, "conflict", 409)
				if posts.Load() != 0 {
					t.Fatal("stale confirmation posted")
				}
				return
			}
			if err != nil || result.IsError {
				t.Fatalf("set failed: %+v, %v", result, err)
			}
			output, _ := result.StructuredContent.(map[string]any)
			raw, _ := json.Marshal(output["dispatcher_change"])
			var change flow.DispatcherChange
			if err := json.Unmarshal(raw, &change); err != nil || change.Outcome != "pending" || len(change.PendingRuns) != 1 || len(change.AffectedRuns) != 1 {
				t.Fatalf("outcome missing: %s, %v", raw, err)
			}
			engine.View(func(s *flow.State) {
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Pending == nil || d.Pending.Spec.Runner != "desired" || d.Pending.Spec.Concurrency != 2 || d.Runner != "builder" || d.Revision != revision {
					t.Fatalf("pending set reverted active fields: %+v", d)
				}
			})
		})
	}
}
