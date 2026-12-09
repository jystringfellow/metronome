package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type verifiedMCP struct {
	t       *testing.T
	engine  *flow.Engine
	issuer  string
	server  string
	posts   atomic.Int64
	board   atomic.Pointer[func(*api.Board)]
	queries atomic.Value
	draft   atomic.Pointer[flow.ProposalRequest]
}

func newVerifiedMCP(t *testing.T) *verifiedMCP {
	t.Helper()
	issuer := oidctest.New(t)
	service := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}})
	mem := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	engine, err := flow.NewEngine(t.Context(), config, mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.Ready(engine, mem)
	fixture := &verifiedMCP{t: t, engine: engine, issuer: issuer.URL}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fixture.posts.Add(1)
			if r.URL.Path == "/v1/proposals" && r.ContentLength > 0 {
				var payload flow.ProposalRequest
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(body))
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Error(err)
				}
				fixture.draft.Store(&payload)
			}
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rules") {
			fixture.queries.Store(r.URL.RawQuery)
		}
		if override := fixture.board.Load(); r.URL.Path == "/v1/board" && override != nil {
			response := httptest.NewRecorder()
			request := r.Clone(r.Context())
			request.Header.Set("Accept-Encoding", "identity")
			service.ServeHTTP(response, request)
			if response.Code == http.StatusOK {
				var board api.Board
				if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				(*override)(&board)
				_ = json.NewEncoder(w).Encode(board)
				return
			}
		}
		service.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	fixture.server = server.URL
	return fixture
}

func (f *verifiedMCP) peer(actor string, options mcpClientOptions) *mcpPeer {
	f.t.Helper()
	token := oidctest.Sign(f.t, "RS256", "first", map[string]any{
		"iss": f.issuer, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": actor + "-id", "preferred_username": actor,
	})
	deps := cli.Deps{Getenv: func(key string) string {
		if key == "METRONOME_TOKEN" {
			return token
		}
		return ""
	}}
	return startMCPWith(f.t, deps, options, "--server", f.server, "mcp", "--write")
}

func (f *verifiedMCP) actor(actor string) context.Context {
	return flow.WithAuth(f.t.Context(), f.issuer, actor+"-id")
}

func (f *verifiedMCP) seedProposals() {
	f.t.Helper()
	ctx, engine := f.t.Context(), f.engine
	check := func(result flow.Result, err error) { mustWrite(f.t, result, err) }
	check(engine.SyncBacklog(ctx, "planner", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export records", Owner: "pat", PredictedTier: intp(2)},
		{Ref: "ACME-2", Title: "Dependency", Owner: "pat"},
	}))
	check(engine.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	check(engine.StartPlan(ctx, "planner", "", "", "I1"))
	check(engine.ProposePlanWithDecisions(ctx, "planner", "", "I1", []flow.SliceSpec{
		{Title: "Export JSON", Repo: "acme/app", Criteria: []string{"Save records"}, Notes: "Preserve keys", Approvers: []string{"team", "pat"}},
		{Title: "Document export", Repo: "acme/docs", Criteria: []string{"Show examples"}, Notes: "Public docs", Approvers: []string{"pat"}, After: []int{1}, AfterItems: []string{"ACME-2"}},
	}, []flow.PlanDecision{{Question: "Which keys are public?", Assumed: "Keep existing keys", Affects: []int{1}}}, "pat"))
}

func (f *verifiedMCP) draftAnswer(actor, answer, note string) string {
	f.t.Helper()
	result, err := f.engine.ProposeAction(f.actor(actor), actor, "", flow.ProposalRequest{
		Kind: "answer", FlagID: "F1", Note: note, Args: json.RawMessage(fmt.Sprintf(`{"answer":%q}`, answer)),
	})
	mustWrite(f.t, result, err)
	var proposal struct {
		ID string `json:"proposal_id"`
	}
	if err := json.Unmarshal(result.Events[0].Data, &proposal); err != nil || proposal.ID == "" {
		f.t.Fatalf("draft ID: %+v, %v", proposal, err)
	}
	return proposal.ID
}

func verifiedToolFailure(t *testing.T, peer *mcpPeer, name string, args map[string]any, code string, status int, message string) {
	t.Helper()
	result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	assertToolError(t, result, err, code, status)
	if got := result.Content[0].(*mcp.TextContent).Text; got != message {
		t.Fatalf("%s error: %q, want %q", name, got, message)
	}
}

func startMCPWithoutTrackerRequests(t *testing.T) *mcpPeer {
	t.Helper()
	deps := cli.Deps{HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected tracker request: %s %s", req.Method, req.URL.Path)
		return nil, fmt.Errorf("unexpected tracker request")
	})}, Getenv: func(string) string { return "" }}
	options := mcpClientOptions{elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		t.Error("invalid ID opened a confirmation form")
		return &mcp.ElicitResult{Action: "cancel"}, nil
	}}
	return startMCPWith(t, deps, options, "--server", "http://metronome.test", "mcp", "--write")
}

func TestMCPProposalToolsRejectInvalidIDsBeforeRequests(t *testing.T) {
	peer := startMCPWithoutTrackerRequests(t)
	for _, tool := range []string{"get_proposal", "confirm_proposal", "decline_proposal", "withdraw_proposal"} {
		for _, id := range []string{"", " \t", ".", ".."} {
			peer.fails(tool, map[string]any{"proposal_id": id}, "proposal_id must be a valid ID")
		}
	}
}

func TestMCPProposalAndRuleToolsRefuseTrustedLocal(t *testing.T) {
	for _, actor := range []string{"", "pat"} {
		t.Run(actor, func(t *testing.T) {
			env, engine := newWriteEnv(t)
			deps := env.deps()
			transport := deps.HTTP.Transport
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || (!strings.HasPrefix(req.URL.Path, "/v1/proposals") && req.URL.Path != "/v1/workstreams/default/rules") {
					t.Errorf("unexpected tracker call: %s %s", req.Method, req.URL.Path)
				}
				return transport.RoundTrip(req)
			})}
			args := mcpArgs(actor, "--write")
			if actor == "" {
				args = []string{"--server", "http://metronome.test", "mcp", "--write"}
			}
			options := mcpClientOptions{}
			if actor != "" {
				options.elicit = func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					t.Error("trusted-local request opened a form")
					return &mcp.ElicitResult{Action: "cancel"}, nil
				}
			}
			peer := startMCPWith(t, deps, options, args...)
			before := engine.LastSeq()
			id := map[string]any{"proposal_id": "P1"}
			rule := map[string]any{"workstream": "default", "rule_id": "N1"}
			for tool, input := range map[string]map[string]any{
				"list_proposals": {}, "get_proposal": id, "confirm_proposal": id, "decline_proposal": id, "withdraw_proposal": id,
				"propose_action": {"kind": "answer", "flag_id": "F1", "answer": "JSON"},
				"list_rules":     {"workstream": "default"}, "add_rule": {"workstream": "default", "trigger": "item_done"},
				"remove_rule": rule, "share_rule": rule, "unshare_rule": rule, "copy_rule": rule,
			} {
				kind := "proposals"
				if strings.Contains(tool, "rule") {
					kind = "rules"
				}
				verifiedToolFailure(t, peer, tool, input, "forbidden", 403, kind+" need a verified sign-in")
			}
			if engine.LastSeq() != before {
				t.Fatal("trusted-local tool appended events")
			}
		})
	}
}

func TestMCPProposalReadsAndCloseAuthorization(t *testing.T) {
	fixture := newVerifiedMCP(t)
	fixture.seedProposals()
	partyID := fixture.draftAnswer("bot", "Party answer", "Party note")
	operatorID := fixture.draftAnswer("operator", "Operator answer", "Operator note")
	bot := fixture.peer("bot", mcpClientOptions{elicit: acceptMCP})
	operator := fixture.peer("operator", mcpClientOptions{elicit: acceptMCP})
	outsider := fixture.peer("outsider", mcpClientOptions{elicit: acceptMCP})
	pat := fixture.peer("pat", mcpClientOptions{version: "2025-11-25", elicit: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if !strings.Contains(req.Params.Message, partyID) || strings.Contains(req.Params.Message, "Party answer") {
			t.Errorf("close preview: %s", req.Params.Message)
		}
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true, "reason": "Edited close reason"}}, nil
	}})
	id := map[string]any{"proposal_id": partyID}
	before, posts := fixture.engine.LastSeq(), fixture.posts.Load()
	verifiedToolFailure(t, outsider, "get_proposal", id, "not_found", 404, "unknown proposal "+partyID)
	if fixture.posts.Load() != posts {
		t.Fatal("lookup sent a write")
	}
	verifiedToolFailure(t, outsider, "decline_proposal", id, "forbidden", 403, "proposal decline requires its addressee or an instance operator")
	verifiedToolFailure(t, outsider, "withdraw_proposal", id, "forbidden", 403, "proposal withdraw requires its proposer or an instance operator")
	if fixture.engine.LastSeq() != before || fixture.posts.Load() != posts+2 {
		t.Fatal("pending close authorization did not go through the tracker without changes")
	}
	verifiedToolFailure(t, bot, "list_proposals", map[string]any{"all": true}, "forbidden", 403, "only operators can list every proposal")
	var list []flow.Proposal
	bot.ok("list_proposals", nil, &list)
	if len(list) != 1 || list[0].ID != partyID || list[0].Note != "Party note" || list[0].Redacted {
		t.Fatalf("party list: %+v", list)
	}
	outsider.ok("list_proposals", nil, &list)
	if len(list) != 0 {
		t.Fatalf("unrelated list: %+v", list)
	}
	var closed map[string]any
	pat.ok("decline_proposal", map[string]any{"proposal_id": partyID, "reason": "Original reason"}, &closed)
	if closed["proposal_id"] != partyID || closed["status"] != "declined" {
		t.Fatalf("decline: %+v", closed)
	}
	var record flow.Proposal
	bot.ok("get_proposal", id, &record)
	if record.Reason != "Edited close reason" || record.Status != "declined" {
		t.Fatalf("closed record: %+v", record)
	}
	var all []flow.Proposal
	text := operator.ok("list_proposals", map[string]any{"all": true}, &all)
	if len(all) != 2 || !strings.Contains(text, "Operator answer") || strings.Contains(text, "Party answer") || strings.Contains(text, "Edited close reason") {
		t.Fatalf("operator list: %s", text)
	}
	for _, proposal := range all {
		if proposal.ID == partyID && (!proposal.Redacted || len(proposal.Args) != 0 || proposal.Note != "" || proposal.Reason != "") {
			t.Fatalf("non-party list record: %+v", proposal)
		}
	}
	var redacted flow.Proposal
	operator.ok("get_proposal", id, &redacted)
	if !redacted.Redacted || len(redacted.Args) != 0 || redacted.Note != "" || redacted.Reason != "" {
		t.Fatalf("non-party detail record: %+v", redacted)
	}
	before, posts = fixture.engine.LastSeq(), fixture.posts.Load()
	verifiedToolFailure(t, outsider, "get_proposal", id, "not_found", 404, "unknown proposal "+partyID)
	if fixture.posts.Load() != posts {
		t.Fatal("lookup sent a write")
	}
	verifiedToolFailure(t, outsider, "decline_proposal", id, "forbidden", 403, "proposal decline requires its addressee or an instance operator")
	verifiedToolFailure(t, outsider, "withdraw_proposal", id, "forbidden", 403, "proposal withdraw requires its proposer or an instance operator")
	verifiedToolFailure(t, bot, "decline_proposal", id, "forbidden", 403, "proposal decline requires its addressee or an instance operator")
	verifiedToolFailure(t, bot, "withdraw_proposal", id, "conflict", 409, "proposal "+partyID+" is declined")
	verifiedToolFailure(t, pat, "withdraw_proposal", id, "forbidden", 403, "proposal withdraw requires its proposer or an instance operator")
	verifiedToolFailure(t, operator, "decline_proposal", id, "conflict", 409, "proposal "+partyID+" is declined")
	if fixture.engine.LastSeq() != before || fixture.posts.Load() != posts+6 {
		t.Fatal("close authorization did not go through the tracker without changes")
	}
	operator.ok("withdraw_proposal", map[string]any{"proposal_id": operatorID}, nil)
	thirdID := fixture.draftAnswer("bot", "Third answer", "Third note")
	operator.ok("get_proposal", map[string]any{"proposal_id": thirdID}, &redacted)
	if !redacted.Redacted {
		t.Fatalf("operator saw non-party details: %+v", redacted)
	}
	operator.ok("withdraw_proposal", map[string]any{"proposal_id": thirdID, "reason": "Operator close"}, nil)
	fixture.engine.View(func(state *flow.State) {
		if proposal := state.Proposal(thirdID); proposal.Status != "withdrawn" || proposal.Reason != "Operator close" {
			t.Errorf("operator did not close the redacted proposal: %+v", proposal)
		}
	})
}

func TestMCPProposeActionAndConfirmResolvedTargets(t *testing.T) {
	for _, test := range []struct {
		name, version, kind, flag string
		tier                      *int
		wantArgs                  string
		sliceTarget               bool
	}{
		{name: "answer", version: "2025-11-25", kind: "answer", flag: "F1", wantArgs: `{"answer":"Use JSON"}`},
		{name: "slice answer", kind: "answer", wantArgs: `{"answer":"Use JSON"}`, sliceTarget: true},
		{name: "predicted tier", kind: "plan_approve", flag: "F2", wantArgs: `{"tier":2}`},
		{name: "explicit zero", kind: "plan_approve", flag: "F2", tier: intp(0), wantArgs: `{"tier":0}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newVerifiedMCP(t)
			fixture.seedProposals()
			engine := fixture.engine
			itemID, flagID := "I1", test.flag
			if test.sliceTarget {
				check := func(result flow.Result, err error) { mustWrite(t, result, err) }
				itemID = "I2"
				check(engine.StartPlan(t.Context(), "planner", "", "", itemID))
				check(engine.ProposePlan(t.Context(), "planner", "", itemID, []flow.SliceSpec{
					{Title: "Prepare data", Repo: "acme/app", Criteria: []string{"Validate inputs"}},
				}, "pat"))
				check(engine.ApprovePlan(t.Context(), "pat", "", itemID, nil))
				check(engine.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I2.1"}, flow.AskAnswer, "Which format?", "pat"))
				engine.View(func(state *flow.State) {
					for _, flag := range state.Flags {
						if flag.Subject == (flow.Subject{Kind: flow.SubjectSlice, ID: "I2.1"}) && flag.Question == "Which format?" {
							flagID = flag.ID
						}
					}
				})
				if flagID == "" {
					t.Fatal("missing slice ask")
				}
			}
			var revision int64
			if test.kind == "plan_approve" {
				extra, err := engine.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskApprove, "Unrelated approval", "unrelated")
				mustWrite(t, extra, err)
			}
			var initialStatus flow.ItemStatus
			engine.View(func(state *flow.State) {
				revision = state.Items[itemID].ProposalRevision
				initialStatus = state.Items[itemID].Status
			})
			preview := func(want ...string) mcpClientOptions {
				return mcpClientOptions{version: test.version, elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					for _, text := range want {
						if !strings.Contains(request.Params.Message, text) {
							t.Errorf("preview missing %q: %s", text, request.Params.Message)
						}
					}
					return acceptMCP(ctx, request)
				}}
			}
			args := map[string]any{"kind": test.kind, "note": "Draft note"}
			creationText := []string{test.kind, "Ask: " + flagID, "Item: " + itemID, "Addressee: pat", "Draft note"}
			confirmText := []string{test.kind, "proposer: bot", "Draft note"}
			var planSeq int64
			wantTier := 2
			if test.kind == "answer" {
				args["flag_id"], args["answer"] = flagID, "Use JSON"
				creationText = append(creationText, "Which format?", "Use JSON")
				if test.sliceTarget {
					creationText = append(creationText, "(slice I2.1)")
				}
				confirmText = append(confirmText, "question: Which format?", "answer: Use JSON")
			} else {
				args["item_id"], planSeq = "I1", revision
				if test.tier != nil {
					args["tier"], wantTier = *test.tier, *test.tier
				}
				creationText = append(creationText, "Export records", fmt.Sprintf("Revision: %d", revision), fmt.Sprintf("Tier: %d", wantTier))
				confirmText = append(confirmText, "Export records (I1)", fmt.Sprintf("revision: %d", revision), fmt.Sprintf("tier: %d", wantTier),
					"Export JSON", "acme/app", "Save records", "Preserve keys", "team, pat", "Document export", "acme/docs", "Show examples", "Public docs", "after: [1]", "after items: ACME-2",
					"decision 1: Which keys are public?", "assumed answer: Keep existing keys")
			}
			bot := fixture.peer("bot", preview(creationText...))
			before := engine.LastSeq()
			var created map[string]any
			bot.ok("propose_action", args, &created)
			id, _ := created["proposal_id"].(string)
			wantRequestArgs := test.wantArgs
			if test.kind == "plan_approve" && test.tier == nil {
				wantRequestArgs = `{}`
			}
			request := fixture.draft.Load()
			if request == nil || request.Kind != test.kind || request.Note != "Draft note" || string(request.Args) != wantRequestArgs ||
				(test.kind == "answer" && (request.FlagID != flagID || request.ItemID != "")) ||
				(test.kind == "plan_approve" && (request.ItemID != "I1" || request.FlagID != "")) {
				t.Fatalf("outgoing draft: %+v", request)
			}
			events := engine.EventsAfter(before, 0)
			var resolved struct {
				flow.Proposal
				ProposalID string `json:"proposal_id"`
			}
			if len(events) != 1 || events[0].Type != flow.EvActionProposed || json.Unmarshal(events[0].Data, &resolved) != nil ||
				id == "" || resolved.ProposalID != id || resolved.Kind != test.kind || resolved.ItemID != itemID || resolved.FlagID != flagID ||
				resolved.Addressee != "pat" || resolved.PlanSeq != planSeq || string(resolved.Args) != test.wantArgs || resolved.Note != "Draft note" {
				t.Fatalf("resolved draft: %+v, result: %+v, events: %+v", resolved, created, events)
			}
			engine.View(func(state *flow.State) {
				if state.Flags[flagID].Closed || state.Items[itemID].Status != initialStatus || state.Items[itemID].ProposalRevision != revision {
					t.Error("draft changed its target")
				}
			})
			pat := fixture.peer("pat", preview(confirmText...))
			var confirmed map[string]any
			pat.ok("confirm_proposal", map[string]any{"proposal_id": id}, &confirmed)
			if confirmed["proposal_id"] != id || confirmed["status"] != "confirmed" || fixture.posts.Load() != 2 {
				t.Fatalf("confirmation: %+v, POSTs %d", confirmed, fixture.posts.Load())
			}
			engine.View(func(state *flow.State) {
				if !state.Flags[flagID].Closed || state.Proposal(id).Status != "confirmed" {
					t.Error("confirmation did not apply")
				}
				if test.kind == "answer" && state.Flags[flagID].Answer != "Use JSON" {
					t.Errorf("flag answer: %+v", state.Flags[flagID])
				}
				if test.kind == "plan_approve" {
					item := state.Items[itemID]
					if item.Status != flow.ItemExecuting || item.ConfirmedTier != wantTier || item.ApprovedRevision != revision {
						t.Errorf("approved item: %+v", item)
					}
					if len(item.Decisions) != 1 || item.Decisions[0].Question != "Which keys are public?" ||
						item.Decisions[0].Answer != "Keep existing keys" || item.Decisions[0].AnsweredBy != "pat" {
						t.Errorf("recorded decisions: %+v", item.Decisions)
					}
				}
			})
		})
	}
}

func TestMCPConfirmProposalRefusesUnavailablePreview(t *testing.T) {
	for _, test := range []struct {
		name, actor, message string
		plan                 bool
		board                func(*api.Board)
	}{
		{name: "redacted", actor: "operator", message: "proposal P1 is redacted; only the addressee can confirm it"},
		{name: "withdrawn", actor: "pat", message: "proposal P1 is not pending (withdrawn)"},
		{name: "missing item", actor: "pat", plan: true, message: "is not on the board", board: func(board *api.Board) { board.Items = nil }},
		{name: "missing plan", actor: "pat", plan: true, message: "does not show pinned plan revision", board: func(board *api.Board) {
			for index := range board.Items {
				board.Items[index].Proposal = nil
			}
		}},
		{name: "different revision", actor: "pat", plan: true, message: "does not show pinned plan revision", board: func(board *api.Board) {
			for index := range board.Items {
				board.Items[index].ProposalRevision++
			}
		}},
		{name: "missing ask", actor: "pat", message: "the pinned ask F1 is not open on the board", board: func(board *api.Board) { board.Flags = nil }},
		{name: "closed ask", actor: "pat", message: "the pinned ask F1 is not open on the board", board: func(board *api.Board) {
			for index := range board.Flags {
				board.Flags[index].Closed = true
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newVerifiedMCP(t)
			fixture.seedProposals()
			check := func(result flow.Result, err error) { mustWrite(t, result, err) }
			if test.plan {
				check(fixture.engine.ProposeAction(fixture.actor("bot"), "bot", "", flow.ProposalRequest{Kind: "plan_approve", ItemID: "I1", Args: json.RawMessage(`{}`)}))
			} else {
				fixture.draftAnswer("bot", "Answer", "Note")
			}
			if test.name == "withdrawn" {
				check(fixture.engine.WithdrawAction(fixture.actor("bot"), "bot", "", "P1", "Withdrawn"))
			}
			var boardReads atomic.Int64
			override := func(board *api.Board) {
				boardReads.Add(1)
				if test.board != nil {
					test.board(board)
				}
			}
			fixture.board.Store(&override)
			peer := fixture.peer(test.actor, mcpClientOptions{elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				t.Error("unavailable proposal opened a form")
				return &mcp.ElicitResult{Action: "cancel"}, nil
			}})
			before := fixture.engine.LastSeq()
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "confirm_proposal", Arguments: map[string]any{"proposal_id": "P1"}})
			assertToolError(t, result, err, "conflict", 409)
			if !strings.Contains(result.Content[0].(*mcp.TextContent).Text, test.message) || fixture.posts.Load() != 0 || fixture.engine.LastSeq() != before ||
				(test.board == nil && boardReads.Load() != 0) || (test.board != nil && boardReads.Load() != 1) {
				t.Fatalf("unexpected refusal: %+v; board reads %d, POSTs %d", result, boardReads.Load(), fixture.posts.Load())
			}
		})
	}
}

func TestMCPProposalConfirmationFreshReads(t *testing.T) {
	for _, test := range []struct {
		name, version, actor, tool string
		args                       map[string]any
	}{
		{"new ask owner", "2025-11-25", "bot", "propose_action", map[string]any{"kind": "answer", "flag_id": "F1", "answer": "JSON"}},
		{"new plan revision", "", "bot", "propose_action", map[string]any{"kind": "plan_approve", "item_id": "I1"}},
		{"stale draft", "", "pat", "confirm_proposal", map[string]any{"proposal_id": "P1"}},
		{"stale plan draft", "", "pat", "confirm_proposal", map[string]any{"proposal_id": "P1"}},
		{"withdrawn draft", "2025-11-25", "pat", "confirm_proposal", map[string]any{"proposal_id": "P1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newVerifiedMCP(t)
			fixture.seedProposals()
			engine := fixture.engine
			if test.name == "stale plan draft" {
				result, err := engine.ProposeAction(fixture.actor("bot"), "bot", "", flow.ProposalRequest{
					Kind: flow.ProposalPlanApprove, ItemID: "I1", Args: json.RawMessage(`{}`),
				})
				mustWrite(t, result, err)
			} else if test.tool == "confirm_proposal" {
				fixture.draftAnswer("bot", "JSON", "Draft")
			}
			var checkpoint atomic.Int64
			peer := fixture.peer(test.actor, mcpClientOptions{version: test.version, elicit: func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				var err error
				switch test.name {
				case "new ask owner", "stale draft":
					_, err = engine.SetOwner(t.Context(), "pat", "", "I1", "new-owner")
				case "new plan revision", "stale plan draft":
					_, err = engine.ProposePlan(t.Context(), "planner", "", "I1", writeSpec, "pat")
				case "withdrawn draft":
					_, err = engine.WithdrawAction(fixture.actor("bot"), "bot", "", "P1", "Changed my mind")
				}
				if err != nil {
					return nil, err
				}
				checkpoint.Store(engine.LastSeq())
				return acceptMCP(ctx, request)
			}})
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool, Arguments: test.args})
			assertToolError(t, result, err, "conflict", 409)
			if checkpoint.Load() != engine.LastSeq() || fixture.posts.Load() != 0 {
				t.Fatal("stale confirmation reached the tracker action")
			}
		})
	}
}

func TestMCPProposeActionSurfacesExcludedAskConflicts(t *testing.T) {
	for _, kind := range []string{"merge", "review", "release sign-off"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newVerifiedMCP(t)
			engine, ctx := fixture.engine, t.Context()
			local := &env{t: t, http: &http.Client{Transport: handlerTransport{api.Handler(engine)}}, dir: t.TempDir()}
			var id, message string
			switch kind {
			case "merge":
				id = seedMergeAsk(t, local).ID
			case "review":
				local.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"},
					[]flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}})
				local.ok("runner", "next", "--runner", "runner")
				local.ok("runner", "submit", "R1", "--branch", "export")
				req := flow.HumanReviewRaise{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: "head", Reviewers: []string{"ai"}}
				check := func(result flow.Result, err error) { mustWrite(t, result, err) }
				check(engine.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: &req.Reviewers}))
				check(engine.PROpened(ctx, "github", "", req.SliceID, req.Repo, req.Number, req.HeadSHA))
				check(engine.ChecksCompleted(ctx, "github", "", req.SliceID, req.HeadSHA, true))
				check(engine.ReadyForReview(ctx, "github", "", req.SliceID))
				key := flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID)
				check(engine.HumanReviewNeeded(ctx, "github", key, req))
				id = local.board().Flags[0].ID
			case "release sign-off":
				seedRelease(local)
				local.ok("releaser", "next", "--stage", "release", "--runner", "laptop", "--item", "I1")
				local.ok("releaser", "release", "report", "--run", "R2", "--outcome", "released", "--summary", "Verified", "--evidence", "https://example.com/releases/42")
				id = local.board().Items[0].ReleaseSignoff
			}
			message = "flag " + id + " cannot take an answer proposal"
			if kind == "release sign-off" {
				message = "flag " + id + " asks for release sign-off"
			}
			before := engine.LastSeq()
			peer := fixture.peer("bot", mcpClientOptions{elicit: acceptMCP})
			verifiedToolFailure(t, peer, "propose_action", map[string]any{"kind": "answer", "flag_id": id, "answer": "JSON"}, "conflict", 409, message)
			if engine.LastSeq() != before || fixture.posts.Load() != 1 {
				t.Fatal("excluded ask did not reach the tracker or wrote events")
			}
		})
	}
}
