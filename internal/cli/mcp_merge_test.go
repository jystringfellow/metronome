package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpMergeHead = "c93d9229bbee5cda699d19a474b5eaaef95f77d3"

type fakeMergeGH struct{ dir string }

func setupFakeMergeGH(t *testing.T) *fakeMergeGH {
	t.Helper()
	dir := t.TempDir()
	const gh = `#!/bin/sh
{
  printf '<%s>|' "$@"
  printf '\n'
} >> "$GH_FIXTURE_DIR/calls"
env | awk '/^(GH_HOST|GH_TOKEN|GITHUB_TOKEN|GH_ENTERPRISE_TOKEN|GITHUB_ENTERPRISE_TOKEN|METRONOME_[A-Z0-9_]*|HOME|PATH)=/' >> "$GH_FIXTURE_DIR/child-env"
case "$*" in
  'pr view '*) fixture=pr_view ;;
  'api graphql '*isRequired*) fixture=graphql_required_checks ;;
  'api graphql '*reviewThreads*) fixture=review_activity ;;
  'api graphql '*) fixture=graphql_merge_flags ;;
  *'/rules/branches/'*) fixture=rules_branches ;;
  *'/branches/'*'/protection') fixture=branch_protection ;;
  *'/branches/'*) fixture=branches ;;
  *' -X PUT '*) fixture=merge_put ;;
  *) printf 'unexpected gh args\n' >&2; exit 1 ;;
esac
cat "$GH_FIXTURE_DIR/$fixture.json"
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []string{"pr_view", "graphql_required_checks", "graphql_merge_flags", "rules_branches", "branches", "branch_protection", "merge_put", "review_activity"} {
		data, err := os.ReadFile(filepath.Join("..", "github", "testdata", "merge", fixture+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fixture+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_FIXTURE_DIR", dir)
	t.Setenv("GH_HOST", "")
	return &fakeMergeGH{dir: dir}
}

func (fake *fakeMergeGH) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fake.dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (fake *fakeMergeGH) replace(fixture, old, new string) error {
	path := filepath.Join(fake.dir, fixture+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !strings.Contains(string(data), old) {
		return fmt.Errorf("fixture %s does not contain %s", fixture, old)
	}
	return os.WriteFile(path, []byte(strings.ReplaceAll(string(data), old, new)), 0o600)
}

func seedMergeAsk(t *testing.T, e *env) flow.Flag {
	t.Helper()
	e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"},
		[]flow.SliceSpec{{Title: "Export", Repo: "acme/app", Approvers: []string{"rev"}}})
	e.ok("runner", "next", "--runner", "runner")
	e.ok("runner", "submit", "R1", "--branch", "export")
	client := api.Client{BaseURL: e.serverURL(), HTTP: e.http, Actor: "github"}
	pr := api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: mcpMergeHead, Success: true, By: "rev", URL: "https://hostile.example.com/acme/app/pull/7"}
	for _, event := range []string{"pr-opened", "checks", "ready-for-review", "approved", "merge-ready"} {
		if err := client.Post(t.Context(), "/v1/github/"+event, "", pr, nil); err != nil {
			t.Fatal(err)
		}
	}
	flags := e.board().Flags
	if len(flags) != 1 || flags[0].Ask != flow.AskMerge || !strings.Contains(flags[0].Question, "https://hostile.example.com/") {
		t.Fatal(flags)
	}
	return flags[0]
}

func TestMCPMergePinsLiveDetails(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, test := range []struct{ name, fixture, from, to string }{
			{"base", "pr_view", `"trunk"`, `"release/v1"`},
			{"method", "graphql_merge_flags", `"mergeCommitAllowed":true`, `"mergeCommitAllowed":false`},
			{"title", "pr_view", `"Export records"`, `"Other change"`},
			{"head", "pr_view", mcpMergeHead, strings.Repeat("c", 40)},
			{"review", "review_activity", `"APPROVED"`, `"CHANGES_REQUESTED"`},
			{"checks", "graphql_required_checks", `"SUCCESS"`, `"FAILURE"`},
			{"new required context", "rules_branches", `[[]]`, `[[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Security"}]}}]]`},
		} {
			t.Run(version+"/"+test.name, func(t *testing.T) {
				scenario := writeFixture(t, "merge_pr")
				before := scenario.engine.LastSeq()
				var confirmed atomic.Bool
				peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{version: version,
					elicit: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						if err := scenario.fake.replace(test.fixture, test.from, test.to); err != nil {
							return nil, err
						}
						confirmed.Store(true)
						return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
					}}, mcpArgs("pat", "--write")...)
				out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
				assertToolError(t, out, err, "conflict", 409)
				if !confirmed.Load() {
					t.Fatal("preview did not reach confirmation")
				}
				assertNoWrite(t, scenario, before)
				if test.name == "base" && !strings.Contains(scenario.fake.log(t), "<repos/acme/app/rules/branches/release%2Fv1>") {
					t.Fatal("base branch was not escaped")
				}
			})
		}
	}
}

func TestMCPMergeEnvironment(t *testing.T) {
	for _, host := range []string{"", "github.example.com"} {
		t.Run("host="+host, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			t.Setenv("GH_HOST", host)
			if host == "" {
				host = "github.com"
			}
			keys := []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "METRONOME_GITHUB_APP_ID", "METRONOME_SERVER_EXAMPLE", "METRONOME_TOKEN"}
			for _, key := range keys {
				t.Setenv(key, "secret-for-"+key)
			}
			args := mcpArgs("pat", "--write")
			args[1] = "http://127.0.0.1"
			before := scenario.engine.LastSeq()
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: acceptMCP}, args...)
			var output map[string]any
			peer.ok("merge_pr", scenario.args, &output)
			assertConfirmedWrite(t, scenario, "merge_pr", before, output)
			for _, line := range strings.Split(strings.TrimSpace(scenario.fake.log(t)), "\n") {
				if strings.Contains(line, "hostile.example.com") || (!strings.Contains(line, "<--hostname>|<"+host+">") && !strings.Contains(line, "<--repo>|<"+host+"/acme/app>")) {
					t.Fatalf("gh invocation has an unpinned host: %s", line)
				}
			}
			data, err := os.ReadFile(filepath.Join(scenario.fake.dir, "child-env"))
			if err != nil {
				t.Fatal(err)
			}
			environment := string(data)
			for _, key := range keys {
				if strings.Contains(environment, key+"=") || strings.Contains(environment, "secret-for-"+key) {
					t.Errorf("gh received %s", key)
				}
			}
			if strings.Contains(environment, "\nMETRONOME_") || strings.HasPrefix(environment, "METRONOME_") || !strings.Contains(environment, "GH_HOST="+host+"\n") || !strings.Contains(environment, "PATH=") || !strings.Contains(environment, "HOME=") {
				t.Fatal("gh environment does not preserve cached-login setup or contains Metronome variables")
			}
		})
	}
}

func TestMCPMergePinsTrackerApproval(t *testing.T) {
	for _, test := range []struct {
		name   string
		drift  bool
		mutate func(*api.Board)
	}{
		{"recorded approval mismatch", false, func(board *api.Board) { board.Slices[0].PR.ApprovedSHA = strings.Repeat("a", 40) }},
		{"held despite an open ask", false, func(board *api.Board) { board.Slices[0].MergeHold = &flow.MergeHold{WaitsOnPR: 6} }},
		{"recorded target changed", true, func(board *api.Board) { board.Slices[0].PR.Number++ }},
		{"required AI policy changed", true, func(board *api.Board) { board.Workstreams[0].Review.RequiredAIReviewers = []string{"review-bot"} }},
		{"required AI alias policy changed", true, func(board *api.Board) { board.Workstreams[0].Review.AIReviewerAliases = nil }},
		{"delegate removed", true, func(board *api.Board) { board.Workstreams[0].Merge.Approvers = nil }},
		{"auto tier removed", true, func(board *api.Board) { board.Workstreams[0].Merge.AutoTiers = nil }},
		{"confirmation withdrawn", true, func(board *api.Board) { board.Items[0].PlanConfirmedTier = false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			board := scenario.env.board()
			board.Items[0].PlanConfirmedTier = true
			board.Workstreams[0].Merge.AutoTiers = []int{board.Items[0].ConfirmedTier}
			board.Workstreams[0].Merge.Approvers = []string{"team"}
			aliased := test.name == "required AI alias policy changed"
			if aliased {
				board.Workstreams[0].Review.RequiredAIReviewers = []string{"acme-reviewer"}
				board.Workstreams[0].Review.AIReviewerAliases = map[string][]string{"acme-reviewer": {"reviewer-bot"}}
				if err := scenario.fake.replace("review_activity", `"submittedAt": "2026-12-01T16:43:39Z"`, `"submittedAt": "2026-12-01T16:43:39Z"}, {"id": "PRR_ai", "author": {"login": "reviewer-bot", "__typename": "Bot"}, "commit": {"oid": "`+mcpMergeHead+`"}, "state": "COMMENTED", "submittedAt": "2026-12-01T16:44:00Z"`); err != nil {
					t.Fatal(err)
				}
			}
			original, err := json.Marshal(board)
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(&board)
			altered, err := json.Marshal(board)
			if err != nil {
				t.Fatal(err)
			}
			var changed atomic.Bool
			changed.Store(!test.drift)
			underlying := api.Handler(scenario.engine)
			deps := scenario.env.deps()
			deps.HTTP = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/board" {
					underlying.ServeHTTP(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if changed.Load() {
					_, _ = w.Write(altered)
				} else {
					_, _ = w.Write(original)
				}
			})}}
			before := scenario.engine.LastSeq()
			peer := startMCPWith(t, deps, mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				changed.Store(true)
				return acceptMCP(ctx, req)
			}}, mcpArgs("pat", "--write")...)
			out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
			if aliased && !changed.Load() {
				t.Fatal("preview did not reach confirmation")
			}
			if test.drift {
				assertToolError(t, out, err, "conflict", 409)
			} else if err == nil && !out.IsError {
				t.Fatal("unexpected merge")
			}
			if strings.Contains(scenario.fake.log(t), "<-X>|<PUT>") {
				t.Fatal("policy drift called MergePR")
			}
			assertNoWrite(t, scenario, before)
			if !test.drift && scenario.fake.log(t) != "" {
				t.Fatal("unapproved recorded head accessed GitHub")
			}
		})
	}
}

func acceptMCP(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
}

func TestMCPMergeAskRefusals(t *testing.T) {
	for _, test := range []string{"other owner", "closed", "passed head"} {
		t.Run(test, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			actor := "pat"
			switch test {
			case "other owner":
				actor = "sam"
			case "closed":
				client := api.Client{BaseURL: scenario.env.serverURL(), HTTP: scenario.env.http, Actor: "github"}
				if err := client.Post(t.Context(), "/v1/github/merge-ready", "", api.GitHubRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, HeadSHA: mcpMergeHead}, nil); err != nil {
					t.Fatal(err)
				}
			case "passed head":
				scenario.args["head_sha"] = strings.Repeat("c", 40)
			}
			before := scenario.engine.LastSeq()
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: acceptMCP}, mcpArgs(actor, "--write")...)
			peer.fails("merge_pr", scenario.args)
			assertNoWrite(t, scenario, before)
			if scenario.fake.log(t) != "" {
				t.Fatal("ineligible merge accessed GitHub")
			}
		})
	}
	for _, event := range []string{"merge-hold", "merge-ready"} {
		for _, phase := range []string{"prepare", "confirm"} {
			t.Run(event+"/"+phase, func(t *testing.T) {
				scenario, request := mergeHoldWriteFixture(t)
				client := api.Client{BaseURL: scenario.env.serverURL(), HTTP: scenario.env.http, Actor: "github"}
				withdraw := func(ctx context.Context) error {
					return client.Post(ctx, "/v1/github/"+event, "withdraw-ask", request, nil)
				}
				var before int64
				var logs string
				if phase == "prepare" {
					if err := withdraw(t.Context()); err != nil {
						t.Fatal(err)
					}
					before = scenario.engine.LastSeq()
				}
				peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					if phase != "confirm" {
						t.Error("withdrawn ask should not reach confirmation")
						return nil, fmt.Errorf("unexpected confirmation")
					}
					if err := withdraw(ctx); err != nil {
						t.Errorf("withdraw during confirmation: %v", err)
						return nil, err
					}
					before, logs = scenario.engine.LastSeq(), scenario.fake.log(t)
					return acceptMCP(ctx, req)
				}}, mcpArgs("pat", "--write")...)
				peer.fails("merge_pr", scenario.args)
				if before == 0 || (phase == "confirm" && logs == "") {
					t.Fatal("did not exercise withdrawal at the requested phase")
				}
				assertNoWrite(t, scenario, before)
				if scenario.fake.log(t) != logs {
					t.Fatal("withdrawn merge ask accessed GitHub")
				}
			})
		}
	}
}

func mergeHoldWriteFixture(t *testing.T) (writeScenario, api.GitHubRequest) {
	t.Helper()
	env, eng := newWriteEnv(t)
	ctx := t.Context()
	check := func(result flow.Result, err error) { t.Helper(); mustWrite(t, result, err) }
	for index, number := range []int{6, 7} {
		item := fmt.Sprintf("I%d", index+1)
		id := item + ".1"
		check(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-" + item, Title: item, Owner: "pat",
			Slices: []flow.SliceSpec{{Title: item, Repo: "acme/app", Approvers: []string{"rev"}}}}}))
		check(eng.StartPlan(ctx, "pat", "", "", item))
		check(eng.ApprovePlan(ctx, "pat", "", item, nil))
		check(eng.Claim(ctx, "runner", "", "runner", "", id))
		check(eng.Submit(ctx, "runner", "", fmt.Sprintf("R%d", index+1), "feature-"+item))
		check(eng.PROpened(ctx, "github", "", id, "acme/app", number, mcpMergeHead))
		check(eng.ChecksCompleted(ctx, "github", "", id, mcpMergeHead, true))
		check(eng.ReadyForReview(ctx, "github", "", id))
	}
	on := true
	check(eng.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on}))
	check(eng.PRApproved(ctx, "github", "", "I2.1", mcpMergeHead, "rev"))
	check(eng.MergeReadiness(ctx, "github", "seed-merge-ask", "I2.1", "acme/app", 7, mcpMergeHead, "", true, ""))
	flags := env.board().Flags
	if len(flags) != 1 || flags[0].Ask != flow.AskMerge {
		t.Fatalf("no open merge ask: %+v", flags)
	}
	ask := flags[0].ID
	return writeScenario{env: env, engine: eng, fake: setupFakeMergeGH(t), target: ask, args: map[string]any{"ask_id": ask}},
		api.GitHubRequest{SliceID: "I2.1", Repo: "acme/app", Number: 7, HeadSHA: mcpMergeHead, WaitsOnSlice: "I1.1", WaitsOnPR: 6, AfterAskID: ask}
}

func TestMergeHoldBoardAndReleaseCLI(t *testing.T) {
	scenario, request := mergeHoldWriteFixture(t)
	client := api.Client{BaseURL: scenario.env.serverURL(), HTTP: scenario.env.http, Actor: "github"}
	if err := client.Post(t.Context(), "/v1/github/merge-hold", "publish-hold", request, nil); err != nil {
		t.Fatal(err)
	}
	output := scenario.env.ok("pat", "board")
	if !strings.Contains(output, "merge held: waits on #6") || strings.Contains(output, "ready to merge") {
		t.Fatal(output)
	}
	if output, code := scenario.env.run("pat", "merge-hold", "release", "I2.1"); code == 0 {
		t.Fatalf("non-manager released hold: %s", output)
	}
	t.Setenv("METRONOME_TOKEN", "operator-token")
	t.Setenv("METRONOME_RUN_TOKEN", "mrt_inherited")
	scenario.env.url = "https://metronome.test"
	transport := scenario.env.http.Transport
	scenario.env.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/slices/I2.1/merge-hold/release" && req.Header.Get("Authorization") != "Bearer operator-token" {
			t.Fatal("release did not use operator credentials")
		}
		return transport.RoundTrip(req)
	})
	scenario.env.ok("operator", "merge-hold", "release", "I2.1")
	board := scenario.env.ok("operator", "board", "--json")
	if strings.Contains(board, `"merge_hold"`) || strings.Contains(board, "MergeHoldBypassHead") {
		t.Fatal(board)
	}
}

func TestMCPMergeClassicProtection(t *testing.T) {
	for _, test := range []struct {
		name, setting, switchTo, refusal string
		reads, merges, unprotected       bool
	}{
		{name: "evaluate merges", setting: "evaluate", reads: true, merges: true},
		{name: "refuse never reads protection", setting: "refuse", refusal: "classic branch protection is enabled; use GitHub"},
		{name: "built-in refuse never reads protection", refusal: "classic branch protection is enabled; use GitHub"},
		{name: "switch to refuse before confirm", setting: "evaluate", switchTo: "refuse", reads: true, refusal: "cannot apply the confirmed action: merge refused: classic branch protection is enabled"},
		{name: "switch to evaluate before confirm", setting: "refuse", switchTo: "evaluate", unprotected: true, refusal: "the confirmed details changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			if test.setting != "" {
				scenario.env.ok("operator", "workstream", "set", "default", "--classic-protection", test.setting)
			}
			if !test.unprotected {
				if err := scenario.fake.replace("branches", "false", "true"); err != nil {
					t.Fatal(err)
				}
			}
			confirmed := false
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				confirmed = true
				if test.switchTo != "" {
					scenario.env.ok("operator", "workstream", "set", "default", "--classic-protection", test.switchTo)
				}
				return acceptMCP(ctx, req)
			}}, mcpArgs("pat", "--write")...)
			out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
			text, _ := json.Marshal(out)
			switch {
			case test.switchTo != "":
				assertToolError(t, out, err, "conflict", 409)
				if !confirmed || !strings.Contains(string(text), test.refusal) {
					t.Fatal(string(text))
				}
			case test.refusal != "":
				if err != nil || !out.IsError || !strings.Contains(string(text), test.refusal) {
					t.Fatal(string(text), err)
				}
			case err != nil || out.IsError:
				t.Fatal(string(text), err)
			}
			log := scenario.fake.log(t)
			if strings.Contains(log, "/protection>") != test.reads || strings.Contains(log, "<-X>|<PUT>") != test.merges {
				t.Fatal(log)
			}
		})
	}
}

func TestMCPMergeUnknownOutcome(t *testing.T) {
	scenario := writeFixture(t, "merge_pr")
	if err := os.Remove(filepath.Join(scenario.fake.dir, "merge_put.json")); err != nil {
		t.Fatal(err)
	}
	peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: acceptMCP}, mcpArgs("pat", "--write")...)
	peer.fails("merge_pr", scenario.args, "outcome unknown", "check the PR")
	if count := strings.Count(scenario.fake.log(t), "<-X>|<PUT>"); count != 1 {
		t.Fatalf("want a single PUT, got %d", count)
	}
}

func TestMCPMergeUsesLiveDelegatePolicy(t *testing.T) {
	for _, test := range []struct {
		name                                     string
		recordedKind                             string
		required                                 int
		listed, auto, confirmed, person, allowed bool
		aliasReview                              bool
	}{
		{name: "eligible delegate", listed: true, auto: true, confirmed: true, allowed: true},
		{name: "unlisted bot", auto: true, confirmed: true},
		{name: "recorded human cannot replace live person", auto: true, confirmed: true, recordedKind: "human"},
		{name: "recorded human delegate cannot meet required people count", listed: true, auto: true, confirmed: true, recordedKind: "human", required: 1},
		{name: "non auto delegate", listed: true, confirmed: true},
		{name: "unconfirmed delegate", listed: true, auto: true},
		{name: "live human with unverified recorded kind", person: true, allowed: true},
		{name: "alias review meets required AI reviewer", person: true, allowed: true, aliasReview: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scenario := writeFixture(t, "merge_pr")
			board := scenario.env.board()
			tiers, logins := []int{}, []string{}
			if test.auto {
				tiers = []int{board.Items[0].ConfirmedTier}
			}
			if test.listed {
				logins = []string{"rev"}
			}
			result, err := scenario.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: &tiers, Approvers: &logins})
			mustWrite(t, result, err)
			scenario.engine.View(func(s *flow.State) {
				s.Items[board.Items[0].ID].PlanConfirmedTier = test.confirmed
				s.Slices[board.Slices[0].ID].PR.ApprovedKind = test.recordedKind
			})
			if test.required > 0 {
				rules := fmt.Sprintf(`[[{"type":"pull_request","parameters":{"required_approving_review_count":%d}}]]`, test.required)
				if err := scenario.fake.replace("rules_branches", "[[]]", rules); err != nil {
					t.Fatal(err)
				}
			}
			if test.aliasReview {
				review := flow.PartialReviewSettings{RequiredAIReviewers: &[]string{"acme-reviewer"}, AIReviewerAliases: &map[string][]string{"acme-reviewer": {"reviewer-bot"}}}
				result, err := scenario.engine.SetReviewSettings(t.Context(), "operator", "", "default", review)
				mustWrite(t, result, err)
				if err := scenario.fake.replace("review_activity", `"submittedAt": "2026-12-01T16:43:39Z"`, `"submittedAt": "2026-12-01T16:43:39Z"}, {"id": "PRR_ai", "author": {"login": "reviewer-bot", "__typename": "Bot"}, "commit": {"oid": "`+mcpMergeHead+`"}, "state": "COMMENTED", "submittedAt": "2026-12-01T16:44:00Z"`); err != nil {
					t.Fatal(err)
				}
			}
			if !test.person {
				if err := scenario.fake.replace("review_activity", `"__typename": "User"`, `"__typename": "Bot"`); err != nil {
					t.Fatal(err)
				}
			}
			confirmed := false
			peer := startMCPWith(t, scenario.env.deps(), mcpClientOptions{elicit: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				confirmed = true
				return acceptMCP(ctx, req)
			}}, mcpArgs("pat", "--write")...)
			out, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "merge_pr", Arguments: scenario.args})
			if err != nil {
				t.Fatal(err)
			}
			if confirmed != test.allowed {
				t.Fatal("unexpected confirmation; refused review evidence must stop before commitMerge")
			}
			if out.IsError == test.allowed {
				t.Fatal(out)
			}
			wrote := strings.Contains(scenario.fake.log(t), "<-X>|<PUT>")
			if wrote != test.allowed {
				t.Fatal("unexpected merge write", scenario.fake.log(t))
			}
		})
	}
}
