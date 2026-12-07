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
	for _, mode := range []string{"success", "ignored requests", "duplicate callbacks", "wrong nonce", "missing nonce", "missing ID token", "denied", "unknown error", "issuer mismatch", "duplicate issuer", "duplicate code", "code and error", "missing code", "timeout", "cancellation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			issuer := oidctest.New(t)
			cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLICodeClientID: "code-cli", CLISignIn: "code", CLIToken: "access_token", Scopes: []string{"openid", "offline_access"}, IDPHint: "example", IDPHintParam: "domain_hint"}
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
					if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "code-cli" || q.Get("scope") != "openid offline_access" || q.Get("domain_hint") != "example" || len(q.Get("state")) != 43 || len(q.Get("nonce")) != 43 {
						t.Error("invalid authorization request")
					}
					secrets = append(secrets, target, q.Get("state"), q.Get("nonce"), q.Get("code_challenge"))
					redirect := q.Get("redirect_uri")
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
			// Success uses a longer deadline so race instrumentation cannot consume the timeout.
			if mode != "timeout" {
				deps.LoginTimeout = 5 * time.Second
			}
			code := cli.RunWithDeps(ctx, []string{"login", "--server", server}, &out, &errOut, deps)
			success := mode == "success" || mode == "ignored requests" || mode == "duplicate callbacks"
			if (code == 0) != success {
				t.Fatalf("exit=%d stderr=%s", code, errOut.String())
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
			if code := cli.RunWithDeps(ctx, []string{"login", "--server", server}, &out, &errOut, deps); code != 0 || launches != 1 || refreshes.Load() != 1 || errOut.Len() != 0 {
				t.Fatalf("cached refresh failed: %s", errOut.String())
			}
		})
	}
}

func TestLoginDeviceFallback(t *testing.T) {
	for _, mode := range []string{"older server", "device server", "missing code client", "missing authorization endpoint", "listener failure", "launch failure", "no browser"} {
		t.Run(mode, func(t *testing.T) {
			issuer := oidctest.New(t)
			cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLICodeClientID: "code-cli", CLISignIn: "code", CLIToken: "access_token", Scopes: []string{"openid"}}
			switch mode {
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
				return map[string]any{"access_token": "access-sentinel", "expires_in": 3600}
			}
			server := loginServer(t, cfg)
			launches, listens := 0, 0
			deps := cli.Deps{Getenv: func(string) string { return "" }, ConfigDir: t.TempDir(), Wait: func(context.Context, time.Duration) error { return nil },
				ListenLoopback: func() (net.Listener, error) {
					listens++
					if mode == "listener failure" {
						return nil, errors.New("listener-secret")
					}
					return net.Listen("tcp4", "127.0.0.1:0")
				},
				OpenBrowser: func(string) error {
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
		})
	}
}
