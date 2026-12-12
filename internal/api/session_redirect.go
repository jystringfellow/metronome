package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

const (
	callbackPath         = "/v1/session/callback"
	redirectStartBody    = 4 << 10
	returnPathLimit      = 2 << 10
	silentSignInLifetime = time.Minute
	callbackPerMinute    = 20
	callbackClientLimit  = 4096
	callbackExchangeTime = 10 * time.Second

	callbackStarting     = "Metronome is starting. Try signing in again in a moment."
	callbackMethod       = "Sign-in callbacks must use GET."
	callbackHeader       = "Sign-in callbacks cannot include Authorization."
	callbackRateLimited  = "Too many sign-in attempts. Wait a minute and try again."
	callbackNotDone      = "Sign-in was not completed."
	callbackInvalid      = "The sign-in response was not valid."
	callbackRefused      = "This sign-in could not be accepted."
	callbackIneligible   = "This sign-in is not an operator or workstream owner."
	callbackExpired      = "This sign-in has already expired. Try again."
	callbackUnavailable  = "The identity provider is unavailable. Try again later."
	callbackIssuerError  = "The identity provider could not complete sign-in."
	callbackSessionsDown = "Board sessions are unavailable. Try signing in again in a moment."
)

// redirectFlow is the state of one authorization code sign-in between start and callback.
type redirectFlow struct {
	stateHash     [sha256.Size]byte
	cookieName    string
	cookieHash    [sha256.Size]byte
	nonce         string
	verifier      string
	returnTo      string
	silent        bool
	tokenEndpoint string
	replace       [][sha256.Size]byte
}

type callbackWindow struct {
	start time.Time
	count int
}

func (s *Service) redirectMode() bool {
	return s.auth.Config.BrowserSessions && s.auth.BoardClientID != ""
}

func isCallback(r *http.Request) bool {
	return r.URL.RawPath == "" && r.URL.Path == callbackPath
}

func randomText(size int) string {
	raw := make([]byte, size)
	rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (s *Service) redirectCookiePrefix() string {
	prefix := "metronome-redirect-"
	if strings.HasPrefix(s.auth.BoardOrigin, "https://") {
		prefix = "__Host-" + prefix
	}
	return prefix
}

// redirectCookie sets a per-flow pending cookie. It is SameSite=Lax so the issuer's top-level redirect
// back to the callback carries it; maxAge < 0 expires it.
func redirectCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, MaxAge: maxAge,
		SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(name, "__Host-")})
}

// validBoardReturnPath accepts only same-origin absolute paths, so a callback can never redirect elsewhere.
func validBoardReturnPath(path string) bool {
	if path == "" || len(path) > returnPathLimit || path[0] != '/' || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\\#") {
		return false
	}
	for index := range len(path) {
		if path[index] <= 0x20 || path[index] >= 0x7f {
			return false
		}
	}
	u, err := url.Parse(path)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return false
	}
	return strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//") && !strings.ContainsRune(u.Path, '\\')
}

func writeCallbackPage(w http.ResponseWriter, status int, message, link string) {
	if !validBoardReturnPath(link) {
		link = "/"
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	// The page declares the board's public favicon and allows same-origin images, so a browser loads that icon
	// instead of asking for the default /favicon.ico.
	h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Metronome sign-in</title>`+
		`<link rel="icon" href="/favicon.svg" type="image/svg+xml"></head><body><p>`+
		html.EscapeString(message)+`</p><p><a href="`+html.EscapeString(link)+`">Return to the board</a></p></body></html>`)
}

func badStart(w http.ResponseWriter, message string) {
	writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: message})
}

func (s *Service) startRedirect(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, redirectStartBody))
	if err != nil {
		badStart(w, "sign-in request body is too large or unreadable")
		return
	}
	returnTo, silent := "/", false
	if len(bytes.TrimSpace(body)) != 0 {
		var request struct {
			ReturnTo json.RawMessage `json:"return_to"`
			Silent   json.RawMessage `json:"silent"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		valid := bytes.TrimSpace(body)[0] == '{' && decoder.Decode(&request) == nil && decoder.Decode(&struct{}{}) == io.EOF
		for _, field := range []struct {
			raw json.RawMessage
			out any
		}{{request.ReturnTo, &returnTo}, {request.Silent, &silent}} {
			if valid && field.raw != nil {
				valid = !bytes.Equal(field.raw, []byte("null")) && json.Unmarshal(field.raw, field.out) == nil
			}
		}
		if !valid {
			badStart(w, `sign-in request must be a JSON object with only "return_to" and "silent"`)
			return
		}
	}
	if silent && !s.auth.BoardAutoSignIn {
		badStart(w, "silent sign-in is not enabled")
		return
	}
	if !validBoardReturnPath(returnTo) {
		badStart(w, "return_to must be a same-origin path")
		return
	}
	lifetime := s.auth.BoardSignInTimeout
	if silent {
		lifetime = silentSignInLifetime
	}
	parent := s.auth.Context
	if parent == nil {
		parent = context.Background()
	}
	client := s.signInClient(r)
	state, secret := randomText(32), randomText(32)
	cookieName := s.redirectCookiePrefix() + randomText(16)
	redirect := &redirectFlow{
		stateHash: boardID(state), cookieName: cookieName, cookieHash: boardID(secret), nonce: randomText(32),
		verifier: oidc.NewPKCEVerifier(), returnTo: returnTo, silent: silent,
	}
	for _, cookie := range r.Cookies() {
		if cookie.Name == s.boardCookieName(false) {
			redirect.replace = append(redirect.replace, boardID(cookie.Value))
		}
	}

	s.mu.Lock()
	now := s.boardNow()
	for key, pending := range s.pending {
		if !now.Before(pending.due()) {
			s.removePending(key, pending)
		}
	}
	var replaced []string
	if !silent {
		for _, cookie := range r.Cookies() {
			if !strings.HasPrefix(cookie.Name, s.redirectCookiePrefix()) {
				continue
			}
			hash := boardID(cookie.Value)
			for key, pending := range s.pending {
				if flow := pending.redirect; flow != nil && !flow.silent && flow.cookieName == cookie.Name &&
					subtle.ConstantTimeCompare(hash[:], flow.cookieHash[:]) == 1 {
					s.removePending(key, pending)
					replaced = append(replaced, cookie.Name)
				}
			}
		}
	}
	expireReplaced := func() {
		for _, name := range replaced {
			redirectCookie(w, name, "", -1)
		}
	}
	clientCount := 0
	for _, pending := range s.pending {
		if pending.client == client {
			clientCount++
		}
	}
	if len(s.pending) >= pendingLimit || clientCount >= pendingPerClient {
		s.mu.Unlock()
		expireReplaced()
		writeJSON(w, http.StatusTooManyRequests, flow.Error{Code: "rate_limited", Message: "too many sign-ins in progress"})
		return
	}
	key := redirect.stateHash
	pending := &pendingFlow{client: client, hard: now.Add(lifetime), lastSeen: now, cancel: func() {},
		stop: make(chan struct{}), poke: make(chan struct{}, 1), redirect: redirect}
	if s.pending == nil {
		s.pending = make(map[[sha256.Size]byte]*pendingFlow)
	}
	s.pending[key] = pending
	s.mu.Unlock()
	go s.watchPending(parent, key, pending)
	expireReplaced()
	abandon := func(err error) {
		s.mu.Lock()
		s.removePending(key, pending)
		s.mu.Unlock()
		if errors.Is(err, oidc.ErrUnavailable) {
			writeError(w, &flow.Error{Code: "unavailable", Message: "issuer unavailable"})
			return
		}
		writeJSON(w, http.StatusBadGateway, flow.Error{Code: "issuer_error", Message: "could not start sign-in"})
	}

	ctx, cancel := context.WithTimeout(parent, callbackExchangeTime)
	detach := context.AfterFunc(r.Context(), cancel)
	discovery, err := oidc.Discover(ctx, s.auth.Config.Issuer)
	detach()
	cancel()
	if err != nil {
		abandon(err)
		return
	}
	if !oidc.SecureURL(discovery.Token) {
		abandon(errors.New("issuer does not advertise a token endpoint"))
		return
	}
	target, err := oidc.AuthorizeURL(discovery, oidc.AuthorizeRequest{
		ClientID: s.auth.BoardClientID, RedirectURI: s.auth.BoardOrigin + callbackPath, State: state, Nonce: redirect.nonce,
		IDPHint: s.auth.Config.IDPHint, IDPHintParam: s.auth.Config.IDPHintParam,
		Challenge: oidc.PKCEChallenge(redirect.verifier), Scopes: s.auth.Config.Scopes, Silent: silent, AllowOfflineAccess: s.auth.BoardDurableSessions,
	})
	if err != nil {
		abandon(err)
		return
	}
	s.mu.Lock()
	now = s.boardNow()
	live := s.pending[key] == pending && now.Before(pending.hard) && r.Context().Err() == nil
	if live {
		redirect.tokenEndpoint = discovery.Token
	} else {
		s.removePending(key, pending)
	}
	s.mu.Unlock()
	if !live {
		writeJSON(w, http.StatusBadGateway, flow.Error{Code: "issuer_error", Message: "could not start sign-in"})
		return
	}
	redirectCookie(w, cookieName, secret, int(lifetime/time.Second))
	writeJSON(w, http.StatusOK, map[string]any{"authorization_url": target, "expires_in": int64(lifetime / time.Second)})
}

// callbackAllowed counts a callback against its client's fixed one-minute window. It refuses when the
// client is over its limit, or when the table is full of live windows.
func (s *Service) callbackAllowed(client netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.boardNow()
	if s.callbacks == nil {
		s.callbacks = make(map[netip.Addr]callbackWindow)
	}
	window, ok := s.callbacks[client]
	if !ok || now.Sub(window.start) >= time.Minute || now.Before(window.start) {
		if !ok && len(s.callbacks) >= callbackClientLimit {
			for key, current := range s.callbacks {
				if now.Sub(current.start) >= time.Minute || now.Before(current.start) {
					delete(s.callbacks, key)
				}
			}
			if len(s.callbacks) >= callbackClientLimit {
				return false
			}
		}
		window = callbackWindow{start: now}
	}
	if window.count >= callbackPerMinute {
		return false
	}
	window.count++
	s.callbacks[client] = window
	return true
}

func (s *Service) callback(w http.ResponseWriter, r *http.Request, eng *flow.Engine) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch {
	case eng == nil:
		w.Header().Set("Retry-After", "1")
		writeCallbackPage(w, http.StatusServiceUnavailable, callbackStarting, "/")
		return
	case r.Method != http.MethodGet:
		w.Header().Set("Allow", http.MethodGet)
		writeCallbackPage(w, http.StatusMethodNotAllowed, callbackMethod, "/")
		return
	case len(r.Header.Values("Authorization")) != 0:
		writeCallbackPage(w, http.StatusBadRequest, callbackHeader, "/")
		return
	case !s.callbackAllowed(s.signInClient(r)):
		writeCallbackPage(w, http.StatusTooManyRequests, callbackRateLimited, "/")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	redirect := s.claimRedirect(r, query, err == nil)
	if redirect == nil {
		seeOther(w, "/")
		return
	}
	redirectCookie(w, redirect.cookieName, "", -1)
	returnTo := redirect.returnTo
	if !validBoardReturnPath(returnTo) {
		returnTo = "/"
	}
	refuse := func(status int, message string) {
		if redirect.silent {
			seeOther(w, returnTo)
			return
		}
		writeCallbackPage(w, status, message, returnTo)
	}
	issuerRefusal := func(err error) {
		if errors.Is(err, oidc.ErrUnavailable) {
			refuse(http.StatusServiceUnavailable, callbackUnavailable)
		} else {
			refuse(http.StatusBadGateway, callbackIssuerError)
		}
	}
	switch {
	case len(query["code"]) > 1 || len(query["iss"]) > 1:
		refuse(http.StatusBadRequest, callbackInvalid)
		return
	case len(query["iss"]) == 1 && query.Get("iss") != s.auth.Config.Issuer:
		refuse(http.StatusBadRequest, callbackInvalid)
		return
	case len(query["error"]) != 0:
		refuse(http.StatusBadRequest, callbackNotDone)
		return
	case query.Get("code") == "":
		refuse(http.StatusBadRequest, callbackInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callbackExchangeTime)
	defer cancel()
	if s.auth.Context != nil {
		defer context.AfterFunc(s.auth.Context, cancel)()
	}
	tokens, err := oidc.ExchangeAuthCode(ctx, redirect.tokenEndpoint, s.auth.BoardClientID, query.Get("code"),
		s.auth.BoardOrigin+callbackPath, redirect.verifier)
	if err != nil {
		issuerRefusal(err)
		return
	}
	if tokens.ID == "" {
		refuse(http.StatusForbidden, callbackRefused)
		return
	}
	claims, err := s.auth.BoardIDVerifier.Verify(ctx, tokens.ID, redirect.nonce, tokens.Access)
	if err != nil {
		if errors.Is(err, oidc.ErrUnavailable) {
			issuerRefusal(err)
		} else {
			refuse(http.StatusForbidden, callbackRefused)
		}
		return
	}
	var session boardSession
	if s.auth.Config.CLIToken == "id_token" {
		identity, err := s.auth.BoardIDVerifier.Mapping.Identity(claims)
		if err != nil {
			refuse(http.StatusForbidden, callbackRefused)
			return
		}
		session = boardSession{Identity: identity, Expires: oidc.Expiry(tokens.ID).UTC()}
	} else {
		identity, err := s.auth.Authenticator.Authenticate(ctx, tokens.Access)
		if errors.Is(err, oidc.ErrUnavailable) {
			issuerRefusal(err)
			return
		}
		if err != nil || identity.Subject == "" || identity.Issuer != claims.Text("iss") || identity.Subject != claims.Text("sub") {
			refuse(http.StatusForbidden, callbackRefused)
			return
		}
		expires := oidc.Expiry(tokens.Access)
		if id := oidc.Expiry(tokens.ID); id.Before(expires) {
			expires = id
		}
		session = boardSession{Identity: identity, Expires: expires.UTC()}
	}
	tokenExpires := session.Expires
	if !s.boardNow().Before(tokenExpires) {
		refuse(http.StatusForbidden, callbackExpired)
		return
	}
	if !s.boardEligible(eng, session.Actor) {
		refuse(http.StatusForbidden, callbackIneligible)
		return
	}
	id, _, err := s.installSession(r, redirect.replace, session.Identity, tokenExpires, "redirect",
		refreshGrant{token: tokens.Refresh, endpoint: redirect.tokenEndpoint}, eng)
	if errors.Is(err, errSessionCapacity) {
		refuse(http.StatusTooManyRequests, "Board session capacity is reserved for workstream role holders. Try again later.")
		return
	}
	if errors.Is(err, errSessionExpired) {
		refuse(http.StatusForbidden, callbackExpired)
		return
	}
	if err != nil {
		writeCallbackPage(w, http.StatusServiceUnavailable, callbackSessionsDown, returnTo)
		return
	}
	s.boardCookie(w, false, id)
	seeOther(w, returnTo)
}

// seeOther redirects to a validated same-origin path exactly as given.
func seeOther(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

// claimRedirect matches the callback's state and pending cookie against a live redirect flow in constant
// time and, on a match, removes the flow so it can be used only once. A miss changes nothing.
func (s *Service) claimRedirect(r *http.Request, query url.Values, parsed bool) *redirectFlow {
	states := query["state"]
	if !parsed || len(states) != 1 || len(states[0]) != 43 {
		return nil
	}
	key := boardID(states[0])
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.pending[key]
	if pending == nil || pending.redirect == nil || !s.boardNow().Before(pending.due()) {
		return nil
	}
	redirect := pending.redirect
	matched := subtle.ConstantTimeCompare(key[:], redirect.stateHash[:])
	cookie := 0
	for _, candidate := range r.Cookies() {
		if candidate.Name == redirect.cookieName {
			hash := boardID(candidate.Value)
			cookie |= subtle.ConstantTimeCompare(hash[:], redirect.cookieHash[:])
		}
	}
	if matched&cookie != 1 {
		return nil
	}
	s.removePending(key, pending)
	return redirect
}
