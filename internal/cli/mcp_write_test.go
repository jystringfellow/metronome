package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPWriteToolSurface(t *testing.T) {
	peer := startMCP(t, newEnv(t).deps(), mcpArgs("pat", "--write")...)
	result, err := peer.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := []string{"add_collaborator", "remove_collaborator", "add_dispatcher", "set_dispatcher", "remove_dispatcher", "pause_dispatcher", "resume_dispatcher", "add_publisher", "set_publisher", "remove_publisher", "pause_publisher", "resume_publisher", "add_rule", "answer_ask", "approve_plan", "ask_question", "assign_runner", "change_owner",
		"confirm_proposal", "copy_rule", "decline_proposal", "drop_plan", "drop_slice", "finish_release", "fix_forward_release", "hand_off", "merge_pr",
		"propose_action", "remove_rule", "revise_criteria", "send_back_plan", "share_rule", "sign_off_release", "start_plan",
		"take_back_handoff", "unassign_runner", "unshare_rule", "withdraw_proposal"}
	readOnly := []string{"list_proposals", "get_proposal", "list_rules"}
	var got []string
	for _, tool := range result.Tools {
		got = append(got, tool.Name)
		if strings.Contains(tool.Name, "rename") {
			t.Errorf("repository rename exposed through MCP: %s", tool.Name)
		}
		if slices.Contains(readOnly, tool.Name) && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
			t.Errorf("%s is not annotated read-only", tool.Name)
		}
		if slices.Contains(confirmed, tool.Name) && (tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
			t.Errorf("%s must advertise destructiveHint: true", tool.Name)
		}
		switch tool.Name {
		case "approve_plan":
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(schema), "affecting overrides queue an amend") || !strings.Contains(string(schema), "omit when approving an amend") || !strings.Contains(tool.Description, "exact amend revision") {
				t.Fatal(tool.Description, string(schema))
			}
		case "send_back_plan":
			if !strings.Contains(tool.Description, "exact amend revision") || !strings.Contains(tool.Description, "requeue") {
				t.Fatal(tool.Description)
			}
		}
	}
	slices.Sort(got)
	want := append([]string{"ask_human", "dispatcher_status", "drop_work", "get_brief", "get_item", "list_collaborators", "list_dispatchers", "list_publishers", "list_work", "my_inbox", "next_work", "propose_plan", "renew", "report", "submit_work"}, confirmed...)
	want = append(want, readOnly...)
	slices.Sort(want)
	if !slices.Equal(got, want) || peer.close() != 0 {
		t.Fatal(got, peer.stderr.String())
	}
}

func TestMCPWriteStartupRefusals(t *testing.T) {
	for _, test := range []struct{ name, key, value, runner string }{
		{name: "runner flag", runner: "--runner=laptop"},
		{name: "empty runner flag", runner: "--runner="},
		{name: "runner environment", key: "METRONOME_RUNNER", value: "laptop"},
		{name: "run token environment", key: "METRONOME_RUN_TOKEN", value: "present"},
		{name: "run token as regular credential", key: "METRONOME_TOKEN", value: "mrt_R1_example"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.key != "" {
				t.Setenv(test.key, test.value)
			}
			args := mcpArgs("pat", "--write")
			if test.runner != "" {
				args = append(args, test.runner)
			}
			fake := setupFakeMergeGH(t)
			e, eng := newWriteEnv(t)
			deps := e.deps()
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected tracker request: %s %s", req.Method, req.URL.Path)
				return nil, fmt.Errorf("unexpected tracker request")
			})}
			var out, diagnostics bytes.Buffer
			if code := cli.RunWithDeps(t.Context(), args, &out, &diagnostics, deps); code != 2 || out.Len() != 0 || !strings.Contains(diagnostics.String(), "run token") {
				t.Fatal(code, out.String(), diagnostics.String())
			}
			if eng.LastSeq() != 0 || fake.log(t) != "" {
				t.Fatal("startup refusal performed work")
			}
		})
	}
	t.Run("read only with run token", func(t *testing.T) {
		t.Setenv("METRONOME_RUN_TOKEN", "present")
		peer := startMCP(t, newEnv(t).deps(), mcpArgs("pat")...)
		peer.ok("my_inbox", nil, nil)
		if code := peer.close(); code != 0 {
			t.Fatal(code, peer.stderr.String())
		}
	})
}

func newWriteEnv(t *testing.T) (*env, *flow.Engine) {
	t.Helper()
	return newWriteEnvAt(t, nil)
}

func newWriteEnvAt(t *testing.T, now func() time.Time) (*env, *flow.Engine) {
	t.Helper()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	engine, err := flow.NewEngine(t.Context(), config, store.NewMemory(), now)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, http: &http.Client{Transport: handlerTransport{api.Handler(engine)}}, dir: t.TempDir()}, engine
}

type writeScenario struct {
	env    *env
	engine *flow.Engine
	target string
	args   map[string]any
	msg    string
	event  string
	edit   string
	fake   *fakeMergeGH
}

var writeSpec = []flow.SliceSpec{
	{Title: "Export API", Repo: "acme/app", Criteria: []string{"Exports records"}, Notes: "Use CSV", Approvers: []string{"rev"}, AfterItems: []string{"ACME-2"}},
	{Title: "Docs", Repo: "acme/docs", Criteria: []string{"Document CSV"}, Notes: "Include examples", Approvers: []string{"sam"}, After: []int{1}},
}

func mustWrite(t *testing.T, _ flow.Result, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMCPHandoffConfirmation(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, variant := range []string{"move", "release only", "take back", "decline", "cancel", "no form", "stale"} {
			t.Run(version+"/"+variant, func(t *testing.T) {
				env, engine := newWriteEnv(t)
				check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
				check(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}, {Ref: "ACME-2", Title: "Import", Owner: "pat"}}))
				check(engine.ClaimPlan(t.Context(), "pat", "", "laptop", "", "I1"))
				check(engine.Assign(t.Context(), "pat", "", "I2", "desk"))
				tool, path := "hand_off", "/v1/handoffs"
				args := map[string]any{"from": "laptop", "to": "cloud", "workstream": "default", "note": "branch export", "release_running": true}
				wantForm := []string{"ACME-1", "Export", "unassigned", "branch export", "Release run R1", "local processes", "other_runner"}
				wantBody := `{"from":"laptop","to":"cloud","workstream":"default","note":"branch export","release_running":true,"expected":{"items":["I1"],"runs":["R1"]}}`
				if variant == "release only" || variant == "take back" {
					check(engine.HandOff(t.Context(), "pat", "", "laptop", "cloud", "", "", false))
					delete(args, "note")
					wantForm = []string{"Release run R1", "local processes"}
					wantBody = `{"from":"laptop","to":"cloud","workstream":"default","release_running":true,"expected":{"items":[],"runs":["R1"]}}`
				}
				if variant == "take back" {
					tool, path = "take_back_handoff", "/v1/handoffs/H1/take-back"
					args = map[string]any{"handoff_id": "H1"}
					wantForm = []string{"H1", "Restore I1", "unassigned"}
					wantBody = `{"expected":{"items":["I1"]}}`
				}
				var posts atomic.Int32
				transport := env.http.Transport
				env.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "handoffs") && request.URL.Query().Has("note") {
						t.Error("preview sent the note")
					}
					if request.Method == http.MethodPost {
						posts.Add(1)
						var body bytes.Buffer
						_, err := body.ReadFrom(request.Body)
						if err != nil || body.String() != wantBody || request.URL.Path != path || !strings.HasPrefix(request.Header.Get(api.HeaderRequestID), "mcp-confirm:") {
							t.Errorf("unexpected POST %s %s: %v", request.URL.Path, body.String(), err)
						}
						request.Body, _ = request.GetBody()
					}
					return transport.RoundTrip(request)
				})
				var forms atomic.Int32
				options := mcpClientOptions{version: version, caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
					elicit: func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						forms.Add(1)
						for _, text := range wantForm {
							if !strings.Contains(request.Params.Message, text) {
								t.Errorf("form missing %q: %s", text, request.Params.Message)
							}
						}
						switch variant {
						case "decline", "cancel":
							return &mcp.ElicitResult{Action: variant}, nil
						case "stale":
							if _, err := engine.Assign(t.Context(), "pat", "", "I2", "laptop"); err != nil {
								return nil, err
							}
						}
						return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
					}}
				if variant == "no form" {
					options.caps, options.elicit = nil, nil
				}
				before := engine.LastSeq()
				peer := startMCPWith(t, env.deps(), options, mcpArgs("pat", "--write")...)
				result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				if variant == "stale" {
					assertToolError(t, result, err, "conflict", 409)
					before++
				}
				if variant == "decline" || variant == "cancel" || variant == "no form" || variant == "stale" {
					if posts.Load() != 0 || engine.LastSeq() != before || (variant == "no form" && (!result.IsError || forms.Load() != 0)) {
						t.Fatal(result, posts.Load(), engine.EventsAfter(before, 0))
					}
					return
				}
				output, _ := result.StructuredContent.(map[string]any)
				if result.IsError || forms.Load() != 1 || posts.Load() != 1 || output["changed"] != true {
					t.Fatal(result, forms.Load(), posts.Load())
				}
				switch variant {
				case "move":
					if output["status"] != "handed_off" || output["handoff_id"] != "H1" || len(output["moved_items"].([]any)) != 1 || len(output["released_runs"].([]any)) != 1 || len(output["notes"].([]any)) != 1 {
						t.Fatal(output)
					}
				case "release only":
					if output["status"] != "runs_released" || output["handoff_id"] != nil || len(output["moved_items"].([]any)) != 0 || len(output["released_runs"].([]any)) != 1 {
						t.Fatal(output)
					}
				case "take back":
					if output["status"] != "taken_back" || len(output["restored_items"].([]any)) != 1 || env.board().Items[0].Assignment != nil {
						t.Fatal(output)
					}
				}
			})
		}
	}
}

func TestMCPHandoffNoteRefusals(t *testing.T) {
	env, engine := newWriteEnv(t)
	var reads, posts atomic.Int32
	transport := env.http.Transport
	env.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			posts.Add(1)
		} else {
			reads.Add(1)
		}
		return transport.RoundTrip(request)
	})
	options := mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
		elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			t.Error("unexpected confirmation")
			return nil, fmt.Errorf("unexpected confirmation")
		}}
	peer := startMCPWith(t, env.deps(), options, mcpArgs("pat", "--write")...)
	for _, note := range []string{"line\nbreak", strings.Repeat("x", 501), "ghp_" + strings.Repeat("x", 36)} {
		text := peer.fails("hand_off", map[string]any{"from": "laptop", "to": "cloud", "note": note}, "handoff note")
		if strings.Contains(text, note) || reads.Load() != 0 || posts.Load() != 0 {
			t.Fatal("invalid note reached tracker or was echoed", reads.Load(), posts.Load())
		}
	}
	check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
	check(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	check(engine.ClaimPlan(t.Context(), "pat", "", "laptop", "", "I1"))
	check(engine.Assign(t.Context(), "pat", "", "I1", "cloud"))
	before := engine.LastSeq()
	peer.fails("hand_off", map[string]any{"from": "laptop", "to": "cloud", "release_running": true, "note": "context"}, "a note needs a new handoff")
	if reads.Load() != 2 || posts.Load() != 0 || engine.LastSeq() != before {
		t.Fatal(reads.Load(), posts.Load(), engine.EventsAfter(before, 0))
	}
}

func TestMCPHandoffAndPlanStartPostReadRaces(t *testing.T) {
	for _, variant := range []string{"handoff", "take back", "authored suppressed", "authored now eligible"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"}
			handoff := variant == "handoff" || variant == "take back"
			if !handoff {
				entry.Slices = []flow.SliceSpec{{Title: "Original scope", Repo: "acme/app"}}
			}
			if variant == "authored now eligible" {
				entry.Started = "Active"
			}
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			entries := []flow.BacklogItem{entry}
			if handoff {
				entries = append(entries, flow.BacklogItem{Ref: "ACME-2", Title: "Import", Owner: "pat"})
			}
			check(engine.IntakeBacklog(t.Context(), "pat", "", "default", entries))
			tool, path := "start_plan", "/v1/plan/start"
			args := map[string]any{"item_id": "I1"}
			switch variant {
			case "handoff":
				check(engine.ClaimPlan(t.Context(), "pat", "", "laptop", "", "I2"))
				tool, path = "hand_off", "/v1/handoffs"
				args = map[string]any{"from": "laptop", "to": "cloud", "release_running": true}
			case "take back":
				check(engine.HandOff(t.Context(), "pat", "", "laptop", "cloud", "", "", false))
				tool, path = "take_back_handoff", "/v1/handoffs/H1/take-back"
				args = map[string]any{"handoff_id": "H1"}
			}
			var posts, status atomic.Int32
			var racedSeq atomic.Int64
			transport := env.http.Transport
			env.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodPost || request.URL.Path != path {
					return transport.RoundTrip(request)
				}
				posts.Add(1)
				var mutationErr error
				if handoff {
					_, mutationErr = engine.Assign(t.Context(), "pat", "", "I1", "desk")
				} else {
					body, err := request.GetBody()
					if err != nil {
						return nil, err
					}
					defer body.Close()
					var start api.PlanStartRequest
					if err := json.NewDecoder(body).Decode(&start); err != nil {
						return nil, err
					}
					want := &flow.PlanStartAuthored{}
					if variant == "authored suppressed" {
						want.Propose, want.Slices = true, entry.Slices
					}
					if start.ItemID != "I1" || !reflect.DeepEqual(start.ExpectedAuthored, want) {
						return nil, fmt.Errorf("start for %q sent expected_authored %+v, want %+v for I1", start.ItemID, start.ExpectedAuthored, want)
					}
					entry.Started = "Active"
					if variant == "authored now eligible" {
						entry.Started = ""
					}
					_, mutationErr = engine.IntakeBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{entry})
				}
				if mutationErr != nil {
					return nil, mutationErr
				}
				racedSeq.Store(engine.LastSeq())
				response, err := transport.RoundTrip(request)
				if response != nil {
					status.Store(int32(response.StatusCode))
				}
				return response, err
			})
			options := mcpClientOptions{caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
				elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				}}
			peer := startMCPWith(t, env.deps(), options, mcpArgs("pat", "--write")...)
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
			assertToolError(t, result, err, "conflict", 409)
			if posts.Load() != 1 || status.Load() != 409 || engine.LastSeq() != racedSeq.Load() {
				t.Fatal(posts.Load(), status.Load(), engine.EventsAfter(racedSeq.Load(), 0))
			}
			engine.View(func(state *flow.State) {
				item := state.Items["I1"]
				if item.HandoffID != "" || item.Status != flow.ItemReady || len(item.Proposal) > 0 {
					t.Fatal(item)
				}
				switch variant {
				case "handoff":
					if item.Assignment.Runner != "desk" || state.Items["I2"].Assignment != nil || state.Runs["R1"].Closed {
						t.Fatal("race affected an eligible item or run")
					}
				case "take back":
					if item.Assignment.Runner != "desk" || state.Items["I2"].HandoffID != "H1" || state.Items["I2"].Assignment.Runner != "cloud" {
						t.Fatal("race partially restored the handoff")
					}
				}
			})
		})
	}
}

func writeFixture(t *testing.T, tool string) writeScenario {
	t.Helper()
	var offset atomic.Int64
	e, eng := newWriteEnvAt(t, func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
	ctx := t.Context()
	check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
	scenario := writeScenario{env: e, engine: eng}
	if tool == "drop_slice" {
		e, eng := sliceDropEnv(t)
		return writeScenario{env: e, engine: eng, args: map[string]any{"slice_id": "I1.1"}}
	}
	if tool == "review" || tool == "reply" {
		e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"},
			[]flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}})
		e.ok("runner", "next", "--runner", "runner")
		e.ok("runner", "submit", "R1", "--branch", "export")
		req := flow.HumanReviewRaise{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head", Reviewers: []string{"ai"}}
		check(eng.SetReviewSettings(ctx, "operator", "review-settings", "default", flow.PartialReviewSettings{RequiredAIReviewers: &req.Reviewers}))
		check(eng.PROpened(ctx, "github", "pr-opened", req.SliceID, req.Repo, req.Number, req.HeadSHA))
		check(eng.ChecksCompleted(ctx, "github", "checks", req.SliceID, req.HeadSHA, true))
		if tool == "reply" {
			target := flow.ReviewHoldTarget{SliceID: req.SliceID, Repo: req.Repo, Number: req.Number, Head: req.HeadSHA}
			check(eng.RecordReviewHold(ctx, "github", "hold", flow.RecordReviewHoldRequest{ReviewHoldTarget: target,
				ActivityHead: req.HeadSHA, Kind: flow.ReviewHoldThreads, Reason: flow.ReviewThreadsReason,
				Threads: []flow.HeldThread{{ID: "T1", URL: "https://example.com/acme/app/pull/7#first"}, {ID: "T2", URL: "https://example.com/acme/app/pull/7#second"}}}))
			offset.Add(int64(30 * time.Minute))
			target.Gen++
			ask := flow.HoldAskRequest{ReviewHoldTarget: target}
			check(eng.HoldAskNeeded(ctx, "github", ask.RequestID(), ask))
			flags := e.board().Flags
			if len(flags) != 1 || flags[0].Ask != flow.AskReply {
				t.Fatal(flags)
			}
			scenario.target = flags[0].ID
			return scenario
		}
		check(eng.ReadyForReview(ctx, "github", "ready-for-review", req.SliceID))
		key := flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID)
		check(eng.HumanReviewNeeded(ctx, "github", key, req))
		flags := e.board().Flags
		if len(flags) != 1 || flags[0].Ask != flow.AskReview {
			t.Fatal(flags)
		}
		scenario.target = flags[0].ID
		return scenario
	}
	if tool == "merge_pr" {
		scenario.fake = setupFakeMergeGH(t)
		flag := seedMergeAsk(t, e)
		scenario.target, scenario.args = flag.ID, map[string]any{"ask_id": flag.ID}
		scenario.msg = fmt.Sprintf("Merge acme/app#7 (ask %s)?\nTitle: \"Export records\"\nBase: \"trunk\"\nHead: %s\nMethod: merge\nCurrent criteria: []\nCriteria revision: raised 0, current 0; out of date: false", flag.ID, mcpMergeHead)
		return scenario
	}
	if tool == "sign_off_release" {
		seedRelease(e)
		e.ok("releaser", "next", "--stage", "release", "--runner", "laptop", "--item", "I1")
		e.ok("releaser", "release", "report", "--run", "R2", "--outcome", "released", "--summary", "Verified", "--evidence", "https://example.com/releases/42")
		item := e.board().Items[0]
		scenario.target, scenario.args, scenario.event = item.ReleaseSignoff, map[string]any{"ask_id": item.ReleaseSignoff}, flow.EvFlagResolved
		scenario.msg = fmt.Sprintf("Sign off release for \"Export\" (I1), ask %s?\nOutcome: \"released\"\nSummary: \"Verified\"\nEvidence: \"https://example.com/releases/42\"\nCriteria revision 0: [\"Records exported\"]", item.ReleaseSignoff)
		return scenario
	}
	check(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(2)},
		{Ref: "ACME-2", Title: "Foundation", Owner: "pat"},
	}))
	if tool == "start_plan" {
		stream := e.board().Workstreams[0]
		scenario.args = map[string]any{"item_id": "I1"}
		scenario.msg = fmt.Sprintf("Start planning \"Export\" (I1)?\nRef: ACME-1\nWorkstream: default\nOwner: pat\nPredicted tier: 2\nPlan usage: 0/%d", stream.Limits.Plan)
		return scenario
	}
	if tool == "drop_plan" {
		check(eng.StartPlan(ctx, "pat", "", "", "I1"))
		scenario.args = map[string]any{"item_id": "I1"}
		scenario.msg = "Drop the plan for \"Export\" (I1)?"
		return scenario
	}
	if tool == "answer_ask" {
		result, err := eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat")
		check(result, err)
		flag := e.board().Flags[0]
		scenario.target, scenario.args, scenario.event, scenario.edit = flag.ID, map[string]any{"ask_id": flag.ID, "answer": "Draft"}, flow.EvFlagResolved, "answer"
		scenario.msg = fmt.Sprintf("Answer ask %s?\nQuestion: \"Which format?\"", flag.ID)
		return scenario
	}
	if tool == "approve_plan" || tool == "pending_decline" {
		check(eng.StartPlan(ctx, "pat", "", "", "I1"))
		check(eng.ProposePlan(ctx, "planner", "", "I1", writeSpec, ""))
		item := e.board().Items[0]
		scenario.target, scenario.args, scenario.event = item.ID, map[string]any{"item_id": item.ID, "revision": item.ProposalRevision}, flow.EvPlanApproved
		scenario.msg = fmt.Sprintf("Approve plan for \"Export\" (I1)?\nRevision: %d\nTier: 2", item.ProposalRevision) +
			"\n\nSlice 1: \"Export API\"\nRepo: acme/app\nCriteria: [\"Exports records\"]\nNotes: \"Use CSV\"\nApprovers: [\"rev\"]\nAfter: []\nAfter items: [\"ACME-2\"]" +
			"\n\nSlice 2: \"Docs\"\nRepo: acme/docs\nCriteria: [\"Document CSV\"]\nNotes: \"Include examples\"\nApprovers: [\"sam\"]\nAfter: [1]\nAfter items: []"
		if tool == "pending_decline" {
			scenario.msg = strings.Replace(scenario.msg, "Approve plan", "Decline the pending plan", 1)
			scenario.msg = strings.Replace(scenario.msg, "\nTier:", "\nPredicted tier:", 1)
			scenario.edit, scenario.args["reason"] = "reason", "Draft"
		}
		return scenario
	}
	check(eng.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "never"}))
	claim, err := eng.ClaimPlan(flow.WithAuth(ctx, "https://example.com", "planner"), "planner", "", "laptop", "", "I1")
	check(claim, err)
	planning, ok := flow.PlanClaimFrom(claim)
	if !ok {
		t.Fatal(claim)
	}
	grant, err := eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	var decisions []flow.PlanDecision
	if tool == "notice" || tool == "notice_with_pr" {
		decisions = []flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{1}}}
	}
	check(eng.ProposeRunPlan(flow.WithRunGrant(ctx, grant), "planner", "", planning.RunID, "I1", writeSpec, decisions))
	if tool == "send_back_pr" || tool == "notice_with_pr" {
		check(eng.PROpened(ctx, "github", "pr-opened", "I1.1", "acme/app", 7, "head"))
	}
	item := e.board().Items[0]
	if item.AutoApproval == nil {
		t.Fatal(item)
	}
	materialised := "\n\nSlice 1: \"Export API\"\nRepo: acme/app\nCriteria: [\"Exports records\"]\nNotes: \"Use CSV\"\nApprovers: [\"rev\"]\nWaits on: []\nWaits on items: [\"ACME-2\"]" +
		"\n\nSlice 2: \"Docs\"\nRepo: acme/docs\nCriteria: [\"Document CSV\"]\nNotes: \"Include examples\"\nApprovers: [\"sam\"]\nWaits on: [\"I1.1\"]\nWaits on items: []"
	if tool == "notice" || tool == "notice_with_pr" {
		flag := e.board().Flags[0]
		scenario.target, scenario.args, scenario.event, scenario.edit = flag.ID, map[string]any{"ask_id": flag.ID, "answer": "Draft"}, flow.EvFlagResolved, "answer"
		question := flag.Question
		if tool == "notice_with_pr" {
			question = strings.Replace(question, "Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back I1 --reason TEXT.", "Answer to acknowledge.", 1)
		}
		scenario.msg = fmt.Sprintf("Answer ask %s?\nQuestion: %q\nAutomatically approved plan for \"Export\" (I1), revision %d, tier 2.", flag.ID, question, item.ProposalRevision) + materialised
	} else {
		scenario.target, scenario.args, scenario.event, scenario.edit = item.ID, map[string]any{"item_id": item.ID, "reason": "Draft", "revision": item.ProposalRevision}, flow.EvPlanSentBack, "reason"
		scenario.msg = fmt.Sprintf("Send back the automatically approved plan for \"Export\" (I1)?\nRevision: %d\nTier: 2", item.ProposalRevision) + materialised
	}
	return scenario
}

func confirmSchemaJSON(edit string) string {
	property := `"confirm":{"title":"Confirm","type":"boolean"}`
	if edit != "" {
		property = fmt.Sprintf(`"%s":{"default":"Draft","title":"%s","type":"string"},`, edit, edit) + property
		if edit == "reason" {
			property = `"confirm":{"title":"Confirm","type":"boolean"},"reason":{"default":"Draft","title":"reason","type":"string"}`
		}
	}
	return `{"properties":{` + property + `},"required":["confirm"],"type":"object"}`
}

func assertToolError(t *testing.T, result *mcp.CallToolResult, err error, code string, status int) {
	t.Helper()
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("want tool error %s: %+v, %v", code, result, err)
	}
	structured, _ := result.StructuredContent.(map[string]any)
	detail, _ := structured["error"].(map[string]any)
	if detail["code"] != code || detail["status"] != json.Number(fmt.Sprint(status)) {
		t.Fatalf("want %s (%v), got %+v", code, status, result.StructuredContent)
	}
}

func assertNoWrite(t *testing.T, scenario writeScenario, after int64) {
	t.Helper()
	for _, event := range scenario.engine.EventsAfter(after, 0) {
		if event.Type == flow.EvSliceDropped || event.Type == flow.EvPlanApproved || event.Type == flow.EvPlanSentBack || event.Type == flow.EvPlanDeclined || event.Type == flow.EvFlagResolved {
			t.Fatalf("unexpected event %s: %s", event.Type, event.Data)
		}
	}
	if scenario.fake != nil {
		if log := scenario.fake.log(t); strings.Contains(log, "<-X>") {
			t.Fatalf("unexpected mutating gh call: %s", log)
		}
	}
}

func TestMCPConfirmedWrites(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, kind := range []string{"answer_ask", "notice", "approve_plan", "send_back_plan", "pending_decline", "start_plan", "drop_plan", "sign_off_release", "merge_pr"} {
			for _, action := range []string{"accept", "decline", "cancel", "no-capability", "url-only"} {
				t.Run(fmt.Sprintf("%s/%s/%s", version, kind, action), func(t *testing.T) {
					scenario := writeFixture(t, kind)
					var sibling string
					if kind == "answer_ask" && action == "accept" {
						_, err := scenario.engine.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskAnswer, "A separate ask", "pat")
						if err != nil {
							t.Fatal(err)
						}
						for _, flag := range scenario.env.board().Flags {
							if flag.Subject.ID == "I2" {
								sibling = flag.ID
							}
						}
						if sibling == "" {
							t.Fatal("missing sibling ask")
						}
					}
					tool := kind
					if kind == "notice" {
						tool = "answer_ask"
					}
					if kind == "pending_decline" {
						tool = "send_back_plan"
					}
					forms := make(chan mcp.ElicitParams, 2)
					options := mcpClientOptions{version: version, caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
						elicit: func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
							forms <- *request.Params
							result := &mcp.ElicitResult{Action: action}
							if action == "accept" {
								result.Content = map[string]any{"confirm": true}
								if scenario.edit != "" {
									result.Content[scenario.edit] = "Edited in form"
								}
							}
							return result, nil
						}}
					if action == "no-capability" {
						options.caps, options.elicit = nil, nil
					} else if action == "url-only" {
						options.caps.Elicitation.URL = &mcp.URLElicitationCapabilities{}
					}
					before := scenario.engine.LastSeq()
					peer := startMCPWith(t, scenario.env.deps(), options, mcpArgs("pat", "--write")...)
					wantVersion := version
					if wantVersion == "" {
						wantVersion = "2026-07-28"
					}
					if actual := peer.session.InitializeResult().ProtocolVersion; actual != wantVersion {
						t.Fatalf("negotiated %s, want %s", actual, wantVersion)
					}
					result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: scenario.args})
					if err != nil {
						t.Fatal(err)
					}
					if action == "no-capability" || action == "url-only" {
						if !result.IsError || len(forms) != 0 || result.Content[0].(*mcp.TextContent).Text != "this MCP client cannot ask you to confirm; use the metronome CLI or the board" {
							t.Fatalf("bad capability refusal: %+v", result)
						}
						assertNoWrite(t, scenario, before)
						return
					}
					if len(forms) != 1 {
						t.Fatalf("want one form, got %d; result: %+v", len(forms), result)
					}
					form := <-forms
					schema, err := json.Marshal(form.RequestedSchema)
					if err != nil || form.Mode != "form" || form.Message != scenario.msg || string(schema) != confirmSchemaJSON(scenario.edit) {
						t.Fatalf("form = %q / %s, want %q / %s", form.Message, schema, scenario.msg, confirmSchemaJSON(scenario.edit))
					}
					structured, _ := result.StructuredContent.(map[string]any)
					if result.IsError || structured["changed"] != (action == "accept") {
						t.Fatalf("%s result: %+v", action, result)
					}
					if action != "accept" {
						want := map[string]any{"changed": false, "outcome": map[string]string{"decline": "declined", "cancel": "cancelled"}[action]}
						if !reflect.DeepEqual(structured, want) {
							t.Fatalf("got %+v, want %+v", structured, want)
						}
						assertNoWrite(t, scenario, before)
						if events := scenario.engine.EventsAfter(before, 0); len(events) != 0 {
							t.Fatalf("%s appended %+v", action, events)
						}
						return
					}
					switch kind {
					case "start_plan":
						assertPlanToolEvents(t, scenario.engine, before, structured, "planning_started", flow.EvPlanStarted)
						board := scenario.env.board()
						if item := board.Items[0]; item.Status != flow.ItemPlanning || !item.HoldsPlan || item.PlanRunID != "" || len(board.PlanRuns) != 0 || strings.Contains(fmt.Sprint(structured), "token") {
							t.Fatal(item, board.PlanRuns, structured)
						}
						peer.ok("drop_plan", scenario.args, nil)
						return
					case "drop_plan":
						assertPlanToolEvents(t, scenario.engine, before, structured, "dropped", flow.EvPlanDropped)
						if item := scenario.env.board().Items[0]; item.Status != flow.ItemDropped {
							t.Fatal(item)
						}
						return
					case "pending_decline":
						assertPlanToolEvents(t, scenario.engine, before, structured, "plan_declined", flow.EvFlagResolved, flow.EvPlanDeclined)
						assertPendingDeclined(t, scenario, before, "Edited in form", scenario.args["revision"].(int64))
						return
					}
					assertConfirmedWrite(t, scenario, kind, before, structured)
					if sibling != "" {
						flags := scenario.env.board().Flags
						if len(flags) != 1 || flags[0].ID != sibling {
							t.Fatal(flags)
						}
					}
				})
			}
		}
	}
}

func assertPlanToolEvents(t *testing.T, engine *flow.Engine, after int64, output map[string]any, status string, types ...string) {
	t.Helper()
	var stored, projected []string
	for _, event := range engine.EventsAfter(after, 0) {
		stored = append(stored, event.Type)
	}
	if events, ok := output["events"].([]any); ok {
		for _, event := range events {
			projected = append(projected, event.(map[string]any)["type"].(string))
		}
	}
	if output["changed"] != true || output["status"] != status || !slices.Equal(stored, types) || !slices.Equal(projected, types) {
		t.Fatalf("got %+v, stored %v; want %s and %v", output, stored, status, types)
	}
}

func assertPendingDeclined(t *testing.T, scenario writeScenario, after int64, reason string, revision int64) {
	t.Helper()
	board := scenario.env.board()
	item := board.Items[0]
	if item.Status != flow.ItemPlanning || len(item.Proposal) != 0 || len(board.Slices) != 0 || !item.PlanSentBack || item.SendBackReason != reason || item.PlanRunID != "" {
		t.Fatal(item, board.Slices)
	}
	for _, flag := range board.Flags {
		if flag.Ask == flow.AskApprove {
			t.Fatal("approval ask remains open", flag)
		}
	}
	for _, event := range scenario.engine.EventsAfter(after, 0) {
		if event.Type == flow.EvPlanDeclined {
			var payload struct {
				Revision int64  `json:"revision"`
				Reason   string `json:"reason"`
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil || payload.Revision != revision || payload.Reason != reason {
				t.Fatal(string(event.Data), err)
			}
		}
	}
}

func TestMCPStartPlanRequiresItemBeforeRequests(t *testing.T) {
	deps := cli.Deps{HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		return nil, fmt.Errorf("unexpected request")
	})}}
	peer := startMCPWith(t, deps, mcpClientOptions{elicit: acceptMCP}, mcpArgs("pat", "--write")...)
	for _, args := range []map[string]any{{}, {"item_id": ""}, {"item_id": " \t"}} {
		peer.fails("start_plan", args, "item_id")
	}
}

func TestMCPPlanStartAndDropPostReadRaces(t *testing.T) {
	for _, variant := range []string{"start claim", "drop claim", "drop proposal", "drop re-proposal", "drop closed run", "drop replaced run"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			ctx := t.Context()
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
			tool, path := "drop_plan", "/v1/items/I1/plan/drop"
			spec := []flow.SliceSpec{{Title: "Original scope", Repo: "acme/app"}}
			switch variant {
			case "start claim":
				tool, path = "start_plan", "/v1/plan/start"
			case "drop closed run", "drop replaced run":
				check(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
			default:
				check(engine.StartPlan(ctx, "pat", "", "", "I1"))
				if variant == "drop re-proposal" {
					check(engine.ProposePlan(ctx, "planner", "", "I1", spec, ""))
				}
			}
			item := env.board().Items[0]
			want := flow.PlanPreconditions{ExpectedStatus: &item.Status, ExpectedRevision: &item.ProposalRevision, ExpectedPlanRun: &item.PlanRunID}
			var posts, status atomic.Int32
			var racedSeq atomic.Int64
			var racedBoard atomic.Pointer[api.Board]
			transport := env.http.Transport
			env.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodPost || request.URL.Path != path {
					return transport.RoundTrip(request)
				}
				posts.Add(1)
				body, err := request.GetBody()
				if err != nil {
					return nil, err
				}
				defer body.Close()
				var payload api.PlanStartRequest
				if err := json.NewDecoder(body).Decode(&payload); err != nil {
					return nil, err
				}
				if !reflect.DeepEqual(payload.PlanPreconditions, want) ||
					(tool == "start_plan" && (payload.ItemID != "I1" || !reflect.DeepEqual(payload.ExpectedAuthored, &flow.PlanStartAuthored{}))) {
					return nil, fmt.Errorf("unexpected plan write payload: %+v", payload)
				}
				switch variant {
				case "start claim", "drop claim":
					_, err = engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1")
				case "drop proposal", "drop re-proposal":
					_, err = engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "New scope", Repo: "acme/app"}}, "")
				case "drop closed run", "drop replaced run":
					_, err = engine.ReleaseRun(ctx, "planner", "", item.PlanRunID)
					if err == nil && variant == "drop replaced run" {
						_, err = engine.ClaimPlan(ctx, "planner", "", "desk", "", "I1")
					}
				}
				if err != nil {
					return nil, err
				}
				racedSeq.Store(engine.LastSeq())
				board := env.board()
				racedBoard.Store(&board)
				response, err := transport.RoundTrip(request)
				if response != nil {
					status.Store(int32(response.StatusCode))
				}
				return response, err
			})
			peer := startMCPWith(t, env.deps(), mcpClientOptions{elicit: acceptMCP}, mcpArgs("pat", "--write")...)
			result, err := peer.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"item_id": "I1"}})
			assertToolError(t, result, err, "conflict", 409)
			if posts.Load() != 1 || status.Load() != 409 || engine.LastSeq() != racedSeq.Load() {
				t.Fatal(posts.Load(), status.Load(), engine.EventsAfter(racedSeq.Load(), 0))
			}
			before, after := racedBoard.Load(), env.board()
			if variant == "drop replaced run" {
				replaced := before.Items[0]
				if item.PlanRunID == "" || replaced.PlanRunID == "" || replaced.PlanRunID == item.PlanRunID ||
					replaced.Status != item.Status || replaced.ProposalRevision != item.ProposalRevision {
					t.Fatalf("race should change only the run in the pinned tuple: before %s/%d/%q, after %s/%d/%q",
						item.Status, item.ProposalRevision, item.PlanRunID, replaced.Status, replaced.ProposalRevision, replaced.PlanRunID)
				}
				if len(before.PlanRuns) != 1 || before.PlanRuns[0].ID != replaced.PlanRunID || before.PlanRuns[0].RunnerID != "desk" || before.PlanRuns[0].Closed {
					t.Fatal("race did not leave the replacement claim open", before.PlanRuns)
				}
			}
			if variant == "drop proposal" || variant == "drop re-proposal" {
				hasApproval := slices.ContainsFunc(before.Flags, func(flag flow.Flag) bool {
					return flag.Ask == flow.AskApprove && !flag.Closed && flag.Subject == (flow.Subject{Kind: flow.SubjectItem, ID: "I1"})
				})
				if !hasApproval || len(before.Items[0].Proposal) == 0 || before.Items[0].ProposalRevision <= item.ProposalRevision {
					t.Fatal("racing proposal did not leave a pending proposal and approval ask")
				}
			}
			if after.Items[0].Status != flow.ItemPlanning || !reflect.DeepEqual(before.Items, after.Items) ||
				!reflect.DeepEqual(before.Proposals, after.Proposals) || !reflect.DeepEqual(before.PlanRuns, after.PlanRuns) ||
				!reflect.DeepEqual(before.Flags, after.Flags) {
				t.Fatal("refusal changed the racing plan, run or asks")
			}
		})
	}
}

func TestMCPPlanStartAndDropVariants(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, variant := range []string{"backlog", "not ready", "capacity", "zero capacity", "PR-backed", "earlier work", "drop not planning", "drop pending", "drop run"} {
			t.Run(version+"/"+variant, func(t *testing.T) {
				env, engine := newWriteEnv(t)
				ctx := t.Context()
				check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
				entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(2)}
				if variant == "backlog" {
					entry.Slices = []flow.SliceSpec{{Title: "Authored slice", Repo: "acme/app"}}
				}
				if variant == "PR-backed" || variant == "earlier work" {
					entry.PRs = []string{"acme/app#7"}
				}
				if variant == "earlier work" {
					entry.PRsComplete = true
					entry.Takeover = &flow.Takeover{Assignee: "pat@example.com", State: "Active"}
				}
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{entry, {Ref: "ACME-2", Title: "Other", Owner: "pat"}}))
				tool, diagnostic := "start_plan", ""
				var formText []string
				switch variant {
				case "backlog":
					formText = []string{"backlog-authored slices", "Authored slice", "acme/app"}
				case "not ready":
					check(engine.StartPlan(ctx, "pat", "", "", "I1"))
					diagnostic = "item I1 is planning, not ready"
				case "capacity":
					check(engine.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Plan: intp(1)}))
					check(engine.StartPlan(ctx, "pat", "", "", "I2"))
					diagnostic = "Plan in workstream default is at its limit of 1"
				case "zero capacity":
					check(engine.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Plan: intp(0)}))
					diagnostic = "Plan in workstream default is at its limit of 0"
				case "PR-backed":
					diagnostic = "names PR acme/app#7; github poll adopts it"
				case "earlier work":
					check(engine.ObservePRs(ctx, "github", "", flow.PRObservationRequest{ItemID: "I1", Check: 1,
						Observations: []flow.PRObservation{{Ref: entry.PRs[0], State: "MERGED", UpdatedAt: time.Now()}},
					}))
					formText = []string{"Start planning"}
				case "drop not planning":
					tool, diagnostic = "drop_plan", "item I1 is ready, not planning"
				case "drop pending", "drop run":
					tool = "drop_plan"
					if variant == "drop pending" {
						check(engine.StartPlan(ctx, "pat", "", "", "I1"))
						check(engine.ProposePlan(ctx, "planner", "", "I1", writeSpec, ""))
						board := env.board()
						formText = []string{fmt.Sprintf("Pending proposal revision: %d", board.Items[0].ProposalRevision), board.Flags[0].ID, board.Flags[0].Question}
					} else {
						check(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
						formText = []string{"Planning run to close: " + env.board().Items[0].PlanRunID}
					}
				}
				before := engine.LastSeq()
				var forms, posts atomic.Int32
				transport := env.http.Transport
				env.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost {
						posts.Add(1)
					}
					return transport.RoundTrip(request)
				})
				peer := startMCPWith(t, env.deps(), mcpClientOptions{version: version, elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					forms.Add(1)
					if diagnostic != "" {
						t.Error("ineligible item opened a form")
					}
					for _, text := range formText {
						if !strings.Contains(request.Params.Message, text) {
							t.Errorf("form %q is missing %q", request.Params.Message, text)
						}
					}
					return acceptMCP(ctx, request)
				}}, mcpArgs("pat", "--write")...)
				args := map[string]any{"item_id": "I1"}
				if diagnostic != "" {
					result, err := peer.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
					assertToolError(t, result, err, "conflict", 409)
					if !strings.Contains(fmt.Sprint(result.StructuredContent), diagnostic) || forms.Load() != 0 || posts.Load() != 0 || engine.LastSeq() != before {
						t.Fatal(result, forms.Load(), posts.Load(), engine.EventsAfter(before, 0))
					}
					return
				}
				var output map[string]any
				peer.ok(tool, args, &output)
				board := env.board()
				switch variant {
				case "backlog":
					assertPlanToolEvents(t, engine, before, output, "planning_started", flow.EvPlanStarted, flow.EvPlanProposed, flow.EvFlagRaised)
					if item := board.Items[0]; item.Status != flow.ItemPlanning || len(item.Proposal) != 1 || len(board.Slices) != 0 || len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskApprove {
						t.Fatal(item, board.Flags, board.Slices)
					}
				case "earlier work":
					assertPlanToolEvents(t, engine, before, output, "planning_started", flow.EvPlanStarted)
					if item := board.Items[0]; !item.EarlierWork || item.Status != flow.ItemPlanning || item.PlanRunID != "" || forms.Load() != 1 || posts.Load() != 1 {
						t.Fatal(item, forms.Load(), posts.Load())
					}
				case "drop pending":
					assertPlanToolEvents(t, engine, before, output, "dropped", flow.EvFlagResolved, flow.EvPlanDropped)
				case "drop run":
					assertPlanToolEvents(t, engine, before, output, "dropped", flow.EvRunClosed, flow.EvPlanDropped)
				}
				if tool == "drop_plan" && (board.Items[0].Status != flow.ItemDropped || len(board.Flags) != 0 || len(board.PlanRuns) != 0) {
					t.Fatal(board.Items[0], board.Flags, board.PlanRuns)
				}
			})
		}
	}
}

func TestMCPInboxPendingSendBackEligibility(t *testing.T) {
	for _, authored := range []bool{true, false} {
		name := "hand proposal"
		if authored {
			name = "authored backlog"
		}
		t.Run(name, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(2)}
			specs := []flow.SliceSpec{{Title: "Export API", Repo: "acme/app"}}
			if authored {
				entry.Slices = specs
			}
			result, err := engine.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{entry})
			mustWrite(t, result, err)
			forms := 0
			peer := startMCPWith(t, env.deps(), mcpClientOptions{elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				forms++
				return acceptMCP(ctx, request)
			}}, mcpArgs("pat", "--write")...)
			peer.ok("start_plan", map[string]any{"item_id": "I1"}, nil)
			if !authored {
				result, err := engine.ProposePlan(t.Context(), "planner", "", "I1", specs, "pat")
				mustWrite(t, result, err)
			}
			var inbox struct {
				Asks []struct {
					ID         string   `json:"id"`
					ItemID     string   `json:"item_id"`
					Question   string   `json:"question"`
					Tool       string   `json:"tool"`
					OtherTools []string `json:"other_tools"`
					Revision   int64    `json:"proposal_revision"`
				}
			}
			peer.ok("my_inbox", nil, &inbox)
			revision := env.board().Items[0].ProposalRevision
			if len(inbox.Asks) != 1 || inbox.Asks[0].ItemID != "I1" || inbox.Asks[0].Tool != "approve_plan" ||
				revision <= 0 || inbox.Asks[0].Revision != revision {
				t.Fatalf("missing revision-pinned approval in inbox: %+v", inbox.Asks)
			}
			ask := inbox.Asks[0]
			if slices.Contains(ask.OtherTools, "send_back_plan") == authored || strings.Contains(ask.Question, "plan send-back") == authored {
				t.Errorf("unexpected send-back guidance for %s: %+v", name, ask)
			}
			message := peer.fails("answer_ask", map[string]any{"ask_id": ask.ID, "answer": "Approved"}, "use approve_plan")
			if strings.Contains(message, "send_back_plan") == authored {
				t.Errorf("unexpected answer_ask guidance for %s: %s", name, message)
			}
			if authored {
				before := engine.LastSeq()
				peer.fails("send_back_plan", map[string]any{"item_id": "I1", "reason": "Needs detail"}, "authored in its backlog item")
				if forms != 1 || engine.LastSeq() != before {
					t.Fatal("authored decline requested confirmation or appended events")
				}
			}
		})
	}
}

func TestMCPPendingSendBackEligibility(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, variant := range []string{"outsider", "hand proposer", "claimant proposer", "backlog slices", "backlog source", "named approver"} {
			t.Run(version+"/"+variant, func(t *testing.T) {
				env, engine := newWriteEnv(t)
				ctx := t.Context()
				check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
				entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(2)}
				specs := []flow.SliceSpec{{Title: "Export API", Repo: "acme/app"}}
				if strings.HasPrefix(variant, "backlog") {
					entry.Slices = specs
				}
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{entry}))
				actor, diagnostic := "pat", "authored in its backlog item"
				if variant == "claimant proposer" {
					check(engine.ClaimPlan(ctx, "pat", "", "laptop", "", "I1"))
					check(engine.ProposePlanForRun(ctx, "pat", "", env.board().Items[0].PlanRunID, "I1", specs))
					diagnostic = "proposed this plan and cannot decline it"
				} else {
					check(engine.StartPlan(ctx, "pat", "", "", "I1"))
					if entry.Slices == nil {
						proposer := "planner"
						if variant == "hand proposer" {
							proposer, actor, diagnostic = "sam", "sam", "proposed this plan and cannot decline it"
						}
						check(engine.ProposePlan(ctx, proposer, "", "I1", specs, "sam"))
					}
				}
				switch variant {
				case "outsider":
					actor, diagnostic = "other", "only the item owner or the plan's named approver"
				case "named approver":
					actor, diagnostic = "sam", ""
					check(engine.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Separate question", "pat"))
				}
				board := env.board()
				revision := board.Items[0].ProposalRevision
				if variant == "backlog slices" {
					delete(board.Proposals, "I1")
				}
				if variant == "backlog source" {
					board.Items[0].PlannedSlices = nil
				}
				before := engine.LastSeq()
				deps := env.deps()
				transport := deps.HTTP.Transport
				deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost && diagnostic != "" {
						t.Errorf("ineligible decline sent POST %s", req.URL.Path)
					}
					if req.URL.Path == "/v1/board" && entry.Slices != nil {
						return boardResponse(t, board), nil
					}
					return transport.RoundTrip(req)
				})}
				peer := startMCPWith(t, deps, mcpClientOptions{version: version, elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					if diagnostic != "" {
						t.Error("ineligible decline opened a form")
					}
					return acceptMCP(ctx, request)
				}}, mcpArgs(actor, "--write")...)
				args := map[string]any{"item_id": "I1", "reason": "Needs more detail"}
				if diagnostic != "" {
					peer.fails("send_back_plan", args, diagnostic)
					if engine.LastSeq() != before {
						t.Fatal("refusal appended events", engine.EventsAfter(before, 0))
					}
					return
				}
				var output map[string]any
				peer.ok("send_back_plan", args, &output)
				assertPlanToolEvents(t, engine, before, output, "plan_declined", flow.EvFlagResolved, flow.EvPlanDeclined)
				assertPendingDeclined(t, writeScenario{env: env, engine: engine}, before, "Needs more detail", revision)
				if flags := env.board().Flags; len(flags) != 1 || flags[0].Question != "Separate question" {
					t.Fatal(flags)
				}
			})
		}
	}
}

func boardResponse(t *testing.T, board api.Board) *http.Response {
	t.Helper()
	response := httptest.NewRecorder()
	if err := json.NewEncoder(response).Encode(board); err != nil {
		t.Error(err)
	}
	return response.Result()
}

func TestMCPPlanningConfirmationConflicts(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, variant := range []string{"start status", "authored scope", "authored removed", "authored added", "authored intake", "drop status", "drop run", "drop revision", "pending send-back revision"} {
			t.Run(version+"/"+variant, func(t *testing.T) {
				env, engine := newWriteEnv(t)
				ctx := t.Context()
				specs := []flow.SliceSpec{{Title: "Export API", Repo: "acme/app", Criteria: []string{"Keep record order"}}}
				entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(2)}
				if strings.HasPrefix(variant, "authored ") && variant != "authored added" {
					entry.Slices = specs
				}
				check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
				if variant == "authored intake" {
					check(engine.IntakeBacklog(ctx, "operator", "", "default", []flow.BacklogItem{entry}))
				} else {
					check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{entry}))
				}
				tool := "start_plan"
				args := map[string]any{"item_id": "I1"}
				if strings.HasPrefix(variant, "drop") || variant == "pending send-back revision" {
					tool = "drop_plan"
					check(engine.StartPlan(ctx, "pat", "", "", "I1"))
				}
				if strings.HasSuffix(variant, "revision") {
					check(engine.ProposePlan(ctx, "planner", "", "I1", specs, ""))
				}
				if variant == "pending send-back revision" {
					tool, args["reason"] = "send_back_plan", "Needs detail"
				}
				oldRevision := env.board().Items[0].ProposalRevision
				var changed atomic.Bool
				var afterChange atomic.Int64
				deps := env.deps()
				transport := deps.HTTP.Transport
				deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost {
						t.Errorf("stale confirmation sent POST %s", req.URL.Path)
					}
					if strings.HasPrefix(variant, "authored ") && variant != "authored intake" && req.URL.Path == "/v1/board" && changed.Load() {
						board := env.board()
						switch variant {
						case "authored scope":
							board.Items[0].PlannedSlices[0].Criteria[0] = "Sort records"
						case "authored removed":
							board.Items[0].PlannedSlices = nil
						case "authored added":
							board.Items[0].PlannedSlices = specs
						}
						return boardResponse(t, board), nil
					}
					return transport.RoundTrip(req)
				})}
				peer := startMCPWith(t, deps, mcpClientOptions{version: version, elicit: func(formCtx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					var err error
					switch variant {
					case "start status":
						_, err = engine.StartPlan(ctx, "pat", "", "", "I1")
					case "authored intake":
						entry.PRs = []string{"acme/app#7"}
						_, err = engine.IntakeBacklog(ctx, "operator", "intake-pr", "default", []flow.BacklogItem{entry})
					case "drop status":
						_, err = engine.DropPlan(ctx, "pat", "", "I1")
					case "drop run":
						_, err = engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1")
					case "drop revision", "pending send-back revision":
						_, err = engine.ProposePlan(ctx, "planner", "", "I1", specs, "")
					}
					if err != nil {
						return nil, err
					}
					afterChange.Store(engine.LastSeq())
					changed.Store(true)
					return acceptMCP(formCtx, request)
				}}, mcpArgs("pat", "--write")...)
				result, err := peer.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
				assertToolError(t, result, err, "conflict", 409)
				if !changed.Load() || engine.LastSeq() != afterChange.Load() {
					t.Fatal("stale confirmation wrote or did not prompt")
				}
				if variant == "authored intake" {
					if item := env.board().Items[0]; item.Status != flow.ItemReady || len(item.PRs) != 1 || len(item.Proposal) != 0 {
						t.Fatal(item)
					}
				}
				if strings.HasSuffix(variant, "revision") {
					if item := env.board().Items[0]; item.ProposalRevision <= oldRevision || item.Status != flow.ItemPlanning || len(item.Proposal) != 1 {
						t.Fatal(item)
					}
				}
			})
		}
	}
}

func TestMCPPendingSendBackClosesOpenPlanningRun(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		t.Run(version, func(t *testing.T) {
			scenario := writeFixture(t, "pending_decline")
			events := scenario.engine.EventsAfter(0, 0)
			now := time.Now().UTC()
			claim, err := json.Marshal(map[string]any{
				"item_id": "I1", "run_id": "R1", "runner_id": "laptop", "workstream": "default", "lease_until": now.Add(time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			events = append(events, flow.Event{ID: "seed-open-planning-run", Type: flow.EvPlanClaimed, Actor: "planner", At: now, Data: claim})
			log := store.NewMemory()
			if _, err := log.Append(t.Context(), events); err != nil {
				t.Fatal(err)
			}
			engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), log, nil)
			if err != nil {
				t.Fatal(err)
			}
			scenario.engine = engine
			scenario.env.http = &http.Client{Transport: handlerTransport{api.Handler(engine)}}
			board := scenario.env.board()
			if len(board.PlanRuns) != 1 || board.Items[0].PlanRunID != "R1" || len(board.Flags) != 1 {
				t.Fatal(board.PlanRuns, board.Items[0], board.Flags)
			}
			before := engine.LastSeq()
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{version: version, elicit: acceptMCP}, mcpArgs("pat", "--write")...)
			var output map[string]any
			peer.ok("send_back_plan", scenario.args, &output)
			assertPlanToolEvents(t, engine, before, output, "plan_declined", flow.EvRunClosed, flow.EvFlagResolved, flow.EvPlanDeclined)
			assertPendingDeclined(t, scenario, before, "Draft", board.Items[0].ProposalRevision)
			var resolution struct {
				FlagID string `json:"flag_id"`
			}
			if err := json.Unmarshal(engine.EventsAfter(before, 0)[1].Data, &resolution); err != nil || resolution.FlagID != board.Flags[0].ID {
				t.Fatal(resolution, err)
			}
		})
	}
}

func TestMCPWriteConflicts(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, test := range []string{"stale approval", "approval re-proposed", "send-back re-proposed", "owner moves at POST", "sign-off replaced"} {
			t.Run(version+"/"+test, func(t *testing.T) {
				tool := "approve_plan"
				switch test {
				case "send-back re-proposed":
					tool = "send_back_plan"
				case "owner moves at POST":
					tool = "answer_ask"
				case "sign-off replaced":
					tool = "sign_off_release"
				}
				scenario := writeFixture(t, tool)
				eng := scenario.engine
				deps := scenario.env.deps()
				var checkpoint atomic.Int64
				checkpoint.Store(eng.LastSeq())
				var replacement atomic.Value
				var resolves atomic.Int32
				deps.HTTP = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/resolve") {
						resolves.Add(1)
						if test == "owner moves at POST" {
							if _, err := eng.SetOwner(request.Context(), "pat", "", "I1", "sam"); err != nil {
								return nil, err
							}
						}
					}
					return scenario.env.http.Transport.RoundTrip(request)
				})}
				if test == "stale approval" {
					scenario.args["revision"] = scenario.args["revision"].(int64) + 1
				} else if test == "send-back re-proposed" {
					delete(scenario.args, "revision")
				}
				original := scenario.env.board().Items[0].AutoApproval
				peer := startMCPWith(t, deps, mcpClientOptions{version: version,
					elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						switch test {
						case "stale approval":
							t.Error("stale approval offered a form")
						case "approval re-proposed":
							if _, err := eng.ProposePlan(ctx, "planner", "", "I1", writeSpec, ""); err != nil {
								return nil, err
							}
						case "send-back re-proposed":
							if _, err := eng.SendBackPlan(ctx, "pat", "", "I1", "Changed elsewhere"); err != nil {
								return nil, err
							}
							if _, err := eng.ProposePlan(ctx, "planner", "", "I1", writeSpec, ""); err != nil {
								return nil, err
							}
							if _, err := eng.ApprovePlan(ctx, "pat", "", "I1", nil); err != nil {
								return nil, err
							}
							eng.View(func(state *flow.State) { state.Items["I1"].AutoApproval = original })
						case "sign-off replaced":
							if _, err := eng.ReleaseDone(ctx, "pat", "", "I1"); err != nil {
								return nil, err
							}
							if _, err := eng.RaiseFlag(ctx, "releaser", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify the replacement report", "pat"); err != nil {
								return nil, err
							}
							eng.View(func(state *flow.State) {
								for _, flag := range state.Inbox("pat") {
									replacement.Store(flag.ID)
									state.Items["I1"].ReleaseSignoff = flag.ID
								}
							})
						}
						checkpoint.Store(eng.LastSeq())
						return acceptMCP(ctx, request)
					}}, mcpArgs("pat", "--write")...)
				out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: scenario.args})
				assertToolError(t, out, err, "conflict", 409)
				assertNoWrite(t, scenario, checkpoint.Load())
				switch test {
				case "send-back re-proposed":
					if !strings.Contains(out.Content[0].(*mcp.TextContent).Text, "the confirmed details changed") {
						t.Fatal(out.Content)
					}
				case "owner moves at POST":
					flags := scenario.env.board().Flags
					if resolves.Load() != 1 || len(flags) != 1 || flags[0].ID != scenario.target || flags[0].Owner != "sam" {
						t.Fatal(flags, resolves.Load())
					}
				case "sign-off replaced":
					flags := scenario.env.board().Flags
					if resolves.Load() != 0 || len(flags) != 1 || flags[0].ID != replacement.Load() || flags[0].ID == scenario.target {
						t.Fatal(flags, replacement.Load(), resolves.Load())
					}
				}
			})
		}
	}
}

func TestMCPAnswerAndSendBackRefusals(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, test := range []struct{ kind, tool, actor, reason string }{
			{"review", "answer_ask", "pat", "review the PR on GitHub — it closes by itself"},
			{"reply", "answer_ask", "pat", flow.ReplyAskRefusal("/metronome fix")},
			{"approve_plan", "answer_ask", "pat", "use approve_plan or send_back_plan"},
			{"merge_pr", "answer_ask", "pat", "use merge_pr"},
			{"sign_off_release", "answer_ask", "pat", "use sign_off_release"},
			{"closed", "answer_ask", "pat", "not open"},
			{"send_back_pr", "send_back_plan", "pat", "slice I1.1 has a PR"},
		} {
			t.Run(version+"/"+test.tool+"/"+test.kind+"/"+test.actor, func(t *testing.T) {
				kind := test.kind
				if kind == "closed" {
					kind = "answer_ask"
				}
				scenario := writeFixture(t, kind)
				if test.kind == "closed" {
					_, err := scenario.engine.ResolveFlag(t.Context(), "pat", "", scenario.target, "Already answered")
					if err != nil {
						t.Fatal(err)
					}
				}
				args := map[string]any{"ask_id": scenario.target, "answer": "CSV"}
				if test.tool == "send_back_plan" {
					args = map[string]any{"item_id": "I1", "reason": "Needs detail"}
					if test.kind == "send_back_pr" {
						args = scenario.args
					}
				} else if test.kind == "approve_plan" {
					args["ask_id"] = scenario.env.board().Flags[0].ID
				}
				before := scenario.engine.LastSeq()
				deps := scenario.env.deps()
				transport := deps.HTTP.Transport
				deps.HTTP = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost {
						t.Errorf("ineligible write sent POST %s", request.URL.Path)
					}
					return transport.RoundTrip(request)
				})}
				peer := startMCPWith(t, deps, mcpClientOptions{version: version,
					elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						t.Error("ineligible write opened a form")
						return acceptMCP(ctx, request)
					}}, mcpArgs(test.actor, "--write")...)
				peer.fails(test.tool, args, test.reason)
				assertNoWrite(t, scenario, before)
			})
		}
	}
}

func TestReplyAskInboxAndCLIAnswer(t *testing.T) {
	scenario := writeFixture(t, "reply")
	env := scenario.env
	inbox := env.ok("pat", "inbox", "pat")
	for _, text := range []string{scenario.target, "reply", "https://example.com/acme/app/pull/7#first", "https://example.com/acme/app/pull/7#second"} {
		if !strings.Contains(inbox, text) {
			t.Fatal(inbox)
		}
	}
	before := scenario.engine.LastSeq()
	if output, code := env.run("pat", "answer", scenario.target, "done"); code != 1 || !strings.Contains(output, flow.ReplyAskRefusal("/metronome fix")) || scenario.engine.LastSeq() != before {
		t.Fatal(output, code)
	}
	if output := env.ok("operator", "workstream", "set", "default", "--hold-ask-after", "0"); !strings.Contains(output, `"answer":"hold asks turned off"`) {
		t.Fatal(output)
	}
	if inbox := env.ok("pat", "inbox", "pat"); strings.Contains(inbox, scenario.target) || strings.Contains(inbox, "https://example.com/") {
		t.Fatal(inbox)
	}
}

func assertConfirmedWrite(t *testing.T, scenario writeScenario, kind string, after int64, output map[string]any) {
	t.Helper()
	if kind == "merge_pr" {
		log := scenario.fake.log(t)
		if output["status"] != "merged" || output["sha"] != "ca8061f07b5114e99b114023e6bf6e0b97a5ad06" || strings.Count(log, "<-X>|<PUT>") != 1 ||
			!strings.Contains(log, "<repos/acme/app/pulls/7/merge>|<-f>|<sha="+mcpMergeHead+">|<-f>|<merge_method=merge>") || len(scenario.engine.EventsAfter(after, 0)) != 0 {
			t.Fatalf("merge: %+v; gh log: %s", output, log)
		}
		return
	}
	var payloads []map[string]any
	for _, event := range scenario.engine.EventsAfter(after, 0) {
		if event.Type != scenario.event {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["item_id"] == scenario.target || payload["flag_id"] == scenario.target {
			payloads = append(payloads, payload)
		}
	}
	if len(payloads) != 1 {
		t.Fatalf("target events: %+v", payloads)
	}
	payload := payloads[0]
	switch kind {
	case "answer_ask", "notice":
		if payload["answer"] != "Edited in form" || payload["owner"] != "pat" {
			t.Fatal(payload)
		}
		if kind == "notice" {
			item := scenario.env.board().Items[0]
			if item.AutoApproval == nil {
				t.Fatal("answering notice removed auto-approval")
			}
			_, err := scenario.engine.SendBackPlanAtRevision(t.Context(), "pat", "", item.ID, "Still possible", &item.ProposalRevision)
			if err != nil {
				t.Fatal(err)
			}
		}
	case "sign_off_release":
		if payload["answer"] != "Signed off" || scenario.env.board().Items[0].Status != flow.ItemDone {
			t.Fatal(payload)
		}
	case "approve_plan", "send_back_plan":
		if payload["revision"] != float64(scenario.args["revision"].(int64)) ||
			(kind == "approve_plan" && payload["confirmed_tier"] != float64(2)) ||
			(kind == "send_back_plan" && payload["reason"] != "Edited in form") {
			t.Fatal(payload)
		}
	}
}

func TestMCPInvalidConfirmation(t *testing.T) {
	for _, tool := range []string{"answer_ask", "merge_pr", "drop_slice"} {
		for _, test := range []string{"missing", "false", "string", "unknown", "no state", "reused", "changed args"} {
			t.Run(tool+"/"+test, func(t *testing.T) {
				scenario := writeFixture(t, tool)
				peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{disableMRTR: true,
					caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}}, mcpArgs("pat", "--write")...)
				before := scenario.engine.LastSeq()
				params := &mcp.CallToolParams{Name: tool, Arguments: scenario.args}
				if test != "unknown" && test != "no state" {
					first, err := peer.session.CallTool(t.Context(), params)
					if err != nil || first.IsError || first.RequestState == "" || first.InputRequests["confirm"] == nil {
						t.Fatalf("expected input request: %+v, %v", first, err)
					}
					params.RequestState = first.RequestState
				}
				response := &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
				params.InputResponses = mcp.InputResponseMap{"confirm": response}
				switch test {
				case "missing":
					response.Content = nil
				case "false":
					response.Content["confirm"] = false
				case "string":
					response.Content["confirm"] = "true"
				case "unknown":
					params.RequestState = "unknown"
				case "reused":
					response.Action, response.Content = "decline", nil
					result, err := peer.session.CallTool(t.Context(), params)
					if err != nil || result.IsError {
						t.Fatal(result, err)
					}
					response.Action, response.Content = "accept", map[string]any{"confirm": true}
				case "changed args":
					changed := maps.Clone(scenario.args)
					changed["ask_id"] = "different"
					if tool == "drop_slice" {
						delete(changed, "ask_id")
						changed["slice_id"] = "different"
					}
					params.Arguments = changed
				}
				result, err := peer.session.CallTool(t.Context(), params)
				assertToolError(t, result, err, "invalid_confirmation", 400)
				assertNoWrite(t, scenario, before)
			})
		}
	}
	t.Run("legacy handler missing confirmation", func(t *testing.T) {
		scenario := writeFixture(t, "answer_ask")
		before := scenario.engine.LastSeq()
		peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{version: "2025-11-25",
			elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{}}, nil
			}}, mcpArgs("pat", "--write")...)
		if result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "answer_ask", Arguments: scenario.args}); err == nil {
			t.Fatal("expected call error", result)
		}
		assertNoWrite(t, scenario, before)
	})
}

func TestMCPInbox(t *testing.T) {
	for _, kind := range []string{"answer_ask", "notice", "notice_with_pr", "approve_plan", "sign_off_release", "merge_pr", "review"} {
		t.Run(kind, func(t *testing.T) {
			scenario := writeFixture(t, kind)
			_, err := scenario.engine.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Not yours", "someone-else")
			if err != nil {
				t.Fatal(err)
			}
			peer := startMCP(t, scenario.env.deps(), mcpArgs("pat")...)
			var output struct {
				Actor, Notice string
				Asks          []struct {
					ID, Type, Question string
					Tool               *string
					Subject            flow.Subject
					ItemID             string   `json:"item_id"`
					SliceID            string   `json:"slice_id"`
					Other              []string `json:"other_tools"`
					Revision           int64    `json:"proposal_revision"`
					Decisions          []struct {
						Question, Assumed, Answer string
						AnsweredBy                string `json:"answered_by"`
					}
				}
			}
			peer.ok("my_inbox", nil, &output)
			board := scenario.env.board()
			index := slices.IndexFunc(board.Flags, func(flag flow.Flag) bool { return flag.Owner == "pat" })
			if index < 0 || output.Actor != "pat" || len(output.Asks) != 1 || !strings.Contains(output.Notice, "--write") {
				t.Fatal(output, board.Flags)
			}
			flag, ask := board.Flags[index], output.Asks[0]
			tool := kind
			var other []string
			var revision int64
			question := flag.Question
			switch kind {
			case "notice", "approve_plan":
				other, revision = []string{"send_back_plan"}, board.Items[0].ProposalRevision
				if kind == "notice" {
					tool = "answer_ask"
				}
			case "notice_with_pr":
				tool, revision = "answer_ask", board.Items[0].ProposalRevision
				question = strings.Replace(question, "Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back I1 --reason TEXT.", "Answer to acknowledge.", 1)
			}
			if kind == "notice" || kind == "notice_with_pr" {
				if len(ask.Decisions) != 1 || ask.Decisions[0].Question != "Which format?" || ask.Decisions[0].Assumed != "CSV" || ask.Decisions[0].Answer != "CSV" || ask.Decisions[0].AnsweredBy != "metronome" || !strings.Contains(ask.Question, "Which format?\n   Answer: CSV") {
					t.Fatal(ask)
				}
			}
			sliceID := ""
			if kind == "merge_pr" || kind == "review" {
				sliceID = "I1.1"
			}
			var wantTool *string
			if kind != "review" {
				wantTool = &tool
			}
			if ask.ID != flag.ID || ask.Type != string(flag.Ask) || ask.Subject != flag.Subject || ask.Question != question || !reflect.DeepEqual(ask.Tool, wantTool) || ask.Revision != revision ||
				ask.ItemID != "I1" || ask.SliceID != sliceID || !reflect.DeepEqual(ask.Other, other) {
				t.Fatal(ask, flag)
			}
		})
	}
	t.Run("escaped actor", func(t *testing.T) {
		e := newEnv(t)
		deps := e.deps()
		paths := make(chan string, 1)
		deps.HTTP = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if strings.HasPrefix(request.URL.Path, "/v1/inbox/") {
				paths <- request.URL.EscapedPath()
			}
			return e.http.Transport.RoundTrip(request)
		})}
		peer := startMCP(t, deps, mcpArgs("pat/../x")...)
		peer.ok("my_inbox", nil, nil)
		if len(paths) != 1 || <-paths != "/v1/inbox/pat%2F..%2Fx" {
			t.Fatal("inbox actor was not path-escaped")
		}
	})
}

func (s writeScenario) advanceBoard(t *testing.T) {
	t.Helper()
	before := s.engine.LastSeq()
	result, err := s.engine.CreateWorkstream(t.Context(), "operator", "", fmt.Sprintf("advance-board-%d", before), flow.PartialLimits{})
	mustWrite(t, result, err)
	if s.engine.LastSeq() == before {
		t.Fatal("board did not advance")
	}
}

func TestMCPAutoMergeHoldIsInformational(t *testing.T) {
	scenario := writeFixture(t, "review")
	scenario.engine.View(func(s *flow.State) { s.Flags[scenario.target].Ask = flow.AskAutoMergeHold })
	scenario.advanceBoard(t)
	peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: acceptMCP}, mcpArgs("pat", "--write")...)
	var output struct {
		Asks []struct {
			ID   string
			Tool string
		}
	}
	peer.ok("my_inbox", nil, &output)
	if len(output.Asks) != 1 || output.Asks[0].Tool != "" {
		t.Fatal(output)
	}
	before := scenario.engine.LastSeq()
	peer.fails("answer_ask", map[string]any{"ask_id": scenario.target, "answer": "yes"}, "merge veto")
	if before != scenario.engine.LastSeq() {
		t.Fatal("answering a hold changed state")
	}
	if code := peer.close(); code != 0 {
		t.Fatal(code, peer.stderr.String())
	}
}

func TestMCPDropPlanListsAutoMergeHold(t *testing.T) {
	scenario := writeFixture(t, "review")
	scenario.engine.View(func(s *flow.State) {
		s.Flags[scenario.target].Ask = flow.AskAutoMergeHold
		s.Items["I1"].Status = flow.ItemPlanning
	})
	scenario.advanceBoard(t)
	seen := false
	peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		seen = true
		if !strings.Contains(req.Params.Message, "Ask to close: "+scenario.target+" (auto_merge_hold, slice/I1.1") {
			t.Error(req.Params.Message)
		}
		return &mcp.ElicitResult{Action: "cancel"}, nil
	}}, mcpArgs("pat", "--write")...)
	peer.ok("drop_plan", map[string]any{"item_id": "I1"}, nil)
	if !seen {
		t.Fatal("missing confirmation")
	}
	if code := peer.close(); code != 0 {
		t.Fatal(code, peer.stderr.String())
	}
}

func TestMCPContributorAnswersAnotherPersonsAsk(t *testing.T) {
	scenario := writeFixture(t, "answer_ask")
	if _, err := scenario.engine.AddCollaborator(t.Context(), "operator", "", "default", "sam"); err != nil {
		t.Fatal(err)
	}
	deps := scenario.env.deps()
	transport := deps.HTTP.Transport
	var owner string
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/resolve") {
			var body api.AnswerRequest
			data, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &body); err != nil {
				t.Fatal(err)
			}
			owner = body.Owner
			req.Body = io.NopCloser(bytes.NewReader(data))
		}
		return transport.RoundTrip(req)
	})}
	peer := startMCPWith(t, deps, mcpClientOptions{elicit: acceptMCP}, mcpArgs("sam", "--write")...)
	_, failed := peer.call("answer_ask", scenario.args)
	if failed || owner != "pat" {
		t.Fatalf("failed=%v, posted owner=%q", failed, owner)
	}
	for _, event := range scenario.engine.EventsAfter(0, 100) {
		if event.Type == flow.EvFlagResolved && event.Actor == "sam" {
			return
		}
	}
	t.Fatal("contributor answer was not recorded")
}

func TestMCPContributorCannotMergeOrSignoffOthersAsk(t *testing.T) {
	for _, kind := range []string{"merge_pr", "sign_off_release"} {
		t.Run(kind, func(t *testing.T) {
			scenario := writeFixture(t, kind)
			if _, err := scenario.engine.AddCollaborator(t.Context(), "operator", "", "default", "sam"); err != nil {
				t.Fatal(err)
			}
			before := scenario.engine.LastSeq()
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				t.Fatal("opened confirmation for someone else's ask")
				return nil, nil
			}}, mcpArgs("sam", "--write")...)
			peer.fails(kind, scenario.args, "not owned")
			if scenario.fake != nil && scenario.fake.log(t) != "" {
				t.Fatal("GitHub was called before ask authorization")
			}
			assertNoWrite(t, scenario, before)
		})
	}
}

func TestMCPFixForwardReleasePermissions(t *testing.T) {
	for _, role := range []string{"unroled owner", "visitor", "collaborator", "other workstream", "active owner", "named approver", "operator", "revoked during confirmation"} {
		t.Run(role, func(t *testing.T) {
			var offset atomic.Int64
			clock := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
			e, eng := newWriteEnvAt(t, clock)
			seedReleaseWithApprover(e, "approver")
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			check(eng.ClaimRelease(t.Context(), "runner", "", flow.ReleaseClaimRequest{Runner: "release", Item: "I1"}))
			check(eng.ReportRelease(t.Context(), "runner", "", "R2", flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}))
			check(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
			check(eng.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
			check(eng.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
			check(eng.SyncBacklog(t.Context(), "other-owner", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "other-owner"}}))
			check(eng.ClaimPlan(t.Context(), "lee", "", "planner", "other", "I2"))
			if role == "active owner" || role == "revoked during confirmation" {
				check(eng.AddCollaborator(t.Context(), "operator", "", "default", "pat"))
			}
			storage := store.NewMemory()
			if _, err := storage.Append(t.Context(), eng.EventsAfter(0, 0)); err != nil {
				t.Fatal(err)
			}
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"operator"}
			var err error
			eng, err = flow.NewEngine(t.Context(), cfg, storage, clock)
			if err != nil {
				t.Fatal(err)
			}
			e.http = &http.Client{Transport: handlerTransport{api.Handler(eng)}}
			actor := map[string]string{"visitor": "visitor", "collaborator": "sam", "other workstream": "lee", "named approver": "approver", "operator": "operator"}[role]
			if actor == "" {
				actor = "pat"
			}
			snapshot := func() string {
				var data []byte
				eng.View(func(st *flow.State) { data, _ = json.Marshal(st) })
				return string(data)
			}
			var before atomic.Int64
			var state atomic.Value
			before.Store(eng.LastSeq())
			state.Store(snapshot())
			options := confirmingClient(t, func(*mcp.ElicitRequest) {
				if role == "revoked during confirmation" {
					check(eng.RemoveCollaborator(t.Context(), "operator", "", "default", "pat"))
				}
				offset.Store(int64(2 * cfg.Lease))
				before.Store(eng.LastSeq())
				state.Store(snapshot())
			}, nil)
			peer := startMCPWith(t, e.deps(), options, mcpArgs(actor, "--write")...)
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "fix_forward_release", Arguments: map[string]any{"item_id": "I1", "reason": "Patch the failure"}})
			if role == "active owner" || role == "named approver" || role == "operator" {
				if err != nil || result.IsError || eng.LastSeq() == before.Load() {
					t.Fatal(result, err)
				}
				eng.View(func(st *flow.State) {
					if it := st.Items["I1"]; it.Status != flow.ItemExecuting || !it.AmendPending() {
						t.Fatal(it)
					}
				})
			} else {
				assertToolError(t, result, err, "forbidden", 403)
				if eng.LastSeq() != before.Load() || snapshot() != state.Load().(string) {
					t.Fatal("refused MCP choice changed state or expired a lease")
				}
			}
		})
	}
}

func TestMCPFixForwardReleaseRunTokenRefused(t *testing.T) {
	e, eng := newWriteEnv(t)
	seedRelease(e)
	claim, err := eng.ClaimRelease(t.Context(), "runner", "", flow.ReleaseClaimRequest{Runner: "release", Item: "I1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_RUN_TOKEN", claim.RunToken)
	before := eng.LastSeq()
	peer := startMCP(t, e.deps(), mcpArgs("runner")...)
	result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "fix_forward_release", Arguments: map[string]any{"item_id": "I1", "reason": "Patch the failure"}})
	if err == nil && (result == nil || !result.IsError) {
		t.Fatal("run token reached fix_forward_release", result)
	}
	if eng.LastSeq() != before {
		t.Fatal("run token wrote events")
	}
}
