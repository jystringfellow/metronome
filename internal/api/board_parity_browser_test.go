package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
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
const boardDialogOpen = `document.querySelector('[role="dialog"]') !== null`

func boardDialogSection(title string) string {
	return `Array.from(document.querySelectorAll('[role="dialog"] section')).find(section =>
		section.querySelector('h3')?.textContent === ` + strconv.Quote(title) + `)`
}

type browserRequest struct {
	Path   string
	Status int
}

type browserPost struct {
	browserRequest
	Key, Marker, Origin, Body, Pending string
	Authorization, Actor               bool
	// Session is the metronome-session cookie the POST carried, and Redirect the names of its
	// metronome-redirect-* cookies.
	Session  string
	Redirect []string
}

// browserCallback is one GET of the redirect sign-in callback, with the cookies it carried.
type browserCallback struct {
	Status            int
	Location, Session string
	Redirect          []string
}

type boardRequests struct {
	mu        sync.Mutex
	entries   []browserRequest
	identity  *api.Identity
	posts     []browserPost
	callbacks []browserCallback
}

func (requests *boardRequests) apiCallbacks() []browserCallback {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return append([]browserCallback(nil), requests.callbacks...)
}

// boardCookies returns the session cookie value and the redirect cookie names a request carried.
func boardCookies(r *http.Request) (session string, redirect []string) {
	for _, cookie := range r.Cookies() {
		switch {
		case strings.HasSuffix(cookie.Name, "metronome-session"):
			session = cookie.Value
		case strings.Contains(cookie.Name, "metronome-redirect-"):
			redirect = append(redirect, cookie.Name)
		}
	}
	return session, redirect
}

func (requests *boardRequests) apiReads() []browserRequest {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return append([]browserRequest(nil), requests.entries...)
}

func (requests *boardRequests) apiPosts() []browserPost {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return append([]browserPost(nil), requests.posts...)
}

var (
	boardActionPath   = regexp.MustCompile(`^/v1/(workstreams(/[^/]+/((collaborators|owners)/(add|remove)|access/(request|A[1-9][0-9]*/(approve|decline|withdraw))))?|items/[^/]+/(assign|unassign|plan/(approve|send-back))|slices/[^/]+/auto-merge/veto|flags/[^/]+/resolve|proposals/P[1-9][0-9]*/(confirm|decline))$`)
	boardProposalPath = regexp.MustCompile(`^/v1/proposals/P[1-9][0-9]*$`)
	boardAccessPath   = regexp.MustCompile(`^/v1/workstreams/[^/]+/access$`)
	boardPeoplePath   = regexp.MustCompile(`^/v1/workstreams/[^/]+/people/suggestions$`)
)

func TestBoardActionPathAutoMergeVeto(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{"/v1/workstreams", true},
		{"/v1/workstreams/team/collaborators/add", true},
		{"/v1/workstreams/team/collaborators/remove", true},
		{"/v1/workstreams/team/owners/add", true},
		{"/v1/workstreams/team/owners/remove", true},
		{"/v1/workstreams/team/owners", false},
		{"/v1/workstreams/team/people/suggestions", false},
		{"/v1/workstreams/team/collaborators/add/unknown", false},
		{"/v1/workstreams/team/access/request", true},
		{"/v1/workstreams/team/access/A1/approve", true},
		{"/v1/workstreams/team/access/A1/decline", true},
		{"/v1/workstreams/team/access/A1/withdraw", true},
		{"/v1/workstreams/team/access/A1/request", false},
		{"/v1/workstreams/team/access", false},
		{"/v1/slices/I1.1/auto-merge/veto", true},
		{"/v1/slices/I1.1/auto-merge/veto/clear", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			if got := boardActionPath.MatchString(test.path); got != test.want {
				t.Fatalf("boardActionPath.MatchString(%q) = %t, want %t", test.path, got, test.want)
			}
		})
	}
}

func observeBoardRequests(t *testing.T, handler http.Handler, sessionRequests ...bool) (http.Handler, *boardRequests) {
	t.Helper()
	requests := &boardRequests{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query := r.URL.Path, r.URL.Query()
		allowed := path == "/" || strings.HasPrefix(path, "/items/") || strings.HasPrefix(path, "/assets/") ||
			strings.HasPrefix(path, "/brand/") || path == "/favicon.svg" ||
			(path == "/v1/board" && r.URL.RawQuery == "archived=true") ||
			(path == "/v1/whoami" || path == "/v1/board" || path == "/v1/auth/config") && r.URL.RawQuery == "" ||
			len(sessionRequests) > 0 && sessionRequests[0] && r.URL.RawQuery == "" && (boardProposalPath.MatchString(path) || boardAccessPath.MatchString(path)) ||
			len(sessionRequests) > 0 && sessionRequests[0] && boardPeoplePath.MatchString(path) && len(query) == 1 && len(query["q"]) == 1 ||
			path == "/v1/events" && len(query) == 2 && len(query["after"]) == 1 && len(query["limit"]) == 1
		callback := len(sessionRequests) > 0 && sessionRequests[0] && path == sessionCallback && r.Method == http.MethodGet
		allowed = allowed || callback
		post := r.Method == http.MethodPost && len(sessionRequests) > 0 && sessionRequests[0] && r.URL.RawQuery == "" &&
			(path == sessionStart || path == sessionPoll || path == sessionSignOut || boardActionPath.MatchString(path))
		if !(allowed && r.Method == http.MethodGet) && !post {
			t.Errorf("unexpected board request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(path, "/v1/") {
			handler.ServeHTTP(w, r)
			return
		}
		var body []byte
		if post {
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read board POST: %v", err)
			}
			r.Body = io.NopCloser(strings.NewReader(string(body)))
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		requests.mu.Lock()
		entry := browserRequest{path, response.Code}
		session, redirect := boardCookies(r)
		if callback {
			requests.callbacks = append(requests.callbacks, browserCallback{Status: response.Code,
				Location: response.Header().Get("Location"), Session: session, Redirect: redirect})
		} else if post {
			var pending string
			for _, cookie := range r.Cookies() {
				if strings.HasSuffix(cookie.Name, "metronome-pending") {
					pending = cookie.Value
				}
			}
			requests.posts = append(requests.posts, browserPost{browserRequest: entry, Key: r.Header.Get(api.HeaderRequestID),
				Marker: r.Header.Get("X-Metronome-Board"), Origin: r.Header.Get("Origin"), Authorization: len(r.Header.Values("Authorization")) > 0,
				Actor: len(r.Header.Values(api.HeaderActor)) > 0, Body: string(body), Pending: pending, Session: session, Redirect: redirect})
		} else {
			requests.entries = append(requests.entries, entry)
		}
		if path == "/v1/whoami" {
			// identity is the last whoami's answer, so a refused whoami clears an earlier identity.
			requests.identity = nil
			if response.Code == http.StatusOK {
				var identity api.Identity
				if err := json.Unmarshal(response.Body.Bytes(), &identity); err != nil {
					t.Errorf("invalid whoami response: %v", err)
				} else {
					requests.identity = &identity
				}
			}
		}
		requests.mu.Unlock()
		for key, values := range response.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(response.Code)
		if response.Body.Len() > 0 {
			_, _ = w.Write(response.Body.Bytes())
		}
	}), requests
}

func checkAuthReads(t *testing.T, requests *boardRequests, status int, boardStatus int) {
	t.Helper()
	reads := requests.apiReads()
	want := []browserRequest{{"/v1/whoami", status}}
	if status == http.StatusUnauthorized {
		want = append(want, browserRequest{"/v1/auth/config", http.StatusOK})
	}
	want = append(want, browserRequest{"/v1/board", boardStatus})
	if len(reads) < len(want) || !reflect.DeepEqual(reads[:len(want)], want) {
		t.Fatalf("unexpected initial reads: %v", reads)
	}
	for _, read := range reads[len(want):] {
		if read.Path == "/v1/board" && read.Status == http.StatusNotModified && boardStatus == http.StatusOK {
			continue
		}
		if read.Path == "/v1/whoami" || read.Path == "/v1/auth/config" || read.Status != http.StatusOK {
			t.Errorf("unexpected later read: %v", read)
		}
	}
}

func boardSetView(page *boardBrowser, path string) {
	page.eval(`history.pushState(null, '', ` + strconv.Quote(path) + `); window.dispatchEvent(new PopStateEvent('popstate')); true`)
}

func boardRefresh(page *boardBrowser) {
	page.eval(`document.dispatchEvent(new Event('visibilitychange'))`)
}

func TestBoardPageViews(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	boardRequireResult(t)(eng.RaiseFlag(t.Context(), "sam", "", flow.Subject{Kind: flow.SubjectItem, ID: "I36"}, flow.AskAnswer, "Confirm scope", "sam"))
	handler, _ := observeBoardRequests(t, api.Handler(eng))
	page := openBoardBrowser(t, handler)
	page.open("/")
	page.eval(`localStorage.setItem('metronome.me', 'sam, Lee'); localStorage.setItem('metronome.favorites', '["team"]'); true`)
	page.open("/")
	page.click(`[data-key="attention:toggle"]`)
	page.waitFor(`document.querySelector('#attention ul')`)
	page.check(`document.querySelectorAll('#workstreams .finder-link').length === 5 &&
		document.querySelector('#me').value === 'sam, Lee' &&
		document.querySelectorAll('.overview-card .last-activity time').length === 5 &&
		new Set([...document.querySelectorAll('#attention a[data-key^="attention:flag:"]')].map(link => new URL(link.href).searchParams.get('workstream'))).size > 1 &&
		[...document.querySelectorAll('#attention a')].some(link => link.textContent.includes('stale lease') && link.href.includes('workstream=team'))`)
	page.open("/items/I1?workstream=example")
	page.waitFor(boardDialogOpen)
	page.check(`document.querySelector('[role="dialog"]').textContent.includes('Which format?')`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.click(`[data-key="attention:toggle"]`)
	page.waitFor(`document.querySelector('#attention ul')`)
	page.check(noBoardWrites + ` &&
		/lee · F\d+ needs an answer/.test(document.querySelector('#attention').textContent)`)
	boardSetView(page, "/items/I2?workstream=team")
	page.waitFor(`document.querySelector('#detail-title').textContent === 'No item I2 on this board'`)
	page.open("/items/I2?workstream=example")
	page.waitFor(`document.querySelector('[data-history]')?.innerText.includes('planner proposed 1 slices for ACME-2')`)
	page.open("/items/I2?workstream=team")
	page.waitFor(`document.querySelector('#detail-title')?.textContent === 'No item I2 on this board'`)
	page.open("/items/I999?workstream=example")
	page.waitFor(`document.querySelector('#detail-title')?.textContent === 'No item I999 on this board'`)
}

func TestBoardPage(t *testing.T) {
	boardBrowserPath(t)
	eng, storage, clock, answer, items := boardPageFixture(t)
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(boardPageHealth(t.Context(), clock))
	svc.Ready(eng, storage)
	handler, requests := observeBoardRequests(t, svc)
	page := openBoardBrowser(t, handler)
	page.viewport(1440, 900)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	before := eng.EventsAfter(0, 0)
	page.open("/")
	origin := string(page.eval(`performance.timeOrigin`))
	page.check(`document.querySelector('[data-auth="anonymous"]') && document.querySelectorAll('#workstreams .finder-link').length === 5 &&
		!document.querySelector('main').innerText.includes('item_added') &&
		document.querySelector('[data-key="ws:team"]').getAttribute('aria-describedby') === 'finder-health-team' &&
		document.querySelector('#finder-health-team .dot[data-tone="danger"][aria-hidden="true"]') &&
		document.querySelector('#finder-health-default .dot[data-tone="ok"]') && !document.querySelector('#finder-health-example') &&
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
		document.querySelectorAll('.overview-card').length === 1 && document.querySelector('.overview-card').dataset.workstream === 'team' &&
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
		document.querySelector('.loop-health').textContent.includes('Failing · intake failing for') &&
		document.querySelector('main').innerText.includes('Loop health since') &&
		document.querySelector('[data-empty="ready"]').textContent.startsWith('Ready is empty because intake has been failing') &&
		document.querySelector('.loop-health').textContent.includes('Stopped · dispatch laptop stopped') &&
		document.querySelector('.loop-health').textContent.includes('Not run yet · publish board has not run yet') &&
		!document.querySelector('.loop-health b') && document.querySelector('#card-slice-I36\\.1').textContent.includes('Stale lease')`)
	page.key("/")
	page.eval(`document.querySelector('#search').select()`)
	page.typeText("nonsense")
	page.waitFor(`document.querySelector('#workstreams').textContent.includes('No workstream matches')`)
	page.eval(`document.querySelector('#search').select()`)
	page.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8}, true)
	boardSetView(page, "/?workstream=example")
	page.waitFor(`document.querySelector('[data-stage="ready"]').getAttribute('aria-label') === 'Ready: 30 of 35 used'`)
	page.check(`Array.from(document.querySelectorAll('[data-stage] h2')).map(node => node.textContent).join(',') === 'Ready,Plan,Execute,Review,Release' &&
		document.querySelector('[data-stage="ready"]').innerText.includes('30/35') &&
		document.querySelector('[data-stage="execute"]').innerText.includes('1/5') &&
		document.querySelector('[data-empty="plan"]').textContent.includes('plan start') &&
		document.querySelector('[data-empty="release"]').textContent.includes('PRs merge') &&
		!document.querySelector('#lanes').innerText.includes('Team-only') &&
		['ACME-1', 'Report', 'Owner: pat', 'assigned to platform<example> by pat@example.com', 'claimed by laptop', 'left', '0/1 slices merged']
			.every(text => document.getElementById('card-slice-I1.1').closest('article').innerText.includes(text)) &&
		['Ready to merge', 'for @merger'].every(text => document.getElementById('card-slice-I2.1').closest('article').innerText.includes(text)) &&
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
	page.waitFor(`location.pathname === '/items/I2' && document.querySelector('[data-history]')`)
	page.check(noBoardWrites + ` && document.activeElement.dataset.key === 'detail:close' && document.title.includes('ACME-2') &&
		['I2.1', 'approved', 'acme/app', 'Checks passed', 'Merge acme/app#7']
			.every(text => document.querySelector('[role="dialog"]').textContent.includes(text)) &&
		document.querySelector('[role="dialog"]').textContent.includes('merger is responsible') && !document.querySelector('[role="dialog"] code') &&
		(() => { const rows = [...document.querySelectorAll('[data-history] li')].map(node => node.innerText);
			const opened = rows.findIndex(text => text.includes('pat recorded PR acme/app#7 for I2.1'));
			return opened >= 0 && opened < rows.findIndex(text => text.includes('pat added ACME-2'));
		})()`)
	const dialogTabStops = `[...document.querySelector('[role="dialog"]').querySelectorAll('a[href], button:not([disabled]), [tabindex]')]
		.filter(node => node.tabIndex >= 0 && node.getClientRects().length && getComputedStyle(node).visibility === 'visible' &&
			!node.matches('[data-testid^="sentinel"]'))`
	page.check(`(` + dialogTabStops + `)[0]?.dataset.key === 'detail:close'`)
	page.key("Shift+Tab")
	page.waitFor(`document.activeElement === (` + dialogTabStops + `).at(-1) &&
		document.activeElement.dataset.key !== 'detail:close' && document.activeElement.closest('[role="dialog"]')`)
	page.key("Tab")
	page.waitFor(`document.activeElement.dataset.key === 'detail:close'`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]') && document.activeElement.id === 'card-slice-I2.1'`)
	for _, step := range []struct{ path, command, reason, stage, fraction string }{
		{"/items/I1?workstream=example", `metronome answer ` + answer + ` "ANSWER"`, "Waiting for lee", "", ""},
		{"/items/I37?workstream=team", "metronome plan approve I37", "Plan awaiting", "", ""},
		{"/items/I40?workstream=default", "", "Waiting for GitHub PR adoption: acme/app#33.", "", ""},
		{"/items/I39?workstream=default", "metronome plan start --workstream default I39", "Start planning this item; its PRs are merged or closed (earlier work).", "", ""},
		{"/items/I41?workstream=saturated", "", "Waiting for capacity: Execute (0/0).", "execute", "0/0"},
		{"/items/I44?workstream=capacity", "", "Waiting for capacity: Review (1/1).", "review", "1/1"},
		{"/items/I42?workstream=saturated", "", "Waiting for Plan capacity (0/0).", "plan", "0/0"},
		{"/items/I43?workstream=capacity", "metronome next --runner NAME --slice I43.2", "Claim the next available slice.", "", ""},
		{"/items/I4?workstream=example", "metronome plan start --workstream example I4", "Start planning this item.", "", ""},
	} {
		boardSetView(page, step.path)
		page.waitFor(boardDialogSection("Next step") + `?.textContent.includes(` + strconv.Quote(step.reason) + `) &&
			(` + boardDialogSection("Next step") + `?.querySelector('code')?.textContent ?? '') === ` + strconv.Quote(step.command))
		if step.command == "" {
			page.check(`!document.querySelector('[role="dialog"] code')`)
		}
		if step.path == "/items/I39?workstream=default" {
			page.check(`!` + boardDialogSection("Next step") + `?.textContent.includes('Waiting for GitHub PR adoption')`)
		}
		if step.stage != "" {
			page.check(`document.querySelector('[data-stage="` + step.stage + `"]').innerText.includes(` + strconv.Quote(step.fraction) + `)`)
		}
		if step.path == "/items/I37?workstream=team" {
			page.check(`(() => {
				const attribution = 'proposed by runner laptop, launched by pat';
				const proposal = [...document.querySelectorAll('[role="dialog"] section h3')].find(heading => heading.textContent === 'Proposed plan');
				return document.title.includes('Proposed <example>') && !document.querySelector('example') &&
					document.querySelector('[data-card="I37"]').closest('article').innerText.includes(attribution) &&
					proposal?.closest('section').innerText.includes(attribution) &&
					document.querySelector('[data-history]').innerText.includes(attribution);
			})()`)
		}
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
	boardSetView(page, "/?workstream=example&label=business")
	page.waitFor(`document.querySelector('[data-stage="ready"]').innerText.includes('Showing 1 of 33') &&
		document.querySelector('[data-stage="ready"]').innerText.includes('30/35') && !document.querySelector('[data-card="I4"]')`)
	boardSetView(page, "/?workstream=nope")
	page.waitFor(`document.querySelector('#lanes').textContent.includes('No workstream named nope')`)
	boardSetView(page, "/")
	page.click(`#workstreams [aria-label="Favorite team"]`)
	page.waitFor(`localStorage.getItem('metronome.favorites') === '["team"]'`)
	page.check(`[...document.querySelectorAll('[aria-label="Favorite team"]')].every(button => button.getAttribute('aria-pressed') === 'true')`)
	page.click(`[data-key="tab:favorites"]`)
	page.waitFor(`location.search === '?filter=favorites' && document.querySelector('.overview-card')?.dataset.workstream === 'team'`)
	page.click(`.overview-card [aria-label="Favorite team"]`)
	page.waitFor(`document.querySelector('#lanes').innerText.includes('No favorites yet')`)
	page.click(`[data-key="tab:mine"]`)
	page.waitFor(`document.querySelector('[data-key="overview:set-me"]')`)
	page.check(`document.querySelector('[data-key="overview:set-me"]').textContent.includes('Set who you are') && document.activeElement.id !== 'me'`)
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
		if identity.name == "merger" {
			page.check(`document.querySelector('.overview-card[data-workstream="example"]').innerText.includes('1 mine')`)
		}
	}
	boardSetView(page, "/?workstream=example&filter=mine")
	page.waitFor(`document.querySelector('[data-id="I1.1"]') && document.querySelector('[data-id="I2.1"]') && !document.querySelector('[data-id="I3"]') &&
		document.querySelector('[data-stage="execute"]').innerText.includes('1/5')`)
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
		checkBoardContrast(page, scheme)
	}
	if !reflect.DeepEqual(before, eng.EventsAfter(0, 0)) {
		t.Fatal("page reads changed the event log")
	}
	boardSetView(page, "/?workstream=example")
	ok := boardRequireResult(t)
	items[2].Labels = []string{" Report "}
	ok(eng.IntakeBacklog(t.Context(), "pat", "", "example", items))
	ok(eng.Unassign(t.Context(), "sam@example.com", "", "I1"))
	ok(eng.Assign(t.Context(), "pat@example.com", "", "I3", "platform<example>"))
	ok(eng.SetOwner(t.Context(), "pat", "", "I3", "lee"))
	countBoardReads := func() int {
		count := 0
		for _, read := range requests.apiReads() {
			if read.Path == "/v1/board" {
				count++
			}
		}
		return count
	}
	boardReads := countBoardReads()
	page.click(`[data-key="events:toggle"]`)
	boardRefresh(page)
	page.waitFor(`document.querySelector('[data-id="I3"]')?.textContent.includes('Owner: lee (was pat)') &&
		document.querySelector('[data-id="I3"]').closest('article').classList.contains('changed') &&
		document.querySelector('[data-id="I3"]').textContent.includes('assigned to platform<example> by pat@example.com') &&
		document.querySelector('[data-key="label:report"]') &&
		document.querySelector('[role="status"]').textContent.includes('changes since') &&
		!document.getElementById('card-slice-I1.1').closest('article').innerText.includes('assigned to') &&
		document.querySelector('#events').textContent.includes('pat@example.com assigned ACME-3') &&
		document.querySelector('#events').textContent.includes('sam@example.com unassigned ACME-1') &&
		document.querySelector('#events').textContent.includes('pat changed the owner of ACME-3')`)
	page.check(`performance.timeOrigin === ` + origin + ` && performance.getEntriesByType('resource').every(entry => new URL(entry.name).origin === location.origin)`)
	if got := countBoardReads(); got <= boardReads {
		t.Errorf("refresh did not fetch /v1/board: %d -> %d reads", boardReads, got)
	}
	after := eng.EventsAfter(0, 0)
	if len(after) != len(before)+4 || !reflect.DeepEqual(before, after[:len(before)]) ||
		after[len(before)].Type != flow.EvItemUpdated || after[len(before)+1].Type != flow.EvItemUnassigned ||
		after[len(before)+2].Type != flow.EvItemAssigned || after[len(before)+3].Type != flow.EvItemOwnerChanged {
		t.Error("unexpected events during page refresh")
	}
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
}

func checkBoardContrast(page *boardBrowser, scheme string) {
	page.waitFor(boardContrastScript(scheme, `.card-ref, [data-tone], #workstreams a[href], #finder-health-team`,
		`nodes.some(node => node.classList.contains('dot'))`))
}

func checkBoardToneContrast(page *boardBrowser, scheme string) {
	page.waitFor(boardContrastScript(scheme, `.card-ref, [data-tone], #workstreams a[href], main a[href]`,
		`['info', 'ok', 'warn', 'danger'].every(tone => nodes.some(node =>
			node.matches('[data-tone]:not(.dot):not([data-capacity])') && node.dataset.tone === tone))`))
}

func boardContrastScript(scheme, selector, require string) string {
	return `(() => {
		const luminance = color => color.match(/[\d.]+/g).slice(0, 3).map(part => Number(part) / 255)
			.map(part => part <= .04045 ? part / 12.92 : ((part + .055) / 1.055) ** 2.4)
			.reduce((sum, part, index) => sum + part * [.2126, .7152, .0722][index], 0);
		const style = getComputedStyle;
		const nodes = [...document.querySelectorAll(` + strconv.Quote(selector) + `)]
			.filter(node => node.getClientRects().length && style(node).visibility === 'visible');
		return (luminance(style(document.body).backgroundColor) < .2) === ` + strconv.FormatBool(scheme == "dark") + ` &&
			(` + require + `) && nodes.every(node => {
				const dot = node.classList.contains('dot');
				let bg = dot ? node.parentElement : node;
				while (style(bg).backgroundColor === 'rgba(0, 0, 0, 0)') bg = bg.parentElement;
				const a = luminance(dot ? style(node).backgroundColor : style(node).color);
				const b = luminance(style(bg).backgroundColor);
				return (Math.max(a, b) + .05) / (Math.min(a, b) + .05) >= (dot ? 3 : 4.5);
			});
	})()`
}

func TestBoardPageOwnerHandoff(t *testing.T) {
	boardBrowserPath(t)
	ctx := t.Context()
	cfg := flow.DefaultConfig()
	cfg.IntakeActors = []string{"intake"}
	eng, err := flow.NewEngine(ctx, cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}
	ok(eng.IntakeBacklog(ctx, "intake", "", "default", items))
	ok(eng.RaiseFlag(ctx, "runner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""))
	page := openBoardBrowser(t, api.Handler(eng))
	page.viewport(1440, 900)
	page.open("/items/I1?workstream=default")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Owner: pat') &&
		document.querySelector('[role="dialog"]')?.textContent.includes('F1 · pat · answer · I1') &&
		document.querySelector('[role="dialog"]')?.textContent.includes('Which format?')`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.click(`[data-key="events:toggle"]`)
	page.click(`[data-card="I1"]`)
	ok(eng.SetOwner(ctx, "pat", "", "I1", "lee"))
	items[0].Owner = "lee"
	ok(eng.IntakeBacklog(ctx, "intake", "", "default", items))
	items[0].Owner = "sam"
	ok(eng.IntakeBacklog(ctx, "intake", "", "default", items))
	boardRefresh(page)
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Owner: sam (was lee)') &&
		document.querySelector('#events').innerText.includes('from lee to sam')`)
	page.waitFor(`document.querySelector('#columns [data-card="I1"]')?.textContent.includes('Owner: sam (was lee)') &&
		document.querySelector('[role="dialog"]')?.textContent.includes('F1 · sam · answer · I1') &&
		['pat changed the owner of ACME-1 “Export” from pat to lee; moved 1 ask',
		 'the source now names lee as owner of ACME-1 “Export”',
		 'the source changed the owner of ACME-1 “Export” from lee to sam; moved 1 ask']
		.every(text => document.querySelector('#events').innerText.includes(text) &&
			document.querySelector('[data-history]').textContent.includes(text))`)
	page.open("/?workstream=default&filter=mine")
	setIdentity := func(identity string) {
		t.Helper()
		page.focus("#me")
		page.eval(`document.getElementById('me').select()`)
		page.typeText(identity)
		page.key("Enter")
		page.check(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity))
	}
	setIdentity("pat")
	page.waitFor(`!document.querySelector('[data-card="I1"]')`)
	setIdentity("sam")
	page.waitFor(`document.querySelector('#columns [data-card="I1"]')?.textContent.includes('Owner: sam (was lee)')`)
}

func TestBoardPageItemDetails(t *testing.T) {
	boardBrowserPath(t)
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	const details = "Problem:\n- first\n- second\n\n```\ncode\n```"
	boardRequireResult(t)(eng.IntakeBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", Details: details},
	}))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=default")
	const card = `[data-key="item:I1:title"]`
	page.waitFor(`document.querySelector(` + strconv.Quote(card) + `)`)
	page.click(card)
	page.waitFor(boardDialogSection("Details") + `?.querySelector('p')?.innerText === ` + strconv.Quote(details))
}

func TestBoardPageRefreshedSinceSendBack(t *testing.T) {
	boardBrowserPath(t)
	storage := store.NewMemory()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", Intent: "Original"}}
	ok(eng.IntakeBacklog(ctx, "pat", "", "default", items))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ProposePlan(ctx, "sam", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "pat"))
	ok(eng.SendBackPlan(ctx, "pat", "", "I1", "More detail"))
	items[0].Intent = "Updated"
	ok(eng.IntakeBacklog(ctx, "pat", "", "default", items))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=default")
	const card = `[data-key="item:I1:title"]`
	page.waitFor(`document.querySelector(` + strconv.Quote(card) + `)?.textContent.includes('Refreshed since send-back')`)
	page.click(card)
	page.waitFor(boardDialogSection("Send-back") + `?.textContent.includes('More detail') && ` + boardDialogSection("Send-back") + `?.textContent.includes('Refreshed since send-back')`)
}

func TestBoardPagePlanGate(t *testing.T) {
	boardBrowserPath(t)
	handler, _ := observeBoardRequests(t, api.Handler(planGateFixture(t)))
	page := openBoardBrowser(t, handler)
	page.open("/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[data-history]')`)
	page.check(noBoardWrites + ` && document.querySelector('main').innerText.includes('Plan gate: a person approves tier 2 and above') &&
		` + boardDialogSection("Plan approval") + `?.querySelector('code')?.textContent.includes('plan send-back I1') &&
		document.querySelector('[role="dialog"]').textContent.includes('Claim the next available slice.') &&
		Array.from(document.querySelectorAll('[data-history] li')).filter(row =>
			row.innerText.includes("approved automatically by the workstream's plan gate") && !row.innerText.includes('answered') && !row.innerText.includes('asked')).length === 2`)
	boardSetView(page, "/items/I2?workstream=example")
	page.waitFor(`document.querySelector('[data-history]')?.innerText.includes('metronome approved the plan for ACME-2') &&
		!document.querySelector('[data-history]').innerText.includes('approved automatically')`)
	boardSetView(page, "/")
	page.waitFor(`document.querySelector('.overview-card[data-workstream="example"]')?.innerText.includes('Plan gate: a person approves tier 2 and above')`)
}

func TestBoardPagePlanGatePR(t *testing.T) {
	boardBrowserPath(t)
	for _, kind := range []string{"opened", "adopted only"} {
		t.Run(kind, func(t *testing.T) {
			handler := api.Handler(planGatePRFixture(t))
			fixture := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if kind != "adopted only" || r.URL.Path != "/v1/board" {
					handler.ServeHTTP(w, r)
					return
				}
				request := r.Clone(r.Context())
				request.Header.Set("Accept-Encoding", "identity")
				request.Header.Del("If-None-Match")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				var board api.Board
				if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
					t.Error(err)
					http.Error(w, "invalid board fixture", http.StatusInternalServerError)
					return
				}
				for index := range board.Slices {
					slice := &board.Slices[index]
					if slice.ID == "I1.1" {
						slice.Adopted = &flow.AdoptedPR{Repo: slice.PR.Repo, Number: slice.PR.Number}
						slice.PR = nil
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(board)
			})
			observed, _ := observeBoardRequests(t, fixture)
			page := openBoardBrowser(t, observed)
			page.open("/items/I1?workstream=example")
			if kind == "opened" {
				page.waitFor(`document.querySelector('[role="dialog"] a[href="https://github.com/acme/app/pull/12"]')`)
			}
			page.waitFor(boardDialogSection("Asks") + `?.textContent.includes('pat · verify · I1')`)
			page.check(noBoardWrites + ` && ` + boardDialogSection("Plan approval") + `?.textContent.includes('Approved automatically') &&
				` + boardDialogSection("Asks") + `?.textContent.includes('Answer to acknowledge') &&
				` + boardDialogSection("Asks") + `?.textContent.includes('Answer: CSV') &&
				` + boardDialogSection("Decisions") + `?.textContent.includes('Answered by metronome') &&
				!document.querySelector('[role="dialog"]').textContent.includes('metronome plan send-back I1')`)
		})
	}
}

func TestBoardPagePlanSendBack(t *testing.T) {
	boardBrowserPath(t)
	ctx := t.Context()
	cfg := operatedConfig()
	start := time.Now().Add(-cfg.StallTimeout - time.Minute)
	var elapsed atomic.Int64
	events := store.NewMemory()
	eng, err := flow.NewEngine(ctx, cfg, events, func() time.Time {
		return start.Add(time.Duration(elapsed.Load()))
	})
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	tier := 2
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Pending proposal", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Backlog proposal", Owner: "pat", PredictedTier: &tier,
			Slices: []flow.SliceSpec{{Title: "Original slice", Repo: "acme/app"}}},
		{Ref: "ACME-3", Title: "Claimed after approval", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-4", Title: "PR after approval", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-5", Title: "Started proposal", Owner: "pat", PredictedTier: &tier, Started: "Active",
			Slices: []flow.SliceSpec{{Title: "Original slice", Repo: "acme/app"}}},
	}))
	specs := []flow.SliceSpec{{Title: "Proposed slice", Repo: "acme/app"}}
	for _, item := range []string{"I1", "I2", "I3", "I4", "I5"} {
		ok(eng.StartPlan(ctx, "pat", "", "default", item))
		if item == "I1" || item == "I2" || item == "I5" {
			ok(eng.ProposePlan(ctx, "pat", "", item, specs, "lee"))
		} else {
			ok(eng.ProposePlan(ctx, "pat", "", item, specs, "sam"))
			ok(eng.ApprovePlan(ctx, "sam", "", item, nil))
		}
	}
	ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "lee"))
	var answer string
	eng.View(func(state *flow.State) {
		for _, flag := range state.Inbox("lee") {
			if flag.Subject.ID == "I1" && flag.Ask == flow.AskAnswer {
				answer = flag.ID
			}
		}
	})
	if answer == "" {
		t.Fatal("missing answer ask for I1")
	}

	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Ready(eng, events)
	page := openBoardBrowser(t, svc)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	proposal := boardDialogSection("Proposed plan")
	approval := boardDialogSection("Plan approval")
	page.open("/items/I1?workstream=default")
	page.waitFor(proposal + `?.querySelectorAll('code').length === 2`)
	page.check(noBoardWrites + ` && Array.from(` + proposal + `.querySelectorAll('code'), node => node.textContent).join('\n') ===
		'metronome plan approve I1\nmetronome plan send-back I1 --reason TEXT' &&
		` + boardDialogSection("Next step") + `?.querySelector('pre code')?.textContent === ` + strconv.Quote(`metronome answer `+answer+` "ANSWER"`))
	ok(eng.SendBackPlan(ctx, "lee", "", "I1", "Too broad"))
	boardRefresh(page)
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('lee declined the plan for ACME-1 “Pending proposal”: “Too broad”')`)

	boardSetView(page, "/items/I2?workstream=default")
	page.waitFor(`document.querySelector('#detail-title')?.textContent === 'ACME-2 Backlog proposal' &&
		` + proposal + `?.textContent.includes('awaiting lee')`)
	page.check(noBoardWrites + ` && !` + proposal + `.querySelector('code')`)

	boardSetView(page, "/items/I5?workstream=default")
	page.waitFor(`document.querySelector('#detail-title')?.textContent === 'ACME-5 Started proposal' &&
		` + proposal + `?.querySelectorAll('code').length === 2`)
	page.check(noBoardWrites + ` && Array.from(` + proposal + `.querySelectorAll('code'), node => node.textContent).join('\n') ===
		'metronome plan approve I5\nmetronome plan send-back I5 --reason TEXT'`)

	checkWithdrawal := func(item string) {
		t.Helper()
		boardSetView(page, "/items/"+item+"?workstream=default")
		page.waitFor(approval + `?.querySelector('code')?.textContent === ` + strconv.Quote("metronome plan send-back "+item+" --reason TEXT"))
		page.check(noBoardWrites + ` && ` + approval + `.textContent.includes('Approved by sam.')`)
	}
	checkWithdrawal("I3")
	ok(eng.Claim(ctx, "pat", "", "laptop", "default", "I3.1"))
	ok(eng.ReleaseRun(ctx, "pat", "", "R1"))
	elapsed.Store(int64(cfg.StallTimeout + time.Second))
	ok(eng.Tick(ctx))
	eng.View(func(state *flow.State) {
		item, slice := state.Items["I3"], state.Slices["I3.1"]
		if item.Status != flow.ItemExecuting || slice.Status != flow.SliceQueued || slice.LastRunID == "" || slice.PR != nil || slice.Adopted != nil {
			t.Fatalf("expected an executing item with a formerly claimed, queued slice and no PR; item status = %s, slice = %+v", item.Status, slice)
		}
	})
	boardRefresh(page)
	page.waitFor(boardDialogSection("Slices") + `?.querySelector('li p')?.textContent === 'queued' &&
		` + boardDialogSection("Slices") + `?.textContent.includes('Last run: R1')`)
	page.check(approval + `?.textContent.includes('Approved by sam.') && !` + approval + `.querySelector('code')`)

	checkWithdrawal("I4")
	ok(eng.PROpened(ctx, "pat", "", "I4.1", "acme/app", 7, "abcdef0"))
	boardRefresh(page)
	page.waitFor(approval + `?.textContent.includes('Approved by sam.') && !` + approval + `.querySelector('code')`)
}

func TestBoardPageRunnerHandoff(t *testing.T) {
	boardBrowserPath(t)
	eng, events := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat"},
		{Ref: "ACME-2", Title: "Import", Owner: "pat"},
	}))
	ok(eng.HandOff(ctx, "pat", "", "laptop", "cloud", "", "pushed branch feat/x", false))
	ok(eng.TakeBack(ctx, "pat", "", "H1"))
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Ready(eng, events)
	page := openBoardBrowser(t, svc)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	assertHistory := func(item string) {
		t.Helper()
		page.waitFor(`(() => {
			const history = document.querySelector('[data-history]')?.textContent;
			return history?.includes(` + strconv.Quote("pat handed off "+item+" to runner cloud as H1") + `) &&
				history?.includes(` + strconv.Quote("pat took back handoff H1 for "+item) + `);
		})()`)
	}
	page.open("/items/I1?workstream=default")
	assertHistory("ACME-1 “Export”")
	boardSetView(page, "/items/I2?workstream=default")
	assertHistory("ACME-2 “Import”")
}

func TestBoardPageMergeHandoff(t *testing.T) {
	boardBrowserPath(t)
	eng := mergeHandoffFixture(t)
	ok := boardRequireResult(t)
	handler, _ := observeBoardRequests(t, api.Handler(eng))
	page := openBoardBrowser(t, handler)
	page.open("/?filter=mine")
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
		[...document.querySelectorAll('.my-work article [data-tone="ok"]')].filter(chip => chip.textContent === 'Ready to merge').length === 2`)
	boardSetView(page, "/?workstream=default&filter=mine")
	page.waitFor(`document.getElementById('card-slice-I1.1')`)
	page.click(`[data-key="attention:toggle"]`)
	page.waitFor(`document.querySelector('#attention ul')`)
	page.check(`['I1.1', 'I1.2'].every(id => document.getElementById('card-slice-' + id).innerText.includes('Ready to merge')) &&
		['merger · I1.1 ready to merge acme/app#7', 'merger · I1.2 ready to merge acme/app#8']
			.every(text => document.querySelector('#attention').innerText.includes(text))`)
	page.focus(`#card-slice-I1\.1`)
	page.key("Enter")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites + ` && ['Ready to merge', 'for @merger', 'Merge acme/app#7', 'merger is responsible']
			.every(text => document.querySelector('[role="dialog"]').textContent.includes(text)) &&
		document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/7' &&
		!document.querySelector('[role="dialog"] code')`)
	for _, change := range []struct {
		slice, head, reason string
		number              int
	}{{"I1.1", "export-1", "PR closed without merging", 7}, {"I1.2", "export-2", "no longer ready: behind its base", 8}} {
		ok(eng.MergeReadiness(t.Context(), "github", "", change.slice, "acme/app", change.number, change.head, "", false, change.reason))
		boardRefresh(page)
		page.waitFor(`document.querySelector('[data-history]')?.innerText.includes(` + strconv.Quote(change.slice+" merge ask closed: "+change.reason) + `)`)
		page.check(`!document.querySelector('#attention').innerText.includes(` + strconv.Quote("ready to merge acme/app#"+strconv.Itoa(change.number)) + `)`)
		if change.number == 7 {
			page.check(`document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/8' &&
				document.getElementById('card-slice-I1.1') && !document.getElementById('card-slice-I1.1').closest('article').textContent.includes('Ready to merge')`)
		}
	}
	page.check(`!document.querySelector('[role="dialog"]').textContent.includes('Ready to merge') &&
		!document.querySelector('[role="dialog"]').textContent.includes('merger is responsible')`)
}

func TestBoardPageHumanReviewAsk(t *testing.T) {
	boardBrowserPath(t)
	eng, req := humanReviewFixture(t)
	ok := boardRequireResult(t)
	ok(eng.HumanReviewNeeded(t.Context(), "github", humanReviewKey(req), flow.HumanReviewRaise{
		SliceID: req.SliceID, Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA, URL: req.URL, Reviewers: req.Reviewers,
	}))
	handler, _ := observeBoardRequests(t, api.Handler(eng))
	page := openBoardBrowser(t, handler)
	page.open("/?workstream=default")
	page.waitFor(`document.querySelector('#attention')?.innerText.includes('pat · I1.1 ready for human review acme/app#7')`)
	page.focus(`#card-slice-I1\.1`)
	page.key("Enter")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites + ` && document.querySelector('[role="dialog"]').textContent.includes('Review acme/app#7 on GitHub · pat') &&
		document.querySelector('[data-key="detail:next:pr"]').href === 'https://example.com/acme/app/pull/7' &&
		!document.querySelector('[role="dialog"]').textContent.includes('metronome answer')`)
	ok(eng.PROpened(t.Context(), "github", "new-head", req.SliceID, req.Repo, req.Number, "head-b"))
	boardRefresh(page)
	page.waitFor(`document.querySelector('[data-history]')?.innerText.includes('I1.1 review ask closed: PR head changed')`)
}

func TestBoardPageReplyAsk(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, true)
	eng, page, ctx := fixture.eng, fixture.page, t.Context()
	ok := boardRequireResult(t)
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "example"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "example/app", 7, "head-a"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head-a", true))
	target := flow.ReviewHoldTarget{SliceID: "I1.1", Repo: "example/app", Number: 7, Head: "head-a"}
	ok(eng.RecordReviewHold(ctx, "github", "", flow.RecordReviewHoldRequest{ReviewHoldTarget: target,
		ActivityHead: target.Head, Kind: flow.ReviewHoldThreads, Reason: flow.ReviewThreadsReason,
		Threads: []flow.HeldThread{{ID: "T1", URL: "https://example.com/example/app/pull/7#comment-1"}}}))
	fixture.offset.Add(int64(30 * time.Minute))
	target.Gen++
	ask := flow.HoldAskRequest{ReviewHoldTarget: target}
	ok(eng.HoldAskNeeded(ctx, "github", ask.RequestID(), ask))
	ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	var reply, answer string
	eng.View(func(state *flow.State) {
		for _, flag := range state.Inbox("pat") {
			switch flag.Ask {
			case flow.AskReply:
				reply = flag.ID
			case flow.AskAnswer:
				answer = flag.ID
			}
		}
	})
	if reply == "" || answer == "" {
		t.Fatal(reply, answer)
	}
	page.navigate("/?workstream=default")
	fixture.signIn()
	page.waitFor(`document.querySelector('#attention')?.innerText.includes('pat · I1.1 has unanswered review threads on example/app#7')`)
	fixture.item("I1", "answer:"+answer)
	page.check(`document.querySelector('[role="dialog"]').textContent.includes('https://example.com/example/app/pull/7#comment-1') && !` + actionButton("answer:"+reply) + ` && !` + actionButton("propose:"+reply))
}

func TestBoardPageThemed(t *testing.T) {
	boardBrowserPath(t)
	assets := themedBoardFixture(t)
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Brand(assets)
	svc.Ready(eng, st)
	handler, requests := observeBoardRequests(t, svc)
	page := openBoardBrowser(t, handler)
	page.media("light")
	page.open("/items/I999?workstream=default")
	page.waitFor(boardDialogOpen)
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

func TestBoardPageLoopHealthRefresh(t *testing.T) {
	boardBrowserPath(t)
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
	}))
	page := openBoardBrowser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized}, browserErrorEntry{"/v1/board", http.StatusInternalServerError})
	page.open("/?workstream=team")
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
		boardRefresh(page)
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
	}, {
		Name: "dispatch team/reserve", Kind: "dispatch", Workstream: "team", Target: "reserve", Stage: "execute", Every: time.Hour,
		Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Stopped(errors.New("runner needs a restart"))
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
	page.waitFor(`document.querySelector('[data-key="health:toggle"][aria-expanded="true"]') &&
		document.querySelectorAll('.loop-health li').length === 5 && document.querySelector('.loop-health').textContent.includes('Loop health since')`)
	const executeButton = `[data-stage="execute"] button[aria-label="Execute loop health"]`
	page.check(`document.querySelectorAll('` + executeButton + `').length === 1 &&
		document.querySelector('` + executeButton + ` .dot[data-tone="warn"]')`)
	page.click(executeButton)
	page.waitFor(`(() => {
		const rows = [...document.querySelectorAll('[role="dialog"] li')];
		return rows.length === 2 && rows.some(row => row.textContent.startsWith('Healthy · dispatch builder')) &&
			rows.some(row => row.textContent.startsWith('Stopped · dispatch reserve') && row.textContent.includes('runner needs a restart'));
	})()`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1}, true)
	page.eval(`document.activeElement?.blur(); true`)
	page.waitFor(`!document.querySelector('[role="tooltip"]')`)

	const pollButton = `[data-stage="review"] button[aria-label="Review loop health"]`
	var point struct{ X, Y float64 }
	page.decode(page.eval(`(() => {
		const node = document.querySelector(`+strconv.Quote(pollButton)+`);
		node.scrollIntoView({block: 'center', inline: 'center'});
		const rect = node.getBoundingClientRect();
		return {x: rect.x + rect.width / 2, y: rect.y + rect.height / 2};
	})()`), &point)
	page.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, true)
	page.waitFor(`[...document.querySelectorAll('[role="tooltip"]')].some(tip => tip.textContent.includes('Failing: GitHub polling'))`)
	page.click(pollButton)
	page.waitFor(`(() => {
		const dialog = document.querySelector('[role="dialog"]');
		return dialog?.textContent.includes('exit 1 <b>bold</b>') && dialog.querySelectorAll('li').length === 1 && !dialog.querySelector('b');
	})()`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)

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
	boardSetView(page, "/?workstream=default&label=other")
	page.waitFor(`document.querySelector('[data-stage=ready]').textContent.includes('No matching cards in Ready.') &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy'`)
	page.check(`document.querySelector('[data-stage="review"] button[aria-label="Review loop health"]') &&
		document.querySelectorAll('#columns button[aria-haspopup="dialog"]').length === 1 &&
		!document.querySelector('[data-stage="execute"] button[aria-label="Execute loop health"]') &&
		!document.querySelector('[data-stage="release"] button[aria-label="Release loop health"]') &&
		document.querySelector('[data-key="health:toggle"][aria-expanded="false"]')`)
	const pill = `[data-key="health:toggle"]`
	failPoll := func(message string) {
		t.Helper()
		poll.Round = func(context.Context) error { return errors.New(message) }
		supervise.Run(ctx, []supervise.Loop{poll}, options)
		refresh(`document.querySelector('[data-empty="review"]').textContent.includes(` + strconv.Quote(message) + `)`)
	}
	failPoll("first unhealthy poll")
	page.waitFor(`document.querySelector('[data-key="health:toggle"][aria-expanded="true"]') &&
		document.querySelectorAll('.loop-health li').length === 1 && document.querySelector('.loop-health').textContent.includes('GitHub polling')`)
	page.click(pill)
	failPoll("still unhealthy")
	page.check(`document.querySelector('[data-key="health:toggle"][aria-expanded="false"]') && !document.querySelector('.loop-health')`)
	poll.Round = func(context.Context) error { return nil }
	supervise.Run(ctx, []supervise.Loop{poll}, options)
	refresh(`document.querySelector('[data-empty="review"]').textContent.startsWith('Nothing in review.')`)
	page.check(`document.querySelector('[data-key="health:toggle"][aria-expanded="false"]')`)
	failPoll("later unhealthy poll")
	page.waitFor(`document.querySelector('[data-key="health:toggle"][aria-expanded="true"]') &&
		document.querySelector('.loop-health').textContent.includes('later unhealthy poll')`)
	boardSetView(page, "/?workstream=default&filter=mine")
	page.waitFor(`document.querySelector('[data-stage=ready]').textContent.includes('No matching cards in Ready.')`)
	boardSetView(page, "/items/I1?workstream=default")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites + ` && performance.timeOrigin === ` + origin)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
	failBoard.Store(true)
	boardRefresh(page)
	page.waitFor(`document.querySelector('#live').textContent === 'Retrying'`)
	boardRefresh(page)
	page.waitFor(`document.querySelector('#live').textContent === 'Live'`)
	if got := eng.LastSeq(); got != before {
		t.Fatalf("loop health wrote events: sequence %d -> %d", before, got)
	}
}

func boardAuthFixture(t *testing.T, anonymous bool) (http.Handler, string) {
	t.Helper()
	eng, storage := boardEngine(t)
	boardRequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{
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

func TestBoardPageSignedIn(t *testing.T) {
	boardBrowserPath(t)
	svc, token := boardAuthFixture(t, false)
	handler, requests := observeBoardRequests(t, svc)
	page := openBoardBrowser(t, handler)
	page.extraHeaders(map[string]string{"Authorization": "Bearer " + token})
	page.open("/?filter=mine")
	page.check(`document.querySelector('[data-auth="signed-in"]').textContent === 'Signed in as pat' &&
		document.querySelector('#me').value === '' && !localStorage.getItem('metronome.me') &&
		document.querySelector('[data-key="overview:set-me"]') && !document.querySelector('.my-work article')`)
	page.focus("#me")
	page.typeText("lee")
	page.key("Enter")
	page.waitFor(`document.querySelector('.my-work [data-card="I2"]') && !document.querySelector('.my-work [data-card="I1"]')`)
	page.check(`document.querySelector('#me').value === 'lee' && localStorage.getItem('metronome.me') === 'lee'`)
	boardSetView(page, "/items/I2?filter=mine")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites)
	checkAuthReads(t, requests, http.StatusOK, http.StatusOK)
}

func TestBoardPageAnonymousReadOnly(t *testing.T) {
	boardBrowserPath(t)
	svc, _ := boardAuthFixture(t, true)
	handler, requests := observeBoardRequests(t, svc)
	page := openBoardBrowser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	page.open("/items/I1")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites + ` && document.querySelector('[data-auth="anonymous"]').textContent === 'Anonymous · read-only' &&
		document.querySelector('[data-card="I1"]') && document.querySelector('[data-history] li') &&
		!Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Sign in')`)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusOK)
	reads := requests.apiReads()
	if len(reads) < 4 || reads[3] != (browserRequest{"/v1/events", http.StatusOK}) {
		t.Errorf("expected events after board, got %v", reads)
	}
}

func TestBoardPageSignInRequired(t *testing.T) {
	boardBrowserPath(t)
	svc, _ := boardAuthFixture(t, false)
	handler, requests := observeBoardRequests(t, svc)
	page := openBoardBrowser(t, handler)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized}, browserErrorEntry{"/v1/board", http.StatusUnauthorized})
	page.navigate("/")
	page.waitFor(`document.querySelector('[data-auth="sign-in-required"]')`)
	page.check(noBoardWrites + ` && document.querySelector('#updated') && !document.querySelector('[data-card]') &&
		!Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Sign in')`)
	checkAuthReads(t, requests, http.StatusUnauthorized, http.StatusUnauthorized)
	boardRefresh(page)
	time.Sleep(12 * time.Second)
	if reads := requests.apiReads(); len(reads) != 3 {
		t.Errorf("sign-in-required board continued polling: %v", reads)
	}
	t.Run("authentication off", func(t *testing.T) {
		eng, _ := boardEngine(t)
		boardRequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Work", Owner: "pat"}}))
		handler, requests := observeBoardRequests(t, api.Handler(eng))
		page := openBoardBrowser(t, handler)
		page.open("/items/I1")
		page.waitFor(boardDialogOpen)
		page.check(noBoardWrites + ` && !document.querySelector('[data-auth]')`)
		checkAuthReads(t, requests, http.StatusOK, http.StatusOK)
		requests.mu.Lock()
		defer requests.mu.Unlock()
		if requests.identity == nil || requests.identity.Authenticated {
			t.Error("expected whoami to report authentication off")
		}
	})
}

func TestBoardPageApprovalChecks(t *testing.T) {
	boardBrowserPath(t)
	ctx := t.Context()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(ctx, cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(eng.IntakeBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	ok(eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{ApprovalChecks: &[]string{"Approval count", "Required review"}}))
	const want = `'Approval checks (left out of green checks, still needed to merge): Approval count, Required review'`
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/")
	page.waitFor(`document.querySelector('.overview-card[data-workstream="default"] [data-approval-checks="default"]')?.innerText === ` + want)
	boardSetView(page, "/?workstream=default")
	page.waitFor(`document.querySelector('main [data-approval-checks="default"]')?.innerText === ` + want)
	ok(eng.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{ApprovalChecks: &[]string{}}))
	boardSetView(page, "/")
	page.waitFor(`document.querySelector('.overview-card[data-workstream="default"]') && !document.querySelector('[data-approval-checks]')`)
}
