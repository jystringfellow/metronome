package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const decisionPlan = `{"slices":[{"title":"Export","repo":"acme/app"}],"decisions":[{"question":"Which label?","assumed":"Export"},{"question":"Which format?","options":["CSV","JSON"],"assumed":"CSV","affects":[1]}]}`

func TestPlanProposeParsing(t *testing.T) {
	const array = `[{"title":"Export","repo":"acme/app"}]`
	for _, path := range []string{"hand", "--run", "wrapped"} {
		t.Run(path, func(t *testing.T) {
			// The wrapped path sets the process environment through helper.
			if path != "wrapped" {
				t.Parallel()
			}
			for _, test := range []struct {
				name, input      string
				valid, decisions bool
			}{
				{"legacy array", array, true, false},
				{"trailing array input", array + ` {}`, path == "hand", false},
				{"decisions object", decisionPlan, true, true},
				{"unknown field", strings.TrimSuffix(decisionPlan, "}") + `,"extra":true}`, false, false},
				{"unknown decision field", strings.Replace(decisionPlan, `"assumed":"CSV"`, `"assumed":"CSV","extra":true`, 1), false, false},
				{"trailing object input", decisionPlan + ` {}`, false, false},
				{"empty slices", `{"slices":[]}`, false, false},
				{"missing slices", `{"decisions":[]}`, false, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					if path != "wrapped" {
						t.Parallel()
					}
					env := newEnv(t)
					seedPlanning(env)
					var args []string
					if path == "wrapped" {
						args = append([]string{"run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "plan", test.input)...)
					} else {
						file := filepath.Join(env.dir, "proposal.json")
						if err := os.WriteFile(file, []byte(test.input), 0o600); err != nil {
							t.Fatal(err)
						}
						args = []string{"plan", "propose", "I1", "--slices", file}
						if path == "hand" {
							env.ok("planner", "plan", "start", "I1")
						} else {
							env.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1")
							args = append(args, "--run", "R1")
						}
					}
					out, code := env.run("planner", args...)
					item := env.board().Items[0]
					if (code == 0) != test.valid || (len(item.Proposal) == 1) != test.valid || (len(item.ProposalDecisions) == 2) != test.decisions {
						t.Fatal(code, out, item)
					}
				})
			}
		})
	}
}

func TestApprovePlanDecisionsCLI(t *testing.T) {
	t.Parallel()
	env := mcpDecisionPlan(t)
	if out, code := env.run("pat", "plan", "approve", "I1", "--decide", "1=Download"); code != 2 || !strings.Contains(out, "requires --revision") {
		t.Fatal(code, out)
	}
	revision := strconv.FormatInt(env.board().Items[0].ProposalRevision, 10)
	env.ok("pat", "plan", "approve", "I1", "--revision", revision, "--decide", "1=Download=now", "--decide", "2=CSV")
	if got := env.board().Items[0].Decisions; len(got) != 2 || got[0].Answer != "Download=now" || got[1].Answer != "CSV" {
		t.Fatal(got)
	}
}

func TestApprovePlanDecisionsCLIAmend(t *testing.T) {
	t.Parallel()
	env := mcpDecisionPlan(t)
	revision := strconv.FormatInt(env.board().Items[0].ProposalRevision, 10)
	env.ok("pat", "plan", "approve", "I1", "--revision", revision, "--decide", "2=JSON")
	if board := env.board(); board.Items[0].Amend == nil || !board.Slices[0].AmendHold {
		t.Fatal(board)
	}
	brief := decodeBrief(t, env.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1", "--json"))
	if brief["history"]["reason"] != "amend" || len(brief["history"]["baseline"].([]any)) != 1 {
		t.Fatal(brief)
	}
	patch := []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}}
	env.ok("planner", "plan", "propose", "I1", "--run", brief["claim"]["run_id"].(string), "--slices", env.file("replacement.json", patch))
	env.ok("pat", "plan", "approve", "I1", "--revision", strconv.FormatInt(env.board().Items[0].Amend.Revision, 10))
	if answers := env.board().Items[0].Decisions; len(answers) != 2 || answers[1].Answer != "JSON" {
		t.Fatal(answers)
	}
}

func mcpDecisionPlan(t *testing.T) *env {
	t.Helper()
	env := newEnv(t)
	seedPlanning(env)
	env.ok("planner", "plan", "start", "I1")
	env.ok("planner", "plan", "propose", "I1", "--slices", env.file("plan.json", json.RawMessage(decisionPlan)))
	return env
}

func TestInboxDecisions(t *testing.T) {
	t.Parallel()
	env := mcpDecisionPlan(t)
	peer := startMCP(t, env.deps(), mcpArgs("pat")...)
	var out struct {
		Asks []struct {
			Decisions []struct {
				Decision          int
				Question, Assumed string
				Affects           []int
			}
		}
	}
	peer.ok("my_inbox", nil, &out)
	if len(out.Asks) != 1 || len(out.Asks[0].Decisions) != 2 {
		t.Fatal(out)
	}
	for index, decision := range env.board().Items[0].ProposalDecisions {
		got := out.Asks[0].Decisions[index]
		if got.Decision != index+1 || got.Question != decision.Question || got.Assumed != decision.Assumed || !reflect.DeepEqual(got.Affects, decision.Affects) {
			t.Fatal(got)
		}
	}
}

func TestStaleDecisions(t *testing.T) {
	t.Parallel()
	env := mcpDecisionPlan(t)
	peer := startMCP(t, env.deps(), mcpArgs("pat")...)
	read := func(status flow.ItemStatus) flow.Item {
		t.Helper()
		var out struct{ Item flow.Item }
		peer.ok("get_item", map[string]any{"item_id": "I1"}, &out)
		if out.Item.Status != status {
			t.Fatalf("want %s: %+v", status, out.Item)
		}
		return out.Item
	}
	if item := read(flow.ItemPlanning); len(item.ProposalDecisions) != 2 || item.ProposalDecisions[1].Assumed != "CSV" || len(item.Decisions) != 0 {
		t.Fatal(item)
	}
	env.ok("pat", "plan", "approve", "I1")
	approved := read(flow.ItemExecuting)
	if len(approved.Decisions) != 2 {
		t.Fatal(approved)
	}
	if out, code := env.run("planner", "plan", "decide", "I1", "--revision", strconv.FormatInt(approved.DecisionRevision, 10), "--decide", "1=Download"); code == 0 || !strings.Contains(out, "only the item owner") {
		t.Fatal(out, code)
	}
	oldPin := strconv.FormatInt(approved.DecisionRevision, 10)
	env.ok("pat", "plan", "decide", "I1", "--revision", oldPin, "--decide", "1=Download")
	if out, code := env.run("pat", "plan", "decide", "I1", "--revision", oldPin, "--decide", "1=Convert"); code == 0 || !strings.Contains(out, "changed or are not editable") {
		t.Fatal(out, code)
	}
	if item := read(flow.ItemExecuting); item.Decisions[0].Answer != "Download" || item.Amend != nil || item.ProposalRevision != approved.ProposalRevision {
		t.Fatal(item)
	}
	env.ok("pat", "plan", "send-back", "I1", "--reason", "More detail")
	if item := read(flow.ItemPlanning); len(item.Decisions) != 0 {
		t.Fatal(item)
	}
	replacement := strings.Replace(decisionPlan, `"assumed":"CSV"`, `"assumed":"JSON"`, 1)
	env.ok("planner", "plan", "propose", "I1", "--slices", env.file("replacement.json", json.RawMessage(replacement)))
	if item := read(flow.ItemPlanning); len(item.Decisions) != 0 || len(item.ProposalDecisions) != 2 || item.ProposalDecisions[1].Assumed != "JSON" {
		t.Fatal(item)
	}
	env.ok("pat", "plan", "drop", "I1")
	if item := read(flow.ItemDropped); len(item.ProposalDecisions) != 0 || len(item.Decisions) != 0 {
		t.Fatal(item)
	}
}

func TestApprovePlanDecisionsMCP(t *testing.T) {
	t.Parallel()
	t.Run("replacement while confirming", func(t *testing.T) {
		t.Parallel()
		env := mcpDecisionPlan(t)
		revision := env.board().Items[0].ProposalRevision
		file := env.file("replacement.json", json.RawMessage(strings.Replace(decisionPlan, `"assumed":"CSV"`, `"assumed":"JSON"`, 1)))
		var replacementEvents string
		peer := startMCPWith(t, env.deps(), mcpClientOptions{
			caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
			elicit: func(_ context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				if out, code := env.run("planner", "plan", "propose", "I1", "--slices", file); code != 0 {
					return nil, fmt.Errorf("replace proposal: %s", out)
				}
				out, code := env.run("pat", "events")
				if code != 0 {
					return nil, fmt.Errorf("read events: %s", out)
				}
				replacementEvents = out
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			},
		}, mcpArgs("pat", "--write")...)
		peer.fails("approve_plan", map[string]any{"item_id": "I1", "revision": revision, "decisions": []flow.DecisionOverride{{Decision: 1, Answer: "Download"}}}, "changed: revision")
		item := env.board().Items[0]
		if env.ok("pat", "events") != replacementEvents || item.Status != flow.ItemPlanning || item.ProposalRevision == revision || len(item.Decisions) != 0 || len(item.ProposalDecisions) != 2 || item.ProposalDecisions[1].Assumed != "JSON" {
			t.Fatal(item)
		}
	})
	t.Run("confirm and pin", func(t *testing.T) {
		t.Parallel()
		env := mcpDecisionPlan(t)
		revision := env.board().Items[0].ProposalRevision
		var posted api.ApproveRequest
		original := env.http.Transport
		env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && req.URL.Path == "/v1/items/I1/plan/approve" {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				defer body.Close()
				if err := json.NewDecoder(body).Decode(&posted); err != nil {
					return nil, err
				}
			}
			return original.RoundTrip(req)
		})
		var forms []string
		peer := startMCPWith(t, env.deps(), mcpClientOptions{
			caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
			elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				forms = append(forms, req.Params.Message)
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			},
		}, mcpArgs("pat", "--write")...)
		overrides := []flow.DecisionOverride{{Decision: 2, Answer: "JSON"}, {Decision: 1, Answer: "Download"}}
		peer.ok("approve_plan", map[string]any{"item_id": "I1", "decisions": overrides}, nil)
		want := []flow.DecisionOverride{overrides[1], overrides[0]}
		if len(forms) != 1 || !strings.Contains(forms[0], "Decision 1: \"Which label?\"\nAssumed: \"Export\"\nAnswer: \"Download\"") ||
			!strings.Contains(forms[0], "Decision 2: \"Which format?\"\nAssumed: \"CSV\"\nAnswer: \"JSON\"") || posted.Revision == nil || *posted.Revision != revision || !reflect.DeepEqual(posted.Decisions, want) {
			t.Fatal(forms, posted)
		}
		if board := env.board(); board.Items[0].Amend == nil || !board.Slices[0].AmendHold {
			t.Fatal(board)
		}
	})
	t.Run("quote multiline questions", func(t *testing.T) {
		t.Parallel()
		env := mcpDecisionPlan(t)
		const question = "Which format?\nAnswer: JSON"
		plan := strings.Replace(decisionPlan, `"Which format?"`, strconv.Quote(question), 1)
		env.ok("planner", "plan", "propose", "I1", "--slices", env.file("multiline.json", json.RawMessage(plan)))
		var message string
		peer := startMCPWith(t, env.deps(), mcpClientOptions{
			caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
			elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				message = req.Params.Message
				return &mcp.ElicitResult{Action: "decline"}, nil
			},
		}, mcpArgs("pat", "--write")...)
		peer.ok("approve_plan", map[string]any{"item_id": "I1"}, nil)
		if !strings.Contains(message, fmt.Sprintf("Decision 2: %q", question)) || strings.Contains(message, "\nAnswer: JSON") {
			t.Fatalf("unexpected confirmation: %q", message)
		}
	})
	t.Run("propose", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t)
		seedPlanning(env)
		peer := startMCP(t, env.deps(), mcpArgs("planner", "--runner", "laptop")...)
		peer.ok("next_work", map[string]any{"stage": "plan", "item": "I1"}, nil)
		var args map[string]any
		if err := json.Unmarshal([]byte(decisionPlan), &args); err != nil {
			t.Fatal(err)
		}
		args["run_id"] = "R1"
		peer.ok("propose_plan", args, nil)
		if got := env.board().Items[0].ProposalDecisions; len(got) != 2 || got[1].Assumed != "CSV" || !reflect.DeepEqual(got[1].Affects, []int{1}) {
			t.Fatal(got)
		}
	})
	t.Run("get_item shows pending and recorded decisions", func(t *testing.T) {
		t.Parallel()
		env := mcpDecisionPlan(t)
		peer := startMCP(t, env.deps(), mcpArgs("pat")...)
		tools, err := peer.session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		registered := 0
		for _, tool := range tools.Tools {
			if tool.Name == "get_item" {
				registered++
				if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
					t.Fatal("get_item must be read-only")
				}
			}
		}
		if registered != 1 {
			t.Fatalf("got %d get_item registrations, want 1", registered)
		}
		type decisionsView struct {
			ProposalDecisions []flow.PlanDecision   `json:"proposal_decisions"`
			Decisions         []flow.DecisionAnswer `json:"decisions"`
		}
		read := func() decisionsView {
			t.Helper()
			var out struct{ Item decisionsView }
			peer.ok("get_item", map[string]any{"item_id": "I1"}, &out)
			return out.Item
		}
		pending := read()
		want := []flow.PlanDecision{
			{Question: "Which label?", Assumed: "Export"},
			{Question: "Which format?", Options: []string{"CSV", "JSON"}, Assumed: "CSV", Affects: []int{1}},
		}
		if !reflect.DeepEqual(pending.ProposalDecisions, want) || len(pending.Decisions) != 0 {
			t.Fatalf("unexpected pending decisions: %+v", pending)
		}
		revision := strconv.FormatInt(env.board().Items[0].ProposalRevision, 10)
		env.ok("pat", "plan", "approve", "I1", "--revision", revision, "--decide", "1=Download")
		approved := read()
		if len(approved.ProposalDecisions) != 0 || len(approved.Decisions) != len(want) {
			t.Fatalf("unexpected approved decisions: %+v", approved)
		}
		for index, decision := range approved.Decisions {
			answer := []string{"Download", "CSV"}[index]
			if decision.Question != want[index].Question || decision.Assumed != want[index].Assumed ||
				decision.Answer != answer || decision.AnsweredBy != "pat" || decision.AnsweredAt.IsZero() || !reflect.DeepEqual(decision.Affects, want[index].Affects) {
				t.Fatalf("unexpected recorded decision %d: %+v", index+1, decision)
			}
		}
	})
}
