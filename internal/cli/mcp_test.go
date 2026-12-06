package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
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

type mcpPeer struct {
	t         *testing.T
	session   *mcp.ClientSession
	stdout    runOutputBuffer
	stderr    runOutputBuffer
	mu        sync.Mutex
	results   []string
	done      chan int
	closeOnce sync.Once
	exitCode  int
}

// startMCP runs metronome mcp in-process over pipes and connects the SDK client to its stdin and stdout.
func startMCP(t *testing.T, deps cli.Deps, args ...string) *mcpPeer {
	t.Helper()
	return startMCPWith(t, deps, mcpClientOptions{}, args...)
}

type mcpClientOptions struct {
	version     string
	elicit      func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)
	caps        *mcp.ClientCapabilities
	disableMRTR bool
}

func startMCPWith(t *testing.T, deps cli.Deps, options mcpClientOptions, args ...string) *mcpPeer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	deps.Stdin = stdinR
	if deps.ConfigDir == "" {
		deps.ConfigDir = t.TempDir()
	}
	p := &mcpPeer{t: t, done: make(chan int, 1)}
	go func() {
		code := cli.RunWithDeps(ctx, args, io.MultiWriter(stdoutW, &p.stdout), &p.stderr, deps)
		_ = stdoutW.Close()
		p.done <- code
	}()
	clientOptions := &mcp.ClientOptions{ElicitationHandler: options.elicit, Capabilities: options.caps,
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: options.disableMRTR}}
	client := mcp.NewClient(&mcp.Implementation{Name: "example-agent", Version: "1"}, clientOptions)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: stdoutR, Writer: stdinW}, &mcp.ClientSessionOptions{ProtocolVersion: options.version})
	if err != nil {
		_ = stdinW.Close()
		_ = stdoutR.Close()
		<-p.done
		t.Fatalf("connect: %v; stderr: %s", err, p.stderr.String())
	}
	p.session = session
	t.Cleanup(func() { p.close() })
	return p
}

func (p *mcpPeer) call(name string, args map[string]any) (string, bool) {
	p.t.Helper()
	res, err := p.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		p.t.Fatalf("%s: %v", name, err)
	}
	data, err := json.Marshal(res)
	if err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	p.results = append(p.results, string(data))
	p.mu.Unlock()
	if len(res.Content) != 1 {
		p.t.Fatalf("%s: want one content block, got %s", name, data)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		p.t.Fatalf("%s: content is not text: %s", name, data)
	}
	return text.Text, res.IsError
}

func (p *mcpPeer) ok(name string, args map[string]any, v any) string {
	p.t.Helper()
	text, isErr := p.call(name, args)
	if isErr {
		p.t.Fatalf("%s(%v) failed: %s", name, args, text)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(text), v); err != nil {
			p.t.Fatalf("%s: %v: %s", name, err, text)
		}
	}
	return text
}

func (p *mcpPeer) fails(name string, args map[string]any, want ...string) string {
	p.t.Helper()
	text, isErr := p.call(name, args)
	if !isErr {
		p.t.Fatalf("%s(%v) succeeded, want an error: %s", name, args, text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			p.t.Fatalf("%s error %q does not contain %q", name, text, w)
		}
	}
	return text
}

// close disconnects the client, which closes the command's stdin, and returns the exit code.
func (p *mcpPeer) close() int {
	p.t.Helper()
	p.closeOnce.Do(func() {
		_ = p.session.Close()
		select {
		case p.exitCode = <-p.done:
		case <-time.After(10 * time.Second):
			p.t.Fatal("metronome mcp did not exit after the client disconnected")
		}
	})
	return p.exitCode
}

func (p *mcpPeer) assertProtocolStdout() {
	p.t.Helper()
	for _, line := range strings.Split(strings.TrimSuffix(p.stdout.String(), "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			p.t.Fatalf("stdout line is not a JSON-RPC frame: %q", line)
		}
	}
}

func mcpArgs(actor string, args ...string) []string {
	return append([]string{"--server", "http://metronome.test", "--as", actor, "mcp"}, args...)
}

type mcpBrief struct {
	Brief struct {
		Claim struct {
			RunID   string `json:"run_id"`
			SliceID string `json:"slice_id"`
			ItemID  string `json:"item_id"`
			Stage   string `json:"stage"`
		} `json:"claim"`
		History struct {
			Reason string `json:"reason"`
		} `json:"history"`
	} `json:"brief"`
}

type mcpChange struct {
	RunID      string     `json:"run_id"`
	LeaseUntil *time.Time `json:"lease_until"`
	AskID      string     `json:"ask_id"`
	Status     string     `json:"status"`
	Events     []struct {
		Type string `json:"type"`
	} `json:"events"`
}

func (e *env) runRecord(id string) flow.Run {
	e.t.Helper()
	c := api.Client{BaseURL: "http://metronome.test", Actor: "pat", HTTP: e.http}
	var run flow.Run
	if err := c.Get(context.Background(), "/v1/runs/"+id, &run); err != nil {
		e.t.Fatal(err)
	}
	return run
}

func (e *env) runEventKinds(id string) []string {
	e.t.Helper()
	var kinds []string
	for _, line := range strings.Split(strings.TrimSpace(e.ok("pat", "events")), "\n") {
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			continue
		}
		var data struct {
			RunID string `json:"run_id"`
		}
		if json.Unmarshal([]byte(parts[4]), &data) == nil && data.RunID == id {
			kinds = append(kinds, parts[3])
		}
	}
	return kinds
}

func countKindOf(change mcpChange, kind string) int {
	var kinds []string
	for _, ev := range change.Events {
		kinds = append(kinds, ev.Type)
	}
	return countKind(kinds, kind)
}

func countKind(kinds []string, kind string) int {
	n := 0
	for _, k := range kinds {
		if k == kind {
			n++
		}
	}
	return n
}

func TestMCPUsageErrorsKeepStdoutEmpty(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	for _, args := range [][]string{
		mcpArgs("agent", "extra"),
		mcpArgs("agent", "--every", "0"),
		mcpArgs("agent", "--runner", "\xff"),
		{"--server", "http://metronome.test", "--request-id", "example", "mcp"},
	} {
		var out, errOut bytes.Buffer
		deps := e.deps()
		deps.Stdin = strings.NewReader("")
		if code := cli.RunWithDeps(context.Background(), args, &out, &errOut, deps); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), errOut.String())
		}
	}
}

func TestMCPToolSurface(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"default", "runner"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			args := mcpArgs("agent")
			if mode == "runner" {
				args = append(args, "--runner", "example")
			}
			p := startMCP(t, newBriefEnv(t).deps(), args...)
			res, err := p.session.ListTools(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range res.Tools {
				names = append(names, tool.Name)
				for _, banned := range []string{"approve", "merge", "answer", "assign", "limit", "exec", "http", "command", "release_done", "tick"} {
					if strings.Contains(tool.Name, banned) {
						t.Errorf("tool %s exposes %s", tool.Name, banned)
					}
				}
			}
			slices.Sort(names)
			want := []string{"ask_human", "drop_work", "get_brief", "get_item", "list_work", "my_inbox", "next_work", "propose_plan", "renew", "report", "submit_work"}
			if !slices.Equal(names, want) {
				t.Fatalf("tools %v, want %v", names, want)
			}
			if code := p.close(); code != 0 {
				t.Fatal(code, p.stderr.String())
			}
			p.assertProtocolStdout()
		})
	}
}

func TestMCPGetItem(t *testing.T) {
	const token = "mcp-example-person-token"
	t.Setenv("METRONOME_TOKEN", token)
	item := flow.Item{ID: "I1", Ref: "ACME-1", Title: "Export " + token, Status: flow.ItemReleasing,
		Owner: "pat", Workstream: "example", Labels: []string{"export"}, PredictedTier: 3, ConfirmedTier: 2,
		Assignment: &flow.Assignment{Runner: "laptop", By: "pat"}, HandoffID: "H1", ProposalRevision: 11,
		ReleaseWait: &flow.ReleaseWait{Kind: "signoff", Text: "Waiting for sign-off"}}
	itemSlice := flow.Slice{ID: "I1.1", ItemID: "I1", Title: "Export API", Status: flow.SliceMerged}
	board := api.Board{
		Items: []flow.Item{item, {ID: "I2"}}, Slices: []flow.Slice{itemSlice, {ID: "I2.1", ItemID: "I2"}},
		Flags: []flow.Flag{
			{ID: "F1", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Ask: flow.AskAnswer, Question: "Item question"},
			{ID: "F2", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Ask: flow.AskAnswer, Question: "Slice question"},
			{ID: "F3", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Closed: true},
			{ID: "F4", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1.1"}},
			{ID: "F5", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I2.1"}},
		},
	}
	var calls atomic.Int32
	deps := cli.Deps{HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.RequestURI() != "/v1/board" || request.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("unexpected board request: %s %s (credential matches: %v)", request.Method, request.URL, request.Header.Get("Authorization") == "Bearer "+token)
		}
		if calls.Add(1) == 3 {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"code":"forbidden","message":"board denied"}`)
			return
		}
		if err := json.NewEncoder(w).Encode(board); err != nil {
			t.Error(err)
		}
	})}}}
	peer := startMCP(t, deps, "--server", "https://metronome.example.com", "mcp", "--runner", "laptop")
	result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_item", Arguments: map[string]any{"item_id": "I1"}})
	if err != nil || result.IsError {
		t.Fatalf("get_item: %+v, %v", result, err)
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	item.Title = "Export [redacted]"
	for _, data := range [][]byte{structured, []byte(result.Content[0].(*mcp.TextContent).Text)} {
		var view struct {
			Item   flow.Item
			Slices []flow.Slice
			Asks   []struct{ ID string }
			Notice string
		}
		if err := json.Unmarshal(data, &view); err != nil || !reflect.DeepEqual(view.Item, item) ||
			!reflect.DeepEqual(view.Slices, []flow.Slice{itemSlice}) || len(view.Asks) != 2 || view.Asks[0].ID != "F1" || view.Asks[1].ID != "F2" || view.Notice != api.ItemNotice {
			t.Fatalf("get_item response: %s (%v)", data, err)
		}
	}
	peer.fails("get_item", map[string]any{"item_id": "unknown"}, "unknown item")
	peer.fails("get_item", map[string]any{"item_id": "I1"}, "board denied")
	if calls.Load() != 3 {
		t.Fatalf("got %d requests, want one per tool call", calls.Load())
	}
}

func TestMCPRunnerIdentity(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		t.Setenv("METRONOME_RUNNER", "")
		e := newBriefEnv(t)
		e.ok("other", "next", "--runner", "other")
		p := startMCP(t, e.deps(), mcpArgs("agent")...)
		var work struct {
			Slices []struct{ ID, Status string } `json:"slices"`
		}
		p.ok("list_work", nil, &work)
		if len(work.Slices) != 2 {
			t.Fatalf("list_work: %+v", work)
		}
		var b struct {
			Claim struct {
				RunID string `json:"run_id"`
			} `json:"claim"`
		}
		if p.ok("get_brief", map[string]any{"run_id": "R1"}, &b); b.Claim.RunID != "R1" {
			t.Fatalf("get_brief: %+v", b)
		}
		p.fails("next_work", nil, "--runner NAME", "METRONOME_RUNNER")
		if runs := e.board().Runs; len(runs) != 1 {
			t.Fatalf("a claim without a runner took a slot: %+v", runs)
		}
	})
	for _, tc := range []struct {
		name, env string
		flags     []string
		want      string
	}{
		{"env", "team-env", nil, "team-env"},
		{"flag wins", "team-env", []string{"--runner", "team-flag"}, "team-flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("METRONOME_RUNNER", tc.env)
			e := newBriefEnv(t)
			p := startMCP(t, e.deps(), mcpArgs("agent", tc.flags...)...)
			p.ok("next_work", nil, nil)
			if runs := e.board().Runs; len(runs) != 1 || runs[0].RunnerID != tc.want {
				t.Fatalf("runs %+v, want runner %s", runs, tc.want)
			}
		})
	}
}

func TestMCPExecutionLifecycle(t *testing.T) {
	t.Setenv("METRONOME_RUNNER", "")
	e := newBriefEnv(t)
	p := startMCP(t, e.deps(), mcpArgs("agent", "--runner", "laptop")...)
	var work struct {
		Notice string `json:"notice"`
		Slices []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"slices"`
	}
	p.ok("list_work", map[string]any{"workstream": "default"}, &work)
	if work.Notice != api.ItemNotice || len(work.Slices) != 2 || work.Slices[0].ID != "I1.1" || work.Slices[0].Status != "queued" {
		t.Fatalf("list_work: %+v", work)
	}

	var claimed struct {
		Brief json.RawMessage `json:"brief"`
	}
	p.ok("next_work", map[string]any{"slice": "I1.1"}, &claimed)
	var claim mcpBrief
	_ = json.Unmarshal([]byte(`{"brief":`+string(claimed.Brief)+`}`), &claim)
	if claim.Brief.Claim.RunID != "R1" || claim.Brief.Claim.SliceID != "I1.1" {
		t.Fatalf("next_work: %s", claimed.Brief)
	}
	var served json.RawMessage
	p.ok("get_brief", map[string]any{"run_id": "R1"}, &served)
	withoutLease := func(raw []byte) map[string]any {
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		delete(v["claim"].(map[string]any), "lease_until")
		return v
	}
	if a, b := withoutLease(claimed.Brief), withoutLease(served); !jsonEqual(a, b) {
		t.Fatalf("get_brief differs from the claim brief:\n%v\n%v", a, b)
	}

	var renewed mcpChange
	if p.ok("renew", map[string]any{"run_id": "R1"}, &renewed); renewed.LeaseUntil == nil || len(renewed.Events) != 1 || renewed.Events[0].Type != flow.EvHeartbeat {
		t.Fatalf("renew: %+v", renewed)
	}
	p.ok("report", map[string]any{"run_id": "R1", "note": "endpoint written"}, nil)
	if run := e.runRecord("R1"); run.LastNote != "endpoint written" {
		t.Fatalf("report note: %+v", run)
	}
	p.fails("report", map[string]any{"run_id": "R1", "note": " "}, "note")

	p.fails("submit_work", map[string]any{"run_id": "R1", "branch": "mrt_R1_" + strings.Repeat("a", 43)})
	p.fails("submit_work", map[string]any{"run_id": "R1", "branch": "acme/export", "replies": []map[string]any{{"comment": "C9", "addressed": true}}}, "still open")
	p.fails("propose_plan", map[string]any{"run_id": "R1", "slices": []map[string]any{{"title": "Example", "repo": "acme/app"}}}, "planning run")
	if run := e.runRecord("R1"); run.Closed {
		t.Fatalf("denied calls closed the run: %+v", run)
	}

	e.ok("other", "next", "--runner", "other", "--slice", "I1.2")
	before := e.runEventKinds("R2")
	for tool, args := range map[string]map[string]any{
		"renew":       {"run_id": "R2"},
		"report":      {"run_id": "R2", "note": "x"},
		"drop_work":   {"run_id": "R2"},
		"ask_human":   {"run_id": "R2", "type": "answer", "question": "x"},
		"submit_work": {"run_id": "R2", "branch": "acme/x"},
	} {
		p.fails(tool, args, "run R2 is not held by this session")
	}
	if after := e.runEventKinds("R2"); !slices.Equal(before, after) || e.runRecord("R2").Closed {
		t.Fatalf("a run held elsewhere was touched: %v -> %v", before, after)
	}

	var submitted mcpChange
	p.ok("submit_work", map[string]any{"run_id": "R1", "branch": "acme/export"}, &submitted)
	if run := e.runRecord("R1"); !run.Closed || run.ClosedReason != flow.CloseSubmitted {
		t.Fatalf("submit: %+v", run)
	}
	p.fails("submit_work", map[string]any{"run_id": "R1", "branch": "acme/export"}, "not held by this session")
	if code := p.close(); code != 0 {
		t.Fatal(code, p.stderr.String())
	}
	p.assertProtocolStdout()
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func TestMCPAskAndDrop(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	p := startMCP(t, e.deps(), mcpArgs("agent", "--runner", "laptop")...)
	p.ok("next_work", map[string]any{"slice": "I1.1"}, nil)
	var asked mcpChange
	p.ok("ask_human", map[string]any{"run_id": "R1", "type": "answer", "question": "CSV or JSON?"}, &asked)
	if asked.AskID == "" || countKindOf(asked, flow.EvFlagRaised) != 1 {
		t.Fatalf("ask: %+v", asked)
	}
	if run := e.runRecord("R1"); !run.Closed || run.ClosedReason != flow.CloseFlagged {
		t.Fatalf("ask did not close the run: %+v", run)
	}
	if out := e.ok("pat", "inbox", "pat"); !strings.Contains(out, "CSV or JSON?") {
		t.Fatal(out)
	}
	p.fails("renew", map[string]any{"run_id": "R1"}, "not held")
	e.ok("pat", "answer", asked.AskID, "CSV")
	var resumed mcpBrief
	p.ok("next_work", map[string]any{"slice": "I1.1"}, &resumed)
	if resumed.Brief.Claim.RunID != "R2" || resumed.Brief.History.Reason != flow.ResumeAnswered {
		t.Fatalf("resume after answer: %+v", resumed)
	}
	p.ok("drop_work", map[string]any{"run_id": "R2"}, nil)
	if run := e.runRecord("R2"); !run.Closed || run.ClosedReason != flow.CloseReleased {
		t.Fatalf("drop: %+v", run)
	}
}

func TestMCPPlanningProposal(t *testing.T) {
	t.Parallel()
	e := newServiceEnv(t, store.NewMemory())
	seedPlanning(e)
	p := startMCP(t, e.deps(), "--server", e.serverURL(), "--as", "planner", "mcp", "--runner", "laptop")
	p.fails("next_work", map[string]any{"stage": "plan", "slice": "I1.1"}, "--slice cannot be used with --stage plan")
	var claimed mcpBrief
	p.ok("next_work", map[string]any{"stage": "plan", "item": "I1"}, &claimed)
	if claimed.Brief.Claim.Stage != "plan" || claimed.Brief.Claim.RunID != "R1" || claimed.Brief.Claim.ItemID != "I1" {
		t.Fatalf("planning claim: %+v", claimed)
	}
	p.fails("ask_human", map[string]any{"run_id": "R1", "type": "approve", "question": "Approve?"}, "planning approval is requested by proposing a plan")
	p.fails("submit_work", map[string]any{"run_id": "R1", "branch": "acme/plan"}, "is a planning run")
	proposal := map[string]any{"run_id": "R1", "slices": []map[string]any{{"title": "Export CSV", "repo": "acme/app", "criteria": []string{"CSV"}}}}
	proposal["request_id"] = "slack:internal"
	p.fails("propose_plan", proposal, "reserved idempotency key")
	if board := e.board(); len(board.PlanRuns) != 1 || len(board.Flags) != 0 {
		t.Fatalf("denials changed the run: %+v", board)
	}
	var proposed mcpChange
	proposal["request_id"] = "example-plan"
	p.ok("propose_plan", proposal, &proposed)
	if !strings.Contains(proposed.Status, "not approved") {
		t.Fatalf("propose: %+v", proposed)
	}
	board := e.board()
	if it := board.Items[0]; it.Status != flow.ItemPlanning || len(it.Proposal) != 1 || len(board.Slices) != 0 || len(board.PlanRuns) != 0 {
		t.Fatalf("proposal must await the owner's approval: %+v", board)
	}
	if len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskApprove || board.Flags[0].Owner != "pat" {
		t.Fatalf("owner was not asked to approve: %+v", board.Flags)
	}
	e.ok("pat", "plan", "approve", "I1")
	if board := e.board(); len(board.Slices) != 1 {
		t.Fatalf("approval did not create the slice: %+v", board.Slices)
	}
}

func TestMCPPlanningProposalAutomaticallyApproved(t *testing.T) {
	t.Parallel()
	e := newServiceEnv(t, store.NewMemory())
	e.ok("pat", "workstream", "create", "example")
	e.ok("pat", "workstream", "set", "example", "--plan-approval", "never")
	e.ok("pat", "backlog", "sync", "--workstream", "example", e.file("items.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: intp(1)}}}))
	p := startMCP(t, e.deps(), "--server", e.serverURL(), "--as", "planner", "mcp", "--runner", "laptop")
	var claimed mcpBrief
	p.ok("next_work", map[string]any{"stage": "plan", "item": "I1"}, &claimed)
	var proposed mcpChange
	p.ok("propose_plan", map[string]any{"run_id": claimed.Brief.Claim.RunID, "slices": []map[string]any{{"title": "Export CSV", "repo": "acme/app"}}}, &proposed)
	if !strings.Contains(proposed.Status, "approved automatically by the workstream's plan gate") || e.board().Items[0].AutoApproval == nil {
		t.Fatal(proposed)
	}
}

type briefFailureTransport struct {
	next  http.RoundTripper
	armed atomic.Bool
}

func (ft *briefFailureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/board" && ft.armed.CompareAndSwap(true, false) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Body: io.NopCloser(strings.NewReader("busy")), Header: http.Header{}, Request: r}, nil
	}
	res, err := ft.next.RoundTrip(r)
	if err == nil && r.Method == http.MethodPost && (r.URL.Path == "/v1/claims" || r.URL.Path == "/v1/plan/claims") && res.StatusCode == http.StatusOK {
		ft.armed.Store(true)
	}
	return res, err
}

func TestMCPBriefFailureKeepsClaim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stage, claimed string
		setup          func(*testing.T) *env
		args           map[string]any
	}{
		{"execute", flow.EvSliceClaimed, newBriefEnv, map[string]any{"slice": "I1.1"}},
		{"plan", flow.EvPlanClaimed, func(t *testing.T) *env { e := newEnv(t); seedPlanning(e); return e }, map[string]any{"stage": "plan", "item": "I1"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			t.Parallel()
			e := tc.setup(t)
			deps := e.deps()
			deps.HTTP = &http.Client{Transport: &briefFailureTransport{next: e.http.Transport}}
			p := startMCP(t, deps, mcpArgs("agent", "--runner", "laptop")...)
			p.fails("next_work", tc.args, "run R1 claimed", "but its brief could not be read", "get_brief with run_id R1")
			board := e.board()
			if len(board.Runs)+len(board.PlanRuns) != 1 {
				t.Fatalf("open runs: %+v %+v", board.Runs, board.PlanRuns)
			}
			var b struct {
				Claim struct {
					RunID string `json:"run_id"`
				} `json:"claim"`
			}
			if p.ok("get_brief", map[string]any{"run_id": "R1"}, &b); b.Claim.RunID != "R1" {
				t.Fatalf("get_brief: %+v", b)
			}
			if n := countKind(e.runEventKinds("R1"), tc.claimed); n != 1 {
				t.Fatalf("%d %s events, want 1", n, tc.claimed)
			}
			if board := e.board(); len(board.Runs)+len(board.PlanRuns) != 1 {
				t.Fatal("get_brief took another slot")
			}
			p.ok("drop_work", map[string]any{"run_id": "R1"}, nil)
			if run := e.runRecord("R1"); !run.Closed || run.ClosedReason != flow.CloseReleased {
				t.Fatalf("drop: %+v", run)
			}
		})
	}
}

// heartbeatCounter counts the heartbeat requests sent for each run. While a test holds gate, heartbeats wait.
type heartbeatCounter struct {
	next     http.RoundTripper
	gate     sync.Mutex
	mu       sync.Mutex
	counts   map[string]int
	contexts map[string]context.Context
}

func countHeartbeats(next http.RoundTripper) *heartbeatCounter {
	return &heartbeatCounter{next: next, counts: map[string]int{}, contexts: map[string]context.Context{}}
}

func (hc *heartbeatCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/runs/")
	if id, isHeartbeat := strings.CutSuffix(id, "/heartbeat"); ok && isHeartbeat && r.Method == http.MethodPost {
		hc.gate.Lock()
		defer hc.gate.Unlock()
		hc.mu.Lock()
		hc.counts[id]++
		hc.contexts[id] = r.Context()
		hc.mu.Unlock()
	}
	return hc.next.RoundTrip(r)
}

func (hc *heartbeatCounter) count(id string) int {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.counts[id]
}

// assertNoMoreHeartbeats fails if more than slack heartbeats for id follow the count at the call.
func (hc *heartbeatCounter) assertNoMoreHeartbeats(t *testing.T, id string, slack int, after string) {
	t.Helper()
	n := hc.count(id)
	hc.mu.Lock()
	ctx := hc.contexts[id]
	hc.mu.Unlock()
	if ctx == nil {
		t.Fatalf("no renewal request observed for %s", id)
	}
	// Terminal tools and disconnect wait for monitor.stop; on a tracker conflict,
	// startRenewal cancels this context only after renew has returned.
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("renewal for %s did not stop after %s", id, after)
	}
	if got := hc.count(id); got > n+slack {
		t.Fatalf("%d heartbeats for %s after %s, want at most %d", got-n, id, after, slack)
	}
}

func TestMCPTerminalToolsStopRenewal(t *testing.T) {
	t.Parallel()
	planning := func(t *testing.T) *env { e := newEnv(t); seedPlanning(e); return e }
	for _, tc := range []struct {
		tool  string
		setup func(*testing.T) *env
		claim map[string]any
		args  map[string]any
	}{
		{"submit_work", newBriefEnv, map[string]any{"slice": "I1.1"}, map[string]any{"run_id": "R1", "branch": "acme/export"}},
		{"drop_work", newBriefEnv, map[string]any{"slice": "I1.1"}, map[string]any{"run_id": "R1"}},
		{"ask_human", newBriefEnv, map[string]any{"slice": "I1.1"}, map[string]any{"run_id": "R1", "type": "answer", "question": "CSV or JSON?"}},
		{"propose_plan", planning, map[string]any{"stage": "plan", "item": "I1"},
			map[string]any{"run_id": "R1", "slices": []map[string]any{{"title": "Export CSV", "repo": "acme/app"}}}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			e := tc.setup(t)
			deps := e.deps()
			counter := countHeartbeats(e.http.Transport)
			deps.HTTP = &http.Client{Transport: counter}
			p := startMCP(t, deps, mcpArgs("agent", "--runner", "laptop", "--every", "20ms")...)
			p.ok("next_work", tc.claim, nil)
			waitFor(t, func() bool { return counter.count("R1") >= 2 })
			p.ok(tc.tool, tc.args, nil)
			counter.assertNoMoreHeartbeats(t, "R1", 0, tc.tool)
			if run := e.runRecord("R1"); !run.Closed {
				t.Fatalf("%s left the run open: %+v", tc.tool, run)
			}
			if code := p.close(); code != 0 {
				t.Fatal(code, p.stderr.String())
			}
		})
	}
}

func TestMCPLeaseLifecycle(t *testing.T) {
	t.Parallel()
	clock := newRunClock()
	e := newBriefEnvWithClock(t, clock)
	deps := e.deps()
	counter := countHeartbeats(e.http.Transport)
	deps.HTTP = &http.Client{Transport: counter}
	p := startMCP(t, deps, mcpArgs("agent", "--runner", "laptop", "--every", "20ms")...)
	p.ok("next_work", map[string]any{"slice": "I1.1"}, nil)
	waitFor(t, func() bool { return counter.count("R1") >= 2 })

	// The tracker closes the held run itself; renewal stops after the heartbeat that learns of it.
	counter.gate.Lock()
	clock.advance(16 * time.Minute)
	e.ok("pat", "tick")
	if run := e.runRecord("R1"); !run.Closed || run.ClosedReason != flow.CloseLeaseExpired {
		counter.gate.Unlock()
		t.Fatalf("lease did not expire: %+v", run)
	}
	expired := counter.count("R1")
	counter.gate.Unlock()
	waitFor(t, func() bool { return strings.Contains(p.stderr.String(), "run R1 is closed; stopped renewing") })
	if got := counter.count("R1"); got > expired+1 {
		t.Fatalf("%d heartbeats after the tracker closed the run, want at most 1", got-expired)
	}
	counter.assertNoMoreHeartbeats(t, "R1", 0, "the conflict")

	p.ok("next_work", map[string]any{"slice": "I1.2"}, nil)
	waitFor(t, func() bool { return counter.count("R2") >= 1 })
	if code := p.close(); code != 0 {
		t.Fatal(code, p.stderr.String())
	}
	disconnected := e.runEventKinds("R2")
	counter.assertNoMoreHeartbeats(t, "R2", 0, "disconnect")
	if after := e.runEventKinds("R2"); !slices.Equal(disconnected, after) || countKind(after, flow.EvRunClosed) != 0 {
		t.Fatalf("disconnect renewed, dropped or replayed: %v", after)
	}
	if run := e.runRecord("R2"); run.Closed {
		t.Fatalf("disconnect closed the run: %+v", run)
	}

	clock.advance(16 * time.Minute)
	e.ok("pat", "tick")
	if run := e.runRecord("R2"); !run.Closed || run.ClosedReason != flow.CloseLeaseExpired {
		t.Fatalf("lease did not expire: %+v", run)
	}
	var next struct {
		Claim   struct{ RunID, SliceID string }
		History struct {
			Reason string `json:"reason"`
		} `json:"history"`
	}
	if err := json.Unmarshal([]byte(e.ok("other", "next", "--runner", "other", "--json")), &next); err != nil {
		t.Fatal(err)
	}
	if next.History.Reason != flow.ResumeLeaseExpired {
		t.Fatalf("abandoned slice was not claimable as expired: %+v", next)
	}
	p.assertProtocolStdout()
}

type recordedRequest struct{ path, auth string }

type credentialServer struct {
	url, userToken, refreshToken string
	mu                           sync.Mutex
	requests                     []recordedRequest
	// echo, while set, makes every request fail with a tracker error quoting each credential the server has seen.
	echo atomic.Pointer[string]
	// echoKeys, while set, makes run briefs answer with each credential the server has seen as a JSON object key.
	echoKeys atomic.Pointer[string]
	// before, while set, runs before the tracker serves each request.
	before atomic.Pointer[func(*http.Request)]
}

func (cs *credentialServer) recorded() []recordedRequest {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Clone(cs.requests)
}

func (cs *credentialServer) auth(match func(path string) bool) []string {
	var out []string
	for _, r := range cs.recorded() {
		if match(r.path) {
			out = append(out, r.auth)
		}
	}
	return out
}

func newCredentialServer(t *testing.T) *credentialServer {
	t.Helper()
	ctx := t.Context()
	events := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), events, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	must(eng.StartPlan(ctx, "pat", "", "", "I1"))
	must(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, ""))
	must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	issuer := oidctest.New(t)
	cs := &credentialServer{refreshToken: "example-refresh-0123456789"}
	cs.userToken = oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
	})
	issuer.Token = func(url.Values) map[string]any {
		return map[string]any{"access_token": cs.userToken, "refresh_token": cs.refreshToken, "expires_in": 3600}
	}
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}, Config: api.AuthConfig{Issuer: issuer.URL, ClientID: "example-cli", CLIToken: "access_token"}})
	svc.Ready(eng, events)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		cs.requests = append(cs.requests, recordedRequest{r.URL.Path, r.Header.Get("Authorization")})
		var seen []string
		for _, req := range cs.requests {
			if req.auth != "" && !slices.Contains(seen, req.auth) {
				seen = append(seen, req.auth)
			}
		}
		cs.mu.Unlock()
		if extra := cs.echo.Load(); extra != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(flow.Error{Code: "unavailable", Message: "echo " + strings.Join(append(seen, *extra), " | ")})
			return
		}
		if extra := cs.echoKeys.Load(); extra != nil && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/brief") {
			keys := map[string]any{}
			for _, key := range append(seen, *extra) {
				keys[key] = "x"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"claim": map[string]any{"run_id": "R1"}, "nested": []any{keys}, "top": keys})
			return
		}
		if before := cs.before.Load(); before != nil {
			(*before)(r)
		}
		svc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cs.url = server.URL
	return cs
}

func TestMCPStdioUsesServerAndCredentials(t *testing.T) {
	for _, mode := range []string{"token", "token-none", "cached", "none"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("METRONOME_ACTOR", "")
			t.Setenv("METRONOME_RUN_TOKEN", "")
			t.Setenv("METRONOME_RUNNER", "")
			t.Setenv("METRONOME_CREDENTIALS", "")
			cs := newCredentialServer(t)
			unused := newCredentialServer(t)
			deps := cli.Deps{ConfigDir: t.TempDir()}
			t.Setenv("METRONOME_TOKEN", cs.userToken)
			switch mode {
			case "cached":
				t.Setenv("METRONOME_TOKEN", "")
				login := deps
				login.Wait = func(context.Context, time.Duration) error { return nil }
				login.OpenBrowser = func(string) error { return nil }
				var output bytes.Buffer
				if code := cli.RunWithDeps(t.Context(), []string{"login", "--server", cs.url}, &output, &output, login); code != 0 {
					t.Fatalf("device sign-in failed: %s", output.String())
				}
			case "token-none":
				// METRONOME_CREDENTIALS=none only skips the login cache; an explicit token still wins.
				t.Setenv("METRONOME_CREDENTIALS", "none")
			case "none":
				t.Setenv("METRONOME_TOKEN", "")
				t.Setenv("METRONOME_CREDENTIALS", "none")
			}
			p := startMCP(t, deps, "--server", cs.url, "mcp", "--runner", "example", "--every", "20ms")
			bearer := "Bearer " + cs.userToken
			if mode == "none" {
				p.fails("list_work", nil, "sign-in required", "metronome login")
				p.fails("next_work", nil, "sign-in required")
				for _, r := range cs.recorded() {
					if r.auth != "" {
						t.Fatalf("METRONOME_CREDENTIALS=none sent a bearer to %s", r.path)
					}
				}
			} else {
				p.ok("list_work", nil, nil)
				var claimed mcpBrief
				p.ok("next_work", nil, &claimed)
				if claimed.Brief.Claim.RunID != "R1" {
					t.Fatalf("claim: %+v", claimed)
				}
				waitFor(t, func() bool {
					return len(cs.auth(func(path string) bool { return path == "/v1/runs/R1/heartbeat" })) >= 1
				})
				p.ok("report", map[string]any{"run_id": "R1", "note": "example"}, nil)
				p.ok("get_brief", map[string]any{"run_id": "R1"}, nil)
				p.ok("submit_work", map[string]any{"run_id": "R1", "branch": "example/branch"}, nil)
				for _, r := range cs.recorded() {
					runScoped := r.path == "/v1/runs/R1/brief" || r.path == "/v1/runs/R1/submit"
					switch {
					case r.path == "/v1/board" || r.path == "/v1/claims" || r.path == "/v1/runs/R1/history":
						if r.auth != bearer {
							t.Fatalf("%s sent %.20q, want the user's bearer", r.path, r.auth)
						}
					case runScoped:
						if !strings.HasPrefix(r.auth, "Bearer mrt_R1_") {
							t.Fatalf("%s did not send the run token", r.path)
						}
					}
				}
				heartbeats := cs.auth(func(path string) bool { return path == "/v1/runs/R1/heartbeat" })
				if !slices.Contains(heartbeats, bearer) || !slices.ContainsFunc(heartbeats, func(a string) bool { return strings.HasPrefix(a, "Bearer mrt_R1_") }) {
					t.Fatal("want renewal with the user's bearer and the report with the run token")
				}
			}
			if code := p.close(); code != 0 {
				t.Fatalf("exit %d: %s", code, p.stderr.String())
			}
			p.assertProtocolStdout()
			if len(unused.recorded()) != 0 {
				t.Fatal("requests reached a server other than --server")
			}
			outputs := append([]string{p.stdout.String(), p.stderr.String()}, p.results...)
			for _, output := range outputs {
				if strings.Contains(output, cs.userToken) || strings.Contains(output, cs.refreshToken) || strings.Contains(output, "mrt_") || flow.HoldsRunToken(output) {
					t.Fatalf("credential in tool output or diagnostics: %.200s", output)
				}
			}
		})
	}
}

func TestMCPClaimReplayKeepsRunTokenCurrent(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("METRONOME_RUN_TOKEN", "")
	t.Setenv("METRONOME_RUNNER", "")
	t.Setenv("METRONOME_CREDENTIALS", "")
	cs := newCredentialServer(t)
	t.Setenv("METRONOME_TOKEN", cs.userToken)
	p := startMCP(t, cli.Deps{ConfigDir: t.TempDir()}, "--server", cs.url, "mcp", "--runner", "example")
	var first, replay mcpBrief
	p.ok("next_work", map[string]any{"request_id": "claim-1"}, &first)
	p.ok("next_work", map[string]any{"request_id": "claim-1"}, &replay)
	if first.Brief.Claim.RunID != "R1" || replay.Brief.Claim.RunID != "R1" {
		t.Fatalf("replay claimed other work: %+v then %+v", first, replay)
	}
	p.ok("report", map[string]any{"run_id": "R1", "note": "after replay"}, nil)
	p.ok("drop_work", map[string]any{"run_id": "R1"}, nil)
	if code := p.close(); code != 0 {
		t.Fatalf("exit %d: %s", code, p.stderr.String())
	}
}

func TestMCPConcurrentDuplicateClaimsKeepNewestToken(t *testing.T) {
	for _, finish := range []string{"submit", "drop"} {
		t.Run(finish, func(t *testing.T) {
			t.Setenv("METRONOME_ACTOR", "")
			t.Setenv("METRONOME_RUN_TOKEN", "")
			t.Setenv("METRONOME_RUNNER", "")
			t.Setenv("METRONOME_CREDENTIALS", "")
			cs := newCredentialServer(t)
			t.Setenv("METRONOME_TOKEN", cs.userToken)
			// The first claim's brief read is slow, so without serialization the replay would hold its token first.
			claimed := make(chan struct{})
			contended := make(chan struct{})
			gate := make(chan struct{})
			notifyContention := sync.OnceFunc(func() { close(contended) })
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(cli.SetClaimContendedHook(func(id string) {
				if id == "claim-1" {
					notifyContention()
				}
			}))
			var slowed atomic.Bool
			var claims atomic.Int32
			before := func(r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/claims" && claims.Add(1) > 1 {
					select {
					case <-gate:
					default:
						t.Error("second claim reached tracker before first brief completed")
						release()
					}
				}
				if r.Method == http.MethodGet && r.URL.Path == "/v1/runs/R1/history" && slowed.CompareAndSwap(false, true) {
					close(claimed)
					<-gate
				}
			}
			cs.before.Store(&before)
			p := startMCP(t, cli.Deps{ConfigDir: t.TempDir()}, "--server", cs.url, "mcp", "--runner", "example")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			t.Cleanup(cancel)
			t.Cleanup(release)
			type outcome struct {
				res *mcp.CallToolResult
				err error
			}
			results := make(chan outcome, 2)
			claim := func() {
				res, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: "next_work", Arguments: map[string]any{"request_id": "claim-1"}})
				results <- outcome{res, err}
			}
			go claim()
			select {
			case <-claimed:
			case <-ctx.Done():
				t.Fatal("first claim did not reach history gate")
			}
			go claim()
			select {
			case <-contended:
				release()
			case <-gate:
				t.Fatal("claim serialization failed")
			case <-ctx.Done():
				t.Fatal("second claim did not contend for the lock")
			}
			for range 2 {
				var o outcome
				select {
				case o = <-results:
				case <-ctx.Done():
					t.Fatal("duplicate claim did not complete")
				}
				if o.err != nil {
					t.Fatalf("next_work: %v", o.err)
				}
				text := o.res.Content[0].(*mcp.TextContent).Text
				var b mcpBrief
				if o.res.IsError || json.Unmarshal([]byte(text), &b) != nil || b.Brief.Claim.RunID != "R1" {
					t.Fatalf("duplicate claim: %s", text)
				}
			}
			p.ok("report", map[string]any{"run_id": "R1", "note": "after concurrent replay"}, nil)
			if finish == "submit" {
				p.ok("submit_work", map[string]any{"run_id": "R1", "branch": "acme/example"}, nil)
			} else {
				p.ok("drop_work", map[string]any{"run_id": "R1"}, nil)
			}
			if code := p.close(); code != 0 {
				t.Fatalf("exit %d: %s", code, p.stderr.String())
			}
			p.assertProtocolStdout()
		})
	}
}

func TestMCPRedactsEchoedCredentials(t *testing.T) {
	for _, mode := range []string{"token", "cached"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("METRONOME_ACTOR", "")
			t.Setenv("METRONOME_RUN_TOKEN", "")
			t.Setenv("METRONOME_RUNNER", "")
			t.Setenv("METRONOME_CREDENTIALS", "")
			cs := newCredentialServer(t)
			deps := cli.Deps{ConfigDir: t.TempDir()}
			t.Setenv("METRONOME_TOKEN", cs.userToken)
			// The CLI only knows the refresh token when it signed in itself.
			extra := "no refresh token"
			if mode == "cached" {
				t.Setenv("METRONOME_TOKEN", "")
				login := deps
				login.Wait = func(context.Context, time.Duration) error { return nil }
				login.OpenBrowser = func(string) error { return nil }
				var output bytes.Buffer
				if code := cli.RunWithDeps(t.Context(), []string{"login", "--server", cs.url}, &output, &output, login); code != 0 {
					t.Fatalf("device sign-in failed: %s", output.String())
				}
				extra = cs.refreshToken
			}
			p := startMCP(t, deps, "--server", cs.url, "mcp", "--runner", "example", "--every", "20ms")
			p.ok("next_work", nil, nil)
			p.ok("report", map[string]any{"run_id": "R1", "note": "example"}, nil)
			cs.echo.Store(&extra)
			p.fails("list_work", nil, "echo Bearer [", " | Bearer [")
			p.fails("report", map[string]any{"run_id": "R1", "note": "example"}, "echo Bearer [", " | Bearer [")
			waitFor(t, func() bool {
				return strings.Contains(p.stderr.String(), "renew R1: unavailable: echo Bearer [REDACTED]")
			})
			cs.echo.Store(nil)
			cs.echoKeys.Store(&extra)
			if text := p.ok("get_brief", map[string]any{"run_id": "R1"}, nil); !strings.Contains(text, `"Bearer [REDACTED]":"x"`) {
				t.Fatalf("brief keys not redacted: %.300s", text)
			}
			cs.echoKeys.Store(nil)
			p.ok("drop_work", map[string]any{"run_id": "R1"}, nil)
			if code := p.close(); code != 0 {
				t.Fatalf("exit %d: %s", code, p.stderr.String())
			}
			p.assertProtocolStdout()
			for _, output := range append([]string{p.stdout.String(), p.stderr.String()}, p.results...) {
				if strings.Contains(output, cs.userToken) || strings.Contains(output, cs.refreshToken) || strings.Contains(output, "mrt_") || flow.HoldsRunToken(output) {
					t.Fatalf("echoed credential in tool output or diagnostics: %.300s", output)
				}
			}
		})
	}
}

func TestMCPListWorkGroups(t *testing.T) {
	t.Setenv("METRONOME_RUNNER", "")
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "billing")
	e.ok("sam", "workstream", "create", "search")
	e.ok("pat", "workstream", "set", "billing", "--groups", "Platform,pat")
	e.ok("sam", "workstream", "set", "search", "--groups", "platform")
	e.ok("pat", "backlog", "sync", "--workstream", "billing", e.file("billing.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Billing task", Owner: "pat"}}}))
	e.ok("sam", "backlog", "sync", "--workstream", "search", e.file("search.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-2", Title: "Search task", Owner: "sam"}}}))
	e.ok("operator", "backlog", "sync", "--workstream", "default", e.file("default.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-3", Title: "Default task", Owner: "lee"}}}))

	p := startMCP(t, e.deps(), mcpArgs("pat")...)
	type workResult struct {
		Workstreams []struct {
			Name   string   `json:"name"`
			Groups []string `json:"groups"`
		} `json:"workstreams"`
		Items []struct {
			Ref        string `json:"ref"`
			Workstream string `json:"workstream"`
		} `json:"items"`
	}

	var all workResult
	p.ok("list_work", nil, &all)
	byName := map[string][]string{}
	for _, ws := range all.Workstreams {
		byName[ws.Name] = ws.Groups
	}
	if !slices.Equal(byName["billing"], []string{"pat", "platform"}) || !slices.Equal(byName["search"], []string{"platform"}) || len(byName["default"]) != 0 {
		t.Fatalf("unexpected groups in unfiltered list_work: %+v", all.Workstreams)
	}

	var patGroup workResult
	p.ok("list_work", map[string]any{"group": "pat"}, &patGroup)
	if len(patGroup.Workstreams) != 1 || patGroup.Workstreams[0].Name != "billing" || !slices.Equal(patGroup.Workstreams[0].Groups, []string{"pat", "platform"}) ||
		len(patGroup.Items) != 1 || patGroup.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected pat group list_work: %+v", patGroup)
	}

	var platformGroup workResult
	p.ok("list_work", map[string]any{"group": "Platform"}, &platformGroup)
	if len(platformGroup.Workstreams) != 2 || platformGroup.Workstreams[0].Name != "billing" || platformGroup.Workstreams[1].Name != "search" || len(platformGroup.Items) != 2 {
		t.Fatalf("unexpected platform group list_work: %+v", platformGroup)
	}

	var matchingIntersection workResult
	p.ok("list_work", map[string]any{"workstream": "billing", "group": "platform"}, &matchingIntersection)
	if len(matchingIntersection.Workstreams) != 1 || matchingIntersection.Workstreams[0].Name != "billing" || len(matchingIntersection.Items) != 1 || matchingIntersection.Items[0].Ref != "ACME-1" {
		t.Fatalf("unexpected matching intersection list_work: %+v", matchingIntersection)
	}

	var disjointIntersection workResult
	p.ok("list_work", map[string]any{"workstream": "search", "group": "pat"}, &disjointIntersection)
	if len(disjointIntersection.Workstreams) != 0 || len(disjointIntersection.Items) != 0 {
		t.Fatalf("unexpected disjoint intersection list_work: %+v", disjointIntersection)
	}

	p.fails("list_work", map[string]any{"workstream": "unknown", "group": "platform"}, "unknown workstream")
	p.fails("list_work", map[string]any{"group": "bad/group"}, "invalid group")

	if code := p.close(); code != 0 {
		t.Fatalf("exit %d: %s", code, p.stderr.String())
	}
}
