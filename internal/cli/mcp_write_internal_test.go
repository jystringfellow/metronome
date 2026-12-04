package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type forbiddenInboxTransport struct{ t *testing.T }

func (transport forbiddenInboxTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.t.Fatalf("held run reached tracker: %s %s", request.Method, request.URL.Path)
	return nil, nil
}

func TestMCPHeldRunRefusesEveryInboxWrite(t *testing.T) {
	session := &mcpSession{
		app:   &app{client: &api.Client{HTTP: &http.Client{Transport: forbiddenInboxTransport{t}}}},
		write: true, runs: map[string]*heldRun{"R1": {}}, mergeGitHub: github.GH{Run: func(context.Context, ...string) ([]byte, error) {
			t.Fatal("held run called gh")
			return nil, nil
		}},
	}
	ctx := t.Context()
	request := &mcp.CallToolRequest{}
	check := func(result *mcp.CallToolResult, _ any, err error) {
		t.Helper()
		if err != nil || result == nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "holds a run") {
			t.Fatalf("got %+v, %v; want held-run refusal", result, err)
		}
	}
	check(confirmedTool(session, "answer_ask", prepareAnswer, commitAnswer)(ctx, request, answerAskInput{}))
	check(confirmedTool(session, "approve_plan", prepareApproval, commitApproval)(ctx, request, approvePlanInput{}))
	check(confirmedTool(session, "send_back_plan", prepareSendBack, commitSendBack)(ctx, request, sendBackInput{ItemID: "I1"}))
	check(session.startPlan(ctx, request, itemInput{ItemID: "I1"}))
	check(session.handOff(ctx, request, handOffInput{From: "laptop", To: "cloud"}))
	check(session.takeBackHandoff(ctx, request, takeBackInput{HandoffID: "H1"}))
	check(confirmedTool(session, "drop_plan", prepareDropPlan, commitDropPlan)(ctx, request, itemInput{ItemID: "I1"}))
	check(confirmedTool(session, "sign_off_release", prepareSignoff, commitSignoff)(ctx, request, inboxAskInput{}))
	check(confirmedTool(session, "merge_pr", session.prepareMerge, session.commitMerge)(ctx, request, mergeInput{}))
	check(confirmedTool(session, "change_owner", prepareChangeOwner, commitChangeOwner)(ctx, request, changeOwnerInput{}))
	check(confirmedTool(session, "finish_release", prepareFinishRelease, commitFinishRelease)(ctx, request, itemInput{}))
	check(confirmedTool(session, "assign_runner", prepareAssignRunner, commitAssignment)(ctx, request, assignRunnerInput{}))
	check(confirmedTool(session, "unassign_runner", prepareUnassignRunner, commitAssignment)(ctx, request, itemInput{}))
	check(confirmedTool(session, "ask_question", prepareAskQuestion, commitAskQuestion)(ctx, request, askQuestionInput{}))
}

func TestMCPCommitResult(t *testing.T) {
	for _, test := range []struct {
		status string
		types  []string
	}{
		{"plan_declined", []string{flow.EvRunClosed, flow.EvFlagResolved, flow.EvPlanDeclined}},
		{"amend_declined", []string{flow.EvFlagResolved, flow.EvAmendDeclined}},
		{"planning_started", []string{flow.EvPlanStarted, flow.EvPlanProposed, flow.EvFlagRaised}},
		{"dropped", []string{flow.EvRunClosed, flow.EvPlanDropped}},
		{"sent_back", []string{flow.EvPlanSentBack}},
		{"owner_changed", []string{flow.EvActionClosed, flow.EvItemOwnerChanged}},
		{"released", []string{flow.EvRunClosed, flow.EvFlagResolved, flow.EvReleaseDone}},
		{"assigned", []string{flow.EvItemAssigned}},
		{"unassigned", []string{flow.EvItemUnassigned}},
	} {
		t.Run(test.status, func(t *testing.T) {
			for _, duplicate := range []bool{false, true} {
				result := flow.Result{Duplicate: duplicate}
				var events []mcpEvent
				for index, kind := range test.types {
					seq := int64(index + 1)
					result.Events = append(result.Events, flow.Event{Seq: seq, Type: kind})
					events = append(events, mcpEvent{Seq: seq, Type: kind})
				}
				want := map[string]any{"changed": true, "status": test.status, "events": events}
				if duplicate {
					want["duplicate"] = true
				}
				if got := mcpCommitResult(result); !reflect.DeepEqual(got, want) {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
		})
	}
}

func TestMCPHandoffCommitStatus(t *testing.T) {
	release := flow.Event{Type: flow.EvRunClosed, Data: json.RawMessage(`{"via":"handoff"}`)}
	expiry := flow.Event{Type: flow.EvRunClosed, Data: json.RawMessage(`{"reason":"lease_expired"}`)}
	move := flow.Event{Type: flow.EvItemHandedOff}
	restore := flow.Event{Type: flow.EvItemHandoffTakenBack}
	for _, test := range []struct {
		name, status string
		events       []flow.Event
	}{
		{"release only", "runs_released", []flow.Event{release}},
		{"mixed release first", "handed_off", []flow.Event{release, move}},
		{"mixed move first", "handed_off", []flow.Event{move, release}},
		{"take back", "taken_back", []flow.Event{restore}},
		{"unrelated close", "", []flow.Event{expiry}},
		{"no events", "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := mcpCommitResult(flow.Result{Events: test.events})
			status, _ := got["status"].(string)
			if status != test.status || got["changed"] != (len(test.events) > 0) {
				t.Fatal(got)
			}
		})
	}
}
