package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestMCPRecordIDSegmentRejectsInvalidUTF8(t *testing.T) {
	if segment, err := mcpRecordIDSegment("\xff", "proposal_id"); segment != "" || err == nil {
		t.Fatalf("invalid UTF-8 returned segment %q, error %v", segment, err)
	}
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
	for _, action := range []string{"add", "remove"} {
		check(confirmedTool(session, action+"_collaborator", prepareCollaborator(action), commitCollaborator)(ctx, request, collaboratorInput{}))
	}
	check(confirmedTool(session, "answer_ask", prepareAnswer, commitAnswer)(ctx, request, answerAskInput{}))
	check(confirmedTool(session, "approve_plan", prepareApproval, commitApproval)(ctx, request, approvePlanInput{}))
	check(confirmedTool(session, "send_back_plan", prepareSendBack, commitSendBack)(ctx, request, sendBackInput{ItemID: "I1"}))
	check(session.startPlan(ctx, request, itemInput{ItemID: "I1"}))
	check(session.handOff(ctx, request, handOffInput{From: "laptop", To: "cloud"}))
	check(session.takeBackHandoff(ctx, request, takeBackInput{HandoffID: "H1"}))
	check(confirmedTool(session, "drop_slice", prepareDropSlice, commitDropSlice)(ctx, request, dropSliceInput{SliceID: "I1.1"}))
	check(confirmedTool(session, "drop_plan", prepareDropPlan, commitDropPlan)(ctx, request, itemInput{ItemID: "I1"}))
	check(confirmedTool(session, "sign_off_release", prepareSignoff, commitSignoff)(ctx, request, inboxAskInput{}))
	check(confirmedTool(session, "merge_pr", session.prepareMerge, session.commitMerge)(ctx, request, mergeInput{}))
	check(verifiedConfirmedTool(session, "propose_action", prepareProposeAction, commitProposeAction)(ctx, request, proposeActionInput{}))
	check(verifiedConfirmedTool(session, "confirm_proposal", prepareConfirmProposal, commitConfirmProposal)(ctx, request, proposalIDInput{}))
	for _, op := range []string{"decline", "withdraw"} {
		check(verifiedConfirmedTool(session, op+"_proposal", prepareCloseProposal(op), commitCloseProposal(op))(ctx, request, closeProposalInput{}))
	}
	check(verifiedConfirmedTool(session, "add_rule", prepareAddRule, commitAddRule)(ctx, request, addRuleInput{}))
	for _, op := range []string{"remove", "share", "unshare", "copy"} {
		check(verifiedConfirmedTool(session, op+"_rule", prepareRuleAction(op), commitRuleAction(op))(ctx, request, ruleIDInput{}))
	}
	check(confirmedTool(session, "revise_criteria", prepareReviseCriteria, commitReviseCriteria)(ctx, request, reviseCriteriaInput{}))
	check(confirmedTool(session, "change_owner", prepareChangeOwner, commitChangeOwner)(ctx, request, changeOwnerInput{}))
	check(confirmedTool(session, "finish_release", prepareFinishRelease, commitFinishRelease)(ctx, request, itemInput{}))
	check(confirmedTool(session, "fix_forward_release", prepareFixForward, commitFixForward)(ctx, request, fixForwardInput{}))
	check(confirmedTool(session, "assign_runner", prepareAssignRunner, commitAssignment)(ctx, request, assignRunnerInput{}))
	check(confirmedTool(session, "unassign_runner", prepareUnassignRunner, commitAssignment)(ctx, request, itemInput{}))
	check(confirmedTool(session, "ask_question", prepareAskQuestion, commitAskQuestion)(ctx, request, askQuestionInput{}))
}

func TestMCPCommitResult(t *testing.T) {
	for _, test := range []struct {
		status string
		types  []string
	}{
		{"collaborator_added", []string{flow.EvCollaboratorAdded}},
		{"collaborator_removed", []string{flow.EvCollaboratorRemoved}},
		{"plan_declined", []string{flow.EvRunClosed, flow.EvFlagResolved, flow.EvPlanDeclined}},
		{"amend_declined", []string{flow.EvFlagResolved, flow.EvAmendDeclined}},
		{"planning_started", []string{flow.EvPlanStarted, flow.EvPlanProposed, flow.EvFlagRaised}},
		{"planning_started", []string{flow.EvPlanStarted, flow.EvItemOwnerChanged, flow.EvActionClosed}},
		{"dropped", []string{flow.EvRunClosed, flow.EvPlanDropped}},
		{"dropped", []string{flow.EvRunClosed, flow.EvSliceDropped, flow.EvItemDone}},
		{"sent_back", []string{flow.EvPlanSentBack}},
		{"owner_changed", []string{flow.EvItemOwnerChanged, flow.EvActionClosed}},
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
					event := flow.Event{Seq: seq, Type: kind}
					if kind == flow.EvActionClosed {
						event.Data = json.RawMessage(`{"proposal_id":"P1","status":"stale"}`)
					}
					result.Events = append(result.Events, event)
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

func TestMCPCommitRecordResults(t *testing.T) {
	for _, test := range []struct{ event, data, idField, id, status string }{
		{flow.EvActionProposed, `{"proposal_id":"P1"}`, "proposal_id", "P1", "proposed"},
		{flow.EvActionConfirmed, `{"proposal_id":"P1"}`, "proposal_id", "P1", "confirmed"},
		{flow.EvActionClosed, `{"proposal_id":"P1","status":"withdrawn"}`, "proposal_id", "P1", "withdrawn"},
		{flow.EvRuleAdded, `{"rule_id":"N2","copied_from":{"rule_id":"N1"}}`, "rule_id", "N2", "added"},
		{flow.EvRuleRemoved, `{"rule_id":"N1"}`, "rule_id", "N1", "removed"},
		{flow.EvRuleShared, `{"rule_id":"N1"}`, "rule_id", "N1", "shared"},
		{flow.EvRuleUnshared, `{"rule_id":"N1"}`, "rule_id", "N1", "unshared"},
	} {
		t.Run(test.event, func(t *testing.T) {
			result := flow.Result{Duplicate: true, Events: []flow.Event{{Seq: 2, Type: test.event, Data: json.RawMessage(test.data)}}}
			if test.event == flow.EvActionConfirmed {
				result.Events = append([]flow.Event{{Seq: 1, Type: flow.EvFlagResolved}, {Type: flow.EvActionClosed, Data: json.RawMessage(`{"proposal_id":"P2","status":"stale"}`)}}, result.Events...)
			}
			output := mcpCommitResult(result)
			if output[test.idField] != test.id || output["status"] != test.status || output["changed"] != true || output["duplicate"] != true ||
				!reflect.DeepEqual(output["events"], newChange("", result).Events) {
				t.Fatalf("unexpected result: %+v", output)
			}
		})
	}
	for _, primary := range []struct{ event, status string }{{flow.EvItemOwnerChanged, "owner_changed"}, {flow.EvPlanDropped, "dropped"}} {
		result := flow.Result{Events: []flow.Event{
			{Type: flow.EvActionClosed, Data: json.RawMessage(`{"proposal_id":"P2","status":"stale"}`)},
			{Type: primary.event},
		}}
		if got := mcpCommitResult(result); got["status"] != primary.status || got["proposal_id"] != nil {
			t.Fatalf("side-effect close changed the result: %+v", got)
		}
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

func TestSignoffPinsCriteriaAndFlag(t *testing.T) {
	for _, change := range []string{"outdated", "revision mismatch", "revision during commit", "flag during commit"} {
		t.Run(change, func(t *testing.T) {
			item := flow.Item{ID: "I1", Owner: "pat", Status: flow.ItemReleasing, ReleaseSignoff: "F1", LastRelease: &flow.ReleaseOutcome{ReleaseReport: flow.ReleaseReport{Outcome: "released", Summary: "Verified", Evidence: "https://example.com/release"}}, CriteriaMetadata: flow.CriteriaMetadata{CriteriaRevision: 1}}
			flag := flow.Flag{ID: "F1", Ask: flow.AskVerify, Owner: "pat", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, CriteriaRevision: 1, CurrentCriteriaRevision: 1}
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts++
					json.NewEncoder(w).Encode(flow.Result{})
					return
				}
				json.NewEncoder(w).Encode(api.Board{Items: []flow.Item{item}, Flags: []flow.Flag{flag}})
			}))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, Actor: "pat", HTTP: server.Client()}
			if change == "outdated" {
				flag.CriteriaOutOfDate = true
			}
			if change == "revision mismatch" {
				flag.CriteriaRevision = 0
			}
			prepared, err := prepareSignoff(t.Context(), client, "pat", inboxAskInput{AskID: "F1"})
			if change == "outdated" || change == "revision mismatch" {
				if flow.CodeOf(err) != flow.CodeConflict {
					t.Fatal(err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if change == "revision during commit" {
					item.CriteriaRevision++
					flag.CriteriaRevision++
					flag.CurrentCriteriaRevision++
				}
				if change == "flag during commit" {
					flag.Question = "replacement evidence"
				}
				_, err = commitSignoff(t.Context(), client, "pat", prepared.pin, "", "nonce")
				if flow.CodeOf(err) != flow.CodeConflict {
					t.Fatal(err)
				}
			}
			if posts != 0 {
				t.Fatal("stale sign-off reached resolve")
			}
		})
	}
}

func TestMCPAnswerTriageBeforeConfirmation(t *testing.T) {
	for _, threads := range []bool{false, true} {
		t.Run(map[bool]string{false: "conversation", true: "threads"}[threads], func(t *testing.T) {
			flag := flow.Flag{ID: "F1", Ask: flow.AskDecide, Owner: "pat", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}}
			board := api.Board{Flags: []flow.Flag{flag}, Slices: []flow.Slice{{ID: "I1.1", TriageAsk: &flow.TriageAsk{FlagID: "F1", HasThreads: threads}}}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("prepare wrote before confirmation")
				}
				json.NewEncoder(w).Encode(board)
			}))
			defer server.Close()
			client := api.Client{BaseURL: server.URL, Actor: "sam", HTTP: server.Client()}
			_, err := prepareAnswer(t.Context(), client, "sam", answerAskInput{AskID: "F1", Answer: "Handled"})
			if threads {
				if err == nil || !strings.Contains(err.Error(), "threads") {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSameMergeTargetComparesClassicProtection(t *testing.T) {
	pinned := github.MergeTarget{Host: "github.com", Repo: "acme/app", Number: 7, Head: strings.Repeat("a", 40), ClassicProtection: "evaluate"}
	current := pinned
	if !sameMergeTarget(current, pinned) {
		t.Fatal("identical targets differ")
	}
	current.ClassicProtection = ""
	if sameMergeTarget(current, pinned) {
		t.Fatal("a classic protection change kept the pinned target")
	}
}
