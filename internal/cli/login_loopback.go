package cli

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc"
)

const loginHelp = `Usage: metronome login [--server URL] [--no-browser]

Sign in through browser authorization code + PKCE S256 when the server opts in.
--server URL   select the Metronome server (HTTPS, or HTTP on loopback).
--no-browser   use device flow directly with a printed link and code; do not launch a browser.

Instance-file auth.cli_sign_in: code reuses auth.client_id, or set
auth.cli_code_client_id for a separate public client. The code client needs standard
flow enabled, PKCE S256 required, and http://127.0.0.1:<any-port>/callback redirect URIs.
Keep device authorization enabled on auth.client_id for --no-browser and fallback.
Existing servers default to device flow. Fallback prints one reason when the server
omits code settings, selects device flow, lacks a usable authorization endpoint,
cannot bind loopback, has invalid hint settings, or browser launch fails synchronously (unsupported OS, Linux
without a graphical display, missing launcher, unsafe URL, or launcher start error).
A failed launch is not retried during fallback. Once macOS open / Linux xdg-open
starts, a later nonzero exit cannot trigger fallback: sign-in waits for the callback,
Ctrl-C or a five-minute timeout. The waiting hint withholds the authorization URL.
Callbacks require state and an ID token with the expected nonce; tokens use the
existing private cache and refresh with the cached client while it remains configured.
auth.idp_hint forwards kc_idp_hint for Keycloak /realms/<realm> issuers; other issuers
require auth.idp_hint_param (for example domain_hint). No hint is sent when unset.
Configured offline_access is preserved for CLI code flow, omitted for board requests.
`

func loginSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func (a *app) loopbackLogin(parent context.Context, cfg api.AuthConfig, d oidc.Discovery) (oidc.Tokens, string, bool, error) {
	var empty oidc.Tokens
	ctx, cancel := context.WithTimeout(parent, a.loginTimeout)
	defer cancel()
	if !oidc.SecureURL(d.Authorization) {
		return empty, "issuer has no usable authorization endpoint", false, nil
	}
	listener, err := a.listenLoopback()
	if err != nil {
		return empty, "could not bind the loopback listener", false, nil
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) || addr.Port == 0 {
		listener.Close()
		return empty, "could not bind the loopback listener", false, nil
	}
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", addr.Port)
	verifier, state, nonce := oidc.NewPKCEVerifier(), oidc.NewPKCEVerifier(), oidc.NewPKCEVerifier()
	a.credentials.remember(verifier, state, nonce)
	target, err := oidc.AuthorizeURL(d, oidc.AuthorizeRequest{
		ClientID: cfg.CLICodeClientID, RedirectURI: redirect, State: state, Nonce: nonce,
		Challenge: oidc.PKCEChallenge(verifier), Scopes: cfg.Scopes, AllowOfflineAccess: true,
		IDPHint: cfg.IDPHint, IDPHintParam: cfg.IDPHintParam,
	})
	if err != nil {
		listener.Close()
		if errors.Is(err, oidc.ErrAuthorizationEndpoint) {
			return empty, "issuer has no safe browser authorization URL", true, nil
		}
		return empty, "could not construct browser authorization request: " + err.Error(), false, nil
	}
	if !opensInBrowser(target, cfg.Issuer) {
		listener.Close()
		return empty, "issuer has no safe browser authorization URL", true, nil
	}
	type callback struct {
		code string
		err  error
	}
	result := make(chan callback, 1)
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		respond := func(status int) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><link rel="icon" href="data:,"><title>Metronome sign-in</title></head><body>Return to the terminal to continue.</body></html>`)
		}
		if r.Method != http.MethodGet || r.URL.Path != "/callback" || r.URL.RawPath != "" {
			respond(http.StatusNotFound)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			respond(http.StatusBadRequest)
			return
		}
		claimed := false
		once.Do(func() {
			claimed = true
			cb := callback{}
			switch {
			case len(q["iss"]) > 0 && (len(q["iss"]) != 1 || q.Get("iss") != cfg.Issuer):
				cb.err = errors.New("sign-in callback issuer mismatch")
			case len(q["error"]) > 0:
				cb.err = errors.New("issuer refused sign-in")
				if len(q["error"]) == 1 && len(q["code"]) == 0 {
					switch q.Get("error") {
					case "access_denied", "login_required", "interaction_required", "consent_required", "temporarily_unavailable", "server_error", "invalid_request", "unauthorized_client", "unsupported_response_type", "invalid_scope":
						cb.err = fmt.Errorf("sign-in failed: %s", q.Get("error"))
					}
				}
			case len(q["code"]) != 1 || q.Get("code") == "":
				cb.err = errors.New("sign-in callback has no unique authorization code")
			default:
				cb.code = q.Get("code")
				a.credentials.remember(cb.code)
			}
			respond(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			result <- cb
		})
		if !claimed {
			respond(http.StatusConflict)
		}
	})
	server := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	shutdown := func() {
		stop, release := context.WithTimeout(context.Background(), time.Second)
		defer release()
		_ = server.Shutdown(stop)
		_ = server.Close()
		_ = listener.Close()
		<-done
	}
	defer shutdown()
	if err := a.openBrowser(target); err != nil {
		return empty, "could not open a browser", true, nil
	}
	fmt.Fprintln(a.errOut, "Waiting for browser sign-in; Ctrl-C to cancel, or use --no-browser for device sign-in.")
	var cb callback
	select {
	case cb = <-result:
	case <-ctx.Done():
		return empty, "", false, loginContextError(ctx.Err())
	case <-done:
		return empty, "", false, errors.New("sign-in listener stopped")
	}
	shutdown()
	if cb.err != nil {
		return empty, "", false, cb.err
	}
	tokens, err := oidc.ExchangeAuthCode(ctx, d.Token, cfg.CLICodeClientID, cb.code, redirect, verifier)
	a.credentials.rememberTokens(tokens)
	if err != nil {
		return empty, "", false, loginContextError(err)
	}
	if tokens.ID == "" {
		return empty, "", false, errors.New("issuer returned no ID token")
	}
	check := oidc.IDTokenVerifier{Keys: &oidc.KeySet{Issuer: cfg.Issuer, Now: a.now}, ClientID: cfg.CLICodeClientID}
	if _, err := check.Verify(ctx, tokens.ID, nonce, tokens.Access); err != nil {
		return empty, "", false, errors.New("sign-in ID token verification failed")
	}
	return tokens, "", false, nil
}

func loginContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("sign-in timed out: %w", err)
	}
	return err
}
