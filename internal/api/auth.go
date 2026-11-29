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

func (s *Service) authenticate(w http.ResponseWriter, r *http.Request) *http.Request {
	if s.auth.Authenticator == nil || r.Context().Value(localRequest{}) == true {
		return r
	}
	w.Header().Set("Cache-Control", "no-store")
	auth := r.Header.Values("Authorization")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch r.URL.Path {
		case "/", "/board.js", "/board.css", "/v1/auth/config":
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
	const challenge = `Bearer realm="metronome"`
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		w.Header().Set("WWW-Authenticate", challenge)
		writeError(w, &flow.Error{Code: "unauthenticated", Message: "sign-in required"})
		return nil
	}
	id, err := s.auth.Authenticator.Authenticate(r.Context(), fields[1])
	if errors.Is(err, oidc.ErrUnavailable) {
		writeError(w, &flow.Error{Code: "unavailable", Message: "issuer unavailable"})
		return nil
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", challenge+`, error="invalid_token"`)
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
