package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type itemWriteTest struct {
	tool, path, body, status, action string
	args                             map[string]any
	shown, hidden                    []string
	form, beforePost                 func() error
	conflict, forbidden, noForm      bool
	actor                            string
}

func runItemWrite(t *testing.T, env *env, version string, test itemWriteTest) *mcp.CallToolResult {
	t.Helper()
	deps := env.deps()
	actor := test.actor
	if actor == "" {
		actor = "pat"
	}
	transport := deps.HTTP.Transport
	posts := make(chan string, 4)
	forms := make(chan string, 4)
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/v1/proposals") {
			t.Error("unexpected proposal lookup")
		}
		if req.Method == http.MethodPost {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			posts <- req.URL.Path + " " + string(body)
			if test.beforePost != nil {
				if err := test.beforePost(); err != nil {
					return nil, err
				}
			}
		}
		return transport.RoundTrip(req)
	})}
	peer := startMCPWith(t, deps, mcpClientOptions{version: version, elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		forms <- request.Params.Message
		if test.form != nil {
			if err := test.form(); err != nil {
				return nil, err
			}
		}
		if test.action != "" {
			return &mcp.ElicitResult{Action: test.action}, nil
		}
		if test.tool == "ask_question" {
			schema, err := json.Marshal(request.Params.RequestedSchema)
			var actual, want any
			expected := strings.Replace(confirmSchemaJSON("question"), `"Draft"`, `"Draft?"`, 1)
			if err != nil || json.Unmarshal(schema, &actual) != nil || json.Unmarshal([]byte(expected), &want) != nil || !reflect.DeepEqual(actual, want) {
				t.Errorf("question not editable: %s (%v)", schema, err)
			}
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true, "question": "Edited?"}}, nil
		}
		return acceptMCP(ctx, request)
	}}, mcpArgs(actor, "--write")...)
	result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool, Arguments: test.args})
	if err != nil {
		t.Fatal(err)
	}
	if test.path == "" {
		if len(posts) != 0 {
			t.Fatal("unexpected POST", <-posts)
		}
	} else if len(posts) != 1 {
		t.Fatalf("want one POST, got %d: %+v", len(posts), result)
	} else if posted := <-posts; posted != test.path+" "+test.body {
		t.Fatalf("POST %s, want %s %s", posted, test.path, test.body)
	}
	if test.noForm {
		if !result.IsError || len(forms) != 0 {
			t.Fatal(result, len(forms))
		}
	} else {
		if len(forms) != 1 {
			t.Fatalf("want one form, got %d: %+v", len(forms), result)
		}
		message := <-forms
		for _, text := range test.shown {
			if !strings.Contains(message, text) {
				t.Errorf("form missing %q: %s", text, message)
			}
		}
		for _, text := range test.hidden {
			if strings.Contains(message, text) {
				t.Errorf("unexpected %q in form: %s", text, message)
			}
		}
	}
	if test.conflict {
		assertToolError(t, result, nil, "conflict", 409)
	} else if test.forbidden {
		assertToolError(t, result, nil, "forbidden", 403)
	} else if !test.noForm {
		output, _ := result.StructuredContent.(map[string]any)
		if result.IsError || output["status"] != test.status && test.status != "" || output["changed"] != (test.status != "") {
			t.Fatalf("unexpected result: %+v", result)
		}
		if test.action != "" && output["outcome"] != map[string]string{"decline": "declined", "cancel": "cancelled"}[test.action] {
			t.Fatal(output)
		}
		if test.action == "" && test.status == "" && !reflect.DeepEqual(output["events"], []any{}) {
			t.Fatal(output)
		}
	}
	if peer.close() != 0 {
		t.Fatal(peer.stderr.String())
	}
	return result
}

func TestMCPItemWriteAuthorization(t *testing.T) {
	for _, scenario := range []struct{ tool, actor, route, body string }{
		{"finish_release", "outsider", "release-done", `{"expected_wait":{"kind":"unclaimed"}}`},
		{"finish_release", "approver", "release-done", `{"expected_wait":{"kind":"verify","flag_id":"F1"}}`},
		{"assign_runner", "outsider", "assign", `{"runner":"new"}`},
		{"unassign_runner", "outsider", "unassign", `{}`},
	} {
		t.Run(scenario.tool+"/"+scenario.actor, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			ctx := t.Context()
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			args := map[string]any{"item_id": "I1"}
			body := scenario.body
			if scenario.tool == "finish_release" {
				seedReleaseWithApprover(env, "approver")
				if scenario.actor == "approver" {
					check(engine.ClaimRelease(ctx, "releaser", "", flow.ReleaseClaimRequest{Item: "I1", Runner: "deploy"}))
					check(engine.ReportRelease(ctx, "releaser", "", "R2", flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/releases/42"}))
					engine.View(func(s *flow.State) {
						item := s.Items["I1"]
						if item.Approver != scenario.actor || item.ReleaseSignoff == "" {
							t.Fatal(item)
						}
						body = fmt.Sprintf(`{"expected_wait":{"kind":"verify","flag_id":%q}}`, item.ReleaseSignoff)
					})
				}
			} else {
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
				if scenario.tool == "assign_runner" {
					args["runner"] = "new"
				} else {
					check(engine.Assign(ctx, "pat", "", "I1", "old"))
				}
			}
			before := engine.LastSeq()
			runItemWrite(t, env, "2025-11-25", itemWriteTest{tool: scenario.tool, args: args, actor: scenario.actor,
				path: "/v1/items/I1/" + scenario.route, body: body, forbidden: true})
			if engine.LastSeq() != before {
				t.Fatal("forbidden write appended events")
			}
		})
	}
}

func TestMCPItemOwnerConfirmation(t *testing.T) {
	for _, variant := range []string{"success", "pending proposal", "former owner", "same owner", "decline", "cancel"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			ctx := t.Context()
			env.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"}, []flow.SliceSpec{{Title: "API", Repo: "acme/app"}})
			item := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
			slice := flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			check(raiseItemAsk(ctx, engine, item, "Item question?", "pat"))
			check(raiseItemAsk(ctx, engine, slice, "Slice question?", "pat"))
			check(raiseItemAsk(ctx, engine, slice, "Excluded question?", "lee"))
			var proposalID string
			if variant == "pending proposal" {
				var flagID string
				for _, ask := range env.board().Flags {
					if ask.Question == "Item question?" {
						flagID = ask.ID
						break
					}
				}
				result, err := engine.ProposeAction(flow.WithAuth(ctx, "https://login.example.com", "bot-id"), "bot", "", flow.ProposalRequest{
					Kind: flow.ProposalAnswer, FlagID: flagID, Args: json.RawMessage(`{"answer":"Use JSON"}`),
				})
				check(result, err)
				proposalID = result.ProposalID
				if proposalID == "" {
					t.Fatal("missing pending proposal ID")
				}
			}
			before := engine.LastSeq()
			test := itemWriteTest{tool: "change_owner", args: map[string]any{"item_id": "I1", "owner": "sam"},
				shown:  []string{`"Export" (I1, executing)`, "Current owner: pat", "New owner: sam", "on item I1", "on slice I1.1", "Item question?", "Slice question?", "close as stale"},
				hidden: []string{"Excluded question?"}}
			switch variant {
			case "same owner":
				test.noForm, test.args["owner"] = true, "pat"
			case "decline", "cancel":
				test.action = variant
			default:
				test.path, test.body = "/v1/items/I1/owner", `{"owner":"sam","expected_owner":"pat"}`
				test.status = "owner_changed"
				if variant == "former owner" {
					test.conflict = true
					test.beforePost = func() error {
						_, err := engine.SetOwner(ctx, "operator", "competing-owner", "I1", "lee")
						return err
					}
				}
			}
			result := runItemWrite(t, env, "", test)
			if proposalID != "" {
				output := result.StructuredContent.(map[string]any)
				if _, exists := output["proposal_id"]; exists {
					t.Fatalf("owner change returned a proposal ID: %+v", output)
				}
				engine.View(func(state *flow.State) {
					if proposal := state.Proposal(proposalID); proposal == nil || proposal.Status != "stale" {
						t.Errorf("owner change did not close proposal as stale: %+v", proposal)
					}
				})
			}
			owner := map[string]string{"success": "sam", "pending proposal": "sam", "former owner": "lee"}[variant]
			if owner == "" {
				owner = "pat"
				assertItemEventsAbsent(t, engine, before, flow.EvItemOwnerChanged, flow.EvActionClosed)
			}
			board := env.board()
			if board.Items[0].Owner != owner {
				t.Fatal(board.Items[0].Owner)
			}
			for _, ask := range board.Flags {
				if strings.Contains(ask.Question, "question?") && !strings.Contains(ask.Question, "Excluded") && ask.Owner != owner {
					t.Fatal(ask)
				}
			}
			if variant == "former owner" {
				changes := engine.EventsAfter(before, 0)
				if len(changes) != 1 || changes[0].Actor != "operator" || changes[0].Type != flow.EvItemOwnerChanged {
					t.Fatal(changes)
				}
			}
		})
	}
}

func TestMCPItemOwnerConfirmationKeepsHandAmendAsk(t *testing.T) {
	env := mcpDecisionPlan(t)
	env.ok("pat", "plan", "approve", "I1")
	env.ok("pat", "owner", "I1", "sam")
	revision := strconv.FormatInt(env.board().Items[0].DecisionRevision, 10)
	env.ok("sam", "plan", "decide", "I1", "--revision", revision, "--decide", "2=JSON")
	env.ok("sam", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1")
	patch := env.file("patch.json", []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}})
	env.ok("sam", "plan", "propose", "I1", "--run", "R1", "--slices", patch)
	env.ok("sam", "plan", "propose", "I1", "--approver", "pat", "--slices", patch)
	env.ok("sam", "owner", "I1", "pat")
	runItemWrite(t, env, "", itemWriteTest{
		tool: "change_owner", args: map[string]any{"item_id": "I1", "owner": "lee"},
		shown: []string{"Open asks that will move:\nNone visible"}, hidden: []string{"Approve the amend"},
		path: "/v1/items/I1/owner", body: `{"owner":"lee","expected_owner":"pat"}`, status: "owner_changed",
	})
}

func raiseItemAsk(ctx context.Context, engine *flow.Engine, subject flow.Subject, question, owner string) (flow.Result, error) {
	return engine.RaiseFlag(ctx, "planner", "", subject, flow.AskAnswer, question, owner)
}

func assertItemEventsAbsent(t *testing.T, engine *flow.Engine, after int64, types ...string) {
	t.Helper()
	for _, event := range engine.EventsAfter(after, 0) {
		if slices.Contains(types, event.Type) {
			t.Fatalf("unexpected %s: %s", event.Type, event.Data)
		}
	}
}

func TestMCPFinishReleaseConfirmation(t *testing.T) {
	for _, variant := range []string{"run", "verify", "unclaimed", "claimed during form", "verify replaced", "not releasing", "decline", "cancel"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			ctx := t.Context()
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			claim := func() error {
				_, err := engine.ClaimRelease(ctx, "releaser", "", flow.ReleaseClaimRequest{Item: "I1", Runner: "deploy"})
				return err
			}
			test := itemWriteTest{tool: "finish_release", args: map[string]any{"item_id": "I1"}}
			if variant == "not releasing" {
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
				test.noForm, test.conflict = true, true
			} else {
				seedRelease(env)
				switch variant {
				case "run", "verify", "verify replaced":
					if err := claim(); err != nil {
						t.Fatal(err)
					}
					if variant == "run" {
						check(raiseItemAsk(ctx, engine, flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, "Extra question?", "pat"))
					} else {
						check(engine.ReportRelease(ctx, "releaser", "", "R2", flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/releases/42"}))
					}
				}
				wait := env.board().Items[0].ReleaseWait
				test.shown = []string{`"Export" (I1, releasing)`, "closed as superseded"}
				if variant == "verify" || variant == "verify replaced" {
					test.shown = append(test.shown, "Verify ask "+wait.FlagID+" waiting on pat", `Outcome: "released"`, `Summary: "Verified"`, `Evidence: "https://example.com/releases/42"`)
				} else {
					test.hidden = []string{"Outcome:", "Summary:", "Evidence:"}
					if variant == "run" {
						test.shown = append(test.shown, "Release run R2 by deploy")
					} else {
						test.shown = append(test.shown, "No release runner is dispatching")
					}
				}
				switch variant {
				case "claimed during form":
					test.form, test.conflict = claim, true
				case "verify replaced":
					test.conflict = true
					test.form = func() error {
						// Raise the replacement through the engine so board caches see
						// a new state version, then wire the synthetic sign-off fixture.
						if _, err := engine.RaiseFlag(ctx, "releaser", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskVerify, "Verify replacement report", "pat"); err != nil {
							return err
						}
						engine.View(func(state *flow.State) {
							state.Flags[wait.FlagID].Closed = true
							for _, flag := range state.Inbox("pat") {
								if flag.Question == "Verify replacement report" {
									state.Items["I1"].ReleaseSignoff = flag.ID
								}
							}
						})
						return nil
					}
				case "decline", "cancel":
					test.action = variant
				default:
					body, err := json.Marshal(wait.Ref())
					if err != nil {
						t.Fatal(err)
					}
					test.path, test.body, test.status = "/v1/items/I1/release-done", `{"expected_wait":`+string(body)+`}`, "released"
				}
			}
			before := engine.LastSeq()
			runItemWrite(t, env, "", test)
			if test.path == "" {
				assertItemEventsAbsent(t, engine, before, flow.EvReleaseDone, flow.EvRunClosed, flow.EvFlagResolved)
			} else if item := env.board().Items[0]; item.Status != flow.ItemDone {
				t.Fatal(item)
			} else if variant == "run" {
				var types []string
				for _, event := range engine.EventsAfter(before, 0) {
					types = append(types, event.Type)
				}
				if !slices.Equal(types, []string{flow.EvRunClosed, flow.EvFlagResolved, flow.EvReleaseDone}) {
					t.Fatal(types)
				}
			}
		})
	}
}

func TestMCPAssignmentConfirmation(t *testing.T) {
	for _, tool := range []string{"assign_runner", "unassign_runner"} {
		for _, variant := range []string{"success", "noop", "stale", "decline", "cancel"} {
			t.Run(tool+"/"+variant, func(t *testing.T) {
				env, engine := newWriteEnv(t)
				ctx := t.Context()
				check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
				test := itemWriteTest{tool: tool, args: map[string]any{"item_id": "I1"}, shown: []string{`"Export" (I1, ready)`}}
				current := "Current runner: none"
				if tool == "assign_runner" {
					check(engine.Assign(ctx, "pat", "", "I1", "old"))
					current = "Current runner: old (assigned by pat)"
					runner := "new"
					if variant == "noop" {
						runner = "old"
					}
					test.args["runner"] = runner
					test.shown = append(test.shown, "New runner: "+runner)
					test.path, test.body = "/v1/items/I1/assign", fmt.Sprintf(`{"runner":%q}`, runner)
				} else {
					if variant != "noop" {
						check(engine.Assign(ctx, "pat", "", "I1", "old"))
						current = "Current runner: old (assigned by pat)"
					}
					test.shown = append(test.shown, "New runner: none")
					test.path, test.body = "/v1/items/I1/unassign", `{}`
				}
				test.shown = append(test.shown, current)
				before := engine.LastSeq()
				after := make(chan int64, 1)
				switch variant {
				case "success":
					test.status = map[string]string{"assign_runner": "assigned", "unassign_runner": "unassigned"}[tool]
				case "decline", "cancel":
					test.path, test.action = "", variant
				case "stale":
					test.path, test.conflict = "", true
					test.form = func() error {
						var err error
						if tool == "assign_runner" {
							_, err = engine.Assign(ctx, "operator", "", "I1", "old")
						} else {
							_, err = engine.StartPlan(ctx, "pat", "", "", "I1")
						}
						after <- engine.LastSeq()
						return err
					}
				}
				runItemWrite(t, env, "2025-11-25", test)
				if variant == "stale" {
					before = <-after
				}
				if variant != "success" {
					assertItemEventsAbsent(t, engine, before, flow.EvItemAssigned, flow.EvItemUnassigned)
				}
			})
		}
	}
}

func TestMCPAskQuestionConfirmation(t *testing.T) {
	for _, variant := range []string{"decide", "answer", "approve", "verify", "decline", "cancel", "planning run", "running slice", "missing subject", "both subjects", "unknown item", "unknown slice", "invalid type"} {
		t.Run(variant, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			ctx := t.Context()
			check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
			entry := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"}
			if variant == "planning run" {
				check(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{entry}))
				check(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
			} else {
				env.approvedItem(entry, []flow.SliceSpec{{Title: "API", Repo: "acme/app"}})
				if variant == "running slice" {
					check(engine.Claim(ctx, "builder", "", "laptop", "", "I1.1"))
				}
			}
			ask := flow.AskType(variant)
			if !ask.Valid() {
				ask = flow.AskAnswer
			}
			kind, id, owner := "item", "I1", "pat"
			test := itemWriteTest{tool: "ask_question", args: map[string]any{"type": string(ask), "question": "Draft?"}}
			if variant == "running slice" || variant == "verify" || variant == "unknown slice" {
				kind, id, owner = "slice", "I1.1", "sam"
				test.args["owner"] = owner
			}
			test.args[kind+"_id"] = id
			test.shown = []string{id, "Owner: " + owner, "Type: " + string(ask)}
			test.path, test.body = "/v1/flags", fmt.Sprintf(`{"subject":{"kind":%q,"id":%q},"ask":%q,"question":"Edited?","owner":%q}`, kind, id, ask, owner)
			switch variant {
			case "planning run", "running slice":
				test.conflict = true
			case "decline", "cancel":
				test.path, test.action = "", variant
			case "missing subject", "both subjects", "unknown item", "unknown slice", "invalid type":
				test.path, test.noForm = "", true
				switch variant {
				case "missing subject":
					test.args["item_id"] = " "
				case "both subjects":
					test.args["slice_id"] = "I1.1"
				case "invalid type":
					test.args["type"] = "review"
				default:
					test.args[kind+"_id"] = "X99"
				}
			default:
				test.status = "asked"
			}
			before := engine.LastSeq()
			result := runItemWrite(t, env, "", test)
			if test.status == "" {
				assertItemEventsAbsent(t, engine, before, flow.EvFlagRaised, flow.EvRunClosed)
				return
			}
			for _, event := range engine.EventsAfter(before, 0) {
				if event.Type == flow.EvFlagRaised {
					var raised struct {
						FlagID string `json:"flag_id"`
					}
					if err := json.Unmarshal(event.Data, &raised); err != nil || raised.FlagID == "" || raised.FlagID != result.StructuredContent.(map[string]any)["ask_id"] {
						t.Fatal(raised, result, err)
					}
					return
				}
			}
			t.Fatal("missing flag_raised")
		})
	}
}
