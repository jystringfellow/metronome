package api_test

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBoardPageCopyLinkStatusClearsOnNextItem(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "EX-1", Title: "First", Owner: "pat"},
		{Ref: "EX-2", Title: "Second", Owner: "pat"},
	}))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/items/I1")
	page.waitFor(`Boolean(document.querySelector('[data-key="detail:copy-link"]'))`)
	page.eval(`Object.defineProperty(navigator, 'clipboard', { value: { writeText: () => Promise.reject(new Error('denied')) }, configurable: true }); true`)
	page.click(`[data-key="detail:copy-link"]`)
	page.waitFor(`document.querySelector('[data-copy-link-status]')?.textContent.startsWith('Could not copy')`)
	boardSetView(page, "/items/I2")
	page.waitFor(`document.querySelector('#detail-title')?.textContent.includes('EX-2') && document.querySelector('[data-copy-link-status]')?.textContent === ''`)
}

func TestBoardPageJourneyMarksStoppedStage(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "First", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.DropPlan(ctx, "pat", "", "I1"))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/items/I1")
	page.waitFor(`Boolean(document.querySelector('[data-key="tab:journey"]'))`)
	page.click(`[data-key="tab:journey"]`)
	page.waitFor(`document.querySelector('[data-journey-phase="plan"]')?.dataset.state === 'stopped' &&
		document.querySelector('[data-journey-phase="plan"] .MuiChip-label')?.textContent === 'stopped'`)
}
