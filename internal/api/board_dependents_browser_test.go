package api_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestBoardPageShowsSiblingWaitingOnApprovedSlice(t *testing.T) {
	boardBrowserPath(t)
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "pat", "", "", "I1"))
	ok(eng.ProposePlan(ctx, "pat", "", "I1", []flow.SliceSpec{
		{Title: "Export endpoint", Repo: "acme/app"}, {Title: "Export docs", Repo: "acme/app", After: []int{1}},
	}, "merger"))
	tier := 1
	ok(eng.ApprovePlan(ctx, "merger", "", "I1", &tier))
	result, err := eng.Claim(ctx, "dev", "", "runner", "", "I1.1")
	ok(result, err)
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal("no claim")
	}
	ok(eng.Submit(ctx, "dev", "", claim.RunID, "export-1"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "export-1"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "export-1", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	ok(eng.PRApproved(ctx, "github", "", "I1.1", "export-1", "rev"))
	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 7, "export-1", "", true, ""))
	handler, _ := observeBoardRequests(t, api.Handler(eng))
	page := openBoardBrowser(t, handler)
	page.open("/items/I1?workstream=default")
	page.waitFor(boardDialogSection("Next step") + `?.textContent.includes('Waiting for the PR to merge; no merge ask while I1.2 waits on it to merge first.')`)
	page.check(`!document.querySelector('[role="dialog"]').textContent.includes('Ready to merge')`)
}
