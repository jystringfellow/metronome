package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func boardBrowserPath(t *testing.T) string {
	t.Helper()
	if browser := os.Getenv("METRONOME_BROWSER"); browser != "" {
		return browser
	}
	t.Skip("set METRONOME_BROWSER to a Chromium executable")
	return ""
}

func openBoardBrowser(t *testing.T, handler http.Handler) *boardBrowser {
	t.Helper()
	browser := boardBrowserPath(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	page := newBoardBrowser(t, browser, server.URL)
	page.viewport(1360, 900)
	page.media("light")
	return page
}

func boardRequireResult(t *testing.T) func(flow.Result, error) {
	t.Helper()
	return func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestBoardPageConditionalPoll(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat"}}))
	svc := api.NewService()
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, svc)
	page.navigate("/?workstream=default")
	page.waitFor(`document.querySelector('[data-id="I1"]') && document.querySelector('#updated')?.textContent.includes('Last updated')`)
	page.eval(`(() => {
		window.pollReads = [];
		const fetch = window.fetch;
		window.fetch = async (url, options) => {
			const response = await fetch(url, options);
			if (String(url).startsWith('/v1/board') || String(url).startsWith('/v1/events')) {
				window.pollReads.push({url: String(url), status: response.status, tag: new Headers(options?.headers).get('If-None-Match'), body: response.status === 304 ? await response.clone().text() : null});
			}
			return response;
		};
		let calls = 0;
		Date.prototype.toLocaleTimeString = function() { return 'clock-' + (++calls); };
		window.savedCard = document.querySelector('[data-id="I1"]').closest('article');
		window.savedUpdated = document.querySelector('#updated').textContent;
		window.pollMutations = [];
		window.pollObserver = new MutationObserver(records => {
			window.pollMutations.push(...records.filter(record => {
				const element = record.target.nodeType === Node.ELEMENT_NODE ? record.target : record.target.parentElement;
				return !element?.closest('time, .lease-countdown');
			}).map(record => ({type: record.type, text: record.target.textContent})));
		});
		window.pollObserver.observe(document.querySelector('#lanes'), {subtree:true, childList:true, characterData:true, attributes:true});
		window.pollObserver.observe(document.querySelector('#updated'), {subtree:true, childList:true, characterData:true, attributes:true});
		return true;
	})()`)
	unchanged := func(clearing bool) {
		page.eval(`window.pollReads = []; window.pollMutations = []; true`)
		page.waitFor(`window.pollReads.some(r => r.url === '/v1/board' && r.status === 304 && r.tag && r.body === '')`)
		page.check(`!window.pollReads.some(r => r.url.startsWith('/v1/events')) && document.querySelector('#updated').textContent === window.savedUpdated && document.querySelector('[data-id="I1"]').closest('article') === window.savedCard`)
		if !clearing {
			page.check(`window.pollMutations.length === 0`)
		}
	}
	unchanged(false)
	ok(eng.SetOwner(t.Context(), "pat", "", "I1", "lee"))
	page.eval(`window.pollReads = []; true`)
	boardRefresh(page)
	page.waitFor(`window.pollReads.some(r => r.url === '/v1/board' && r.status === 200) && document.querySelector('[data-id="I1"]').closest('article').classList.contains('changed') && [...document.querySelectorAll('[role="status"]')].some(n => n.textContent.includes('changes since'))`)
	page.eval(`window.savedUpdated = document.querySelector('#updated').textContent; window.savedCard = document.querySelector('[data-id="I1"]').closest('article'); true`)
	unchanged(true)
	page.waitFor(`!document.querySelector('[data-id="I1"]').closest('article').classList.contains('changed') && ![...document.querySelectorAll('[role="status"]')].some(n => n.textContent.includes('changes since'))`)
	unchanged(false)
	replacement, replacementStorage := boardEngine(t)
	ok(replacement.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Replacement work", Owner: "pat"}}))
	ok(replacement.SetOwner(t.Context(), "pat", "", "I1", "sam"))
	if replacement.LastSeq() != eng.LastSeq() {
		t.Fatal("replacement log must have the same position")
	}
	svc.Ready(replacement, replacementStorage)
	page.eval(`window.pollReads = []; true`)
	boardRefresh(page)
	page.waitFor(`window.pollReads.some(r => r.url === '/v1/board' && r.status === 200) && window.pollReads.some(r => r.url.startsWith('/v1/events') && r.status === 200) && document.querySelector('[data-id="I1"]').textContent.includes('Replacement work')`)
	page.eval(`document.querySelector('[data-key="events:toggle"]').click(); true`)
	page.waitFor(`document.querySelector('#events-list')?.textContent.includes('from pat to sam')`)
	page.check(`!document.querySelector('#events-list').textContent.includes('from pat to lee') && document.querySelector('#events-list').textContent.includes('Replacement work')`)
}

func boardClickAt(page *boardBrowser, x, y int) {
	params := map[string]any{"x": x, "y": y, "button": "left", "clickCount": 1, "type": "mousePressed"}
	page.call("Input.dispatchMouseEvent", params, true)
	params["type"] = "mouseReleased"
	page.call("Input.dispatchMouseEvent", params, true)
}

func TestBoardPageMembers(t *testing.T) {
	boardBrowserPath(t)
	cfg := operatedConfig()
	cfg.Members = map[string][]string{"default": {"pat@example.com", "service"}}
	cfg.ServiceActors = map[string]bool{"service": true}
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, svc)
	page.navigate("/?workstream=default")
	page.waitFor(peopleSummary)
	openPeople(page)
	page.waitFor(personRole("pat@example.com", "Member"))
	page.waitFor(personRow("service") + `?.textContent.includes('Member (inactive: reserved service identity)')`)
	page.check(`!document.querySelector('[aria-label="Workstream members"]')`)
}

func TestBoardPageCSP(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	boardRequireResult(t)(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat"}}))
	var lock sync.Mutex
	var header string
	handler := api.Handler(eng)
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		if r.URL.Path == "/" && r.Method == http.MethodGet {
			lock.Lock()
			header = w.Header().Get("Content-Security-Policy")
			lock.Unlock()
		}
	}))
	page.open("/?workstream=default")
	page.check(`document.querySelector('[data-card="I1"]') && document.querySelectorAll('style').length > 0`)
	lock.Lock()
	match := pageNonce.FindStringSubmatch(header)
	lock.Unlock()
	if match == nil {
		t.Fatal("browser response lacks a CSP nonce")
	}
	page.check(`(() => {
		const nonce = ` + strconv.Quote(match[1]) + `;
		return document.querySelector('meta[name="csp-nonce"]').content === nonce &&
			Array.from(document.querySelectorAll('style')).every(style => style.nonce === nonce);
	})()`)
}

type boardThemeProperty struct {
	name, selector, css string
	color               bool
}

var boardThemeProperties = []boardThemeProperty{
	{"--bg", "body", "background-color", true},
	{"--surface", ".MuiCard-root", "background-color", true},
	{"--surface-2", "[data-stage]", "background-color", true},
	{"--text", "body", "color", true},
	{"--muted", ".card-ref", "color", true},
	{"--border", ".MuiCard-root", "border-top-color", true},
	{"--focus", `[data-id="I1"]`, "outline-color", true},
	{"--accent", `#workstreams a[aria-current="page"]`, "background-color", true},
	{"--accent-text", `#workstreams a[aria-current="page"]`, "color", true},
	{"--ok", `[data-tone="ok"]`, "color", true},
	{"--ok-bg", `[data-tone="ok"]`, "background-color", true},
	{"--warn", `[data-tone="warn"]`, "color", true},
	{"--warn-bg", `[data-tone="warn"]`, "background-color", true},
	{"--danger", `[data-tone="danger"]`, "color", true},
	{"--danger-bg", `[data-tone="danger"]`, "background-color", true},
	{"--info", `[data-tone="info"]`, "color", true},
	{"--info-bg", `[data-tone="info"]`, "background-color", true},
	{"--brand-ink", ".mark-ink", "fill", true},
	{"--brand-pendulum", ".mark-pendulum", "fill", true},
	{"--radius-s", ".MuiChip-root", "border-radius", false},
	{"--radius-m", ".MuiCard-root", "border-radius", false},
	{"--radius-l", ".MuiDialog-paper", "border-radius", false},
	{"--font", "body", "font-family", false},
	{"--brand-logo-height", ".brand-logo", "height", false},
}

func TestBoardPageTheme(t *testing.T) {
	boardBrowserPath(t)
	var theme strings.Builder
	light, dark := map[string]string{}, map[string]string{}
	for index, palette := range []map[string]string{light, dark} {
		if index != 0 {
			theme.WriteString("@media (prefers-color-scheme: dark) {")
		}
		theme.WriteString(":root {")
		for propIndex, property := range boardThemeProperties {
			value := fmt.Sprintf("%dpx", 6+propIndex+index*10)
			if property.color {
				value = fmt.Sprintf("#%02x%02x%02x", 0x48+propIndex, 0x22+index*25, 0x90-propIndex)
			}
			if property.name == "--accent-text" && index == 0 {
				value = "rebeccapurple"
			}
			if property.name == "--font" {
				value = []string{"Georgia, serif", "monospace"}[index]
			}
			palette[property.name] = value
			fmt.Fprintf(&theme, "%s: %s;", property.name, value)
		}
		theme.WriteString("}")
		if index != 0 {
			theme.WriteString("}")
		}
	}
	defaultLight, defaultDark := boardThemeDefaults(t, "../../ui/src/theme-defaults.css")
	accentProp := boardThemeProperty{"--accent", `#workstreams a[aria-current="page"]`, "background-color", true}
	for _, property := range boardThemeProperties {
		if defaultDark[property.name] == "" {
			defaultDark[property.name] = defaultLight[property.name]
		}
	}
	for _, fixture := range []struct {
		name        string
		css         []byte
		light, dark map[string]string
	}{
		{"hosted", []byte(theme.String()), light, dark},
		{"defaults", nil, defaultLight, defaultDark},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			branding := boardBrand()
			branding.Theme = fixture.css
			page := openBoardBrowser(t, boardBadgeServer(t, branding))
			page.open("/?workstream=example")
			for _, scheme := range []struct {
				name    string
				palette map[string]string
			}{{"light", fixture.light}, {"dark", fixture.dark}, {"light", fixture.light}} {
				page.media(scheme.name)
				page.focus(`[data-id="I1"]`)
				for _, property := range boardThemeProperties {
					if property.name == "--radius-l" {
						page.key("Enter")
					}
					page.waitFor(boardStyleCheck(t, property, scheme.palette))
					if property.name == "--radius-l" {
						page.key("Escape")
						page.waitFor(`!document.querySelector('.MuiDialog-paper') && document.activeElement.dataset.id === 'I1'`)
					}
				}
			}
			if fixture.name == "hosted" {
				page.media("dark")
				page.eval(`document.documentElement.setAttribute('data-theme', 'dark')`)
				page.waitFor(boardStyleCheck(t, accentProp, dark))
				page.media("light")
				page.waitFor(boardStyleCheck(t, accentProp, light))
			}
		})
	}

	t.Run("base-only", func(t *testing.T) {
		branding := boardBrand()
		branding.Theme = []byte(`:root { --accent: #d7f3ed; }`)
		page := openBoardBrowser(t, boardBadgeServer(t, branding))
		page.open("/?workstream=example")
		page.eval(`document.documentElement.setAttribute('data-theme', 'dark')`)
		page.waitFor(boardStyleCheck(t, accentProp, map[string]string{"--accent": "#d7f3ed"}))
		accentTextProp := boardThemeProperty{"--accent-text", accentProp.selector, "color", true}
		page.waitFor(boardStyleCheck(t, accentTextProp, defaultDark))
	})

	t.Run("scoped", func(t *testing.T) {
		branding := boardBrand()
		branding.Theme = []byte(`
:root { --accent: #d7f3ed; }
:root:where([data-theme="dark"]) { --accent: #18433d; }
@media (prefers-color-scheme: dark) {
  :root:where(:not([data-theme="light"])) { --accent: #18433d; }
}`)
		page := openBoardBrowser(t, boardBadgeServer(t, branding))
		page.media("dark")
		page.open("/?workstream=example")
		page.eval(`document.documentElement.setAttribute('data-theme', 'light')`)
		page.waitFor(boardStyleCheck(t, accentProp, map[string]string{"--accent": "#d7f3ed"}))
		page.media("light")
		page.eval(`document.documentElement.setAttribute('data-theme', 'dark')`)
		page.waitFor(boardStyleCheck(t, accentProp, map[string]string{"--accent": "#18433d"}))
	})
}

func boardStyleCheck(t *testing.T, property boardThemeProperty, palette map[string]string) string {
	t.Helper()
	value := palette[property.name]
	if name, ok := strings.CutPrefix(value, "var("); ok {
		value = palette[strings.TrimSuffix(name, ")")]
	}
	if property.color {
		if value == "rebeccapurple" {
			value = "rgb(102, 51, 153)"
		} else {
			hex := strings.TrimPrefix(value, "#")
			if len(hex) == 3 {
				hex = fmt.Sprintf("%c%c%c%c%c%c", hex[0], hex[0], hex[1], hex[1], hex[2], hex[2])
			}
			number, err := strconv.ParseUint(hex, 16, 24)
			if err != nil {
				t.Fatalf("%s: invalid fixture color %q", property.name, value)
			}
			value = fmt.Sprintf("rgb(%d, %d, %d)", number>>16, number>>8&255, number&255)
		}
	} else if value == "2rem" {
		value = "32px"
	}
	return fmt.Sprintf(`(() => {
		const element = document.querySelector(%q);
		return element !== null && getComputedStyle(element).getPropertyValue(%q) === %q;
	})()`, property.selector, property.css, value)
}

func TestBoardPageWorkstreams(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Default work", Owner: "pat"}}))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "team", []flow.BacklogItem{{Ref: "TEAM-1", Title: "Team work", Owner: "pat"}}))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/")
	const overview = `document.querySelectorAll('.overview-card').length === 2 && !document.querySelector('[data-card]')`
	const first = `location.search === '?workstream=default' &&
		document.querySelector('#workstreams a[aria-current="page"]')?.textContent === 'default' &&
		document.querySelector('[data-card="I1"]') && !document.querySelector('[data-card="I2"]')`
	const second = `location.pathname + location.search === '/?workstream=team' &&
		document.querySelector('#workstreams a[aria-current="page"]')?.textContent === 'team' &&
		document.querySelector('[data-card="I2"]') && !document.querySelector('[data-card="I1"]')`
	page.check(overview)
	page.click(`[data-key="ws:default"]`)
	page.waitFor(first)
	page.click(`[data-key="ws:team"]`)
	page.waitFor(second)
	page.eval(`history.back()`)
	page.waitFor(first)
	boardSetView(page, "/?filter=favorites")
	page.click(`[data-key="tab:all"]`)
	page.waitFor(`!location.search && ` + overview)
	page.open("/?workstream=team")
	page.check(second)
}

func TestBoardPageColumns(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	zero, one := 0, 1
	ok(eng.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Ready: &one, Execute: &zero}))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat"}}))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?workstream=default")
	for _, column := range []struct {
		stage, capacity string
		used, limit     int
	}{{"Ready", "Full", 1, 1}, {"Plan", "", 0, 3}, {"Execute", "No capacity", 0, 0}, {"Review", "", 0, 8}, {"Release", "", 0, 2}} {
		label := fmt.Sprintf("%s: %d of %d used", column.stage, column.used, column.limit)
		page.check(fmt.Sprintf(`(() => {
			const group = document.querySelector(%q);
			return group?.innerText.includes(%q) && group.innerText.includes(%q) &&
				(%q ? group.innerText.includes(%q) : !/Full|Over limit|No capacity/.test(group.innerText));
		})()`, `[role="group"][aria-label="`+label+`"]`, column.stage,
			fmt.Sprintf("%d/%d", column.used, column.limit), column.capacity, column.capacity))
	}
	ok(eng.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Ready: &zero}))
	page.waitFor(`document.querySelector('[role="group"][aria-label="Ready: 1 of 0 used"]')?.innerText.includes('Over limit')`)
}

func TestBoardPageCapacity(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	ctx := t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "EX-1", Title: "Planning work", Owner: "pat"},
		{Ref: "EX-2", Title: "Ready work", Owner: "pat"},
		{Ref: "EX-3", Title: "More ready work", Owner: "pat"},
	}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	zero, one, three := 0, 1, 3
	ok(eng.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Ready: &one, Plan: &one, Execute: &zero, Review: &three}))
	page := openBoardBrowser(t, api.Handler(eng))
	page.viewport(1440, 900)
	page.open("/")
	const overview = `.overview-card[data-workstream="default"]`
	const plainChips = `!document.querySelector('[data-capacity][data-stage], [data-capacity][role], [data-capacity][aria-label], .pip, .pips')`
	stages := []struct{ name, used, limit, state, tone string }{
		{"Ready", "2", "1", "Over limit", "danger"}, {"Plan", "1", "1", "Full", "warn"},
		{"Execute", "0", "0", "No capacity", "warn"}, {"Review", "0", "3", "", "info"},
		{"Release", "0", "2", "", "info"},
	}
	checkChip := func(surface, stage, label, tone string) {
		t.Helper()
		page.waitFor(fmt.Sprintf(`(() => {
			const chip = document.querySelector(%q);
			if (!chip || chip.textContent !== %q || chip.dataset.tone !== %q) return false;
			const probe = document.createElement('span');
			probe.style.color = 'var(--%s)';
			probe.style.backgroundColor = 'var(--%s-bg)';
			document.body.append(probe);
			const actual = getComputedStyle(chip), expected = getComputedStyle(probe);
			const matches = actual.color === expected.color && actual.backgroundColor === expected.backgroundColor;
			probe.remove();
			return matches;
		})()`, surface+` [data-capacity="`+stage+`"]`, label, tone, tone, tone))
	}
	for _, scheme := range []string{"light", "dark"} {
		boardSetView(page, "/")
		page.media(scheme)
		page.waitFor(`document.querySelectorAll('` + overview + ` [data-capacity]').length === 5 && ` + plainChips)
		for _, stage := range stages {
			label := stage.name + " · " + stage.used + "/" + stage.limit
			if stage.state != "" {
				label += " · " + stage.state
			}
			checkChip(overview, strings.ToLower(stage.name), label, stage.tone)
		}
		boardSetView(page, "/?workstream=default")
		page.waitFor(`!document.querySelector('[aria-label="Capacity"]') &&
			document.querySelectorAll('[data-stage] [data-capacity]').length === 5 && ` + plainChips)
		for _, stage := range stages {
			key := strings.ToLower(stage.name)
			label := stage.used + "/" + stage.limit
			if stage.state != "" {
				label += " · " + stage.state
			}
			checkChip(fmt.Sprintf(`[data-stage="%s"][role="group"][aria-label="%s: %s of %s used"]`,
				key, stage.name, stage.used, stage.limit), key, label, stage.tone)
		}
		page.check(`(() => {
			const columns = document.querySelector('#columns');
			const stages = [...columns.children];
			return document.querySelector('#rail') && columns.scrollWidth === columns.clientWidth &&
				document.documentElement.scrollWidth === document.documentElement.clientWidth && stages.length === 5 &&
				stages.every(stage => stage.offsetTop === stages[0].offsetTop &&
					stage.querySelectorAll('[data-capacity]').length === 1 &&
					stage.firstElementChild.querySelector('h2') && stage.firstElementChild.querySelector('[data-capacity]'));
		})()`)
	}
	page.viewport(390, 844)
	page.waitFor(`(() => {
		const columns = document.querySelector('#columns');
		return getComputedStyle(columns).flexDirection === 'column' && columns.scrollWidth === columns.clientWidth &&
			columns.children[0].getBoundingClientRect().bottom <= columns.children[1].getBoundingClientRect().top;
	})()`)
	fixture, _, _, _, _ := boardPageFixture(t)
	example := openBoardBrowser(t, api.Handler(fixture))
	example.open("/")
	example.check(`(() => {
		const card = document.querySelector('.overview-card[data-workstream="example"]');
		return card.querySelector('[data-capacity="execute"]').textContent === 'Execute · 1/5' &&
			card.querySelector('[data-capacity="ready"]').textContent === 'Ready · 30/35';
	})()`)
}

func TestBoardPageOverviewTiles(t *testing.T) {
	boardBrowserPath(t)
	now := time.Now()
	runner := strings.Repeat("runner", 48)
	limits := flow.DefaultConfig().Limits.Stages()
	snapshot := api.Board{
		LeaseSeconds: 900, Limits: flow.Limits{PerApprover: 1},
		Usage: flow.Usage{PerApprover: map[string]int{"reviewer": 2, "sam": 1}},
		Workstreams: []flow.WorkstreamView{
			{Name: "example", Limits: limits, Usage: flow.StageUsage{Execute: 1, Review: 1}},
			{Name: "team", Limits: limits, Usage: flow.StageUsage{Review: 1}},
		},
		Items: []flow.Item{
			{ID: "I1", Workstream: "example", Status: flow.ItemExecuting, Ref: "EX-1", Title: "Running item"},
			{ID: "I2", Workstream: "team", Status: flow.ItemExecuting, Ref: "EX-2", Title: "Review item", Labels: []string{"review"}},
		},
		Slices: []flow.Slice{
			{ID: "I1.1", ItemID: "I1", Status: flow.SliceRunning, HoldsExecute: true, HoldsReview: true},
			{ID: "I2.1", ItemID: "I2", Status: flow.SliceInReview, HoldsReview: true},
		},
		Runs:  []flow.Run{{ID: "R1", SliceID: "I1.1", RunnerID: runner, LeaseUntil: now.Add(15 * time.Minute)}},
		Flags: []flow.Flag{{ID: "F1", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Ask: flow.AskAnswer, Owner: "pat"}},
	}
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	page.viewport(1440, 900)
	page.open("/")
	const instanceLoad = "Instance-wide approver load: reviewer 2/1 over cap · sam 1/1"
	checkTiles := func(page *boardBrowser, streams, attention, note, running, review, approvers string, highlighted bool) {
		t.Helper()
		page.waitFor(fmt.Sprintf(`(() => {
			const tiles = [...document.querySelectorAll('#tiles .tile')];
			return tiles.map(tile => [...tile.children].map(node => node.textContent).join('|')).join(';') === %q &&
				tiles[3].classList.contains('needs') === %t;
		})()`, "Workstreams|"+streams+"|of 2 total;Needs attention|"+attention+"|"+note+
			";Running|"+running+"|0 ready across view;In review|"+review+"|"+approvers, highlighted))
	}
	checkTiles(page, "2", "2", "1 ask · 1 over cap", "1", "1", instanceLoad, true)
	page.check(fmt.Sprintf(`[...document.querySelectorAll('.overview-card [data-capacity="review"]')].map(chip => chip.textContent).join(',') === 'Review · 1/%d,Review · 1/%d'`, limits.Review, limits.Review))
	boardSetView(page, "/?label=review")
	checkTiles(page, "2", "1", "1 over cap", "1", "1", instanceLoad, true)
	boardSetView(page, "/?label=other")
	checkTiles(page, "2", "1", "1 over cap", "1", "0", instanceLoad, true)
	boardSetView(page, "/")
	page.focus("#search")
	page.typeText("example")
	checkTiles(page, "1", "2", "1 ask · 1 over cap", "1", "0", instanceLoad, true)
	page.open("/?workstream=example")
	page.check(fmt.Sprintf(`(() => {
		const card = document.getElementById('card-slice-I1.1').closest('article');
		const label = [...card.querySelectorAll('.MuiChip-label')].find(node => node.textContent.includes(%q));
		const style = getComputedStyle(label);
		return !document.querySelector('#tiles') && !document.querySelector('[aria-label="Capacity"]') &&
			label.getBoundingClientRect().height > 2 * parseFloat(style.lineHeight) &&
			style.textOverflow !== 'ellipsis' && label.scrollWidth <= label.clientWidth &&
			label.getBoundingClientRect().right <= card.getBoundingClientRect().right;
	})()`, runner))

	withLease := snapshot
	withLease.Workstreams = append([]flow.WorkstreamView(nil), snapshot.Workstreams...)
	withLease.Workstreams[0].Usage.Execute++
	withLease.Workstreams[0].Usage.Review++
	withLease.Items = append(withLease.Items, flow.Item{ID: "I3", Workstream: "example", Status: flow.ItemExecuting, Ref: "EX-3", Title: "More execution work"})
	withLease.Slices = append(withLease.Slices,
		flow.Slice{ID: "I3.1", ItemID: "I3", Status: flow.SliceRunning, HoldsExecute: true, HoldsReview: true},
		flow.Slice{ID: "I3.2", ItemID: "I3", Status: flow.SliceStalled})
	withLease.Runs = append(withLease.Runs, flow.Run{ID: "R2", SliceID: "I3.1", RunnerID: "builder", LeaseUntil: time.Now().Add(2 * time.Minute)})
	leasePage := openBoardBrowser(t, boardSnapshotServer(t, nil, withLease))
	leasePage.open("/")
	checkTiles(leasePage, "2", "4", "1 ask · 1 lease · 1 blocked slice · 1 over cap", "2", "1", instanceLoad, true)
	leasePage.click(`[data-key="attention:toggle"]`)
	leasePage.waitFor(`document.querySelector('#attention-list').textContent.includes('R2 · lease expiring soon') &&
		document.querySelector('#attention-list').textContent.includes('I3.2 · stalled')`)
	boardSetView(leasePage, "/?label=review")
	checkTiles(leasePage, "2", "1", "1 over cap", "2", "1", instanceLoad, true)

	snapshot.Flags = nil
	snapshot.Usage.PerApprover = map[string]int{"sam": 1}
	equalCap := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	equalCap.open("/")
	equalCap.check(`!document.querySelector('#tiles .needs') && document.querySelector('#tiles').textContent.includes('nothing waiting') &&
		document.querySelector('#tiles').textContent.includes('Instance-wide approver load: sam 1/1')`)
	snapshot.Usage.PerApprover = nil
	noLoad := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	noLoad.open("/")
	noLoad.check(`!document.querySelector('#tiles .needs') && document.querySelector('#tiles').textContent.includes('Instance-wide approver cap: 1')`)
}

func TestBoardPageSlotHolders(t *testing.T) {
	boardBrowserPath(t)
	snapshot := api.Board{
		Items: []flow.Item{
			{ID: "I1", Workstream: "example", Status: flow.ItemExecuting, Ref: "EX-1", Title: "Running item"},
			{ID: "I2", Workstream: "example", Status: flow.ItemExecuting, Ref: "EX-2", Title: "Submitted item", Labels: []string{"team"}},
			{ID: "I3", Workstream: "example", Status: flow.ItemAwaitingRelease, Ref: "EX-3", Title: "Waiting item", Labels: []string{"team"}},
			{ID: "I4", Workstream: "release", Status: flow.ItemReleasing, Ref: "EX-4", Title: "Releasing item", HoldsRelease: true},
			{ID: "I5", Workstream: "stalled", Status: flow.ItemExecuting, Ref: "EX-5", Title: "Stalled item"},
			{ID: "I6", Workstream: "siblings", Status: flow.ItemExecuting, Ref: "EX-6", Title: "Item with siblings", Labels: []string{"team"}},
			{ID: "I7", Workstream: "siblings", Status: flow.ItemExecuting, Ref: "EX-7", Title: "Rework item"},
		},
		Slices: []flow.Slice{
			{ID: "I1.1", ItemID: "I1", Title: "Running slice", Status: flow.SliceRunning, HoldsExecute: true, HoldsReview: true},
			{ID: "I2.1", ItemID: "I2", Title: "Submitted slice", Status: flow.SliceSubmitted, HoldsExecute: true, HoldsReview: true},
			{ID: "I3.1", ItemID: "I3", Title: "Merged slice", Status: flow.SliceMerged, HoldsReview: true},
			{ID: "I4.1", ItemID: "I4", Title: "Approved release slice", Status: flow.SliceApproved},
			{ID: "I5.1", ItemID: "I5", Title: "Stalled slice", Status: flow.SliceStalled, HoldsReview: true, Rework: true},
			{ID: "I6.1", ItemID: "I6", Title: "Approved sibling", Status: flow.SliceApproved},
			{ID: "I6.2", ItemID: "I6", Title: "Unapproved sibling", Status: flow.SlicePROpen, HoldsReview: true},
			{ID: "I7.1", ItemID: "I7", Title: "Queued rework slice", Status: flow.SliceQueued, HoldsReview: true, Rework: true},
		},
	}
	items := make(map[string]flow.Item)
	usage := make(map[string]flow.StageUsage)
	for _, item := range snapshot.Items {
		items[item.ID] = item
		if item.HoldsRelease {
			usage[item.Workstream] = flow.StageUsage{Release: 1}
		}
	}
	for _, slice := range snapshot.Slices {
		stream := items[slice.ItemID].Workstream
		used := usage[stream]
		if slice.HoldsExecute {
			used.Execute++
		}
		if slice.HoldsReview {
			used.Review++
		}
		usage[stream] = used
	}
	for _, stream := range []string{"example", "release", "stalled", "siblings"} {
		snapshot.Workstreams = append(snapshot.Workstreams, flow.WorkstreamView{Name: stream,
			Limits: flow.StageLimits{Execute: 5, Review: 8, Release: 2}, Usage: usage[stream]})
	}
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	const example = "/?workstream=example"
	page.open(example)
	page.reducedMotion(true)
	textIs := func(selector, text string) string {
		return fmt.Sprintf(`document.querySelector(%q)?.textContent === %q`, selector, text)
	}
	column := func(stage string) string { return fmt.Sprintf(`[data-stage=%q]`, stage) }
	disclosure := func(stage string) string { return column(stage) + ` [data-slot-holders]` }
	summary := func(stage string) string { return disclosure(stage) + ` button[aria-expanded]` }
	type holder struct{ sliceID, itemID, title, location string }
	running := holder{"I1.1", "I1", "Running slice", "here"}
	submitted := holder{"I2.1", "I2", "Submitted slice", "in Review"}
	merged := holder{"I3.1", "I3", "Merged slice", "with no slice card"}
	checkHolders := func(stage, chip, split, path string, rows ...holder) {
		page.waitFor(textIs(column(stage)+` [data-capacity]`, chip) + ` && ` + textIs(summary(stage), "Slot holders: "+split))
		if string(page.eval(fmt.Sprintf(`document.querySelector(%q).getAttribute('aria-expanded') === 'false'`, summary(stage)))) == "true" {
			page.click(summary(stage))
		}
		page.waitFor(fmt.Sprintf(`document.querySelector(%q).getAttribute('aria-expanded') === 'true' &&
			document.querySelectorAll(%q).length === %d`, summary(stage), disclosure(stage)+` li`, len(rows)))
		for _, row := range rows {
			item := items[row.itemID]
			link := fmt.Sprintf(`%s a[data-key=%q]`, disclosure(stage), "holder:"+stage+":"+row.sliceID)
			page.check(fmt.Sprintf(`(() => {
				const link = document.querySelector(%q);
				return link?.textContent === %q && link.closest('li').textContent === %q;
			})()`, link, item.Ref, strings.Join([]string{row.sliceID, row.title, item.Ref, row.location}, " · ")))
			page.focus(link)
			page.key("Enter")
			page.waitFor(fmt.Sprintf(`document.querySelector('[role="dialog"]')?.textContent.includes(%q) &&
				location.pathname + location.search === %q`, item.Title, "/items/"+item.ID+strings.TrimPrefix(path, "/")))
			page.key("Escape")
			page.waitFor(fmt.Sprintf(`!document.querySelector('[role="dialog"]') && location.pathname + location.search === %q &&
				document.activeElement === document.querySelector(%q)`, path, link))
		}
	}
	page.waitFor(`document.querySelector('[data-stage="execute"] [data-id="I1.1"]') &&
		document.querySelector('[data-stage="review"] [data-id="I2.1"]') && !document.querySelector('[data-id="I3.1"]') &&
		document.querySelectorAll('[data-slot-holders] button[aria-expanded="false"]').length === 2`)
	checkHolders("execute", "2/5", "1 here, 1 in Review", example, running, submitted)
	running.location, submitted.location = "in Execute", "here"
	checkHolders("review", "3/8", "1 here, 1 in Execute, 1 with no slice card", example, running, submitted, merged)

	const filtered = example + "&label=team"
	boardSetView(page, filtered)
	page.waitFor(`!document.querySelector('[data-card="I1"]') && document.querySelector('[data-id="I2.1"]')`)
	running.location = "in Execute (hidden by filter)"
	checkHolders("review", "3/8", "1 here, 1 in Execute (hidden by filter), 1 with no slice card", filtered, running, submitted, merged)
	submitted.location = "in Review"
	checkHolders("execute", "2/5", "1 in Execute (hidden by filter), 1 in Review", filtered, running, submitted)

	for _, test := range []struct{ stream, stage, chip, note, sliceID string }{
		{"release", "review", "0/8", "1 card here holds no Review slot", "I4.1"},
		{"stalled", "execute", "0/5", "1 card here holds no Execute slot", "I5.1"},
	} {
		boardSetView(page, "/?workstream="+test.stream)
		stage := column(test.stage)
		page.waitFor(textIs(stage+` [data-capacity]`, test.chip) + ` && ` + textIs(stage+` [data-slot-note]`, test.note))
		page.check(fmt.Sprintf(`!document.querySelector(%q) && !!document.querySelector(%q)`, disclosure(test.stage),
			fmt.Sprintf(`%s [data-id=%q]`, stage, test.sliceID)))
	}

	const siblings = "/?workstream=siblings"
	boardSetView(page, siblings)
	checkHolders("review", "2/8", "1 here, 1 in Execute’s Up next (not counted). 1 card here holds none", siblings,
		holder{"I6.2", "I6", "Unapproved sibling", "here"}, holder{"I7.1", "I7", "Queued rework slice", "in Execute’s Up next (not counted)"})
	page.check(textIs(column("execute")+` [data-capacity]`, "0/5") + ` && !document.querySelector('[data-stage="execute"] [data-slot-holders]') &&
		!!document.querySelector('[data-stage="review"] [data-id="I6.1"]')`)
}

func boardBadgeBoard() api.Board {
	now := time.Now()
	merge := flow.Flag{ID: "F1", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I5.2"}, Question: "Merge this change", Owner: "pat"}
	return api.Board{
		Workstreams:  []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
		LeaseSeconds: 900,
		Items: []flow.Item{
			{ID: "I1", Workstream: "example", Status: flow.ItemReady, Ref: "EX-1", Title: "Ready item", Owner: "pat"},
			{ID: "I2", Workstream: "example", Status: flow.ItemPlanning, Ref: "EX-2", Title: "Planning item"},
			{ID: "I3", Workstream: "example", HoldsRelease: true, Ref: "EX-3", Title: "Release item"},
			{ID: "I4", Workstream: "example", Ref: "EX-4", Title: "Execute item", Owner: "pat"},
			{ID: "I5", Workstream: "example", Ref: "EX-5", Title: "Review item"},
		},
		Slices: []flow.Slice{
			{ID: "I3.1", ItemID: "I3", Status: flow.SliceMerged},
			{ID: "I4.1", ItemID: "I4", Status: flow.SliceRunning, Title: "Claimed slice"},
			{ID: "I4.2", ItemID: "I4", Status: flow.SliceStalled, StalledAt: now.Add(-time.Hour), Rework: true, ReworkReason: "checks_failed"},
			{ID: "I5.1", ItemID: "I5", Status: flow.SlicePROpen, PR: &flow.PR{}},
			{ID: "I5.2", ItemID: "I5", Status: flow.SliceApproved, PR: &flow.PR{ChecksRecorded: true, ChecksGreen: true}, MergeAsk: &merge},
			{ID: "I5.3", ItemID: "I5", Status: flow.SlicePROpen, PR: &flow.PR{ChecksRecorded: true}},
		},
		Runs:        []flow.Run{{ID: "R1", SliceID: "I4.1", RunnerID: "team-runner", LeaseUntil: now.Add(-time.Minute)}},
		PlanRuns:    []flow.Run{{ID: "R2", ItemID: "I2", RunnerID: "team-planner", LeaseUntil: now.Add(2 * time.Minute)}},
		ReleaseRuns: []flow.Run{{ID: "R3", ItemID: "I3", RunnerID: "team-releaser", LeaseUntil: now.Add(10 * time.Minute)}},
		Flags:       []flow.Flag{merge, {ID: "F2", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I5"}, Question: "Confirm scope", Owner: "lee"}},
	}
}

func boardBadgeServer(t *testing.T, branding *brand.Assets) http.Handler {
	t.Helper()
	return boardSnapshotServer(t, branding, boardBadgeBoard())
}

func boardSnapshotServer(t *testing.T, branding *brand.Assets, snapshot api.Board) http.Handler {
	t.Helper()
	eng, storage := boardEngine(t)
	svc := api.NewService()
	svc.Brand(branding)
	svc.Ready(eng, storage)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(snapshot); err != nil {
				t.Error(err)
			}
			return
		}
		svc.ServeHTTP(w, r)
	})
}

func TestBoardPageRemoteRunLink(t *testing.T) {
	boardBrowserPath(t)
	cases := []struct {
		name, raw, href string
	}{
		{"https", "https://runner.example.com/tasks/task%2F42?run=R1&value=a%26b", "https://runner.example.com/tasks/task%2F42?run=R1&value=a%26b"},
		{"encoded hash", "https://runner.example.com/tasks/task%23one", "https://runner.example.com/tasks/task%23one"},
		{"localhost", "http://localhost:8080/tasks/42", "http://localhost:8080/tasks/42"},
		{"ipv4", "http://127.0.0.1:8080/tasks/42", "http://127.0.0.1:8080/tasks/42"},
		{"127 network", "http://127.42.0.2/tasks/42", "http://127.42.0.2/tasks/42"},
		{"ipv6", "http://[::1]:8080/tasks/42", "http://[::1]:8080/tasks/42"},
		{"public http", "http://runner.example.com/tasks/42", ""},
		{"javascript", "javascript:alert(1)", ""},
		{"data", "data:text/html,<h1>task</h1>", ""},
		{"username", "https://pat@runner.example.com/tasks/42", ""},
		{"password", "https://pat:secret@runner.example.com/tasks/42", ""},
		{"password only", "https://:secret@runner.example.com/tasks/42", ""},
		{"fragment", "https://runner.example.com/tasks/42#task", ""},
		{"empty fragment", "https://runner.example.com/tasks/42#", ""},
		{"malformed", "https://[invalid/tasks/42", ""},
		{"relative", "/tasks/42", ""},
		{"scheme relative", "//runner.example.com/tasks/42", ""},
		{"whitespace", "   ", ""},
		{"absent", "", ""},
		{"localhost lookalike", "http://localhost.example.com/tasks/42", ""},
		{"ipv4 lookalike", "http://127.0.0.1.example.com/tasks/42", ""},
		{"invalid ipv4", "http://127.0.0.999/tasks/42", ""},
	}
	for _, stage := range []struct{ name, section string }{
		{"execute", "Slices"}, {"plan", "Planning run"}, {"release", "Release"},
	} {
		t.Run(stage.name, func(t *testing.T) {
			snapshot := api.Board{
				Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
				Items:       []flow.Item{}, Slices: []flow.Slice{}, Runs: []flow.Run{}, Flags: []flow.Flag{}, LeaseSeconds: 900,
			}
			for index, test := range cases {
				id := fmt.Sprintf("I%d", index+1)
				item := flow.Item{ID: id, Workstream: "example", Ref: "EX-" + id, Title: test.name, Status: flow.ItemExecuting}
				run := flow.Run{ID: fmt.Sprintf("R%d", index+1), ItemID: id, RunnerID: "team-runner", LeaseUntil: time.Now().Add(10 * time.Minute), RemoteURL: test.raw}
				switch stage.name {
				case "execute":
					run.SliceID = id + ".1"
					item.Slices = []string{run.SliceID}
					snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: run.SliceID, ItemID: id, Workstream: "example", Status: flow.SliceRunning, Title: "Running slice"})
					snapshot.Runs = append(snapshot.Runs, run)
				case "plan":
					item.Status = flow.ItemPlanning
					snapshot.PlanRuns = append(snapshot.PlanRuns, run)
				case "release":
					item.Status, item.HoldsRelease, item.ReleaseAttempts = flow.ItemReleasing, true, 1
					snapshot.ReleaseRuns = append(snapshot.ReleaseRuns, run)
				}
				snapshot.Items = append(snapshot.Items, item)
			}
			page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
			page.open("/?workstream=example")
			for index, test := range cases {
				t.Logf("remote URL case: %s", test.name)
				id, runID := fmt.Sprintf("I%d", index+1), fmt.Sprintf("R%d", index+1)
				cardID := id
				if stage.name == "execute" {
					cardID += ".1"
				}
				selector := fmt.Sprintf(`a[data-card="%s"][data-id="%s"]`, id, cardID)
				page.waitFor(fmt.Sprintf(`document.querySelector(%q)?.textContent.includes(%q)`, selector, runID))
				checkLink := func(scope string) {
					page.check(fmt.Sprintf(`(() => {
							const scope = %s;
							const links = scope.querySelectorAll('a[data-remote-run]');
							if (!%q) return links.length === 0;
							const link = links[0];
							return links.length === 1 && link.dataset.remoteRun === %q &&
								link.getAttribute('href') === %q && link.target === '_blank' &&
								link.getAttribute('rel') === 'noopener noreferrer' && !link.parentElement.closest('a');
						})()`, scope, test.href, runID, test.href))
				}
				checkLink(fmt.Sprintf(`document.querySelector(%q).closest('article')`, selector))
				page.check(fmt.Sprintf(`!document.querySelector('a a') && !document.querySelector(%q).querySelector('a')`, selector))
				page.focus(selector)
				page.key("Enter")
				section := fmt.Sprintf(`[...document.querySelectorAll('[role="dialog"] section')].find(s => s.querySelector('h3')?.textContent === %q)`, stage.section)
				page.waitFor(fmt.Sprintf(`(%s)?.textContent.includes(%q)`, section, runID))
				checkLink(section)
				page.check(`!document.querySelector('[role="dialog"] a a')`)
				page.key("Escape")
				page.waitFor(fmt.Sprintf(`!document.querySelector('[role="dialog"]') && document.activeElement === document.querySelector(%q)`, selector))
			}
		})
	}

	t.Run("multiple runs on one card", func(t *testing.T) {
		snapshot := boardBadgeBoard()
		snapshot.Items[2].ReleaseAttempts = 1
		snapshot.ReleaseRuns[0].RemoteURL = "https://runner.example.com/tasks/release"
		for index, remoteURL := range []string{"http://localhost:8080/tasks/slice", "http://runner.example.com/tasks/unsafe"} {
			id := fmt.Sprintf("I3.%d", index+2)
			snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: id, ItemID: "I3", Status: flow.SliceRunning, Title: "Running slice"})
			snapshot.Runs = append(snapshot.Runs, flow.Run{ID: fmt.Sprintf("R%d", index+4), SliceID: id, RunnerID: "team-runner", RemoteURL: remoteURL, LeaseUntil: time.Now().Add(10 * time.Minute)})
		}
		page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
		page.open("/?workstream=example")
		page.waitFor(`document.querySelector('[data-id="I3"]')?.textContent.includes('R3')`)
		page.check(`(() => {
			const card = document.querySelector('[data-id="I3"]').closest('article');
			const links = [...card.querySelectorAll('a[data-remote-run]')];
			return links.length === 2 && links[0].dataset.remoteRun === 'R3' && links[1].dataset.remoteRun === 'R4' &&
				links[0].textContent.includes('R3') && links[1].textContent.includes('R4') && links[0].textContent !== links[1].textContent &&
				links[0].getAttribute('href') === 'https://runner.example.com/tasks/release' &&
				links[1].getAttribute('href') === 'http://localhost:8080/tasks/slice' &&
				links.every(a => a.target === '_blank' && a.rel === 'noopener noreferrer') &&
				!card.querySelector('a a') && !card.querySelector('[data-card] a');
		})()`)
	})
}

func boardReleaseWaitBoard() api.Board {
	now := time.Now()
	limits := flow.DefaultConfig().Limits.Stages()
	limits.Release = 5
	snapshot := api.Board{
		Workstreams:  []flow.WorkstreamView{{Name: "example", Limits: limits}},
		LeaseSeconds: 900,
		ReleaseRuns: []flow.Run{
			{ID: "R1", ItemID: "I1", RunnerID: "team-releaser", LeaseUntil: now.Add(10 * time.Minute)},
			{ID: "R2", ItemID: "I2", RunnerID: "other-releaser", LeaseUntil: now.Add(10 * time.Minute)},
		},
		Flags: []flow.Flag{
			{ID: "F7", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, Ask: flow.AskDecide, Owner: "lee", Question: "Confirm rollout window"},
			{ID: "F8", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I3"}, Ask: flow.AskVerify, Owner: "pat", Question: "Sign off on the release"},
			{ID: "F9", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I4"}, Ask: flow.AskDecide, Owner: "lee", Question: "Confirm release timing"},
		},
	}
	unclaimed := flow.ReleaseWait{Kind: "unclaimed", Text: "No release runner is dispatching for this workstream"}
	for index, wait := range []flow.ReleaseWait{
		{Kind: "run", RunID: "R1", Runner: "team-releaser", Text: "Release run R1 by team-releaser"},
		{Kind: "run", RunID: "R2", Runner: "other-releaser", Text: "Release run R2 by other-releaser"},
		{Kind: "verify", FlagID: "F8", Owner: "pat", Text: "Verify ask F8 waiting on pat"},
		unclaimed, unclaimed,
	} {
		id, sliceID := fmt.Sprintf("I%d", index+1), fmt.Sprintf("I%d.1", index+1)
		snapshot.Items = append(snapshot.Items, flow.Item{ID: id, Workstream: "example", Status: flow.ItemReleasing,
			Title: "Release item " + id, Owner: "pat", HoldsRelease: true, Slices: []string{sliceID},
			ReleaseRunID: wait.RunID, ReleaseSignoff: wait.FlagID, ReleaseWait: &wait})
		snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: sliceID, ItemID: id, Status: flow.SliceMerged, Title: "Merged slice"})
	}
	snapshot.Items = append(snapshot.Items, flow.Item{ID: "I6", Workstream: "example", Status: flow.ItemExecuting, Title: "Execute item", Slices: []string{"I6.1"}})
	snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: "I6.1", ItemID: "I6", Status: flow.SliceStalled, Title: "Stalled slice", StalledAt: now})
	return snapshot
}

func TestBoardPageReleaseWaitCards(t *testing.T) {
	boardBrowserPath(t)
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, boardReleaseWaitBoard()))
	page.open("/?workstream=example")
	for _, card := range []struct{ id, line string }{
		{"I1", "Release run R1 by team-releaser"},
		{"I2", "Release run R2 by other-releaser"},
		{"I3", "Verify ask F8 waiting on pat"},
		{"I4", "No release runner is dispatching for this workstream"},
		{"I5", "No release runner is dispatching for this workstream"},
	} {
		selector := fmt.Sprintf(`[data-stage="release"] [data-card][data-id="%s"]`, card.id)
		page.check(fmt.Sprintf(`(() => {
			const card = document.querySelector(%q);
			const lines = card?.querySelectorAll('.release-wait');
			return lines?.length === 1 && lines[0].innerText === %q && card.innerText.includes(%q);
		})()`, selector, card.line, card.line))
	}
	page.check(`!document.querySelector('[data-card][data-id="I2"] .release-wait').innerText.includes('F7')`)
	page.check(`document.querySelector('[data-card][data-kind="slice"][data-id="I6.1"]') &&
		!document.querySelector('[data-card][data-kind="slice"] .release-wait')`)
}

func TestBoardPageReleaseWaitNextStep(t *testing.T) {
	boardBrowserPath(t)
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, boardReleaseWaitBoard()))
	const nextStep = `Array.from(document.querySelectorAll('[role="dialog"] section')).find(section => section.querySelector('h3')?.textContent === 'Next step')`
	for _, step := range []struct{ id, explanation, command, alternative string }{
		{"I1", "Release run R1 by team-releaser", "metronome release-done I1", ""},
		{"I2", "Release run R2 by other-releaser", "metronome release-done I2", ""},
		{"I3", "Verify ask F8 waiting on pat", `metronome answer F8 "Signed off"`, "metronome release-done I3"},
		{"I4", "Waiting for lee to answer F9.", `metronome answer F9 "ANSWER"`, "metronome release-done I4"},
		{"I5", "No release runner is dispatching for this workstream", "metronome next --stage release --runner NAME --item I5", "metronome release-done I5"},
	} {
		page.open("/items/" + step.id + "?workstream=example")
		page.waitFor(nextStep)
		page.check(fmt.Sprintf(`(%s).querySelector('h3 + p')?.textContent === %q`, nextStep, step.explanation))
		page.check(fmt.Sprintf(`(%s).querySelector('pre code')?.textContent === %q`, nextStep, step.command))
		page.check(fmt.Sprintf(`((%s).querySelectorAll('pre code')[1]?.textContent ?? '') === %q`, nextStep, step.alternative))
		if step.id == "I4" {
			page.key("Escape")
			page.waitFor(`!document.querySelector('[role="dialog"]')`)
			page.check(`document.querySelector('[data-card][data-id="I4"] .release-wait')?.innerText ===
				'No release runner is dispatching for this workstream'`)
		}
	}
}

func TestBoardPageBadges(t *testing.T) {
	boardBrowserPath(t)
	handler, requests := observeBoardRequests(t, boardBadgeServer(t, nil))
	page := openBoardBrowser(t, handler)
	page.open("/?workstream=example")
	reads := requests.apiReads()
	const expiring = `document.querySelector('.lease-expiring [data-id="I2"] .lease-countdown').textContent`
	page.check(`(() => {
		const expired = document.querySelector('.lease-expired [data-id="I4.1"]');
		const healthy = document.querySelector('[data-id="I3"]');
		return /expired .+ ago · stale$/.test(expired.querySelector('.lease-countdown').textContent) &&
			expired.querySelector('[data-tone="danger"]').textContent === 'Stale lease' &&
			` + expiring + `.endsWith(' left · expiring') && healthy.querySelector('.lease-countdown').textContent.endsWith(' left') &&
			!healthy.closest('.lease-expiring, .lease-expired');
	})()`)
	countdown := page.eval(expiring)
	page.waitFor(expiring + ` !== ` + string(countdown))
	if got := len(requests.apiReads()); got != len(reads) {
		t.Errorf("countdown caused API reads: %d -> %d", len(reads), got)
	}
	for _, badge := range []struct{ id, tone, label string }{
		{"I3", "info", "1/1 slices merged"}, {"I4.1", "info", "claimed by team-runner · R1"},
		{"I4.1", "danger", "Stale lease"}, {"I4.2", "warn", "Stalled "}, {"I4.2", "warn", "Rework: checks failed"},
		{"I5.1", "info", "Checks not recorded"}, {"I5.2", "ok", "Checks passed"}, {"I5.2", "ok", "Ready to merge"},
		{"I5.3", "danger", "Checks failed"}, {"I5.2", "warn", "2 asks"},
	} {
		selector := fmt.Sprintf(`[data-id="%s"] [data-tone="%s"]`, badge.id, badge.tone)
		expect := `chip.textContent === ` + strconv.Quote(badge.label)
		if badge.label == "Stalled " {
			expect = `chip.textContent.startsWith('Stalled ') && chip.textContent.endsWith(' ago')`
		}
		page.check(fmt.Sprintf(`Array.from(document.querySelectorAll(%q)).some(chip => {
			const probe = document.createElement('span');
			probe.style.color = 'var(--%s)';
			document.body.append(probe);
			const toneMatches = getComputedStyle(chip).color === getComputedStyle(probe).color;
			probe.remove();
			return (%s) && toneMatches;
		})`, selector, badge.tone, expect))
	}
	for _, stage := range []struct{ name, kind, ids string }{
		{"ready", "item", "I1"}, {"plan", "item", "I2"}, {"execute", "slice", "I4.1,I4.2"},
		{"review", "slice", "I5.1,I5.2,I5.3"}, {"release", "item", "I3"},
	} {
		page.check(fmt.Sprintf(`(() => {
			const cards = Array.from(document.querySelectorAll(%q));
			return cards.map(card => card.dataset.id).join(',') === %q && cards.every(card => card.dataset.kind === %q);
		})()`, `[data-stage="`+stage.name+`"] [data-card]`, stage.ids, stage.kind))
	}
	for _, scheme := range []string{"light", "dark"} {
		page.media(scheme)
		checkBoardToneContrast(page, scheme)
	}
	page.focus("#me")
	page.typeText("pat")
	page.key("Enter")
	page.waitFor(`localStorage.getItem('metronome.me') === 'pat'`)
	boardSetView(page, "/?filter=mine")
	page.waitFor(`document.querySelector('.my-work [data-id="I4"]')?.textContent.includes('claimed by team-runner · R1')`)
	page.check(`(() => {
		const article = document.querySelector('.my-work [data-id="I5"]').closest('article');
		const chips = [...article.querySelectorAll('[data-tone]:not([data-card] [data-tone])')];
		return chips.map(chip => chip.dataset.tone + ':' + chip.textContent).join(',') ===
			'info:Checks not recorded,ok:Checks passed,ok:Ready to merge,danger:Checks failed' && article.innerText.includes('for @pat');
	})()`)
}

func TestBoardPageLiveUpdates(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ctx := t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat",
		Slices: []flow.SliceSpec{{Title: "Example slice", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	svc := api.NewService()
	svc.Brand(boardBrand())
	svc.Ready(eng, storage)
	requests := make(map[string]int)
	var whoamiStatus int
	var lock sync.Mutex
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/whoami" {
			recorder := httptest.NewRecorder()
			svc.ServeHTTP(recorder, r)
			lock.Lock()
			whoamiStatus = recorder.Code
			lock.Unlock()
			response := recorder.Result()
			defer response.Body.Close()
			for key, values := range response.Header {
				w.Header()[key] = values
			}
			w.WriteHeader(response.StatusCode)
			_, _ = w.Write(recorder.Body.Bytes())
		} else {
			svc.ServeHTTP(w, r)
		}
		lock.Lock()
		requests[r.Method+" "+r.URL.Path]++
		lock.Unlock()
	}))
	page.open("/?workstream=default")
	page.check(`document.querySelector('[aria-label="Ready: 0 of 10 used"]') &&
		document.querySelector('[aria-label="Execute: 0 of 5 used"]') && document.querySelector('[data-id="I1.1"]')`)
	origin := page.eval(`performance.timeOrigin`)
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-2", Title: "New work", Owner: "pat"}}))
	ok(eng.Claim(ctx, "pat", "", "team-runner", "default", "I1.1"))
	const updated = `document.querySelector('[data-id="I2"]')?.textContent.includes('New work') &&
		document.querySelector('[data-id="I1.1"]')?.textContent.includes('claimed by team-runner') &&
		document.querySelector('[aria-label="Ready: 1 of 10 used"]') && document.querySelector('[aria-label="Execute: 1 of 5 used"]')`
	deadline := time.Now().Add(15 * time.Second)
	for string(page.eval(`Boolean(`+updated+`)`)) != "true" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	page.check(`performance.timeOrigin === ` + string(origin) + ` && ` + updated)
	lock.Lock()
	defer lock.Unlock()
	if requests["GET /"] != 1 || requests["GET /v1/board"] < 2 {
		t.Errorf("expected one navigation and at least two board reads: %v", requests)
	}
	if requests["GET /v1/whoami"] != 1 || whoamiStatus != http.StatusOK {
		t.Errorf("expected one successful whoami: %v, status %d", requests, whoamiStatus)
	}
	for request := range requests {
		if request != "GET /" && request != "GET /favicon.svg" && request != "GET /v1/board" && request != "GET /v1/events" && request != "GET /v1/whoami" &&
			!strings.HasPrefix(request, "GET /assets/") && !strings.HasPrefix(request, "GET /brand/") {
			t.Errorf("unexpected request: %s", request)
		}
	}
}

func TestBoardPageHeld(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ctx := t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example work", Owner: "pat",
		Slices: []flow.SliceSpec{{Title: "Example slice", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	raised, err := eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskAnswer, "Ready to start?", "pat")
	ok(raised, err)
	var hold struct {
		ID string `json:"flag_id"`
	}
	if err := json.Unmarshal(raised.Events[0].Data, &hold); err != nil || hold.ID == "" {
		t.Fatal(raised.Events, err)
	}
	svc := api.NewService()
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, svc)
	page.open("/?workstream=default")
	const card = `document.querySelector('[data-kind="slice"][data-id="I1.1"]')`
	page.waitFor(fmt.Sprintf(`%s?.textContent.includes(%q)`, card, "held: "+hold.ID+" waiting on pat"))
	ok(eng.ResolveFlag(ctx, "pat", "", hold.ID, "go ahead"))
	page.waitFor(card + ` && !` + card + `.textContent.includes('held:')`)
	page.open("/items/I1")
	const nextStep = `Array.from(document.querySelectorAll('[role="dialog"] section')).find(section => section.querySelector('h3')?.textContent === 'Next step')`
	page.waitFor(`(` + nextStep + `)?.querySelector('pre code')?.textContent === 'metronome next --runner NAME --slice I1.1'`)
}

func TestBoardPageReviewRead(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := humanReviewFixture(t)
	handler := api.Handler(eng)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(handler)}
	req := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	const part = "activity.review_threads"
	req.Parts = []api.ReviewReadPart{{Part: part, Read: 100, Total: 250, Reason: "not reached", ObservedAt: req.HeadSeenAt}}
	if err := client.Post(t.Context(), reviewReadPath, "gap", req, nil); err != nil {
		t.Fatal(err)
	}
	page := openBoardBrowser(t, handler)
	page.open("/?workstream=default")
	const card = `[data-kind="slice"][data-id="I1.1"] [data-review-read]`
	const dialog = `[role="dialog"] [data-review-read]`
	const note = "review data incomplete: acme/app#7 · activity.review_threads 100/250 (not reached)"
	page.waitFor(fmt.Sprintf(`document.querySelector(%q)?.textContent === %q`, card, note))
	page.open("/items/I1")
	page.waitFor(fmt.Sprintf(`document.querySelector(%q)?.textContent === %q`, dialog, note))
	req.Parts = []api.ReviewReadPart{{Part: part, Complete: true, ObservedAt: req.HeadSeenAt.Add(time.Second)}}
	if err := client.Post(t.Context(), reviewReadPath, "clear", req, nil); err != nil {
		t.Fatal(err)
	}
	page.open("/items/I1")
	page.waitFor(fmt.Sprintf(`document.querySelector('[role="dialog"]') && !document.querySelector(%q)`, dialog))
}

func TestBoardPageReviewHold(t *testing.T) {
	boardBrowserPath(t)
	for _, command := range []string{"/metronome fix", "/example rework", ""} {
		for _, postCommand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/post=%t", command, postCommand), func(t *testing.T) {
				eng, req, _ := reviewHoldBoardFixture(t)
				boardRequireResult(t)(eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{Command: new(command)}))
				handler := api.Handler(eng)
				client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(handler)}
				if err := client.Post(t.Context(), "/v1/github/review-hold", req.RequestID(), req, nil); err != nil {
					t.Fatal(err)
				}
				page := openBoardBrowser(t, handler)
				page.open("/?workstream=default")
				const card = `document.querySelector('[data-kind="slice"][data-id="I1.1"] [data-review-hold]')`
				hint := flow.ReviewHoldReleaseHint(command)
				page.waitFor(fmt.Sprintf(`%s?.textContent.includes(%q) && %s?.textContent.includes(%q)`, card, req.Reason, card, hint))
				page.check(`!` + card + `.querySelector('a') && !document.querySelector('[data-kind="slice"][data-id="I1.1"] a a')`)
				if postCommand {
					req.Gen++
					req.Reason = flow.ReviewThreadsAfterCommandReason(req.Threads)
					if err := client.Post(t.Context(), "/v1/github/review-hold", req.RequestID(), req, nil); err != nil {
						t.Fatal(err)
					}
					boardRefresh(page)
					page.waitFor(fmt.Sprintf(`%s?.textContent.includes(%q)`, card, req.Reason))
					page.check(`(` + card + `.textContent.match(/app.go:12/g) || []).length === 1`)
				}
				if command == "" {
					page.check(`!` + card + `.textContent.includes('or post ')`)
				}
				page.open("/items/I1")
				page.waitFor(fmt.Sprintf(`document.querySelector('[role="dialog"] [aria-label="Review threads"] a')?.href === %q`, req.Threads[0].URL))
				const nextStep = `Array.from(document.querySelectorAll('[role="dialog"] section')).find(section => section.querySelector('h3')?.textContent === 'Next step')`
				page.waitFor(fmt.Sprintf(`(%s)?.textContent.includes(%q) && (%s)?.textContent.includes(%q)`, nextStep, hint, nextStep, req.Reason))
			})
		}
	}
}

func TestBoardPageUnroutable(t *testing.T) {
	boardBrowserPath(t)
	for _, failing := range []bool{false, true} {
		t.Run(fmt.Sprint(failing), func(t *testing.T) {
			eng, storage := boardEngine(t)
			now := time.Now().UTC()
			boardRequireResult(t)(eng.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Review: new(40)}))
			head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
			first := "<b>literal</b>" + strings.Repeat("x", 242)
			second := strings.Repeat("y", 256)
			var observations []flow.PRRouteObservation
			for number := 1; number <= 21; number++ {
				key := fmt.Sprintf("acme/routing#%d", number)
				boardRequireResult(t)(eng.AdoptPR(t.Context(), "instance", "", flow.Adoption{Workstream: "default", Repo: "acme/routing", HeadRepo: "acme/routing", Number: number, Branch: fmt.Sprintf("example-%d", number), HeadSHA: head, Author: "pat", Title: "Example"}))
				reason := fmt.Sprintf("no owner %d", number)
				if number == 1 {
					reason = first
				}
				if number == 2 {
					reason = second
				}
				observations = append(observations, flow.PRRouteObservation{PR: key, Head: head, Base: base, State: "open", Routed: &flow.PRRouted{PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &flow.PRUnroutable{Reason: reason}}})
			}
			boardRequireResult(t)(eng.ObservePRRoutes(t.Context(), "instance", observations))
			preview, err := eng.TeamNotifyUnroutable(time.Time{}, nil, nil, 20)
			if err != nil {
				t.Fatal(err)
			}
			health := supervise.NewHealth(nil, nil)
			loop := supervise.Loop{Name: "team notify", Kind: "team_notify", Every: time.Hour, Round: func(ctx context.Context) error {
				supervise.ReporterFrom(ctx).TeamNotifyUnroutable(&preview)
				if failing {
					return errors.New("route failed")
				}
				return nil
			}}
			supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
			svc := api.NewService()
			svc.Health(health)
			svc.TeamNotifyScope(now.Add(-time.Hour), nil)
			svc.Ready(eng, storage)
			page := openBoardBrowser(t, svc)
			page.open("/?workstream=default")
			page.waitFor(fmt.Sprintf(`document.querySelector('.loop-health')?.textContent.includes(%q) && document.querySelector('.loop-health')?.textContent.includes(%q)`, "acme/routing#1 (aaaaaaa..bbbbbbb): "+first, "acme/routing#2 (aaaaaaa..bbbbbbb): "+second))
			page.check(`!document.querySelector('.loop-health b') && !document.querySelector('.loop-health').textContent.includes('no owner 21')`)
			page.eval(`Array.from(document.querySelectorAll('.loop-health button')).find(button => button.textContent === 'Show more').click()`)
			page.waitFor(`document.querySelector('.loop-health')?.textContent.includes('acme/routing#21 (aaaaaaa..bbbbbbb): no owner 21')`)
		})
	}
}

func TestBoardPageLoopHealthHeld(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	health := supervise.NewHealth(time.Now, nil)
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, nil)
	loop := supervise.Loop{Name: "github poll", Kind: "github_poll", Every: time.Hour, Round: func(context.Context) error {
		return errors.New("1 problem(s) in this poll round; held: 1 on unknown (I1.1: review activity unavailable); first: read failed")
	}}
	supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		return context.Canceled
	}})
	page := openBoardBrowser(t, svc)
	page.open("/?workstream=default")
	page.waitFor(`document.querySelector('.loop-health')?.textContent.includes('held: 1 on unknown (I1.1: review activity unavailable); first: read failed')`)
}

func TestBoardPageMergeHold(t *testing.T) {
	boardBrowserPath(t)
	eng, req := mergeHoldBoardFixture(t)
	health := supervise.NewHealth(time.Now, nil)
	supervise.Run(t.Context(), []supervise.Loop{{Name: "github poll", Kind: "github_poll", Every: time.Hour, Round: func(ctx context.Context) error {
		reporter := supervise.ReporterFrom(ctx)
		reporter.MergeHoldCount(1)
		reporter.Summarize("recorded 1; 1 merge hold")
		return nil
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	if err := client.Post(t.Context(), "/v1/github/merge-hold", "hold", req, nil); err != nil {
		t.Fatal(err)
	}
	page := openBoardBrowser(t, svc)
	page.open("/?workstream=default")
	for _, card := range []string{`[data-card][data-id="I2.1"]`, `[data-card][data-id="I2"]`} {
		page.waitFor(fmt.Sprintf(`document.querySelector(%q)?.closest('article')?.textContent.includes('Merge held: waits on #1')`, card))
		page.check(fmt.Sprintf(`!document.querySelector(%q).closest('article').textContent.includes('Ready to merge')`, card))
	}
	page.click(`[data-key="health:toggle"]`)
	page.waitFor(`document.querySelector('.loop-health')?.textContent.includes('1 merge hold')`)
	page.open("/items/I2?workstream=default")
	const nextStep = `Array.from(document.querySelectorAll('[role="dialog"] section')).find(section => section.querySelector('h3')?.textContent === 'Next step')`
	page.waitFor(`(` + nextStep + `)?.textContent.includes('Merge held: waits on #1')`)
	page.check(`!document.querySelector('[role="dialog"]').textContent.includes('Ready to merge')`)
}

func TestBoardPageDialogFitsLongContent(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	svc := api.NewService()
	svc.Ready(eng, storage)
	snapshot := boardBadgeBoard()
	snapshot.Items = append(snapshot.Items, flow.Item{ID: "I9", Workstream: "example", Status: flow.ItemReady, Owner: "pat",
		Ref:    "bt-pattern:378524cf-4885-456e-bf91-a01121249749",
		Title:  "Transaction searches hit a row cap",
		Intent: "Evidence: https://example.test/p/Agentic%20Platform%20Traces/378524cf-4885-456e-bf91-a01121249749/spans/0123456789abcdef0123456789abcdef",
		Labels: []string{"example"}})
	snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: "I9.1", ItemID: "I9", Title: "Example slice", Status: flow.SliceQueued})
	snapshot.Flags = append(snapshot.Flags, flow.Flag{ID: "F9", Subject: flow.Subject{Kind: flow.SubjectItem, ID: "I9"},
		Ask: flow.AskAnswer, Owner: "pat", Question: "Example question?"})
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(snapshot); err != nil {
				t.Error(err)
			}
			return
		}
		svc.ServeHTTP(w, r)
	}))
	page.open("/items/I9?workstream=example")
	page.waitFor(`document.querySelector('#detail-title')?.textContent.includes('Transaction searches hit a row cap')`)
	page.check(`(() => {
		const paper = document.querySelector('[role="dialog"]');
		const label = [...paper.querySelectorAll('a')].find(link => link.textContent === 'example' && link.href.includes('label=example'));
		const cards = [...paper.querySelectorAll('section')].filter(section => ['Slices', 'Asks'].includes(section.querySelector('h3')?.textContent))
			.flatMap(section => [...section.querySelectorAll(':scope > ul > li')]);
		return paper.scrollWidth <= paper.clientWidth && paper.scrollLeft === 0 && window.scrollX === 0 &&
			label && parseFloat(getComputedStyle(label).borderRadius) >= 20 && cards.length === 2 &&
			cards.every(card => getComputedStyle(card).borderTopStyle === 'solid' && parseFloat(getComputedStyle(card).paddingTop) > 0) &&
			[...paper.querySelectorAll('*')].every(e => e.getBoundingClientRect().right <= paper.getBoundingClientRect().right + 1);
	})()`)
}

func TestBoardPageReducedMotion(t *testing.T) {
	boardBrowserPath(t)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	inner := boardBadgeServer(t, nil)
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(release)

	const spinner = `document.querySelector('[aria-label="Loading board"]')`
	const animation = spinner + ` && getComputedStyle(` + spinner + `).animationName`
	page.reducedMotion(true)
	page.navigate("/?workstream=example")
	page.waitFor(animation + ` === 'none'`)
	page.reducedMotion(false)
	page.waitFor(animation + ` !== 'none'`)
	release()
	page.waitFor(`document.getElementById('updated')?.textContent.startsWith('Last updated')`)

	page.reducedMotion(true)
	page.open("/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Ready item')`)
	const transitions = `(reduced => {
		const selectors = ['.MuiDialog-container', '.MuiBackdrop-root', '[data-tone].MuiChip-root'];
		return selectors.every(selector => {
			const element = document.querySelector(selector);
			if (!element) return false;
			const durations = getComputedStyle(element).transitionDuration.split(',').map(entry => {
				const duration = entry.trim();
				return parseFloat(duration) / (duration.endsWith('ms') ? 1000 : 1);
			});
			return reduced ? durations.every(duration => duration === 0) : durations.some(duration => duration > 0);
		});
	})`
	page.waitFor(transitions + `(true)`)
	page.reducedMotion(false)
	page.waitFor(transitions + `(false)`)
}

func TestBoardPageDialog(t *testing.T) {
	boardBrowserPath(t)
	page := openBoardBrowser(t, boardBadgeServer(t, nil))
	const board = "/?workstream=example"
	const card = `[data-id="I1"]`
	const opened = `document.querySelector('[role="dialog"]')?.textContent.includes('Ready item')`
	const restored = `!document.querySelector('[role="dialog"]') && location.pathname + location.search === '/?workstream=example' &&
		document.activeElement === document.querySelector('[data-id="I1"]')`
	page.open(board)
	for _, dismiss := range []func(){func() { page.key("Escape") }, func() { boardClickAt(page, 5, 5) }} {
		page.focus(card)
		page.key("Enter")
		page.waitFor(opened + ` && location.pathname + location.search === '/items/I1?workstream=example'`)
		page.check(`document.querySelector('[role="dialog"]').textContent.includes('EX-1 · pat · ready')`)
		dismiss()
		page.waitFor(restored)
	}
	page.open("/items/I1")
	page.waitFor(opened)
	page.key("Escape")
	page.waitFor(restored)
}

func TestBoardPageThemeModeToggle(t *testing.T) {
	boardBrowserPath(t)
	defaultLight, defaultDark := boardThemeDefaults(t, "../../ui/src/theme-defaults.css")
	page := openBoardBrowser(t, boardBadgeServer(t, nil))
	page.media("light")
	page.open("/?workstream=example")
	bgProp := boardThemeProperty{"--bg", "body", "background-color", true}
	accentProp := boardThemeProperty{"--accent", `#workstreams a[aria-current="page"]`, "background-color", true}
	const nextDark = `document.getElementById('mode')?.textContent === 'Dark' && document.getElementById('mode')?.getAttribute('aria-label') === 'Switch to dark mode'`
	const nextLight = `document.getElementById('mode')?.textContent === 'Light' && document.getElementById('mode')?.getAttribute('aria-label') === 'Switch to light mode'`
	page.waitFor(`!document.documentElement.hasAttribute('data-theme') && ` + nextDark)
	page.waitFor(boardStyleCheck(t, bgProp, defaultLight))

	page.click("#mode")
	page.waitFor(`document.documentElement.getAttribute('data-theme') === 'dark' && localStorage.getItem('metronome.theme') === 'dark' && ` + nextLight)
	page.waitFor(boardStyleCheck(t, bgProp, defaultDark))
	page.waitFor(boardStyleCheck(t, accentProp, defaultDark))

	page.open("/?workstream=example")
	page.waitFor(`document.documentElement.getAttribute('data-theme') === 'dark' && ` + nextLight)
	page.waitFor(boardStyleCheck(t, bgProp, defaultDark))

	page.media("dark")
	page.click("#mode")
	page.waitFor(`document.documentElement.getAttribute('data-theme') === 'light' && localStorage.getItem('metronome.theme') === 'light' && ` + nextDark)
	page.waitFor(boardStyleCheck(t, bgProp, defaultLight))
	page.waitFor(boardStyleCheck(t, accentProp, defaultLight))
}

func TestBoardPageCollapsibleSectionsAndMeChips(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/")
	page.waitFor(`document.getElementById('tiles')?.textContent.includes('In review') &&
		!document.getElementById('tiles')?.textContent.includes('Open asks') &&
		document.querySelector('#attention h2')?.textContent === 'Needs attention' &&
		Boolean(document.querySelector('#attention a[data-key^="attention-preview:"]')) &&
		document.querySelector('[data-key="attention:toggle"]')?.getAttribute('aria-expanded') === 'false' &&
		document.querySelector('[data-key="attention:toggle"]')?.getAttribute('aria-label') === 'Show needs attention' &&
		document.querySelector('[data-key="attention:toggle"]')?.getAttribute('aria-controls') === 'attention-list' &&
		!document.querySelector('#attention ul') &&
		document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-expanded') === 'false' &&
		document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-label') === 'Show recent activity' &&
		document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-controls') === 'events-list' &&
		!document.querySelector('#events ol')`)

	page.click(`#attention a[data-key^="attention-preview:"]`)
	page.waitFor(`Boolean(document.querySelector('[role="dialog"]'))`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)

	page.open("/")
	page.click(`#attention h2`)
	page.waitFor(`document.querySelector('[data-key="attention:toggle"]')?.getAttribute('aria-expanded') === 'true' &&
		document.querySelector('[data-key="attention:toggle"]')?.getAttribute('aria-label') === 'Hide needs attention' &&
		document.querySelectorAll('#attention-list a').length > 0`)
	page.click(`#events h2`)
	page.waitFor(`document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-expanded') === 'true' &&
		document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-label') === 'Hide recent activity' &&
		document.querySelectorAll('#events-list ol li').length > 0`)

	page.focus("#me")
	page.typeText("  pat, , sam , lee,  ")
	page.key("Enter")
	page.waitFor(`[...document.querySelectorAll('#me-chips .MuiChip-label')].map(node => node.textContent).join('|') === 'pat|sam|lee' &&
		localStorage.getItem('metronome.me') === 'pat, , sam , lee,'`)
	page.click(`#me-chips .MuiChip-root:nth-of-type(2) .MuiChip-deleteIcon`)
	page.waitFor(`document.querySelectorAll('#me-chips .MuiChip-root').length === 2 &&
		document.getElementById('me')?.value === 'pat, lee' &&
		localStorage.getItem('metronome.me') === 'pat, lee'`)
	for range 2 {
		page.click(`#me-chips .MuiChip-deleteIcon`)
	}
	page.waitFor(`!document.querySelector('#me-chips .MuiChip-root') && document.querySelector('#me').value === '' &&
		localStorage.getItem('metronome.me') === null`)
}

func TestBoardPageRailPreferences(t *testing.T) {
	boardBrowserPath(t)
	eng, _, _, _, _ := boardPageFixture(t)
	page := openBoardBrowser(t, api.Handler(eng))
	page.viewport(1440, 900)
	page.open("/")
	const shown = `document.querySelector('#rail') && document.querySelector('#rail-toggle[aria-expanded="true"]').textContent === 'Hide rail'`
	const hidden = `!document.querySelector('#rail') && document.querySelector('#rail-toggle[aria-expanded="false"]').textContent === 'Workstreams'`
	const savedHidden = `localStorage.getItem('metronome.rail') === 'hidden'`
	const savedOpen = `localStorage.getItem('metronome.rail') === 'open'`
	page.check(shown + ` && localStorage.getItem('metronome.rail') === null`)
	page.click("#rail-toggle")
	page.waitFor(hidden + ` && ` + savedHidden)
	page.key("/")
	page.waitFor(shown + ` && ` + savedOpen + ` && document.activeElement.id === 'search'`)
	page.click("#rail-toggle")
	page.open("/")
	page.check(hidden + ` && ` + savedHidden)
	page.key("/")
	page.waitFor(shown + ` && document.activeElement.id === 'search'`)
	page.click("#rail-toggle")
	boardSetView(page, "/?filter=mine")
	page.waitFor(`document.querySelector('[data-key="overview:set-me"]')`)
	page.click(`[data-key="overview:set-me"]`)
	page.waitFor(shown + ` && document.activeElement.id === 'me'`)
	page.typeText("pat")
	page.key("Enter")
	page.eval(`localStorage.setItem('metronome.favorites', '["example"]');
		localStorage.setItem('metronome.rail', 'hidden');
		window.dispatchEvent(new StorageEvent('storage', {key: 'metronome.rail', newValue: 'hidden'})); true`)
	page.waitFor(hidden)
	page.click("#rail-toggle")
	page.waitFor(shown + ` && ` + savedOpen + ` && document.querySelector('#me').value === 'pat' &&
		localStorage.getItem('metronome.favorites') === '["example"]'`)
	page.open("/")
	page.check(shown + ` && ` + savedOpen)
	page.click("#rail-toggle")
	page.viewport(390, 844)
	page.open("/")
	page.check(hidden + ` && ` + savedHidden)
	page.click("#rail-toggle")
	page.waitFor(`document.querySelector('#rail') && document.querySelector('#rail-toggle[aria-expanded="true"]')`)
	page.key("Escape")
	page.waitFor(hidden + ` && ` + savedHidden)
	page.key("/")
	page.waitFor(`document.querySelector('#rail') && document.activeElement.id === 'search' && ` + savedHidden)
}

func TestBoardPageActivityDisclosureRefresh(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ctx := t.Context()
	ok := boardRequireResult(t)
	ok(eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{}))
	ok(eng.SyncBacklog(ctx, "pat", "", "example", []flow.BacklogItem{
		{Ref: "EX-1", Title: "Matching item", Owner: "pat", Labels: []string{"example"}},
		{Ref: "EX-2", Title: "Excluded item", Owner: "pat"},
	}))
	raise := func(item, question string) {
		t.Helper()
		ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: item}, flow.AskAnswer, question, "lee"))
	}
	for index := range 32 {
		raise("I1", fmt.Sprintf("Matching question %02d", index))
	}
	latest := eng.EventsAfter(eng.LastSeq()-1, 1)[0].At.Format(time.RFC3339Nano)
	raise("I2", "Newer excluded question")
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/?label=example")
	const attention = `[data-key="attention:toggle"]`
	const events = `[data-key="events:toggle"]`
	page.check(fmt.Sprintf(`document.querySelector('#events button[aria-expanded="false"]') &&
		document.querySelector('#events time').dateTime === %q && document.querySelector('#events').textContent.includes('33 events') &&
		document.querySelector('#attention button[aria-expanded="false"]') &&
		document.querySelector('#attention [data-key^="attention-preview:"]').textContent.includes('F1 needs an answer')`, latest))
	page.click(attention)
	page.click(events)
	const visibleRows = `document.querySelectorAll('#events-list li').length === 30 &&
		document.querySelector('#events-list').textContent.includes('could not be placed in this view') &&
		!document.querySelector('#events-list').textContent.includes('Newer excluded question')`
	page.waitFor(visibleRows + ` && document.querySelectorAll('#attention-list li').length === 32`)
	raise("I1", "New matching question while open")
	boardRefresh(page)
	page.waitFor(visibleRows + ` && document.querySelectorAll('#attention-list li').length === 33 &&
		document.querySelector('#events-list li').textContent.includes('New matching question while open') &&
		document.querySelector('#events button[aria-expanded="true"]') && document.querySelector('#attention button[aria-expanded="true"]')`)
	page.click(attention)
	page.click(events)
	raise("I1", "New matching question while closed")
	boardRefresh(page)
	page.waitFor(`document.querySelector('#events').textContent.includes('35 events') &&
		document.querySelector('#attention').textContent.includes('34 waiting') &&
		document.querySelector('#events button[aria-expanded="false"]') && document.querySelector('#attention button[aria-expanded="false"]') &&
		!document.querySelector('#attention-list, #events-list')`)
	page.open("/?workstream=example&label=other")
	page.waitFor(`document.querySelector('#events button[aria-expanded="false"]') && document.querySelector('#events').textContent.includes('No matching events')`)
	page.click(events)
	page.waitFor(`document.querySelector('#events-list').textContent.includes('No matching events') &&
		document.querySelector('#events-list').textContent.includes('could not be placed in this view') && !document.querySelector('#events ol, #events time')`)
	boardSetView(page, "/?workstream=default")
	page.waitFor(`document.querySelector('#events').textContent.match(/No matching events/g)?.length === 1 &&
		!document.querySelector('#events button, #events-list')`)
	boardSetView(page, "/?workstream=example&label=other")
	page.waitFor(`document.querySelector('#events button[aria-expanded="true"]') &&
		document.querySelector('#events-list').textContent.includes('could not be placed in this view')`)
}

func TestBoardPageWorkstreamGroups(t *testing.T) {
	boardBrowserPath(t)
	ctx := t.Context()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(ctx, cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.CreateWorkstream(ctx, "pat", "", "billing", flow.PartialLimits{}))
	must(eng.CreateWorkstream(ctx, "sam", "", "search", flow.PartialLimits{}))
	must(eng.CreateWorkstream(ctx, "pat", "", "c", flow.PartialLimits{}))
	must(eng.CreateWorkstream(ctx, "pat", "", "b-c", flow.PartialLimits{}))
	must(eng.SetWorkstreamGroups(ctx, "pat", "", "billing", []string{"pat", "platform"}))
	must(eng.SetWorkstreamGroups(ctx, "sam", "", "search", []string{"platform", "ungrouped"}))
	must(eng.SetWorkstreamGroups(ctx, "pat", "", "c", []string{"a-b"}))
	must(eng.SetWorkstreamGroups(ctx, "pat", "", "b-c", []string{"a"}))
	must(eng.SyncBacklog(ctx, "pat", "", "billing", []flow.BacklogItem{{Ref: "ACME-1", Title: "Billing work", Owner: "pat"}}))
	must(eng.SyncBacklog(ctx, "sam", "", "search", []flow.BacklogItem{{Ref: "ACME-2", Title: "Search work", Owner: "sam"}}))
	must(eng.SyncBacklog(ctx, "operator", "", "default", []flow.BacklogItem{{Ref: "ACME-3", Title: "Default work", Owner: "lee"}}))
	must(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskDecide, "Ship billing?", "pat"))
	must(eng.RaiseFlag(ctx, "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I3"}, flow.AskDecide, "Ship default?", "lee"))

	clock := func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "intake c", Workstream: "c", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("synced")
			return nil
		}},
		{Name: "intake b-c", Workstream: "b-c", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("synced")
			return nil
		}},
	}
	health.Register(loops)
	supervise.Run(ctx, loops, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, nil)

	page := openBoardBrowser(t, svc)
	page.open("/")
	page.waitFor(`Array.from(document.querySelectorAll('#workstreams .rail-group')).map(el => el.dataset.group).join(',') === 'a,a-b,pat,platform,ungrouped,' &&
		document.querySelectorAll('.rail-group[data-group="pat"] .finder-link').length === 1 &&
		document.querySelectorAll('.rail-group[data-group="platform"] .finder-link').length === 2 &&
		document.querySelectorAll('.overview-group').length === 6 &&
		document.querySelectorAll('.overview-group[data-group="platform"] .overview-card').length === 2 &&
		document.querySelectorAll('.overview-group[data-group="pat"] .overview-card[data-workstream="billing"]').length === 1 &&
		Boolean(document.getElementById('finder-health:group:a-b:c')) &&
		Boolean(document.getElementById('finder-health:group:a:b-c')) &&
		document.getElementById('finder-health:group:a-b:c') !== document.getElementById('finder-health:group:a:b-c')`)

	// Real group "ungrouped" and the Ungrouped section collapse independently without localStorage.
	page.click(`[data-group-toggle="group:ungrouped"]`)
	page.waitFor(`document.querySelector('[data-group-toggle="group:ungrouped"]')?.getAttribute('aria-expanded') === 'false' &&
		document.querySelector('[data-group-toggle="group:ungrouped"]')?.getAttribute('aria-controls') === 'rail-group-list:group:ungrouped' &&
		!document.getElementById('rail-group-list:group:ungrouped') &&
		document.querySelectorAll('.rail-group[data-group="ungrouped"] .finder-link').length === 0 &&
		document.querySelector('[data-group-toggle="ungrouped"]')?.getAttribute('aria-expanded') === 'true' &&
		Boolean(document.getElementById('rail-group-list:ungrouped')) &&
		document.querySelectorAll('.rail-group[data-group=""] .finder-link').length === 1 &&
		localStorage.getItem('metronome.collapsedGroups') === null`)

	page.click(`[data-group-toggle="group:platform"]`)
	page.waitFor(`document.querySelector('[data-group-toggle="group:platform"]')?.getAttribute('aria-expanded') === 'false' &&
		document.querySelectorAll('.rail-group[data-group="platform"] .finder-link').length === 0`)

	// Searching expands collapsed groups and pressing Enter deduplicates a workstream shown in two groups.
	page.focus("#search")
	page.typeText("billing")
	page.waitFor(`document.querySelectorAll('#workstreams [data-key^="ws:"].finder-link').length === 2`)
	page.key("Enter")
	page.waitFor(`location.search === '?workstream=billing' &&
		document.getElementById('view-title')?.textContent === 'billing' &&
		document.querySelector('[data-key="header-group:pat"]')?.textContent === 'pat' &&
		document.querySelector('[data-key="header-group:platform"]')?.textContent === 'platform'`)

	page.click(`[data-key="group:platform"]`)
	page.waitFor(`location.search === '?group=platform' &&
		document.getElementById('view-title')?.textContent === 'platform' &&
		document.title.startsWith('platform · ') &&
		document.querySelectorAll('.overview-card').length === 2 &&
		!document.querySelector('.overview-card[data-workstream="default"]') &&
		document.getElementById('tiles')?.textContent.includes('of 2 in group') &&
		document.getElementById('attention')?.textContent.includes('pat · F1 needs an answer') &&
		!document.getElementById('attention')?.textContent.includes('lee · F2')`)

	page.click(`[data-key="overview:billing"]`)
	page.waitFor(`location.search === '?workstream=billing'`)

	page.click(`[data-key="header-group:pat"]`)
	page.waitFor(`location.search === '?group=pat' &&
		document.getElementById('view-title')?.textContent === 'pat' &&
		document.querySelectorAll('.overview-card').length === 1 &&
		Boolean(document.querySelector('.overview-card[data-workstream="billing"]'))`)

	page.open("/?group=unknown")
	page.waitFor(`document.getElementById('view-title')?.textContent === 'unknown' &&
		document.getElementById('lanes')?.textContent.includes('No workstreams in group unknown')`)

	page.open("/?group=")
	page.waitFor(`location.search === '?group=' &&
		document.getElementById('lanes')?.textContent.includes('No group specified') &&
		Boolean(document.querySelector('[data-key="empty-group"]'))`)
}

func TestBoardPageWorkstreamGroupReviewers(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	svc := api.NewService()
	svc.Ready(eng, storage)
	now := time.Now().UTC().Truncate(time.Second)
	billingEvent := now.Add(-2 * time.Minute)
	events := []flow.Event{
		{Seq: 1, ID: "E1", Type: "item_added", At: billingEvent, Actor: "pat", Data: json.RawMessage(`{"item_id":"I1"}`)},
		{Seq: 2, ID: "E2", Type: "item_added", At: now.Add(-time.Minute), Actor: "lee", Data: json.RawMessage(`{"item_id":"I2"}`)},
		{Seq: 3, ID: "E3", Type: "item_updated", At: now, Actor: "pat", Data: json.RawMessage(`{"item_id":"I9"}`)},
	}
	snapshot := api.Board{
		LeaseSeconds: 900,
		Limits:       flow.Limits{PerApprover: 2},
		Usage:        flow.Usage{PerApprover: map[string]int{"rev-outside": 3, "rev-shared": 3}},
		Workstreams: []flow.WorkstreamView{
			{Name: "billing", Groups: []string{"platform", "team"}, Limits: flow.DefaultConfig().Limits.Stages(), Usage: flow.StageUsage{Execute: 1, Review: 2}},
			{Name: "default", Groups: []string{"example"}, Limits: flow.DefaultConfig().Limits.Stages(), Usage: flow.StageUsage{Review: 1}},
		},
		Items: []flow.Item{
			{ID: "I1", Ref: "ACME-1", Title: "Billing PR", Workstream: "billing", Status: flow.ItemExecuting, Owner: "pat", Labels: []string{"review"}},
			{ID: "I2", Ref: "ACME-2", Title: "Default PR", Workstream: "default", Status: flow.ItemExecuting, Owner: "lee", Labels: []string{"review"}},
			{ID: "I3", Ref: "ACME-3", Title: "Billing execution", Workstream: "billing", Status: flow.ItemExecuting, Owner: "pat"},
		},
		Slices: []flow.Slice{
			{ID: "I1.1", ItemID: "I1", Workstream: "billing", Title: "Billing slice", Status: flow.SliceInReview, HoldsReview: true, Approvers: []string{"rev-shared"}},
			{ID: "I2.1", ItemID: "I2", Workstream: "default", Title: "Default slice", Status: flow.SliceInReview, HoldsReview: true, Approvers: []string{"rev-outside"}},
			{ID: "I3.1", ItemID: "I3", Workstream: "billing", Title: "Running slice", Status: flow.SliceRunning, HoldsExecute: true, HoldsReview: true},
		},
		Runs:  []flow.Run{{ID: "R1", SliceID: "I3.1", RunnerID: "builder", LeaseUntil: now.Add(15 * time.Minute)}},
		Flags: []flow.Flag{},
	}
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(snapshot); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/events" {
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			entries := []flow.Event{}
			for _, event := range events {
				if event.Seq > after && len(entries) < limit {
					entries = append(entries, event)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(entries); err != nil {
				t.Error(err)
			}
			return
		}
		svc.ServeHTTP(w, r)
	}))

	const approvers = "Instance-wide approver load: rev-outside 3/2 over cap · rev-shared 3/2 over cap"
	checkTiles := func(workstreams, attention, running, review string) {
		t.Helper()
		page.waitFor(fmt.Sprintf(`Array.from(document.querySelectorAll('#tiles .tile'), tile =>
			Array.from(tile.children, node => node.textContent).join('|')).join(';') === %q`,
			"Workstreams|"+workstreams+";Needs attention|"+attention+";Running|"+running+"|0 ready across view;In review|"+review+"|"+approvers))
	}
	page.open("/")
	checkTiles("2|of 2 total", "2|2 over cap", "1", "2")
	page.check(`document.querySelectorAll('.overview-card[data-workstream="billing"]').length === 2`)

	page.open("/?group=platform")
	checkTiles("1|of 1 in group", "1|1 over cap", "1", "1")
	page.click(`[data-key="attention:toggle"]`)
	page.waitFor(`document.getElementById('attention-list')?.textContent === 'rev-shared · over reviewer cap (3/2)' &&
		document.getElementById('reviewers')?.textContent.includes('rev-outside 3/2 over cap') &&
		document.getElementById('reviewers')?.textContent.includes('rev-shared 3/2 over cap')`)
	page.waitFor(fmt.Sprintf(`document.querySelector('#events button[aria-expanded="false"]') &&
		document.getElementById('events').textContent.includes('1 event · latest') &&
		document.querySelector('#events time')?.dateTime === %q`, billingEvent.Format(time.RFC3339)))
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelectorAll('#events-list li').length === 1 &&
		document.getElementById('events-list').textContent.includes('Billing PR') &&
		document.getElementById('events-list').textContent.includes('1 recent events could not be placed in this view')`)
	boardSetView(page, "/?group=platform&label=review")
	checkTiles("1|of 1 in group", "1|1 over cap", "1", "1")
	boardSetView(page, "/?group=platform&label=other")
	checkTiles("1|of 1 in group", "0|nothing waiting", "1", "0")
	page.open("/?workstream=unknown")
	page.check(`!document.getElementById('tiles')`)
}

func TestBoardPageReleaseLoopHealthAndPillReset(t *testing.T) {
	boardBrowserPath(t)
	eng, storage, clock, _, _ := boardPageFixture(t)
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "intake default", Workstream: "default", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("synced 3 items")
			return nil
		}},
		{Name: "dispatch team/release", Workstream: "team", Kind: "dispatch", Target: "deployer", Stage: "release", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Stopped(errors.New("release runner down"))
			return nil
		}},
	}
	health.Register(loops)
	supervise.Run(t.Context(), loops, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(health)
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, svc)
	page.allowErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	page.open("/?workstream=default")
	page.waitFor(`document.querySelector('[data-key="health:toggle"]')?.getAttribute('aria-expanded') === 'false' &&
		document.querySelector('[data-key="health:toggle"]')?.getAttribute('aria-controls') === 'workstream-health-list'`)
	page.click(`[data-key="health:toggle"]`)
	page.waitFor(`document.querySelector('[data-key="health:toggle"]')?.getAttribute('aria-expanded') === 'true' && Boolean(document.getElementById('workstream-health-list'))`)

	page.click(`[data-key="ws:team"]`)
	page.waitFor(`document.querySelector('[data-stage="release"] [aria-label="Release loop health"] .dot[data-tone="warn"]') &&
		document.querySelector('[data-key="health:toggle"]')?.getAttribute('aria-expanded') === 'true'`)

	page.click(`[data-key="ws:default"]`)
	page.waitFor(`document.getElementById('view-title')?.textContent === 'default' &&
		document.querySelectorAll('[data-key="health:toggle"]').length === 1 &&
		document.querySelector('[data-key="health:toggle"][aria-expanded="false"]') && !document.getElementById('workstream-health-list')`)
}

func TestBoardPageAutoMergeEventFixtures(t *testing.T) {
	boardBrowserPath(t)
	cfg := operatedConfig()
	cfg.ApprovalVerifier = boardApprovalVerifier{}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seedAutoMergeHold(t, eng, false)
	events := eng.EventsAfter(0, 0)
	for _, fixture := range []struct {
		kind string
		data string
	}{
		{flow.EvAutoMergeHoldCancelled, `{"slice_id":"I1.1","reason":"checks changed"}`},
		{flow.EvAutoMergeHoldExpired, `{"slice_id":"I1.1","head_sha":"head"}`},
		{flow.EvAutoMergeVetoed, `{"slice_id":"I1.1","veto":{"reason":"Please revise"}}`},
		{flow.EvAutoMergeVetoCleared, `{"slice_id":"I1.1"}`},
		{"auto_merge_attempted", `{"slice_id":"I1.1","approved_by":"pat","approved_kind":"human"}`},
		{"auto_merge_completed", `{"slice_id":"I1.1","approved_by":"pat","approved_kind":"human"}`},
	} {
		events = append(events, flow.Event{ID: fmt.Sprintf("fixture-%d", len(events)), Seq: int64(len(events) + 1), Type: fixture.kind, Actor: "pat", At: eng.Now(), Data: json.RawMessage(fixture.data)})
	}
	handler := api.Handler(eng)
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			t.Error("read-only fixture attempted a write")
			w.WriteHeader(403)
			return
		}
		if r.URL.Path != "/v1/events" {
			handler.ServeHTTP(w, r)
			return
		}
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out := []flow.Event{}
		for _, event := range events {
			if event.Seq > after {
				out = append(out, event)
				if limit > 0 && len(out) >= limit {
					break
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	page.open("/items/I1?workstream=default")
	for _, sentence := range []string{"started an auto-merge hold", "cancelled its auto-merge hold", "hold expired; merge manually", "vetoed auto-merge", "cleared the auto-merge veto", "attempted auto-merge", "merged automatically", "approved by pat (human)"} {
		page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes(` + strconv.Quote(sentence) + `)`)
	}
	page.check(`!document.querySelector('[data-action="veto"]') && !document.querySelector('[data-action^="answer:"]')`)
}

// Criteria history comes from the durable projection, independently of the recent event feed.
func TestBoardPageCriteriaRevisions(t *testing.T) {
	boardBrowserPath(t)
	now := time.Now().UTC()
	change := func(kind, id, before, after, reason string) flow.CriteriaChange {
		return flow.CriteriaChange{Target: flow.Subject{Kind: kind, ID: id}, PreviousCriteria: []string{before},
			Criteria: []string{after}, PreviousRevision: 0, Revision: 1, Actor: "pat", Reason: reason, Origin: flow.EvCriteriaRevised, At: now}
	}
	itemChange := change(flow.SubjectItem, "I1", "Old item criterion", "Current item criterion", "Clarify verification")
	sliceChange := change(flow.SubjectSlice, "I1.1", "Old slice criterion", "Returns CSV\nwith headers", "Clarify output")
	metadata := func(c flow.CriteriaChange) flow.CriteriaMetadata {
		return flow.CriteriaMetadata{CriteriaRevision: c.Revision, CriteriaRevisedBy: c.Actor,
			CriteriaRevisedAt: c.At, CriteriaRevisedReason: c.Reason, CriteriaHistory: []flow.CriteriaChange{c}}
	}
	ask := flow.Flag{ID: "F1", Subject: sliceChange.Target, Ask: flow.AskMerge, Owner: "pat", Question: "Merge this change",
		CriteriaRevision: 0, CurrentCriteriaRevision: 1, CriteriaOutOfDate: true}
	fresh := ask
	fresh.ID, fresh.Subject.ID, fresh.CriteriaRevision, fresh.CriteriaOutOfDate = "F2", "I1.2", 1, false
	earlierAmend := sliceChange
	earlierAmend.Target.ID = "I1.3"
	amend := earlierAmend
	amend.Target.ID, amend.PreviousRevision, amend.Revision, amend.Origin = "I1.3", 1, 2, "amend_approved"
	amend.Actor, amend.Reason, amend.PreviousCriteria, amend.Criteria = "lee", "", sliceChange.Criteria, nil
	snapshot := api.Board{
		Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
		Items: []flow.Item{
			{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Revised work", Owner: "pat", Status: flow.ItemExecuting,
				Criteria: itemChange.Criteria, CriteriaMetadata: metadata(itemChange)},
			{ID: "I2", Workstream: "example", Ref: "EX-2", Title: "Other work", Owner: "pat", Status: flow.ItemExecuting},
		},
		Slices: []flow.Slice{
			{ID: "I1.1", ItemID: "I1", Title: "Revised slice", Status: flow.SliceApproved, Criteria: sliceChange.Criteria,
				CriteriaMetadata: metadata(sliceChange), PR: &flow.PR{Repo: "acme/app", Number: 12, ChecksRecorded: true, ChecksGreen: true},
				MergeAsk: &ask, PendingCriteriaSync: []flow.PendingCriteriaSync{{CriteriaChange: sliceChange, Repo: "acme/app", Number: 12}}},
			{ID: "I1.2", ItemID: "I1", Title: "Fresh ask", Status: flow.SliceApproved, CriteriaMetadata: flow.CriteriaMetadata{CriteriaRevision: 1},
				CriteriaPRBodySyncedRev: 1, PR: &flow.PR{Repo: "acme/app", Number: 13, ChecksRecorded: true, ChecksGreen: true}, MergeAsk: &fresh},
			{ID: "I1.3", ItemID: "I1", Title: "Amended slice", Status: flow.SliceQueued,
				CriteriaMetadata: flow.CriteriaMetadata{CriteriaRevision: 2, CriteriaHistory: []flow.CriteriaChange{earlierAmend, amend}}},
		},
		Flags: []flow.Flag{ask, fresh},
	}
	base := boardSnapshotServer(t, nil, snapshot)
	var lock sync.Mutex
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/board" {
			lock.Lock()
			defer lock.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(snapshot); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/v1/events" {
			// Both target shapes must route to I1; no item_id or slice_id fallback is supplied.
			after, _ := strconv.Atoi(r.URL.Query().Get("after"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			events := []map[string]any{}
			for i, c := range []flow.CriteriaChange{itemChange, sliceChange} {
				if i+1 > after && len(events) < limit {
					events = append(events, map[string]any{"id": fmt.Sprintf("criteria-%d", i), "seq": i + 1, "at": now,
						"actor": "pat", "type": flow.EvCriteriaRevised, "data": c})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(events); err != nil {
				t.Error(err)
			}
			return
		}
		base.ServeHTTP(w, r)
	}))
	page.open("/?workstream=example")
	page.check(`(() => {
		const stale = document.querySelector('[data-id="I1.1"]').closest('article');
		const fresh = document.querySelector('[data-id="I1.2"]').closest('article');
		return stale.textContent.split('Merge ask out of date').length === 2 && stale.textContent.includes('raised revision 0 · current revision 1') &&
			stale.textContent.includes('Checks passed') && stale.textContent.includes('for @pat') &&
			!fresh.textContent.includes('out of date') && fresh.textContent.includes('Ready to merge');
	})()`)
	page.click(`[data-id="I1.1"]`)
	page.waitFor(`document.querySelector('[role="dialog"] [data-criteria-sync]')`)
	page.check(`(() => {
		const item = document.querySelector('[aria-label="I1 acceptance criteria"]');
		const slice = document.querySelector('[aria-label="I1.1 acceptance criteria"]');
		const amend = document.querySelector('[aria-label="I1.3 acceptance criteria"]');
		const dialog = document.querySelector('[role="dialog"]');
		return item.textContent.includes('revision 1') && item.textContent.includes('Revised by pat: Clarify verification') &&
			item.querySelector('[data-current-criteria]').textContent.includes('Current item criterion') &&
			slice.querySelector('[data-current-criteria]').textContent.includes('Returns CSV\nwith headers') &&
			amend.querySelector('[data-current-criteria]').textContent.includes('No acceptance criteria') &&
			amend.children[1].textContent.includes('Plan amend by lee') && !amend.children[1].textContent.includes('Revised by') &&
			dialog.querySelectorAll('[data-criteria-ask]').length === 2 && dialog.querySelectorAll('[data-criteria-sync]').length === 1 &&
			dialog.querySelector('[data-history]').textContent.includes('pat revised criteria for I1 to revision 1: Clarify verification') &&
			dialog.querySelector('[data-history]').textContent.includes('pat revised criteria for I1.1 to revision 1: Clarify output');
	})()`)
	page.click(`[aria-label="I1 acceptance criteria"] summary`)
	page.check(`document.querySelector('[aria-label="I1 acceptance criteria"]').innerText.includes('Old item criterion')`)
	page.click(`[aria-label="I1.1 acceptance criteria"] summary`)
	page.check(`document.querySelector('[aria-label="I1.1 acceptance criteria"]').innerText.includes('Old slice criterion')`)

	// Comment-only acknowledgement empties the queue but cannot prove the PR body is current.
	lock.Lock()
	snapshot.Slices[0].PendingCriteriaSync = nil
	lock.Unlock()
	page.click(`[data-key="detail:close"]`)
	page.open("/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[role="dialog"] [data-criteria-sync]')`)
	lock.Lock()
	snapshot.Slices[0].CriteriaPRBodySyncedRev = 1
	snapshot.Slices[0].MergeHold = &flow.MergeHold{WaitsOnPR: 10, Reason: "older_pr"}
	lock.Unlock()
	boardRefresh(page)
	page.waitFor(`document.querySelector('[role="dialog"]') && !document.querySelector('[role="dialog"] [data-criteria-sync]')`)
	page.check(`document.querySelector('[role="dialog"] [data-criteria-ask]').textContent.includes('raised revision 0 · current revision 1')`)
	page.click(`[data-key="detail:close"]`)
	boardSetView(page, "/?workstream=example&item=I2")
	page.waitFor(`document.querySelector('[aria-label="I2 acceptance criteria"]')`)
	page.check(`!document.querySelector('[data-history]') && document.querySelector('[aria-label="I2 acceptance criteria"]').textContent.includes('revision 0')`)

	page.click(`[data-key="detail:close"]`)
	page.eval(`localStorage.setItem('metronome.me', 'pat'); window.dispatchEvent(new Event('storage')); true`)
	boardSetView(page, "/?filter=mine")
	page.waitFor(`document.querySelector('[data-kind="item"][data-id="I1"]')`)
	page.check(`document.querySelector('[data-kind="item"][data-id="I1"]').closest('article').textContent.includes('raised revision 0 · current revision 1')`)
}

func TestBoardPageCriteriaSyncStates(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct {
		name          string
		itemStatus    flow.ItemStatus
		sliceStatus   flow.SliceStatus
		revision      int64
		bodyRevision  int64
		pending, noPR bool
		want          bool
	}{
		{name: "queued notice with current body", pending: true, revision: 1, bodyRevision: 1, want: true},
		{name: "comment only or read only poller", revision: 1, want: true},
		{name: "body synchronized", revision: 1, bodyRevision: 1},
		{name: "initial revision"},
		{name: "no PR", revision: 1, pending: true, noPR: true},
		{name: "merged", revision: 1, pending: true, sliceStatus: flow.SliceMerged},
		{name: "done", revision: 1, pending: true, itemStatus: flow.ItemDone},
		{name: "dropped", revision: 1, pending: true, itemStatus: flow.ItemDropped},
		{name: "dropped slice", revision: 1, sliceStatus: flow.SliceStatus("dropped")},
		{name: "rework PR", revision: 1, sliceStatus: flow.SliceStalled, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			itemStatus, sliceStatus := test.itemStatus, test.sliceStatus
			if itemStatus == "" {
				itemStatus = flow.ItemExecuting
			}
			if sliceStatus == "" {
				sliceStatus = flow.SliceApproved
			}
			slice := flow.Slice{ID: "I1.1", ItemID: "I1", Title: "Example slice", Status: sliceStatus,
				CriteriaMetadata: flow.CriteriaMetadata{CriteriaRevision: test.revision}, CriteriaPRBodySyncedRev: test.bodyRevision}
			if test.revision > 0 {
				slice.CriteriaHistory = []flow.CriteriaChange{{Revision: test.revision, Origin: flow.EvCriteriaRevised, Actor: "pat", Reason: "Clarify output"}}
			}
			if !test.noPR {
				slice.PR = &flow.PR{Repo: "acme/app", Number: 12, ChecksRecorded: true, ChecksGreen: true}
			}
			if test.pending {
				slice.PendingCriteriaSync = []flow.PendingCriteriaSync{{Repo: "acme/app", Number: 12}}
			}
			snapshot := api.Board{
				Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
				Items:       []flow.Item{{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example work", Status: itemStatus}},
				Slices:      []flow.Slice{slice, {ID: "I1.2", ItemID: "I1", Title: "Active sibling", Status: flow.SliceRunning}},
			}
			page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
			page.open("/items/I1?workstream=example")
			page.waitFor(`document.querySelector('[aria-label="I1.1 acceptance criteria"]')`)
			page.check(fmt.Sprintf(`Boolean(document.querySelector('[data-criteria-sync]')) === %t`, test.want))
		})
	}
}

func TestBoardPageCriteriaEventPendingPlacement(t *testing.T) {
	boardBrowserPath(t)
	snapshot := api.Board{
		Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
		Items:       []flow.Item{{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example work", Status: flow.ItemExecuting}},
	}
	base := boardSnapshotServer(t, nil, snapshot)
	var lock sync.Mutex
	available := false
	event := map[string]any{"id": "criteria-late", "seq": 1, "at": time.Now().UTC(), "type": flow.EvCriteriaRevised,
		"data": flow.CriteriaChange{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Actor: "pat", Revision: 1, Reason: "Clarify output"}}
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/board":
			lock.Lock()
			ready := available
			lock.Unlock()
			current := snapshot
			if ready {
				current.Slices = []flow.Slice{{ID: "I1.1", ItemID: "I1", Status: flow.SliceQueued, Title: "Newly visible slice"}}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(current); err != nil {
				t.Error(err)
			}
		case "/v1/events":
			after, _ := strconv.Atoi(r.URL.Query().Get("after"))
			events := []map[string]any{}
			if after < 1 {
				events = append(events, event)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(events); err != nil {
				t.Error(err)
			}
		default:
			base.ServeHTTP(w, r)
		}
	}))
	page.open("/?workstream=example")
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelector('#events-list')?.textContent.includes('1 recent events could not be placed')`)
	lock.Lock()
	available = true
	lock.Unlock()
	boardRefresh(page)
	// Last activity is populated from the pending queue, without fetching a new event.
	page.waitFor(`document.querySelector('.last-activity')?.textContent.includes('pat revised criteria for I1.1 to revision 1: Clarify output')`)
	page.check(`document.querySelector('#events-list').textContent.includes('pat revised criteria for I1.1 to revision 1: Clarify output') &&
		!document.querySelector('#events-list').textContent.includes('could not be placed')`)
	boardSetView(page, "/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('pat revised criteria for I1.1 to revision 1: Clarify output')`)
}

// Unrelated targets must not evict criteria events waiting for their slice to appear.
func TestBoardPageCriteriaPendingSurvivesUnrelatedTargets(t *testing.T) {
	boardBrowserPath(t)
	// Match events.ts's eventLimit so the criteria event leaves the recent window.
	const unrelatedCount = 300
	snapshot := api.Board{
		Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
		Items:       []flow.Item{{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example work", Status: flow.ItemExecuting}},
	}
	base := boardSnapshotServer(t, nil, snapshot)
	var lock sync.Mutex
	available := false
	now := time.Now().UTC()
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/board":
			lock.Lock()
			ready := available
			lock.Unlock()
			current := snapshot
			if ready {
				current.Slices = []flow.Slice{{ID: "I1.1", ItemID: "I1", Status: flow.SliceQueued, Title: "Newly visible slice"}}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(current); err != nil {
				t.Error(err)
			}
		case "/v1/events":
			after, _ := strconv.Atoi(r.URL.Query().Get("after"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			events := []map[string]any{}
			// Respect limit even for the one-event anchor read on refresh.
			for seq := max(after+1, 1); seq <= unrelatedCount+1 && len(events) < limit; seq++ {
				event := map[string]any{"id": fmt.Sprintf("unrelated-target-%d", seq), "seq": seq, "at": now, "type": "unrelated",
					"data": map[string]any{"target": flow.Subject{Kind: flow.SubjectSlice, ID: "I9.1"}}}
				if seq == 1 {
					event["id"], event["type"] = "criteria-late", flow.EvCriteriaRevised
					event["data"] = flow.CriteriaChange{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"},
						Actor: "pat", Revision: 1, Reason: "Clarify output"}
				}
				events = append(events, event)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(events); err != nil {
				t.Error(err)
			}
		default:
			base.ServeHTTP(w, r)
		}
	}))
	page.open("/?workstream=example")
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelector('#events-list')?.textContent.includes('300 recent events could not be placed')`)
	page.check(`![...document.querySelectorAll('.last-activity')].some(node => node.textContent.includes('pat revised criteria'))`)
	lock.Lock()
	available = true
	lock.Unlock()
	boardRefresh(page)
	// Only the pending queue still holds seq 1; all recent events are unrelated.
	page.waitFor(`document.querySelector('.last-activity')?.textContent.includes('pat revised criteria for I1.1 to revision 1: Clarify output')`)
	page.check(`document.querySelector('#events-list').textContent.includes('300 recent events could not be placed')`)
}

func TestBoardPageCriteriaOriginAttribution(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct{ origin, label string }{
		{flow.EvCriteriaRevised, "Revised by"},
		{"amend_approved", "Plan amend by"},
		{"plan_approved", "Plan approved by"},
		{"plan_restored", "plan restored by"},
	} {
		t.Run(test.origin, func(t *testing.T) {
			change := flow.CriteriaChange{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"},
				PreviousRevision: 3, Revision: 4, PreviousCriteria: []string{"Retired criterion"}, Criteria: []string{"Replacement criterion"},
				Actor: "pat", Origin: test.origin, At: time.Now().UTC()}
			meta := flow.CriteriaMetadata{CriteriaRevision: 4, CriteriaHistory: []flow.CriteriaChange{change}}
			if test.origin == flow.EvCriteriaRevised {
				meta.CriteriaRevisedBy = "pat"
			}
			snapshot := api.Board{
				Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
				Items:       []flow.Item{{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example work", Status: flow.ItemExecuting}},
				Slices: []flow.Slice{{ID: "I1.1", ItemID: "I1", Title: "Replacement slice", Status: flow.SliceQueued,
					Criteria: change.Criteria, CriteriaMetadata: meta}},
			}
			page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
			page.open("/items/I1?workstream=example")
			page.waitFor(`document.querySelector('[aria-label="I1.1 acceptance criteria"]')`)
			page.check(`(() => {
				const current = document.querySelector('[aria-label="I1.1 acceptance criteria"]').children[1].textContent;
				return current.startsWith(` + strconv.Quote(test.label+" pat") + `) && !current.includes(':') &&
					(` + strconv.Quote(test.origin) + ` === 'criteria_revised' || !current.includes('Revised by'));
			})()`)
			page.click(`[aria-label="I1.1 acceptance criteria"] summary`)
			page.check(`(() => {
				const history = document.querySelector('[aria-label="I1.1 acceptance criteria"] details').innerText;
				return history.includes(` + strconv.Quote("Revision 4 · "+test.label+" pat") + `) && history.includes('Revision 3') &&
					history.includes('Retired criterion') && history.includes('Replacement criterion') &&
					(` + strconv.Quote(test.origin) + ` === 'criteria_revised' || !history.includes('Revised by'));
			})()`)
		})
	}
}

func TestBoardPageCriteriaEventActorFallback(t *testing.T) {
	boardBrowserPath(t)
	snapshot := api.Board{Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}}}
	base := boardSnapshotServer(t, nil, snapshot)
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			base.ServeHTTP(w, r)
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		events := []map[string]any{}
		for i, kind := range []string{flow.EvMemberAdded, flow.EvMemberRemoved} {
			if i+1 > after && len(events) < limit {
				events = append(events, map[string]any{"id": fmt.Sprintf("member-%d", i), "seq": i + 1, "at": time.Now().UTC(), "type": kind,
					"data": map[string]string{"workstream": "example", "actor": "target-member"}})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(events); err != nil {
			t.Error(err)
		}
	}))
	page.open("/?workstream=example")
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelector('#events-list')?.textContent.includes('Metronome recorded workstream member removed')`)
	page.check(`document.querySelector('#events-list').textContent.includes('Metronome recorded workstream member added') &&
		!document.querySelector('#events-list').textContent.includes('target-member recorded')`)
}

// Build criteria generations through commands so browser fixtures use the same
// history boundaries and freshness projections as a running service.
func boardCriteriaEngine(t *testing.T, generation string, priorOwnerEdit bool) *flow.Engine {
	t.Helper()
	eng, _ := boardEngine(t)
	ok, ctx := boardRequireResult(t), t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Criteria generations", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "planner", "", "default", "I1"))
	specs := []flow.SliceSpec{
		{Title: "Export", Repo: "acme/app", Criteria: []string{"Baseline export"}, Approvers: []string{"sam"}},
		{Title: "Guide", Repo: "acme/app", Criteria: []string{"Baseline guide"}},
	}
	ok(eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", specs,
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{1}}}, ""))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	if priorOwnerEdit {
		revision := int64(0)
		ok(eng.ReviseCriteria(ctx, "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"},
			Revision: &revision, Criteria: []string{"Earlier owner criterion"}, Reason: "Earlier correction"}))
	}
	specs[0].Criteria = []string{"Replacement export"}
	switch generation {
	case "amend":
		var revision int64
		eng.View(func(s *flow.State) { revision = s.Items["I1"].DecisionRevision })
		ok(eng.DecidePlan(ctx, "pat", "", "I1", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
		result, err := eng.ClaimPlan(ctx, "planner", "", "planner", "default", "I1")
		ok(result, err)
		claim, found := flow.PlanClaimFrom(result)
		if !found {
			t.Fatal("missing amend claim")
		}
		patch := specs[0]
		patch.Replaces = 1
		ok(eng.ProposePlanForRun(ctx, "planner", "", claim.RunID, "I1", []flow.SliceSpec{patch}))
		eng.View(func(s *flow.State) { revision = s.Items["I1"].Amend.Revision })
		ok(eng.ApprovePlanAtRevision(ctx, "pat", "", "I1", nil, &revision))
	case "restored":
		ok(eng.SendBackPlan(ctx, "pat", "", "I1", "Replace the plan"))
		ok(eng.ProposePlan(ctx, "planner", "", "I1", specs, ""))
		ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	default:
		t.Fatalf("unknown generation %q", generation)
	}
	result, err := eng.Claim(ctx, "runner", "", "runner", "default", "I1.1")
	ok(result, err)
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal("missing execution claim")
	}
	ok(eng.Submit(ctx, "runner", "", claim.RunID, "export"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 12, "head"))
	return eng
}

func boardCriteriaSnapshot(t *testing.T, eng *flow.Engine) api.Board {
	t.Helper()
	response := httptest.NewRecorder()
	api.Handler(eng).ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/board", nil))
	var board api.Board
	if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil || response.Code != http.StatusOK {
		t.Fatalf("board: %d %s: %v", response.Code, response.Body.String(), err)
	}
	return board
}

func boardCriteriaMergeAsk(t *testing.T, eng *flow.Engine) {
	t.Helper()
	ok, ctx := boardRequireResult(t), t.Context()
	result, err := eng.Claim(ctx, "runner", "", "runner", "default", "I1.2")
	ok(result, err)
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal("missing sibling claim")
	}
	ok(eng.Submit(ctx, "runner", "", claim.RunID, "guide"))
	ok(eng.PROpened(ctx, "github", "", "I1.2", "acme/app", 13, "guide-head"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.2", "guide-head", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.2"))
	ok(eng.PRApproved(ctx, "github", "", "I1.2", "guide-head", "sam"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	ok(eng.PRApproved(ctx, "github", "", "I1.1", "head", "sam"))
	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 12, "head", "", true, ""))
}

func boardCriteriaOwnerEdit(t *testing.T, eng *flow.Engine, reason string) int64 {
	t.Helper()
	var revision int64
	eng.View(func(s *flow.State) { revision = s.SliceView("I1.1").CriteriaRevision })
	boardRequireResult(t)(eng.ReviseCriteria(t.Context(), "pat", "", flow.ReviseCriteriaRequest{
		Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &revision, Criteria: []string{reason}, Reason: reason}))
	return revision + 1
}

// This projection regression also runs on hosts without Chromium.
func TestBoardCriteriaGenerationProjection(t *testing.T) {
	for _, test := range []struct {
		generation string
		prior      bool
	}{{"amend", false}, {"amend", true}, {"restored", true}} {
		t.Run(fmt.Sprintf("%s/prior=%t", test.generation, test.prior), func(t *testing.T) {
			eng := boardCriteriaEngine(t, test.generation, test.prior)
			snapshot := boardCriteriaSnapshot(t, eng)
			slice := snapshot.Slices[0]
			want := int64(1)
			if test.prior {
				want++
			}
			if slice.CriteriaRevision != want || slice.CriteriaPRBodySyncedRev != 0 || len(slice.PendingCriteriaSync) != 0 ||
				slice.CriteriaHistory[len(slice.CriteriaHistory)-1].Origin == flow.EvCriteriaRevised {
				t.Fatalf("plan generation: %+v", slice)
			}
			boardCriteriaMergeAsk(t, eng)
			current := boardCriteriaOwnerEdit(t, eng, "Review the new format")
			snapshot = boardCriteriaSnapshot(t, eng)
			slice = snapshot.Slices[0]
			if slice.MergeAsk == nil || !slice.MergeAsk.CriteriaOutOfDate || slice.MergeAsk.CriteriaRevision != want ||
				slice.MergeAsk.CurrentCriteriaRevision != current || len(slice.PendingCriteriaSync) != 1 {
				t.Fatalf("stale slice projection: %+v", slice)
			}
			found := false
			for _, flag := range snapshot.Flags {
				if flag.ID == slice.MergeAsk.ID {
					found = true
					if !flag.CriteriaOutOfDate || flag.CriteriaRevision != want || flag.CurrentCriteriaRevision != current {
						t.Fatalf("stale flag projection: %+v", flag)
					}
				}
			}
			if !found {
				t.Fatal("merge ask missing from board flags")
			}
		})
	}
}

func TestBoardPageCriteriaEngineGenerations(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct {
		generation string
		prior      bool
	}{{"amend", false}, {"amend", true}, {"restored", true}} {
		t.Run(fmt.Sprintf("%s/prior=%t", test.generation, test.prior), func(t *testing.T) {
			eng := boardCriteriaEngine(t, test.generation, test.prior)
			page := openBoardBrowser(t, api.Handler(eng))
			page.open("/items/I1?workstream=default")
			page.waitFor(`document.querySelector('[aria-label="I1.1 acceptance criteria"]')`)
			page.check(`!document.querySelector('[data-criteria-sync]') && document.querySelector('[aria-label="I1.1 acceptance criteria"]').textContent.includes('Replacement export')`)
			if test.generation == "amend" {
				page.check(`document.querySelector('[aria-label="I1.1 acceptance criteria"]').textContent.includes('Plan amend by pat')`)
			}
			if test.prior {
				page.click(`[aria-label="I1.1 acceptance criteria"] summary`)
				page.check(`document.querySelector('[aria-label="I1.1 acceptance criteria"]').innerText.includes('Earlier owner criterion')`)
			}
			boardCriteriaMergeAsk(t, eng)
			boardRefresh(page)
			page.waitFor(`document.querySelector('[role="dialog"]').textContent.includes('ready since')`)
			revision := boardCriteriaOwnerEdit(t, eng, "Review the new format")
			boardRefresh(page)
			page.waitFor(`document.querySelector('[role="dialog"] [data-criteria-sync]')`)
			page.check(`(() => {
                const dialog = document.querySelector('[role="dialog"]');
                return dialog.textContent.includes('Merge ask out of date') && dialog.textContent.includes('Review current criteria for acme/app#12; pat is responsible.') &&
                    !dialog.textContent.includes('ready since') && !dialog.textContent.includes('Ready to merge') &&
                    dialog.querySelector('[data-history]').textContent.includes('pat revised criteria for I1.1 to revision') &&
                    document.querySelector('#attention').textContent.includes('Merge ask out of date') && !document.querySelector('#attention').textContent.includes('ready to merge');
            })()`)
			page.click(`[data-key="detail:close"]`)
			page.check(`(() => {
                const card = document.querySelector('[data-id="I1.1"]').closest('article');
                return card.textContent.split('Merge ask out of date').length === 2 && card.textContent.includes('current revision ` + strconv.FormatInt(revision, 10) + `');
            })()`)
			boardSetView(page, "/items/I1?workstream=default")
			page.waitFor(`document.querySelector('[role="dialog"] [data-criteria-sync]')`)
			ok := boardRequireResult(t)
			ok(eng.CriteriaPRSynced(t.Context(), "operator", "", flow.CriteriaPRSyncedRequest{
				SliceID: "I1.1", Repo: "acme/app", Number: 12, Revision: revision, CommentID: "comment-only"}))
			// Reload after the acknowledgement so this assertion observes the drained queue.
			page.open("/items/I1?workstream=default")
			page.waitFor(`document.querySelector('[role="dialog"] [data-criteria-sync]')`)
			page.check(`document.querySelector('[role="dialog"] [data-criteria-sync]').textContent.includes('body revision 0')`)
			revision = boardCriteriaOwnerEdit(t, eng, "Final output requirement")
			ok(eng.CriteriaPRSynced(t.Context(), "operator", "", flow.CriteriaPRSyncedRequest{
				SliceID: "I1.1", Repo: "acme/app", Number: 12, Revision: revision, CommentID: "body-current", BodySynced: true}))
			boardRefresh(page)
			page.waitFor(`!document.querySelector('[role="dialog"] [data-criteria-sync]') && document.querySelector('[aria-label="I1.1 acceptance criteria"]').textContent.includes('Final output requirement')`)
		})
	}
}

func TestBoardPageDroppedSlice(t *testing.T) {
	boardBrowserPath(t)
	now := time.Now().UTC().Truncate(time.Second)
	snapshot := boardReleaseWaitBoard()
	snapshot.Workstreams[0].Usage.Execute = 1
	snapshot.Workstreams[0].Usage.Review = 1
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("I%d", i)
		reason := "Refile <scope> & criteria"
		if i == 8 {
			reason = ""
		}
		snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: id + ".2", ItemID: id, Workstream: "example",
			Title: "Discarded work", Status: flow.SliceDropped, DroppedBy: "pat", DroppedAt: now,
			DroppedReason: reason, HoldsExecute: true, HoldsReview: true, Rework: true,
			PR: &flow.PR{Repo: "acme/app", Number: 99, ChecksRecorded: true}})
	}
	snapshot.Slices = append(snapshot.Slices, flow.Slice{ID: "I6.3", ItemID: "I6", Workstream: "example",
		Title: "Dependent sibling", Status: flow.SliceQueued, HoldsExecute: true, HoldsReview: true, WaitsOn: []string{"I6.2"}})
	for i := range snapshot.Slices {
		if snapshot.Slices[i].ID == "I6.1" {
			snapshot.Slices[i].Status = flow.SliceMerged
		}
	}
	snapshot.Items = append(snapshot.Items,
		flow.Item{ID: "I7", Workstream: "example", Ref: "EX-7", Title: "Done with omitted work", Status: flow.ItemDone, DroppedSlices: []string{"I7.2", "I7.9"}},
		flow.Item{ID: "I8", Workstream: "example", Ref: "EX-8", Title: "All dropped", Status: flow.ItemDropped})
	snapshot.Flags = append(snapshot.Flags, flow.Flag{ID: "F99", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: "I6.2"}, Ask: flow.AskAnswer, Owner: "pat"})
	snapshot.Runs = append(snapshot.Runs, flow.Run{ID: "R99", SliceID: "I6.2", RunnerID: "old-runner", LeaseUntil: now.Add(-time.Minute)})
	base := boardSnapshotServer(t, nil, snapshot)
	type audit struct {
		kind string
		data map[string]any
		text string
	}
	audits := []audit{
		{"slice_claimed", map[string]any{"slice_id": "I6.2", "run_id": "R99", "runner_id": "old-runner"}, "old-runner claimed I6.2 as run R99"},
		{"run_closed", map[string]any{"run_id": "R99", "reason": "slice_dropped"}, "R99 stopped because its slice was dropped"},
		{"slice_dropped", map[string]any{"slice_id": "I6.2", "reason": "Refile <scope> & criteria"}, "pat dropped I6.2: Refile <scope> & criteria"},
		{"slice_dropped", map[string]any{"slice_id": "I6.2"}, "pat dropped I6.2"},
		{"item_dropped", map[string]any{"item_id": "I8", "dropped_slices": []string{"I8.2"}}, "pat dropped EX-8 “All dropped”; dropped slices: I8.2"},
		{"item_done", map[string]any{"item_id": "I7", "dropped_slices": []string{"I7.2", "I7.9"}}, "EX-7 “Done with omitted work” is done; dropped slices: I7.2, I7.9"},
		{"release_done", map[string]any{"item_id": "I7", "dropped_slices": []string{"I7.2", "I7.9"}}, "pat completed release for EX-7 “Done with omitted work”; dropped slices: I7.2, I7.9"},
		{"item_done", map[string]any{"item_id": "I7"}, "EX-7 “Done with omitted work” is done"},
		{"release_done", map[string]any{"item_id": "I7"}, "pat completed release for EX-7 “Done with omitted work”"},
	}
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			base.ServeHTTP(w, r)
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		events := []map[string]any{}
		for i, audit := range audits {
			if i+1 > after && len(events) < limit {
				events = append(events, map[string]any{"id": fmt.Sprintf("drop-%d", i), "seq": i + 1, "at": now, "actor": "pat", "type": audit.kind, "data": audit.data})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(events); err != nil {
			t.Error(err)
		}
	}))
	page.open("/?workstream=example")
	page.click(`[data-key="attention:toggle"]`)
	page.waitFor(`document.querySelector('#attention-list')`)
	page.check(`(() => {
		const list = document.querySelector('#attention-list');
		const rows = Array.from(list.querySelectorAll('li'));
		return rows.length === 3 && rows.map(row => row.querySelector('a').dataset.key).join(',') ===
			'attention:flag:F7,attention:flag:F8,attention:flag:F9' &&
			!list.textContent.includes('.2') && !list.textContent.includes('F99') && !list.textContent.includes('R99');
	})()`)
	page.check(`!document.querySelector('#columns [data-id$=".2"]') &&
		!document.querySelector('#columns').textContent.includes('#99') &&
		Array.from(document.querySelectorAll('[data-slot-holders]')).length === 2 &&
		Array.from(document.querySelectorAll('[data-slot-holders]')).every(holders => holders.textContent.includes('I6.3') && !holders.textContent.includes('.2')) &&
		document.querySelector('[data-id="I6.3"]') && document.body.textContent.includes('8 dropped slices not shown') &&
		document.querySelector('[data-id="I1"]').textContent.includes('1/1 slices merged') &&
		document.querySelector('[data-id="I1"]').textContent.includes('1 slice dropped')`)
	const section = `Array.from(document.querySelectorAll('[role="dialog"] section')).find(s => s.querySelector('h3')?.textContent === `
	for _, step := range []struct{ id, text string }{
		{"I1", "metronome release-done I1"},
		{"I3", `metronome answer F8 "Signed off"`},
		{"I5", "metronome next --stage release --runner NAME --item I5"},
		{"I6", "I6.3 waits on I6.2 (dropped); a person must decide how to change the plan."},
		{"I8", "This item is dropped."},
	} {
		page.open("/items/" + step.id + "?workstream=example")
		page.waitFor(`document.querySelector('[data-slice-dropped]')`)
		page.check(`(` + section + `'Next step')).textContent.includes(` + strconv.Quote(step.text) + `)`)
		page.check(`(() => {
			const drop = document.querySelector('[data-slice-dropped]');
			return drop.textContent.includes('dropped by pat') && drop.querySelector('time').dateTime === ` + strconv.Quote(now.Format(time.RFC3339)) + ` &&
				!drop.textContent.includes('undefined');
		})()`)
		if step.id != "I8" {
			page.check(`document.querySelector('[data-slice-dropped]').textContent.includes('Refile <scope> & criteria')`)
		} else {
			page.check(`!document.querySelector('[data-slice-dropped]').textContent.includes('Refile')`)
		}
		if step.id == "I6" {
			page.check(`document.querySelector('[data-history]').textContent.includes('R99 stopped because its slice was dropped') &&
				document.querySelector('[data-history]').textContent.includes('pat dropped I6.2: Refile <scope> & criteria')`)
			page.check(`(` + section + `'Slices')).textContent.includes('waits on I6.2 (dropped); a person must decide how to change the plan.')`)
		}
	}
	page.open("/items/I7?workstream=example")
	page.waitFor(`document.querySelector('[data-history]')`)
	page.check(`(` + section + `'Dropped slices')).querySelector('p').textContent === 'I7.2, I7.9'`)
	page.check(`document.querySelector('[data-history]').textContent.includes('is done; dropped slices: I7.2, I7.9') &&
		document.querySelector('[data-history]').textContent.includes('completed release for EX-7 “Done with omitted work”; dropped slices: I7.2, I7.9')`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelector('#events-list')`)
	for _, audit := range audits {
		page.check(`Array.from(document.querySelectorAll('#events-list li')).some(row => row.textContent.endsWith(` + strconv.Quote(audit.text) + `))`)
	}
}

func TestBoardPageArchivedItem(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, false, true)
	eng := fixture.eng
	require := boardRequireResult(t)
	ctx := t.Context()
	require(eng.CreateWorkstream(ctx, "operator", "", "retired", flow.PartialLimits{}))
	a := flow.Adoption{Workstream: "retired", Repo: "acme/app", HeadRepo: "acme/app", Number: 12, Branch: "historical", HeadSHA: "abc", Author: "pat", Title: "Archived example", Intent: "Preserved intent", Tier: new(0)}
	require(eng.AdoptPR(ctx, "github", "", a))
	require(eng.ChecksCompleted(ctx, "github", "", "I8.1", "abc", true))
	require(eng.ReadyForReview(ctx, "github", "", "I8.1"))
	require(eng.PRApproved(ctx, "github", "", "I8.1", "abc", "rev"))
	require(eng.PRMerged(ctx, "github", "", "I8.1", "rev"))
	require(eng.ArchiveWorkstream(ctx, "operator", "", "retired"))
	require(eng.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Ready: new(20)}))
	require(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "acme/app#12", Title: "New identity", Owner: "pat"}}))
	page := fixture.page
	page.navigate("/")
	fixture.signIn()
	page.check(`!document.querySelector('[data-workstream="retired"]') && !document.querySelector('[data-key="ws:retired"]')`)
	page.open("/items/I8")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Archived example')`)
	page.check(`document.querySelector('[role="dialog"]').textContent.includes('Archived workstream · read-only')`)
	page.check(`document.querySelector('[role="dialog"]').textContent.includes('Preserved intent') && document.querySelector('[role="dialog"]').textContent.includes('I8.1')`)
	page.waitFor(`document.querySelector('[role="dialog"] [data-history]')?.textContent.includes('I8.1 was merged')`)
	page.check(`!document.querySelector('[role="dialog"] [data-action]')`)
	page.check(`!document.querySelector('[data-workstream="retired"]') && !document.querySelector('[data-key="ws:retired"]')`)
	page.open("/items/I8")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Archived example')`)
	page.click(`[data-key="detail:close"]`)
	page.waitFor(`!document.querySelector('[role="dialog"]')`)
	page.open("/items/missing")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('No item missing')`)
	page.check(`!document.querySelector('[role="dialog"]').textContent.includes('Archived example')`)
}

func TestBoardPageDroppedSliceEngine(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ok, ctx := boardRequireResult(t), t.Context()
	tier := 1
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Drop audit", Owner: "pat", PredictedTier: &tier}}))
	ok(eng.StartPlan(ctx, "planner", "", "default", "I1"))
	ok(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Discarded work", Repo: "acme/app"}, {Title: "Surviving work", Repo: "acme/app", Approvers: []string{"sam"}}}, ""))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "default", "I1.1"))
	ok(eng.DropSlice(ctx, "pat", "", "I1.1", "Refile <scope> & criteria"))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/items/I1?workstream=default")
	page.waitFor(`document.querySelector('[data-slice-dropped]')`)
	page.check(`document.querySelector('[data-slice-dropped]').textContent.includes('dropped by pat') && document.querySelector('[data-slice-dropped]').textContent.includes('Refile <scope> & criteria') && !document.querySelector('[data-slice-dropped] scope')`)
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('pat dropped I1.1: Refile <scope> & criteria')`)
	page.check(`document.querySelector('[data-history]')?.textContent.includes('R1 stopped because its slice was dropped') && !document.querySelector('#columns [data-id="I1.1"]') && !document.querySelector('#attention').textContent.includes('I1.1') && Array.from(document.querySelectorAll('[data-slot-holders]')).every(h => !h.textContent.includes('I1.1'))`)
	result, err := eng.Claim(ctx, "runner", "", "runner", "default", "I1.2")
	ok(result, err)
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal(result)
	}
	ok(eng.Submit(ctx, "runner", "", claim.RunID, "survivor"))
	ok(eng.PROpened(ctx, "github", "", "I1.2", "acme/app", 58, "abc"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.2", "abc", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.2"))
	ok(eng.PRApproved(ctx, "github", "", "I1.2", "abc", "sam"))
	ok(eng.PRMerged(ctx, "github", "", "I1.2", "sam"))
	page.open("/items/I1?workstream=default")
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('is done; dropped slices: I1.1')`)
	page.check(`Array.from(document.querySelectorAll('[role="dialog"] section')).some(s => s.querySelector('h3')?.textContent === 'Dropped slices' && s.textContent.includes('I1.1'))`)
}

func TestBoardPageDroppedAutoMergeVeto(t *testing.T) {
	boardBrowserPath(t)
	item := flow.Item{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example", Status: flow.ItemExecuting}
	dropped := flow.Slice{ID: "I1.1", ItemID: item.ID, Workstream: item.Workstream, Title: "Discarded work", Status: flow.SliceDropped, DroppedReason: "No longer needed", AutoMergeVeto: &flow.AutoMergeVeto{By: "pat", Reason: "Historical veto"}, AutoMergeHold: &flow.AutoMergeHold{ExpiresAt: time.Now().Add(time.Hour)}}
	active := flow.Slice{ID: "I1.2", ItemID: item.ID, Workstream: item.Workstream, Title: "Remaining work", Status: flow.SliceQueued, AutoMergeVeto: &flow.AutoMergeVeto{By: "pat", Reason: "Active veto"}}
	snapshot := api.Board{Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}}, Items: []flow.Item{item}, Slices: []flow.Slice{dropped, active}}
	page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
	page.open("/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[data-slice-dropped]')`)
	page.check(`document.querySelector('[data-slice-dropped]').textContent.includes('No longer needed') && !document.querySelector('[role="dialog"]').textContent.includes('Historical veto') && !document.querySelector('[role="dialog"] [data-auto-merge-hold]')`)
	page.check(`!document.querySelector('#columns [data-id="I1.1"]') && !document.querySelector('#attention').textContent.includes('I1.1') && document.querySelector('#attention').textContent.includes('Active veto') && document.querySelector('[role="dialog"]').textContent.includes('Active veto')`)
}

func TestBoardPageDroppedPRMergeObservation(t *testing.T) {
	boardBrowserPath(t)
	eng, _ := boardEngine(t)
	ok, ctx := boardRequireResult(t), t.Context()
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Drop observation", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "planner", "", "default", "I1"))
	ok(eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Discarded work", Repo: "acme/app"}, {Title: "Surviving work", Repo: "acme/app"}}, ""))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	ok(eng.Claim(ctx, "runner", "", "runner", "default", "I1.1"))
	ok(eng.Submit(ctx, "runner", "", "R1", "topic"))
	ok(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 57, "abc"))
	ok(eng.DropSlice(ctx, "pat", "", "I1.1", "Refile"))
	page := openBoardBrowser(t, api.Handler(eng))
	page.open("/items/I1")
	const row = `Array.from(document.querySelectorAll('[role="dialog"] p')).find(p => p.textContent.startsWith('Historical PR:'))`
	page.waitFor(`(` + row + `)?.textContent.includes('no merge observed')`)
	page.check(`(() => { const row = ` + row + `; return row.textContent.includes('excluded from review/rework') && row.querySelector('a').href === 'https://github.com/acme/app/pull/57' && !row.textContent.includes('still watched for a merge') && !row.textContent.includes('merged on GitHub after the drop'); })()`)
	observation := flow.DroppedPRObservation{SliceID: "I1.1", Repo: "acme/app", Number: 57}
	ok(eng.DroppedPRMerged(ctx, "operator", flow.DroppedPRMergedID(observation), observation))
	for _, resolved := range []bool{false, true} {
		if resolved {
			var id string
			eng.View(func(s *flow.State) {
				for _, flag := range s.Flags {
					if flag.DroppedPR != nil {
						id = flag.ID
					}
				}
			})
			ok(eng.ResolveFlag(ctx, "pat", "", id, "Reconciled"))
		}
		page.open("/items/I1")
		page.waitFor(`(` + row + `)?.textContent.includes('merged on GitHub after the drop')`)
		page.check(`!(` + row + `).textContent.includes('no merge observed') && !(` + row + `).textContent.includes('still watched for a merge') && document.querySelector('[data-slice-dropped]').textContent.includes('dropped by pat')`)
	}
}

func TestBoardPageAutoMergeVetoPreservesNextWork(t *testing.T) {
	boardBrowserPath(t)
	for _, mode := range []string{"review", "merge", "claim", "merged veto", "release"} {
		t.Run(mode, func(t *testing.T) {
			vetoed := flow.Slice{ID: "I1.1", ItemID: "I1", Workstream: "example", Title: "Vetoed slice", Status: flow.SliceQueued,
				AutoMergeVeto: &flow.AutoMergeVeto{By: "pat", Reason: "Please revise"}}
			sibling := flow.Slice{ID: "I1.2", ItemID: "I1", Workstream: "example", Title: "Remaining work", Status: flow.SliceQueued}
			item := flow.Item{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Example", Status: flow.ItemExecuting}
			expected := "metronome next --runner NAME --slice I1.1"
			switch mode {
			case "review", "merge", "merged veto":
				ask := &flow.Flag{ID: "F1", Subject: flow.Subject{Kind: flow.SubjectSlice, ID: sibling.ID}, Owner: "sam", Ask: flow.AskReview}
				sibling.PR = &flow.PR{Repo: "example/app", Number: 2, HeadSHA: "head", ChecksGreen: true}
				sibling.Status = flow.SliceInReview
				sibling.ReviewAsks = []flow.Flag{*ask}
				expected = "Review example/app#2 on GitHub"
				if mode == "merge" {
					ask.Ask = flow.AskMerge
					sibling.MergeAsk, sibling.ReviewAsks = ask, nil
					sibling.Status = flow.SliceApproved
					expected = "Merge example/app#2"
				}
				if mode == "merged veto" {
					vetoed.Status = flow.SliceMerged
					vetoed.AutoMergeHold = &flow.AutoMergeHold{ExpiresAt: time.Now().Add(time.Hour)}
					vetoed.MergeAsk = &flow.Flag{ID: "stale", Ask: flow.AskMerge}
				}
			case "release":
				vetoed.Status, sibling.Status = flow.SliceMerged, flow.SliceMerged
				item.Status, item.HoldsRelease = flow.ItemReleasing, true
				expected = "metronome next --stage release --runner NAME --item I1"
			}
			snapshot := api.Board{Workstreams: []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
				Items: []flow.Item{item}, Slices: []flow.Slice{vetoed, sibling}}
			page := openBoardBrowser(t, boardSnapshotServer(t, nil, snapshot))
			page.open("/items/I1?workstream=example")
			page.waitFor("document.querySelector('[role=\"dialog\"]')?.textContent.includes(" + strconv.Quote(expected) + ")")
			if mode == "review" || mode == "merge" || mode == "merged veto" {
				page.check("document.querySelector('[data-key=\"detail:next:pr\"]')?.href === 'https://github.com/example/app/pull/2'")
			}
			if mode == "merged veto" || mode == "release" {
				page.check("!document.querySelector('[data-auto-merge-veto]') && !document.querySelector('[data-auto-merge-hold]')")
				page.check("!document.querySelector('[role=\"dialog\"]').textContent.includes('Auto-merge vetoed')")
			} else {
				page.check("document.querySelector('[role=\"dialog\"]').textContent.includes('Auto-merge vetoed: Please revise')")
			}
		})
	}
}

func TestBoardPageSkillProvenance(t *testing.T) {
	boardBrowserPath(t)
	now := time.Now()
	review := &flow.SkillPin{Name: "review", Repo: "acme/skills", SourceURL: "https://github.com/acme/skills.git", Path: "review",
		Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("1", 64), Scripts: "none"}
	planner := &flow.SkillPin{Name: "planner", Repo: "acme/skills", SourceURL: "https://git.example.com/acme/skills.git", Path: "plan",
		Commit: strings.Repeat("b", 40), Digest: "sha256:" + strings.Repeat("2", 64), Scripts: "sandboxed"}
	snapshot := api.Board{
		Workstreams:  []flow.WorkstreamView{{Name: "example", Limits: flow.DefaultConfig().Limits.Stages()}},
		LeaseSeconds: 900,
		Items: []flow.Item{
			{ID: "I1", Workstream: "example", Ref: "EX-1", Title: "Execute item", Status: flow.ItemExecuting, Slices: []string{"I1.1"},
				Amend: &flow.PlanAmend{Phase: "proposed", Affected: []int{1}, Revision: 7, Skill: review}},
			{ID: "I2", Workstream: "example", Ref: "EX-2", Title: "Planning item", Status: flow.ItemPlanning, HoldsPlan: true, Approver: "pat",
				Proposal: []flow.SliceSpec{{Title: "Proposed slice", Repo: "acme/app"}}, ProposalRevision: 3, ProposalSkill: planner},
		},
		Slices:   []flow.Slice{{ID: "I1.1", ItemID: "I1", Workstream: "example", Status: flow.SliceRunning, Title: "Running slice"}},
		Runs:     []flow.Run{{ID: "R1", SliceID: "I1.1", ItemID: "I1", RunnerID: "team-runner", LeaseUntil: now.Add(10 * time.Minute), SkillPin: review}},
		PlanRuns: []flow.Run{{ID: "R2", ItemID: "I2", RunnerID: "team-planner", LeaseUntil: now.Add(10 * time.Minute), SkillPin: planner}},
		Flags:    []flow.Flag{},
		Loops: []supervise.LoopStatus{{Name: "build", Kind: "dispatch", Origin: "stored", Workstream: "example", Target: "build", Stage: "execute",
			State: "healthy", LastRunAt: now, Summary: "claimed nothing", Skill: "review", Sandboxed: true}},
	}
	eng, storage := boardEngine(t)
	ctx := flow.WithInstanceConfig(t.Context())
	updated := *review
	updated.Commit, updated.Digest = strings.Repeat("c", 40), "sha256:"+strings.Repeat("3", 64)
	for _, pins := range []map[string]flow.SkillPin{{"review": *review, "planner": *planner}, {"review": updated, "planner": *planner}, {"review": updated}} {
		if _, err := eng.ReconcileSkills(ctx, "operator", pins); err != nil {
			t.Fatal(err)
		}
	}
	svc := api.NewService()
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/board" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(snapshot); err != nil {
				t.Error(err)
			}
			return
		}
		svc.ServeHTTP(w, r)
	}))
	page.open("/?workstream=example")
	runCard := `document.querySelector('a[data-card="I1"][data-id="I1.1"]').closest('article')`
	page.waitFor(`document.querySelector('a[data-card="I1"][data-id="I1.1"]')?.textContent.includes('R1')`)
	page.check(runCard + `.querySelector('[data-skill-ref="acme/skills@aaaaaaaaaaaa"]')?.textContent === 'skill review · acme/skills@aaaaaaaaaaaa'`)
	page.check(`document.querySelector('a[data-card="I2"][data-id="I2"]').closest('article').querySelector('[data-skill-ref="git.example.com/acme/skills@bbbbbbbbbbbb"]')?.textContent === 'skill planner · git.example.com/acme/skills@bbbbbbbbbbbb · sandboxed'`)
	page.click(`[data-key="health:toggle"]`)
	page.waitFor(`document.querySelector('#workstream-health-list')?.textContent.includes('dispatch build (skill review, sandboxed) ran')`)

	page.focus(`a[data-card="I1"][data-id="I1.1"]`)
	page.key("Enter")
	section := func(title string) string {
		return fmt.Sprintf(`[...document.querySelectorAll('[role="dialog"] section')].find(s => s.querySelector('h3')?.textContent === %q)`, title)
	}
	page.waitFor(`(` + section("Slices") + `)?.querySelector('[data-skill-ref="acme/skills@aaaaaaaaaaaa"]')`)
	page.check(`(` + section("Plan amend") + `)?.querySelector('[data-amend-skill="acme/skills@aaaaaaaaaaaa"]')?.textContent === 'Proposed by a run with skill review · acme/skills@aaaaaaaaaaaa'`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)

	page.focus(`a[data-card="I2"][data-id="I2"]`)
	page.key("Enter")
	page.waitFor(`(` + section("Proposed plan") + `)?.querySelector('[data-proposal-skill="git.example.com/acme/skills@bbbbbbbbbbbb"]')?.textContent === 'Proposed by a run with skill planner · git.example.com/acme/skills@bbbbbbbbbbbb · sandboxed'`)
	page.check(`(` + section("Planning run") + `)?.querySelector('[data-skill-ref="git.example.com/acme/skills@bbbbbbbbbbbb"]')`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('[role="dialog"]')`)

	page.open("/")
	page.waitFor(`document.querySelector('[data-key="events:toggle"]')`)
	page.click(`[data-key="events:toggle"]`)
	page.waitFor(`document.querySelector('#events-list')?.textContent.includes('operator registered skill review at acme/skills@aaaaaaaaaaaa')`)
	page.check(`(() => {
		const text = document.querySelector('#events-list').textContent;
		return text.includes('operator registered skill planner at git.example.com/acme/skills@bbbbbbbbbbbb') &&
			text.includes('operator updated skill review from aaaaaaaaaaaa to acme/skills@cccccccccccc') &&
			text.includes('operator removed skill planner (was git.example.com/acme/skills@bbbbbbbbbbbb)');
	})()`)
}

func TestBoardPageDialogLabelsOnlySlicesTheMigrationStillMovesAsOnTheOldTimeFloor(t *testing.T) {
	boardBrowserPath(t)
	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ctx := t.Context()
	tier := 2
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", PredictedTier: &tier,
		Slices: []flow.SliceSpec{{Title: "Open slice", Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "Reworking slice", Repo: "acme/app", Approvers: []string{"rev"}}}}}))
	ok(eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	for i, id := range []string{"I1.1", "I1.2"} {
		ok(eng.Claim(ctx, "runner", "", "runner", "", id))
		ok(eng.Submit(ctx, "runner", "", fmt.Sprintf("R%d", i+1), "branch-"+id))
		ok(eng.PROpened(ctx, "github", "", id, "acme/app", i+1, "head-"+id))
	}
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "head-I1.1", true))
	ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	ok(eng.ChecksCompleted(ctx, "github", "", "I1.2", "head-I1.2", false))
	events, err := storage.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		var data map[string]json.RawMessage
		if json.Unmarshal(events[i].Data, &data) == nil {
			delete(data, "feedback_any_time")
			events[i].Data, _ = json.Marshal(data)
		}
	}
	legacy := store.NewMemory()
	if _, err := legacy.Append(ctx, events); err != nil {
		t.Fatal(err)
	}
	old, err := flow.NewEngine(ctx, operatedConfig(), legacy, nil)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []string
	old.View(func(s *flow.State) {
		for _, id := range []string{"I1.1", "I1.2"} {
			statuses = append(statuses, string(s.SliceView(id).Status)+"/"+s.SliceView(id).FeedbackRule)
		}
	})
	if fmt.Sprint(statuses) != "[in_review/time_floor queued/time_floor]" && fmt.Sprint(statuses) != "[in_review/time_floor stalled/time_floor]" {
		t.Fatalf("fixture is not one open and one reworking time_floor slice: %v", statuses)
	}
	page := openBoardBrowser(t, api.Handler(old))
	page.open("/items/I1?workstream=default")
	page.waitFor(`document.querySelector('[role="dialog"]')?.textContent.includes('Open slice')`)
	page.waitFor(`document.querySelectorAll('[role="dialog"] [data-feedback-rule="time_floor"]').length >= 1`)
	page.check(`document.querySelectorAll('[role="dialog"] [data-feedback-rule="time_floor"]').length === 1 && document.querySelector('[role="dialog"] [data-feedback-rule="time_floor"]').textContent.includes('not yet moved')`)
}

func TestBoardPageBackdropScrim(t *testing.T) {
	boardBrowserPath(t)
	eng, storage, clock, _, _ := boardPageFixture(t)
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "intake example", Workstream: "example", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("synced")
			return nil
		}},
	}
	health.Register(loops)
	supervise.Run(t.Context(), loops, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	svc.Health(health)
	svc.Ready(eng, storage)
	page := openBoardBrowser(t, svc)
	page.allowOptionalErrors(browserErrorEntry{"/v1/whoami", http.StatusUnauthorized})
	page.media("light")
	page.open("/?workstream=example")

	// The loop-health Popover uses an invisible backdrop that must stay transparent.
	page.waitFor(`document.querySelector('button[aria-label="Ready loop health"]')`)
	page.click(`button[aria-label="Ready loop health"]`)
	page.waitFor(`document.querySelector('.MuiBackdrop-invisible')`)
	page.check(`getComputedStyle(document.querySelector('.MuiBackdrop-invisible')).backgroundColor === 'rgba(0, 0, 0, 0)'`)
	page.key("Escape")
	page.waitFor(`!document.querySelector('.MuiBackdrop-invisible')`)

	// A Dialog keeps its visible scrim.
	page.navigate("/items/I1?workstream=example")
	page.waitFor(`document.querySelector('[role="dialog"]') && document.querySelector('.MuiBackdrop-root:not(.MuiBackdrop-invisible)')`)
	page.check(`getComputedStyle(document.querySelector('.MuiBackdrop-root:not(.MuiBackdrop-invisible)')).backgroundColor === 'rgba(0, 0, 0, 0.55)'`)
}
