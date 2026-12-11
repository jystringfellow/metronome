package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

const (
	pendingLimit     = 64
	pendingPerClient = 4
	sessionLimit     = 1024
	sessionsPerActor = 16
)

type boardSessionKey struct{}
type boardInstanceKey struct{}

type boardSession struct {
	oidc.Identity
	Expires time.Time
}

type pendingFlow struct {
	client   netip.Addr
	hard     time.Time
	issuer   time.Time
	lastSeen time.Time
	interval time.Duration
	cancel   context.CancelFunc
	stop     chan struct{}
	poke     chan struct{}
	done     bool
	claimed  bool
	session  boardSession
	grant    refreshGrant
	redirect *redirectFlow
}

func (p *pendingFlow) due() time.Time {
	if p.redirect != nil {
		return p.hard
	}
	due := p.lastSeen.Add(max(time.Minute, 3*p.interval))
	if p.hard.Before(due) {
		due = p.hard
	}
	if !p.issuer.IsZero() && p.issuer.Before(due) {
		due = p.issuer
	}
	return due
}

func (p *pendingFlow) rearmOnChange(previous time.Time) {
	if p.due().Equal(previous) {
		return
	}
	select {
	case p.poke <- struct{}{}:
	default:
	}
}

func (s *Service) removePending(key [sha256.Size]byte, pending *pendingFlow) {
	if s.pending[key] == pending {
		delete(s.pending, key)
		pending.cancel()
		close(pending.stop)
	}
}

func (s *Service) watchPending(parent context.Context, key [sha256.Size]byte, pending *pendingFlow) {
	for {
		s.mu.Lock()
		if s.pending[key] != pending {
			s.mu.Unlock()
			return
		}
		select {
		case <-pending.poke:
		default:
		}
		remaining := pending.due().Sub(s.boardNow())
		if remaining <= 0 || parent.Err() != nil {
			s.removePending(key, pending)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		var timer *time.Timer
		var alarm <-chan time.Time
		if s.auth.After != nil {
			alarm = s.auth.After(remaining)
		} else {
			timer = time.NewTimer(remaining)
			alarm = timer.C
		}
		select {
		case <-alarm:
		case <-pending.poke:
		case <-pending.stop:
		case <-parent.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (s *Service) signInClient(r *http.Request) netip.Addr {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	peer := remote.Addr().WithZone("").Unmap()
	trusted := func(addr netip.Addr) bool {
		for _, prefix := range s.auth.TrustedProxies {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}
	if trusted(peer) {
		lines := r.Header.Values("X-Forwarded-For")
		for line := len(lines) - 1; line >= 0; line-- {
			hops := strings.Split(lines[line], ",")
			for hop := len(hops) - 1; hop >= 0; hop-- {
				addr, err := netip.ParseAddr(strings.TrimSpace(hops[hop]))
				if err != nil {
					return peer
				}
				addr = addr.WithZone("").Unmap()
				if !trusted(addr) {
					return addr
				}
			}
		}
	}
	return peer
}

type boardSessions struct {
	installMu sync.Mutex
	mu        sync.Mutex
	pending   map[[sha256.Size]byte]*pendingFlow
	sessions  map[[sha256.Size]byte]boardSession
	callbacks map[netip.Addr]callbackWindow
	durable   *durableBoardSessions
	refreshes refreshTracker
}

func newBoardID() string {
	var raw [32]byte
	rand.Read(raw[:])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func boardID(value string) [sha256.Size]byte { return sha256.Sum256([]byte(value)) }

func (s *Service) boardNow() time.Time {
	if s.auth.Now != nil {
		return s.auth.Now()
	}
	return time.Now()
}

func (s *Service) boardOriginMatches(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	return len(origins) == 1 && origins[0] == s.auth.BoardOrigin
}

func (s *Service) boardCookieName(pending bool) string {
	name := "metronome-session"
	if pending {
		name = "metronome-pending"
	}
	if strings.HasPrefix(s.auth.BoardOrigin, "https://") {
		name = "__Host-" + name
	}
	return name
}

func (s *Service) boardCookie(w http.ResponseWriter, pending bool, value string) {
	name := s.boardCookieName(pending)
	cookie := http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: strings.HasPrefix(name, "__Host-")}
	if value == "" {
		cookie.MaxAge = -1
	}
	http.SetCookie(w, &cookie)
}

func signInRequired(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", bearerChallenge)
	writeError(w, &flow.Error{Code: flow.CodeUnauthenticated, Message: "sign-in required"})
}

func boardAction(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	if r.URL.Path == "/v1/workstreams" {
		return true
	}
	group, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	id, action, _ := strings.Cut(path, "/")
	if !strings.HasPrefix(r.URL.Path, "/v1/") || id == "" || id == "." || id == ".." {
		return false
	}
	switch group {
	case "workstreams":
		return action == "collaborators/add" || action == "collaborators/remove" || action == "owners/add" || action == "owners/remove" ||
			action == "access/request" || accessDecisionAction(action)
	case "criteria":
		return id == "revise" && action == "" && path == "revise"
	case "items":
		return action == "plan/approve" || action == "plan/send-back" || action == "assign" || action == "unassign"
	case "slices":
		return action == "auto-merge/veto"
	case "flags":
		return action == "resolve"
	case "proposals":
		return action == "confirm" || action == "decline"
	default:
		return false
	}
}

func boardRead(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	switch r.URL.Path {
	case "/v1/whoami", "/v1/board", "/v1/events", "/v1/workstreams", "/v1/team-notify/unroutable":
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/v1/workstreams/") {
		for _, suffix := range []string{"/access", "/people/suggestions"} {
			if name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/workstreams/"), suffix); ok {
				return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
			}
		}
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/proposals/")
	return ok && id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

func accessDecisionAction(action string) bool {
	parts := strings.Split(action, "/")
	return len(parts) == 3 && parts[0] == "access" && parts[1] != "" && parts[1] != "." && parts[1] != ".." &&
		(parts[2] == "approve" || parts[2] == "decline" || parts[2] == "withdraw")
}

func boardFingerprint(r *http.Request, req any) (string, error) {
	if approve, ok := req.(ApproveRequest); ok {
		revision, err := approve.effectiveRevision()
		if err != nil {
			return "", err
		}
		req = ApproveRequest{Tier: approve.Tier, Revision: revision, Decisions: approve.Decisions}
	}
	body, err := json.Marshal([]any{r.Pattern, r.PathValue("id"), r.PathValue("name"), req})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Service) authenticateBoard(w http.ResponseWriter, r *http.Request, eng *flow.Engine, write bool) *http.Request {
	if eng == nil {
		writeStarting(w)
		return nil
	}
	cookie, err := r.Cookie(s.boardCookieName(false))
	if err != nil {
		signInRequired(w)
		return nil
	}
	key := boardID(cookie.Value)
	session, found := s.lookupBoardSession(r.Context(), key)
	switch found {
	case sessionUnavailable, sessionRefreshUnavailable:
		boardSessionsUnavailable(w)
		return nil
	case sessionMissing:
		s.boardCookie(w, false, "")
		signInRequired(w)
		return nil
	}
	if !s.boardEligible(eng, session.Actor) {
		if s.forgetBoardSession(r.Context(), key) != nil {
			boardSessionsUnavailable(w)
			return nil
		}
		s.boardCookie(w, false, "")
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "sign-in is no longer an operator or workstream owner"})
		return nil
	}
	if write {
		for _, actor := range r.Header.Values(HeaderActor) {
			if actor != session.Actor {
				writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: HeaderActor + " does not match the signed-in actor"})
				return nil
			}
		}
	}
	if (write && !boardAction(r)) || (!write && !boardRead(r)) {
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "not available to board sessions"})
		return nil
	}
	ctx := context.WithValue(r.Context(), boardSessionKey{}, session)
	ctx = context.WithValue(ctx, boardInstanceKey{}, s.auth.Config.InstanceID)
	r = r.Clone(flow.WithAuth(ctx, session.Issuer, session.Subject))
	r.Header.Set(HeaderActor, session.Actor)
	return r
}

func (s *Service) sessionRoute(w http.ResponseWriter, r *http.Request, eng *flow.Engine, marked bool) {
	if eng == nil {
		writeStarting(w)
		return
	}
	if r.URL.RawPath == "" && (r.URL.Path == "/v1/session/callback" || s.redirectMode() && r.URL.Path == "/v1/session/poll") {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "not found"})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, flow.Error{Code: flow.CodeInvalid, Message: "session routes require POST"})
		return
	}
	if len(r.Header.Values("Authorization")) != 0 {
		writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "board requests cannot include Authorization"})
		return
	}
	if !marked || !s.boardOriginMatches(r) {
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "board origin and marker required"})
		return
	}
	if r.URL.RawPath == "" {
		switch r.URL.Path {
		case "/v1/session/start":
			if s.redirectMode() {
				s.startRedirect(w, r)
			} else {
				s.startSession(w, r)
			}
			return
		case "/v1/session/poll":
			s.pollSession(w, r, eng)
			return
		case "/v1/session/sign-out":
			if cookie, err := r.Cookie(s.boardCookieName(false)); err == nil {
				if s.forgetBoardSession(r.Context(), boardID(cookie.Value)) != nil {
					boardSessionsUnavailable(w)
					return
				}
			}
			s.boardCookie(w, false, "")
			writeJSON(w, http.StatusOK, map[string]bool{"signed_out": true})
			return
		}
	}
	writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "not found"})
}

func (s *Service) startSession(w http.ResponseWriter, r *http.Request) {
	client := s.signInClient(r)
	parent := s.auth.Context
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	now := s.boardNow()
	clientCount := 0
	for key, pending := range s.pending {
		if !now.Before(pending.due()) {
			s.removePending(key, pending)
		} else if pending.client == client {
			clientCount++
		}
	}
	if len(s.pending) >= pendingLimit || clientCount >= pendingPerClient {
		s.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, flow.Error{Code: "rate_limited", Message: "too many sign-ins in progress"})
		return
	}
	id := newBoardID()
	key := boardID(id)
	ctx, cancel := context.WithTimeout(parent, s.auth.BoardSignInTimeout)
	pending := &pendingFlow{
		client: client, hard: now.Add(s.auth.BoardSignInTimeout), lastSeen: now, interval: 5 * time.Second,
		cancel: cancel, stop: make(chan struct{}), poke: make(chan struct{}, 1),
	}
	if s.pending == nil {
		s.pending = make(map[[sha256.Size]byte]*pendingFlow)
	}
	s.pending[key] = pending
	s.mu.Unlock()
	go s.watchPending(parent, key, pending)
	abandon := func() {
		s.mu.Lock()
		s.removePending(key, pending)
		s.mu.Unlock()
	}
	workAllowed := func() bool {
		if s.pending[key] != pending {
			return false
		}
		if ctx.Err() != nil || !s.boardNow().Before(pending.due()) {
			s.removePending(key, pending)
			return false
		}
		return true
	}

	discoverCtx, cancelDiscovery := context.WithCancel(ctx)
	detach := context.AfterFunc(r.Context(), cancelDiscovery)
	discovery, err := oidc.Discover(discoverCtx, s.auth.Config.Issuer)
	detach()
	cancelDiscovery()
	if err != nil {
		abandon()
		issuerFailure(w, err)
		return
	}
	if r.Context().Err() != nil {
		abandon()
		issuerFailure(w, context.Canceled)
		return
	}
	type startResult struct {
		device oidc.Device
		err    error
	}
	started := make(chan startResult, 1)
	wait := s.auth.Wait
	if wait == nil {
		wait = waitForDevicePoll
	}
	recordWait := func(waitCtx context.Context, interval time.Duration) error {
		s.mu.Lock()
		allowed := workAllowed()
		if allowed && pending.interval != interval {
			oldDue := pending.due()
			pending.interval = interval
			pending.rearmOnChange(oldDue)
		}
		s.mu.Unlock()
		if !allowed {
			return context.Canceled
		}
		if err := wait(waitCtx, interval); err != nil {
			return err
		}
		s.mu.Lock()
		allowed = workAllowed()
		s.mu.Unlock()
		if !allowed {
			return context.Canceled
		}
		return nil
	}
	go func() {
		defer cancel()
		s.mu.Lock()
		allowed := workAllowed()
		s.mu.Unlock()
		if !allowed {
			started <- startResult{err: context.Canceled}
			return
		}
		shown := false
		tokens, err := oidc.DeviceFlow(ctx, discovery, s.auth.Config.ClientID, s.auth.Config.Scopes, func(device oidc.Device) {
			s.mu.Lock()
			if workAllowed() {
				shown = true
				oldDue := pending.due()
				pending.issuer = s.boardNow().Add(time.Duration(device.Expires) * time.Second)
				if device.Interval <= 0 {
					device.Interval = 5
				}
				pending.interval = time.Duration(device.Interval) * time.Second
				pending.rearmOnChange(oldDue)
				started <- startResult{device: device}
			}
			s.mu.Unlock()
		}, recordWait)
		if !shown {
			started <- startResult{err: err}
			return
		}
		var session boardSession
		var grant refreshGrant
		s.mu.Lock()
		allowed = workAllowed()
		s.mu.Unlock()
		if err == nil && allowed {
			raw := tokens.Selected(s.auth.Config.CLIToken)
			if identity, err := s.auth.Authenticator.Authenticate(ctx, raw); err == nil {
				session = boardSession{Identity: identity, Expires: oidc.Expiry(raw).UTC()}
				grant = refreshGrant{token: tokens.Refresh, endpoint: discovery.Token}
			}
		}
		s.mu.Lock()
		if workAllowed() {
			pending.session, pending.grant, pending.done = session, grant, true
		}
		s.mu.Unlock()
	}()
	var info startResult
	select {
	case info = <-started:
	case <-ctx.Done():
		select {
		case info = <-started:
		default:
			abandon()
			issuerFailure(w, ctx.Err())
			return
		}
	case <-r.Context().Done():
		abandon()
		return
	}
	if info.err != nil {
		abandon()
		issuerFailure(w, info.err)
		return
	}
	device := info.device
	s.mu.Lock()
	now = s.boardNow()
	expires := min(device.Expires, int64(pending.hard.Sub(now)/time.Second))
	workErr := ctx.Err()
	valid := s.pending[key] == pending && now.Before(pending.due()) && expires > 0 && parent.Err() == nil &&
		r.Context().Err() == nil && (workErr == nil || pending.done && workErr == context.Canceled)
	if !valid {
		s.removePending(key, pending)
	}
	s.mu.Unlock()
	if !valid {
		issuerFailure(w, context.Canceled)
		return
	}
	response := map[string]any{"user_code": device.UserCode, "verification_uri": device.URI, "expires_in": expires, "interval": device.Interval}
	if oidc.SecureURL(device.Complete) {
		response["verification_uri_complete"] = device.Complete
	}
	s.boardCookie(w, true, id)
	writeJSON(w, http.StatusOK, response)
}

func waitForDevicePoll(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func issuerFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, oidc.ErrUnavailable) {
		writeError(w, &flow.Error{Code: "unavailable", Message: "issuer unavailable"})
		return
	}
	writeJSON(w, http.StatusBadGateway, flow.Error{Code: "issuer_error", Message: "could not start device sign-in"})
}

func (s *Service) pollSession(w http.ResponseWriter, r *http.Request, eng *flow.Engine) {
	cookie, err := r.Cookie(s.boardCookieName(true))
	if err != nil {
		signInRequired(w)
		return
	}
	key := boardID(cookie.Value)
	s.mu.Lock()
	pending := s.pending[key]
	now := s.boardNow()
	var session boardSession
	var grant refreshGrant
	var claimed *pendingFlow
	if pending != nil {
		expired := !now.Before(pending.due())
		if !expired && (!pending.done || pending.claimed) {
			oldDue := pending.due()
			pending.lastSeen = now
			pending.rearmOnChange(oldDue)
			s.mu.Unlock()
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
			return
		}
		if expired {
			s.removePending(key, pending)
		} else {
			session, grant = pending.session, pending.grant
			pending.claimed = true
			claimed = pending
		}
	}
	s.mu.Unlock()
	consume := func() {
		s.mu.Lock()
		if claimed != nil {
			s.removePending(key, claimed)
		}
		s.mu.Unlock()
		s.boardCookie(w, true, "")
	}
	tokenExpires := session.Expires
	if !now.Before(tokenExpires) {
		consume()
		signInRequired(w)
		return
	}
	if !s.boardEligible(eng, session.Actor) {
		consume()
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "sign-in is not an operator or workstream owner"})
		return
	}
	id, installed, err := s.installSession(r, nil, session.Identity, tokenExpires, "device", grant, eng)
	if errors.Is(err, errSessionCapacity) {
		consume()
		writeJSON(w, http.StatusTooManyRequests, flow.Error{Code: "rate_limited", Message: "board session capacity reserved for workstream role holders"})
		return
	}
	if errors.Is(err, errSessionExpired) {
		consume()
		signInRequired(w)
		return
	}
	if err != nil {
		s.mu.Lock()
		claimed.claimed = false
		s.mu.Unlock()
		boardSessionsUnavailable(w)
		return
	}
	consume()
	s.boardCookie(w, false, id)
	writeJSON(w, http.StatusOK, buildIdentity(eng, installed.Identity, true, &installed.Expires, s.auth.Config.InstanceID))
}

type sessionSlot struct {
	key     [sha256.Size]byte
	actor   string
	expires time.Time
}

func soonerSlot(slot sessionSlot, key [sha256.Size]byte, expires time.Time) bool {
	return expires.IsZero() || slot.expires.Before(expires) || slot.expires.Equal(expires) && bytes.Compare(slot.key[:], key[:]) < 0
}

func admitSession(slots []sessionSlot, remove map[[sha256.Size]byte]bool, actor string, actors map[string]bool) bool {
	var actorKey, unroledKey, oldestKey [sha256.Size]byte
	var actorExpiry, unroledExpiry, oldestExpiry time.Time
	count, actorCount := 0, 0
	hasUnroled := false
	for _, current := range slots {
		if !actors[current.actor] {
			hasUnroled = true
		}
		if remove[current.key] {
			continue
		}
		count++
		if soonerSlot(current, oldestKey, oldestExpiry) {
			oldestKey, oldestExpiry = current.key, current.expires
		}
		if !actors[current.actor] && soonerSlot(current, unroledKey, unroledExpiry) {
			unroledKey, unroledExpiry = current.key, current.expires
		}
		if current.actor == actor {
			actorCount++
			if soonerSlot(current, actorKey, actorExpiry) {
				actorKey, actorExpiry = current.key, current.expires
			}
		}
	}
	if len(slots) >= sessionLimit && !actors[actor] && !hasUnroled {
		return false
	}
	if actorCount >= sessionsPerActor {
		remove[actorKey] = true
		count--
	}
	if count >= sessionLimit {
		if !unroledExpiry.IsZero() {
			remove[unroledKey] = true
		} else if actors[actor] {
			remove[oldestKey] = true
		} else {
			return false
		}
	}
	return true
}

func (s *Service) installBoardSession(r *http.Request, replace [][sha256.Size]byte, session boardSession, eng *flow.Engine) (string, bool) {
	s.installMu.Lock()
	defer s.installMu.Unlock()
	s.mu.Lock()
	atCapacity := len(s.sessions) >= sessionLimit
	s.mu.Unlock()
	var actors map[string]bool
	if atCapacity {
		actors = eng.RoleHolders()
	}
	now := s.boardNow()
	id := newBoardID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[[sha256.Size]byte]boardSession)
	}
	remove := make(map[[sha256.Size]byte]bool)
	for _, key := range replace {
		remove[key] = true
	}
	for _, cookie := range r.Cookies() {
		if cookie.Name == s.boardCookieName(false) {
			remove[boardID(cookie.Value)] = true
		}
	}
	for key, current := range s.sessions {
		if !now.Before(current.Expires) {
			delete(s.sessions, key)
		}
	}
	slots := make([]sessionSlot, 0, len(s.sessions))
	for key, current := range s.sessions {
		slots = append(slots, sessionSlot{key: key, actor: current.Actor, expires: current.Expires})
	}
	if !admitSession(slots, remove, session.Actor, actors) {
		return "", false
	}
	for key := range remove {
		delete(s.sessions, key)
	}
	s.sessions[boardID(id)] = session
	return id, true
}
