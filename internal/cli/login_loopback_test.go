package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func loginServer(t *testing.T, cfg api.AuthConfig) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/config":
			_ = json.NewEncoder(w).Encode(cfg)
		case "/v1/whoami":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": true, "actor": "pat"})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestLoginLoopback(t *testing.T) {
	for _, mode := range []string{"success", "default listener", "no hint", "missing issuer", "Keycloak hint", "ignored requests", "duplicate callbacks", "wrong nonce", "missing nonce", "missing ID token", "denied", "unknown error", "issuer mismatch", "duplicate issuer", "duplicate code", "code and error", "missing code", "timeout", "cancellation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			issuer := oidctest.New(t)
			if mode == "Keycloak hint" {
				upstream := issuer.URL
				adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/realms/acme/.well-known/openid-configuration" {
						_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "authorization_endpoint": upstream + "/authorize", "token_endpoint": upstream + "/token", "jwks_uri": upstream + "/keys"})
						return
					}
					w.WriteHeader(404)
				}))
				t.Cleanup(adapter.Close)
				issuer.URL = adapter.URL + "/realms/acme"
			}
			cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLICodeClientID: "code-cli", CLISignIn: "code", CLIToken: "access_token", Scopes: []string{"openid", "offline_access"}, IDPHint: "example", IDPHintParam: "domain_hint"}
			if mode == "Keycloak hint" {
				cfg.IDPHintParam = ""
			}
			if mode == "no hint" {
				cfg.IDPHint, cfg.IDPHintParam = "", ""
			}
			server := loginServer(t, cfg)
			authorization := make(chan url.Values, 1)
			var exchanges, refreshes atomic.Int32
			issuer.Token = func(form url.Values) map[string]any {
				if form.Get("client_id") != "code-cli" {
					t.Error("exchange used wrong client")
				}
				if form.Get("grant_type") == "refresh_token" {
					refreshes.Add(1)
					return map[string]any{"access_token": "refreshed-access-sentinel", "refresh_token": "refresh-sentinel", "expires_in": 3600}
				}
				exchanges.Add(1)
				q := <-authorization
				if form.Get("code") != "code-sentinel" || form.Get("redirect_uri") != q.Get("redirect_uri") || oidc.PKCEChallenge(form.Get("code_verifier")) != q.Get("code_challenge") || form.Has("client_secret") {
					t.Error("invalid code exchange")
				}
				claims := map[string]any{"iss": issuer.URL, "aud": "code-cli", "sub": "pat", "exp": time.Now().Add(time.Hour).Unix(), "nonce": q.Get("nonce")}
				if mode == "wrong nonce" {
					claims["nonce"] = "wrong"
				}
				if mode == "missing nonce" {
					delete(claims, "nonce")
				}
				response := map[string]any{"access_token": "access-sentinel", "refresh_token": "refresh-sentinel", "expires_in": 3600, "id_token": oidctest.Sign(t, "RS256", "first", claims)}
				if mode == "missing ID token" {
					delete(response, "id_token")
				}
				return response
			}
			var address, html string
			var secrets []string
			var launches int
			var out, errOut bytes.Buffer
			deps := cli.Deps{Getenv: func(string) string { return "" }, ConfigDir: t.TempDir(), LoginTimeout: 100 * time.Millisecond,
				ListenLoopback: func() (net.Listener, error) {
					l, e := net.Listen("tcp4", "127.0.0.1:0")
					if e == nil {
						address = l.Addr().String()
					}
					return l, e
				},
				OpenBrowser: func(target string) error {
					launches++
					u, err := url.Parse(target)
					if err != nil {
						return err
					}
					q := u.Query()
					if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "code-cli" || q.Get("scope") != "openid offline_access" || len(q.Get("state")) != 43 || len(q.Get("nonce")) != 43 {
						t.Error("invalid authorization request")
					}
					hintParam := "domain_hint"
					if mode == "Keycloak hint" {
						hintParam = "kc_idp_hint"
					}
					if q.Get(hintParam) != cfg.IDPHint || mode == "no hint" && (q.Has("domain_hint") || q.Has("kc_idp_hint")) {
						t.Error("hint not forwarded")
					}
					secrets = append(secrets, target, q.Get("state"), q.Get("nonce"), q.Get("code_challenge"))
					redirect := q.Get("redirect_uri")
					if mode == "default listener" {
						u, e := url.Parse(redirect)
						if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path != "/callback" {
							t.Fatal("invalid default listener")
						}
						address = u.Host
					}
					if redirect != "http://"+address+"/callback" {
						t.Error("incorrect loopback redirect")
					}
					if mode == "timeout" {
						return nil
					}
					if mode == "cancellation" {
						cancel()
						return nil
					}
					hc := &http.Client{Timeout: time.Second}
					request := func(method, target string, want int) error {
						req, e := http.NewRequest(method, target, nil)
						if e != nil {
							return e
						}
						resp, e := hc.Do(req)
						if e != nil {
							return e
						}
						defer resp.Body.Close()
						body, e := io.ReadAll(resp.Body)
						if e != nil {
							return e
						}
						html += string(body)
						if resp.StatusCode != want {
							t.Errorf("callback status=%d want=%d", resp.StatusCode, want)
						}
						if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Security-Policy") != "default-src 'none'" {
							t.Error("missing browser safety headers")
						}
						return nil
					}
					if mode == "ignored requests" {
						for _, r := range []struct {
							method, path string
							status       int
						}{
							{"GET", "/favicon.ico", 404}, {"POST", "/callback", 404}, {"GET", "/call%62ack", 404},
							{"GET", "/callback?code=code-sentinel", 400}, {"GET", "/callback?state=wrong&code=code-sentinel", 400},
							{"GET", "/callback?state=" + q.Get("state") + "&state=" + q.Get("state"), 400},
							{"GET", "/callback?state=" + q.Get("state") + "&bad=%zz", 400},
						} {
							if e := request(r.method, "http://"+address+r.path, r.status); e != nil {
								return e
							}
						}
					}
					authorization <- q
					callback := url.Values{"state": {q.Get("state")}, "code": {"code-sentinel"}, "iss": {issuer.URL}}
					switch mode {
					case "missing issuer":
						delete(callback, "iss")
					case "denied":
						delete(callback, "code")
						callback.Set("error", "access_denied")
						callback.Set("error_description", "description-sentinel")
					case "unknown error":
						delete(callback, "code")
						callback.Set("error", "error-sentinel")
					case "issuer mismatch":
						callback.Set("iss", "https://other.example.com")
					case "duplicate issuer":
						callback.Add("iss", issuer.URL)
					case "duplicate code":
						callback.Add("code", "other-code-sentinel")
					case "code and error":
						callback.Set("error", "access_denied")
					case "missing code":
						delete(callback, "code")
					}
					if err := request("GET", redirect+"?"+callback.Encode(), 200); err != nil {
						return err
					}
					if mode == "duplicate callbacks" {
						return request("GET", redirect+"?"+callback.Encode(), 409)
					}
					return nil
				},
			}
			if mode == "default listener" {
				deps.ListenLoopback = nil
			}
			if mode != "timeout" {
				deps.LoginTimeout = 5 * time.Second
			}
			code := cli.RunWithDeps(ctx, []string{"login", "--server", server}, &out, &errOut, deps)
			success := mode == "success" || mode == "default listener" || mode == "no hint" || mode == "missing issuer" || mode == "Keycloak hint" || mode == "ignored requests" || mode == "duplicate callbacks"
			if (code == 0) != success {
				t.Fatalf("exit=%d stderr=%s", code, errOut.String())
			}
			if mode == "timeout" && !strings.Contains(errOut.String(), "sign-in timed out") {
				t.Fatal(errOut.String())
			}
			if launches != 1 || !strings.Contains(errOut.String(), "Ctrl-C") || strings.Contains(errOut.String(), "Using device") {
				t.Fatal("incorrect launch/wait behavior")
			}
			if address == "" {
				t.Fatal("listener never bound")
			}
			conn, e := net.DialTimeout("tcp4", address, 100*time.Millisecond)
			if e == nil {
				conn.Close()
				t.Fatal("listener survived login")
			}
			for _, secret := range append(secrets, "code-sentinel", "other-code-sentinel", "access-sentinel", "refresh-sentinel", "description-sentinel", "error-sentinel") {
				if strings.Contains(out.String()+errOut.String()+html, secret) {
					t.Fatal("login leaked a secret")
				}
			}
			files, _ := filepath.Glob(filepath.Join(deps.ConfigDir, "metronome", "credentials", "*.json"))
			if !success {
				if len(files) != 0 {
					t.Fatal("failed login cached credentials")
				}
				return
			}
			if exchanges.Load() != 1 || len(files) != 1 {
				t.Fatal("expected one exchange and credential file")
			}
			info, e := os.Stat(files[0])
			if e != nil || info.Mode().Perm() != 0600 {
				t.Fatal("unsafe credential mode")
			}
			data, e := os.ReadFile(files[0])
			if e != nil {
				t.Fatal(e)
			}
			var cached struct {
				Client string `json:"client_id"`
			}
			if json.Unmarshal(data, &cached) != nil || cached.Client != "code-cli" {
				t.Fatal("wrong cached client")
			}
			out.Reset()
			errOut.Reset()
			refreshArgs := []string{"login", "--server", server}
			if mode == "success" {
				refreshArgs = append(refreshArgs, "--no-browser")
			}
			if code := cli.RunWithDeps(ctx, refreshArgs, &out, &errOut, deps); code != 0 || launches != 1 || refreshes.Load() != 1 || errOut.Len() != 0 {
				t.Fatalf("cached refresh failed: %s", errOut.String())
			}
		})
	}
}

func TestLoginDeviceFallback(t *testing.T) {
	for _, mode := range []string{"older server", "device server", "missing code client", "missing authorization endpoint", "listener failure", "launch failure", "reserved hint", "missing hint parameter", "wildcard listener", "no browser"} {
		t.Run(mode, func(t *testing.T) {
			issuer := oidctest.New(t)
			cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLICodeClientID: "code-cli", CLISignIn: "code", CLIToken: "access_token", Scopes: []string{"openid"}}
			switch mode {
			case "reserved hint":
				cfg.IDPHint, cfg.IDPHintParam = "hint-secret", "request_uri"
			case "missing hint parameter":
				cfg.IDPHint = "hint-secret"
			case "older server":
				cfg.CLISignIn = ""
				cfg.CLICodeClientID = ""
			case "device server":
				cfg.CLISignIn = "device"
				cfg.CLICodeClientID = ""
			case "missing code client":
				cfg.CLICodeClientID = ""
			case "missing authorization endpoint":
				issuer.Discovery = func(m map[string]any) { m["authorization_endpoint"] = 17 }
			}
			issuer.Token = func(form url.Values) map[string]any {
				if form.Get("client_id") != "device-cli" || form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
					t.Error("fallback used wrong flow/client")
				}
				return map[string]any{"access_token": "access-sentinel", "refresh_token": "refresh-sentinel", "expires_in": 3600}
			}
			server := loginServer(t, cfg)
			launches, listens := 0, 0
			var address string
			deps := cli.Deps{Getenv: func(string) string { return "" }, ConfigDir: t.TempDir(), Wait: func(context.Context, time.Duration) error { return nil },
				ListenLoopback: func() (net.Listener, error) {
					listens++
					if mode == "listener failure" {
						return nil, errors.New("listener-secret")
					}
					bind := "127.0.0.1:0"
					if mode == "wildcard listener" {
						bind = "0.0.0.0:0"
					}
					l, err := net.Listen("tcp4", bind)
					if err == nil {
						address = l.Addr().String()
					}
					return l, err
				},
				OpenBrowser: func(target string) error {
					if (mode == "reserved hint" || mode == "missing hint parameter") && target != issuer.URL+"/verify" {
						t.Error("expected only device page launch")
					}
					launches++
					if mode == "launch failure" {
						return errors.New("launcher-secret")
					}
					return nil
				},
			}
			args := []string{"login", "--server", server}
			if mode == "no browser" {
				args = append(args, "--no-browser")
			}
			var out, errOut bytes.Buffer
			if code := cli.RunWithDeps(t.Context(), args, &out, &errOut, deps); code != 0 {
				t.Fatalf("fallback exit=%d: %s", code, errOut.String())
			}
			wantLaunch := 1
			if mode == "no browser" {
				wantLaunch = 0
			}
			if launches != wantLaunch {
				t.Fatalf("launcher invoked %d times", launches)
			}
			if mode == "no browser" {
				if strings.Contains(errOut.String(), "Using device") || listens != 0 {
					t.Fatal("explicit device login attempted code flow")
				}
			} else if strings.Count(errOut.String(), "Using device sign-in:") != 1 {
				t.Fatal("missing one-line fallback reason")
			}
			if mode == "reserved hint" && !strings.Contains(errOut.String(), "reserved OAuth parameter") {
				t.Fatal(errOut.String())
			}
			if mode == "missing hint parameter" && !strings.Contains(errOut.String(), "requires idp_hint_param") {
				t.Fatal(errOut.String())
			}
			if address != "" {
				conn, err := net.DialTimeout("tcp4", address, time.Second)
				if err == nil {
					conn.Close()
					t.Fatal("fallback listener survived")
				}
			}
			if strings.Contains(out.String()+errOut.String(), "secret") {
				t.Fatal("leaked fallback diagnostics")
			}
			files, _ := filepath.Glob(filepath.Join(deps.ConfigDir, "metronome", "credentials", "*.json"))
			if len(files) != 1 {
				t.Fatal("missing cache")
			}
			data, _ := os.ReadFile(files[0])
			var cached struct {
				Client string `json:"client_id"`
			}
			_ = json.Unmarshal(data, &cached)
			if cached.Client != "device-cli" {
				t.Fatal("cache did not reset to device client")
			}
			out.Reset()
			errOut.Reset()
			deps.ListenLoopback = func() (net.Listener, error) {
				t.Error("refresh bound listener")
				return nil, errors.New("unexpected listener")
			}
			deps.OpenBrowser = func(string) error { t.Error("refresh launched browser"); return nil }
			issuer.Device = func(url.Values) map[string]any { t.Error("refresh started device grant"); return nil }
			issuer.Token = func(form url.Values) map[string]any {
				if form.Get("grant_type") != "refresh_token" || form.Get("client_id") != "device-cli" {
					t.Error("wrong cached refresh client/flow")
				}
				return map[string]any{"access_token": "refreshed-sentinel", "expires_in": 3600}
			}
			if code := cli.RunWithDeps(t.Context(), []string{"login", "--server", server}, &out, &errOut, deps); code != 0 || errOut.Len() != 0 {
				t.Fatalf("device cache refresh: %d %s", code, errOut.String())
			}
		})
	}
}
