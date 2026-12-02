package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

type AuthConfig struct {
	Issuer   string   `json:"issuer"`
	Audience string   `json:"audience"`
	ClientID string   `json:"client_id"`
	Scopes   []string `json:"scopes"`
	CLIToken string   `json:"cli_token"`
}

type AuthOptions struct {
	Authenticator  oidc.Authenticator
	Config         AuthConfig
	AnonymousReads bool
}

type localRequest struct{}

const bearerChallenge = `Bearer realm="metronome"`

func invalidRunToken(w http.ResponseWriter, err error) {
	w.Header().Set("WWW-Authenticate", bearerChallenge+`, error="invalid_token"`)
	writeError(w, err)
}

func (s *Service) authenticate(w http.ResponseWriter, r *http.Request, eng *flow.Engine) *http.Request {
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
	if r.Context().Value(localRequest{}) == true || s.auth.Authenticator == nil {
		return r
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if uiV2Public(r.URL.Path) || uiV2ItemRoute(r) {
			return r
		}
		switch r.URL.Path {
		case "/", "/board.js", "/board.css", "/favicon.svg", brandLogo, brandDarkLogo, brandFavicon, brandTheme,
			"/v1/auth/config", "/healthz", "/readyz":
			return r
		case "/v1/board", "/v1/events", "/v1/workstreams":
			if s.auth.AnonymousReads && len(auth) == 0 {
				return r
			}
		}
	}
	var fields []string
	if len(auth) == 1 {
		fields = strings.Fields(auth[0])
	}
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		w.Header().Set("WWW-Authenticate", bearerChallenge)
		writeError(w, &flow.Error{Code: "unauthenticated", Message: "sign-in required"})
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
		w.Header().Set("Retry-After", "1")
		writeError(w, &flow.Error{Code: "unavailable", Message: "metronome is starting"})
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
		if !subpath || action == "history" || action == "plan-history" || action == "brief" {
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
	Authenticated bool `json:"authenticated"`
}

func whoami(w http.ResponseWriter, r *http.Request) {
	id := Identity{Identity: oidc.Identity{Actor: r.Header.Get(HeaderActor)}}
	if auth := flow.AuthFrom(r.Context()); auth != nil {
		id.Authenticated = true
		id.Issuer, id.Subject = auth.Issuer, auth.Subject
	}
	writeJSON(w, http.StatusOK, id)
}
