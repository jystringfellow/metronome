package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAmendApproval(t *testing.T) {
	env := mcpDecisionPlan(t)
	baseline := strconv.FormatInt(env.board().Items[0].ProposalRevision, 10)
	env.ok("pat", "plan", "approve", "I1")
	env.ok("pat", "plan", "decide", "I1", "--revision", baseline, "--decide", "2=JSON")
	if got := env.board().Items[0]; got.Decisions[1].Answer != "JSON" || got.Amend == nil {
		t.Fatal(got)
	}
	brief := env.ok("pat", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1")
	for _, fragment := range []string{"resume: amend", "affected positions: [1]", `"position":1,"id":"I1.1"`, "previous answer: CSV", "final answer: JSON"} {
		if !strings.Contains(brief, fragment) {
			t.Fatalf("missing %q in %s", fragment, brief)
		}
	}
	patch := env.file("patch.json", []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}})
	env.ok("pat", "plan", "propose", "I1", "--run", "R1", "--slices", patch)
	first := strconv.FormatInt(env.board().Items[0].Amend.Revision, 10)
	env.ok("pat", "plan", "propose", "I1", "--approver", "sam", "--slices", patch)
	for _, revision := range []string{"", baseline, first} {
		var pin []string
		if revision != "" {
			pin = []string{"--revision", revision}
		}
		for _, command := range [][]string{{"plan", "approve", "I1"}, {"plan", "send-back", "I1", "--reason", "Needs detail"}} {
			if out, code := env.run("sam", append(command, pin...)...); code == 0 || !strings.Contains(out, "exact amend revision") {
				t.Fatal(out, code)
			}
		}
	}
	current := strconv.FormatInt(env.board().Items[0].Amend.Revision, 10)
	env.ok("sam", "plan", "approve", "I1", "--revision", current)
	if board := env.board(); board.Items[0].Amend != nil || board.Slices[0].Title != "Export JSON" || board.Slices[0].AmendHold {
		t.Fatal(board)
	}
}

func TestAmendFencingMCP(t *testing.T) {
	for _, tool := range []string{"approve_plan", "send_back_plan"} {
		t.Run(tool, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			fail := func(result flow.Result, err error) flow.Result {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			ctx := t.Context()
			fail(engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: new(1)}}))
			fail(engine.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "never"}))
			baselineClaim := fail(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
			grant, err := engine.RunGrant(baselineClaim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			var plan struct {
				Slices    []flow.SliceSpec    `json:"slices"`
				Decisions []flow.PlanDecision `json:"decisions"`
			}
			if err := json.Unmarshal([]byte(decisionPlan), &plan); err != nil {
				t.Fatal(err)
			}
			fail(engine.ProposeRunPlan(flow.WithRunGrant(ctx, grant), "planner", "", grant.RunID, "I1", plan.Slices, plan.Decisions))
			baseline := env.board().Items[0]
			if baseline.AutoApproval == nil {
				t.Fatal(baseline)
			}
			env.ok("pat", "plan", "decide", "I1", "--revision", strconv.FormatInt(baseline.DecisionRevision, 10), "--decide", "2=JSON")
			amend := fail(engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1"))
			grant, err = engine.RunGrant(amend.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			patch := []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}, {Title: "Validate JSON", Repo: "acme/app"}}
			fail(engine.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", grant.RunID, "I1", patch))
			first := env.board().Items[0].Amend.Revision
			changed := false
			peer := startMCPWith(t, env.deps(), mcpClientOptions{
				caps: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}},
				elicit: func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					if !strings.Contains(request.Params.Message, "Replace position 1") || !strings.Contains(request.Params.Message, "Append position 2") {
						return nil, fmt.Errorf("wrong amend confirmation: %s", request.Params.Message)
					}
					if changed {
						return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
					}
					if _, err := engine.SendBackPlanAtRevision(ctx, "pat", "", "I1", "Revise", &first); err != nil {
						return nil, err
					}
					claim, err := engine.ClaimPlan(ctx, "planner", "", "laptop", "", "I1")
					if err != nil {
						return nil, err
					}
					next, err := engine.RunGrant(claim.RunToken)
					if err != nil {
						return nil, err
					}
					if _, err := engine.ProposePlanForRun(flow.WithRunGrant(ctx, next), "planner", "", next.RunID, "I1", patch); err != nil {
						return nil, err
					}
					changed = true
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				},
			}, mcpArgs("pat", "--write")...)
			var inbox struct {
				Asks []struct {
					ID       string          `json:"id"`
					Question string          `json:"question"`
					Tools    []string        `json:"other_tools"`
					Amend    *flow.PlanAmend `json:"amend"`
				} `json:"asks"`
			}
			peer.ok("my_inbox", map[string]any{}, &inbox)
			if len(inbox.Asks) != 2 {
				t.Fatal(inbox)
			}
			for _, ask := range inbox.Asks {
				if ask.ID == baseline.AutoApproval.NoticeID {
					if len(ask.Tools) != 0 || strings.Contains(ask.Question, "send-back") {
						t.Fatal(ask)
					}
				} else if ask.Amend == nil || ask.Amend.Revision != first {
					t.Fatal(ask)
				}
			}
			args := map[string]any{"item_id": "I1", "revision": baseline.ProposalRevision}
			if tool == "send_back_plan" {
				args["reason"] = "Please revise"
			}
			peer.fails(tool, args, "changed: revision")
			args["revision"] = first
			peer.fails(tool, args, "cannot apply the confirmed action")
			peer.fails(tool, args, "changed: revision")
			current := env.board().Items[0].Amend.Revision
			if current == first {
				t.Fatal("confirmation race did not replace revision")
			}
			args["revision"] = current
			var result struct {
				Status string `json:"status"`
			}
			peer.ok(tool, args, &result)
			if tool == "send_back_plan" && result.Status != "amend_declined" {
				t.Fatalf("send_back_plan status = %q, want amend_declined", result.Status)
			}
		})
	}
}
