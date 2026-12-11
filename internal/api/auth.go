package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

type AuthConfig struct {
	Issuer          string   `json:"issuer"`
	Audience        string   `json:"audience"`
	ClientID        string   `json:"client_id"`
	Scopes          []string `json:"scopes"`
	CLIToken        string   `json:"cli_token"`
	InstanceID      string   `json:"instance_id,omitempty"`
	CLISignIn       string   `json:"cli_sign_in,omitempty"`
	CLICodeClientID string   `json:"cli_code_client_id,omitempty"`
	IDPHint         string   `json:"idp_hint,omitempty"`
	IDPHintParam    string   `json:"idp_hint_param,omitempty"`
	BrowserSessions bool     `json:"browser_sessions"`
	// BoardSignIn is "device" or "redirect" when browser sessions are on, and omitted otherwise.
	BoardSignIn string `json:"board_sign_in,omitempty"`
	// BoardAutoSignIn is set only in redirect mode with auth.board_auto_sign_in on.
	BoardAutoSignIn bool `json:"board_auto_sign_in,omitempty"`
}

type AuthOptions struct {
	BoardSignIn     string
	Authenticator   oidc.Authenticator
	Config          AuthConfig
	AnonymousReads  bool
	BoardOrigin     string
	BoardClientID   string
	BoardAutoSignIn bool
	// BoardDurableSessions asks the issuer for refresh tokens on board redirect sign-in.
	BoardDurableSessions bool
	BoardIDVerifier      *oidc.IDTokenVerifier
	BoardSignInTimeout   time.Duration
	TrustedProxies       []netip.Prefix
	Context              context.Context
	Now                  func() time.Time
	Wait                 func(context.Context, time.Duration) error
	After                func(time.Duration) <-chan time.Time
}

type localRequest struct{}

const bearerChallenge = `Bearer realm="metronome"`

func invalidRunToken(w http.ResponseWriter, err error) {
	w.Header().Set("WWW-Authenticate", bearerChallenge+`, error="invalid_token"`)
	writeError(w, err)
}

func (s *Service) authenticate(w http.ResponseWriter, r *http.Request, eng *flow.Engine) *http.Request {
	if r.Context().Value(localRequest{}) != true && remoteTaskRoute(r) {
		writeError(w, remoteTaskForbidden())
		return nil
	}
	if r.Context().Value(localRequest{}) != true && s.redirectMode() && isCallback(r) {
		s.callback(w, r, eng)
		return nil
	}
	auth := r.Header.Values("Authorization")
	for _, header := range auth {
		fields := strings.Fields(header)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "Bearer") && strings.HasPrefix(fields[1], flow.RunTokenPrefix) {
			w.Header().Set("Cache-Control", "no-store")
			if len(fields) != 2 || len(auth) != 1 {
				invalidRunToken(w, &flow.Error{Code: flow.CodeUnauthenticated, Message: "invalid run token"})
				return nil
			}
			return authenticateRun(w, r, eng, fields[1])
		}
	}
	if r.Context().Value(localRequest{}) == true {
		return r.Clone(flow.WithLocalLoop(r.Context()))
	}
	marked := r.Method == http.MethodPost && r.Header.Get("X-Metronome-Board") == "1"
	sessionPath := strings.HasPrefix(r.URL.Path, "/v1/session/")
	boardEnabled := s.auth.Authenticator != nil && s.auth.BoardOrigin != ""
	if !boardEnabled {
		if sessionPath {
			writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "not found"})
			return nil
		}
		if marked {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "board actions need board sign-in"})
			return nil
		}
	}
	if s.auth.Authenticator == nil {
		return r
	}
	w.Header().Set("Cache-Control", "no-store")
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if read {
		if boardPublic(r.URL.Path) || boardItemRoute(r) {
			return r
		}
		switch r.URL.Path {
		case "/", "/favicon.svg", brandLogo, brandDarkLogo, brandFavicon, brandTheme,
			"/v1/auth/config", "/healthz", "/readyz":
			return r
		}
	}
	if boardEnabled {
		switch {
		case sessionPath:
			s.sessionRoute(w, r, eng, marked)
			return nil
		case marked:
			if !s.boardOriginMatches(r) {
				writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "board origin required"})
				return nil
			}
			if len(auth) != 0 {
				writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "board requests cannot include Authorization"})
				return nil
			}
			return s.authenticateBoard(w, r, eng, true)
		case read && len(auth) == 0:
			if _, err := r.Cookie(s.boardCookieName(false)); err == nil {
				return s.authenticateBoard(w, r, eng, false)
			}
		}
	}
	if read && s.auth.AnonymousReads && len(auth) == 0 {
		switch r.URL.Path {
		case "/v1/board", "/v1/events", "/v1/workstreams", "/v1/team-notify/unroutable":
			return r
		}
	}
	var fields []string
	if len(auth) == 1 {
		fields = strings.Fields(auth[0])
	}
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		signInRequired(w)
		return nil
	}
	id, err := s.auth.Authenticator.Authenticate(r.Context(), fields[1])
	if errors.Is(err, oidc.ErrUnavailable) {
		writeError(w, &flow.Error{Code: "unavailable", Message: "issuer unavailable"})
		return nil
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", bearerChallenge+`, error="invalid_token"`)
		writeError(w, &flow.Error{Code: "unauthenticated", Message: "invalid token: " + err.Error()})
		return nil
	}
	for _, actor := range r.Header.Values(HeaderActor) {
		if actor != id.Actor {
			message := fmt.Sprintf("%s %q does not match the signed-in actor %q", HeaderActor, actor, id.Actor)
			writeError(w, &flow.Error{Code: "forbidden", Message: strings.ReplaceAll(message, fields[1], "[redacted]")})
			return nil
		}
	}
	r = r.Clone(flow.WithAuth(r.Context(), id.Issuer, id.Subject))
	r.Header.Set(HeaderActor, id.Actor)
	return r
}

func authenticateRun(w http.ResponseWriter, r *http.Request, eng *flow.Engine, token string) *http.Request {
	if eng == nil {
		writeStarting(w)
		return nil
	}
	id := runTokenRoute(r)
	var grant flow.RunGrant
	var err error
	if r.Method == http.MethodPost && id != "" {
		grant, err = eng.RunGrantForCommand(token, id, r.Header.Get(HeaderRequestID))
	} else {
		grant, err = eng.RunGrant(token)
	}
	if err != nil {
		invalidRunToken(w, err)
		return nil
	}
	if id != grant.RunID {
		message := fmt.Sprintf("a run token can only report, ask, submit, propose, drop or read its own run (%s)", grant.RunID)
		if id != "" {
			message = fmt.Sprintf("run token for run %s cannot act on another run", grant.RunID)
		}
		writeError(w, &flow.Error{Code: "forbidden", Message: message})
		return nil
	}
	for _, actor := range r.Header.Values(HeaderActor) {
		if actor != grant.Actor {
			writeError(w, &flow.Error{Code: "forbidden", Message: HeaderActor + " does not match the run's claimant"})
			return nil
		}
	}
	r = r.Clone(flow.WithRunGrant(r.Context(), grant))
	r.Header.Set(HeaderActor, grant.Actor)
	return r
}

func runTokenRoute(r *http.Request) string {
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/runs/")
	if !ok || r.URL.RawPath != "" {
		return ""
	}
	id, action, subpath := strings.Cut(path, "/")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !subpath || action == "history" || action == "plan-history" || action == "brief" || action == "skill" {
			return id
		}
	case http.MethodPost:
		switch action {
		case "heartbeat", "flag", "submit", "propose", "release", "release-report":
			return id
		}
	}
	return ""
}

func trustLocal(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), localRequest{}, true))
}

type Identity struct {
	oidc.Identity
	Operator            bool       `json:"operator"`
	CanCreateWorkstream bool       `json:"can_create_workstream"`
	Authenticated       bool       `json:"authenticated"`
	Session             bool       `json:"session,omitempty"`
	InstanceID          string     `json:"instance_id,omitempty"`
	SessionExpires      *time.Time `json:"session_expires,omitempty"`
}

func buildIdentity(eng *flow.Engine, identity oidc.Identity, authenticated bool, expires *time.Time, instanceID string) Identity {
	id := Identity{Identity: identity, Authenticated: authenticated, Session: expires != nil, SessionExpires: expires, InstanceID: instanceID}
	if authenticated && eng != nil {
		cfg := eng.Config()
		id.Operator = slices.Contains(cfg.Operators, identity.Actor)
		id.CanCreateWorkstream = id.Operator || cfg.WorkstreamCreation != "operators"
	}
	return id
}

func (s *server) whoami(w http.ResponseWriter, r *http.Request) {
	id := Identity{Identity: oidc.Identity{Actor: r.Header.Get(HeaderActor)}}
	if auth := flow.AuthFrom(r.Context()); auth != nil {
		id.Authenticated = true
		id.Issuer, id.Subject = auth.Issuer, auth.Subject
	}
	if session, ok := r.Context().Value(boardSessionKey{}).(boardSession); ok {
		id.Session, id.SessionExpires = true, &session.Expires
		id.InstanceID, _ = r.Context().Value(boardInstanceKey{}).(string)
	}
	writeJSON(w, http.StatusOK, buildIdentity(s.eng, id.Identity, id.Authenticated, id.SessionExpires, id.InstanceID))
}

func (s *Service) boardEligible(eng *flow.Engine, actor string) bool {
	return actor != "" && (s.auth.BoardSignIn == "anyone" || eng.BoardActor(actor))
}
