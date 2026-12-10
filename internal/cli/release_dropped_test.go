package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestNextReleaseBriefSkipsDroppedSlices(t *testing.T) {
	e := newEnv(t)
	item := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat", Intent: "Save records", PredictedTier: intp(2),
		Slices: []flow.SliceSpec{{Title: "Export records", Repo: "acme/app"}, {Title: "Export docs", Repo: "acme/docs"}}}
	e.ok("pat", "backlog", "sync", e.file("release-items.json", api.BacklogRequest{Items: []flow.BacklogItem{item}}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("builder", "next", "--runner", "builder", "--slice", "I1.1")
	e.ok("builder", "submit", "R1", "--branch", "feature")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "42", "--head", "abc")
	e.ok("pat", "slice", "drop", "I1.2", "--reason", "Refiled as its own issue")
	e.ok("github", "github", "merged", "--slice", "I1.1", "--by", "pat", "--merge-commit", releaseTestCommit, "--merged-at", releaseTestMergeTime)
	if board := e.board(); board.Items[0].Status != flow.ItemReleasing {
		t.Fatal(board.Items[0].Status)
	}
	text := e.ok("releaser", "--request-id", "release-brief", "next", "--stage", "release", "--runner", "laptop", "--item", "I1")
	if !strings.Contains(text, "I1.1 https://github.com/acme/app/pull/42") || strings.Contains(text, "I1.2") {
		t.Fatal(text)
	}
	out := e.ok("releaser", "--request-id", "release-brief", "next", "--stage", "release", "--runner", "laptop", "--item", "I1", "--json")
	var b api.ReleaseBrief
	if err := json.Unmarshal([]byte(out), &b); err != nil || len(b.PRs) != 1 || b.PRs[0].SliceID != "I1.1" || b.PRs[0].Number != 42 {
		t.Fatal(out, err)
	}
	e.requireServedBrief(out, e.claimToken("releaser", "/v1/release/claims", "release-brief", api.ReleaseClaimRequest{Runner: "laptop", Item: "I1"}))
}

func TestDispatchReleaseSkipsItemWhoseBriefCannotBeBuilt(t *testing.T) {
	events := store.NewMemory()
	e := newEnvWithStore(t, events)
	e.ok("operator", "workstream", "set", "default", "--release", "2")
	var items []flow.BacklogItem
	for _, ref := range []string{"ACME-1", "ACME-2"} {
		items = append(items, flow.BacklogItem{Ref: ref, Title: ref, Owner: "pat", Intent: "Ship " + ref, PredictedTier: intp(2), Slices: []flow.SliceSpec{{Title: "Change", Repo: "acme/app"}}})
	}
	e.ok("pat", "backlog", "sync", e.file("release-items.json", api.BacklogRequest{Items: items}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	if _, err := events.Append(t.Context(), []flow.Event{
		{ID: "fixture-release-slot-taken", Type: flow.EvReleaseSlotTaken, Data: json.RawMessage(`{"item_id":"I1"}`)},
		{ID: "fixture-merged-without-pr", Type: flow.EvPRMerged, Data: json.RawMessage(`{"slice_id":"I1.1"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	e = newEnvWithStore(t, events)
	e.ok("pat", "plan", "start", "I2")
	e.ok("pat", "plan", "approve", "I2")
	e.ok("builder", "next", "--runner", "builder", "--slice", "I2.1")
	e.ok("builder", "submit", "R1", "--branch", "feature")
	e.ok("github", "github", "pr-opened", "--slice", "I2.1", "--repo", "acme/app", "--number", "42", "--head", "abc")
	e.ok("github", "github", "merged", "--slice", "I2.1", "--by", "pat")

	reason := "Release cannot be claimed: release slice I1.1 has no PR"
	board := e.board()
	if len(board.Items) != 2 || board.Items[0].ID != "I1" || board.Items[0].Status != flow.ItemReleasing || board.Items[0].ReleaseWait == nil ||
		board.Items[0].ReleaseWait.Kind != "blocked" || board.Items[0].ReleaseWait.Text != reason || board.Items[1].Status != flow.ItemReleasing {
		t.Fatalf("%+v", board.Items)
	}
	p := startMCP(t, e.deps(), mcpArgs("pat")...)
	var work struct {
		Items []struct {
			ID             string `json:"id"`
			ReleaseBlocked string `json:"release_blocked"`
		} `json:"items"`
	}
	p.ok("list_work", nil, &work)
	if len(work.Items) != 2 || work.Items[0].ID != "I1" || work.Items[0].ReleaseBlocked != reason || work.Items[1].ReleaseBlocked != "" {
		t.Fatalf("list_work: %+v", work)
	}

	cmd := startRun(e, dispatchArgs("--stage", "release", "--idle", "5ms", "--max-idle", "10ms", "--", "sh", "-ec",
		`printf '%s\n' '{"outcome":"released","summary":"Deployment verified","evidence":"https://example.com/deployments/42"}' > "$METRONOME_RELEASE_FILE"`)...)
	waitFor(t, func() bool { return strings.Contains(cmd.errOut.String(), "metronome dispatch: run R2 reported") })
	waitFor(t, func() bool { return strings.Count(cmd.errOut.String(), "no work") >= 2 })
	cmd.cancel()
	cmd.expectExit(t, 0)
	log := cmd.errOut.String()
	if !strings.Contains(log, "run R2 claimed item I2") || strings.Contains(log, "brief could not be read") || strings.Contains(log, "item I1") {
		t.Fatal(log)
	}
	board = e.board()
	for _, run := range board.Runs {
		if run.ItemID == "I1" {
			t.Fatal("unbuildable release claim created run", run.ID)
		}
	}
	if board.Items[0].ReleaseWait == nil || board.Items[0].ReleaseWait.Text != reason || board.Items[1].ReleaseSignoff == "" {
		t.Fatalf("%+v", board.Items)
	}
}
