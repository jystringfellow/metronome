package cli_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPCollaborators(t *testing.T) {
	for _, action := range []string{"add", "remove"} {
		for _, variant := range []string{"accept", "no change", "decline", "cancel", "no form", "URL only", "false", "collaborator drift", "owner drift", "actor drift", "archived", "missing"} {
			t.Run(action+"/"+variant, func(t *testing.T) {
				env, eng := newWriteEnv(t)
				must := func(_ flow.Result, err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
				if action == "remove" && variant != "no change" || action == "add" && variant == "no change" {
					must(eng.AddCollaborator(t.Context(), "pat", "", "team", "sam"))
				}
				var posts atomic.Int32
				var changedActor atomic.Bool
				transport := env.http.Transport
				env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if changedActor.Load() && req.URL.Path == "/v1/whoami" {
						req.Header.Set("X-Metronome-Actor", "lee")
					}
					if req.Method == "POST" {
						posts.Add(1)
					}
					return transport.RoundTrip(req)
				})
				options := mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}, elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					for _, part := range []string{action, `"sam"`, `"team"`, "Active collaborators:", "Owners:", "Active collaborators can contribute and act as item drivers"} {
						if !strings.Contains(req.Params.Message, part) {
							t.Errorf("form missing %s: %s", part, req.Params.Message)
						}
					}
					switch variant {
					case "decline", "cancel":
						return &mcp.ElicitResult{Action: variant}, nil
					case "collaborator drift":
						must(eng.AddCollaborator(t.Context(), "pat", "", "team", "lee"))
					case "actor drift":
						changedActor.Store(true)
					case "owner drift":
						must(eng.AddOwner(t.Context(), "pat", "", "team", "lee"))
					case "archived":
						must(eng.ArchiveWorkstream(t.Context(), "operator", "", "team"))
					}
					confirmed := any(true)
					if variant == "false" {
						confirmed = false
					}
					if variant == "string" {
						confirmed = "true"
					}
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": confirmed}}, nil
				}}
				if variant == "no form" {
					options.caps = nil
					options.elicit = nil
				}
				if variant == "URL only" {
					options.caps.Elicitation.URL = &mcp.URLElicitationCapabilities{}
				}
				before := eng.LastSeq()
				peer := startMCPWith(t, env.deps(), options, mcpArgs("pat", "--write")...)
				args := map[string]any{"workstream": "team", "actor": "sam"}
				if variant == "missing" {
					args["workstream"] = "missing"
				}
				result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: action + "_collaborator", Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				switch variant {
				case "accept", "no change":
					output, _ := result.StructuredContent.(map[string]any)
					if result.IsError || posts.Load() != 1 || output["changed"] != (variant == "accept") {
						t.Fatal(result, posts.Load())
					}
					if variant == "accept" && output["status"] != "collaborator_"+map[string]string{"add": "added", "remove": "removed"}[action] {
						t.Fatal(output)
					}
					peer.ok("list_collaborators", map[string]any{"workstream": "team"}, nil)
				default:
					if posts.Load() != 0 {
						t.Fatal("consent failure posted")
					}
					drift := variant == "collaborator drift" || variant == "owner drift" || variant == "archived"
					if variant == "actor drift" {
						assertToolError(t, result, err, "invalid_confirmation", 400)
					}
					if drift {
						assertToolError(t, result, err, "conflict", 409)
					} else if eng.LastSeq() != before {
						t.Fatal("refusal wrote events")
					}
					if variant != "decline" && variant != "cancel" && !result.IsError {
						t.Fatal("accepted refusal", result)
					}
				}
			})
		}
	}
}

func TestMCPCollaboratorNonce(t *testing.T) {
	for _, action := range []string{"add", "remove"} {
		for _, variant := range []string{"unknown", "no state", "reused", "changed args", "changed tool", "missing", "false", "string"} {
			t.Run(action+"/"+variant, func(t *testing.T) {
				env, eng := newWriteEnv(t)
				if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}); err != nil {
					t.Fatal(err)
				}
				peer := startMCPWith(t, env.deps(), mcpClientOptions{disableMRTR: true, caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}}, mcpArgs("pat", "--write")...)
				before := eng.LastSeq()
				params := &mcp.CallToolParams{Name: action + "_collaborator", Arguments: map[string]any{"workstream": "team", "actor": "sam"}}
				first, err := peer.session.CallTool(t.Context(), params)
				if err != nil || first.IsError || first.RequestState == "" || first.InputRequests["confirm"] == nil {
					t.Fatal(first, err)
				}
				params.RequestState = first.RequestState
				response := &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
				params.InputResponses = mcp.InputResponseMap{"confirm": response}
				switch variant {
				case "unknown":
					params.RequestState = "unknown"
				case "no state":
					params.RequestState = ""
				case "reused":
					response.Action = "decline"
					result, err := peer.session.CallTool(t.Context(), params)
					if err != nil || result.IsError {
						t.Fatal(result, err)
					}
					response.Action = "accept"
				case "changed args":
					params.Arguments = map[string]any{"workstream": "team", "actor": "lee"}
				case "changed tool":
					if action == "add" {
						params.Name = "remove_collaborator"
					} else {
						params.Name = "add_collaborator"
					}
				case "missing":
					response.Content = nil
				case "false":
					response.Content["confirm"] = false
				case "string":
					response.Content["confirm"] = "true"
				}
				result, err := peer.session.CallTool(t.Context(), params)
				assertToolError(t, result, err, "invalid_confirmation", 400)
				if eng.LastSeq() != before {
					t.Fatal("invalid nonce wrote events")
				}
			})
		}
	}
}

func TestMCPCollaboratorRemovalAfterCollision(t *testing.T) {
	env, eng := newWriteEnv(t)
	for _, op := range []func() (flow.Result, error){func() (flow.Result, error) {
		return eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{})
	}, func() (flow.Result, error) { return eng.AddCollaborator(t.Context(), "pat", "", "team", "sam") }, func() (flow.Result, error) { return eng.SetRunAs(t.Context(), "pat", "", "team", "sam") }} {
		if _, err := op(); err != nil {
			t.Fatal(err)
		}
	}
	peer := startMCPWith(t, env.deps(), mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}, elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}}, mcpArgs("pat", "--write")...)
	peer.ok("remove_collaborator", map[string]any{"workstream": "team", "actor": "sam"}, nil)
	eng.View(func(st *flow.State) {
		if len(st.Workstreams["team"].Collaborators) != 0 {
			t.Fatal("collided entry not removed")
		}
	})
}

func TestWorkstreamCollaboratorsCLI(t *testing.T) {
	env, eng := newWriteEnv(t)
	if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	env.ok("pat", "workstream", "collaborators", "list", "team")
	env.ok("pat", "workstream", "collaborators", "add", "team", "sam")
	env.ok("pat", "workstream", "collaborators", "add", "team", "lee")
	if got := env.ok("pat", "workstream", "collaborators", "list", "team"); got != "lee\nsam\n" {
		t.Fatal(got)
	}
	if got := env.ok("pat", "workstream", "show", "team"); !strings.Contains(got, "Collaborators: lee, sam") {
		t.Fatal(got)
	}
	if got := env.ok("pat", "workstream", "show", "team", "--json"); !strings.Contains(got, `"collaborators"`) {
		t.Fatal(got)
	}
	env.ok("pat", "workstream", "collaborators", "remove", "team", "sam")
	for _, args := range [][]string{{"workstream", "collaborators"}, {"workstream", "collaborators", "add", "team"}, {"workstream", "collaborators", "list", "team", "sam"}} {
		if out, code := env.run("pat", args...); code != 2 {
			t.Fatal(code, out)
		}
	}
}

func TestMCPCollaboratorUnsafeInput(t *testing.T) {
	const secret = "opaque-example-credential"
	t.Setenv("METRONOME_TOKEN", secret)
	env, eng := newWriteEnv(t)
	if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	var forms, posts atomic.Int32
	transport := env.http.Transport
	env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			posts.Add(1)
		}
		return transport.RoundTrip(req)
	})
	args := mcpArgs("pat", "--write")
	args[1] = "http://127.0.0.1"
	peer := startMCPWith(t, env.deps(), mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}, elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		forms.Add(1)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}}, args...)
	before := eng.LastSeq()
	for _, action := range []string{"add", "remove"} {
		for _, actor := range []string{"person-" + secret, " bad ", "ghp_" + strings.Repeat("x", 36), "mrt_R1_" + strings.Repeat("x", 43)} {
			text := peer.fails(action+"_collaborator", map[string]any{"workstream": "team", "actor": actor}, "invalid collaborator identity")
			if strings.Contains(text, actor) {
				t.Fatal("unsafe identity echoed")
			}
		}
	}
	if posts.Load() != 0 || forms.Load() != 0 || eng.LastSeq() != before {
		t.Fatal("unsafe target confirmed or written")
	}
}
