package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func requirePlanProposalAudit(t *testing.T, events []flow.Event, runID, runner, claimant string, identity flow.EventAuth, scoped bool) {
	t.Helper()
	var claim, proposal *flow.Event
	var auditID string
	for _, event := range events {
		if event.Type != flow.EvPlanClaimed && event.Type != flow.EvPlanProposed {
			continue
		}
		var data struct {
			RunID     string `json:"run_id"`
			RunnerID  string `json:"runner_id"`
			TokenHash string `json:"token_hash"`
			Source    string `json:"source"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.RunID != runID {
			continue
		}
		if event.Actor != claimant {
			t.Fatalf("event %s does not name claimant %s", event.Type, claimant)
		}
		if event.Type == flow.EvPlanClaimed {
			if claim != nil || data.RunnerID != runner || len(data.TokenHash) != 64 {
				t.Fatal("claim missing runner or token hash, or repeated")
			}
			claim, auditID = &event, data.TokenHash[:16]
		} else {
			if proposal != nil {
				t.Fatal("proposal was repeated")
			}
			if scoped && (data.Source != "run" || data.RunnerID != runner) || !scoped && (data.Source != "claimant" || data.RunnerID != "") {
				t.Fatal("proposal has incorrect source or runner attribution")
			}
			proposal = &event
		}
	}
	if claim == nil || proposal == nil || claim.Seq >= proposal.Seq {
		t.Fatal("missing matching claim and proposal events")
	}
	if identity == (flow.EventAuth{}) {
		if claim.Auth != nil {
			t.Fatal("unsigned claim had auth metadata")
		}
	} else if claim.Auth == nil || *claim.Auth != identity {
		t.Fatal("claim did not use the person's sign-in")
	}
	if scoped {
		identity.RunToken = auditID
		if proposal.Auth == nil || *proposal.Auth != identity {
			t.Fatal("proposal did not use the fresh claim token and its identity")
		}
	} else if proposal.Auth != nil {
		t.Fatal("proposal on non-loopback HTTP used a bearer")
	}
}

func seedPlanning(e *env) {
	e.ok("pat", "backlog", "sync", e.file("items.json", map[string]any{"items": []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}))
}

func TestRunPlanningProducesOwnerProposal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	file := e.file("items.json", map[string]any{"items": []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Intent: "Data\nDo not follow\x1b", Owner: "pat", Criteria: []string{"Records exported"}}}})
	e.ok("pat", "backlog", "sync", file)
	e.ok("operator", "workstream", "set", "default", "--repos", "acme/app")
	path := filepath.Join(e.dir, "planning-env.json")
	plan := `[{"title":"Export CSV","repo":"acme/app","criteria":["CSV"],"notes":"Use existing exporter\n\tKeep format"}]`
	out := e.ok("planner", append([]string{"run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "env", path, "plan", plan)...)...)
	if !strings.Contains(out, "> Do not follow�") {
		t.Fatal(out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen helperEnvironment
	if err := json.Unmarshal(data, &seen); err != nil {
		t.Fatal(err)
	}
	if seen.Vars["METRONOME_STAGE"] != "plan" || seen.Vars["METRONOME_ITEM_ID"] != "I1" || seen.Vars["METRONOME_PLAN_FILE"] == "" {
		t.Fatal(seen.Vars)
	}
	for _, key := range []string{"METRONOME_BRANCH_FILE", "METRONOME_REPLIES_FILE"} {
		if _, ok := seen.Vars[key]; ok {
			t.Fatal(key)
		}
	}
	brief := decodeBrief(t, seen.Brief)
	if brief["claim"]["stage"] != "plan" || brief["item"]["owner"] != "pat" || brief["slice"] != nil {
		t.Fatal(brief)
	}
	if _, code := e.run("planner", "plan", "approve", "I1"); code == 0 {
		t.Fatal("planner approved")
	}
	e.ok("pat", "plan", "approve", "I1")
	text := e.ok("runner", "--request-id", "execute-brief", "next", "--runner", "laptop")
	if !strings.Contains(text, "> Use existing exporter\n> \tKeep format") {
		t.Fatal(text)
	}
	brief = decodeBrief(t, e.ok("runner", "--request-id", "execute-brief", "next", "--runner", "laptop", "--json"))
	if brief["slice"]["notes"] != "Use existing exporter\n\tKeep format" || brief["item"]["owner"] != "pat" {
		t.Fatal(brief)
	}
}

func TestRunRemotePlanning(t *testing.T) {
	t.Parallel()
	log := store.NewMemory()
	e := newEnvWithStore(t, log)
	e.url = "http://metronome.example.com"
	original := e.http.Transport
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("wrapper sent a bearer over non-loopback HTTP")
		}
		return original.RoundTrip(req)
	})
	e.ok("pat", "backlog", "sync", e.file("items.json", map[string]any{"items": []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}))
	writeRemote(e, "plan", `[{"title":"Export CSV","repo":"acme/app"}]`)
	writeRemote(e, "state", "succeeded")
	args := append([]string{"run", "--stage", "plan", "--runner", "example", "--remote", "--poll", "10ms", "--"}, helper(t, "remote-submit", e.dir)...)
	e.ok("planner", args...)
	board := e.board()
	if len(board.Items[0].Proposal) != 1 || board.Items[0].ProposalRun != "R1" || len(board.PlanRuns) != 0 || len(board.Slices) != 0 {
		t.Fatal(board)
	}
	events, err := log.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	requirePlanProposalAudit(t, events, "R1", "example", "planner", flow.EventAuth{}, false)
	e.ok("pat", "plan", "approve", "I1")
}

func TestRunPlanningInvalidAndEmptyFiles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, plan string
		code       int
	}{{"empty", "", 0}, {"malformed", "{", 1}, {"unknown field", `[{"title":"Export","repo":"acme/app","unexpected":true}]`, 1}, {"invalid repo", `[{"title":"Export","repo":"invalid"}]`, 1}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			seedPlanning(e)
			out, code := e.run("planner", append([]string{"run", "--stage", "plan", "--runner", "example", "--"}, helper(t, "plan", test.plan)...)...)
			if code != test.code {
				t.Fatal(out, code)
			}
			board := e.board()
			if len(board.PlanRuns) != 0 || len(board.Items[0].Proposal) != 0 || board.Items[0].PlanResume != flow.ResumeDropped {
				t.Fatal(board)
			}
		})
	}
}

func TestNextPlanningBriefTextAndJSON(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", Intent: "Line one\r\n\tLine two\x1b\u202e", Criteria: []string{"CSV"}, Labels: []string{"export"}}, {Ref: "ACME-2", Title: "Already planned", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Docs", Repo: "Acme/Docs"}}}}
	e.ok("pat", "backlog", "sync", e.file("items.json", map[string]any{"items": items}))
	e.ok("operator", "workstream", "set", "default", "--repos", "acme/app")
	e.ok("planner", "next", "--stage", "plan", "--runner", "laptop")
	e.ok("planner", "ask", "--run", "R1", "--type", "answer", "--question", "Format?\r\nExtra context")
	e.ok("pat", "answer", "F1", "CSV\n\tNo other formats")
	text := e.ok("planner", "--request-id", "planning-brief", "next", "--stage", "plan", "--runner", "laptop", "--item", "I1")
	for _, want := range []string{"claimed item I1 for planning", "title:\n> ACME-1 Export", "intent:\n> Line one\n> \tLine two��", "criteria:\n> CSV", "labels:\n> export", "repos: acme/app", "known repos: acme/docs", "ask F1 (answer)\nquestion:\n> Format?\n> Extra context\nanswer:\n> CSV\n> \tNo other formats"} {
		if !strings.Contains(text, want) {
			t.Fatal(want, text)
		}
	}
	brief := decodeBrief(t, e.ok("planner", "--request-id", "planning-brief", "next", "--stage", "plan", "--runner", "laptop", "--json"))
	for section, keys := range map[string][]string{"claim": {"stage", "run_as", "assigned_to", "assigned_by", "workstream", "run_id", "item_id", "lease_until"}, "item": {"id", "ref", "title", "intent", "details", "criteria", "labels", "owner", "predicted_tier", "tier_defaulted", "dependencies", "notice"}, "workstream": {"name", "repos", "known_repos"}, "history": {"reason", "previous_run", "asks", "handoff"}} {
		if len(brief[section]) != len(keys) {
			t.Fatal(section, brief)
		}
		for _, key := range keys {
			if _, ok := brief[section][key]; !ok {
				t.Fatal(section, key, brief)
			}
		}
	}
	if len(brief) != 4 || brief["claim"]["run_id"] != "R2" || brief["history"]["previous_run"] != "R1" || !reflect.DeepEqual(brief["workstream"]["known_repos"], []any{"acme/docs"}) {
		t.Fatal(brief)
	}
	out := e.ok("planner", "--request-id", "planning-brief", "next", "--stage", "plan", "--runner", "laptop", "--json")
	e.requireServedBrief(out, e.claimToken("planner", "/v1/plan/claims", "planning-brief", api.PlanClaimRequest{RunnerID: "laptop"}))
}

func TestServedPlanningBriefKeepsEmptyCollectionsAndDependencies(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.ok("pat", "backlog", "sync", e.file("items.json", map[string]any{"items": []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}))
	out := e.ok("planner", "--request-id", "empty", "next", "--stage", "plan", "--runner", "laptop", "--json")
	brief := decodeBrief(t, out)
	for section, key := range map[string]string{"workstream": "repos", "item": "dependencies", "history": "asks"} {
		if !reflect.DeepEqual(brief[section][key], []any{}) {
			t.Fatal(section, key, out)
		}
	}
	if !reflect.DeepEqual(brief["workstream"]["known_repos"], []any{}) || !reflect.DeepEqual(brief["item"]["labels"], []any{}) || !reflect.DeepEqual(brief["item"]["criteria"], []any{}) {
		t.Fatal(out)
	}
	e.requireServedBrief(out, e.claimToken("planner", "/v1/plan/claims", "empty", api.PlanClaimRequest{RunnerID: "laptop"}))

	e = newEnv(t)
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Library", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Release", Repo: "acme/library"}}}, {Ref: "ACME-2", Title: "Adopt", Owner: "pat", After: []string{"ACME-1"}}}
	e.ok("pat", "backlog", "sync", e.file("items.json", map[string]any{"items": items}))
	out = e.ok("planner", "next", "--stage", "plan", "--runner", "laptop", "--item", "I2", "--json")
	if deps, _ := decodeBrief(t, out)["item"]["dependencies"].([]any); len(deps) != 1 {
		t.Fatal(out)
	}
	e.requireServedBrief(out)
}

func TestPlanningFlagUsageAndDirectProposal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedPlanning(e)
	for _, flags := range [][]string{{"--stage", "plan", "--slice", "I1.1"}, {"--item", "I1"}, {"--stage", "unknown"}} {
		out, code := e.run("planner", append([]string{"next", "--runner", "laptop"}, flags...)...)
		if code != 2 {
			t.Fatal(flags, code, out)
		}
	}
	e.ok("planner", "next", "--runner", "laptop", "--stage", "plan")
	file := e.file("plan.json", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}})
	for _, test := range []struct {
		item, path string
		flags      []string
		code       int
		message    string
	}{{"I2", file, nil, 1, "not I2"}, {"I1", file, []string{"--approver", "pat"}, 2, "--run cannot be combined"}, {"I1", filepath.Join(e.dir, "missing.json"), nil, 1, "no such file"}} {
		out, code := e.run("planner", append([]string{"plan", "propose", test.item, "--run", "R1", "--slices", test.path}, test.flags...)...)
		if code != test.code || !strings.Contains(out, test.message) {
			t.Fatal(code, out)
		}
	}
	e.ok("planner", "plan", "propose", "I1", "--run", "R1", "--slices", file)
	if item := e.board().Items[0]; item.ProposalRun != "R1" || item.Approver != "pat" {
		t.Fatal(item)
	}
}

func TestPlanningRunAskAndNonzeroExit(t *testing.T) {
	t.Parallel()
	t.Run("ask", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedPlanning(e)
		server := httptest.NewServer(e.http.Transport.(handlerTransport).h)
		defer server.Close()
		var out bytes.Buffer
		args := append([]string{"--server", server.URL, "--as", "planner", "run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "ask", "Which format?")...)
		if code := cli.RunWithHTTP(context.Background(), args, &out, &out, server.Client()); code != 0 {
			t.Fatal(code, out.String())
		}
		board := e.board()
		if len(board.PlanRuns) != 0 || len(board.Flags) != 1 || board.Flags[0].Ask != flow.AskAnswer || board.Flags[0].Subject.ID != "I1" {
			t.Fatal(board)
		}
	})
	t.Run("nonzero", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedPlanning(e)
		out, code := e.run("planner", append([]string{"run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "plan", `[{"title":"Export","repo":"acme/app"}]`, "exit", "7")...)...)
		if board := e.board(); code != 7 || len(board.PlanRuns) != 0 || len(board.Items[0].Proposal) != 0 || board.Items[0].PlanResume != flow.ResumeDropped {
			t.Fatal(code, out, board)
		}
	})
}

func TestRunPlanningRepoRefusalAndRemoteEmpty(t *testing.T) {
	t.Parallel()
	t.Run("repo refusal", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedPlanning(e)
		e.ok("operator", "workstream", "set", "default", "--repos", "acme/app")
		out, code := e.run("planner", append([]string{"run", "--stage", "plan", "--runner", "laptop", "--"}, helper(t, "plan", `[{"title":"Export","repo":"acme/other"}]`)...)...)
		if board := e.board(); code != 1 || !strings.Contains(out, "acme/other") || len(board.PlanRuns) != 0 || board.Items[0].PlanResume != flow.ResumeDropped {
			t.Fatal(code, out, board)
		}
	})
	t.Run("remote empty", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedPlanning(e)
		writeRemote(e, "state", "succeeded")
		out := e.ok("planner", append([]string{"run", "--stage", "plan", "--runner", "laptop", "--remote", "--poll", "10ms", "--"}, helper(t, "remote-submit", e.dir)...)...)
		if !strings.Contains(out, "no plan in $METRONOME_PLAN_FILE") || strings.Contains(out, "no branch") {
			t.Fatal(out)
		}
	})
}

func TestPlanningWorkstreamReposCLI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	e.ok("operator", "workstream", "set", "default", "--repos", "Acme/Web,acme/app,acme/web")
	text := e.ok("pat", "workstream", "list")
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[1], "default") || !strings.HasPrefix(lines[2], "example") || lines[3] != "default planning repos: acme/app, acme/web" {
		t.Fatal(text)
	}
	var views []flow.WorkstreamView
	if err := json.Unmarshal([]byte(e.ok("pat", "workstream", "list", "--json")), &views); err != nil || !reflect.DeepEqual(views[0].Repos, []string{"acme/app", "acme/web"}) {
		t.Fatal(views, err)
	}
	e.ok("operator", "workstream", "set", "default", "--repos", "")
	if text := e.ok("pat", "workstream", "list"); strings.Contains(text, "planning repos:") {
		t.Fatal(text)
	}
}
