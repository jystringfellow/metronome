package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	boardSendBack = "/v1/items/I1/plan/send-back"
	sessionUI     = `document.querySelector('[data-auth="session"]')`
	requiredUI    = `document.querySelector('[data-auth="sign-in-required"]')`
	actionStatus  = `document.querySelector('[data-action-status]')?.textContent`
)

type browserDeviceFlow struct {
	tokens, polls atomic.Int64
	verified      chan struct{}
}

type boardSessionBrowser struct {
	t        *testing.T
	page     *boardBrowser
	eng      *flow.Engine
	issuer   *oidctest.Issuer
	requests *boardRequests
	offset   atomic.Int64
	token    atomic.Pointer[string]
	device   atomic.Pointer[browserDeviceFlow]
	losePost atomic.Bool
	complete bool
	// configReads is how many times the board may read /v1/auth/config; 0 means the usual 1.
	configReads int
}

func newBoardSessionBrowser(t *testing.T, anonymous, complete bool, options ...any) *boardSessionBrowser {
	var policy string
	var tweaks []func(*flow.Config)
	var wrappers []func(http.Handler) http.Handler
	for _, option := range options {
		switch option := option.(type) {
		case string:
			policy = option
		case func(*flow.Config):
			tweaks = append(tweaks, option)
		case func(http.Handler) http.Handler:
			wrappers = append(wrappers, option)
		default:
			t.Fatalf("unsupported board session option %T", option)
		}
	}
	t.Helper()
	fixture := &boardSessionBrowser{t: t, issuer: oidctest.New(t), complete: complete}
	ctx := t.Context()
	now := func() time.Time { return time.Now().Add(time.Duration(fixture.offset.Load())) }
	storage := store.NewMemory()
	var err error
	cfg := operatedConfig()
	for _, tweak := range tweaks {
		tweak(&cfg)
	}
	fixture.eng, err = flow.NewEngine(ctx, cfg, storage, now)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(fixture.eng.AddOwner(ctx, "operator", "", "default", "pat"))
	ok(fixture.eng.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	items := []flow.BacklogItem{
		{Ref: "EX-1", Title: "Owned work", Owner: "pat", PredictedTier: new(2)},
		{Ref: "EX-2", Title: "Assigned work", Owner: "lee", PredictedTier: new(1)},
		{Ref: "EX-3", Title: "Assigner only", Owner: "lee"},
		{Ref: "EX-4", Title: "Similar names", Owner: "PAT"},
		{Ref: "EX-5", Title: "Comma alias", Owner: "lee"},
		{Ref: "EX-6", Title: "Approver only", Owner: "lee"},
		{Ref: "EX-7", Title: "Claimant only", Owner: "lee"},
	}
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "default", items))
	items[len(items)-1].ClaimedBy = "pat"
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "default", items))
	ok(fixture.eng.StartPlan(ctx, "pat", "", "default", "I1"))
	fixture.propose("Original slice", "pat")
	fixture.issue("pat", time.Now().Add(time.Hour))
	fixture.issuer.Device = func(form url.Values) map[string]any {
		if form.Get("client_id") != "board" {
			t.Error("wrong device client")
		}
		fixture.device.Store(&browserDeviceFlow{verified: make(chan struct{})})
		response := map[string]any{"device_code": "example-device", "user_code": "EXAMPLE", "verification_uri": fixture.issuer.URL + "/verify",
			"expires_in": 600, "interval": 1}
		if complete {
			response["verification_uri_complete"] = fixture.issuer.URL + "/verify?code=EXAMPLE"
		}
		return response
	}
	fixture.issuer.Token = func(form url.Values) map[string]any {
		if form.Get("device_code") != "example-device" {
			t.Error("wrong device code")
		}
		if fixture.device.Load().tokens.Add(1) <= 2 {
			return map[string]any{"error": "authorization_pending"}
		}
		return map[string]any{"id_token": *fixture.token.Load()}
	}
	var backend atomic.Pointer[http.Handler]
	fixture.page = openBoardBrowser(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler := backend.Load(); handler != nil {
			(*handler).ServeHTTP(w, r)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	service := api.NewService(api.AuthOptions{
		Authenticator: oidc.Issuers{fixture.issuer.URL: {Keys: &oidc.KeySet{Issuer: fixture.issuer.URL, Now: now},
			Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}},
		Config:      api.AuthConfig{Issuer: fixture.issuer.URL, Audience: "metronome", ClientID: "board", CLIToken: "id_token"},
		BoardSignIn: policy, BoardOrigin: fixture.page.origin, AnonymousReads: anonymous, Now: now, Context: ctx,
		Wait: func(ctx context.Context, _ time.Duration) error {
			device := fixture.device.Load()
			if device.tokens.Load() < 2 {
				return nil
			}
			select {
			case <-device.verified:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	service.Ready(fixture.eng, storage)
	var detailHandler http.Handler = service
	for _, wrap := range wrappers {
		detailHandler = wrap(detailHandler)
	}
	handler, requests := observeBoardRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == boardAssign && fixture.losePost.CompareAndSwap(true, false) {
			response := httptest.NewRecorder()
			service.ServeHTTP(response, r)
			if response.Code != http.StatusOK {
				t.Errorf("assign before simulated proxy failure: %d %s", response.Code, response.Body)
			}
			http.Error(w, "response lost", http.StatusServiceUnavailable)
			return
		}
		detailHandler.ServeHTTP(w, r)
		if r.URL.Path == sessionPoll {
			device := fixture.device.Load()
			if device.polls.Add(1) == 2 {
				close(device.verified)
			}
		}
	}), true)
	fixture.requests = requests
	backend.Store(&handler)
	fixture.page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
	if !anonymous {
		fixture.page.allowErrors(browserErrorEntry{"/v1/board", 401})
	}
	t.Cleanup(func() {
		for _, post := range requests.apiPosts() {
			if post.Marker != "1" || post.Origin != fixture.page.origin || len(post.Key) != 32 || post.Authorization || post.Actor {
				t.Errorf("invalid board POST headers: %+v", post.browserRequest)
			}
		}
		count := 0
		for _, read := range requests.apiReads() {
			if read.Path == "/v1/auth/config" {
				count++
			}
		}
		want := fixture.configReads
		if want == 0 {
			want = 1
		}
		if count != want {
			t.Errorf("board read auth/config %d times, want %d", count, want)
		}
	})
	return fixture
}

func (fixture *boardSessionBrowser) issue(actor string, expires time.Time) {
	fixture.token.Store(new(oidctest.Sign(fixture.t, "RS256", "first", map[string]any{"iss": fixture.issuer.URL,
		"aud": "metronome", "sub": actor + "-sub", "preferred_username": actor, "exp": expires.Unix()})))
}

func (fixture *boardSessionBrowser) propose(title, approver string) {
	t := fixture.t
	boardRequireResult(t)(fixture.eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: title, Repo: "example/app"}}, approver))
}

func (fixture *boardSessionBrowser) signIn() {
	fixture.signInAndWait(`document.querySelector('#me')?.readOnly && document.querySelector('#live')?.textContent === 'Live'`)
}

func (fixture *boardSessionBrowser) signInAndWait(ready string) {
	page := fixture.page
	page.waitFor(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign in')`)
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign in').click()`)
	page.waitFor(`document.querySelector('[data-device-code] strong')?.textContent === 'EXAMPLE'`)
	page.check(`document.querySelector('[data-device-code] a')?.href === ` + strconv.Quote(fixture.issuer.URL+"/verify"))
	if fixture.complete {
		page.check(`document.querySelector('[data-device-code] a:nth-of-type(2)')?.href === ` + strconv.Quote(fixture.issuer.URL+"/verify?code=EXAMPLE"))
	} else {
		page.check(`document.querySelectorAll('[data-device-code] a').length === 1`)
	}
	page.waitFor(sessionUI + ` && (` + ready + `)`)
}

func TestBoardPageSlackProposalLink(t *testing.T) {
	boardBrowserPath(t)
	for _, action := range []string{"Confirm", "Decline"} {
		t.Run(action, func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, false, true)
			page := fixture.page
			ctx := t.Context()
			ok := boardRequireResult(t)
			ok(fixture.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Pinned question", "pat"))
			result, err := fixture.eng.ProposeAction(flow.WithAuth(ctx, fixture.issuer.URL, "bot-sub"), "bot", "draft", flow.ProposalRequest{
				Kind: flow.ProposalAnswer, FlagID: "F2", Args: json.RawMessage(`{"answer":"Private draft answer"}`),
			})
			ok(result, err)
			path := "/v1/proposals/" + result.ProposalID
			selector := "?proposal=" + result.ProposalID
			button := `Array.from(document.querySelectorAll('button')).find(button => button.textContent === ` + strconv.Quote(action) + `)`
			page.navigate("/" + selector)
			page.waitFor(requiredUI)
			page.check(`!document.body.textContent.includes('Private draft answer') && !(` + button + `)`)
			for _, read := range fixture.requests.apiReads() {
				if read.Path == path {
					t.Fatal("signed-out browser fetched the proposal")
				}
			}
			page.eval(`Object.defineProperty(document, 'hidden', {value: true})`)
			fixture.signInAndWait(`document.querySelector('#updated')?.textContent.startsWith('Last updated ') &&
				document.body.textContent.includes('Private draft answer')`)
			page.check(`location.search === ` + strconv.Quote(selector) + ` && document.body.textContent.includes('Pinned question')`)
			page.waitFor(`(() => {
				const target = ` + button + `;
				if (!target || target.disabled) return false;
				target.click();
				return true;
			})()`)
			done := strings.TrimSuffix(strings.ToLower(action), "e") + "ed"
			page.waitFor(`document.body.textContent.includes(` + strconv.Quote("Status: "+done) + `) && !(` + button + `)`)
			posts := fixture.requests.apiPosts()
			if len(posts) == 0 || posts[len(posts)-1].Path != path+"/"+strings.ToLower(action) || posts[len(posts)-1].Status != 200 {
				t.Fatalf("missing explicit proposal decision: %+v", posts)
			}
		})
	}
}

func TestBoardPageSlackPlanApprovalShowsAssumptions(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, false, true)
	page, ctx := fixture.page, t.Context()
	ok := boardRequireResult(t)
	ok(fixture.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Pinned slice", Repo: "example/app"}},
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "JSON only"}}, "pat"))
	proposed, err := fixture.eng.ProposeAction(flow.WithAuth(ctx, fixture.issuer.URL, "bot-sub"), "bot", "draft", flow.ProposalRequest{
		Kind: flow.ProposalPlanApprove, ItemID: "I1", Args: json.RawMessage(`{"tier":2}`),
	})
	ok(proposed, err)
	selector := "?proposal=" + proposed.ProposalID
	page.navigate("/" + selector)
	fixture.signInAndWait(`document.body.textContent.includes('Assumed: JSON only')`)
	page.check(`location.search === ` + strconv.Quote(selector) + ` && document.body.textContent.includes('Which format?') &&
		document.body.textContent.includes('Pinned slice') && document.body.textContent.includes('Proposed tier: 2')`)
	page.waitFor(`(() => {
		const button = Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Confirm');
		if (!button || button.disabled) return false;
		button.click();
		return true;
	})()`)
	page.waitFor(`document.body.textContent.includes('Status: confirmed')`)
	fixture.eng.View(func(state *flow.State) {
		answers := state.Items["I1"].Decisions
		if len(answers) != 1 || answers[0].Answer != "JSON only" || answers[0].AnsweredBy != "pat" {
			t.Errorf("recorded answers = %+v", answers)
		}
	})
}

func TestBoardPageProposalConditionalPoll(t *testing.T) {
	boardBrowserPath(t)
	var responseMode atomic.Int64
	fixture := newBoardSessionBrowser(t, false, true, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/proposals/P1" || r.Method != http.MethodGet || responseMode.Load() == 0 {
				next.ServeHTTP(w, r)
				return
			}
			response := httptest.NewRecorder()
			next.ServeHTTP(response, r)
			for key, values := range response.Header() {
				w.Header()[key] = values
			}
			if response.Code != http.StatusOK {
				w.WriteHeader(response.Code)
				_, _ = w.Write(response.Body.Bytes())
				return
			}
			if responseMode.Load() == 2 {
				http.Error(w, "proposal unavailable", http.StatusNotFound)
				return
			}
			var detail map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
				t.Errorf("decode proposal: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			detail["status"] = "declined"
			_ = json.NewEncoder(w).Encode(detail)
		})
	})
	page, ctx := fixture.page, t.Context()
	ok := boardRequireResult(t)
	ok(fixture.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Pinned question", "pat"))
	proposed, err := fixture.eng.ProposeAction(flow.WithAuth(ctx, fixture.issuer.URL, "bot-sub"), "bot", "draft", flow.ProposalRequest{
		Kind: flow.ProposalAnswer, FlagID: "F2", Args: json.RawMessage(`{"answer":"Private draft answer"}`),
	})
	ok(proposed, err)
	if proposed.ProposalID != "P1" {
		t.Fatal("expected first proposal, got", proposed.ProposalID)
	}
	page.navigate("/?proposal=P1")
	fixture.signInAndWait(`document.body.textContent.includes('Private draft answer') && document.querySelector('#updated')?.textContent.startsWith('Last updated ')`)
	page.waitFor(`Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Confirm' && !button.disabled)`)
	page.eval(`(() => {
		window.detailPollReads = [];
		window.savedUpdated = document.querySelector('#updated').textContent;
		let calls = 0;
		Date.prototype.toLocaleTimeString = function() { return 'clock-' + (++calls); };
		const fetch = window.fetch;
		window.fetch = async (url, options) => {
			const response = await fetch(url, options);
			if (String(url).startsWith('/v1/board') || String(url).startsWith('/v1/events') || String(url) === '/v1/proposals/P1') {
				window.detailPollReads.push({url: String(url), status: response.status,
					tag: new Headers(options?.headers).get('If-None-Match'), body: response.status === 304 ? await response.clone().text() : null});
			}
			return response;
		};
		return true;
	})()`)
	checkPoll := func(status int) {
		t.Helper()
		page.waitFor(`window.detailPollReads.some(r => r.url === '/v1/board' && r.status === 304 && r.tag && r.body === '') &&
			window.detailPollReads.some(r => r.url === '/v1/proposals/P1' && r.status === ` + strconv.Itoa(status) + `)`)
		page.check(`!window.detailPollReads.some(r => r.url.startsWith('/v1/events')) && document.querySelector('#updated').textContent === window.savedUpdated`)
	}
	responseMode.Store(1)
	boardRefresh(page)
	checkPoll(http.StatusOK)
	page.waitFor(`document.body.textContent.includes('Status: declined') && !Array.from(document.querySelectorAll('button')).some(button => ['Confirm', 'Decline'].includes(button.textContent))`)

	page.allowErrors(browserErrorEntry{"/v1/proposals/P1", http.StatusNotFound})
	page.allowOptionalErrors(browserErrorEntry{"/v1/proposals/P1", http.StatusNotFound})
	responseMode.Store(2)
	page.eval(`window.detailPollReads = []; true`)
	checkPoll(http.StatusNotFound)
	page.waitFor(`document.body.textContent.includes('Proposal is unavailable to this account.') &&
		!document.body.textContent.includes('Private draft answer') && !document.body.textContent.includes('Status: declined') &&
		!Array.from(document.querySelectorAll('button')).some(button => ['Confirm', 'Decline'].includes(button.textContent))`)
}

func TestBoardPageSlackProposalWithoutControls(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct {
		name, actor, expected string
		stale                 bool
	}{
		{name: "wrong actor", actor: "lee", expected: "Proposal is unavailable to this account."},
		{name: "stale", actor: "pat", expected: "Status: stale", stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, false, true)
			page, ctx := fixture.page, t.Context()
			ok := boardRequireResult(t)
			ok(fixture.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Pinned question", test.actor))
			proposed, err := fixture.eng.ProposeAction(flow.WithAuth(ctx, fixture.issuer.URL, "bot-sub"), "bot", "draft", flow.ProposalRequest{
				Kind: flow.ProposalAnswer, FlagID: "F2", Args: json.RawMessage(`{"answer":"Private draft answer"}`),
			})
			ok(proposed, err)
			path := "/v1/proposals/" + proposed.ProposalID
			if test.stale {
				ok(fixture.eng.ResolveFlag(ctx, "pat", "", "F2", "Answered elsewhere"))
			} else {
				notFound := browserErrorEntry{path, http.StatusNotFound}
				page.allowErrors(notFound)
				page.allowOptionalErrors(notFound)
			}
			page.navigate("/?proposal=" + proposed.ProposalID)
			statusShown := `document.body.textContent.includes(` + strconv.Quote(test.expected) + `)`
			fixture.signInAndWait(statusShown)
			if !test.stale {
				page.waitFor(`document.querySelector('#updated')?.textContent.startsWith('Last updated ')`)
				page.eval(`performance.mark('proposal-refresh'); true`)
				boardRefresh(page)
				page.waitFor(statusShown + ` && performance.getEntriesByName(location.origin + ` + strconv.Quote(path) + `, 'resource')
					.some(entry => entry.startTime >= performance.getEntriesByName('proposal-refresh', 'mark')[0].startTime)`)
				reads := 0
				for _, read := range fixture.requests.apiReads() {
					if read.Path == path {
						reads++
						if read.Status != http.StatusNotFound {
							t.Errorf("wrong actor read %s: status %d, want 404", path, read.Status)
						}
					}
				}
				if reads < 2 {
					t.Errorf("wrong actor read %s %d times, want at least two reads across refresh", path, reads)
				}
				page.check(`!document.body.textContent.includes('Private draft answer')`)
			}
			page.check(`!Array.from(document.querySelectorAll('button')).some(button => ['Confirm','Decline'].includes(button.textContent))`)
			for _, post := range fixture.requests.apiPosts() {
				if strings.HasPrefix(post.Path, path+"/") {
					t.Errorf("unexpected proposal decision: %+v", post.browserRequest)
				}
			}
		})
	}
}

func (fixture *boardSessionBrowser) item(id, action string) {
	boardSetView(fixture.page, "/items/"+id+"?workstream=default")
	fixture.page.waitFor(actionButton(action))
}

func actionButton(action string) string {
	return `document.querySelector(` + strconv.Quote(actionSelector(action)) + `)`
}
func actionSelector(action string) string { return `[data-action="` + action + `"]` }

func fillBoardAction(page *boardBrowser, field, text string) {
	page.focus(`input[name="` + field + `"], textarea[name="` + field + `"]:not([aria-hidden])`)
	page.eval(`document.activeElement.select()`)
	page.typeText(text)
}

func (fixture *boardSessionBrowser) eventSince(before int64, kind string) {
	t := fixture.t
	t.Helper()
	count := 0
	for _, event := range fixture.eng.EventsAfter(before, 0) {
		if event.Type == kind {
			count++
			if event.Actor != "pat" || event.Auth == nil || event.Auth.Subject != "pat-sub" || event.Auth.Issuer != fixture.issuer.URL {
				t.Errorf("%s not attributed to the signed-in actor: %+v", kind, event)
			}
		}
	}
	if count != 1 {
		t.Fatalf("wrote %d %s events, want 1", count, kind)
	}
}

func (fixture *boardSessionBrowser) noEventsSince(before int64) {
	t := fixture.t
	t.Helper()
	if after := fixture.eng.LastSeq(); after != before {
		t.Fatalf("mutation left events: %v", fixture.eng.EventsAfter(before, 0))
	}
}

func (fixture *boardSessionBrowser) checkPolling() {
	t, page := fixture.t, fixture.page
	boardSetView(page, "/?workstream=default")
	page.waitFor(`!document.querySelector('[role="dialog"]') && document.querySelector('[data-key="events:toggle"]')`)
	if string(page.eval(`document.querySelector('[data-key="events:toggle"]').getAttribute('aria-expanded')`)) == `"false"` {
		page.click(`[data-key="events:toggle"]`)
	}
	page.waitFor(`document.querySelector('[data-key="events:toggle"]')?.getAttribute('aria-expanded') === 'true'`)
	question := fmt.Sprintf("Resumed activity at event %d", fixture.eng.LastSeq())
	boardRequireResult(t)(fixture.eng.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, question, "pat"))
	page.waitFor(`document.querySelector('#events')?.textContent.includes(` + strconv.Quote(question) + `)`)
}

func TestBoardPageSessionSignIn(t *testing.T) {
	boardBrowserPath(t)
	for _, complete := range []bool{false, true} {
		t.Run(fmt.Sprintf("complete link %t", complete), func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, false, complete)
			page := fixture.page
			page.navigate("/")
			page.waitFor(requiredUI)
			checkAuthReads(t, fixture.requests, 401, 401)
			fixture.signIn()
			fixture.checkPolling()
			fixture.item("I1", "approve")
			posts := fixture.requests.apiPosts()
			var got []browserRequest
			for _, post := range posts {
				got = append(got, post.browserRequest)
				if post.Path == sessionPoll && (post.Pending == "" || post.Pending != posts[1].Pending) {
					t.Fatal("pending cookie changed between polls")
				}
			}
			want := []browserRequest{{sessionStart, 200}, {sessionPoll, 202}, {sessionPoll, 202}, {sessionPoll, 200}}
			if !reflect.DeepEqual(got, want) || fixture.device.Load().tokens.Load() != 3 {
				t.Fatalf("unexpected sign-in exchanges: %v", got)
			}
			fixture.requests.mu.Lock()
			defer fixture.requests.mu.Unlock()
			if who := fixture.requests.identity; who == nil || !who.Session || who.Actor != "pat" {
				t.Fatalf("unexpected signed-in identity: %+v", who)
			}
		})
	}
}

func TestBoardPageSessionSignInTransientPoll503(t *testing.T) {
	boardBrowserPath(t)
	var down atomic.Int64
	down.Store(1)
	fixture := newBoardSessionBrowser(t, false, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == sessionPoll && down.Add(-1) >= 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"unavailable","message":"board sessions are unavailable"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	page := fixture.page
	page.allowErrors(browserErrorEntry{sessionPoll, 503})
	page.navigate("/")
	page.waitFor(requiredUI)
	fixture.signIn()
	var polls []int
	for _, post := range fixture.requests.apiPosts() {
		if post.Path == sessionPoll {
			polls = append(polls, post.Status)
		}
	}
	if len(polls) < 2 || polls[0] != http.StatusServiceUnavailable || polls[len(polls)-1] != http.StatusOK {
		t.Fatalf("device polls after a transient 503: %v", polls)
	}
	page.check(`!document.body.textContent.includes('Sign-in failed')`)
	fixture.item("I1", "approve")
}

func TestBoardPageSessionSignInWithTransientWhoamiFailure(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false)
	page := fixture.page
	page.open("/")
	page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)
	page.eval(`(() => {
		const fetch = window.fetch;
		window.fetch = (path, options) => {
			if (path !== '/v1/whoami') return fetch(path, options);
			window.fetch = fetch;
			window.whoamiFailed = true;
			return Promise.reject(new TypeError('Simulated transient network failure'));
		};
	})()`)
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign in').click()`)
	page.waitFor(`window.whoamiFailed === true`)
	fixture.checkPolling()
	page.check(sessionUI + ` && document.querySelector('#me')?.readOnly && document.querySelector('#me')?.value === 'pat'`)
	fixture.item("I1", "approve")
}

func TestBoardPageSessionExpiry(t *testing.T) {
	boardBrowserPath(t)
	for _, server := range []bool{true, false} {
		name := "session timer"
		if server {
			name = "server clock"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, true, false)
			page := fixture.page
			page.open("/")
			if !server {
				fixture.offset.Store(int64(-time.Minute))
				fixture.issue("pat", time.Now().Add(11*time.Second))
			}
			timeOrigin := string(page.eval(`performance.timeOrigin`))
			fixture.signIn()
			before := fixture.eng.LastSeq()
			if server {
				page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401}, browserErrorEntry{"/v1/events", 401}, browserErrorEntry{boardAssign, 401})
				fixture.item("I1", "assign")
				fillBoardAction(page, "runner", "laptop")
				fixture.offset.Add(int64(2 * time.Hour))
				page.eval(actionButton("assign") + `?.click()`)
			}
			page.waitFor(requiredUI + `?.textContent.includes('session expired')`)
			page.check(`!document.querySelector('[data-action]')`)
			fixture.noEventsSince(before)
			if !server {
				for _, read := range fixture.requests.apiReads()[1:] {
					if read.Status == 401 {
						t.Fatalf("timer test required a 401: %+v", read)
					}
				}
			}
			boardSetView(page, "/")
			fixture.issue("pat", time.Now().Add(3*time.Hour))
			fixture.signIn()
			fixture.checkPolling()
			page.check(`performance.timeOrigin === ` + timeOrigin)
		})
	}
}

func TestBoardPageSessionSignOut(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false)
	// The second document lands signed in and reads auth/config again when it signs out.
	fixture.configReads = 2
	page := fixture.page
	page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
	page.open("/?filter=mine")
	page.focus("#me")
	page.typeText("lee")
	page.eval(`document.querySelector('#me').blur()`)
	page.waitFor(`localStorage.getItem('metronome.me') === 'lee'`)
	fixture.signIn()
	const actorMe = `document.querySelector('#me')?.readOnly && document.querySelector('#me').value === 'pat' &&
		document.querySelector('#me-chips').textContent === 'pat' && !document.querySelector('#me-chips .MuiChip-deleteIcon') &&
		localStorage.getItem('metronome.me') === 'lee' && document.querySelector('.my-work [data-card="I1"]') &&
		!document.querySelector('.my-work [data-card="I2"]')`
	page.check(actorMe)
	page.focus("#me")
	page.typeText("sam")
	page.key("Enter")
	page.eval(`document.querySelector('#me').blur()`)
	page.check(actorMe)
	page.open("/?filter=mine")
	page.waitFor(actorMe)
	var cookies struct {
		Cookies []struct{ Name, Value string }
	}
	page.decode(page.call("Network.getCookies", map[string]any{"urls": []string{page.origin}}, true), &cookies)
	var old *http.Cookie
	for _, cookie := range cookies.Cookies {
		if strings.HasSuffix(cookie.Name, "metronome-session") {
			old = &http.Cookie{Name: cookie.Name, Value: cookie.Value}
		}
	}
	if old == nil {
		t.Fatal("session cookie not found")
	}
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
	page.waitFor(`document.querySelector('[data-auth="anonymous"]') && !document.querySelector('#me')?.readOnly && document.querySelector('#me')?.value === 'lee'`)
	page.check(`document.querySelector('.my-work [data-card="I2"]') && !document.querySelector('.my-work [data-card="I1"]')`)
	posts := fixture.requests.apiPosts()
	if posts[len(posts)-1].browserRequest != (browserRequest{sessionSignOut, 200}) {
		t.Fatalf("missing successful sign-out: %v", posts[len(posts)-1].browserRequest)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, page.origin+"/v1/board", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(old)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatalf("old cookie got %d, want 401", response.StatusCode)
	}
	boardSetView(page, "/items/I1?workstream=default")
	page.waitFor(boardDialogOpen)
	page.check(noBoardWrites + ` && !document.querySelector('[data-action]')`)
}

func TestBoardPageSessionMine(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false)
	page, ctx := fixture.page, t.Context()
	ok := boardRequireResult(t)
	ok(fixture.eng.Assign(ctx, "lee", "", "I2", "pat"))
	ok(fixture.eng.Assign(ctx, "pat", "", "I3", "lee"))
	ok(fixture.eng.Assign(ctx, "PAT", "", "I4", "PAT"))
	ok(fixture.eng.Assign(ctx, "lee", "", "I5", "pat,lee"))
	ok(fixture.eng.StartPlan(ctx, "lee", "", "default", "I6"))
	ok(fixture.eng.ProposePlan(ctx, "planner", "", "I6", []flow.SliceSpec{{Title: "A slice", Repo: "example/app"}}, "pat"))
	fixture.eng.View(func(state *flow.State) {
		if claimant := state.Items["I7"]; claimant == nil || claimant.Status != flow.ItemShelved || claimant.Owner != "lee" || claimant.ClaimedBy != "pat" {
			t.Fatalf("expected a shelved claimant-only fixture, got %+v", claimant)
		}
	})
	ok(fixture.eng.CreateWorkstream(ctx, "pat", "", "catalog", flow.PartialLimits{}))
	ok(fixture.eng.CreateWorkstream(ctx, "pat", "", "billing", flow.PartialLimits{}))
	ok(fixture.eng.CreateWorkstream(ctx, "lee", "", "search", flow.PartialLimits{}))
	ok(fixture.eng.CreateWorkstream(ctx, "lee", "", "reports", flow.PartialLimits{}))
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "billing", []flow.BacklogItem{
		{Ref: "BILL-1", Title: "Update invoice fields", Owner: "lee"},
	}))
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "search", []flow.BacklogItem{
		{Ref: "SEARCH-1", Title: "Revise the search form", Owner: "pat"},
	}))
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "reports", []flow.BacklogItem{
		{Ref: "REPORT-1", Title: "Improve report exports", Owner: "lee"},
	}))
	page.open("/?filter=mine")
	fixture.signIn()
	page.waitFor(`
		Array.from(document.querySelectorAll('.overview-card'), node => node.dataset.workstream).sort().join(',') === 'billing,catalog,default,search' &&
		Array.from(document.querySelectorAll('#workstreams .finder-link'), node => node.textContent).sort().join(',') === 'billing,catalog,default,search'
	`)
	for _, workstream := range []string{"billing", "catalog"} {
		overview := strconv.Quote(`.overview-card[data-workstream="` + workstream + `"]`)
		rail := strconv.Quote(`[data-key="ws:` + workstream + `"]`)
		page.check(`document.querySelector(` + overview + `)?.textContent.includes(' · 0 mine') &&
			document.querySelector(` + rail + `)?.nextElementSibling?.textContent === '0 mine'`)
	}
	checkMine := func(selector, want string) {
		page.waitFor(`Array.from(document.querySelectorAll(` + strconv.Quote(selector) + `), node => node.dataset.card).sort().join(',') === ` + strconv.Quote(want))
	}
	checkMine(`.my-work [data-card]`, "I1,I2,I9")
	boardSetView(page, "/?filter=mine&workstream=default")
	checkMine(`#lanes [data-card][data-kind="item"]`, "I1,I2")
}

func TestBoardPageSessionApproveDecisions(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false)
	boardRequireResult(t)(fixture.eng.ProposePlanWithDecisions(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "example/app"}},
		[]flow.PlanDecision{{Question: "Which format?", Options: []string{"CSV", "JSON"}, Assumed: "CSV", Affects: []int{1}}}, "pat"))
	var proposalRevision int64
	fixture.eng.View(func(state *flow.State) { proposalRevision = state.Items["I1"].ProposalRevision })
	page := fixture.page
	page.open("/")
	fixture.signIn()
	fixture.item("I1", "approve")
	pending := boardDialogSection("Decisions (assumed answers)")
	page.check(pending + `?.getClientRects().length && ` + pending + `?.textContent.includes('Which format?') && ` + pending + `?.textContent.includes('JSON') && ` +
		pending + `?.textContent.includes('Assumed: CSV') && !` + pending + `?.querySelector('input, select, textarea, button') && ` +
		actionButton("approve") + `.textContent.includes('and assumed answers') && ` + actionButton("send-back"))
	page.click(actionSelector("approve"))
	recorded := boardDialogSection("Decisions")
	page.waitFor(recorded + `?.textContent.includes('Answer: CSV') && ` + recorded + `?.textContent.includes('Answered by pat') && !` + pending)
	posts := fixture.requests.apiPosts()
	if len(posts) == 0 {
		t.Fatal("missing board approval request")
	}
	var approval map[string]int64
	last := posts[len(posts)-1]
	if err := json.Unmarshal([]byte(last.Body), &approval); err != nil || last.Path != boardApprove || !reflect.DeepEqual(approval, map[string]int64{"proposal_revision": proposalRevision}) {
		t.Fatalf("approval of assumed answers did not send the displayed revision alone: %v (%v)", approval, err)
	}
	var decisionRevision int64
	fixture.eng.View(func(state *flow.State) { decisionRevision = state.Items["I1"].DecisionRevision })
	boardRequireResult(t)(fixture.eng.DecidePlan(t.Context(), "pat", "", "I1", &decisionRevision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
	page.waitFor(recorded + `?.textContent.includes('Answer: JSON') && ` + boardDialogSection("Plan amend") + `?.textContent.includes('queued')`)
	fillBoardAction(page, "reason", "Revisit the baseline")
	page.click(actionSelector("send-back"))
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('Revisit the baseline') && !` + recorded + ` && !` + pending)
}

func TestBoardPageSessionAmend(t *testing.T) {
	boardBrowserPath(t)
	for _, mode := range []string{"approve", "send-back", "stale approve", "stale send-back", "outsider", "owner-proposer", "named approver"} {
		t.Run(mode, func(t *testing.T) {
			action := strings.TrimPrefix(mode, "stale ")
			stale := action != mode
			if mode == "named approver" {
				action = "approve"
			}
			fixture := newBoardSessionBrowser(t, true, false)
			ctx, page := t.Context(), fixture.page
			ok := boardRequireResult(t)
			plannerCtx := flow.WithAuth(ctx, fixture.issuer.URL, "planner-sub")
			claimRun := func() flow.RunGrant {
				t.Helper()
				claim, err := fixture.eng.ClaimPlan(plannerCtx, "planner", "", "laptop", "default", "I2")
				ok(claim, err)
				grant, err := fixture.eng.RunGrant(claim.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				return grant
			}
			baseline := claimRun()
			ok(fixture.eng.ProposeRunPlan(flow.WithRunGrant(ctx, baseline), "planner", "", baseline.RunID, "I2",
				[]flow.SliceSpec{{Title: "Automatic plan", Repo: "example/app"}}, []flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{1}}}))
			ok(fixture.eng.SetOwner(ctx, "lee", "", "I2", "pat"))
			var revision int64
			var noticeID string
			fixture.eng.View(func(state *flow.State) {
				item := state.Items["I2"]
				if item.AutoApproval == nil {
					t.Fatal("missing auto approval")
				}
				revision = item.DecisionRevision
				noticeID = item.AutoApproval.NoticeID
			})
			ok(fixture.eng.DecidePlan(ctx, "pat", "", "I2", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
			patch := []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "example/app"}}
			switch mode {
			case "outsider", "owner-proposer", "named approver":
				result, err := fixture.eng.ClaimPlan(ctx, "pat", "", "laptop", "default", "I2")
				ok(result, err)
				amend, found := flow.PlanClaimFrom(result)
				if !found {
					t.Fatal(result)
				}
				ok(fixture.eng.ProposePlanForRun(ctx, "pat", "", amend.RunID, "I2", patch))
				if mode == "outsider" {
					ok(fixture.eng.AddOwner(ctx, "operator", "", "default", "jo"))
					fixture.issue("jo", time.Now().Add(time.Hour))
				} else if mode == "named approver" {
					ok(fixture.eng.ProposePlan(ctx, "pat", "", "I2", patch, "lee"))
					ok(fixture.eng.AddOwner(ctx, "operator", "", "default", "lee"))
					fixture.issue("lee", time.Now().Add(time.Hour))
				}
			default:
				amend := claimRun()
				ok(fixture.eng.ProposePlanForRun(flow.WithRunGrant(ctx, amend), "planner", "", amend.RunID, "I2", patch))
			}
			fixture.eng.View(func(state *flow.State) { revision = state.Items["I2"].Amend.Revision })
			page.open("/")
			fixture.signIn()
			boardSetView(page, "/items/I2?workstream=default")
			section, next, asks := boardDialogSection("Plan amend"), boardDialogSection("Next step"), boardDialogSection("Asks")
			page.waitFor(section + `?.textContent.includes('Replace position 1: Export JSON')`)
			page.check(
				boardDialogSection("Slices") + `?.textContent.includes('Held for a plan amend') && ` +
					`!` + boardDialogSection("Plan approval") + `?.querySelector('[data-action="send-back"]') && ` +
					asks + `?.textContent.includes('Answer to acknowledge.') && !` + asks + `?.textContent.includes('plan send-back I2')`)
			if mode != "outsider" && mode != "named approver" {
				page.check(actionButton("answer:" + noticeID))
			}
			if mode == "outsider" || mode == "owner-proposer" {
				page.check(`!` + section + `?.querySelector('[data-action="approve"], [data-action="send-back"]') && !` + next + `?.textContent.includes('plan approve I2')`)
				if mode == "owner-proposer" {
					page.check(next + `?.textContent.includes('plan propose I2 --approver OTHER --slices FILE')`)
				}
				return
			}
			page.waitFor(actionButton(action))
			page.check(next + `?.textContent.includes(` + strconv.Quote(fmt.Sprintf("plan approve I2 --revision %d", revision)) + `)`)
			wantField, wantEvent := "proposal_revision", flow.EvAmendApproved
			path := "/v1/items/I2/plan/" + action
			var replacementRevision int64
			if action == "send-back" {
				wantField, wantEvent = "revision", flow.EvAmendDeclined
				fillBoardAction(page, "reason", "Needs another example")
			}
			if stale {
				page.allowErrors(browserErrorEntry{path, 409})
				page.eval(`Object.defineProperty(document, 'hidden', {value: true})`)
				ok(fixture.eng.SendBackPlanAtRevision(ctx, "pat", "", "I2", "Revise it", &revision))
				replacement := claimRun()
				patch[0].Title = "Replacement JSON patch"
				ok(fixture.eng.ProposePlanForRun(flow.WithRunGrant(ctx, replacement), "planner", "", replacement.RunID, "I2", patch))
				fixture.eng.View(func(state *flow.State) { replacementRevision = state.Items["I2"].Amend.Revision })
			}
			before := fixture.eng.LastSeq()
			page.click(actionSelector(action))
			if stale {
				page.waitFor(actionStatus + `?.includes('exact amend revision') && ` + section + `?.textContent.includes('Replacement JSON patch') && ` +
					next + `?.textContent.includes(` + strconv.Quote(fmt.Sprintf("plan approve I2 --revision %d", replacementRevision)) + `)`)
				fixture.noEventsSince(before)
			} else {
				page.waitFor(`!` + actionButton(action) + ` || !` + section + `?.textContent.includes('Amend revision')`)
				if mode != "named approver" {
					fixture.eventSince(before, wantEvent)
				} else if events := fixture.eng.EventsAfter(before, 0); !slices.ContainsFunc(events, func(event flow.Event) bool {
					return event.Type == wantEvent && event.Actor == "lee" && event.Auth != nil && event.Auth.Subject == "lee-sub"
				}) {
					t.Fatal(events)
				}
			}
			posts := fixture.requests.apiPosts()
			var body map[string]any
			last := posts[len(posts)-1]
			if err := json.Unmarshal([]byte(last.Body), &body); err != nil || last.Path != path || body[wantField] != float64(revision) {
				t.Fatalf("amend %s did not pin revision %d: %+v (%v)", action, revision, body, err)
			}
		})
	}
}

func TestBoardPageSessionApprove(t *testing.T) {
	boardBrowserPath(t)
	for _, mode := range []string{"success", "replaced", "already approved"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, true, false)
			page, ctx := fixture.page, t.Context()
			if mode == "replaced" {
				page.allowErrors(browserErrorEntry{boardApprove, 409})
			}
			page.open("/")
			fixture.signIn()
			fixture.item("I1", "approve")
			var revision int64
			fixture.eng.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
			page.check(actionButton("approve") + `.textContent === ` + strconv.Quote(fmt.Sprintf("Approve plan at revision %d (confirms tier 2)", revision)) +
				` && ` + boardDialogSection("Proposed plan") + `?.textContent.includes(` + strconv.Quote(fmt.Sprintf("Proposal revision %d · hand · proposed by planner", revision)) + `)`)
			page.eval(`Object.defineProperty(document, 'hidden', {value: true})`)
			if mode == "replaced" {
				fixture.propose("Replacement slice", "pat")
			} else if mode == "already approved" {
				boardRequireResult(t)(fixture.eng.ApprovePlanAtRevision(ctx, "pat", "", "I1", nil, &revision))
			}
			before := fixture.eng.LastSeq()
			page.click(actionSelector("approve"))
			if mode == "replaced" {
				var replacement int64
				fixture.eng.View(func(state *flow.State) { replacement = state.Items["I1"].ProposalRevision })
				page.waitFor(actionStatus + `?.includes('changed: revision') && ` + actionButton("approve") + `?.textContent.includes(` + strconv.Quote(fmt.Sprintf("revision %d", replacement)) + `) && ` +
					boardDialogSection("Proposed plan") + `?.textContent.includes('Replacement slice')`)
				fixture.noEventsSince(before)
			} else {
				page.waitFor(boardDialogSection("Plan approval") + `?.textContent.includes('Approved by pat.')`)
				if mode == "already approved" {
					page.check(actionStatus + `?.includes('is already approved') && !document.querySelector('[data-action="approve"]')`)
					fixture.noEventsSince(before)
				} else {
					fixture.eventSince(before, flow.EvPlanApproved)
				}
			}
			posts := fixture.requests.apiPosts()
			var body map[string]int64
			last := posts[len(posts)-1]
			if err := json.Unmarshal([]byte(last.Body), &body); err != nil || last.Path != boardApprove || !reflect.DeepEqual(body, map[string]int64{"proposal_revision": revision}) {
				t.Fatalf("approve did not send the displayed revision alone: %v (%v)", body, err)
			}
		})
	}
}

func TestBoardPageSessionActions(t *testing.T) {
	boardBrowserPath(t)
	t.Run("assign retry, unassign, send back and answer", func(t *testing.T) {
		fixture := newBoardSessionBrowser(t, true, false)
		page, ctx := fixture.page, t.Context()
		ok := boardRequireResult(t)
		ok(fixture.eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
		ok(fixture.eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which label?", "lee"))
		page.allowErrors(browserErrorEntry{boardAssign, 503})
		page.open("/")
		fixture.signIn()
		fixture.item("I1", "assign")
		page.check(actionButton("assign") + `.disabled && ` + actionButton("send-back") + `.disabled`)
		page.check(`Array.from(` + boardDialogSection("Asks") + `.querySelectorAll('li')).some(row =>
			row.querySelector('strong')?.textContent.endsWith(' · pat · approve · I1') && !row.querySelector('[data-action]'))`)
		page.check(`Array.from(document.querySelectorAll('[role="dialog"] li')).some(row => row.textContent.includes('Which label?') && row.querySelector('[data-action^="answer:"]'))`)
		fillBoardAction(page, "runner", "laptop")
		before := fixture.eng.LastSeq()
		fixture.losePost.Store(true)
		page.click(actionSelector("assign"))
		page.waitFor(boardDialogSection("Assignment") + `?.textContent.includes('Assigned to laptop by pat') && ` + actionStatus + ` === 'Saved.'`)
		fixture.eventSince(before, flow.EvItemAssigned)
		var assignments []browserPost
		for _, post := range fixture.requests.apiPosts() {
			if post.Path == boardAssign {
				assignments = append(assignments, post)
			}
		}
		if len(assignments) != 2 || assignments[0].Status != 503 || assignments[1].Status != 200 ||
			assignments[0].Key != assignments[1].Key || assignments[0].Body != assignments[1].Body {
			t.Fatalf("assign did not retry with the same ID and arguments: %v", assignments)
		}
		before = fixture.eng.LastSeq()
		page.click(actionSelector("unassign"))
		page.waitFor(boardDialogSection("Assignment") + `?.textContent.includes('Not assigned')`)
		fixture.eventSince(before, flow.EvItemUnassigned)
		before = fixture.eng.LastSeq()
		fillBoardAction(page, "reason", "Needs more detail")
		page.click(actionSelector("send-back"))
		page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('Needs more detail') && !` + actionButton("send-back"))
		fixture.eventSince(before, flow.EvPlanDeclined)

		var flagID string
		fixture.eng.View(func(state *flow.State) {
			for _, flag := range state.Inbox("pat") {
				if flag.Ask == flow.AskAnswer && flag.Question == "Which format?" {
					flagID = flag.ID
				}
			}
		})
		if flagID == "" {
			t.Fatal("missing open answer ask")
		}
		before = fixture.eng.LastSeq()
		fillWorkstreamAction(page, "answer:"+flagID, "answer", "Use CSV")
		page.click(actionSelector("answer:" + flagID))
		page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('Use CSV') && !` + actionButton("answer:"+flagID))
		fixture.eventSince(before, flow.EvFlagResolved)
	})

	t.Run("automatic approval owner only", func(t *testing.T) {
		fixture := newBoardSessionBrowser(t, true, false)
		page, ctx := fixture.page, t.Context()
		plannerCtx := flow.WithAuth(ctx, fixture.issuer.URL, "planner-sub")
		claim, err := fixture.eng.ClaimPlan(plannerCtx, "planner", "", "laptop", "default", "I2")
		boardRequireResult(t)(claim, err)
		grant, err := fixture.eng.RunGrant(claim.RunToken)
		if err != nil {
			t.Fatal(err)
		}
		boardRequireResult(t)(fixture.eng.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", grant.RunID, "I2",
			[]flow.SliceSpec{{Title: "Automatic plan", Repo: "example/app"}}))
		boardRequireResult(t)(fixture.eng.SetOwner(ctx, "lee", "", "I2", "pat"))
		fixture.issue("operator", time.Now().Add(time.Hour))
		page.allowErrors(browserErrorEntry{"/v1/whoami", 401})
		page.open("/")
		fixture.signIn()
		fixture.item("I2", "assign")
		page.check(boardDialogSection("Plan approval") + `?.textContent.includes('Approved automatically') && !` + actionButton("send-back"))
		boardSetView(page, "/")
		page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
		page.waitFor(`document.querySelector('[data-auth="anonymous"]')`)
		fixture.issue("pat", time.Now().Add(time.Hour))
		fixture.signIn()
		fixture.item("I2", "send-back")
		page.check(actionButton("send-back") + `.disabled`)
		fillBoardAction(page, "reason", "Revisit the intent")
		before := fixture.eng.LastSeq()
		page.click(actionSelector("send-back"))
		page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('Revisit the intent') && !` + actionButton("send-back"))
		fixture.eventSince(before, flow.EvPlanSentBack)
	})

	t.Run("invalid and forbidden action, then revoked session", func(t *testing.T) {
		fixture := newBoardSessionBrowser(t, true, false, "roles")
		page, ctx := fixture.page, t.Context()
		ok := boardRequireResult(t)
		ok(fixture.eng.ProposePlan(ctx, "pat", "", "I1", []flow.SliceSpec{{Title: "Owner proposal", Repo: "example/app"}}, "lee"))
		page.allowErrors(browserErrorEntry{boardAssign, 400}, browserErrorEntry{boardSendBack, 403}, browserErrorEntry{boardAssign, 403}, browserErrorEntry{"/v1/whoami", 401})
		page.open("/")
		fixture.signIn()
		fixture.item("I1", "assign")
		before := fixture.eng.LastSeq()
		fillBoardAction(page, "runner", strings.Repeat("x", 257))
		page.click(actionSelector("assign"))
		page.waitFor(actionStatus + `?.includes('at most 256 bytes')`)
		page.check(boardDialogSection("Assignment") + `?.textContent.includes('Not assigned')`)
		fixture.noEventsSince(before)

		fillBoardAction(page, "reason", "Decline my plan")
		page.click(actionSelector("send-back"))
		page.waitFor(actionStatus + `?.includes('proposed this plan and cannot decline it')`)
		page.waitFor(`!` + actionButton("send-back") + `.disabled && ` + sessionUI)
		fixture.noEventsSince(before)
		page.check(boardDialogSection("Proposed plan") + `?.textContent.includes('proposed by pat')`)

		page.eval(`Object.defineProperty(document, 'hidden', {value: true})`)
		fillBoardAction(page, "runner", "laptop")
		ok(fixture.eng.RemoveOwner(ctx, "operator", "", "default", "pat"))
		before = fixture.eng.LastSeq()
		page.click(actionSelector("assign"))
		page.waitFor(requiredUI + `?.textContent.includes('no longer authorized')`)
		page.check(`!document.querySelector('[data-action]')`)
		fixture.noEventsSince(before)
	})
}

func TestBoardPageAutoMergeHoldCountdownAndVeto(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.ApprovalVerifier = boardApprovalVerifier{} })
	seedAutoMergeHold(t, fixture.eng, true)
	page := fixture.page
	page.open("/items/I1?workstream=default")
	page.waitFor(`document.querySelector('[role="dialog"] [data-auto-merge-hold]')?.textContent.includes('left')`)
	page.check(`!document.querySelector('[data-action="veto"]')`)
	page.check(`!document.querySelector('[role="dialog"]').textContent.includes('metronome merge veto')`)
	page.check(`document.querySelector('[role="dialog"]').textContent.includes('Auto-merge hold for example/app#1 until')`)
	boardSetView(page, "/?workstream=default")
	fixture.signIn()
	fixture.item("I1", "veto")
	page.waitFor(`document.querySelector('[role="dialog"] [data-auto-merge-hold]')?.textContent.includes('pat (human)')`)
	before := page.eval(`document.querySelector('[role="dialog"] [data-auto-merge-hold]').textContent`)
	page.waitFor(`document.querySelector('[role="dialog"] [data-auto-merge-hold]').textContent !== ` + string(before))
	page.check(`!Array.from(document.querySelectorAll('[role="dialog"] button')).some(button => button.textContent === 'Answer ask')`)
	fillBoardAction(page, "reason", "Please revise this change")
	page.click(actionSelector("veto"))
	page.waitFor(`document.querySelector('[data-auto-merge-veto]')?.textContent.includes('Please revise this change') && !document.querySelector('[data-action="veto"]')`)
	fixture.eng.View(func(s *flow.State) {
		sl := s.Slices["I1.1"]
		if sl.AutoMergeHold != nil || sl.AutoMergeVeto == nil || sl.Status != flow.SliceQueued {
			t.Fatal(sl)
		}
	})
}

func TestBoardPageAutoMergeVetoRoles(t *testing.T) {
	boardBrowserPath(t)
	for _, role := range []string{"owner", "item approver", "slice approver", "workstream owner", "unrelated"} {
		t.Run(role, func(t *testing.T) {
			fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.ApprovalVerifier = boardApprovalVerifier{} })
			seedAutoMergeHold(t, fixture.eng, true)
			ok := boardRequireResult(t)
			ok(fixture.eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
			ok(fixture.eng.AddOwner(t.Context(), "operator", "", "other", "pat"))
			if role != "workstream owner" {
				ok(fixture.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
				ok(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
			}
			fixture.eng.View(func(s *flow.State) {
				s.Items["I1"].Owner, s.Items["I1"].Approver = "sam", "sam"
				s.Slices["I1.1"].Approvers = []string{"sam"}
				switch role {
				case "owner":
					s.Items["I1"].Owner = "pat"
				case "item approver":
					s.Items["I1"].Approver = "pat"
				case "slice approver":
					s.Slices["I1.1"].Approvers = []string{"pat"}
				}
			})
			if !fixture.eng.BoardActor("pat") {
				t.Fatal("fixture actor must remain authorized to sign in")
			}
			page := fixture.page
			page.open("/?workstream=default")
			fixture.signIn()
			boardSetView(page, "/items/I1?workstream=default")
			page.waitFor("document.querySelector('[role=\"dialog\"] [data-auto-merge-hold]')")
			if role == "unrelated" {
				page.check("!document.querySelector('[data-action=\"veto\"]') && !document.body.textContent.includes('Veto available')")
				page.check("!document.querySelector('[role=\"dialog\"]').textContent.includes('metronome merge veto')")
			} else {
				page.waitFor("document.querySelector('[data-action=\"veto\"]')")
				page.check("document.body.textContent.includes('Veto available')")
				page.check(`document.querySelector('[role="dialog"]').textContent.includes('Veto with metronome merge veto I1.1 --reason TEXT.')`)
			}
			page.check("!document.querySelector('[data-action^=\"answer:\"]')")
		})
	}
}

func TestBoardPageSessionTransientWhoami503(t *testing.T) {
	boardBrowserPath(t)
	unavailable := func(down *atomic.Int64) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/whoami" && down.Add(-1) >= 0 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"code":"unavailable","message":"board sessions are unavailable"}`))
					return
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	whoamiStatuses := func(fixture *boardSessionBrowser) []int {
		var statuses []int
		for _, read := range fixture.requests.apiReads() {
			if read.Path == "/v1/whoami" {
				statuses = append(statuses, read.Status)
			}
		}
		return statuses
	}
	t.Run("first whoami", func(t *testing.T) {
		var down atomic.Int64
		fixture := newBoardSessionBrowser(t, true, false, unavailable(&down))
		page := fixture.page
		page.allowErrors(browserErrorEntry{"/v1/whoami", 503})
		page.open("/")
		fixture.signIn()
		before := len(whoamiStatuses(fixture))
		down.Store(1)
		page.navigate("/")
		page.waitFor(sessionUI + ` && document.querySelector('#me')?.readOnly && document.querySelector('#me')?.value === 'pat'`)
		if got := whoamiStatuses(fixture)[before:]; len(got) < 2 || got[0] != 503 || got[len(got)-1] != 200 {
			t.Fatalf("whoami after reload: %v", got)
		}
		fixture.item("I1", "approve")
	})
	t.Run("session check", func(t *testing.T) {
		var down atomic.Int64
		fixture := newBoardSessionBrowser(t, true, false, unavailable(&down))
		page, ctx := fixture.page, t.Context()
		boardRequireResult(t)(fixture.eng.ProposePlan(ctx, "pat", "", "I1", []flow.SliceSpec{{Title: "Owner proposal", Repo: "example/app"}}, "lee"))
		page.allowErrors(browserErrorEntry{boardSendBack, 403}, browserErrorEntry{"/v1/whoami", 503})
		page.open("/")
		fixture.signIn()
		fixture.item("I1", "send-back")
		before := len(whoamiStatuses(fixture))
		down.Store(1)
		fillBoardAction(page, "reason", "Decline my plan")
		page.click(actionSelector("send-back"))
		page.waitFor(actionStatus + `?.includes('proposed this plan and cannot decline it')`)
		page.waitFor(`!` + actionButton("send-back") + `.disabled`)
		page.check(sessionUI + ` && !` + requiredUI)
		if got := whoamiStatuses(fixture)[before:]; !slices.Equal(got, []int{503}) {
			t.Fatalf("session check whoami: %v", got)
		}
		boardSetView(page, "/?workstream=default")
		question := fmt.Sprintf("Still signed in at event %d", fixture.eng.LastSeq())
		boardRequireResult(t)(fixture.eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, question, "pat"))
		page.waitFor(`document.querySelector('.last-activity')?.textContent.includes(` + strconv.Quote(question) + `) && ` + sessionUI)
	})
}

func fillWorkstreamAction(page *boardBrowser, action, field, text string) {
	selector := `form:has([data-action="` + action + `"]) `
	page.focus(selector + `input[name="` + field + `"], ` + selector + `textarea[name="` + field + `"]:not([aria-hidden])`)
	page.eval(`document.activeElement.select()`)
	page.typeText(text)
}

func TestBoardPageOpenWorkstreamCreationAndCollaborators(t *testing.T) {
	boardBrowserPath(t)
	var revoke atomic.Bool
	var refusedAt atomic.Int64
	var fixture *boardSessionBrowser
	fixture = newBoardSessionBrowser(t, true, false,
		func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/workstreams/team/collaborators/add" && revoke.CompareAndSwap(true, false) {
					if _, err := fixture.eng.RemoveOwner(r.Context(), "operator", "", "team", "reader"); err != nil {
						t.Errorf("revoke owner before board write: %v", err)
						http.Error(w, "could not revoke owner", http.StatusInternalServerError)
						return
					}
					refusedAt.Store(fixture.eng.LastSeq())
				}
				next.ServeHTTP(w, r)
			})
		})
	page := fixture.page
	fixture.issue("reader", time.Now().Add(time.Hour))
	page.open("/")
	fixture.signIn()
	page.waitFor(actionButton("create-workstream"))
	fillWorkstreamAction(page, "create-workstream", "name", "team")
	page.click(actionSelector("create-workstream"))
	page.waitFor(`document.querySelector('#view-title')?.textContent === 'team' && ` + actionButton("add-collaborator"))
	page.check(`document.body.textContent.includes('Owners: reader')`)
	before := fixture.eng.LastSeq()
	fillWorkstreamAction(page, "add-collaborator", "actor", "sam")
	page.click(actionSelector("add-collaborator"))
	page.waitFor(`document.body.textContent.includes('Collaborators: sam')`)
	events := fixture.eng.EventsAfter(before, 0)
	if len(events) != 1 || events[0].Type != flow.EvCollaboratorAdded {
		t.Fatal(events)
	}
	fillWorkstreamAction(page, "remove-collaborator", "actor", "sam")
	page.click(actionSelector("remove-collaborator"))
	page.waitFor(`document.body.textContent.includes('Collaborators: none')`)
	revoke.Store(true)
	page.allowErrors(browserErrorEntry{"/v1/workstreams/team/collaborators/add", 403})
	fillWorkstreamAction(page, "add-collaborator", "actor", "lee")
	page.click(actionSelector("add-collaborator"))
	page.waitFor(`document.querySelector('[data-workstream-status]')?.textContent.includes('owner or operator') && ` + sessionUI)
	page.check(`!` + requiredUI)
	if revoke.Load() || refusedAt.Load() == 0 {
		t.Fatal("collaborator POST did not exercise owner revocation")
	}
	fixture.noEventsSince(refusedAt.Load())
	fixture.checkPolling()
	page.check(sessionUI + ` && !` + requiredUI)
}

func TestBoardPageOpenRoleRefusalKeepsSession(t *testing.T) {
	boardBrowserPath(t)
	var revoke atomic.Bool
	var refusedAt atomic.Int64
	var fixture *boardSessionBrowser
	fixture = newBoardSessionBrowser(t, true, false,
		func(cfg *flow.Config) { cfg.SignIn = true; cfg.Operators = append(cfg.Operators, "planner") },
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == boardAssign && revoke.CompareAndSwap(true, false) {
					if _, err := fixture.eng.RemoveOwner(r.Context(), "operator", "", "default", "pat"); err != nil {
						t.Errorf("revoke owner before board write: %v", err)
						http.Error(w, "could not revoke owner", http.StatusInternalServerError)
						return
					}
					refusedAt.Store(fixture.eng.LastSeq())
				}
				next.ServeHTTP(w, r)
			})
		})
	page := fixture.page
	page.open("/")
	fixture.signIn()
	fixture.item("I1", "assign")
	page.allowErrors(browserErrorEntry{boardAssign, 403})
	revoke.Store(true)
	fillBoardAction(page, "runner", "laptop")
	page.click(actionSelector("assign"))
	page.waitFor(actionStatus + `?.includes('only the item owner, a workstream owner or an instance operator can change assignment') && ` + sessionUI)
	page.check(`!` + requiredUI)
	if revoke.Load() || refusedAt.Load() == 0 {
		t.Fatal("assignment POST did not exercise owner revocation")
	}
	fixture.noEventsSince(refusedAt.Load())
	fixture.checkPolling()
}

func TestBoardPageRestrictedCreationAndCollaboratorAsk(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) {
		cfg.SignIn = true
		cfg.WorkstreamCreation = "operators"
		cfg.Operators = append(cfg.Operators, "planner")
	})
	ok := boardRequireResult(t)
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	ok(fixture.eng.RaiseFlag(t.Context(), "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Another collaborator question", "pat"))
	ok(fixture.eng.RaiseFlag(t.Context(), "operator", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Ordinary collaborator question", "pat"))
	var flag string
	fixture.eng.View(func(st *flow.State) {
		for id, f := range st.Flags {
			if f.Question == "Ordinary collaborator question" {
				flag = id
			}
		}
	})
	if flag == "" {
		t.Fatal("missing ordinary collaborator ask")
	}
	fixture.issue("sam", time.Now().Add(time.Hour))
	page := fixture.page
	page.open("/?workstream=default")
	fixture.signIn()
	page.check(`!` + actionButton("create-workstream") + ` && !` + actionButton("add-collaborator"))
	page.waitFor(`document.body.textContent.includes('Collaborators: sam')`)
	fixture.item("I1", "answer:"+flag)
	before := fixture.eng.LastSeq()
	fillWorkstreamAction(page, "answer:"+flag, "answer", "JSON")
	page.click(actionSelector("answer:" + flag))
	page.waitFor(`document.querySelector('[data-history]')?.textContent.includes('JSON') && !` + actionButton("answer:"+flag))
	events := fixture.eng.EventsAfter(before, 0)
	if len(events) != 1 || events[0].Type != flow.EvFlagResolved || events[0].Actor != "sam" {
		t.Fatalf("collaborator must answer only the selected ask: %+v", events)
	}
	var resolved struct {
		FlagID string `json:"flag_id"`
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(events[0].Data, &resolved); err != nil {
		t.Fatal(err)
	}
	if resolved.FlagID != flag || resolved.Answer != "JSON" {
		t.Fatalf("answered the wrong ask or value: %+v", resolved)
	}
	page.check(`Array.from(` + boardDialogSection("Asks") + `.querySelectorAll('li')).some(row =>
		row.textContent.includes('Another collaborator question') && row.querySelector('[data-action^="answer:"]'))`)
	page.check(sessionUI)
}

func TestBoardPageCollaboratorActivity(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false)
	ok := boardRequireResult(t)
	ok(fixture.eng.SeedCollaborators(t.Context(), "operator", map[string][]string{"default": {"sam"}}))
	ok(fixture.eng.AddCollaborator(t.Context(), "operator", "", "default", "lee"))
	ok(fixture.eng.RemoveCollaborator(t.Context(), "operator", "", "default", "lee"))
	fixture.page.open("/?workstream=default")
	fixture.signIn()
	fixture.checkPolling()
	for _, text := range []string{"operator seeded collaborators of default: sam", "operator added lee as a collaborator of default", "operator removed lee as a collaborator of default"} {
		fixture.page.waitFor(`document.querySelector('#events')?.textContent.includes(` + strconv.Quote(text) + `)`)
	}
}

func TestBoardPageOperatorCollaboratorControls(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardSessionBrowser(t, true, false, func(cfg *flow.Config) { cfg.WorkstreamCreation = "operators" })
	fixture.issue("operator", time.Now().Add(time.Hour))
	fixture.page.open("/?workstream=default")
	fixture.signIn()
	page := fixture.page
	page.waitFor(actionButton("create-workstream") + ` && ` + actionButton("add-collaborator"))
	fillWorkstreamAction(page, "add-collaborator", "actor", "sam")
	page.click(actionSelector("add-collaborator"))
	page.waitFor(`document.body.textContent.includes('Collaborators: sam')`)
	fillWorkstreamAction(page, "remove-collaborator", "actor", "sam")
	page.click(actionSelector("remove-collaborator"))
	page.waitFor(`document.body.textContent.includes('Collaborators: none')`)
}
