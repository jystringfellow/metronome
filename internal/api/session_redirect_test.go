package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

const (
	sessionCallback = "/v1/session/callback"
	redirectPrefix  = "__Host-metronome-redirect-"
	boardClient     = "board-web"
)

type redirectOptions struct {
	hosted   bool
	cliToken string
	auto     bool
	origin   string
}

// newRedirectFixture configures board sign-in in redirect mode. Actor claims carry an @example.com
// domain and email_verified is required, so token tests can exercise both mapping checks.
func newRedirectFixture(t *testing.T, o redirectOptions) *boardFixture {
	t.Helper()
	f := newBoardFixture(t, o.hosted)
	if o.origin != "" {
		f.origin = o.origin
	}
	if o.cliToken == "" {
		o.cliToken = "id_token"
	}
	keys := &oidc.KeySet{Issuer: f.issuer.URL, Now: f.now}
	mapping := oidc.Mapping{Claim: "preferred_username", Domain: "example.com", RequireEmailVerified: true}
	f.options.Authenticator = oidc.Issuers{f.issuer.URL: {Keys: keys, Audience: "metronome", ExcludeAudience: boardClient, Mapping: mapping}}
	f.options.BoardOrigin = f.origin
	f.options.BoardClientID = boardClient
	f.options.BoardAutoSignIn = o.auto
	f.options.BoardIDVerifier = &oidc.IDTokenVerifier{Keys: keys, ClientID: boardClient, Mapping: mapping}
	f.options.Config.CLIToken = o.cliToken
	f.options.Config.Scopes = []string{"openid", "profile", "email", "offline_access"}
	f.use(f.options, false)
	return f
}

type startedRedirect struct {
	state, nonce, challenge, returnTo string
	query                             url.Values
	cookie                            *http.Cookie
	response                          boardResponse
}

func (f *boardFixture) startRedirect(body string, cookies ...*http.Cookie) boardResponse {
	f.t.Helper()
	request := f.marked(sessionStart, cookies...)
	request.body = body
	return f.request(request)
}

// beginRedirect starts a redirect sign-in and checks the authorization URL and pending cookie.
func (f *boardFixture) beginRedirect(body string, cookies ...*http.Cookie) startedRedirect {
	f.t.Helper()
	response := f.startRedirect(body, cookies...)
	if response.status != 200 || len(response.cookies) == 0 {
		f.t.Fatalf("start: %d %s", response.status, response.data)
	}
	result := boardDecode[map[string]any](f.t, response)
	target, err := url.Parse(fmt.Sprint(result["authorization_url"]))
	if err != nil || target.String() != f.issuer.URL+"/authorize?"+target.RawQuery {
		f.t.Fatalf("authorization URL %v: %v", result["authorization_url"], err)
	}
	query := target.Query()
	cookie := response.cookies[len(response.cookies)-1]
	silent := strings.Contains(body, `"silent":true`)
	lifetime := 15 * time.Minute
	if silent {
		lifetime = time.Minute
	}
	prefix := "metronome-redirect-"
	if strings.HasPrefix(f.origin, "https://") {
		prefix = redirectPrefix
	}
	suffix, found := strings.CutPrefix(cookie.Name, prefix)
	if !found || len(suffix) != 22 || len(cookie.Value) != 43 || cookie.MaxAge != int(lifetime/time.Second) || result["expires_in"] != float64(lifetime/time.Second) ||
		cookie.SameSite != http.SameSiteLaxMode || !cookie.HttpOnly || cookie.Path != "/" || cookie.Domain != "" || cookie.Secure != strings.HasPrefix(cookie.Name, "__Host-") {
		f.t.Fatalf("unexpected pending cookie %+v (expires_in %v)", cookie, result["expires_in"])
	}
	state, err := base64.RawURLEncoding.Strict().DecodeString(query.Get("state"))
	if err != nil || len(state) != 32 || len(query["state"]) != 1 {
		f.t.Fatalf("state %q is not 32 base64url bytes", query.Get("state"))
	}
	want := map[string]string{"response_type": "code", "response_mode": "query", "client_id": boardClient,
		"redirect_uri": f.origin + sessionCallback, "scope": "openid profile email", "code_challenge_method": "S256"}
	for name, value := range want {
		if query.Get(name) != value || len(query[name]) != 1 {
			f.t.Fatalf("authorization %s = %q, want %q", name, query[name], value)
		}
	}
	if len(query.Get("nonce")) != 43 || len(query.Get("code_challenge")) != 43 || query.Has("client_secret") {
		f.t.Fatalf("unexpected authorization query: %v", query)
	}
	if prompt, ok := query["prompt"]; silent != ok || silent && (len(prompt) != 1 || prompt[0] != "none") {
		f.t.Fatalf("silent=%t, prompt %v", silent, prompt)
	}
	returnTo := "/"
	if body != "" {
		var parsed struct {
			ReturnTo *string `json:"return_to"`
		}
		_ = json.Unmarshal([]byte(body), &parsed)
		if parsed.ReturnTo != nil {
			returnTo = *parsed.ReturnTo
		}
	}
	return startedRedirect{state: query.Get("state"), nonce: query.Get("nonce"), challenge: query.Get("code_challenge"),
		returnTo: returnTo, query: query, cookie: cookie, response: response}
}

func (f *boardFixture) callbackRequest(query string, cookies []*http.Cookie, headers http.Header) boardRequest {
	return boardRequest{method: http.MethodGet, path: sessionCallback + "?" + query, cookies: cookies, headers: headers}
}

func (f *boardFixture) callback(query string, cookies ...*http.Cookie) boardResponse {
	f.t.Helper()
	return f.request(f.callbackRequest(query, cookies, nil))
}

func (s startedRedirect) callbackQuery(extra ...string) string {
	values := url.Values{"state": {s.state}, "code": {"example-code"}}
	for index := 0; index+1 < len(extra); index += 2 {
		values.Add(extra[index], extra[index+1])
	}
	return values.Encode()
}

type redirectTokens struct {
	id, access map[string]any
	idAlg      string
	omitID     bool
	rawAccess  string
	atHash     bool
}

// tokenClaims returns distinct-audience ID and access token claims for actor.
func (f *boardFixture) tokenClaims(s startedRedirect, actor string) redirectTokens {
	exp := f.now().Add(3 * time.Hour).Unix()
	return redirectTokens{
		id: map[string]any{"iss": f.issuer.URL, "aud": boardClient, "sub": actor + "-sub", "nonce": s.nonce, "exp": exp,
			"preferred_username": actor + "@example.com", "email_verified": true},
		access: map[string]any{"iss": f.issuer.URL, "aud": "metronome", "sub": actor + "-sub", "exp": exp,
			"preferred_username": actor + "@example.com", "email_verified": true},
	}
}

// issue makes the issuer's token endpoint return tokens for the next code exchange, and records the form.
func atHashOf(access string) string {
	sum := sha256.Sum256([]byte(access))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

// nextWindow moves the clock past the callback rate-limit window, so long tables stay under 20 a minute.
func (f *boardFixture) nextWindow() { f.offset.Add(int64(time.Minute)) }

func (f *boardFixture) issue(tokens redirectTokens) *url.Values {
	f.t.Helper()
	form := new(url.Values)
	code := func(values url.Values) map[string]any {
		*form = values
		access := tokens.rawAccess
		if access == "" {
			access = oidctest.Sign(f.t, "RS256", "first", tokens.access)
		}
		result := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": "must-not-be-kept"}
		if !tokens.omitID {
			if tokens.atHash {
				tokens.id["at_hash"] = atHashOf(access)
			}
			alg := tokens.idAlg
			if alg == "" {
				alg = "RS256"
			}
			result["id_token"] = oidctest.Sign(f.t, alg, "first", tokens.id)
		}
		return result
	}
	f.code.Store(&code)
	return form
}

func (f *boardFixture) redirectSignIn(actor string, cookies ...*http.Cookie) (*http.Cookie, boardResponse) {
	f.t.Helper()
	started := f.beginRedirect(`{"return_to":"/items/I1"}`, cookies...)
	f.issue(f.tokenClaims(started, actor))
	response := f.callback(started.callbackQuery(), started.cookie)
	assertSignedIn(f.t, response, started, "/items/I1")
	return response.cookies[1], response
}

func assertSignedIn(t *testing.T, response boardResponse, started startedRedirect, location string) {
	t.Helper()
	if response.status != http.StatusSeeOther || response.header.Get("Location") != location || len(response.cookies) != 2 {
		t.Fatalf("callback: %d %q %d cookies: %s", response.status, response.header.Get("Location"), len(response.cookies), response.data)
	}
	assertExpiredCookie(t, response, started.cookie.Name)
	session := response.cookies[1]
	if session.Value == "" || session.SameSite != http.SameSiteStrictMode || !session.HttpOnly || session.Path != "/" || session.MaxAge != 0 ||
		session.Secure != strings.HasPrefix(session.Name, "__Host-") || !strings.HasSuffix(session.Name, "metronome-session") {
		t.Fatalf("unexpected session cookie %+v", session)
	}
	assertCallbackHeaders(t, response)
}

func assertCallbackHeaders(t *testing.T, response boardResponse) {
	t.Helper()
	if response.header.Get("Cache-Control") != "no-store" || response.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("callback headers: %v", response.header)
	}
}

// assertExpiredCookie checks that the response expires exactly the named pending cookie with its own
// scope. http.SetCookie writes MaxAge -1 as Max-Age=0 on the wire, which parses back as MaxAge -1.
func assertExpiredCookie(t *testing.T, response boardResponse, name string) {
	t.Helper()
	var lines []string
	for _, line := range response.header.Values("Set-Cookie") {
		if strings.HasPrefix(line, name+"=") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "Max-Age=0") || strings.Contains(lines[0], "Max-Age=-1") ||
		!strings.Contains(lines[0], "Path=/") || !strings.Contains(lines[0], "HttpOnly") || !strings.Contains(lines[0], "SameSite=Lax") ||
		strings.Contains(lines[0], "Secure") != strings.HasPrefix(name, "__Host-") || strings.Contains(lines[0], "Domain=") {
		t.Fatalf("pending cookie %s not expired on the wire: %q", name, lines)
	}
	cookie, err := http.ParseSetCookie(lines[0])
	if err != nil || cookie.MaxAge != -1 || cookie.Value != "" || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("parsed expiry for %s: %+v, %v", name, cookie, err)
	}
}

func assertCallbackPage(t *testing.T, response boardResponse, status int, link string) {
	t.Helper()
	if response.status != status {
		t.Fatalf("status %d, want %d: %s", response.status, status, response.data)
	}
	h := response.header
	csp := h.Get("Content-Security-Policy")
	if h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("X-Content-Type-Options") != "nosniff" ||
		csp != "default-src 'none'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" {
		t.Fatalf("callback page headers: %v", h)
	}
	// The page names the board's public favicon, which its CSP allows, so browsers ask for no /favicon.ico.
	if !strings.Contains(string(response.data), `<link rel="icon" href="/favicon.svg" type="image/svg+xml">`) {
		t.Fatalf("callback page lacks the board favicon: %s", response.data)
	}
	assertCallbackHeaders(t, response)
	if !strings.Contains(string(response.data), `href="`+html.EscapeString(link)+`"`) {
		t.Fatalf("callback page lacks escaped link %q: %s", link, response.data)
	}
}

func assertUnmatched(t *testing.T, f *boardFixture, response boardResponse, tokens int64) {
	t.Helper()
	if response.status != http.StatusSeeOther || response.header.Get("Location") != "/" || len(response.header.Values("Set-Cookie")) != 0 {
		t.Fatalf("unmatched callback: %d %q %v", response.status, response.header.Get("Location"), response.header.Values("Set-Cookie"))
	}
	assertCallbackHeaders(t, response)
	if got := f.tokens.Load(); got != tokens {
		t.Fatalf("unmatched callback contacted the token endpoint (%d calls, want %d)", got, tokens)
	}
}

func (f *boardFixture) whoami(cookie *http.Cookie) (int, api.Identity) {
	f.t.Helper()
	response := f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
	var id api.Identity
	if response.status == 200 {
		id = boardDecode[api.Identity](f.t, response)
	}
	return response.status, id
}

func (f *boardFixture) assertSession(cookie *http.Cookie, actor string) api.Identity {
	f.t.Helper()
	status, id := f.whoami(cookie)
	if status != 200 || id.Actor != actor || !id.Session {
		f.t.Fatalf("session for %s: %d %+v", actor, status, id)
	}
	return id
}

func TestBoardRedirectStart(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%t", hosted), func(t *testing.T) {
			f := newRedirectFixture(t, redirectOptions{hosted: hosted})
			var previous []*http.Cookie
			for _, body := range []string{"", " \n", "{}", `{"silent":false}`, `{"return_to":"/items/I1?view=plan","silent":false}`, ""} {
				started := f.beginRedirect(body, previous...)
				if len(started.response.cookies) != 1+len(previous) {
					t.Fatalf("body %q set %d cookies", body, len(started.response.cookies))
				}
				for _, replaced := range previous {
					assertExpiredCookie(t, started.response, replaced.Name)
				}
				previous = []*http.Cookie{started.cookie}
			}
			if got := len(api.PendingBoardFlows(f.backend.Load())); got != 1 {
				t.Fatalf("pending flows = %d, want 1 after interactive re-starts", got)
			}
		})
	}
	t.Run("loopback", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{origin: "http://127.0.0.1:9000"})
		started := f.beginRedirect("")
		if started.cookie.Secure || strings.HasPrefix(started.cookie.Name, "__Host-") {
			t.Fatalf("loopback cookie %+v", started.cookie)
		}
		f.issue(f.tokenClaims(started, "operator"))
		response := f.callback(started.callbackQuery(), started.cookie)
		assertSignedIn(t, response, started, "/")
	})
	t.Run("strict body", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{auto: true})
		live := f.beginRedirect("")
		for _, body := range []string{
			`null`, `[]`, `"x"`, `{"other":1}`, `{}{}`, `{} x`, `{"silent":null}`, `{"return_to":null}`, `{"silent":"true"}`, `{"return_to":7}`,
			`{"return_to":"/` + strings.Repeat("a", 5000) + `"}`,
			`{"return_to":"https://elsewhere.example.com/"}`, `{"return_to":"//elsewhere.example.com"}`, `{"return_to":"/\\elsewhere"}`,
			`{"return_to":"items"}`, `{"return_to":""}`, `{"return_to":"/a b"}`, `{"return_to":"/a#b"}`, `{"return_to":"/%2F%2Fx"}`,
			`{"return_to":"/` + strings.Repeat("a", 2048) + `"}`, `{"return_to":"/\u0000"}`, `{"return_to":"/é"}`,
		} {
			response := f.startRedirect(body, live.cookie)
			if response.status != 400 || len(response.header.Values("Set-Cookie")) != 0 {
				t.Fatalf("body %.60q: %d, cookies %v", body, response.status, response.header.Values("Set-Cookie"))
			}
		}
		if got := len(api.PendingBoardFlows(f.backend.Load())); got != 1 {
			t.Fatalf("refused starts changed pending flows: %d", got)
		}
		f.issue(f.tokenClaims(live, "operator"))
		assertSignedIn(t, f.callback(live.callbackQuery(), live.cookie), live, "/")
	})
	t.Run("silent without auto sign-in", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{})
		live := f.beginRedirect("")
		response := f.startRedirect(`{"silent":true}`, live.cookie)
		if response.status != 400 || len(response.header.Values("Set-Cookie")) != 0 {
			t.Fatalf("silent start without auto sign-in: %d %v", response.status, response.header)
		}
		if got := len(api.PendingBoardFlows(f.backend.Load())); got != 1 {
			t.Fatalf("silent refusal changed pending flows: %d", got)
		}
		f.issue(f.tokenClaims(live, "operator"))
		assertSignedIn(t, f.callback(live.callbackQuery(), live.cookie), live, "/")
	})
}

func TestBoardRedirectSilentFlows(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%t", hosted), func(t *testing.T) {
			f := newRedirectFixture(t, redirectOptions{hosted: hosted, auto: true})
			first := f.beginRedirect(`{"silent":true,"return_to":"/items/I1"}`)
			second := f.beginRedirect(`{"silent":true}`, first.cookie)
			if first.cookie.Name == second.cookie.Name || first.state == second.state || len(second.response.cookies) != 1 {
				t.Fatal("concurrent silent flows share or replace pending cookies")
			}
			f.issue(f.tokenClaims(second, "operator"))
			assertSignedIn(t, f.callback(second.callbackQuery(), first.cookie, second.cookie), second, "/")
			f.issue(f.tokenClaims(first, "operator"))
			assertSignedIn(t, f.callback(first.callbackQuery(), first.cookie), first, "/items/I1")
		})
	}
}

func TestBoardRedirectLifetimes(t *testing.T) {
	f := newRedirectFixture(t, redirectOptions{auto: true})
	started := f.beginRedirect("")
	f.offset.Add(int64(61 * time.Second))
	f.issue(f.tokenClaims(started, "operator"))
	assertSignedIn(t, f.callback(started.callbackQuery(), started.cookie), started, "/")

	expired := f.beginRedirect("")
	f.offset.Add(int64(15 * time.Minute))
	assertUnmatched(t, f, f.callback(expired.callbackQuery(), expired.cookie), 1)

	silent := f.beginRedirect(`{"silent":true}`)
	f.offset.Add(int64(59 * time.Second))
	live := f.beginRedirect(`{"silent":true}`)
	f.offset.Add(int64(time.Second))
	assertUnmatched(t, f, f.callback(silent.callbackQuery(), silent.cookie), 1)
	f.issue(f.tokenClaims(live, "operator"))
	assertSignedIn(t, f.callback(live.callbackQuery(), live.cookie), live, "/")
}

func TestBoardRedirectInteractiveRestart(t *testing.T) {
	f := newRedirectFixture(t, redirectOptions{auto: true})
	var flows []startedRedirect
	for range 3 {
		flows = append(flows, f.beginRedirect(""))
	}
	silent := f.beginRedirect(`{"silent":true}`)
	assertBoardRateLimited(t, f.startRedirect(""))
	assertBoardRateLimited(t, f.startRedirect(`{"silent":true}`, flows[0].cookie))
	foreign := &http.Cookie{Name: flows[2].cookie.Name, Value: "not-the-secret"}
	presented := []*http.Cookie{flows[0].cookie, flows[1].cookie, foreign, silent.cookie}
	restart := f.beginRedirect("", presented...)
	if len(restart.response.cookies) != 3 {
		t.Fatalf("restart set %d cookies, want two expiries and the new pending cookie", len(restart.response.cookies))
	}
	for _, replaced := range flows[:2] {
		assertExpiredCookie(t, restart.response, replaced.cookie.Name)
		assertUnmatched(t, f, f.callback(replaced.callbackQuery(), replaced.cookie), 0)
	}
	if got := len(api.PendingBoardFlows(f.backend.Load())); got != 3 {
		t.Fatalf("pending flows after restart = %d, want 3", got)
	}
	f.beginRedirect("")
	for _, kept := range []startedRedirect{flows[2], silent, restart} {
		f.issue(f.tokenClaims(kept, "operator"))
		response := f.callback(kept.callbackQuery(), kept.cookie)
		assertSignedIn(t, response, kept, "/")
	}
}

func TestBoardRedirectCallbackGuards(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%t", hosted), func(t *testing.T) {
			f := newRedirectFixture(t, redirectOptions{hosted: hosted})
			valid := f.callbackRequest("state="+strings.Repeat("A", 43)+"&code=example-code", nil, nil)
			f.use(f.options, true)
			response := f.request(valid)
			assertCallbackPage(t, response, 503, "/")
			if response.header.Get("Retry-After") != "1" {
				t.Fatal("startup callback lacks Retry-After")
			}
			start := f.marked(sessionStart)
			response = f.request(start)
			response.check(t, 503)
			if boardDecode[flow.Error](t, response).Message != "metronome is starting" {
				t.Fatal("bootstrapping start lost the JSON starting response")
			}
			f.backend.Store(api.NewService(f.options))
			response = f.request(valid)
			assertCallbackPage(t, response, 503, "/")
			if response.header.Get("Retry-After") != "1" {
				t.Fatal("not-ready callback lacks Retry-After")
			}
			local := valid
			local.local = true
			response = f.request(local)
			response.check(t, 503)
			if response.header.Get("Retry-After") != "1" || boardDecode[flow.Error](t, response).Message != "metronome is starting" {
				t.Fatal("trusted-local callback lost the JSON starting response")
			}
			f.request(start).check(t, 503)
			f.use(f.options, false)
			for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPut, http.MethodDelete} {
				request := valid
				request.method = method
				response := f.request(request)
				if method == http.MethodHead {
					response.data = []byte(`<link rel="icon" href="/favicon.svg" type="image/svg+xml"> href="/"`)
				}
				assertCallbackPage(t, response, 405, "/")
				if response.header.Get("Allow") != http.MethodGet {
					t.Fatalf("%s callback Allow = %q", method, response.header.Get("Allow"))
				}
			}
			for _, header := range []string{"Bearer " + flow.RunTokenPrefix + "example", "Bearer example", "Basic ZXhhbXBsZTpleGFtcGxl"} {
				request := valid
				request.authorization = header
				assertCallbackPage(t, f.request(request), 400, "/")
			}
			if f.tokens.Load() != 0 {
				t.Fatal("guarded callbacks reached the token endpoint")
			}
			f.request(f.marked(sessionPoll)).check(t, 404)
			assertUnmatched(t, f, f.request(valid), 0)
			started := f.beginRedirect("")
			f.issue(f.tokenClaims(started, "operator"))
			assertSignedIn(t, f.callback(started.callbackQuery(), started.cookie), started, "/")
		})
	}
}

func TestBoardCallbackOutsideRedirectMode(t *testing.T) {
	f := newBoardFixture(t, false)
	callback := boardRequest{method: http.MethodGet, path: sessionCallback + "?state=x&code=y"}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodHead} {
		request := callback
		request.method = method
		f.request(request).check(t, 404)
	}
	config := boardDecode[map[string]any](t, f.request(boardRequest{method: "GET", path: "/v1/auth/config"}))
	if config["board_sign_in"] != "device" || config["browser_sessions"] != true {
		t.Fatalf("device-mode config: %v", config)
	}
	if _, ok := config["board_auto_sign_in"]; ok {
		t.Fatalf("device-mode config exposes board_auto_sign_in: %v", config)
	}
	f.use(f.options, true)
	response := f.request(callback)
	response.check(t, 503)
	if boardDecode[flow.Error](t, response).Message != "metronome is starting" {
		t.Fatal("device-mode startup callback lost the JSON starting response")
	}
	f.backend.Store(api.NewService(f.options))
	f.request(callback).check(t, 503)
	disabled := f.options
	disabled.BoardOrigin = ""
	disabled.BoardClientID = boardClient
	f.use(disabled, false)
	f.request(callback).check(t, 404)
	f.use(disabled, true)
	f.request(callback).check(t, 503)
}

func TestBoardRedirectCallbackRateLimit(t *testing.T) {
	t.Run("per client", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{})
		start := f.marked(sessionStart)
		start.remote = "192.0.2.50:1234"
		response := f.request(start)
		if response.status != 200 {
			t.Fatalf("start: %d", response.status)
		}
		result := boardDecode[map[string]any](t, response)
		target, _ := url.Parse(fmt.Sprint(result["authorization_url"]))
		started := startedRedirect{state: target.Query().Get("state"), nonce: target.Query().Get("nonce"), cookie: response.cookies[0]}
		limited := f.callbackRequest(started.callbackQuery(), []*http.Cookie{started.cookie}, nil)
		limited.remote = "192.0.2.1:1234"
		garbage := f.callbackRequest("state=unknown", nil, nil)
		garbage.remote = limited.remote
		for range 20 {
			assertUnmatched(t, f, f.request(garbage), 0)
		}
		for range 2 {
			response := f.request(limited)
			assertCallbackPage(t, response, 429, "/")
			if len(response.header.Values("Set-Cookie")) != 0 {
				t.Fatal("rate-limited callback changed cookies")
			}
		}
		other := limited
		other.remote = "192.0.2.2:1234"
		f.issue(f.tokenClaims(started, "operator"))
		assertSignedIn(t, f.request(other), started, "/")
		f.offset.Add(int64(time.Minute))
		assertUnmatched(t, f, f.request(garbage), 1)
	})
	t.Run("forwarded", func(t *testing.T) {
		loopback := netip.MustParsePrefix("127.0.0.1/32")
		for _, trusted := range []bool{false, true} {
			t.Run(fmt.Sprintf("trusted=%t", trusted), func(t *testing.T) {
				f := newRedirectFixture(t, redirectOptions{})
				if trusted {
					f.options.TrustedProxies = []netip.Prefix{loopback}
					f.use(f.options, false)
				}
				request := f.callbackRequest("state=unknown", nil, nil)
				request.remote = "127.0.0.1:1234"
				for index := range 21 {
					request.headers = http.Header{"X-Forwarded-For": {fmt.Sprintf("198.51.100.%d", index+1)}}
					response := f.request(request)
					if index == 20 && !trusted {
						assertCallbackPage(t, response, 429, "/")
					} else {
						assertUnmatched(t, f, response, 0)
					}
				}
				if !trusted {
					return
				}
				request.headers = http.Header{"X-Forwarded-For": {"198.51.100.7"}}
				for range 19 {
					assertUnmatched(t, f, f.request(request), 0)
				}
				for _, chain := range [][]string{{"198.51.100.7"}, {"203.0.113.1, 198.51.100.7"}, {"203.0.113.2", "198.51.100.7, 127.0.0.1"}} {
					request.headers = http.Header{"X-Forwarded-For": chain}
					assertCallbackPage(t, f.request(request), 429, "/")
				}
				request.headers = http.Header{"X-Forwarded-For": {"198.51.100.7, 198.51.100.99"}}
				assertUnmatched(t, f, f.request(request), 0)
			})
		}
	})
}

func TestBoardRedirectCallbackContract(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%t", hosted), func(t *testing.T) {
			f := newRedirectFixture(t, redirectOptions{hosted: hosted, auto: true})
			prior, _ := f.redirectSignIn("operator")
			tokens := f.tokens.Load()
			started := f.beginRedirect(`{"return_to":"/items/I1"}`, prior)
			for _, query := range []string{"", "code=example-code", "state=unknown&code=example-code",
				"state=" + started.state + "&state=" + started.state + "&code=example-code", "state=" + started.state + "x&code=example-code",
				"state=" + started.state + "&code=example-code&bad=%zz"} {
				assertUnmatched(t, f, f.callback(query, started.cookie), tokens)
			}
			assertUnmatched(t, f, f.callback(started.callbackQuery()), tokens)
			assertUnmatched(t, f, f.callback(started.callbackQuery(), &http.Cookie{Name: started.cookie.Name, Value: "not-the-secret"}), tokens)
			assertUnmatched(t, f, f.callback(started.callbackQuery(), &http.Cookie{Name: started.cookie.Name + "x", Value: started.cookie.Value}), tokens)
			f.assertSession(prior, "operator")
			form := f.issue(f.tokenClaims(started, "operator"))
			signed := f.callback(started.callbackQuery("iss", f.issuer.URL), started.cookie)
			assertSignedIn(t, signed, started, "/items/I1")
			want := url.Values{"grant_type": {"authorization_code"}, "code": {"example-code"}, "redirect_uri": {f.origin + sessionCallback},
				"client_id": {boardClient}, "code_verifier": {form.Get("code_verifier")}}
			if fmt.Sprint(*form) != fmt.Sprint(want) || oidc.PKCEChallenge(form.Get("code_verifier")) != started.challenge {
				t.Fatalf("token request %v, want %v with matching PKCE", *form, want)
			}
			if status, _ := f.whoami(prior); status != 401 {
				t.Fatalf("start-time session was not replaced: %d", status)
			}
			current := signed.cookies[1]
			f.assertSession(current, "operator")
			tokens = f.tokens.Load()
			assertUnmatched(t, f, f.callback(started.callbackQuery(), started.cookie), tokens)

			for _, test := range []struct {
				name, extra string
				status      int
			}{
				{"issuer mismatch", "iss=https%3A%2F%2Felsewhere.example.com", 400},
				{"empty issuer", "iss=", 400},
				{"duplicate issuer", "iss=" + url.QueryEscape(f.issuer.URL) + "&iss=" + url.QueryEscape(f.issuer.URL), 400},
				{"duplicate code", "code=other", 400},
				{"login required", "error=login_required&error_description=%3Cscript%3Eexample-secret", 400},
				{"no code", "", 400},
			} {
				for _, silent := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s silent=%t", test.name, silent), func(t *testing.T) {
						f.nextWindow()
						body := `{"return_to":"/items/I1?view=\"<x>\""}`
						if silent {
							body = `{"return_to":"/items/I1?view=\"<x>\"","silent":true}`
						}
						flowStart := f.beginRedirect(body, current)
						query := "state=" + flowStart.state
						if test.name != "no code" {
							query += "&code=example-code"
						}
						if test.extra != "" {
							query += "&" + test.extra
						}
						response := f.callback(query, flowStart.cookie)
						if silent {
							if response.status != http.StatusSeeOther || response.header.Get("Location") != flowStart.returnTo || len(response.cookies) != 1 {
								t.Fatalf("silent refusal: %d %q", response.status, response.header.Get("Location"))
							}
							assertCallbackHeaders(t, response)
						} else {
							assertCallbackPage(t, response, test.status, flowStart.returnTo)
							if len(response.cookies) != 1 || strings.Contains(string(response.data), "example-secret") || strings.Contains(string(response.data), "<script") {
								t.Fatalf("refusal page leaked or set cookies: %s", response.data)
							}
						}
						assertExpiredCookie(t, response, flowStart.cookie.Name)
						if f.tokens.Load() != tokens {
							t.Fatal("protocol refusal contacted the token endpoint")
						}
						assertUnmatched(t, f, f.callback(flowStart.callbackQuery(), flowStart.cookie), tokens)
						f.assertSession(current, "operator")
					})
				}
			}

			t.Run("PKCE mismatch", func(t *testing.T) {
				f.nextWindow()
				flowStart := f.beginRedirect("", current)
				code := func(url.Values) map[string]any {
					return map[string]any{"error": "invalid_grant", "error_description": "example-secret verifier mismatch"}
				}
				f.code.Store(&code)
				response := f.callback(flowStart.callbackQuery(), flowStart.cookie)
				assertCallbackPage(t, response, 502, "/")
				assertExpiredCookie(t, response, flowStart.cookie.Name)
				if strings.Contains(string(response.data), "example-secret") || len(response.cookies) != 1 {
					t.Fatalf("PKCE refusal leaked or set cookies: %s", response.data)
				}
				f.assertSession(current, "operator")
			})
			t.Run("concurrent", func(t *testing.T) {
				f.nextWindow()
				flowStart := f.beginRedirect("")
				f.issue(f.tokenClaims(flowStart, "operator"))
				before := f.tokens.Load()
				var wait sync.WaitGroup
				responses := make([]boardResponse, 2)
				for index := range responses {
					wait.Add(1)
					go func() {
						defer wait.Done()
						responses[index] = f.callback(flowStart.callbackQuery(), flowStart.cookie)
					}()
				}
				wait.Wait()
				signedIn := 0
				for _, response := range responses {
					if len(response.cookies) == 2 {
						signedIn++
					} else if response.status != http.StatusSeeOther || response.header.Get("Location") != "/" || len(response.cookies) != 0 {
						t.Fatalf("losing concurrent callback: %d %v", response.status, response.header)
					}
				}
				if signedIn != 1 || f.tokens.Load() != before+1 {
					t.Fatalf("%d concurrent callbacks signed in with %d token calls", signedIn, f.tokens.Load()-before)
				}
			})
		})
	}
}

func TestBoardRedirectTokens(t *testing.T) {
	type tokenCase struct {
		name   string
		change func(*redirectTokens, *boardFixture)
		ok     map[string]bool
	}
	both, idOnly, accessOnly := map[string]bool{"id_token": true, "access_token": true}, map[string]bool{"id_token": true}, map[string]bool{"access_token": true}
	cases := []tokenCase{
		{"valid", func(*redirectTokens, *boardFixture) {}, both},
		{"valid with at_hash", func(r *redirectTokens, _ *boardFixture) { r.atHash = true }, both},
		{"missing id_token", func(r *redirectTokens, _ *boardFixture) { r.omitID = true }, nil},
		{"subject mismatch", func(r *redirectTokens, _ *boardFixture) { r.access["sub"] = "other-sub" }, idOnly},
		{"issuer mismatch", func(r *redirectTokens, _ *boardFixture) { r.access["iss"] = "https://issuer.example.com" }, idOnly},
		{"access token for board client", func(r *redirectTokens, _ *boardFixture) { r.access["aud"] = []string{"metronome", boardClient} }, idOnly},
		{"access token wrong audience", func(r *redirectTokens, _ *boardFixture) { r.access["aud"] = "elsewhere" }, idOnly},
		{"opaque access token", func(r *redirectTokens, _ *boardFixture) { r.rawAccess = "opaque-access-token" }, idOnly},
		{"email verified only in access token", func(r *redirectTokens, _ *boardFixture) { delete(r.id, "email_verified") }, accessOnly},
		{"email verified only in ID token", func(r *redirectTokens, _ *boardFixture) { delete(r.access, "email_verified") }, idOnly},
		{"actor missing from ID token", func(r *redirectTokens, _ *boardFixture) { delete(r.id, "preferred_username") }, accessOnly},
		{"actor missing from access token", func(r *redirectTokens, _ *boardFixture) { delete(r.access, "preferred_username") }, idOnly},
		{"actor domain mismatch in ID token", func(r *redirectTokens, _ *boardFixture) { r.id["preferred_username"] = "operator@elsewhere.example" }, accessOnly},
		{"actor domain mismatch in access token", func(r *redirectTokens, _ *boardFixture) {
			r.access["preferred_username"] = "operator@elsewhere.example"
		}, idOnly},
		{"at_hash mismatch", func(r *redirectTokens, _ *boardFixture) { r.id["at_hash"] = atHashOf("other") }, nil},
		{"wrong azp", func(r *redirectTokens, _ *boardFixture) { r.id["azp"] = "other" }, nil},
		{"empty azp", func(r *redirectTokens, _ *boardFixture) { r.id["azp"] = "" }, nil},
		{"non-string azp", func(r *redirectTokens, _ *boardFixture) { r.id["azp"] = 1 }, nil},
		{"multiple audiences without azp", func(r *redirectTokens, _ *boardFixture) { r.id["aud"] = []string{boardClient, "other"} }, nil},
		{"ID token for API audience", func(r *redirectTokens, _ *boardFixture) { r.id["aud"] = "metronome" }, nil},
		{"wrong ID issuer", func(r *redirectTokens, _ *boardFixture) { r.id["iss"] = "https://issuer.example.com" }, nil},
		{"expired ID token", func(r *redirectTokens, f *boardFixture) { r.id["exp"] = f.now().Add(-2 * time.Minute).Unix() }, nil},
		{"alg none", func(r *redirectTokens, _ *boardFixture) { r.idAlg = "none" }, nil},
		{"alg HS256", func(r *redirectTokens, _ *boardFixture) { r.idAlg = "HS256" }, nil},
		{"wrong nonce", func(r *redirectTokens, _ *boardFixture) { r.id["nonce"] = "other" }, nil},
		{"empty nonce", func(r *redirectTokens, _ *boardFixture) { r.id["nonce"] = "" }, nil},
	}
	for _, mode := range []string{"id_token", "access_token"} {
		t.Run(mode, func(t *testing.T) {
			f := newRedirectFixture(t, redirectOptions{cliToken: mode, auto: true})
			prior, _ := f.redirectSignIn("operator")
			for _, test := range cases {
				for _, silent := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s silent=%t", test.name, silent), func(t *testing.T) {
						f.nextWindow()
						body := `{"return_to":"/items/I1"}`
						if silent {
							body = `{"return_to":"/items/I1","silent":true}`
						}
						started := f.beginRedirect(body)
						tokens := f.tokenClaims(started, "operator")
						test.change(&tokens, f)
						f.issue(tokens)
						response := f.callback(started.callbackQuery(), started.cookie)
						if test.ok[mode] {
							assertSignedIn(t, response, started, "/items/I1")
							f.assertSession(response.cookies[1], "operator")
							t.Run("sign out keeps the actor under its session cap so prior stays installed", func(t *testing.T) {
								f.request(f.marked(sessionSignOut, response.cookies[1])).check(t, 200, "-"+sessionCookie)
							})
							return
						}
						if silent {
							if response.status != http.StatusSeeOther || response.header.Get("Location") != "/items/I1" || len(response.cookies) != 1 {
								t.Fatalf("silent refusal: %d %q", response.status, response.header.Get("Location"))
							}
						} else {
							assertCallbackPage(t, response, http.StatusForbidden, "/items/I1")
							if len(response.cookies) != 1 {
								t.Fatal("refusal set a session cookie")
							}
						}
						assertExpiredCookie(t, response, started.cookie.Name)
						f.assertSession(prior, "operator")
					})
				}
			}
			t.Run("earlier expiry", func(t *testing.T) {
				for _, idFirst := range []bool{true, false} {
					f.nextWindow()
					started := f.beginRedirect("")
					tokens := f.tokenClaims(started, "operator")
					early, late := f.now().Add(10*time.Minute), f.now().Add(20*time.Minute)
					if idFirst {
						tokens.id["exp"], tokens.access["exp"] = early.Unix(), late.Unix()
					} else {
						tokens.id["exp"], tokens.access["exp"] = late.Unix(), early.Unix()
					}
					f.issue(tokens)
					response := f.callback(started.callbackQuery(), started.cookie)
					assertSignedIn(t, response, started, "/")
					id := f.assertSession(response.cookies[1], "operator")
					want := early
					if mode == "id_token" && !idFirst {
						want = late
					}
					if !id.SessionExpires.Equal(want) {
						t.Fatalf("idFirst=%t: session expires %v, want %v", idFirst, id.SessionExpires, want)
					}
				}
			})
		})
	}
}

func TestBoardRedirectSkewExpiry(t *testing.T) {
	for _, mode := range []string{"id_token", "access_token"} {
		for _, silent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s silent=%t", mode, silent), func(t *testing.T) {
				f := newRedirectFixture(t, redirectOptions{cliToken: mode, auto: true})
				prior, _ := f.redirectSignIn("operator")
				oldest := &http.Cookie{Name: sessionCookie, Value: "oldest-session"}
				api.FillBoardSessions(f.backend.Load(), oldest.Value, oidc.Identity{Actor: "operator", Issuer: f.issuer.URL, Subject: "operator-sub"}, f.now().Add(time.Minute))
				body := `{"return_to":"/items/I1"}`
				if silent {
					body = `{"return_to":"/items/I1","silent":true}`
				}
				started := f.beginRedirect(body, prior)
				tokens := f.tokenClaims(started, "operator")
				expired := f.now().Add(-30 * time.Second).Unix()
				if mode == "id_token" {
					tokens.id["exp"] = expired
				} else {
					tokens.access["exp"] = expired
				}
				f.issue(tokens)
				response := f.callback(started.callbackQuery(), started.cookie)
				if silent {
					if response.status != http.StatusSeeOther || response.header.Get("Location") != "/items/I1" {
						t.Fatalf("silent skew refusal: %d %q", response.status, response.header.Get("Location"))
					}
				} else {
					assertCallbackPage(t, response, http.StatusForbidden, "/items/I1")
				}
				if len(response.cookies) != 1 {
					t.Fatalf("skew-expired callback set %d cookies", len(response.cookies))
				}
				assertExpiredCookie(t, response, started.cookie.Name)
				f.assertSession(prior, "operator")
				f.assertSession(oldest, "operator")
				if mode == "access_token" {
					started := f.beginRedirect("")
					tokens := f.tokenClaims(started, "operator")
					tokens.id["exp"] = expired
					f.issue(tokens)
					response := f.callback(started.callbackQuery(), started.cookie)
					assertCallbackPage(t, response, http.StatusForbidden, "/")
					f.assertSession(oldest, "operator")
				}
			})
		}
	}
}

func TestBoardRedirectEligibility(t *testing.T) {
	f := newRedirectFixture(t, redirectOptions{auto: true})
	prior, _ := f.redirectSignIn("operator")
	operator := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": f.issuer.URL, "aud": "metronome", "sub": "operator-sub",
		"preferred_username": "operator@example.com", "email_verified": true, "exp": f.now().Add(time.Hour).Unix()})
	f.request(boardRequest{method: "POST", path: "/v1/workstreams/default/members/add", authorization: "Bearer " + operator, body: `{"actor":"member"}`}).check(t, 200)
	for _, actor := range []string{"pat", "member"} {
		for _, silent := range []bool{false, true} {
			body := `{"return_to":"/items/I1"}`
			if silent {
				body = `{"return_to":"/items/I1","silent":true}`
			}
			started := f.beginRedirect(body, prior)
			f.issue(f.tokenClaims(started, actor))
			response := f.callback(started.callbackQuery(), started.cookie)
			if silent {
				if response.status != http.StatusSeeOther || response.header.Get("Location") != "/items/I1" {
					t.Fatalf("silent ineligible: %d", response.status)
				}
			} else {
				assertCallbackPage(t, response, http.StatusForbidden, "/items/I1")
			}
			if len(response.cookies) != 1 {
				t.Fatal("ineligible callback set a session cookie")
			}
			assertExpiredCookie(t, response, started.cookie.Name)
			f.assertSession(prior, "operator")
		}
	}
	started := f.beginRedirect("", prior)
	tokens := f.tokenClaims(started, "operator")
	tokens.id["email_verified"] = false
	f.issue(tokens)
	assertCallbackPage(t, f.callback(started.callbackQuery(), started.cookie), http.StatusForbidden, "/")
	f.assertSession(prior, "operator")
	if bearer := f.request(boardRequest{method: "GET", path: "/v1/whoami", authorization: "Bearer " + oidctest.Sign(t, "RS256", "first", tokens.id)}); bearer.status != 401 {
		t.Fatalf("board ID token accepted as an API bearer: %d", bearer.status)
	}
}

func TestBoardRedirectIDPHint(t *testing.T) {
	for _, param := range []string{"", "domain_hint", "kc_idp_hint"} {
		for _, silent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/silent=%t", param, silent), func(t *testing.T) {
				f := newRedirectFixture(t, redirectOptions{auto: true})
				if param != "" {
					f.options.Config.IDPHint = "example"
					f.options.Config.IDPHintParam = param
				}
				f.use(f.options, false)
				body := `{}`
				if silent {
					body = `{"silent":true}`
				}
				started := f.beginRedirect(body)
				if param != "" && started.query.Get(param) != "example" {
					t.Fatal("board hint not forwarded")
				}
				if param == "" && (started.query.Has("kc_idp_hint") || started.query.Has("domain_hint")) {
					t.Fatal("unexpected board hint")
				}
			})
		}
	}
}
