package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

const (
	pendingLimit = 64
	sessionLimit = 1024
)

type boardSessionKey struct{}

type boardSession struct {
	oidc.Identity
	Expires time.Time
}

type pendingFlow struct {
	deadline time.Time
	cancel   context.CancelFunc
	done     bool
	session  boardSession
}

type boardSessions struct {
	mu       sync.Mutex
	pending  map[[sha256.Size]byte]*pendingFlow
	sessions map[[sha256.Size]byte]boardSession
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
	group, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	id, action, _ := strings.Cut(path, "/")
	if !strings.HasPrefix(r.URL.Path, "/v1/") || id == "" || id == "." || id == ".." {
		return false
	}
	switch group {
	case "items":
		return action == "plan/approve" || action == "plan/send-back" || action == "assign" || action == "unassign"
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
	case "/v1/whoami", "/v1/board", "/v1/events", "/v1/workstreams":
		return true
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/proposals/")
	return ok && id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

func boardFingerprint(r *http.Request, req any) (string, error) {
	if approve, ok := req.(ApproveRequest); ok {
		revision, err := approve.effectiveRevision()
		if err != nil {
			return "", err
		}
		req = ApproveRequest{Tier: approve.Tier, Revision: revision, Decisions: approve.Decisions}
	}
	body, err := json.Marshal([]any{r.Pattern, r.PathValue("id"), req})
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
	s.mu.Lock()
	session, ok := s.sessions[key]
	if ok && !s.boardNow().Before(session.Expires) {
		delete(s.sessions, key)
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		s.boardCookie(w, false, "")
		signInRequired(w)
		return nil
	}
	if !eng.BoardActor(session.Actor) {
		s.mu.Lock()
		delete(s.sessions, key)
		s.mu.Unlock()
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
	r = r.Clone(flow.WithAuth(ctx, session.Issuer, session.Subject))
	r.Header.Set(HeaderActor, session.Actor)
	return r
}

func (s *Service) sessionRoute(w http.ResponseWriter, r *http.Request, eng *flow.Engine, marked bool) {
	if eng == nil {
		writeStarting(w)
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
			s.startSession(w, r)
			return
		case "/v1/session/poll":
			s.pollSession(w, r, eng)
			return
		case "/v1/session/sign-out":
			if cookie, err := r.Cookie(s.boardCookieName(false)); err == nil {
				s.mu.Lock()
				delete(s.sessions, boardID(cookie.Value))
				s.mu.Unlock()
			}
			s.boardCookie(w, false, "")
			writeJSON(w, http.StatusOK, map[string]bool{"signed_out": true})
			return
		}
	}
	writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "not found"})
}

func (s *Service) startSession(w http.ResponseWriter, r *http.Request) {
	id := newBoardID()
	key := boardID(id)
	parent := s.auth.Context
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	now := s.boardNow()
	for key, pending := range s.pending {
		if !pending.deadline.IsZero() && !now.Before(pending.deadline) {
			pending.cancel()
			delete(s.pending, key)
		}
	}
	if len(s.pending) >= pendingLimit {
		s.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, flow.Error{Code: "rate_limited", Message: "too many sign-ins in progress"})
		return
	}
	ctx, cancel := context.WithCancel(parent)
	pending := &pendingFlow{cancel: cancel}
	if s.pending == nil {
		s.pending = make(map[[sha256.Size]byte]*pendingFlow)
	}
	s.pending[key] = pending
	s.mu.Unlock()
	abandon := func() {
		cancel()
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
	}

	discovery, err := oidc.Discover(r.Context(), s.auth.Config.Issuer)
	if err != nil {
		abandon()
		issuerFailure(w, err)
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
	go func() {
		defer cancel()
		shown := false
		tokens, err := oidc.DeviceFlow(ctx, discovery, s.auth.Config.ClientID, s.auth.Config.Scopes, func(device oidc.Device) {
			shown = true
			s.mu.Lock()
			pending.deadline = s.boardNow().Add(time.Duration(device.Expires) * time.Second)
			s.mu.Unlock()
			started <- startResult{device: device}
		}, wait)
		if !shown {
			started <- startResult{err: err}
			return
		}
		var session boardSession
		if err == nil {
			raw := tokens.Selected(s.auth.Config.CLIToken)
			if identity, err := s.auth.Authenticator.Authenticate(ctx, raw); err == nil {
				session = boardSession{Identity: identity, Expires: oidc.Expiry(raw).UTC()}
			}
		}
		s.mu.Lock()
		pending.session, pending.done = session, true
		s.mu.Unlock()
	}()
	select {
	case info := <-started:
		if info.err != nil {
			abandon()
			issuerFailure(w, info.err)
			return
		}
		device := info.device
		if device.Interval <= 0 {
			device.Interval = 5
		}
		response := map[string]any{"user_code": device.UserCode, "verification_uri": device.URI, "expires_in": device.Expires, "interval": device.Interval}
		if oidc.SecureURL(device.Complete) {
			response["verification_uri_complete"] = device.Complete
		}
		s.boardCookie(w, true, id)
		writeJSON(w, http.StatusOK, response)
	case <-r.Context().Done():
		abandon()
	}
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
	if pending != nil {
		expired := !now.Before(pending.deadline)
		if !expired && !pending.done {
			s.mu.Unlock()
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
			return
		}
		delete(s.pending, key)
		pending.cancel()
		if !expired {
			session = pending.session
		}
	}
	s.mu.Unlock()
	s.boardCookie(w, true, "")
	if !now.Before(session.Expires) {
		signInRequired(w)
		return
	}
	if !eng.BoardActor(session.Actor) {
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "sign-in is not an operator or workstream owner"})
		return
	}
	id := newBoardID()
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[[sha256.Size]byte]boardSession)
	}
	if len(s.sessions) >= sessionLimit {
		var oldestKey [sha256.Size]byte
		var oldest time.Time
		for key, current := range s.sessions {
			if oldest.IsZero() || current.Expires.Before(oldest) {
				oldestKey, oldest = key, current.Expires
			}
		}
		delete(s.sessions, oldestKey)
	}
	s.sessions[boardID(id)] = session
	s.mu.Unlock()
	s.boardCookie(w, false, id)
	writeJSON(w, http.StatusOK, Identity{Identity: session.Identity, Authenticated: true, Session: true, SessionExpires: &session.Expires})
}
