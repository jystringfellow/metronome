package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCriteriaCLI(t *testing.T) {
	e := newBriefEnv(t)
	for _, args := range [][]string{
		{"criteria", "revise", "I1.1", "--revision", "0", "--reason", strings.Repeat("界", 2001), "--criterion", "new"},
		{"criteria", "revise", "I1.1", "--revision", "0", "--reason", "correct", "--criterion", strings.Repeat("界", 1001)},
		{"criteria", "revise", "I1.1", "--reason", "correct", "--criterion", "new"},
		{"criteria", "revise", "I1.1", "--revision", "-1", "--reason", "correct", "--criterion", "new"},
	} {
		if text, code := e.run("pat", args...); code == 0 {
			t.Fatal(text)
		}
	}
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "correct", "--criterion", "new")
	for _, mode := range []string{"text", "json"} {
		args := []string{"status", "I1.1"}
		if mode == "json" {
			args = append(args, "--json")
		}
		text := e.ok("pat", args...)
		wants := []string{"criteria_revision", "criteria_history", "correct", "new", "pat"}
		if mode == "text" {
			wants = []string{"criteria revision", "criteria history", "correct", "new", "pat"}
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Fatal(want, text)
			}
		}
	}
	file := filepath.Join(t.TempDir(), "criteria.json")
	if err := os.WriteFile(file, []byte(`["newer", "second"]`), 0600); err != nil {
		t.Fatal(err)
	}
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "1", "--reason", "correct again", "--file", file)
	if err := os.WriteFile(file, []byte("- final\n\n- second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "2", "--reason", "final", "--file", file)
	if err := os.WriteFile(file, []byte(`[broken`), 0600); err != nil {
		t.Fatal(err)
	}
	if text, code := e.run("pat", "criteria", "revise", "I1.1", "--revision", "3", "--reason", "bad", "--file", file); code == 0 {
		t.Fatal(text)
	}
	if text, code := e.run("operator", "criteria", "revise", "I1.1", "--revision", "3", "--reason", "bad", "--criterion", "new"); code == 0 {
		t.Fatal(text)
	}
}

func TestCriteriaCLIRejectsInvalidFiles(t *testing.T) {
	for _, contents := range []string{`["invalid ` + "\xff" + `"]`, "- invalid \xff\n"} {
		t.Run(fmt.Sprintf("%q", contents), func(t *testing.T) {
			e := newBriefEnv(t)
			file := filepath.Join(t.TempDir(), "criteria.json")
			if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"criteria", "revise", "I1.1", "--revision", "0", "--reason", "correction", "--file", file}
			if text, code := e.run("pat", args...); code == 0 || !strings.Contains(text, "UTF-8") {
				t.Fatal("invalid UTF-8 file was accepted", text, code)
			}
			if sl := e.board().Slices[0]; sl.CriteriaRevision != 0 || len(sl.CriteriaHistory) != 0 {
				t.Fatal("invalid file changed criteria", sl)
			}
			// A replacement character supplied deliberately is valid Unicode.
			if err := os.WriteFile(file, []byte(`["café �"]`), 0600); err != nil {
				t.Fatal(err)
			}
			e.ok("pat", args...)
			if sl := e.board().Slices[0]; sl.CriteriaRevision != 1 || sl.Criteria[0] != "café �" {
				t.Fatal(sl)
			}
		})
	}
}

func TestMCPCriteriaRevision(t *testing.T) {
	for _, test := range []itemWriteTest{
		{tool: "revise_criteria", args: map[string]any{"target": "I1.1", "revision": 0, "criteria": []string{"new"}, "reason": strings.Repeat("界", 2001)}, noForm: true},
		{tool: "revise_criteria", args: map[string]any{"target": "I1.1", "revision": 0, "criteria": []string{strings.Repeat("界", 1001)}, "reason": "correct"}, noForm: true},
		{tool: "revise_criteria", path: "/v1/criteria/revise", body: `{"target":{"kind":"slice","id":"I1.1"},"criteria":["new criterion"],"reason":"correction","revision":0}`, status: "criteria_revised", args: map[string]any{"target": "I1.1", "revision": 0, "criteria": []string{"new criterion"}, "reason": "correction"}, shown: []string{"new criterion", "correction", "revision 0"}},
		{tool: "revise_criteria", actor: "operator", args: map[string]any{"target": "I1.1", "revision": 0, "criteria": []string{"new criterion"}, "reason": "correction"}, forbidden: true, noForm: true},
	} {
		t.Run(test.actor, func(t *testing.T) { runItemWrite(t, newBriefEnv(t), "", test) })
	}
}

func TestCriteriaCLIReportsAndMCP(t *testing.T) {
	for _, action := range []string{"report", "submit", "ask"} {
		t.Run(action, func(t *testing.T) {
			e := newBriefEnv(t)
			e.ok("agent", "next", "--runner", "example", "--json")
			e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "correction", "--criterion", "new")
			args := []string{action, "R1"}
			if action == "submit" {
				args = append(args, "--branch", "example")
			}
			if action == "ask" {
				args = []string{"ask", "--run", "R1", "--type", "answer", "--question", "clarify?"}
			}
			if out := e.ok("agent", args...); !strings.Contains(out, "criteria changed since claim") {
				t.Fatal(out)
			}
		})
	}
	for _, action := range []string{"renew", "report", "submit_work", "ask_human"} {
		t.Run("mcp/"+action, func(t *testing.T) {
			e := newBriefEnv(t)
			peer := startMCP(t, e.deps(), mcpArgs("agent", "--runner", "example")...)
			peer.ok("next_work", map[string]any{}, nil)
			e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "correction", "--criterion", "new")
			args := map[string]any{"run_id": "R1"}
			if action == "report" {
				args["note"] = "progress"
			}
			if action == "submit_work" {
				args["branch"] = "example"
			}
			if action == "ask_human" {
				args["type"] = "answer"
				args["question"] = "clarify?"
			}
			var out map[string]any
			peer.ok(action, args, &out)
			if out["criteria_revision"] != float64(1) {
				t.Fatal(out)
			}
			if peer.close() != 0 {
				t.Fatal(peer.stderr.String())
			}
		})
	}
}

func TestMCPCriteriaInvalidatesPreparedMerge(t *testing.T) {
	scenario := writeFixture(t, "merge_pr")
	tiers, approvers := []int{scenario.env.board().Items[0].ConfirmedTier}, []string{"team"}
	if _, err := scenario.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &approvers}); err != nil {
		t.Fatal(err)
	}
	deps := scenario.env.deps()
	peer := startMCPWith(t, deps, mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		scenario.env.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "review correction", "--criterion", "updated")
		return acceptMCP(ctx, req)
	}}, mcpArgs("pat", "--write")...)
	result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
	assertToolError(t, result, err, "conflict", 409)
	if log := scenario.fake.log(t); strings.Contains(log, "<-X>") {
		t.Fatal("stale confirmation called GitHub mutation", log)
	}
	board := scenario.env.board()
	sl := board.Slices[0]
	if sl.Status != flow.SliceApproved || sl.MergeAsk == nil || !sl.MergeAsk.CriteriaOutOfDate || sl.MergeAsk.CriteriaRevision != 0 || sl.MergeAsk.CurrentCriteriaRevision != 1 {
		t.Fatal(sl)
	}
	var inbox struct {
		Asks []struct {
			Outdated bool  `json:"criteria_out_of_date"`
			Current  int64 `json:"current_criteria_revision"`
		} `json:"asks"`
	}
	peer.ok("my_inbox", nil, &inbox)
	if len(inbox.Asks) != 1 || !inbox.Asks[0].Outdated || inbox.Asks[0].Current != 1 {
		t.Fatal(inbox)
	}
	if peer.close() != 0 {
		t.Fatal(peer.stderr.String())
	}
	for _, want := range []string{"raised revision 0", "current 1", "out of date: true"} {
		if text := scenario.env.ok("pat", "status", "I1.1"); !strings.Contains(text, want) {
			t.Fatal(text, want)
		}
	}
	// A fresh confirmation is still permitted under the existing merge gates.
	fresh := startMCPWith(t, deps, mcpClientOptions{elicit: acceptMCP}, mcpArgs("pat", "--write")...)
	fresh.ok("merge_pr", scenario.args, nil)
	if fresh.close() != 0 {
		t.Fatal(fresh.stderr.String())
	}
}

func requireCriteriaText(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
}

func TestCriteriaVisibility(t *testing.T) {
	e := newBriefEnv(t)
	e.ok("pat", "criteria", "revise", "I1", "--revision", "0", "--reason", "item first reason", "--criterion", "item first")
	e.ok("pat", "criteria", "revise", "I1", "--revision", "1", "--reason", "item current reason", "--criterion", "item current")
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "slice first reason", "--criterion", "slice first")
	// Withdraw the never-claimed baseline and expose its criteria through the item.
	e.ok("pat", "plan", "send-back", "I1", "--reason", "replace baseline")
	for _, args := range [][]string{{"status", "I1"}, {"status", "I1", "--json"}, {"board", "--json"}, {"events"}} {
		text := e.ok("pat", args...)
		requireCriteriaText(t, text, "item current", "item first", "item current reason", "slice first", "slice first reason", "pat")
	}
	peer := startMCP(t, e.deps(), mcpArgs("pat")...)
	var withdrawn struct {
		Item struct {
			flow.CriteriaMetadata
			Criteria []string                        `json:"criteria"`
			Retired  map[string]flow.RetiredCriteria `json:"retired_criteria"`
		} `json:"item"`
	}
	peer.ok("get_item", map[string]any{"item_id": "I1"}, &withdrawn)
	if withdrawn.Item.CriteriaRevision != 2 || withdrawn.Item.CriteriaRevisedBy != "pat" || withdrawn.Item.CriteriaRevisedReason != "item current reason" || len(withdrawn.Item.CriteriaHistory) != 2 || len(withdrawn.Item.Criteria) != 1 || withdrawn.Item.Criteria[0] != "item current" || withdrawn.Item.Retired["I1.1"].CriteriaRevision != 1 {
		t.Fatal(withdrawn)
	}
	e.ok("agent", "plan", "propose", "I1", "--slices", e.file("replacement.json", []flow.SliceSpec{{Title: "Replacement", Repo: "acme/app", Criteria: []string{"replacement criteria"}}}))
	e.ok("pat", "plan", "approve", "I1")
	e.ok("agent", "next", "--runner", "example", "--slice", "I1.1")
	e.ok("agent", "submit", "R1", "--branch", "example")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "abc")
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "2", "--reason", "slice current reason", "--criterion", "slice current")
	for _, args := range [][]string{{"status", "I1"}, {"status", "I1", "--json"}, {"status", "I1.1"}, {"status", "I1.1", "--json"}, {"board", "--json"}, {"events"}} {
		text := e.ok("pat", args...)
		requireCriteriaText(t, text, "slice current", "slice current reason", "slice first", "pat")
		if args[0] != "events" {
			if args[0] == "status" && len(args) == 2 {
				requireCriteriaText(t, text, "pending PR sync:", "revision 3 on acme/app#7")
			} else {
				requireCriteriaText(t, text, `"pending_criteria_sync"`)
			}
		}
	}
	var detail struct {
		Item struct {
			flow.CriteriaMetadata
			Criteria []string `json:"criteria"`
		} `json:"item"`
		Slices []flow.Slice `json:"slices"`
	}
	peer.ok("get_item", map[string]any{"item_id": "I1"}, &detail)
	if detail.Item.CriteriaRevision != 2 || detail.Item.CriteriaRevisedReason != "item current reason" || len(detail.Slices) != 1 || detail.Slices[0].CriteriaRevision != 3 || len(detail.Slices[0].PendingCriteriaSync) != 1 || len(detail.Slices[0].CriteriaHistory) != 3 {
		t.Fatal(detail)
	}
	var brief api.Brief
	peer.ok("get_brief", map[string]any{"run_id": "R1"}, &brief)
	if brief.Slice.CriteriaRevision != 3 || brief.Slice.CriteriaRevisedBy != "pat" || brief.Slice.CriteriaRevisedReason != "slice current reason" || brief.Slice.Criteria[0] != "slice current" || len(brief.Slice.CriteriaHistory) != 3 || len(brief.Slice.PendingCriteriaSync) != 1 || brief.Item.CriteriaRevision != 2 {
		t.Fatal(brief)
	}
	if peer.close() != 0 {
		t.Fatal(peer.stderr.String())
	}
}

func TestCriteriaRevisedItemReleaseSignoff(t *testing.T) {
	e := newEnv(t)
	e.approvedItem(flow.BacklogItem{Ref: "EXAMPLE-1", Title: "Export", Owner: "pat", PredictedTier: intp(2), Criteria: []string{"source criterion"}}, []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}})
	e.ok("pat", "criteria", "revise", "I1", "--revision", "0", "--reason", "release correction", "--criterion", "revised release criterion")
	e.ok("builder", "next", "--runner", "builder")
	e.ok("builder", "submit", "R1", "--branch", "example")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "7", "--head", "abc")
	e.ok("github", "github", "merged", "--slice", "I1.1", "--by", "pat", "--merge-commit", releaseTestCommit, "--merged-at", releaseTestMergeTime)
	text := e.ok("releaser", "--request-id", "release-claim", "next", "--stage", "release", "--runner", "example", "--item", "I1")
	requireCriteriaText(t, text, "criteria revision: 1", "revised by pat: release correction", "revised release criterion")
	var brief api.Brief
	if err := json.Unmarshal([]byte(e.ok("releaser", "--request-id", "release-claim", "next", "--stage", "release", "--runner", "example", "--item", "I1", "--json")), &brief); err != nil {
		t.Fatal(err)
	}
	if brief.Item.CriteriaRevision != 1 || brief.Item.CriteriaRevisedBy != "pat" || brief.Item.CriteriaRevisedReason != "release correction" || len(brief.Item.CriteriaHistory) != 1 || brief.Item.Criteria[0] != "revised release criterion" {
		t.Fatal(brief)
	}
	e.ok("releaser", "release", "report", "--run", "R2", "--outcome", "released", "--summary", "Verified", "--evidence", "https://example.com/releases/42")
	board := e.board()
	item := board.Items[0]
	var flag flow.Flag
	for _, f := range board.Flags {
		if f.ID == item.ReleaseSignoff {
			flag = f
		}
	}
	if flag.Ask != flow.AskVerify || flag.CriteriaRevision != 1 || flag.CurrentCriteriaRevision != 1 || flag.CriteriaOutOfDate {
		t.Fatal(flag)
	}
	requireCriteriaText(t, flag.Question, "Criteria revision 1", "revised release criterion", "Revised by pat: release correction")
	var shown bool
	peer := startMCPWith(t, e.deps(), mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		shown = true
		requireCriteriaText(t, req.Params.Message, "Criteria revision 1", "revised release criterion", "Revised by pat: release correction")
		return acceptMCP(ctx, req)
	}}, mcpArgs("pat", "--write")...)
	peer.ok("sign_off_release", map[string]any{"ask_id": flag.ID}, nil)
	if !shown || e.board().Items[0].Status != flow.ItemDone {
		t.Fatal("release was not signed off")
	}
	if peer.close() != 0 {
		t.Fatal(peer.stderr.String())
	}
}

func TestMCPCriteriaRevisionConfirmationChanges(t *testing.T) {
	for _, change := range []string{"revision", "status", "hold"} {
		t.Run(change, func(t *testing.T) {
			e := newBriefEnv(t)
			deps := e.deps()
			var confirmed atomic.Bool
			var posts atomic.Int32
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/criteria/revise" && r.Method == http.MethodPost {
					posts.Add(1)
				}
				response, err := e.http.Transport.RoundTrip(r)
				if err == nil && r.URL.Path == "/v1/board" && confirmed.Load() && change == "hold" {
					var board api.Board
					if err := json.NewDecoder(response.Body).Decode(&board); err != nil {
						return nil, err
					}
					response.Body.Close()
					board.Slices[0].AmendHold = true
					data, err := json.Marshal(board)
					if err != nil {
						return nil, err
					}
					response.Body = io.NopCloser(bytes.NewReader(data))
				}
				return response, err
			})}
			peer := startMCPWith(t, deps, mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				if change == "revision" {
					e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "other edit", "--criterion", "other")
				}
				if change == "status" {
					e.ok("builder", "next", "--runner", "example", "--slice", "I1.1")
				}
				confirmed.Store(true)
				return acceptMCP(ctx, req)
			}}, mcpArgs("pat", "--write")...)
			result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "revise_criteria", Arguments: map[string]any{"target": "I1.1", "revision": 0, "criteria": []string{"proposed"}, "reason": "correction"}})
			assertToolError(t, result, err, "conflict", 409)
			if posts.Load() != 0 {
				t.Fatal("stale confirmation posted criteria")
			}
			if peer.close() != 0 {
				t.Fatal(peer.stderr.String())
			}
		})
	}
}

func TestCriteriaReworkBrief(t *testing.T) {
	e := reviewReworkEnv(t)
	e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "rework correction", "--criterion", "rework criterion")
	peer := startMCP(t, e.deps(), mcpArgs("builder", "--runner", "example")...)
	var claim struct {
		Brief api.Brief `json:"brief"`
	}
	var live api.Brief
	peer.ok("next_work", map[string]any{"slice": "I1.1"}, &claim)
	peer.ok("get_brief", map[string]any{"run_id": "R2"}, &live)
	for _, b := range []api.Brief{claim.Brief, live} {
		if b.Slice.CriteriaRevision != 1 || b.Slice.CriteriaRevisedBy != "pat" || b.Slice.CriteriaRevisedReason != "rework correction" || len(b.Slice.Criteria) != 1 || b.Slice.Criteria[0] != "rework criterion" {
			t.Fatal(b)
		}
	}
	if peer.close() != 0 {
		t.Fatal(peer.stderr.String())
	}
}

func TestCriteriaRunRenewalDeduplicatesWithoutRewritingBrief(t *testing.T) {
	e := newBriefEnv(t)
	snapshot := filepath.Join(e.dir, "runner-env.json")
	ready, release := filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "release")
	deps := e.deps()
	var heartbeats int
	var issued helperEnvironment
	checkIssued := func() error {
		data, err := os.ReadFile(issued.Vars["METRONOME_BRIEF"])
		if err != nil {
			return err
		}
		if string(data) != issued.Brief {
			return fmt.Errorf("issued brief changed")
		}
		return nil
	}
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/heartbeat") && fileExists(ready) {
			if heartbeats == 0 {
				data, err := os.ReadFile(snapshot)
				if err != nil {
					return nil, err
				}
				if err := json.Unmarshal(data, &issued); err != nil {
					return nil, err
				}
				e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "learned during renewal", "--criterion", "renewed criterion")
			}
			heartbeats++
			if err := checkIssued(); err != nil {
				return nil, err
			}
			if heartbeats == 3 {
				if err := os.WriteFile(release, nil, 0600); err != nil {
					return nil, err
				}
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/submit") {
			if err := checkIssued(); err != nil {
				return nil, err
			}
		}
		return e.http.Transport.RoundTrip(r)
	})}
	var output bytes.Buffer
	args := append([]string{"run", "--runner", "example", "--every", "10ms", "--"}, helper(t, "env", snapshot, "wait", ready, release, "branch", "example")...)
	code := cli.RunWithDeps(t.Context(), as("builder", args...), &output, &output, deps)
	// One renewal notice across repeated heartbeats, plus the direct submit result notice.
	notice := "criteria changed since claim (revision 0 -> 1)"
	if code != 0 || heartbeats < 3 || strings.Count(output.String(), notice) != 2 {
		t.Fatal(code, heartbeats, output.String())
	}
	if strings.Contains(issued.Brief, "renewed criterion") {
		t.Fatal("claim snapshot contained the later edit")
	}
}
