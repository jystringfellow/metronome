package cli_test

import (
	"bytes"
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

func newPublisherEnv(t *testing.T) (*env, *flow.Engine) {
	t.Helper()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{
		Commands: []instance.RegisteredCommand{
			{Name: "chat", Kind: "publish", Command: []string{"true"}, GitHubOwner: "example", Params: []instance.Parameter{{Name: "channel", Pattern: "[a-z]+"}}},
			{Name: "worker", Kind: "dispatch", Command: []string{"true"}},
		},
		Workstreams: []instance.Workstream{{Name: "default", Publish: []instance.Publisher{{Name: "board", Command: instance.Command{Schedule: instance.Schedule{Every: "1m"}, Command: []string{"true"}}}}}},
	}).LoopPolicy(nil)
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
	mustDispatch(t)(engine.AddCollaborator(t.Context(), "pat", "", "default", "lee"))
	service := api.NewService()
	service.Ready(engine, storage)
	return &env{t: t, http: &http.Client{Transport: handlerTransport{service}}, dir: t.TempDir()}, engine
}

func addChatPublisher(t *testing.T, engine *flow.Engine) {
	t.Helper()
	spec := flow.DefaultPublisherSpec()
	spec.Name, spec.Command, spec.Params, spec.GitHubOwner = "chat", "chat", map[string]string{"channel": "team"}, "example"
	mustDispatch(t)(engine.AddPublisher(t.Context(), "pat", "", "default", spec))
}

func storedChat(engine *flow.Engine) *flow.StoredPublisher {
	var found *flow.StoredPublisher
	engine.View(func(st *flow.State) {
		if p := st.Workstreams["default"].Publishers["chat"]; p != nil {
			copy := *p
			found = &copy
		}
	})
	return found
}

func TestPublisherCLI(t *testing.T) {
	for _, actor := range []string{"pat", "operator"} {
		t.Run(actor, func(t *testing.T) {
			env, engine := newPublisherEnv(t)
			env.ok(actor, "publisher", "add", "default", "chat", "--command", "chat", "--every", "2m", "--batch", "20", "--github-owner", "example", "--param", "channel=team")
			if p := storedChat(engine); p == nil || p.Command != "chat" || p.Every != "2m" || p.Batch != 20 || p.GitHubOwner != "example" || p.Params["channel"] != "team" || p.Paused {
				t.Fatalf("added publisher: %+v", p)
			}
			text := env.ok(actor, "publisher", "list", "default")
			if !strings.Contains(text, "NAME") || !strings.Contains(text, "chat  chat     channel=team  2m     20     example       false") {
				t.Fatalf("publisher list:\n%s", text)
			}
			env.ok(actor, "publisher", "set", "default", "chat", "--batch", "5", "--no-params")
			if p := storedChat(engine); p == nil || p.Batch != 5 || len(p.Params) != 0 || p.Every != "2m" || p.GitHubOwner != "example" {
				t.Fatalf("set publisher: %+v", p)
			}
			env.ok(actor, "publisher", "pause", "default", "chat")
			if p := storedChat(engine); p == nil || !p.Paused {
				t.Fatalf("paused publisher: %+v", p)
			}
			env.ok(actor, "publisher", "resume", "default", "chat")
			var views []flow.StoredPublisher
			if err := json.Unmarshal([]byte(env.ok(actor, "publisher", "list", "default", "--json")), &views); err != nil || len(views) != 1 || views[0].Paused || views[0].Batch != 5 {
				t.Fatalf("publisher list --json: %+v, %v", views, err)
			}
			env.ok(actor, "publisher", "remove", "default", "chat")
			if storedChat(engine) != nil {
				t.Fatal("publisher not removed")
			}
		})
	}
}

func TestPublisherCLIRefusals(t *testing.T) {
	env, engine := newPublisherEnv(t)
	addChatPublisher(t, engine)
	before := engine.LastSeq()
	for _, test := range []struct {
		actor string
		args  []string
		want  string
	}{
		{"pat", []string{"publisher", "add", "default", "other", "--command", "missing"}, "command missing is not registered"},
		{"pat", []string{"publisher", "add", "default", "other", "--command", "worker"}, "not registered for publish"},
		{"pat", []string{"publisher", "add", "default", "board", "--command", "chat"}, "a configured loop named board runs in workstream default"},
		{"pat", []string{"publisher", "add", "default", "other"}, "--command must name an operator-registered command"},
		{"pat", []string{"publisher", "add", "default", "other", "--command", "chat", "--", "sh"}, "raw commands are not accepted"},
		{"pat", []string{"publisher", "pause", "default", "board"}, "unknown publisher"},
		{"pat", []string{"publisher", "add", "default", "other", "--command", "chat", "--github-owner", "acme"}, "command chat pins github_owner example"},
	} {
		if out, code := env.run(test.actor, test.args...); code == 0 || !strings.Contains(out, test.want) {
			t.Errorf("%v: exit %d, %s", test.args, code, out)
		}
	}
	writes := [][]string{
		{"publisher", "add", "default", "other", "--command", "chat"},
		{"publisher", "set", "default", "chat", "--batch", "3"},
		{"publisher", "pause", "default", "chat"},
		{"publisher", "resume", "default", "chat"},
		{"publisher", "remove", "default", "chat"},
	}
	for _, actor := range []string{"lee", "stranger"} {
		for _, args := range writes {
			if out, code := env.run(actor, args...); code != 1 || !strings.Contains(out, "owner or operator") {
				t.Errorf("%s %v: exit %d, %s", actor, args, code, out)
			}
		}
	}
	mustDispatch(t)(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim, err := engine.ClaimPlan(t.Context(), "pat", "", "builder", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	before = engine.LastSeq()
	t.Setenv("METRONOME_TOKEN", claim.RunToken)
	for _, args := range append(writes, []string{"publisher", "list", "default"}) {
		var out bytes.Buffer
		code := cli.RunWithDeps(t.Context(), append([]string{"--server", "http://127.0.0.1"}, args...), &out, &out, env.deps())
		if code == 0 || !strings.Contains(out.String(), "a run token") || strings.Contains(out.String(), claim.RunToken) {
			t.Errorf("run token %v: exit %d, %s", args, code, out.String())
		}
	}
	if engine.LastSeq() != before {
		t.Fatal("refused publisher command wrote events")
	}
}

func TestMCPPublisherListMatchesCLI(t *testing.T) {
	env, engine := newPublisherEnv(t)
	addChatPublisher(t, engine)
	mustDispatch(t)(engine.PausePublisher(t.Context(), "pat", "", "default", "chat"))
	peer := startMCP(t, env.deps(), mcpArgs("reader")...)
	list := peer.ok("list_publishers", map[string]any{"workstream": "default"}, nil)
	cliList := env.ok("reader", "publisher", "list", "default", "--json")
	if !reflect.DeepEqual(decodeAny(t, list), decodeAny(t, cliList)) {
		t.Fatalf("list_publishers differs from the CLI:\nMCP: %s\nCLI: %s", list, cliList)
	}
	var views []flow.StoredPublisher
	if err := json.Unmarshal([]byte(list), &views); err != nil || len(views) != 1 || views[0].Command != "chat" || views[0].Params["channel"] != "team" ||
		views[0].Batch != flow.DefaultPublisherBatch || views[0].GitHubOwner != "example" || !views[0].Paused || views[0].Revision == 0 {
		t.Fatalf("list_publishers lost fields: %s", list)
	}
	peer.fails("list_publishers", map[string]any{"workstream": "bad/name"}, "invalid workstream name")
}

func TestMCPPublisherWriteGating(t *testing.T) {
	writes := []string{"add_publisher", "set_publisher", "remove_publisher", "pause_publisher", "resume_publisher"}
	for _, write := range []bool{false, true} {
		env, engine := newPublisherEnv(t)
		addChatPublisher(t, engine)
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
			if tool.Name == "list_publishers" && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
				t.Error("list_publishers is not read-only")
			}
			if slices.Contains(writes, tool.Name) && (tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
				t.Errorf("%s must advertise destructiveHint", tool.Name)
			}
			if tool.Name == "add_publisher" {
				schema, _ := json.Marshal(tool.InputSchema)
				for _, field := range []string{`"command"`, `"params"`, `"every"`, `"batch"`, `"github_owner"`, "raw command lines are not accepted", "whole-second"} {
					if !strings.Contains(string(schema), field) {
						t.Errorf("add_publisher schema missing %s: %s", field, schema)
					}
				}
			}
		}
		for _, name := range append([]string{"list_publishers"}, writes...) {
			if slices.Contains(names, name) != (write || name == "list_publishers") {
				t.Errorf("write=%t: tool %s exposed=%t", write, name, slices.Contains(names, name))
			}
		}
		if !write {
			before := engine.LastSeq()
			res, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "pause_publisher", Arguments: map[string]any{"workstream": "default", "name": "chat"}})
			if err == nil && (res == nil || !res.IsError) {
				t.Fatal("write tool callable without --write", res)
			}
			if engine.LastSeq() != before {
				t.Fatal("read-only session wrote")
			}
		}
	}
}

func TestMCPPublisherWrites(t *testing.T) {
	paused := func(engine *flow.Engine) bool {
		p := storedChat(engine)
		return p != nil && p.Paused
	}
	for _, test := range []struct {
		tool    string
		setup   func(*testing.T, *flow.Engine)
		args    map[string]any
		message []string
		check   func(*testing.T, *flow.Engine)
		status  string
	}{
		{
			tool: "add_publisher",
			args: map[string]any{"workstream": "default", "name": "chat", "command": "chat", "params": map[string]any{"channel": "team"}, "every": "2m", "batch": 20, "github_owner": "example"},
			message: []string{`add publisher "chat" in workstream "default"?`, "Registered command: chat", "Params: channel=team", "Interval (every): 2m", "Batch: 20",
				"GitHub owner: example", "Starts at the beginning of the workstream's transition stream"},
			check: func(t *testing.T, engine *flow.Engine) {
				if p := storedChat(engine); p == nil || p.Every != "2m" || p.Batch != 20 || p.GitHubOwner != "example" || p.Params["channel"] != "team" {
					t.Fatalf("added publisher: %+v", p)
				}
			},
			status: "added",
		},
		{
			tool:    "set_publisher",
			setup:   addChatPublisher,
			args:    map[string]any{"workstream": "default", "name": "chat", "batch": 7, "params": map[string]any{}},
			message: []string{`set publisher "chat" in workstream "default"?`, "Resulting publisher:", "Batch: 7", "Params: none", "GitHub owner: example", "Current revision:", "Changed: params, batch"},
			check: func(t *testing.T, engine *flow.Engine) {
				if p := storedChat(engine); p == nil || p.Batch != 7 || len(p.Params) != 0 || p.GitHubOwner != "example" {
					t.Fatalf("set publisher: %+v", p)
				}
			},
			status: "updated",
		},
		{
			tool:    "remove_publisher",
			setup:   addChatPublisher,
			args:    map[string]any{"workstream": "default", "name": "chat"},
			message: []string{`remove publisher "chat" in workstream "default"?`, "Registered command: chat", "Paused: false"},
			check: func(t *testing.T, engine *flow.Engine) {
				if storedChat(engine) != nil {
					t.Fatal("publisher not removed")
				}
			},
			status: "removed",
		},
		{
			tool:    "pause_publisher",
			setup:   addChatPublisher,
			args:    map[string]any{"workstream": "default", "name": "chat"},
			message: []string{`pause publisher "chat" in workstream "default"?`, "Paused: false"},
			check: func(t *testing.T, engine *flow.Engine) {
				if !paused(engine) {
					t.Fatal("publisher not paused")
				}
			},
			status: "paused",
		},
		{
			tool: "resume_publisher",
			setup: func(t *testing.T, engine *flow.Engine) {
				addChatPublisher(t, engine)
				mustDispatch(t)(engine.PausePublisher(t.Context(), "pat", "", "default", "chat"))
			},
			args:    map[string]any{"workstream": "default", "name": "chat"},
			message: []string{`resume publisher "chat" in workstream "default"?`, "Paused: true"},
			check: func(t *testing.T, engine *flow.Engine) {
				if paused(engine) {
					t.Fatal("publisher still paused")
				}
			},
			status: "resumed",
		},
	} {
		for _, variant := range []string{"accept", "operator", "decline", "stale", "no form", "non-owner", "collaborator"} {
			t.Run(test.tool+"/"+variant, func(t *testing.T) {
				env, engine := newPublisherEnv(t)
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
						if test.tool == "add_publisher" {
							addChatPublisher(t, engine)
						} else {
							batch := 99
							mustDispatch(t)(engine.SetPublisher(t.Context(), "pat", "", "default", "chat", flow.PublisherPatch{Batch: &batch}))
						}
					}
				}, func() *mcp.ElicitResult {
					if variant == "decline" {
						return &mcp.ElicitResult{Action: "decline"}
					}
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
				})
				actor := map[string]string{"operator": "operator", "non-owner": "sam", "collaborator": "lee"}[variant]
				if actor == "" {
					actor = "pat"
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
				case "accept", "operator":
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
					cliName := "metronome publisher " + strings.TrimSuffix(test.tool, "_publisher")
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

func TestMCPPublisherValidation(t *testing.T) {
	env, engine := newPublisherEnv(t)
	addChatPublisher(t, engine)
	var forms atomic.Int32
	peer := startMCPWith(t, env.deps(), confirmingClient(t, func(*mcp.ElicitRequest) { forms.Add(1) }, nil), mcpArgs("pat", "--write")...)
	base := func(extra map[string]any) map[string]any {
		args := map[string]any{"workstream": "default", "name": "other", "command": "chat"}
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
		{"add_publisher", base(map[string]any{"command": "true --flag"}), "raw commands are not accepted"},
		{"add_publisher", base(map[string]any{"command": ""}), "operator-registered command"},
		{"add_publisher", base(map[string]any{"every": "1500ms"}), "every must be a positive whole-second duration"},
		{"add_publisher", base(map[string]any{"batch": 0}), "batch must be 1 to 1000"},
		{"add_publisher", base(map[string]any{"name": "chat"}), "already exists"},
		{"add_publisher", base(map[string]any{"workstream": "missing"}), "unknown workstream"},
		{"set_publisher", map[string]any{"workstream": "default", "name": "chat", "command": "./run agent"}, "raw commands are not accepted"},
		{"set_publisher", map[string]any{"workstream": "default", "name": "board"}, "unknown publisher"},
		{"remove_publisher", map[string]any{"workstream": "default", "name": "missing"}, "unknown publisher"},
		{"pause_publisher", map[string]any{"workstream": "default", "name": "board"}, "unknown publisher"},
	} {
		peer.fails(test.tool, test.args, test.want)
	}
	if forms.Load() != 0 || engine.LastSeq() != before {
		t.Fatalf("invalid input opened %d forms or wrote", forms.Load())
	}
	peer.fails("add_publisher", base(map[string]any{"command": "worker"}), "not registered for publish")
	peer.fails("add_publisher", base(map[string]any{"command": "unknown"}), "not registered")
	peer.fails("add_publisher", base(map[string]any{"name": "board"}), "a configured loop named board")
	if engine.LastSeq() != before {
		t.Fatal("refused publisher was stored")
	}
}

func TestMCPPublisherRunTokenRefused(t *testing.T) {
	env, engine := newPublisherEnv(t)
	addChatPublisher(t, engine)
	mustDispatch(t)(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim, err := engine.ClaimPlan(t.Context(), "pat", "", "builder", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_TOKEN", claim.RunToken)
	before := engine.LastSeq()
	peer := startMCP(t, env.deps(), "--server", "http://127.0.0.1", "mcp")
	text := peer.fails("list_publishers", map[string]any{"workstream": "default"}, "a run token can only report, ask, submit, propose, drop or read its own run")
	if strings.Contains(text, claim.RunToken) {
		t.Fatal("run token echoed")
	}
	for _, tool := range []string{"add_publisher", "pause_publisher", "remove_publisher"} {
		res, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"workstream": "default", "name": "chat", "command": "chat"}})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("run-token session reached %s", tool)
		}
	}
	if engine.LastSeq() != before {
		t.Fatal("run token wrote")
	}
}
