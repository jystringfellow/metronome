package api_test

import (
	"fmt"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestBoardPageActivityDrawerClosesOnEscape(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/")
	page.waitFor(`document.querySelector('#activity-toggle') && !document.querySelector('#activity-toggle').disabled`)
	page.click("#activity-toggle")
	page.waitFor(`document.querySelectorAll('#events-list li').length > 0`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('#events-list') && document.querySelector('#activity-toggle').getAttribute('aria-expanded') === 'false'`)

}

func TestBoardPageActivityButtonDisabledWithoutEvents(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=default")
	page.waitFor(`document.querySelector('#events')?.textContent.includes('No matching events') && document.querySelector('#activity-toggle').disabled`)
}

func TestBoardPageCopyLinkReportsFailure(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/")
	page.click(`#attention a[data-key^="attention-preview:"]`)
	page.waitFor(`Boolean(document.querySelector('[data-key="detail:copy-link"]'))`)
	page.eval(`Object.defineProperty(navigator, 'clipboard', { value: { writeText: () => Promise.reject(new Error('denied')) }, configurable: true }); true`)
	page.click(`[data-key="detail:copy-link"]`)
	page.waitFor(`document.querySelector('[data-copy-link-status]')?.textContent.startsWith('Could not copy')`)
	page.eval(`Object.defineProperty(navigator, 'clipboard', { value: { writeText: () => Promise.resolve() }, configurable: true }); true`)
	page.click(`[data-key="detail:copy-link"]`)
	page.waitFor(`document.querySelector('[data-copy-link-status]')?.textContent === 'Link copied'`)
}

func TestBoardPageFlowUnknownWorkstream(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=missing&view=flow")
	page.waitFor(`document.querySelector('[role="alert"]')?.textContent.includes('No workstream named missing') &&
		!document.querySelector('[aria-label="Cumulative flow by stage over the last four weeks"]')`)
}

func TestBoardPageShortViewportKeepsStageColumns(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.viewport(1360, 520)
	page.open("/?workstream=example")
	page.waitFor(`document.getElementById('columns') && document.getElementById('columns').getBoundingClientRect().height >= 300`)
}

func TestBoardPageCompactRailClearsFilter(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	for index := range 14 {
		ok(eng.CreateWorkstream(ctx, "pat", "", fmt.Sprintf("stream-%02d", index), flow.PartialLimits{}))
		ok(eng.SetWorkstreamGroups(ctx, "pat", "", fmt.Sprintf("stream-%02d", index), []string{"platform"}))
	}
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=stream-00&filter=favorites")
	page.waitFor(`!document.querySelector('#tabs') && Boolean(document.querySelector('[data-key="clear-filter"]'))`)
	page.click(`[data-key="clear-filter"]`)
	page.waitFor(`!document.querySelector('[data-key="clear-filter"]') && location.search === '?workstream=stream-00'`)
}

func TestBoardPageAttentionFilterWithoutMatchesSaysSo(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	for index := range 8 {
		ok(eng.CreateWorkstream(ctx, "pat", "", fmt.Sprintf("stream-%02d", index), flow.PartialLimits{}))
	}
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?attention=1")
	page.waitFor(`Boolean(document.querySelector('[data-overview-empty]')) && !document.querySelector('.overview-group')`)
}
