package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestServiceAuthRequiresVerifiedEmail(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	config := &instance.Auth{Issuer: issuer.URL, Audience: "metronome", ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true}
	options := app.serviceAuth(t.Context(), config)
	claims := map[string]any{"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "example-id", "email": "Pat@EXAMPLE.COM"}
	authenticate := func() (string, error) {
		identity, err := options.Authenticator.Authenticate(t.Context(), oidctest.Sign(t, "RS256", "first", claims))
		return identity.Actor, err
	}
	if _, err := authenticate(); err == nil {
		t.Fatal("service accepted a signed token with no email_verified")
	}
	claims["email_verified"] = "true"
	if _, err := authenticate(); err == nil {
		t.Fatal("service accepted a non-boolean email_verified")
	}
	claims["email_verified"] = true
	if who, err := authenticate(); err != nil || who != "pat" {
		t.Fatalf("service did not normalize the verified actor: %q, %v", who, err)
	}
}

func TestServiceAuthBoardOrigin(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	cfg, err := instance.Parse(strings.NewReader(fmt.Sprintf(`{"version":1,"auth":{"issuer":%q,"client_id":"board","audience":"metronome","actor_claim":"email","board_origin":"https://board.example.com","board_sign_in":"roles","board_sign_in_timeout":"2m","trusted_proxies":["127.0.0.1/32","::1/128"]}}`, issuer.URL)))
	if err != nil {
		t.Fatal(err)
	}
	config := cfg.Auth
	options := app.serviceAuth(t.Context(), config)
	if options.BoardSignIn != "roles" || options.BoardOrigin != config.BoardOrigin || !options.Config.BrowserSessions || options.Context != t.Context() {
		t.Fatal("service auth did not enable browser sessions at the configured origin")
	}
	if options.BoardSignInTimeout != 2*time.Minute || !slices.Equal(options.TrustedProxies, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}) {
		t.Fatalf("wrong timeout or trusted proxies: %v, %v", options.BoardSignInTimeout, options.TrustedProxies)
	}
	config.BoardOrigin = ""
	if app.serviceAuth(t.Context(), config).Config.BrowserSessions {
		t.Fatal("browser sessions enabled without a board origin")
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	authFlags(flags)
	for _, name := range []string{"auth-cli-sign-in", "auth-cli-code-client-id", "auth-idp-hint", "auth-idp-hint-param", "auth-board-origin", "auth-board-sign-in", "auth-board-sign-in-timeout", "auth-trusted-proxies", "auth-board-client-id", "auth-board-auto-sign-in"} {
		if flags.Lookup(name) != nil {
			t.Fatalf("%s must only be configurable in the instance file", name)
		}
		var output bytes.Buffer
		code := Run(t.Context(), []string{"serve", "--" + name + "=example", "--addr", "127.0.0.1:invalid"}, &output, &output)
		if code == 0 || !strings.Contains(output.String(), "flag provided but not defined: -"+name) {
			t.Fatalf("serve did not reject --%s as an unknown flag: %d, %s", name, code, &output)
		}
	}
}

func TestServeRejectsInvalidBoardOriginBeforeStartup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "instance.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":"board","board_origin":"https://Board.example.com"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(dir, "metronome.db")
	var output bytes.Buffer
	code := Run(t.Context(), []string{"serve", "--config", path, "--db", database, "--addr", "127.0.0.1:invalid"}, &output, &output)
	if code == 0 || !strings.Contains(output.String(), "board_origin must use a lowercase host") {
		t.Fatalf("serve returned %d: %s", code, &output)
	}
	if _, err := os.Stat(database); !os.IsNotExist(err) {
		t.Fatalf("serve reached database or listener startup: %v", err)
	}
}

func TestAuthFlagsMergeBeforeValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"auth":{"issuer":"https://issuer.example","actor_claim":"email","anonymous_reads":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	merge := authFlags(fs)
	if err := fs.Parse([]string{"--auth-audience", "metronome", "--auth-anonymous-reads=false", "--auth-scopes", "openid,email"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := instance.Load(path, merge)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Issuer != "https://issuer.example" || cfg.Auth.ActorClaim != "email" || cfg.Auth.Audience != "metronome" ||
		cfg.Auth.AnonymousReads || cfg.Auth.CLIToken != "access_token" || strings.Join(cfg.Auth.Scopes, ",") != "openid,email" {
		t.Fatalf("auth: %+v", cfg.Auth)
	}
	if _, err := instance.Load(path); err == nil {
		t.Fatal("accepted auth without audience")
	}
}

func boardAuthConfig(t *testing.T, issuer string, fields string) *instance.Auth {
	t.Helper()
	cfg, err := instance.Parse(strings.NewReader(fmt.Sprintf(`{"version":1,"auth":{"issuer":%q,"audience":"metronome","actor_claim":"email"%s}}`, issuer, fields)))
	if err != nil {
		t.Fatalf("%s: %v", fields, err)
	}
	return cfg.Auth
}

func TestServiceAuthBoardRedirect(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	options := app.serviceAuth(t.Context(), boardAuthConfig(t, issuer.URL, `,"client_id":"cli","board_origin":"https://board.example.com","board_client_id":"board-web","board_auto_sign_in":true`))
	if options.BoardClientID != "board-web" || !options.BoardAutoSignIn || options.BoardIDVerifier == nil ||
		options.BoardIDVerifier.ClientID != "board-web" || options.BoardIDVerifier.Mapping.Claim != "email" {
		t.Fatalf("redirect sign-in not wired: %+v", options)
	}
	verifier := options.Authenticator.(oidc.Issuers)[issuer.URL]
	if verifier.ExcludeAudience != "board-web" || verifier.Keys != options.BoardIDVerifier.Keys {
		t.Fatalf("API verifier does not exclude the board client or share keys: %+v", verifier)
	}
	claims := map[string]any{"iss": issuer.URL, "aud": []string{"metronome", "board-web"}, "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "email": "pat"}
	if _, err := options.Authenticator.Authenticate(t.Context(), oidctest.Sign(t, "RS256", "first", claims)); err == nil {
		t.Fatal("API accepted a bearer minted for the board client")
	}
	device := app.serviceAuth(t.Context(), boardAuthConfig(t, issuer.URL, `,"client_id":"cli","board_origin":"https://board.example.com"`))
	if device.BoardClientID != "" || device.BoardAutoSignIn || device.BoardIDVerifier != nil || device.Authenticator.(oidc.Issuers)[issuer.URL].ExcludeAudience != "" {
		t.Fatalf("device mode wired redirect sign-in: %+v", device)
	}
}

func TestBoardRedirectRollback(t *testing.T) {
	issuer := oidctest.New(t)
	app := &app{errOut: io.Discard}
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(fields string) func(method, path string) (int, map[string]any) {
		svc := api.NewService(app.serviceAuth(t.Context(), boardAuthConfig(t, issuer.URL, fields)))
		svc.Ready(eng, store.NewMemory())
		return func(method, path string) (int, map[string]any) {
			request := httptest.NewRequest(method, path, nil)
			request.Header.Set("Origin", "https://board.example.com")
			request.Header.Set("X-Metronome-Board", "1")
			recorder := httptest.NewRecorder()
			svc.ServeHTTP(recorder, request)
			var body map[string]any
			_ = json.Unmarshal(recorder.Body.Bytes(), &body)
			return recorder.Code, body
		}
	}
	redirect := serve(`,"client_id":"cli","board_origin":"https://board.example.com","board_client_id":"board-web","board_auto_sign_in":true`)
	if _, config := redirect(http.MethodGet, "/v1/auth/config"); config["board_sign_in"] != "redirect" || config["board_auto_sign_in"] != true {
		t.Fatalf("redirect config: %v", config)
	}
	if code, body := redirect(http.MethodPost, "/v1/session/start"); code != 200 || body["authorization_url"] == nil {
		t.Fatalf("redirect start: %d %v", code, body)
	}
	device := serve(`,"client_id":"cli","board_origin":"https://board.example.com"`)
	if _, config := device(http.MethodGet, "/v1/auth/config"); config["board_sign_in"] != "device" || config["board_auto_sign_in"] != nil {
		t.Fatalf("rolled-back config: %v", config)
	}
	if code, body := device(http.MethodPost, "/v1/session/start"); code != 200 || body["user_code"] != "EXAMPLE" || body["authorization_url"] != nil {
		t.Fatalf("device sign-in did not resume: %d %v", code, body)
	}
	boardAuthConfig(t, issuer.URL, `,"board_origin":"https://board.example.com","board_client_id":"board-web"`)
	off := serve("")
	if _, config := off(http.MethodGet, "/v1/auth/config"); config["browser_sessions"] != false || config["board_sign_in"] != nil || config["board_auto_sign_in"] != nil {
		t.Fatalf("board-off config: %v", config)
	}
	if code, _ := off(http.MethodPost, "/v1/session/start"); code != 404 {
		t.Fatalf("session start without board_origin: %d", code)
	}
}
