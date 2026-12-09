package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
)

const (
	autoSignInKey = "metronome.auto_sign_in"
	anonymousUI   = `document.querySelector('[data-auth="anonymous"]')`
	signInButton  = `Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign in')`
	signingInBusy = `Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Signing in…')`
	watchDeviceUI = `(() => { window.deviceCodeSeen = Boolean(document.querySelector('[data-device-code]')); new MutationObserver(() => { if (document.querySelector('[data-device-code]')) window.deviceCodeSeen = true; }).observe(document.documentElement, {subtree: true, childList: true, attributes: true}); return true; })()`
	liveSession   = sessionUI + ` && document.querySelector('#live')?.textContent === 'Live'`
	liveBoard     = liveSession + ` && document.querySelector('#updated')?.textContent.startsWith('Last updated')`
	// pageAlert is an alert other than the sign-in-required banner, which MUI also renders as role="alert".
	pageAlert = `document.querySelector('[role="alert"]:not([data-auth="sign-in-required"])')`
	// watchConfigFetches counts the page's /v1/auth/config fetches that have settled and are still pending.
	watchConfigFetches = `(() => { const fetch = window.fetch; window.configPending = 0; window.configSettled = 0; window.fetch = (path, options) => { const response = fetch(path, options); if (path !== '/v1/auth/config') return response; window.configPending++; response.then(() => {}, () => {}).finally(() => { window.configPending--; window.configSettled++; }); return response; }; return true; })()`
)

type redirectBrowserOptions struct {
	anonymous, auto bool
	policy          string
}

type redirectCode struct {
	nonce, challenge, redirectURI, actor string
	used                                 bool
}

// startOverride replaces the service's answer to a silent /v1/session/start.
type startOverride struct {
	status int
	body   string
}

// boardRedirectBrowser is a board in redirect sign-in mode, opened at localhost while its issuer is at
// 127.0.0.1, so every issuer round trip is a cross-site navigation.
type boardRedirectBrowser struct {
	t        *testing.T
	page     *boardBrowser
	eng      *flow.Engine
	issuer   *oidctest.Issuer
	requests *boardRequests
	service  atomic.Pointer[api.Service]
	serveMu  sync.RWMutex
	options  api.AuthOptions
	storage  *store.Memory
	origin   string
	offset   atomic.Int64

	// issuerActor is who is signed in at the issuer; nil means no issuer session. An interactive start
	// signs in as issuerActor, or as interactiveActor when there is no issuer session.
	issuerActor      atomic.Pointer[string]
	interactiveActor atomic.Pointer[string]
	silentError      atomic.Pointer[string]
	interactiveError atomic.Pointer[string]
	beforeCallback   atomic.Pointer[func()]
	authorizations   atomic.Int64
	silentPrompts    atomic.Int64

	configOmitID atomic.Bool
	whoOmit      atomic.Pointer[string]
	whoStatus    atomic.Int64
	signOutHold  atomic.Pointer[chan struct{}]
	actionStatus atomic.Int64
	configFail   atomic.Bool
	configHold   atomic.Pointer[chan struct{}]
	configFails  atomic.Int64
	override     atomic.Pointer[startOverride]

	mu    sync.Mutex
	codes map[string]*redirectCode
	next  int
}

func newBoardRedirectBrowser(t *testing.T, options redirectBrowserOptions) *boardRedirectBrowser {
	t.Helper()
	fixture := &boardRedirectBrowser{t: t, issuer: oidctest.New(t), codes: map[string]*redirectCode{}}
	ctx := t.Context()
	now := fixture.now
	storage := store.NewMemory()
	var err error
	fixture.eng, err = flow.NewEngine(ctx, operatedConfig(), storage, now)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(fixture.eng.AddOwner(ctx, "operator", "", "default", "pat"))
	ok(fixture.eng.SetPlanGate(ctx, "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	ok(fixture.eng.IntakeBacklog(ctx, "operator", "", "default", []flow.BacklogItem{
		{Ref: "EX-1", Title: "Owned work", Owner: "pat", PredictedTier: new(2)},
		{Ref: "EX-2", Title: "Assigned work", Owner: "lee", PredictedTier: new(1)},
	}))
	ok(fixture.eng.StartPlan(ctx, "pat", "", "default", "I1"))
	ok(fixture.eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Original slice", Repo: "example/app"}}, "pat"))
	pat := "pat"
	fixture.interactiveActor.Store(&pat)
	fixture.issuer.AuthorizeRedirect = func(query url.Values) string {
		fixture.authorizations.Add(1)
		if hook := fixture.beforeCallback.Load(); hook != nil {
			(*hook)()
		}
		silent := query.Get("prompt") == "none"
		if silent {
			fixture.silentPrompts.Add(1)
		}
		var actor *string
		failure := ""
		if issuer := fixture.issuerActor.Load(); issuer != nil {
			actor = issuer
		} else if silent {
			failure = "login_required"
			if value := fixture.silentError.Load(); value != nil {
				failure = *value
			}
		} else {
			actor = fixture.interactiveActor.Load()
		}
		if value := fixture.interactiveError.Load(); value != nil && !silent {
			failure = *value
		}
		if actor == nil && failure == "" {
			failure = "login_required"
		}
		location, err := fixture.authorize(query, actor, failure)
		if err != nil {
			t.Error(err)
			return ""
		}
		return location
	}
	// An interactive start shows the issuer's own page, which sends the browser on to the callback, so the
	// callback navigation starts on the issuer's site as it does when a person signs in there. Silent starts
	// redirect straight back, as an issuer answering prompt=none does.
	fixture.issuer.AuthorizePage = func(query url.Values) bool { return query.Get("prompt") != "none" }
	fixture.issuer.Token = fixture.token

	var backend atomic.Pointer[http.Handler]
	browser := boardBrowserPath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler := backend.Load(); handler != nil {
			(*handler).ServeHTTP(w, r)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	fixture.origin = strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	if fixture.origin == server.URL {
		t.Fatalf("test server is not on 127.0.0.1: %s", server.URL)
	}
	fixture.page = newBoardBrowser(t, browser, fixture.origin)
	fixture.page.viewport(1360, 900)
	fixture.page.media("light")
	keys := &oidc.KeySet{Issuer: fixture.issuer.URL, Now: now}
	mapping := oidc.Mapping{Claim: "preferred_username"}
	fixture.options = api.AuthOptions{
		Authenticator: oidc.Issuers{fixture.issuer.URL: {Keys: keys, Audience: "metronome", ExcludeAudience: boardClient, Mapping: mapping}},
		Config: api.AuthConfig{Issuer: fixture.issuer.URL, Audience: "metronome", ClientID: "board", CLIToken: "id_token",
			Scopes: []string{"openid", "profile"}},
		BoardSignIn: options.policy, BoardOrigin: fixture.origin, BoardClientID: boardClient, BoardAutoSignIn: options.auto,
		BoardIDVerifier: &oidc.IDTokenVerifier{Keys: keys, ClientID: boardClient, Mapping: mapping},
		AnonymousReads:  options.anonymous, Now: now, Context: ctx,
	}
	fixture.storage = storage
	fixture.restart()
	handler, requests := observeBoardRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", fixture.now().UTC().Format(http.TimeFormat))
		switch {
		case r.URL.Path == boardAssign:
			if status := fixture.actionStatus.Load(); status != 0 {
				http.Error(w, "action refused", int(status))
				return
			}
		case r.URL.Path == sessionSignOut:
			if gate := fixture.signOutHold.Swap(nil); gate != nil {
				select {
				case <-*gate:
				case <-r.Context().Done():
					return
				}
			}
		case r.URL.Path == "/v1/whoami":
			if status := fixture.whoStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
			if field := fixture.whoOmit.Load(); field != nil {
				rec := httptest.NewRecorder()
				fixture.serve(rec, r)
				var body map[string]any
				if rec.Code == 200 && json.Unmarshal(rec.Body.Bytes(), &body) == nil {
					delete(body, *field)
					for name, values := range rec.Header() {
						w.Header()[name] = values
					}
					w.WriteHeader(rec.Code)
					_ = json.NewEncoder(w).Encode(body)
					return
				}
				for name, values := range rec.Header() {
					w.Header()[name] = values
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
		case r.URL.Path == "/v1/auth/config":
			if gate := fixture.configHold.Swap(nil); gate != nil {
				select {
				case <-*gate:
				case <-r.Context().Done():
					return
				}
			}
			if fixture.configFail.Load() {
				fixture.configFails.Add(1)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if fixture.configOmitID.Load() {
				rec := httptest.NewRecorder()
				fixture.serve(rec, r)
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Error(err)
					return
				}
				delete(body, "instance_id")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(body)
				return
			}
		case r.URL.Path == sessionStart:
			if override := fixture.override.Load(); override != nil {
				body, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(body), `"silent":true`) {
					t.Errorf("start override applied to an interactive start: %s", body)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(override.status)
				_, _ = w.Write([]byte(override.body))
				return
			}
		}
		fixture.serve(w, r)
	}), true)
	fixture.requests = requests
	backend.Store(&handler)
	fixture.page.allowOptionalErrors(browserErrorEntry{"/v1/whoami", 401})
	if !options.anonymous {
		fixture.page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401})
	}
	t.Cleanup(func() {
		for _, post := range requests.apiPosts() {
			if post.Marker != "1" || post.Origin != fixture.origin || len(post.Key) != 32 || post.Authorization || post.Actor {
				t.Errorf("invalid board POST headers: %+v", post.browserRequest)
			}
		}
		for _, callback := range requests.apiCallbacks() {
			if callback.Session != "" {
				t.Errorf("cross-site callback carried the SameSite=Strict session cookie: %+v", callback)
			}
		}
	})
	return fixture
}

func (fixture *boardRedirectBrowser) restart() {
	fixture.restartWith(nil)
}

func (fixture *boardRedirectBrowser) serve(w http.ResponseWriter, r *http.Request) {
	fixture.serveMu.RLock()
	defer fixture.serveMu.RUnlock()
	fixture.service.Load().ServeHTTP(w, r)
}

func (fixture *boardRedirectBrowser) restartWith(before func()) {
	fixture.serveMu.Lock()
	defer fixture.serveMu.Unlock()
	if before != nil {
		before()
	}
	service := api.NewService(fixture.options)
	service.Ready(fixture.eng, fixture.storage)
	fixture.service.Store(service)
}

func (fixture *boardRedirectBrowser) swapService(next *api.Service, before func()) {
	fixture.serveMu.Lock()
	defer fixture.serveMu.Unlock()
	if before != nil {
		before()
	}
	fixture.service.Store(next)
}

func (fixture *boardRedirectBrowser) now() time.Time {
	return time.Now().Add(time.Duration(fixture.offset.Load()))
}

// authorize checks an authorization request the way the issuer would and returns where the issuer sends the
// browser next: the callback with a fresh code, or with error when failure is set.
func (fixture *boardRedirectBrowser) authorize(query url.Values, actor *string, failure string) (string, error) {
	want := map[string]string{"client_id": boardClient, "redirect_uri": fixture.origin + sessionCallback,
		"code_challenge_method": "S256", "response_type": "code"}
	for name, value := range want {
		if len(query[name]) != 1 || query.Get(name) != value {
			return "", fmt.Errorf("authorization %s = %q, want %q", name, query[name], value)
		}
	}
	if query.Get("state") == "" || query.Get("nonce") == "" || len(query.Get("code_challenge")) != 43 || query.Has("client_secret") {
		return "", fmt.Errorf("unexpected authorization request: %v", query)
	}
	if prompt, present := query["prompt"]; present && (len(prompt) != 1 || prompt[0] != "none") {
		return "", fmt.Errorf("unexpected prompt %v", prompt)
	}
	values := url.Values{"state": {query.Get("state")}, "iss": {fixture.issuer.URL}}
	if failure != "" {
		values.Set("error", failure)
	} else {
		fixture.mu.Lock()
		fixture.next++
		code := fmt.Sprintf("example-code-%d", fixture.next)
		fixture.codes[code] = &redirectCode{nonce: query.Get("nonce"), challenge: query.Get("code_challenge"),
			redirectURI: query.Get("redirect_uri"), actor: *actor}
		fixture.mu.Unlock()
		values.Set("code", code)
	}
	return query.Get("redirect_uri") + "?" + values.Encode(), nil
}

// token is the issuer's token endpoint: it redeems each code once, checks PKCE S256 and that the board
// sent no client secret, and returns an ID token for the board client.
func (fixture *boardRedirectBrowser) token(form url.Values) map[string]any {
	t := fixture.t
	fixture.mu.Lock()
	code := fixture.codes[form.Get("code")]
	valid := code != nil && !code.used
	if code != nil {
		code.used = true
	}
	fixture.mu.Unlock()
	if form.Get("grant_type") != "authorization_code" || !valid || form.Get("client_id") != boardClient || form.Has("client_secret") ||
		form.Get("redirect_uri") != code.redirectURI {
		t.Errorf("unexpected token request: %v", form)
		return map[string]any{"error": "invalid_grant"}
	}
	if oidc.PKCEChallenge(form.Get("code_verifier")) != code.challenge {
		t.Errorf("code verifier does not match the S256 challenge")
		return map[string]any{"error": "invalid_grant"}
	}
	return map[string]any{"token_type": "Bearer", "id_token": oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": fixture.issuer.URL, "aud": boardClient, "sub": code.actor + "-sub", "nonce": code.nonce,
		"preferred_username": code.actor, "exp": fixture.now().Add(time.Hour).Unix()})}
}

func (fixture *boardRedirectBrowser) signedInAtIssuer(actor string) {
	fixture.issuerActor.Store(&actor)
}

// seedSession signs actor in out of band, through the service but not the browser or the request log, and
// returns the board session cookie.
func (fixture *boardRedirectBrowser) seedSession(actor string) *http.Cookie {
	t := fixture.t
	t.Helper()
	start := httptest.NewRequest(http.MethodPost, fixture.origin+sessionStart, strings.NewReader(`{"return_to":"/"}`))
	start.Header.Set("X-Metronome-Board", "1")
	start.Header.Set("Origin", fixture.origin)
	start.Header.Set("Content-Type", "application/json")
	start.Header.Set(api.HeaderRequestID, strings.Repeat("a", 32))
	started := httptest.NewRecorder()
	fixture.service.Load().ServeHTTP(started, start)
	var body struct {
		AuthorizationURL string `json:"authorization_url"`
	}
	if started.Code != http.StatusOK || json.Unmarshal(started.Body.Bytes(), &body) != nil {
		t.Fatalf("seed start: %d %s", started.Code, started.Body)
	}
	target, err := url.Parse(body.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	location, err := fixture.authorize(target.Query(), &actor, "")
	if err != nil {
		t.Fatal(err)
	}
	callback := httptest.NewRequest(http.MethodGet, location, nil)
	for _, cookie := range started.Result().Cookies() {
		callback.AddCookie(cookie)
	}
	finished := httptest.NewRecorder()
	fixture.service.Load().ServeHTTP(finished, callback)
	if finished.Code != http.StatusSeeOther {
		t.Fatalf("seed callback: %d %s", finished.Code, finished.Body)
	}
	for _, cookie := range finished.Result().Cookies() {
		if strings.HasSuffix(cookie.Name, "metronome-session") && cookie.Value != "" {
			if who := fixture.whoami(cookie); who == nil || who.Actor != actor {
				t.Fatalf("seeded session is not live for %s: %+v", actor, who)
			}
			return cookie
		}
	}
	t.Fatal("seed callback set no session cookie")
	return nil
}

// whoami returns the identity a board session cookie holds, or nil when it is not a live session.
func (fixture *boardRedirectBrowser) whoami(cookie *http.Cookie) *api.Identity {
	request := httptest.NewRequest(http.MethodGet, fixture.origin+"/v1/whoami", nil)
	request.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	response := httptest.NewRecorder()
	fixture.service.Load().ServeHTTP(response, request)
	var identity api.Identity
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &identity) != nil || !identity.Session {
		return nil
	}
	return &identity
}

func (fixture *boardRedirectBrowser) starts() []browserPost {
	var starts []browserPost
	for _, post := range fixture.requests.apiPosts() {
		if post.Path == sessionStart {
			starts = append(starts, post)
		}
	}
	return starts
}

func (fixture *boardRedirectBrowser) configReads() int {
	count := 0
	for _, read := range fixture.requests.apiReads() {
		if read.Path == "/v1/auth/config" {
			count++
		}
	}
	return count
}

// recordSignInUnload makes the page write, as it unloads, what the Sign in control showed at that moment
// into the tab's sessionStorage, which outlives the navigation. The page cannot be inspected while a
// cross-site navigation is pending, so this is how a test sees the button after location.assign.
const recordSignInUnload = `(() => {
	sessionStorage.removeItem('test.sign_in_unload');
	addEventListener('pagehide', () => {
		const busy = ` + signingInBusy + `;
		sessionStorage.setItem('test.sign_in_unload', JSON.stringify({busy: Boolean(busy?.disabled), signIn: Boolean(` + signInButton + `),
			device: Boolean(window.deviceCodeSeen || document.querySelector('[data-device-code]'))}));
	}, {once: true});
	return true;
})()`

// clickSignIn clicks Sign in and returns once the browser has reached the issuer.
func (fixture *boardRedirectBrowser) clickSignIn() {
	t, page := fixture.t, fixture.page
	t.Helper()
	before := fixture.authorizations.Load()
	page.eval(watchDeviceUI)
	page.eval(recordSignInUnload)
	page.waitFor(signInButton + ` && !` + signInButton + `.disabled`)
	page.eval(signInButton + `.click()`)
	deadline := time.Now().Add(10 * time.Second)
	for fixture.authorizations.Load() == before {
		if time.Now().After(deadline) {
			t.Fatalf("Sign in never reached the issuer\n%s", page.dom())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// checkSignInUnload checks, once the browser is back on the board's origin, that the page it left for the
// issuer still showed a disabled "Signing in…" button and never showed Sign in or a device code again.
func (fixture *boardRedirectBrowser) checkSignInUnload() {
	t := fixture.t
	t.Helper()
	record := fixture.page.sessionStorage("test.sign_in_unload")
	var state struct{ Busy, SignIn, Device bool }
	if record == nil || json.Unmarshal([]byte(*record), &state) != nil || !state.Busy || state.SignIn || state.Device {
		t.Fatalf("the page left for the issuer showing %v, want only a disabled Signing in… button", record)
	}
}

func TestBoardPageRedirectSignIn(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct{ name, path string }{
		{"item", "/items/I1?workstream=default"},
		{"proposal", "/?proposal="},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true})
			page, ctx := fixture.page, t.Context()
			path, ready := test.path, actionButton("approve")+` && !`+actionButton("approve")+`.disabled`
			if test.name == "proposal" {
				ok := boardRequireResult(t)
				ok(fixture.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Pinned slice", Repo: "example/app"}},
					[]flow.PlanDecision{{Question: "Which format?", Assumed: "JSON only"}}, "pat"))
				proposed, err := fixture.eng.ProposeAction(flow.WithAuth(ctx, fixture.issuer.URL, "bot-sub"), "bot", "draft", flow.ProposalRequest{
					Kind: flow.ProposalPlanApprove, ItemID: "I1", Args: json.RawMessage(`{"tier":2}`),
				})
				ok(proposed, err)
				path += proposed.ProposalID
				ready = `Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Confirm' && !button.disabled)`
			}
			page.navigate(path)
			page.waitFor(signInButton)
			timeOrigin := string(page.eval(`performance.timeOrigin`))
			fixture.clickSignIn()
			page.waitAcross(`performance.timeOrigin !== ` + timeOrigin + ` && location.pathname + location.search === ` + strconv.Quote(path) +
				` && ` + liveSession + ` && (` + ready + `)`)
			page.check(`!document.querySelector('[data-device-code]') && !` + pageAlert)
			fixture.checkSignInUnload()
			starts := fixture.starts()
			if want, _ := json.Marshal(map[string]string{"return_to": path}); len(starts) != 1 || starts[0].Body != string(want) || starts[0].Status != 200 {
				t.Fatalf("start requests %+v, want one with body %s", starts, want)
			}
			callbacks := fixture.requests.apiCallbacks()
			if len(callbacks) != 1 || callbacks[0].Status != http.StatusSeeOther || callbacks[0].Location != path || len(callbacks[0].Redirect) != 1 {
				t.Fatalf("callbacks %+v, want one 303 to %s carrying one redirect cookie", callbacks, path)
			}
			if fixture.silentPrompts.Load() != 0 || fixture.configReads() != 1 {
				t.Fatalf("silent prompts %d, auth/config reads %d; want 0 and 1", fixture.silentPrompts.Load(), fixture.configReads())
			}
			fixture.requests.mu.Lock()
			defer fixture.requests.mu.Unlock()
			if who := fixture.requests.identity; who == nil || !who.Session || who.Actor != "pat" {
				t.Fatalf("unexpected signed-in identity: %+v", who)
			}
		})
	}
}

func TestBoardPageRedirectSessionReplacement(t *testing.T) {
	boardBrowserPath(t)
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("callback success %t", success), func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true})
			page := fixture.page
			page.navigate("/")
			page.waitFor(anonymousUI + ` && ` + signInButton)
			prior := fixture.seedSession("pat")
			page.setSessionCookie(prior.Name, prior.Value)
			var liveAtIssuer atomic.Bool
			check := func() { liveAtIssuer.Store(fixture.whoami(prior) != nil) }
			fixture.beforeCallback.Store(&check)
			operator := "operator"
			fixture.interactiveActor.Store(&operator)
			if !success {
				denied := "access_denied"
				fixture.interactiveError.Store(&denied)
				page.allowOptionalErrors(browserErrorEntry{sessionCallback, 400})
			}
			fixture.clickSignIn()
			if success {
				page.waitAcross(`location.pathname === '/' && ` + liveSession)
				page.check(sessionUI + `.textContent === 'Signed in as operator'`)
			} else {
				page.waitAcross(`location.pathname === ` + strconv.Quote(sessionCallback) + ` && document.body.textContent.includes('Sign-in was not completed.')`)
			}
			fixture.checkSignInUnload()
			if !liveAtIssuer.Load() {
				t.Fatal("prior session ended before the callback")
			}
			starts := fixture.starts()
			if len(starts) != 1 || starts[0].Session != prior.Value {
				t.Fatalf("start requests %+v did not carry the prior session cookie", starts)
			}
			callbacks := fixture.requests.apiCallbacks()
			if len(callbacks) != 1 || callbacks[0].Session != "" || len(callbacks[0].Redirect) != 1 {
				t.Fatalf("callbacks %+v, want one without the Strict session cookie and with one Lax redirect cookie", callbacks)
			}
			if live := fixture.whoami(prior) != nil; live == success {
				t.Fatalf("prior session live %t after callback success %t", live, success)
			}
		})
	}
}

func TestBoardPageRedirectConfigUnknown(t *testing.T) {
	boardBrowserPath(t)
	for _, transition := range []string{"sign-out", "expiry"} {
		for _, failure := range []bool{true, false} {
			name := transition + " with delayed config"
			if failure {
				name = transition + " with failing config"
			}
			t.Run(name, func(t *testing.T) {
				fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true})
				page := fixture.page
				session := fixture.seedSession("pat")
				page.setSessionCookie(session.Name, session.Value)
				page.navigate("/")
				page.waitFor(liveSession)
				if reads := fixture.configReads(); reads != 0 {
					t.Fatalf("signed-in landing read auth/config %d times", reads)
				}
				page.eval(watchDeviceUI)
				page.eval(watchConfigFetches)
				gate := make(chan struct{})
				if failure {
					fixture.configFail.Store(true)
					page.allowOptionalErrors(browserErrorEntry{"/v1/auth/config", 503})
				} else {
					fixture.configHold.Store(&gate)
				}
				defer func() {
					select {
					case <-gate:
					default:
						close(gate)
					}
				}()
				switch transition {
				case "sign-out":
					page.allowOptionalErrors(browserErrorEntry{"/v1/whoami", 401})
					page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
				case "expiry":
					page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401}, browserErrorEntry{"/v1/events", 401})
					fixture.offset.Store(int64(2 * time.Hour))
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('session expired')`)
				}
				page.waitFor(signInButton + ` && !` + signInButton + `.disabled`)
				if failure {
					deadline := time.Now().Add(10 * time.Second)
					for (fixture.configFails.Load() == 0 || fixture.configReads() == 0) && time.Now().Before(deadline) {
						time.Sleep(20 * time.Millisecond)
					}
					if transition == "sign-out" {
						page.waitFor(anonymousUI)
					}
					page.waitFor(signInButton + ` && !` + signInButton + `.disabled`)
					// Let every failed read finish in the page, so the click starts a new request rather than
					// joining one that has already failed.
					page.waitFor(`window.configSettled > 0 && window.configPending === 0`)
					page.eval(`new Promise(resolve => setTimeout(resolve, 50)).then(() => true)`)
					page.check(`window.configPending === 0`)
					reads := fixture.configReads()
					if reads == 0 || fixture.configFails.Load() == 0 {
						t.Fatal("auth/config was not read after the transition")
					}
					page.eval(signInButton + `.click()`)
					page.waitFor(pageAlert + `?.textContent === 'Sign-in settings could not be loaded. Try again.' && ` +
						`Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Retry sign-in' && !button.disabled)`)
					if after := fixture.configReads(); after <= reads {
						t.Fatalf("clicking Sign in did not retry auth/config (%d reads before, %d after)", reads, after)
					}
					if starts := fixture.starts(); len(starts) != 0 {
						t.Fatalf("Sign in posted with an unknown mode: %+v", starts)
					}
					page.check(`!window.deviceCodeSeen`)
					fixture.configFail.Store(false)
					reads = fixture.configReads()
					page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Retry sign-in').click()`)
					page.waitAcross(`location.pathname === '/' && ` + liveSession)
					if after := fixture.configReads(); after != reads+1 {
						t.Fatalf("retry read auth/config %d times, want 1", after-reads)
					}
				} else {
					if reads := fixture.configReads(); reads != 0 {
						t.Fatalf("delayed auth/config already answered: %d", reads)
					}
					timeOrigin := string(page.eval(`performance.timeOrigin`))
					page.eval(signInButton + `.click()`)
					page.waitFor(`Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Cancel sign-in')`)
					page.check(`!window.deviceCodeSeen && !document.querySelector('[data-device-code]')`)
					if starts := fixture.starts(); len(starts) != 0 {
						t.Fatalf("Sign in posted with an unknown mode: %+v", starts)
					}
					close(gate)
					page.waitAcross(`performance.timeOrigin !== ` + timeOrigin + ` && location.pathname === '/' && ` + liveSession)
					// Only the first request is held, so a second request would be answered at once: one read means
					// the transition's read and the click's ensureConfig shared one in-flight request.
					if reads := fixture.configReads(); reads != 1 {
						t.Fatalf("auth/config read %d times, want 1 shared read", reads)
					}
				}
				starts := fixture.starts()
				if len(starts) != 1 || starts[0].Body != `{"return_to":"/"}` {
					t.Fatalf("start requests %+v, want one interactive redirect start", starts)
				}
				if callbacks := fixture.requests.apiCallbacks(); len(callbacks) != 1 || callbacks[0].Status != http.StatusSeeOther {
					t.Fatalf("callbacks %+v, want one successful callback", callbacks)
				}
			})
		}
	}
}

func TestBoardPageAutoSignIn(t *testing.T) {
	boardBrowserPath(t)
	for _, anonymous := range []bool{true, false} {
		t.Run(fmt.Sprintf("anonymous reads %t", anonymous), func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: anonymous, auto: true})
			fixture.signedInAtIssuer("pat")
			page := fixture.page
			path := "/items/I1?workstream=default"
			page.call("Page.navigate", map[string]string{"url": fixture.origin + path}, true)
			page.waitAcross(`location.pathname + location.search === ` + strconv.Quote(path) + ` && ` + liveSession +
				` && ` + actionButton("approve") + ` && !` + actionButton("approve") + `.disabled`)
			starts := fixture.starts()
			if want, _ := json.Marshal(map[string]any{"return_to": path, "silent": true}); len(starts) != 1 || starts[0].Body != string(want) || starts[0].Status != 200 {
				t.Fatalf("start requests %+v, want one silent start %s", starts, want)
			}
			if fixture.silentPrompts.Load() != 1 || fixture.authorizations.Load() != 1 {
				t.Fatalf("authorizations %d, silent %d; want one prompt=none", fixture.authorizations.Load(), fixture.silentPrompts.Load())
			}
			if callbacks := fixture.requests.apiCallbacks(); len(callbacks) != 1 || callbacks[0].Location != path {
				t.Fatalf("callbacks %+v, want one back to %s", callbacks, path)
			}
			if flag := page.sessionStorage(autoSignInKey); flag == nil || *flag != "1" {
				t.Fatalf("auto sign-in flag = %v, want 1", flag)
			}
			page.check(`!` + pageAlert)
		})
	}
}

func TestBoardPageAutoSignInFallback(t *testing.T) {
	boardBrowserPath(t)
	for _, test := range []struct {
		name     string
		setup    func(*boardRedirectBrowser)
		callback bool
	}{
		{"login required", func(f *boardRedirectBrowser) {}, true},
		{"interaction required", func(f *boardRedirectBrowser) {
			value := "interaction_required"
			f.silentError.Store(&value)
		}, true},
		{"start fails", func(f *boardRedirectBrowser) {
			f.override.Store(&startOverride{http.StatusBadGateway, `{"code":"issuer_error","message":"could not start sign-in"}`})
			f.page.allowOptionalErrors(browserErrorEntry{sessionStart, http.StatusBadGateway})
		}, false},
		{"script URL", func(f *boardRedirectBrowser) {
			f.override.Store(&startOverride{http.StatusOK, `{"authorization_url":"javascript:alert(1)","expires_in":60}`})
		}, false},
		{"no URL", func(f *boardRedirectBrowser) {
			f.override.Store(&startOverride{http.StatusOK, `{"expires_in":60}`})
		}, false},
		{"ineligible visitor", func(f *boardRedirectBrowser) { f.signedInAtIssuer("lee") }, true},
	} {
		for _, anonymous := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s anonymous reads %t", test.name, anonymous), func(t *testing.T) {
				fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{policy: "roles", anonymous: anonymous, auto: true})
				test.setup(fixture)
				page := fixture.page
				fallback := requiredUI
				if anonymous {
					fallback = anonymousUI
				}
				fallback += ` && ` + signInButton + ` && !` + pageAlert + ` && !document.querySelector('[data-device-code]')`
				path := "/?workstream=default"
				page.call("Page.navigate", map[string]string{"url": fixture.origin + path}, true)
				page.waitAcross(`location.pathname + location.search === ` + strconv.Quote(path) + ` && sessionStorage.getItem('metronome.auto_sign_in') === '1' && ` + fallback)
				check := func() {
					t.Helper()
					starts := fixture.starts()
					if len(starts) != 1 || !strings.Contains(starts[0].Body, `"silent":true`) {
						t.Fatalf("start requests %+v, want exactly one silent start", starts)
					}
					callbacks := fixture.requests.apiCallbacks()
					if test.callback != (len(callbacks) == 1) || len(callbacks) > 1 || test.callback && (callbacks[0].Status != http.StatusSeeOther || callbacks[0].Location != path) {
						t.Fatalf("callbacks %+v, want a quiet 303 back to %s: %t", callbacks, path, test.callback)
					}
					if fixture.whoamiSession() {
						t.Fatal("fallback signed the visitor in")
					}
				}
				check()
				for range 2 {
					page.reload()
					page.waitAcross(fallback)
					check()
				}
			})
		}
	}
}

// TestBoardPageAutoSignInAfterConfigFailure lands signed out with anonymous reads off while /v1/auth/config
// fails, so the silent attempt is skipped and the page ends at the sign-in-required view. That landing had no
// session to lose, so it must not suppress silent sign-in for the tab: a reload with config healthy signs in.
func TestBoardPageAutoSignInAfterConfigFailure(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: false, auto: true})
	fixture.signedInAtIssuer("pat")
	page := fixture.page
	fixture.configFail.Store(true)
	page.allowOptionalErrors(browserErrorEntry{"/v1/auth/config", 503})
	page.navigate("/")
	// With config unknown the page cannot tell that browser sessions exist, so it shows the sign-in-required
	// banner without a Sign in button.
	page.waitFor(requiredUI + ` && !` + signInButton + ` && !document.querySelector('[data-device-code]')`)
	// requireSignIn starts a second config read. Let it fail at the service before the reload, so it cannot
	// race the healthy config the reload reads.
	deadline := time.Now().Add(10 * time.Second)
	for fixture.configFails.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fails := fixture.configFails.Load(); fails < 2 {
		t.Fatalf("landing failed %d auth/config reads, want the landing read and the sign-in-required retry", fails)
	}
	if starts := fixture.starts(); len(starts) != 0 {
		t.Fatalf("landing with unknown config started sign-in: %+v", starts)
	}
	if flag := page.sessionStorage(autoSignInKey); flag != nil {
		t.Fatalf("signed-out landing wrote the auto sign-in flag %q", *flag)
	}
	fixture.configFail.Store(false)
	page.reload()
	page.waitAcross(`location.pathname === '/' && ` + liveSession)
	starts := fixture.starts()
	if len(starts) != 1 || !strings.Contains(starts[0].Body, `"silent":true`) || starts[0].Status != 200 {
		t.Fatalf("start requests %+v, want one silent start after the reload", starts)
	}
	if fixture.silentPrompts.Load() != 1 {
		t.Fatalf("silent prompts %d, want 1", fixture.silentPrompts.Load())
	}
	if flag := page.sessionStorage(autoSignInKey); flag == nil || *flag != "1" {
		t.Fatalf("auto sign-in flag = %v, want 1", flag)
	}
}

// whoamiSession reports whether the browser's last whoami found a board session.
func (fixture *boardRedirectBrowser) whoamiSession() bool {
	fixture.requests.mu.Lock()
	defer fixture.requests.mu.Unlock()
	return fixture.requests.identity != nil && fixture.requests.identity.Session
}

func TestBoardPageAutoSignInSuppressed(t *testing.T) {
	boardBrowserPath(t)
	for _, transition := range []string{"sign-out", "expiry", "revocation"} {
		for _, anonymous := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s anonymous reads %t", transition, anonymous), func(t *testing.T) {
				fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{policy: "roles", anonymous: anonymous, auto: true})
				fixture.signedInAtIssuer("pat")
				page := fixture.page
				session := fixture.seedSession("pat")
				page.setSessionCookie(session.Name, session.Value)
				page.navigate("/")
				page.waitFor(liveSession)
				if flag := page.sessionStorage(autoSignInKey); flag != nil {
					t.Fatalf("fresh signed-in tab already holds the auto sign-in flag %q", *flag)
				}
				if starts := fixture.starts(); len(starts) != 0 {
					t.Fatalf("signed-in landing started sign-in: %+v", starts)
				}
				fallback := requiredUI
				if anonymous {
					fallback = anonymousUI
				}
				switch transition {
				case "sign-out":
					page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
					page.waitFor(`(` + requiredUI + ` || ` + anonymousUI + `) && ` + signInButton)
				case "expiry":
					page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401}, browserErrorEntry{"/v1/events", 401})
					fixture.offset.Store(int64(2 * time.Hour))
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('session expired')`)
				case "revocation":
					page.allowOptionalErrors(browserErrorEntry{"/v1/board", 403}, browserErrorEntry{"/v1/events", 403})
					boardRequireResult(t)(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('no longer authorized')`)
				}
				if flag := page.sessionStorage(autoSignInKey); flag == nil || *flag != "1" {
					t.Fatalf("%s left the auto sign-in flag %v, want 1", transition, flag)
				}
				if fixture.whoami(session) != nil {
					t.Fatalf("%s left the server session live", transition)
				}
				fixture.restart()
				page.reload()
				page.waitAcross(fallback + ` && ` + signInButton)
				if starts := fixture.starts(); len(starts) != 0 {
					t.Fatalf("reload after %s started sign-in: %+v", transition, starts)
				}
				if fixture.authorizations.Load() != 0 {
					t.Fatalf("reload after %s reached the issuer", transition)
				}
			})
		}
	}
}

// refuseSessionStorageWrites makes every sessionStorage write in the page throw, as a full quota does, while
// reads keep working and return nothing.
const refuseSessionStorageWrites = `(() => {
	const setItem = Storage.prototype.setItem;
	Storage.prototype.setItem = function (key, value) {
		if (this === window.sessionStorage) throw new DOMException('quota exceeded', 'QuotaExceededError');
		return setItem.call(this, key, value);
	};
})()`

// TestBoardPageAutoSignInStorageRefused checks that silent sign-in fails closed when the tab cannot store its
// suppression flag: with a live issuer session, neither landing nor reloading after sign-out, expiry or
// revocation sends a silent start.
func TestBoardPageAutoSignInStorageRefused(t *testing.T) {
	boardBrowserPath(t)
	for _, transition := range []string{"landing", "sign-out", "expiry", "revocation"} {
		for _, anonymous := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s anonymous reads %t", transition, anonymous), func(t *testing.T) {
				fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{policy: "roles", anonymous: anonymous, auto: true})
				fixture.signedInAtIssuer("pat")
				page := fixture.page
				page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": refuseSessionStorageWrites}, true)
				fallback := requiredUI
				if anonymous {
					fallback = anonymousUI
				}
				fallback += ` && ` + signInButton + ` && !` + pageAlert
				check := func(when string, signedIn bool) {
					t.Helper()
					if starts := fixture.starts(); len(starts) != 0 {
						t.Fatalf("%s started sign-in with storage refused: %+v", when, starts)
					}
					if fixture.authorizations.Load() != 0 {
						t.Fatalf("%s reached the issuer with storage refused", when)
					}
					if flag := page.sessionStorage(autoSignInKey); flag != nil {
						t.Fatalf("%s stored the auto sign-in flag %q despite refused writes", when, *flag)
					}
					if fixture.whoamiSession() != signedIn {
						t.Fatalf("%s: board session %t, want %t", when, !signedIn, signedIn)
					}
				}
				if transition == "landing" {
					page.navigate("/")
					page.waitFor(fallback)
					check("landing", false)
					page.reload()
					page.waitAcross(fallback)
					check("reload", false)
					return
				}
				session := fixture.seedSession("pat")
				page.setSessionCookie(session.Name, session.Value)
				page.navigate("/")
				page.waitFor(liveSession)
				check("signed-in landing", true)
				switch transition {
				case "sign-out":
					page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
					page.waitFor(`(` + requiredUI + ` || ` + anonymousUI + `) && ` + signInButton)
				case "expiry":
					page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401}, browserErrorEntry{"/v1/events", 401})
					fixture.offset.Store(int64(2 * time.Hour))
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('session expired')`)
				case "revocation":
					page.allowOptionalErrors(browserErrorEntry{"/v1/board", 403}, browserErrorEntry{"/v1/events", 403})
					boardRequireResult(t)(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('no longer authorized')`)
				}
				if fixture.whoami(session) != nil {
					t.Fatalf("%s left the server session live", transition)
				}
				page.reload()
				page.waitAcross(fallback)
				check("reload after "+transition, false)
			})
		}
	}
}

const sessionInstanceKey = "metronome.session_instance"
const watchSilentStarts = `(() => { const fetch = window.fetch; window.silentPending = 0; window.silentSettled = 0; window.fetch = (path, options) => { const response = fetch(path, options); if (path !== '/v1/session/start') return response; window.silentPending++; response.then(() => {}, () => {}).finally(() => { window.silentPending--; window.silentSettled++; }); return response; }; return true; })()`

func (fixture *boardRedirectBrowser) openLiveSession(path string) *http.Cookie {
	fixture.t.Helper()
	fixture.signedInAtIssuer("pat")
	cookie := fixture.seedSession("pat")
	fixture.page.setSessionCookie(cookie.Name, cookie.Value)
	fixture.page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": watchConfigFetches}, true)
	fixture.page.navigate(path)
	fixture.page.waitFor(liveBoard)
	fixture.page.eval(watchSilentStarts)
	fixture.page.allowOptionalErrors(browserErrorEntry{"/v1/board", 401}, browserErrorEntry{"/v1/events", 401})
	if fixture.configReads() != 0 || len(fixture.starts()) != 0 {
		fixture.t.Fatal("signed-in landing read config or started sign-in")
	}
	return cookie
}

func (fixture *boardRedirectBrowser) noRestartLoop(wantStarts int) {
	fixture.t.Helper()
	page := fixture.page
	for range 2 {
		page.reload()
		page.waitAcross(`(` + requiredUI + ` || ` + anonymousUI + `) && ` + signInButton + ` && window.configSettled > 0 && window.configPending === 0`)
		boardRefresh(page)
		page.check(`!sessionStorage.getItem('metronome.session_instance')`)
		if got := len(fixture.starts()); got != wantStarts {
			fixture.t.Fatalf("reload sent %d starts, want %d", got, wantStarts)
		}
	}
}

func TestBoardPageRestartRecovery(t *testing.T) {
	boardBrowserPath(t)
	for _, anonymous := range []bool{true, false} {
		for _, reload := range []bool{false, true} {
			t.Run(fmt.Sprintf("anonymous=%t reload=%t", anonymous, reload), func(t *testing.T) {
				fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: anonymous, auto: true})
				page := fixture.page
				path := "/items/I1?workstream=default&view=mine"
				old := fixture.openLiveSession(path)
				first := page.sessionStorage(sessionInstanceKey)
				if first == nil {
					t.Fatal("missing recovery evidence")
				}
				prior := fixture.service.Load()
				for restart := 1; restart <= 2; restart++ {
					timeOrigin := string(page.eval(`performance.timeOrigin`))
					fixture.restart()
					if fixture.whoami(old) != nil {
						t.Fatal("restart retained old session")
					}
					if reload && restart == 1 {
						page.reload()
					} else {
						boardRefresh(page)
					}
					page.waitAcross(`performance.timeOrigin !== ` + timeOrigin + ` && location.pathname + location.search === ` + strconv.Quote(path) + ` && ` + liveBoard)
					if got := len(fixture.starts()); got != restart || fixture.silentPrompts.Load() != int64(restart) {
						t.Fatalf("restart %d: starts %+v, silent prompts %d", restart, fixture.starts(), fixture.silentPrompts.Load())
					}
					var record struct {
						ID      string
						Expires float64
					}
					stored := page.sessionStorage(sessionInstanceKey)
					if stored == nil || json.Unmarshal([]byte(*stored), &record) != nil || record.ID == "" || record.Expires <= 0 {
						t.Fatalf("bad session record %v", stored)
					}
					if flag := page.sessionStorage("metronome.auto_sign_in_retry:" + record.ID); flag == nil || *flag != "1" {
						t.Fatal("missing per-instance retry marker")
					}
				}
				last := fixture.service.Load()
				timeOrigin := string(page.eval(`performance.timeOrigin`))
				fixture.swapService(prior, nil)
				boardRefresh(page)
				page.waitAcross(`performance.timeOrigin !== ` + timeOrigin + ` && ` + liveBoard + ` && sessionStorage.getItem('metronome.auto_sign_in_retry:' + JSON.parse(sessionStorage.getItem('metronome.session_instance')).id) === '1'`)
				fixture.swapService(last, func() {
					page.setSessionCookie(old.Name, "missing")
				})
				boardRefresh(page)
				page.waitFor(requiredUI + ` && window.configPending === 0`)
				fixture.noRestartLoop(3)
			})
		}
	}
}

func TestBoardPageRestartExpiry(t *testing.T) {
	boardBrowserPath(t)
	for _, loss := range []string{"server expiry", "client timer", "expired restart", "expired reload", "expired suppressed reload"} {
		t.Run(loss, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true, auto: true})
			page := fixture.page
			if loss == "client timer" {
				page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": `(() => { const fetch = window.fetch; window.fetch = async (...args) => { const response = await fetch(...args); if (args[0] !== '/v1/whoami' || response.status !== 200) return response; const body = await response.json(); body.session_expires = new Date(Date.now() + 5000).toISOString(); return new Response(JSON.stringify(body), {status: 200, headers: response.headers}); }; })()`}, true)
			}
			fixture.openLiveSession("/")
			if loss == "client timer" {
				page.waitFor(requiredUI + `?.textContent.includes('session expired')`)
			} else {
				fixture.offset.Store(int64(2 * time.Hour))
				if strings.Contains(loss, "restart") || strings.Contains(loss, "reload") {
					fixture.restart()
				}
				if strings.Contains(loss, "reload") {
					if strings.Contains(loss, "suppressed") {
						page.eval(`sessionStorage.setItem('metronome.auto_sign_in', '1'); true`)
					}
					page.reload()
					page.waitAcross(anonymousUI + ` && ` + signInButton + ` && window.configSettled > 0 && window.configPending === 0`)
				} else {
					boardRefresh(page)
					page.waitFor(requiredUI + `?.textContent.includes('session expired') && window.configSettled > 0 && window.configPending === 0`)
				}
			}
			if len(fixture.starts()) != 0 {
				t.Fatal("expired session started silent sign-in")
			}
			fixture.restart()
			fixture.noRestartLoop(0)
		})
	}
}

func TestBoardPageRestartRefusesAmbiguousEvidence(t *testing.T) {
	boardBrowserPath(t)
	for _, loss := range []string{"old config", "config failure", "missing id", "missing expiry", "invalid expiry", "malformed storage", "invalid storage fields", "read refusal", "write refusal", "no-op writes", "retry write refusal", "auto off", "device mode"} {
		t.Run(loss, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true, auto: loss != "auto off"})
			page := fixture.page
			fixture.openLiveSession("/")
			switch loss {
			case "old config":
				fixture.configOmitID.Store(true)
			case "config failure":
				fixture.configFail.Store(true)
				page.allowOptionalErrors(browserErrorEntry{"/v1/auth/config", 503})
			case "missing id", "missing expiry", "invalid expiry":
				field := "instance_id"
				if loss == "missing expiry" {
					field = "session_expires"
				}
				if loss == "invalid expiry" {
					page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": `(() => { const fetch = window.fetch; window.fetch = async (...args) => { const response = await fetch(...args); if (args[0] !== '/v1/whoami' || response.status !== 200) return response; const body = await response.json(); body.session_expires = 'invalid'; return new Response(JSON.stringify(body), {status: 200, headers: response.headers}); }; })()`}, true)
				} else {
					fixture.whoOmit.Store(&field)
				}
				page.reload()
				page.waitAcross(liveSession)
				page.check(`sessionStorage.getItem('metronome.session_instance') === null`)
			case "malformed storage", "invalid storage fields":
				value := "{broken"
				if loss == "invalid storage fields" {
					value = `{"id":"prior"}`
				}
				page.eval(`sessionStorage.setItem('metronome.session_instance', ` + strconv.Quote(value) + `); true`)
			case "read refusal":
				page.eval(`Storage.prototype.getItem = function () { throw new Error('refused'); }; true`)
			case "write refusal":
				page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": refuseSessionStorageWrites}, true)
				page.eval(refuseSessionStorageWrites)
			case "no-op writes":
				script := `Storage.prototype.setItem = function () {}; true`
				page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": script}, true)
				page.eval(script)
			case "retry write refusal":
				page.eval(`(() => { const set = Storage.prototype.setItem; Storage.prototype.setItem = function (key, value) { if (key.startsWith('metronome.auto_sign_in_retry:')) return; set.call(this, key, value); }; return true; })()`)
			case "device mode":
				fixture.options.BoardClientID = ""
			}
			fixture.restart()
			if strings.Contains(loss, "storage") {
				page.reload()
				page.waitAcross(anonymousUI + ` && ` + signInButton + ` && window.configSettled > 0 && window.configPending === 0`)
			} else {
				boardRefresh(page)
				page.waitFor(requiredUI + ` && ` + signInButton + ` && window.configSettled > 0 && window.configPending === 0`)
			}
			if len(fixture.starts()) != 0 {
				t.Fatalf("ambiguous %s started sign-in: %+v", loss, fixture.starts())
			}
			fixture.configFail.Store(false)
			fixture.noRestartLoop(0)
		})
	}
}

func TestBoardPageRestartFailureDoesNotLoop(t *testing.T) {
	boardBrowserPath(t)
	for _, failure := range []string{"login_required", "visitor", "revoked actor", "start 503", "malformed body", "invalid URL", "network failure"} {
		t.Run(failure, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{policy: "roles", anonymous: true, auto: true})
			page := fixture.page
			fixture.openLiveSession("/")
			var beforeRestart func()
			switch failure {
			case "login_required":
				fixture.issuerActor.Store(nil)
			case "visitor":
				fixture.signedInAtIssuer("visitor")
			case "revoked actor":
				beforeRestart = func() {
					boardRequireResult(t)(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
				}
			case "start 503":
				fixture.override.Store(&startOverride{status: 503, body: `{}`})
				page.allowOptionalErrors(browserErrorEntry{sessionStart, 503})
			case "malformed body":
				fixture.override.Store(&startOverride{status: 200, body: `{`})
			case "invalid URL":
				fixture.override.Store(&startOverride{status: 200, body: `{"authorization_url":"javascript:alert(1)"}`})
			case "network failure":
				page.eval(`(() => { const fetch = window.fetch; window.fetch = (path, options) => path === '/v1/session/start' ? Promise.reject(new Error('offline')) : fetch(path, options); return true; })()`)
			}
			if failure == "network failure" {
				page.eval(watchSilentStarts)
			}
			fixture.restartWith(beforeRestart)
			boardRefresh(page)
			if failure == "login_required" || failure == "visitor" || failure == "revoked actor" {
				page.waitAcross(anonymousUI + ` && ` + signInButton)
			} else {
				page.waitFor(requiredUI + ` && window.configSettled > 0 && window.configPending === 0 && window.silentSettled > 0 && window.silentPending === 0`)
			}
			want := 1
			if failure == "network failure" {
				want = 0
			}
			page.waitFor(`Object.keys(sessionStorage).some(key => key.startsWith('metronome.auto_sign_in_retry:'))`)
			fixture.noRestartLoop(want)
		})
	}
}

func TestBoardPageRestartSignOutRace(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true, auto: true})
	page := fixture.page
	fixture.openLiveSession("/")
	gate := make(chan struct{})
	fixture.signOutHold.Store(&gate)
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	page.eval(`Array.from(document.querySelectorAll('button')).find(button => button.textContent === 'Sign out').click()`)
	page.check(`sessionStorage.getItem('metronome.auto_sign_in_signed_out') === '1' && sessionStorage.getItem('metronome.session_instance') === null`)
	fixture.restart()
	boardRefresh(page)
	page.waitFor(requiredUI + ` && window.configSettled > 0 && window.configPending === 0`)
	if len(fixture.starts()) != 0 {
		t.Fatal("overlapping 401 undid explicit sign-out")
	}
	close(gate)
	page.waitFor(signInButton + ` && !` + signInButton + `.disabled`)
	fixture.noRestartLoop(0)
	fixture.clickSignIn()
	page.waitAcross(liveSession)
	fixture.restart()
	boardRefresh(page)
	page.waitFor(requiredUI + ` && window.configSettled > 0 && window.configPending === 0`)
	fixture.noRestartLoop(1)
}

func TestBoardPageRestartManualSignInCancelsRecovery(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{anonymous: true, auto: true})
	page := fixture.page
	fixture.openLiveSession("/")
	gate := make(chan struct{})
	fixture.configHold.Store(&gate)
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	fixture.restart()
	boardRefresh(page)
	page.waitFor(requiredUI + ` && ` + signInButton + ` && window.configPending === 1`)
	page.eval(signInButton + `.click()`)
	page.waitFor(`Array.from(document.querySelectorAll('button')).some(button => button.textContent === 'Cancel sign-in')`)
	close(gate)
	page.waitAcross(liveSession)
	if starts := fixture.starts(); len(starts) != 1 || starts[0].Body != `{"return_to":"/"}` || fixture.configReads() != 1 {
		t.Fatalf("manual flow did not cancel/share recovery: starts %+v, reads %d", starts, fixture.configReads())
	}
}

func TestBoardPageRestartActionSessionChecks(t *testing.T) {
	boardBrowserPath(t)
	for _, loss := range []string{"revoked", "403 check", "500 check", "exception check", "401 check restart", "action 401 restart"} {
		t.Run(loss, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{policy: "roles", anonymous: true, auto: true})
			page := fixture.page
			fixture.openLiveSession("/items/I1")
			page.waitFor(actionButton("assign"))
			page.eval(`Object.defineProperty(document, 'hidden', {value: true}); true`)
			fillBoardAction(page, "runner", "worker")
			page.allowOptionalErrors(browserErrorEntry{boardAssign, 403}, browserErrorEntry{boardAssign, 401})
			fixture.actionStatus.Store(403)
			switch loss {
			case "revoked":
				fixture.actionStatus.Store(0)
				boardRequireResult(t)(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
			case "403 check":
				fixture.whoStatus.Store(403)
				page.allowOptionalErrors(browserErrorEntry{"/v1/whoami", 403})
			case "500 check":
				fixture.whoStatus.Store(500)
				page.allowOptionalErrors(browserErrorEntry{"/v1/whoami", 500})
			case "exception check":
				page.eval(`(() => { const fetch = window.fetch; window.fetch = (path, options) => path === '/v1/whoami' ? Promise.reject(new Error('offline')) : fetch(path, options); return true; })()`)
			case "401 check restart":
				fixture.restart()
			case "action 401 restart":
				fixture.actionStatus.Store(0)
				fixture.restart()
			}
			timeOrigin := string(page.eval(`performance.timeOrigin`))
			page.click(actionSelector("assign"))
			if strings.Contains(loss, "restart") {
				page.waitAcross(`performance.timeOrigin !== ` + timeOrigin + ` && ` + liveSession)
				if len(fixture.starts()) != 1 {
					t.Fatal("action session loss did not recover once")
				}
			} else {
				page.waitFor(requiredUI + `?.textContent.includes('no longer authorized') && window.configSettled > 0 && window.configPending === 0`)
				fixture.whoStatus.Store(0)
				fixture.restart()
				fixture.noRestartLoop(0)
			}
		})
	}
}

func TestBoardPageRestartConfigFlight(t *testing.T) {
	boardBrowserPath(t)
	for _, outcome := range []string{"old first", "fresh first", "failed fresh", "missing fresh id"} {
		t.Run(outcome, func(t *testing.T) {
			fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{auto: true})
			page := fixture.page
			path := "/items/I1?workstream=default&view=mine"
			fixture.openLiveSession(path)
			page.eval(`(() => {
				const element = document.querySelector('#root').firstElementChild;
				let fiber = element[Object.keys(element).find(key => key.startsWith('__reactFiber$'))];
				for (; fiber; fiber = fiber.return) {
					for (let hook = fiber.memoizedState; hook; hook = hook.next) {
						if (typeof hook.memoizedState?.current?.ensureConfig === 'function') {
							window.configControls = hook.memoizedState.current;
							break;
						}
					}
				}
				if (!window.configControls) throw new Error('Board controls not found');
				const fetch = window.fetch;
				window.raceConfigReads = 0;
				const oldGate = new Promise(resolve => { window.releaseOldConfig = resolve; });
				const freshGate = new Promise(resolve => { window.releaseFreshConfig = resolve; });
				const startGate = new Promise(resolve => { window.releaseSilentStart = resolve; });
				window.fetch = async (path, options) => {
					if (path === '/v1/auth/config') {
						const number = ++window.raceConfigReads;
						const response = await fetch(path, options);
						if (number === 1) {
							const body = await response.json();
							window.oldConfigID = body.instance_id;
							body.board_sign_in = 'device';
							body.board_auto_sign_in = false;
							window.oldConfigCaptured = true;
							await oldGate;
							return new Response(JSON.stringify(body), { status: 200, headers: response.headers });
						}
						if (number === 2) {
							window.freshConfigCaptured = true;
							await freshGate;
						}
						return response;
					}
					const response = await fetch(path, options);
					if (path === '/v1/session/start') {
						window.silentStartCaptured = true;
						await startGate;
					}
					return response;
				};
				window.configControls.ensureConfig().then(mode => { window.oldConfigMode = mode; });
				return true;
			})()`)
			page.waitFor(`window.oldConfigCaptured`)
			fixture.restart()
			switch outcome {
			case "failed fresh":
				fixture.configFail.Store(true)
				page.allowOptionalErrors(browserErrorEntry{"/v1/auth/config", 503})
			case "missing fresh id":
				fixture.configOmitID.Store(true)
			}
			boardRefresh(page)
			page.waitFor(requiredUI + ` && window.freshConfigCaptured && window.raceConfigReads === 2`)
			page.eval(`window.configControls.ensureConfig().then(mode => { window.joinedConfigMode = mode; window.joinedConfigDone = true; }); true`)
			if outcome == "old first" {
				page.eval(`window.releaseOldConfig(); true`)
				page.waitFor(`window.oldConfigMode === 'device'`)
				page.check(`!window.joinedConfigDone && window.raceConfigReads === 2`)
			}
			page.eval(`window.releaseFreshConfig(); true`)
			page.waitFor(`window.joinedConfigDone`)
			if outcome != "old first" {
				page.eval(`window.releaseOldConfig(); true`)
				page.waitFor(`window.oldConfigMode === 'device'`)
			}
			if outcome == "failed fresh" || outcome == "missing fresh id" {
				page.waitFor(requiredUI + ` && ` + signInButton + ` && window.configPending === 0`)
				if got := len(fixture.starts()); got != 0 {
					t.Fatalf("ambiguous fresh config sent %d starts", got)
				}
				fixture.configFail.Store(false)
				fixture.configOmitID.Store(false)
				page.eval(`window.configControls.ensureConfig().then(mode => { window.cachedConfigMode = mode; }); true`)
				page.waitFor(`window.cachedConfigMode === 'redirect'`)
				wantReads := 2
				if outcome == "failed fresh" {
					wantReads = 3
				}
				page.check(fmt.Sprintf(`window.raceConfigReads === %d`, wantReads))
				fixture.noRestartLoop(0)
				return
			}
			page.waitFor(`window.silentStartCaptured`)
			page.eval(`window.configControls.ensureConfig().then(mode => { window.cachedConfigMode = mode; }); true`)
			page.waitFor(`window.cachedConfigMode === 'redirect' && window.joinedConfigMode === 'redirect'`)
			page.check(`window.raceConfigReads === 2 && !sessionStorage.getItem('metronome.session_instance')`)
			if fixture.configReads() != 2 || len(fixture.starts()) != 1 {
				t.Fatalf("config reads %d, starts %+v", fixture.configReads(), fixture.starts())
			}
			page.eval(`window.releaseSilentStart(); true`)
			page.waitAcross(`location.pathname + location.search === ` + strconv.Quote(path) + ` && ` + liveSession + ` && sessionStorage.getItem('metronome.auto_sign_in_retry:' + JSON.parse(sessionStorage.getItem('metronome.session_instance')).id) === '1'`)
			if fixture.silentPrompts.Load() != 1 || len(fixture.starts()) != 1 {
				t.Fatalf("silent prompts %d, starts %+v", fixture.silentPrompts.Load(), fixture.starts())
			}
		})
	}
}

func TestBoardPageRedirectOpenAdmission(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{auto: true})
	fixture.signedInAtIssuer("visitor")
	page := fixture.page
	page.call("Page.navigate", map[string]string{"url": fixture.origin + "/?workstream=default"}, true)
	page.waitAcross(liveSession + ` && ` + sessionUI + `.textContent === 'Signed in as visitor'`)
	page.waitFor(actionButton("create-workstream"))
	page.check(`!` + actionButton("add-collaborator"))
}

func TestBoardPageRedirectOpenRoleLoss(t *testing.T) {
	boardBrowserPath(t)
	fixture := newBoardRedirectBrowser(t, redirectBrowserOptions{auto: true})
	fixture.openLiveSession("/?workstream=default")
	boardRequireResult(t)(fixture.eng.RemoveOwner(t.Context(), "operator", "", "default", "pat"))
	boardRefresh(fixture.page)
	fixture.page.waitFor(liveSession + ` && !` + actionButton("add-collaborator"))
	fixture.page.check(`!` + requiredUI)
}
