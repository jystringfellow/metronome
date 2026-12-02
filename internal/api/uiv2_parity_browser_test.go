package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const noBoardWrites = `!document.querySelector('form, select, textarea, button:not([type=button]), input[name]')`
const uiV2DialogOpen = `document.querySelector('[role="dialog"]') !== null`

type browserRequest struct {
	Path   string
	Status int
}

type boardRequests struct {
	mu       sync.Mutex
	entries  []browserRequest
	identity *api.Identity
}

func (requests *boardRequests) apiReads() []browserRequest {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return append([]browserRequest(nil), requests.entries...)
}

func observeBoardRequests(t *testing.T, handler http.Handler, legacy bool) (http.Handler, *boardRequests) {
	t.Helper()
	requests := &boardRequests{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query := r.URL.Path, r.URL.Query()
		allowed := path == "/ui-v2/" || strings.HasPrefix(path, "/ui-v2/items/") || strings.HasPrefix(path, "/ui-v2/assets/") ||
			strings.HasPrefix(path, "/brand/") || path == "/favicon.svg" ||
			(path == "/v1/whoami" || path == "/v1/board") && r.URL.RawQuery == "" ||
			path == "/v1/events" && len(query) == 2 && len(query["after"]) == 1 && len(query["limit"]) == 1 ||
			legacy && (path == "/" || path == "/board.css" || path == "/board.js")
		if !allowed || r.Method != http.MethodGet {
			t.Errorf("unexpected board request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(path, "/v1/") {
			handler.ServeHTTP(w, r)
			return
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		requests.mu.Lock()
		requests.entries = append(requests.entries, browserRequest{path, response.Code})
		if path == "/v1/whoami" && response.Code == http.StatusOK {
			var identity api.Identity
			if err := json.Unmarshal(response.Body.Bytes(), &identity); err != nil {
				t.Errorf("invalid whoami response: %v", err)
			} else {
				requests.identity = &identity
			}
		}
		requests.mu.Unlock()
		for key, values := range response.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(response.Code)
		_, _ = w.Write(response.Body.Bytes())
	}), requests
}

func checkAuthReads(t *testing.T, requests *boardRequests, status int, boardStatus int) {
	t.Helper()
	reads := requests.apiReads()
	if len(reads) < 2 || reads[0] != (browserRequest{"/v1/whoami", status}) || reads[1] != (browserRequest{"/v1/board", boardStatus}) {
		t.Fatalf("unexpected initial reads: %v", reads)
	}
	for _, read := range reads[2:] {
		if read.Path == "/v1/whoami" || read.Status != http.StatusOK {
			t.Errorf("unexpected later read: %v", read)
		}
	}
}

func uiV2SetView(page *boardBrowser, path string) {
	page.eval(`history.pushState(null, '', ` + strconv.Quote(path) + `); window.dispatchEvent(new PopStateEvent('popstate')); true`)
}

func uiV2Refresh(page *boardBrowser) {
	page.eval(`document.dispatchEvent(new Event('visibilitychange'))`)
}

func TestUIV2Parity(t *testing.T) {
	uiV2BrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	uiV2RequireResult(t)(eng.RaiseFlag(t.Context(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I36"}, flow.AskAnswer, "Confirm scope", "sam"))
	handler, _ := observeBoardRequests(t, api.Handler(eng), true)
	page := uiV2Browser(t, handler)
	page.open("/ui-v2/")
	page.eval(`localStorage.setItem('metronome.me', 'sam, Lee'); localStorage.setItem('metronome.favorites', '["team"]'); true`)
	const views = `(() => {
		const collect = (selector, key) => [...document.querySelectorAll(selector)].map(key).sort();
		return {
			cards: collect('#columns [data-card], .columns [data-card]', node => !node.closest('details:not([open])') ? node.id : '').filter(Boolean),
			mine: collect('.my-work [data-card]', node => node.dataset.card),
			overview: collect('.overview-card', node => node.dataset.workstream),
			finder: collect('#workstreams a[data-key]', node => node.dataset.key),
			attention: collect('#attention a', node => node.textContent),
			lastActivity: document.querySelectorAll('.overview-card .last-activity time').length,
		};
	})()`
	for _, view := range []struct{ query, search string }{
		{"?", ""}, {"?label=business", ""},
		{"?workstream=example", ""}, {"?workstream=example&label=business", ""},
		{"?workstream=example&filter=mine", ""}, {"?filter=mine", ""}, {"?filter=favorites", ""},
		{"?workstream=example", "Report"}, {"?filter=mine", "Report"},
	} {
		var states []json.RawMessage
		for _, path := range []string{"/", "/ui-v2/"} {
			page.open(path + view.query)
			page.check(`document.querySelector('#me').value === 'sam, Lee'`)
			if view.search != "" {
				page.focus("#search")
				page.typeText(view.search)
				page.waitFor(`document.querySelector('[data-key="search:I1"]')?.textContent.includes('Report')`)
			}
			states = append(states, page.eval(views))
		}
		if !reflect.DeepEqual(states[0], states[1]) {
			t.Errorf("view %s search %q differs:\nlegacy %s\nreact  %s", view.query, view.search, states[0], states[1])
		}
	}
	page.open("/ui-v2/?")
	page.check(`document.querySelectorAll('#workstreams .finder-link').length === 5 &&
		document.querySelectorAll('.overview-card .last-activity time').length === 5 &&
		new Set([...document.querySelectorAll('#attention a[data-key^="attention:flag:"]')].map(link => new URL(link.href).searchParams.get('workstream'))).size > 1 &&
		[...document.querySelectorAll('#attention a')].some(link => link.textContent.includes('stale lease') && link.href.includes('workstream=team'))`)
	page.open("/ui-v2/?workstream=example&item=I1")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites + ` && document.querySelector('[role="dialog"]').textContent.includes('Which format?') &&
		/lee · F\d+ needs an answer/.test(document.querySelector('#attention').textContent)`)
	uiV2SetView(page, "/ui-v2/?workstream=team&item=I2")
	page.waitFor(`document.querySelector('#detail-title').textContent === 'No item I2 on this board'`)
}

func TestUIV2BoardPage(t *testing.T) {
	uiV2BrowserPath(t)
	eng, storage, clock, answer, items := boardPageFixture(t)
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(boardPageHealth(t.Context(), clock))
	svc.Ready(eng, storage)
	handler, requests := observeBoardRequests(t, svc, false)
	page := uiV2Browser(t, handler)
	page.viewport(1440, 900)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	before := eng.EventsAfter(0, 0)
	page.open("/ui-v2/")
	origin := string(page.eval(`performance.timeOrigin`))
	page.check(`document.querySelector('[data-auth="anonymous"]') && document.querySelectorAll('#workstreams .finder-link').length === 5 &&
		document.querySelector('#finder-health-team').textContent === 'Intake failing' &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy' &&
		document.querySelector('.overview-card') && !document.querySelector('[data-stage]') &&
		document.querySelector('#host').textContent === location.host && document.querySelector('#live').textContent === 'Live'`)
	page.eval(`Object.defineProperty(document, 'hidden', {configurable: true, value: true}); document.dispatchEvent(new Event('visibilitychange'))`)
	page.waitFor(`document.querySelector('#live').textContent === 'Paused'`)
	page.eval(`delete document.hidden; document.dispatchEvent(new Event('visibilitychange'))`)
	page.waitFor(`document.querySelector('#live').textContent === 'Live'`)
	page.click(`[data-key="ws:example"]`)
	page.waitFor(`location.search === '?workstream=example' && document.querySelector('[data-stage]')`)
	page.click(`.brand-link`)
	page.waitFor(`!location.search && document.querySelector('.overview-card') && !document.querySelector('[data-stage]')`)
	page.check(`performance.timeOrigin === ` + origin + ` && document.activeElement.id === 'view-title'`)
	page.key("/")
	page.typeText("team")
	page.waitFor(`document.querySelector('[data-key="ws:team"]') &&
		document.querySelectorAll('#workstreams [data-key^="ws:"].finder-link').length === 1 &&
		document.querySelectorAll('.search-results .finder-link').length > 1`)
	page.key("Enter")
	page.waitFor(`location.search === '?workstream=team' && document.querySelector('#search').value === ''`)
	page.key("/")
	page.check(`document.activeElement.id === 'search'`)
	page.typeText("TeA")
	page.key("ArrowDown")
	page.check(`document.activeElement.dataset.key === 'ws:team'`)
	page.key("Enter")
	page.waitFor(`location.search === '?workstream=team'`)
	page.check(`document.querySelector('.loop-health').textContent.includes('exit 1 <b>bold</b>') &&
		document.querySelector('.loop-health').textContent.includes('Stopped · dispatch laptop stopped') &&
		document.querySelector('.loop-health').textContent.includes('Not run yet · publish board has not run yet') &&
		!document.querySelector('.loop-health b') && document.querySelector('#card-slice-I36\\.1').textContent.includes('Stale lease')`)
	page.key("/")
	page.eval(`document.querySelector('#search').select()`)
	page.typeText("nonsense")
	page.waitFor(`document.querySelector('#workstreams').textContent.includes('No workstream matches')`)
	page.eval(`document.querySelector('#search').select()`)
	page.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8}, true)
	uiV2SetView(page, "/ui-v2/?workstream=example")
	page.waitFor(`document.querySelector('[data-stage="ready"]').getAttribute('aria-label') === 'Ready: 30 of 35 used'`)
	page.check(`Array.from(document.querySelectorAll('[data-stage] h2')).map(node => node.textContent).join(',') === 'Ready,Plan,Execute,Review,Release' &&
		document.querySelectorAll('[data-stage="ready"] [data-card]').length === 20 &&
		document.querySelector('[data-key="ready:example"]').innerText.includes('10 more in Ready') &&
		document.querySelector('[data-key="shelved:example"]').innerText.includes('3 shelved') &&
		document.querySelector('a[title="acme/app#7"][target="_blank"][rel~="noopener"]').href === 'https://github.com/acme/app/pull/7'`)
	page.focus(`#card-item-I3`)
	page.key("ArrowRight")
	page.check(`document.activeElement.id === 'card-slice-I1.1'`)
	page.key("ArrowLeft")
	page.key("ArrowDown")
	page.check(`document.activeElement.id === 'card-item-I4'`)
	page.focus(`[id="card-slice-I2.1"]`)
	page.key("Enter")
	page.waitFor(`location.pathname === '/ui-v2/items/I2' && document.querySelector('[data-history]')`)
	page.check(noBoardWrites + ` && document.activeElement.dataset.key === 'detail:close' && document.title.includes('ACME-2') &&
		document.querySelector('[role="dialog"]').innerText.includes('merger is responsible') && !document.querySelector('[role="dialog"] code') &&
		(() => { const rows = [...document.querySelectorAll('[data-history] li')].map(node => node.innerText);
			const opened = rows.findIndex(text => text.includes('pat recorded PR acme/app#7 for I2.1'));
			return opened >= 0 && opened < rows.findIndex(text => text.includes('pat added ACME-2'));
		})()`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]') && document.activeElement.id === 'card-slice-I2.1'`)
	for _, step := range []struct{ query, command, reason string }{
		{"workstream=example&item=I1", `metronome answer ` + answer + ` "ANSWER"`, "Waiting for lee"},
		{"workstream=team&item=I37", "metronome plan approve I37", "Plan awaiting"},
		{"workstream=default&item=I40", "", "Waiting for GitHub PR adoption: acme/app#33."},
		{"workstream=saturated&item=I41", "", "Waiting for capacity: Execute (0/0)."},
		{"workstream=capacity&item=I44", "", "Waiting for capacity: Review (1/1)."},
		{"workstream=saturated&item=I42", "", "Waiting for Plan capacity (0/0)."},
		{"workstream=capacity&item=I43", "metronome next --runner NAME --slice I43.2", "Claim the next available slice."},
		{"workstream=example&item=I4", "metronome plan start --workstream example I4", "Start planning this item."},
	} {
		uiV2SetView(page, "/ui-v2/?"+step.query)
		page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes(` + strconv.Quote(step.reason) + `) &&
			(document.querySelector('[role="dialog"] code')?.textContent ?? '') === ` + strconv.Quote(step.command))
	}
	for _, width := range []int{390, 430, 768, 1440} {
		page.viewport(width, 900)
		page.check(`(() => { const range = document.createRange();
			range.selectNodeContents(document.querySelector('[data-key="detail:close"]'));
			return range.getClientRects().length === 1;
		})()`)
	}
	page.call("Browser.grantPermissions", map[string]any{"origin": page.origin, "permissions": []string{"clipboardReadWrite", "clipboardSanitizedWrite"}}, false)
	page.click(`[data-key="detail:copy"]`)
	page.waitFor(`document.querySelector('[aria-live="polite"]').textContent === 'Copied'`)
	page.check(`navigator.clipboard.readText().then(text => text === 'metronome plan start --workstream example I4')`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	uiV2SetView(page, "/ui-v2/?workstream=example&label=business")
	page.waitFor(`document.querySelector('[data-stage="ready"]').innerText.includes('Showing 1 of 33')`)
	uiV2SetView(page, "/ui-v2/?workstream=nope")
	page.waitFor(`document.querySelector('#lanes').textContent.includes('No workstream named nope')`)
	uiV2SetView(page, "/ui-v2/")
	page.click(`#workstreams [aria-label="Favorite team"]`)
	page.waitFor(`localStorage.getItem('metronome.favorites') === '["team"]'`)
	page.click(`[data-key="tab:favorites"]`)
	page.waitFor(`location.search === '?filter=favorites' && document.querySelector('.overview-card')?.dataset.workstream === 'team'`)
	page.click(`[data-key="tab:mine"]`)
	page.waitFor(`document.querySelector('[data-key="overview:set-me"]')`)
	page.click(`[data-key="overview:set-me"]`)
	page.check(`document.activeElement.id === 'me'`)
	for _, identity := range []struct{ name, items string }{
		{"merger", "I2"}, {"sam", "I2,I36"}, {"platform<example>", "I1"}, {"laptop", "I1"}, {"lee", "I1"}, {"SAM", "I2,I36"}, {"sam, Lee", "I1,I2,I36"},
	} {
		page.eval(`document.querySelector('#me').select()`)
		page.typeText(identity.name)
		page.key("Enter")
		page.waitFor(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity.name) + ` &&
			Array.from(document.querySelectorAll('.my-work [data-card]'), node => node.dataset.card).join(',') === ` + strconv.Quote(identity.items))
	}
	uiV2SetView(page, "/ui-v2/?workstream=example&filter=mine")
	page.waitFor(`document.querySelector('[data-id="I1.1"]') && document.querySelector('[data-id="I2.1"]') && !document.querySelector('[data-id="I3"]')`)
	page.viewport(390, 844)
	page.waitFor(`!document.querySelector('#rail') && document.querySelector('#rail-toggle')`)
	page.click(`#rail-toggle`)
	page.waitFor(`document.querySelector('#rail') && document.querySelector('#rail-toggle').getAttribute('aria-expanded') === 'true'`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('#rail') && document.querySelector('#rail-toggle').getAttribute('aria-expanded') === 'false' &&
		document.activeElement.id === 'rail-toggle'`)
	page.key("/")
	page.waitFor(`document.activeElement.id === 'search'`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('#rail')`)
	page.check(`Array.from(document.querySelectorAll('[data-stage]')).every((node, i, cols) => !i || node.offsetTop > cols[i-1].offsetTop) &&
		document.documentElement.scrollWidth <= innerWidth`)
	page.viewport(1440, 900)
	for _, scheme := range []string{"light", "dark"} {
		page.media(scheme)
		checkUIV2Contrast(page, scheme)
	}
	if !reflect.DeepEqual(before, eng.EventsAfter(0, 0)) {
		t.Fatal("page reads changed the event log")
	}
	uiV2SetView(page, "/ui-v2/?workstream=example")
	ok := uiV2RequireResult(t)
	items[2].Labels = []string{" Report "}
	ok(eng.IntakeBacklog(t.Context(), "pat", "", "example", items))
	ok(eng.Unassign(t.Context(), "sam@example.com", "", "I1"))
	ok(eng.Assign(t.Context(), "pat@example.com", "", "I3", "platform<example>"))
	ok(eng.SetOwner(t.Context(), "pat", "", "I3", "lee"))
	uiV2Refresh(page)
	page.waitFor(`document.querySelector('[data-id="I3"]')?.textContent.includes('Owner: lee (was pat)') &&
		document.querySelector('[data-id="I3"]').closest('article').classList.contains('changed') &&
		document.querySelector('[data-id="I3"]').textContent.includes('assigned to platform<example> by pat@example.com') &&
		document.querySelector('[data-key="label:report"]') &&
		document.querySelector('[role="status"]').textContent.includes('changes since') &&
		document.querySelector('#events').textContent.includes('sam@example.com unassigned ACME-1') &&
		document.querySelector('#events').textContent.includes('pat changed the owner of ACME-3')`)
	page.check(`performance.timeOrigin === ` + origin + ` && performance.getEntriesByType('resource').every(entry => new URL(entry.name).origin === location.origin)`)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
}

func checkUIV2Contrast(page *boardBrowser, scheme string) {
	page.waitFor(`(() => {
		const luminance = color => color.match(/[\d.]+/g).slice(0, 3).map(part => Number(part) / 255)
			.map(part => part <= .04045 ? part / 12.92 : ((part + .055) / 1.055) ** 2.4)
			.reduce((sum, part, index) => sum + part * [.2126, .7152, .0722][index], 0);
		const style = getComputedStyle;
		const nodes = [...document.querySelectorAll('.card-ref, [data-tone], #workstreams a[href], #finder-health-team')]
			.filter(node => node.getClientRects().length);
		return (luminance(style(document.body).backgroundColor) < .2) === ` + strconv.FormatBool(scheme == "dark") + ` &&
			nodes.some(node => node.classList.contains('dot')) && nodes.every(node => {
				const dot = node.classList.contains('dot');
				let bg = dot ? node.parentElement : node;
				while (style(bg).backgroundColor === 'rgba(0, 0, 0, 0)') bg = bg.parentElement;
				const a = luminance(dot ? style(node).backgroundColor : style(node).color);
				const b = luminance(style(bg).backgroundColor);
				return (Math.max(a, b) + .05) / (Math.min(a, b) + .05) >= (dot ? 3 : 4.5);
			});
	})()`)
}

func TestUIV2PlanGate(t *testing.T) {
	uiV2BrowserPath(t)
	handler, _ := observeBoardRequests(t, api.Handler(planGateFixture(t)), false)
	page := uiV2Browser(t, handler)
	page.open("/ui-v2/?workstream=example&item=I1")
	page.waitFor(`document.querySelector('[data-history]')`)
	page.check(noBoardWrites + ` && document.querySelector('main').innerText.includes('Plan gate: a person approves tier 2 and above') &&
		document.querySelector('[role="dialog"]').innerText.includes('plan send-back I1') &&
		document.querySelector('[role="dialog"]').innerText.includes('Claim the next available slice.') &&
		Array.from(document.querySelectorAll('[data-history] li')).filter(row =>
			row.innerText.includes("approved automatically by the workstream's plan gate") && !row.innerText.includes('answered') && !row.innerText.includes('asked')).length === 2`)
	uiV2SetView(page, "/ui-v2/?workstream=example&item=I2")
	page.waitFor(`document.querySelector('[data-history]')?.innerText.includes('metronome approved the plan for ACME-2') &&
		!document.querySelector('[data-history]').innerText.includes('approved automatically')`)
}

func TestUIV2MergeHandoff(t *testing.T) {
	uiV2BrowserPath(t)
	eng := mergeHandoffFixture(t)
	ok := uiV2RequireResult(t)
	handler, _ := observeBoardRequests(t, api.Handler(eng), false)
	page := uiV2Browser(t, handler)
	page.open("/ui-v2/?filter=mine")
	setIdentity := func(identity string) {
		t.Helper()
		page.focus("#me")
		page.eval(`document.getElementById('me').select()`)
		page.typeText(identity)
		page.key("Enter")
		page.waitFor(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity))
	}
	setIdentity("observer")
	page.check(`!document.querySelector('.my-work article') && !document.querySelector('#attention a')`)
	setIdentity("merger")
	page.check(`document.querySelectorAll('.my-work article').length === 1 &&
		document.querySelector('.overview-card[data-workstream="default"]').innerText.includes('2 asks · 1 mine') &&
		document.querySelector('.my-work article').innerText.match(/Ready to merge/g).length === 2`)
	uiV2SetView(page, "/ui-v2/?workstream=default&filter=mine")
	page.waitFor(`document.getElementById('card-slice-I1.1')`)
	page.check(`['I1.1', 'I1.2'].every(id => document.getElementById('card-slice-' + id).innerText.includes('Ready to merge')) &&
		['merger · I1.1 ready to merge acme/app#7', 'merger · I1.2 ready to merge acme/app#8']
			.every(text => document.querySelector('#attention').innerText.includes(text))`)
	page.focus(`#card-slice-I1\.1`)
	page.key("Enter")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites + ` && ['Ready to merge', 'for @merger', 'Merge acme/app#7', 'merger is responsible']
			.every(text => document.querySelector('[role="dialog"]').innerText.includes(text)) &&
		document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/7' &&
		!document.querySelector('[role="dialog"] code')`)
	for _, change := range []struct {
		slice, head, reason string
		number              int
	}{{"I1.1", "export-1", "PR closed without merging", 7}, {"I1.2", "export-2", "no longer ready: behind its base", 8}} {
		ok(eng.MergeReadiness(t.Context(), "github", "", change.slice, "acme/app", change.number, change.head, "", false, change.reason))
		uiV2Refresh(page)
		page.waitFor(`document.querySelector('[data-history]')?.innerText.includes(` + strconv.Quote(change.slice+" merge ask closed: "+change.reason) + `)`)
		page.check(`!document.querySelector('#attention').innerText.includes(` + strconv.Quote("ready to merge acme/app#"+strconv.Itoa(change.number)) + `)`)
		if change.number == 7 {
			page.check(`document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/8'`)
		}
	}
	page.check(`!document.querySelector('[role="dialog"]').innerText.includes('Ready to merge') &&
		!document.querySelector('[role="dialog"]').innerText.includes('merger is responsible')`)
}

func TestUIV2Themed(t *testing.T) {
	uiV2BrowserPath(t)
	assets := themedBoardFixture(t)
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Brand(assets)
	svc.Ready(eng, st)
	handler, requests := observeBoardRequests(t, svc, false)
	page := uiV2Browser(t, handler)
	page.media("light")
	page.open("/ui-v2/?workstream=default&item=I999")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.check(`document.title === 'default · Acme Delivery' &&
		document.querySelector('.brand-link').textContent === 'Acme Delivery' &&
		document.querySelector('.powered').textContent === 'Powered by Metronome' &&
		document.querySelector('link[rel=icon]').getAttribute('href') === '/brand/favicon' &&
		getComputedStyle(document.body).fontFamily === 'monospace'`)
	page.waitFor(`(() => {
		const logo = document.querySelector('.brand-logo');
		return logo.complete && logo.naturalWidth > 0 && logo.currentSrc.endsWith('/brand/logo');
	})()`)
	page.check(`getComputedStyle(document.querySelector('#workstreams a')).color === 'rgb(0, 86, 72)'`)
	page.media("dark")
	page.waitFor(`(() => {
		const logo = document.querySelector('.brand-logo');
		return logo.complete && logo.naturalWidth > 0 && logo.currentSrc.endsWith('/brand/logo-dark') &&
			getComputedStyle(document.querySelector('#workstreams a')).color === 'rgb(173, 246, 229)';
	})()`)
	page.check(`(async () => {
		const icon = new Image();
		icon.src = document.querySelector('link[rel=icon]').href;
		await icon.decode();
		return icon.naturalWidth === 16 && icon.naturalHeight === 16;
	})()`)
	page.check(`performance.getEntriesByType('resource').every(entry => new URL(entry.name).origin === location.origin) &&
		performance.getEntriesByName(location.origin + '/brand/theme.css').length > 0`)
	checkAuthReads(t, requests, http.StatusOK, http.StatusOK)
}

func TestUIV2LoopHealthRefresh(t *testing.T) {
	uiV2BrowserPath(t)
	ctx := t.Context()
	st := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(ctx, "pat", "", "team", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Tracked work", Owner: "pat", Labels: []string{"example"}},
	}); err != nil {
		t.Fatal(err)
	}
	before := eng.LastSeq()
	health := supervise.NewHealth(time.Now, nil)
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(health)
	svc.Ready(eng, st)
	var failBoard atomic.Bool
	handler, requests := observeBoardRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/board" && failBoard.Swap(false) {
			http.Error(w, "refresh failed", http.StatusInternalServerError)
			return
		}
		svc.ServeHTTP(w, r)
	}), false)
	page := uiV2Browser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized}, browserErrorEntry{"/v1/board", http.StatusInternalServerError})
	page.open("/ui-v2/?workstream=team")
	origin := string(page.eval("performance.timeOrigin"))
	page.check(`!document.querySelector('[id^="finder-health-"], .loop-health') &&
		document.querySelector('[data-empty="ready"]').textContent.startsWith('Nothing Ready.')`)
	wait := func(context.Context, time.Duration) error { return context.Canceled }
	options := supervise.Options{Health: health, Wait: wait}
	intake := supervise.Loop{Name: "intake team", Kind: "intake", Workstream: "team", Every: time.Hour}
	entered, failed, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	roundCtx, cancel := context.WithCancel(ctx)
	defer func() { cancel(); <-finished }()
	intake.Round = func(ctx context.Context) error {
		close(entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-failed:
			return errors.New("exit 23")
		}
	}
	go func() {
		defer close(finished)
		supervise.Run(roundCtx, []supervise.Loop{intake}, options)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	refresh := func(condition string) {
		t.Helper()
		uiV2Refresh(page)
		page.waitFor(condition)
		page.check(`performance.timeOrigin === ` + origin + ` && !document.querySelector('[role="status"]')`)
	}
	refresh(`document.querySelector('[data-empty="ready"]').textContent === 'Ready is empty: intake is running its first round.' &&
		document.querySelector('#finder-health-team').textContent === 'Not run yet' &&
		!document.querySelector('#finder-health-default')`)

	close(failed)
	<-finished
	poll := supervise.Loop{Name: "github poll", Kind: "github_poll", Every: time.Hour, Round: func(context.Context) error {
		return errors.New("2 problems in this poll round; first: exit 1 <b>bold</b>")
	}}
	dispatchers := []supervise.Loop{{
		Name: "dispatch team/planner", Kind: "dispatch", Workstream: "team", Target: "planner", Stage: "plan", Every: time.Hour,
		Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Stopped(errors.New("failed runs; fix the command and restart"))
			return nil
		},
	}, {
		Name: "dispatch team/builder", Kind: "dispatch", Workstream: "team", Target: "builder", Stage: "execute", Every: time.Hour,
		Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("no work to claim")
			return nil
		},
	}}
	supervise.Run(ctx, append(dispatchers, poll), options)
	refresh(`document.querySelector('[data-empty="ready"]').textContent.startsWith('Ready is empty because intake has been failing') &&
		document.querySelector('[data-empty="plan"]').textContent.startsWith('Plan is empty because dispatch planner stopped') &&
		document.querySelector('[data-empty="review"]').textContent.startsWith('Review is empty because GitHub polling has been failing') &&
		document.querySelector('[data-empty="review"]').textContent.includes('exit 1 <b>bold</b>') &&
		!document.querySelector('[data-empty="review"] b, .loop-health b') &&
		document.querySelector('#finder-health-team').textContent === 'Intake failing' &&
		document.querySelector('#finder-health-default').textContent === 'GitHub polling failing'`)
	page.check(`/^Execute is empty: dispatch builder last ran .+ ago; no work to claim\.$/.test(document.querySelector('[data-empty="execute"]').textContent)`)

	intake.Round = func(ctx context.Context) error {
		supervise.ReporterFrom(ctx).Summarize("found nothing new")
		return nil
	}
	poll.Round = func(context.Context) error { return nil }
	supervise.Run(ctx, []supervise.Loop{intake, poll}, options)
	refresh(`document.querySelector('[data-empty="ready"]').textContent.endsWith('and found nothing new.') &&
		document.querySelector('[data-empty="review"]').textContent.startsWith('Nothing in review.') &&
		document.querySelector('#finder-health-team').textContent === 'Dispatch stopped' &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy'`)
	page.check(`document.querySelector('[data-key="ws:team"]').getAttribute('aria-describedby') === 'finder-health-team' &&
		document.querySelector('#finder-health-team .dot[data-tone="warn"][aria-hidden=true]') &&
		document.querySelector('main').textContent.includes('Loop health since')`)
	uiV2SetView(page, "/ui-v2/?workstream=default&label=other")
	page.waitFor(`document.querySelector('[data-stage=ready]').textContent.includes('No matching cards in Ready.') &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy'`)
	uiV2SetView(page, "/ui-v2/?workstream=default&filter=mine")
	page.waitFor(`document.querySelector('[data-stage=ready]').textContent.includes('No matching cards in Ready.')`)
	uiV2SetView(page, "/ui-v2/?workstream=default&item=I1")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites + ` && performance.timeOrigin === ` + origin)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
	failBoard.Store(true)
	uiV2Refresh(page)
	page.waitFor(`document.querySelector('#live').textContent === 'Retrying'`)
	uiV2Refresh(page)
	page.waitFor(`document.querySelector('#live').textContent === 'Live'`)
	if got := eng.LastSeq(); got != before {
		t.Fatalf("loop health wrote events: sequence %d -> %d", before, got)
	}
}

func uiV2AuthFixture(t *testing.T, anonymous bool) (http.Handler, string) {
	t.Helper()
	eng, storage := uiV2Engine(t)
	uiV2RequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{
		{Ref: "EX-1", Title: "Pat work", Owner: "pat"}, {Ref: "EX-2", Title: "Lee work", Owner: "lee"},
	}))
	issuer := oidctest.New(t)
	token := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
	})
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
		Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
	}}, AnonymousReads: anonymous})
	svc.Ready(eng, storage)
	return svc, token
}

func TestUIV2SignedIn(t *testing.T) {
	uiV2BrowserPath(t)
	svc, token := uiV2AuthFixture(t, false)
	handler, requests := observeBoardRequests(t, svc, false)
	page := uiV2Browser(t, handler)
	page.extraHeaders(map[string]string{"Authorization": "Bearer " + token})
	page.open("/ui-v2/?filter=mine")
	page.check(`document.querySelector('[data-auth="signed-in"]').textContent === 'Signed in as pat' &&
		document.querySelector('#me').value === '' && !localStorage.getItem('metronome.me') &&
		document.querySelector('[data-key="overview:set-me"]') && !document.querySelector('.my-work article')`)
	page.focus("#me")
	page.typeText("lee")
	page.key("Enter")
	page.waitFor(`document.querySelector('.my-work [data-card="I2"]') && !document.querySelector('.my-work [data-card="I1"]')`)
	page.check(`document.querySelector('#me').value === 'lee' && localStorage.getItem('metronome.me') === 'lee'`)
	uiV2SetView(page, "/ui-v2/?filter=mine&item=I2")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites)
	checkAuthReads(t, requests, http.StatusOK, http.StatusOK)
}

func TestUIV2AnonymousReadOnly(t *testing.T) {
	uiV2BrowserPath(t)
	svc, _ := uiV2AuthFixture(t, true)
	handler, requests := observeBoardRequests(t, svc, false)
	page := uiV2Browser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	page.open("/ui-v2/?item=I1")
	page.waitFor(uiV2DialogOpen)
	page.check(noBoardWrites + ` && document.querySelector('[data-auth="anonymous"]').textContent === 'Anonymous · read-only' &&
		document.querySelector('[data-card="I1"]') && document.querySelector('[data-history] li')`)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
	reads := requests.apiReads()
	if len(reads) < 3 || reads[2] != (browserRequest{"/v1/events", http.StatusOK}) {
		t.Errorf("expected events after board, got %v", reads)
	}
}

func TestUIV2SignInRequired(t *testing.T) {
	uiV2BrowserPath(t)
	svc, _ := uiV2AuthFixture(t, false)
	handler, requests := observeBoardRequests(t, svc, false)
	page := uiV2Browser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized}, browserErrorEntry{"/v1/board", http.StatusUnauthorized})
	page.navigate("/ui-v2/")
	page.waitFor(`document.querySelector('[data-auth="sign-in-required"]')`)
	page.check(noBoardWrites + ` && document.querySelector('#updated') && !document.querySelector('[data-card]')`)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusUnauthorized)
	uiV2Refresh(page)
	time.Sleep(12 * time.Second)
	if reads := requests.apiReads(); len(reads) != 2 {
		t.Errorf("sign-in-required board continued polling: %v", reads)
	}
	t.Run("authentication off", func(t *testing.T) {
		eng, _ := uiV2Engine(t)
		uiV2RequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Work", Owner: "pat"}}))
		handler, requests := observeBoardRequests(t, api.Handler(eng), false)
		page := uiV2Browser(t, handler)
		page.open("/ui-v2/?item=I1")
		page.waitFor(uiV2DialogOpen)
		page.check(noBoardWrites + ` && !document.querySelector('[data-auth]')`)
		checkAuthReads(t, requests, http.StatusOK, http.StatusOK)
		requests.mu.Lock()
		defer requests.mu.Unlock()
		if requests.identity == nil || requests.identity.Authenticated {
			t.Error("expected whoami to report authentication off")
		}
	})
}
