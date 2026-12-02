package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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

func boardPageFixture(t *testing.T) (*flow.Engine, *store.Memory, func() time.Time, string, []flow.BacklogItem) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	log := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), log, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	readyLimit := 35
	ok(eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{Ready: &readyLimit}))
	ok(eng.CreateWorkstream(ctx, "pat", "", "team", flow.PartialLimits{}))
	longLabel := strings.Repeat("a", 40)
	items := []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Report", Owner: "pat", Labels: []string{"Slow", "business"}, Slices: []flow.SliceSpec{{Title: "Running report slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Export", Owner: "pat", Labels: []string{"business"}, Slices: []flow.SliceSpec{{Title: "Review export slice", Repo: "acme/app", Approvers: []string{"sam"}}}},
	}
	for number := 3; number <= 35; number++ {
		items = append(items, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: fmt.Sprintf("Ready item %d", number), Owner: "pat", Labels: []string{longLabel}})
	}
	items[2].Labels = []string{"business"}
	items[3].Title = "Update the documentation and onboarding guide for the workstream status reporting tool"
	ok(eng.SyncBacklog(ctx, "pat", "", "example", items))
	for _, id := range []string{"I1", "I2"} {
		ok(eng.StartPlan(ctx, "pat", "", "example", id))
		if id == "I2" {
			ok(eng.ProposePlan(ctx, "planner", "", id, items[1].Slices, "merger"))
		}
		ok(eng.ApprovePlan(ctx, "pat", "", id, nil))
	}
	items = items[:32]
	ok(eng.IntakeBacklog(ctx, "pat", "", "example", items))
	ok(eng.Claim(ctx, "pat", "", "laptop", "example", "I1.1"))
	ok(eng.Assign(ctx, "pat@example.com", "", "I1", "platform<example>"))
	ok(eng.Claim(ctx, "pat", "", "laptop", "example", "I2.1"))
	ok(eng.Submit(ctx, "pat", "", "R2", "export"))
	ok(eng.PROpened(ctx, "pat", "", "I2.1", "acme/app", 7, "abcdef0"))
	ok(eng.ChecksCompleted(ctx, "pat", "", "I2.1", "abcdef0", true))
	ok(eng.ReadyForReview(ctx, "pat", "", "I2.1"))
	ok(eng.PRApproved(ctx, "github", "", "I2.1", "abcdef0", "sam"))
	ok(eng.MergeReadiness(ctx, "github", "", "I2.1", "acme/app", 7, "abcdef0", "", true, ""))
	ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "lee"))
	ok(eng.SyncBacklog(ctx, "pat", "", "team", []flow.BacklogItem{
		{Ref: "TEAM-1", Title: "Team-only work", Owner: "sam", Slices: []flow.SliceSpec{{Title: "Team-only slice", Repo: "acme/app"}}},
		{Ref: "TEAM-2", Title: "Proposed <example>", Owner: "pat"},
	}))
	ok(eng.StartPlan(ctx, "sam", "", "team", "I36"))
	ok(eng.ApprovePlan(ctx, "sam", "", "I36", nil))
	planningClaim, err := eng.ClaimPlan(ctx, "pat", "", "laptop", "team", "I37")
	ok(planningClaim, err)
	planner, err := eng.RunGrant(planningClaim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	ok(eng.ProposePlanForRun(flow.WithRunGrant(ctx, planner), "pat", "", planner.RunID, "I37", []flow.SliceSpec{{Title: "Proposed slice", Repo: "acme/app"}}))
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "DEFAULT-1", Title: "Default Ready one", Owner: "pat"},
		{Ref: "DEFAULT-2", Title: "Default Ready two", Owner: "pat"},
		{Ref: "DEFAULT-3", Title: "Adopt existing report", Owner: "pat", PRs: []string{"acme/app#33"}},
	}))
	zero, one := 0, 1
	ok(eng.CreateWorkstream(ctx, "pat", "", "saturated", flow.PartialLimits{Execute: &zero}))
	ok(eng.SyncBacklog(ctx, "pat", "", "saturated", []flow.BacklogItem{
		{Ref: "SAT-1", Title: "Queued", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Queued slice", Repo: "acme/app"}}},
		{Ref: "SAT-2", Title: "Ready", Owner: "pat"},
	}))
	ok(eng.StartPlan(ctx, "pat", "", "saturated", "I41"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I41", nil))
	ok(eng.SetWorkstreamLimits(ctx, "pat", "", "saturated", flow.PartialLimits{Plan: &zero}))
	ok(eng.CreateWorkstream(ctx, "pat", "", "capacity", flow.PartialLimits{Review: &one}))
	ok(eng.SyncBacklog(ctx, "pat", "", "capacity", []flow.BacklogItem{
		{Ref: "CAP-1", Title: "Mixed slice capacity", Owner: "pat", Slices: []flow.SliceSpec{
			{Title: "Unreserved sibling", Repo: "acme/app"}, {Title: "Reserved sibling", Repo: "acme/app"},
		}},
		{Ref: "CAP-2", Title: "Needs a reservation", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Needs Review", Repo: "acme/app"}}},
	}))
	for _, id := range []string{"I43", "I44"} {
		ok(eng.StartPlan(ctx, "pat", "", "capacity", id))
		ok(eng.ApprovePlan(ctx, "pat", "", id, nil))
	}
	reservation, err := eng.Claim(ctx, "pat", "", "worker", "capacity", "I43.2")
	ok(reservation, err)
	claim, found := flow.ClaimFrom(reservation)
	if !found {
		t.Fatal("fixture is missing a Review reservation")
	}
	ok(eng.ReleaseRun(ctx, "pat", "", claim.RunID))
	now = now.Add(-20 * time.Minute)
	ok(eng.Claim(ctx, "sam", "", "team-runner", "team", "I36.1"))
	var answerFlag string
	eng.View(func(state *flow.State) {
		if state.StageUsage("default").Ready != 3 || state.StageUsage("example").Ready != 30 || state.StageUsage("example").Execute != 1 || state.StageUsage("team").Execute != 1 || state.StageUsage("team").Plan != 1 {
			t.Fatalf("unexpected fixture usage: %+v", state.WorkstreamViews())
		}
		for _, flag := range state.Inbox("lee") {
			if flag.Question == "Which format?" {
				answerFlag = flag.ID
			}
		}
	})
	if answerFlag == "" {
		t.Fatal("fixture is missing its answer flag")
	}
	return eng, log, func() time.Time { return now }, answerFlag, items
}

func TestBoardPage(t *testing.T) {
	ctx := t.Context()
	eng, log, clock, answerFlag, items := boardPageFixture(t)
	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
	before := eng.EventsAfter(0, 0)
	handler := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: true})
	handler.Health(boardPageHealth(ctx, clock))
	handler.Ready(eng, log)
	var mu sync.Mutex
	var change bool
	var pages, reads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		allowed := r.URL.Path == "/" || r.URL.Path == "/board.css" || r.URL.Path == "/board.js" || r.URL.Path == "/favicon.svg" ||
			r.URL.Path == "/v1/board" && r.URL.RawQuery == "" ||
			r.URL.Path == "/v1/events" && len(r.URL.Query()) == 2 && r.URL.Query().Has("after") && r.URL.Query().Has("limit")
		if r.Method != http.MethodGet || !allowed {
			t.Errorf("unexpected board request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, r)
		if r.URL.Path == "/" {
			pages++
		}
		if r.URL.Path == "/v1/board" {
			reads++
			if change && reads == 1 {
				items[2].Labels = []string{" Report "}
				if result, err := eng.IntakeBacklog(ctx, "pat", "", "example", items); err != nil || len(result.Events) != 1 {
					t.Errorf("label update: %+v, %v", result, err)
				}
				if _, err := eng.Unassign(ctx, "sam@example.com", "", "I1"); err != nil {
					t.Errorf("unassign: %v", err)
				}
				if _, err := eng.Assign(ctx, "pat@example.com", "", "I3", "platform<example>"); err != nil {
					t.Errorf("assign: %v", err)
				}
				if _, err := eng.SetOwner(ctx, "pat", "", "I3", "lee"); err != nil {
					t.Errorf("change owner: %v", err)
				}
			}
		}
	}))
	defer server.Close()
	page := newBoardBrowser(t, browser, server.URL)
	page.viewport(1440, 900)
	page.media("light")
	page.open("/")
	page.check(`document.querySelectorAll('#workstreams .finder-link').length === 5 &&
		document.querySelectorAll('.overview-card .last-activity time').length === 5 &&
		document.querySelector('[aria-label="Execute: 1 of 5 used"]') && document.body.innerText.includes('30/35') &&
		!document.querySelector('form, select, textarea, button:not([type=button]), input[name], example') &&
		!document.body.innerText.includes('item_added')`)
	page.check(`document.querySelector('[data-key="ws:team"]').getAttribute('aria-describedby') === 'finder-health-team' &&
		document.querySelector('#finder-health-team .dot-danger[aria-hidden=true]') &&
		document.querySelector('#finder-health-team').innerText === 'Intake failing' &&
		document.querySelector('#finder-health-default .dot-ok') &&
		document.querySelector('#finder-health-default').innerText === 'Loops healthy' &&
		!document.querySelector('#finder-health-example')`)
	page.key("/")
	page.typeText("TeA")
	page.check(`document.querySelectorAll('.overview-card').length === 1 && document.querySelector('.overview-card').dataset.workstream === 'team'`)
	page.key("ArrowDown")
	page.check(`document.activeElement.dataset.key === 'ws:team'`)
	page.key("/")
	page.key("Enter")
	page.check(`location.search === '?workstream=team' && document.querySelector('#view-title').textContent === 'team' &&
		document.getElementById('card-slice-I36.1').classList.contains('lease-expired') &&
		document.getElementById('card-slice-I36.1').innerText.includes('Stale lease')`)
	page.check(`document.querySelector('.loop-health').innerText.includes('Failing · intake failing for') &&
		document.querySelector('.loop-health').innerText.includes('exit 1 <b>bold</b>') &&
		!document.querySelector('.loop-health b, #stage-ready + .empty b') &&
		document.querySelector('.loop-health').innerText.includes('Not run yet · publish board has not run yet') &&
		document.querySelector('.loop-health').innerText.includes('Stopped · dispatch laptop stopped') &&
		document.querySelector('.stream-header').innerText.includes('Loop health since') &&
		document.querySelector('#stage-ready + .empty').innerText.startsWith('Ready is empty because intake has been failing')`)
	page.key("/")
	page.typeText("nonsense")
	page.check(`document.querySelector('#workstreams').innerText.includes('No workstream matches')`)
	page.open("/?workstream=example")
	page.check(`Array.from(document.querySelectorAll('.column h2')).map(x => x.innerText.split(' · ')[0]).join(',') === 'Ready,Plan,Execute,Review,Release' &&
		document.querySelector('#stage-ready').innerText.includes('30/35') && document.querySelector('#stage-execute').innerText.includes('1/5') &&
		document.querySelector('#stage-ready + ul').children.length === 20 && document.querySelector('[data-key="ready:example"]').innerText.includes('10 more in Ready') &&
		document.querySelector('[data-key="shelved:example"]').innerText.includes('3 shelved') &&
		document.querySelector('#stage-plan').parentElement.innerText.includes('plan start') &&
		document.querySelector('#stage-release').parentElement.innerText.includes('PRs merge') && !document.querySelector('#lanes').innerText.includes('Team-only')`)
	page.check(`['ACME-1', 'Report', 'Owner: pat', 'assigned to platform<example> by pat@example.com', 'claimed by laptop', 'left', '0/1 slices merged']
		.every(text => document.getElementById('card-slice-I1.1').innerText.includes(text)) &&
		document.getElementById('card-slice-I2.1').querySelector('a[title="acme/app#7"][target="_blank"][rel~="noopener"]').href === 'https://github.com/acme/app/pull/7' &&
		['Ready to merge', 'for @merger'].every(text => document.getElementById('card-slice-I2.1').innerText.includes(text))`)
	page.focus(`#card-item-I3 .card-title`)
	page.key("ArrowRight")
	page.check(`document.activeElement.closest('article').id === 'card-slice-I1.1'`)
	page.key("ArrowLeft")
	page.key("ArrowDown")
	page.check(`document.activeElement.closest('article').id === 'card-item-I4'`)
	page.click(`[id="card-slice-I2.1"] .card-title`)
	page.check(`location.search === '?workstream=example&item=I2' && document.querySelector('#detail').open &&
		document.activeElement.textContent === 'Close' && document.title.includes('ACME-2') &&
		['I2.1', 'approved', 'acme/app', 'Checks passed', 'Merge acme/app#7', 'merger is responsible'].every(text => document.querySelector('#detail').innerText.includes(text)) &&
		Array.from(document.querySelectorAll('#detail .activity li')).findIndex(x => x.innerText.includes('pat recorded PR acme/app#7 for I2.1')) <
		Array.from(document.querySelectorAll('#detail .activity li')).findIndex(x => x.innerText.includes('pat added ACME-2'))`)
	page.key("Shift+Tab")
	page.check(`document.activeElement.dataset.key === 'detail:next:pr'`)
	page.key("Tab")
	page.check(`document.activeElement.dataset.key === 'detail:close'`)
	page.key("Escape")
	page.check(`!document.querySelector('#detail').open && location.search === '?workstream=example' &&
		document.activeElement.dataset.key === 'slice:I2.1:title'`)
	page.open("/?workstream=example&item=I2")
	page.check(`document.querySelector('#detail').open && document.querySelector('#detail-title').textContent.includes('ACME-2') &&
		document.querySelector('#detail .activity').textContent.includes('planner proposed 1 slices for ACME-2')`)
	page.open("/?workstream=team&item=I2")
	page.check(`document.querySelector('#detail-title').textContent === 'No item I2 on this board'`)
	page.open("/?workstream=example&item=I999")
	page.check(`document.querySelector('#detail-title').textContent === 'No item I999 on this board'`)
	page.open("/?workstream=example&item=I1")
	page.check(`document.querySelector('#detail').innerText.includes('Which format?') &&
		document.querySelector('#detail code').textContent === ` + strconv.Quote(`metronome answer `+answerFlag+` "ANSWER"`))
	page.open("/?workstream=team&item=I37")
	page.check(`document.querySelector('#detail code').textContent === 'metronome plan approve I37' &&
		document.querySelector('#detail-title').textContent.includes('Proposed <example>') && !document.querySelector('example') &&
		document.querySelector('#card-item-I37').textContent.includes('proposed by runner laptop, launched by pat') &&
		Array.from(document.querySelectorAll('#detail section')).some(section => section.querySelector('h3')?.textContent === 'Proposed plan' && section.textContent.includes('proposed by runner laptop, launched by pat')) &&
		document.querySelector('#detail .activity').textContent.includes('proposed by runner laptop, launched by pat, under run ')`)
	page.open("/?workstream=example&item=I4")
	page.check(`document.querySelector('#detail code').textContent === 'metronome plan start --workstream example I4'`)
	for _, width := range []int{390, 430, 768, 1440} {
		page.viewport(width, 900)
		if lines := string(page.eval(`(() => {
			const range = document.createRange();
			range.selectNodeContents(document.querySelector('[data-key="detail:close"]'));
			return range.getClientRects().length;
		})()`)); lines != "1" {
			t.Errorf("Close spans %s lines at %dpx with a long item title, want one", lines, width)
		}
	}
	page.call("Browser.grantPermissions", map[string]any{"origin": server.URL, "permissions": []string{"clipboardReadWrite", "clipboardSanitizedWrite"}}, false)
	page.click(`[data-key="detail:copy"]`)
	page.waitFor(`document.querySelector('#detail [aria-live]').textContent === 'Copied'`)
	page.check(`navigator.clipboard.readText().then(text => text === 'metronome plan start --workstream example I4')`)
	page.open("/?workstream=default&item=I40")
	if got := string(page.eval(`(() => {
		const step = Array.from(document.querySelectorAll('#detail section')).find(section => section.querySelector('h3')?.textContent === 'Next step');
		return {text: step.innerText, command: step.querySelector('code')?.textContent ?? null};
	})()`)); !strings.Contains(got, "adoption") || !strings.Contains(got, "acme/app#33") || !strings.Contains(got, `"command":null`) {
		t.Errorf("Ready item with a source PR should explain adoption instead of giving a command; got %s", got)
	}
	for _, tt := range []struct {
		path, stage, capacity string
	}{
		{"/?workstream=saturated&item=I41", "Execute", "0/0"},
		{"/?workstream=capacity&item=I44", "Review", "1/1"},
		{"/?workstream=saturated&item=I42", "Plan", "0/0"},
	} {
		page.open(tt.path)
		page.check(`document.querySelector('#stage-` + strings.ToLower(tt.stage) + `').textContent.includes('` + tt.capacity + `')`)
		if got := string(page.eval(`(() => {
			const step = Array.from(document.querySelectorAll('#detail section')).find(section => section.querySelector('h3')?.textContent === 'Next step');
			return {text: step.innerText, command: step.querySelector('code')?.textContent ?? null};
		})()`)); !strings.Contains(got, "Waiting") || !strings.Contains(got, tt.stage) || !strings.Contains(got, `"command":null`) {
			t.Errorf("%s should explain the %s capacity wait without a command; got %s", tt.path, tt.stage, got)
		}
	}
	page.open("/?workstream=capacity&item=I43")
	if got := string(page.eval(`document.querySelector('#detail code')?.textContent ?? null`)); got != `"metronome next --runner NAME --slice I43.2"` {
		t.Errorf("expected a claim for the sibling that already holds its slots; got %s", got)
	}
	page.open("/?workstream=example&label=business")
	page.check(`document.querySelector('#stage-ready').textContent.includes('30/35') &&
		document.querySelector('#stage-ready').parentElement.innerText.includes('Showing 1 of 33') && !document.getElementById('card-item-I4')`)
	page.open("/?workstream=nope")
	page.check(`document.querySelector('#lanes').textContent.includes('No workstream named nope')`)
	page.open("/")
	page.click(`#workstreams button[aria-label="Favorite team"]`)
	page.check(`document.querySelector('#workstreams button[aria-label="Favorite team"]').getAttribute('aria-pressed') === 'true' &&
		localStorage.getItem('metronome.favorites') === '["team"]'`)
	page.click(`[data-key="tab:favorites"]`)
	page.check(`location.search === '?filter=favorites'`)
	page.open("/?filter=favorites")
	page.check(`document.querySelectorAll('#workstreams .finder-link').length === 1 && document.querySelectorAll('.overview-card').length === 1 &&
		document.querySelector('.overview-card').dataset.workstream === 'team'`)
	page.click(`#workstreams button[aria-label="Favorite team"]`)
	page.check(`document.querySelector('#lanes').textContent.includes('No favorites yet')`)
	page.open("/?filter=mine")
	page.check(`document.querySelector('#lanes').textContent.includes('Set who you are') && document.activeElement.id !== 'me'`)
	page.click(`#lanes [data-key="overview:set-me"]`)
	page.check(`document.activeElement.id === 'me'`)
	for _, identity := range []string{"merger", "sam", "platform<example>", "laptop", "lee", "SAM", "sam, Lee"} {
		page.eval(`document.getElementById('me').select()`)
		page.typeText(identity)
		page.key("Enter")
		page.check(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity))
		want := map[string]string{"merger": "I2", "sam": "I2,I36", "SAM": "I2,I36", "sam, Lee": "I1,I2,I36"}[identity]
		if want == "" {
			want = "I1"
		}
		page.check(`Array.from(document.querySelectorAll('.my-work article')).map(x => x.dataset.card).join(',') === ` + strconv.Quote(want))
		if identity == "merger" {
			page.check(`document.querySelector('.overview-card[data-workstream="example"]').innerText.includes('1 mine')`)
		}
	}
	page.open("/?workstream=example&filter=mine")
	page.check(`document.querySelector('#stage-execute').textContent.includes('1/5') && document.getElementById('card-slice-I1.1') &&
		document.getElementById('card-slice-I2.1') && !document.getElementById('card-item-I3')`)
	page.viewport(390, 844)
	page.check(`getComputedStyle(document.getElementById('rail')).display === 'none'`)
	page.click(`#rail-toggle`)
	page.check(`document.getElementById('rail-toggle').getAttribute('aria-expanded') === 'true'`)
	page.key("Escape")
	page.check(`document.getElementById('rail-toggle').getAttribute('aria-expanded') === 'false' &&
		Array.from(document.querySelectorAll('.column')).every((node, i, cols) => !i || node.offsetTop > cols[i-1].offsetTop) &&
		document.documentElement.scrollWidth <= innerWidth`)
	page.open("/?filter=mine")
	for _, color := range []string{"light", "dark"} {
		page.media(color)
		page.check(`(() => {
			const luminance = color => {
				const parts = color.match(/[\d.]+/g).slice(0, 3).map(x => Number(x) / 255);
				return parts.map(x => x <= .04045 ? x / 12.92 : ((x + .055) / 1.055) ** 2.4)
					.reduce((sum, x, i) => sum + x * [.2126, .7152, .0722][i], 0);
			};
			const selector = '.muted, .tone-info, .tone-ok, .tone-warn, .tone-danger, .dot, a[href]';
			const nodes = Array.from(document.querySelectorAll(selector)).filter(node => node.getClientRects().length);
			return ['info', 'ok', 'warn', 'danger'].every(tone => nodes.some(node => node.classList.contains('tone-' + tone))) &&
				(luminance(getComputedStyle(document.body).backgroundColor) < .2) === ` + strconv.FormatBool(color == "dark") + ` &&
				nodes.every(node => {
					let bg = node.classList.contains('dot') ? node.parentElement : node;
					while (getComputedStyle(bg).backgroundColor === 'rgba(0, 0, 0, 0)') bg = bg.parentElement;
					const a = luminance(getComputedStyle(node).color), b = luminance(getComputedStyle(bg).backgroundColor);
					return (Math.max(a,b) + .05) / (Math.min(a,b) + .05) >= (node.classList.contains('dot') ? 3 : 4.5);
				});
		})()`)
	}
	page.open("/?workstream=example&item=I1")
	page.check(`getComputedStyle(document.getElementById('detail')).transitionDuration === '0s'`)
	if !reflect.DeepEqual(before, eng.EventsAfter(0, 0)) {
		t.Fatal("page reads changed log")
	}
	mu.Lock()
	change, pages, reads = true, 0, 0
	mu.Unlock()
	page.open("/?workstream=example")
	page.waitFor(`document.querySelector('#card-item-I3.changed') &&
		document.querySelector('#status').textContent.includes('changes since') &&
		document.querySelector('[href*="label=report"]')`)
	page.check(`!document.getElementById('card-slice-I1.1').innerText.includes('assigned to') &&
		document.getElementById('card-item-I3').innerText.includes('assigned to platform<example> by pat@example.com') &&
		document.getElementById('card-item-I3').innerText.includes('Owner: lee (was pat)') &&
		document.querySelector('#events').innerText.includes('sam@example.com unassigned ACME-1') &&
		document.querySelector('#events').innerText.includes('pat changed the owner of ACME-3 “Ready item 3” from pat to lee') &&
		document.querySelector('#events').innerText.includes('pat@example.com assigned ACME-3') && !document.querySelector('example')`)
	mu.Lock()
	if pages != 1 || reads < 2 {
		t.Errorf("expected a refresh without navigation: %d page loads, %d board reads", pages, reads)
	}
	mu.Unlock()
	after := eng.EventsAfter(0, 0)
	if len(after) != len(before)+4 || !reflect.DeepEqual(before, after[:len(before)]) ||
		after[len(before)].Type != flow.EvItemUpdated || after[len(before)+1].Type != flow.EvItemUnassigned ||
		after[len(before)+2].Type != flow.EvItemAssigned || after[len(before)+3].Type != flow.EvItemOwnerChanged {
		t.Fatal("unexpected events during page refresh")
	}
}

func boardPageHealth(ctx context.Context, clock func() time.Time) *supervise.Health {
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "intake default", Workstream: "default", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("added 2 items")
			return nil
		}},
		{Name: "intake team", Workstream: "team", Kind: "intake", Every: time.Minute, Round: func(context.Context) error {
			return errors.New("exit 1 <b>bold</b>")
		}},
		{Name: "dispatch team/laptop", Workstream: "team", Kind: "dispatch", Target: "laptop", Stage: "execute", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Stopped(errors.New("failed runs"))
			return nil
		}},
	}
	health.Register(append(loops, supervise.Loop{Name: "publish team/board", Workstream: "team", Kind: "publish", Target: "board"}))
	supervise.Run(ctx, loops, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	return health
}

func TestBoardPageOwnerHandoff(t *testing.T) {
	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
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
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	page := newBoardBrowser(t, browser, server.URL)
	page.viewport(1440, 900)
	page.open("/?workstream=default&item=I1")
	page.check(`document.querySelector('#detail').innerText.includes('Owner: pat') &&
		document.querySelector('#detail').innerText.includes('F1 · pat · answer · I1')`)
	ok(eng.SetOwner(ctx, "pat", "", "I1", "lee"))
	items[0].Owner = "lee"
	ok(eng.IntakeBacklog(ctx, "intake", "", "default", items))
	items[0].Owner = "sam"
	ok(eng.IntakeBacklog(ctx, "intake", "", "default", items))
	page.waitFor(`document.querySelector('#detail').innerText.includes('Owner: sam (was lee)') &&
		document.querySelector('#events').innerText.includes('from lee to sam')`)
	page.check(`document.getElementById('card-item-I1').innerText.includes('Owner: sam (was lee)') &&
		document.querySelector('#detail').innerText.includes('F1 · sam · answer · I1') &&
		['pat changed the owner of ACME-1 “Export” from pat to lee; moved 1 ask',
		 'the source now names lee as owner of ACME-1 “Export”',
		 'the source changed the owner of ACME-1 “Export” from lee to sam; moved 1 ask']
		.every(text => document.querySelector('#events').innerText.includes(text) &&
			document.querySelector('#detail .activity').innerText.includes(text))`)
	page.open("/?workstream=default&filter=mine")
	setIdentity := func(identity string) {
		t.Helper()
		page.eval(`document.getElementById('me').select()`)
		page.typeText(identity)
		page.key("Enter")
		page.check(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity))
	}
	setIdentity("pat")
	page.check(`!document.getElementById('card-item-I1')`)
	setIdentity("sam")
	page.check(`document.getElementById('card-item-I1').innerText.includes('Owner: sam (was lee)')`)
}

func TestBoardPagePlanGate(t *testing.T) {
	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
	eng := planGateFixture(t)
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	page := newBoardBrowser(t, browser, server.URL)
	page.open("/")
	page.check(`document.querySelector('.overview-card[data-workstream="example"]').innerText.includes('Plan gate: a person approves tier 2 and above')`)
	page.open("/?workstream=example&item=I1")
	page.check(`document.querySelector('.stream-header').innerText.includes('Plan gate: a person approves tier 2 and above') &&
		document.querySelector('#detail').innerText.includes('plan send-back I1') &&
		document.querySelector('#detail').innerText.includes('Claim the next available slice.') &&
		Array.from(document.querySelectorAll('#detail .activity li')).filter(row =>
			row.innerText.includes("approved automatically by the workstream's plan gate") && !row.innerText.includes('answered') && !row.innerText.includes('asked')).length === 2`)
	page.open("/?workstream=example&item=I2")
	page.check(`document.querySelector('#detail .activity').innerText.includes('metronome approved the plan for ACME-2') &&
		!document.querySelector('#detail .activity').innerText.includes('approved automatically')`)
}

func planGateFixture(t *testing.T) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{}))
	tier := 1
	ok(eng.SyncBacklog(ctx, "pat", "", "example", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Import", Owner: "metronome", PredictedTier: &tier},
	}))
	ok(eng.StartPlan(ctx, "metronome", "", "example", "I2"))
	ok(eng.ProposePlan(ctx, "planner", "", "I2", []flow.SliceSpec{{Title: "Import CSV", Repo: "acme/app"}}, "metronome"))
	ok(eng.ApprovePlan(ctx, "metronome", "", "I2", nil))
	ok(eng.SetPlanGate(ctx, "pat", "", "example", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	claim, err := eng.ClaimPlan(ctx, "planner", "", "laptop", "example", "I1")
	ok(claim, err)
	grant, err := eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	ok(eng.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", "R1", "I1", []flow.SliceSpec{{Title: "Export CSV", Repo: "acme/app"}}))
	return eng
}

func mergeHandoffFixture(t *testing.T) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "pat", "", "", "I1"))
	ok(eng.ProposePlan(ctx, "pat", "", "I1", []flow.SliceSpec{
		{Title: "Export endpoint", Repo: "acme/app"}, {Title: "Export docs", Repo: "acme/app"},
	}, "merger"))
	tier := 1
	ok(eng.ApprovePlan(ctx, "merger", "", "I1", &tier))
	for i := 1; i <= 2; i++ {
		sliceID := fmt.Sprintf("I1.%d", i)
		branch := fmt.Sprintf("export-%d", i)
		result, err := eng.Claim(ctx, "dev", "", "runner", "", sliceID)
		ok(result, err)
		claim, found := flow.ClaimFrom(result)
		if !found {
			t.Fatalf("no claim for %s", sliceID)
		}
		ok(eng.Submit(ctx, "dev", "", claim.RunID, branch))
		ok(eng.PROpened(ctx, "github", "", sliceID, "acme/app", i+6, branch))
		ok(eng.ChecksCompleted(ctx, "github", "", sliceID, branch, true))
		ok(eng.ReadyForReview(ctx, "github", "", sliceID))
		ok(eng.PRApproved(ctx, "github", "", sliceID, branch, "rev"))
	}
	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 7, "export-1", "", true, ""))
	ok(eng.MergeReadiness(ctx, "github", "", "I1.2", "acme/app", 8, "export-2", "", true, ""))

	return eng
}

func TestBoardPageMergeHandoff(t *testing.T) {
	ctx := t.Context()
	ok := uiV2RequireResult(t)
	eng := mergeHandoffFixture(t)

	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
	server := httptest.NewServer(api.Handler(eng))
	t.Cleanup(server.Close)
	page := newBoardBrowser(t, browser, server.URL)
	page.viewport(1440, 900)
	page.open("/?filter=mine")
	setIdentity := func(identity string) {
		t.Helper()
		page.focus("#me")
		page.eval(`document.getElementById('me').select()`)
		page.typeText(identity)
		page.key("Enter")
		page.check(`localStorage.getItem('metronome.me') === ` + strconv.Quote(identity))
	}
	setIdentity("observer")
	page.check(`!document.querySelector('.my-work article') && !document.querySelector('#attention a')`)
	setIdentity("merger")
	page.check(`document.querySelectorAll('.my-work article').length === 1 &&
		document.querySelector('.overview-card[data-workstream="default"]').innerText.includes('2 asks · 1 mine') &&
		Array.from(document.querySelectorAll('.my-work article .tone-ok')).filter(badge => badge.textContent === 'Ready to merge').length === 2`)
	page.open("/?workstream=default&filter=mine")
	page.check(`document.getElementById('card-slice-I1.1').innerText.includes('Ready to merge') &&
		document.getElementById('card-slice-I1.2').innerText.includes('Ready to merge') &&
		['merger · I1.1 ready to merge acme/app#7', 'merger · I1.2 ready to merge acme/app#8']
			.every(text => document.querySelector('#attention').innerText.includes(text))`)
	page.click(`[id="card-slice-I1.1"] .card-title`)
	page.check(`document.querySelector('#detail').open &&
		['Ready to merge', 'for @merger', 'Merge acme/app#7', 'merger is responsible']
			.every(text => document.querySelector('#detail').innerText.includes(text)) &&
		document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/7' &&
		!document.querySelector('#detail code')`)

	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 7, "export-1", "", false, "PR closed without merging"))
	page.eval(`refresh()`)
	page.waitFor(`document.querySelector('#detail .activity').innerText.includes('I1.1 merge ask closed: PR closed without merging')`)
	page.check(`!document.getElementById('card-slice-I1.1').innerText.includes('Ready to merge') &&
		!document.querySelector('#attention').innerText.includes('ready to merge acme/app#7') &&
		document.querySelector('[data-key="detail:next:pr"]').href === 'https://github.com/acme/app/pull/8'`)

	ok(eng.MergeReadiness(ctx, "github", "", "I1.2", "acme/app", 8, "export-2", "", false, "no longer ready: behind its base"))
	page.eval(`refresh()`)
	page.waitFor(`document.querySelector('#detail .activity').innerText.includes('I1.2 merge ask closed: no longer ready: behind its base')`)
	page.check(`!document.querySelector('#detail').innerText.includes('Ready to merge') &&
		!document.querySelector('#detail').innerText.includes('merger is responsible') &&
		!document.querySelector('#attention').innerText.includes('ready to merge')`)
}

func TestBoardPageThemed(t *testing.T) {
	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
	assets := themedBoardFixture(t)
	st := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Brand(assets)
	svc.Ready(eng, st)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query := r.URL.Path, r.URL.Query()
		allowed := false
		switch path {
		case "/", "/board.css", "/board.js", "/brand/logo", "/brand/logo-dark", "/brand/favicon", "/brand/theme.css", "/v1/board":
			allowed = r.URL.RawQuery == "" || path == "/" && r.URL.RawQuery == "workstream=default"
		case "/v1/events":
			allowed = len(query) == 2 && query.Has("after") && query.Has("limit")
		}
		if r.Method != http.MethodGet || !allowed {
			t.Errorf("unexpected themed board request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		svc.ServeHTTP(w, r)
	}))
	defer server.Close()
	page := newBoardBrowser(t, browser, server.URL)
	page.media("light")
	page.open("/?workstream=default")
	page.check(`document.title === 'default · Acme Delivery' &&
		document.querySelector('.brand a').textContent === 'Acme Delivery' &&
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
}

func themedBoardFixture(t *testing.T) *brand.Assets {
	t.Helper()
	dir := t.TempDir()
	const logo = `<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32"><circle cx="16" cy="16" r="15"/></svg>`
	const theme = `:root { --accent-text: #005648; --font: monospace; }
@media (prefers-color-scheme: dark) { :root { --accent-text: #adf6e5; } }`
	for file, data := range map[string]string{"logo.svg": logo, "dark.svg": logo, "theme.css": theme} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	icon, err := os.Create(filepath.Join(dir, "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := png.Encode(icon, image.NewRGBA(image.Rect(0, 0, 16, 16)))
	if err := icon.Close(); encodeErr != nil || err != nil {
		t.Fatal(encodeErr, err)
	}
	name := "Acme Delivery"
	assets, err := brand.Load(&brand.Config{Name: &name, Logo: "logo.svg", LogoDark: "dark.svg", Favicon: "icon.png", Theme: "theme.css"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	return assets
}

func TestBoardPageLoopHealthRefresh(t *testing.T) {
	browser := os.Getenv("METRONOME_BROWSER")
	if browser == "" {
		t.Skip("set METRONOME_BROWSER to a Chromium executable to test live board rendering")
	}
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
	server := httptest.NewServer(svc)
	defer server.Close()
	page := newBoardBrowser(t, browser, server.URL)
	page.viewport(1440, 900)
	page.open("/?workstream=team")
	page.check(`!document.querySelector('.finder-health, .loop-health') &&
		document.querySelector('#stage-ready + .empty').textContent.startsWith('Nothing Ready.')`)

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
		page.eval(`refresh()`)
		page.waitFor(condition)
		page.check(`document.querySelector('#status').hidden`)
	}
	refresh(`document.querySelector('#stage-ready + .empty').textContent === 'Ready is empty: intake is running its first round.' &&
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
	refresh(`document.querySelector('#stage-ready + .empty').textContent.startsWith('Ready is empty because intake has been failing') &&
		document.querySelector('#stage-plan + .empty').textContent.startsWith('Plan is empty because dispatch planner stopped') &&
		document.querySelector('#stage-review + .empty').textContent.startsWith('Review is empty because GitHub polling has been failing') &&
		document.querySelector('#stage-review + .empty').textContent.includes('exit 1 <b>bold</b>') &&
		!document.querySelector('#stage-review + .empty b, .loop-health b') &&
		document.querySelector('#finder-health-team').textContent === 'Intake failing' &&
		document.querySelector('#finder-health-default').textContent === 'GitHub polling failing'`)
	page.check(`/^Execute is empty: dispatch builder last ran .+ ago; no work to claim\.$/.test(document.querySelector('#stage-execute + .empty').textContent)`)

	intake.Round = func(ctx context.Context) error {
		supervise.ReporterFrom(ctx).Summarize("found nothing new")
		return nil
	}
	poll.Round = func(context.Context) error { return nil }
	supervise.Run(ctx, []supervise.Loop{intake, poll}, options)
	refresh(`document.querySelector('#stage-ready + .empty').textContent.endsWith('and found nothing new.') &&
		document.querySelector('#stage-review + .empty').textContent.startsWith('Nothing in review.') &&
		document.querySelector('#finder-health-team').textContent === 'Dispatch stopped' &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy'`)
	page.check(`document.querySelector('[data-key="ws:team"]').getAttribute('aria-describedby') === 'finder-health-team' &&
		document.querySelector('#finder-health-team .dot-warn[aria-hidden=true]') &&
		document.querySelector('.stream-header').textContent.includes('Loop health since')`)
	page.open("/?workstream=default&label=other")
	page.check(`document.querySelector('#stage-ready').parentElement.textContent.includes('No matching cards in Ready.') &&
		document.querySelector('#finder-health-default').textContent === 'Loops healthy'`)
	page.open("/?workstream=default&filter=mine")
	page.check(`document.querySelector('#stage-ready').parentElement.textContent.includes('No matching cards in Ready.')`)
	if got := eng.LastSeq(); got != before {
		t.Fatalf("loop health wrote events: sequence %d -> %d", before, got)
	}
}

type boardCDPMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type boardBrowser struct {
	t       *testing.T
	origin  string
	session string
	id      int
	input   *os.File
	output  <-chan boardCDPMessage
	errors  errorAllowance
}

func newBoardBrowser(t *testing.T, browser, origin string) *boardBrowser {
	t.Helper()
	readCommands, sendCommands, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sendCommands.Close(); readCommands.Close() })
	readMessages, sendMessages, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { readMessages.Close(); sendMessages.Close() })
	args := []string{"--headless", "--remote-debugging-pipe", "--no-first-run", "--disable-background-networking",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1, EXCLUDE localhost", "--user-data-dir=" + t.TempDir()}
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	cmd := exec.Command(browser, append(args, "about:blank")...)
	cmd.ExtraFiles = []*os.File{readCommands, sendMessages}
	browserLog, err := os.CreateTemp(t.TempDir(), "chromium-")
	if err != nil {
		t.Fatal(err)
	}
	defer browserLog.Close()
	cmd.Stderr = browserLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	readCommands.Close()
	sendMessages.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	messages := make(chan boardCDPMessage, 32)
	done := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(messages)
		reader := bufio.NewReader(readMessages)
		for {
			raw, err := reader.ReadBytes(0)
			if err != nil {
				return
			}
			var message boardCDPMessage
			if err := json.Unmarshal(raw[:len(raw)-1], &message); err != nil {
				t.Errorf("Chromium message: %v", err)
				return
			}
			select {
			case messages <- message:
			case <-done:
				return
			}
		}
	}()
	b := &boardBrowser{t: t, origin: origin, input: sendCommands, output: messages}
	t.Cleanup(func() {
		b.send("Browser.close", nil, false)
		select {
		case err := <-exited:
			if err != nil {
				t.Errorf("Chromium exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
			t.Error("Chromium did not exit after Browser.close")
		}
		close(done)
		readMessages.Close()
		<-readerDone
		for message := range messages {
			b.checkEvent(message)
		}
		if missing := b.errors.missing(); len(missing) != 0 {
			t.Errorf("missing Chromium error entries: %v", missing)
		}
		if t.Failed() {
			if log, err := os.ReadFile(browserLog.Name()); err == nil {
				t.Logf("Chromium stderr:\n%s", log)
			}
		}
	})
	target := b.call("Target.createTarget", map[string]string{"url": "about:blank"}, false)
	var created struct{ TargetID string }
	b.decode(target, &created)
	var attached struct{ SessionID string }
	b.decode(b.call("Target.attachToTarget", map[string]any{"targetId": created.TargetID, "flatten": true}, false), &attached)
	b.session = attached.SessionID
	for _, method := range []string{"Runtime.enable", "Page.enable", "Log.enable"} {
		b.call(method, nil, true)
	}
	return b
}

func (b *boardBrowser) decode(raw json.RawMessage, dst any) {
	b.t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		b.t.Fatalf("decode Chromium response %s: %v", raw, err)
	}
}

func (b *boardBrowser) send(method string, params any, session bool) error {
	b.id++
	msg := map[string]any{"id": b.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session {
		msg["sessionId"] = b.session
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = b.input.Write(append(raw, 0))
	return err
}

func (b *boardBrowser) checkEvent(message boardCDPMessage) {
	switch message.Method {
	case "Runtime.exceptionThrown":
		b.t.Errorf("Chromium exception: %s", message.Params)
	case "Runtime.consoleAPICalled":
		var details struct{ Type string }
		b.decode(message.Params, &details)
		if details.Type == "error" {
			b.t.Errorf("Chromium %s: %s", message.Method, message.Params)
		}
	case "Log.entryAdded":
		var details struct{ Entry browserLogEntry }
		b.decode(message.Params, &details)
		if details.Entry.Level != "error" {
			return
		}
		entry, ok := details.Entry.httpError()
		if !ok || b.errors.observe(entry) != nil {
			b.t.Errorf("unexpected Chromium error: %s", message.Params)
		}
	}
}

func (b *boardBrowser) allowErrors(entries ...browserErrorEntry) {
	b.errors = errorAllowance{remaining: append([]browserErrorEntry(nil), entries...)}
}

func (b *boardBrowser) extraHeaders(headers map[string]string) {
	b.call("Network.enable", nil, true)
	b.call("Network.setExtraHTTPHeaders", map[string]any{"headers": headers}, true)
}

func (b *boardBrowser) call(method string, params any, session bool) json.RawMessage {
	b.t.Helper()
	if err := b.send(method, params, session); err != nil {
		b.t.Fatalf("Chromium %s: %v", method, err)
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case message, open := <-b.output:
			if !open {
				b.t.Fatalf("Chromium %s: %v", method, io.EOF)
			}
			b.checkEvent(message)
			if message.ID == b.id {
				if message.Error != nil {
					b.t.Fatalf("Chromium %s: %s", method, message.Error)
				}
				return message.Result
			}
		case <-deadline.C:
			b.t.Fatalf("Chromium %s timed out", method)
		}
	}
}

func (b *boardBrowser) eval(expression string) json.RawMessage {
	b.t.Helper()
	var result struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	b.decode(b.call("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}, true), &result)
	if result.ExceptionDetails != nil {
		b.t.Fatalf("Chromium evaluate %s: %s", expression, result.ExceptionDetails)
	}
	return result.Result.Value
}

func (b *boardBrowser) dom() string {
	var dom string
	b.decode(b.eval("document.documentElement.outerHTML"), &dom)
	return dom
}

func (b *boardBrowser) check(expression string) {
	b.t.Helper()
	if string(b.eval("Promise.resolve("+expression+").then(Boolean)")) != "true" {
		b.t.Fatalf("browser check failed: %s\n%s", expression, b.dom())
	}
}

func (b *boardBrowser) waitFor(expression string) {
	b.t.Helper()
	for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if string(b.eval("Boolean("+expression+")")) == "true" {
			return
		}
	}
	b.t.Fatalf("browser timed out waiting for %s\n%s", expression, b.dom())
}

func (b *boardBrowser) open(path string) {
	b.t.Helper()
	b.navigate(path)
	b.waitFor(`document.getElementById('updated')?.textContent.startsWith('Last updated')`)
}

func (b *boardBrowser) navigate(path string) {
	b.t.Helper()
	previous := b.eval(`performance.timeOrigin`)
	b.call("Page.navigate", map[string]string{"url": b.origin + path}, true)
	b.waitFor(`performance.timeOrigin !== ` + string(previous) + ` && location.href === ` + strconv.Quote(b.origin+path))
}

func (b *boardBrowser) focus(selector string) {
	b.t.Helper()
	b.eval(`document.querySelector(` + strconv.Quote(selector) + `).focus()`)
}

func (b *boardBrowser) key(key string) {
	b.t.Helper()
	shift := key == "Shift+Tab"
	key = strings.TrimPrefix(key, "Shift+")
	code := key
	if key == "/" {
		code = "Slash"
	}
	keys := map[string]int{"Tab": 9, "Enter": 13, "Escape": 27, "ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40, "/": 191}
	params := map[string]any{"key": key, "code": code, "windowsVirtualKeyCode": keys[key], "type": "keyDown"}
	if shift {
		params["modifiers"] = 8
	}
	b.call("Input.dispatchKeyEvent", params, true)
	params["type"] = "keyUp"
	b.call("Input.dispatchKeyEvent", params, true)
}

func (b *boardBrowser) typeText(text string) {
	b.t.Helper()
	b.call("Input.insertText", map[string]string{"text": text}, true)
}

func (b *boardBrowser) click(selector string) {
	b.t.Helper()
	var point struct{ X, Y float64 }
	b.decode(b.eval(`(() => {
		const node = document.querySelector(`+strconv.Quote(selector)+`);
		node.scrollIntoView({block:'center'});
		const rect = node.getBoundingClientRect();
		return {x:rect.x + rect.width / 2, y:rect.y + rect.height / 2};
	})()`), &point)
	params := map[string]any{"x": point.X, "y": point.Y, "button": "left", "clickCount": 1, "type": "mousePressed"}
	b.call("Input.dispatchMouseEvent", params, true)
	params["type"] = "mouseReleased"
	b.call("Input.dispatchMouseEvent", params, true)
}

func (b *boardBrowser) viewport(width, height int) {
	b.t.Helper()
	b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, true)
}

func (b *boardBrowser) media(scheme string) {
	b.t.Helper()
	b.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{
		{"name": "prefers-color-scheme", "value": scheme},
		{"name": "prefers-reduced-motion", "value": "reduce"},
	}}, true)
}
