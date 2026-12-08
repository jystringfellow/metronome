package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestLoginCachedClientEligibility(t *testing.T) {
	for _, mode := range []string{"device cache", "code cache no browser", "unrelated client", "removed code client", "changed issuer", "failed device refresh", "failed code refresh"} {
		t.Run(mode, func(t *testing.T) {
			issuer := oidctest.New(t)
			cfg := api.AuthConfig{Issuer: issuer.URL, ClientID: "device-cli", CLICodeClientID: "code-cli", CLISignIn: "code", CLIToken: "access_token", Scopes: []string{"openid"}}
			if mode == "removed code client" {
				cfg.CLICodeClientID = "new-code-cli"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/config":
					_ = json.NewEncoder(w).Encode(cfg)
				case "/v1/whoami":
					if r.Header.Get("Authorization") != "Bearer access-sentinel" {
						t.Error("missing identity confirmation bearer")
					}
					fmt.Fprint(w, `{"authenticated":true,"actor":"pat"}`)
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			c := &credentials{dir: func() (string, error) { return dir, nil }}
			path, err := c.path(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			cachedClient := "device-cli"
			noBrowser := mode == "code cache no browser" || mode == "failed code refresh" || mode == "unrelated client" || mode == "removed code client" || mode == "changed issuer"
			if noBrowser {
				cachedClient = "code-cli"
			}
			if mode == "unrelated client" {
				cachedClient = "other-cli"
			}
			cachedIssuer := issuer.URL
			if mode == "changed issuer" {
				cachedIssuer = "https://other.example.com"
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeToken(path, cachedToken{Server: serverKey(server.URL), Issuer: cachedIssuer, Client: cachedClient, Kind: "access_token", Endpoint: issuer.URL + "/token", Expiry: time.Now().Add(time.Hour), Tokens: oidc.Tokens{Access: "cached-sentinel", Refresh: "refresh-sentinel"}}); err != nil {
				t.Fatal(err)
			}
			var refreshes, exchanges, devices atomic.Int32
			var nonce string
			issuer.Device = func(url.Values) map[string]any {
				devices.Add(1)
				return map[string]any{"device_code": "device-sentinel", "user_code": "EXAMPLE", "verification_uri": issuer.URL + "/verify", "expires_in": 600}
			}
			failed := strings.HasPrefix(mode, "failed")
			eligible := mode == "device cache" || mode == "code cache no browser" || failed
			issuer.Token = func(form url.Values) map[string]any {
				switch form.Get("grant_type") {
				case "refresh_token":
					refreshes.Add(1)
					if form.Get("client_id") != cachedClient || !eligible {
						t.Error("refreshed ineligible/wrong client")
					}
					if failed {
						return map[string]any{"error": "invalid_grant"}
					}
				case "authorization_code":
					exchanges.Add(1)
					if mode != "failed device refresh" || form.Get("client_id") != "code-cli" {
						t.Error("wrong fresh code client")
					}
					return map[string]any{"access_token": "access-sentinel", "id_token": oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "code-cli", "sub": "pat", "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}), "expires_in": 3600}
				default:
					if !noBrowser || form.Get("client_id") != "device-cli" {
						t.Error("wrong fresh device client")
					}
				}
				return map[string]any{"access_token": "access-sentinel", "refresh_token": "rotated-sentinel", "expires_in": 3600}
			}
			var out, errOut bytes.Buffer
			binds, launches := 0, 0
			deps := Deps{ConfigDir: dir, Getenv: func(string) string { return "" }, Wait: func(context.Context, time.Duration) error { return nil },
				ListenLoopback: func() (net.Listener, error) { binds++; return net.Listen("tcp4", "127.0.0.1:0") },
				OpenBrowser: func(target string) error {
					launches++
					if mode != "failed device refresh" {
						t.Error("unexpected browser launch")
						return errors.New("unexpected launch")
					}
					u, err := url.Parse(target)
					if err != nil {
						return err
					}
					q := u.Query()
					nonce = q.Get("nonce")
					resp, err := http.Get(q.Get("redirect_uri") + "?" + url.Values{"state": {q.Get("state")}, "code": {"code-sentinel"}}.Encode())
					if err != nil {
						return err
					}
					resp.Body.Close()
					return nil
				},
			}
			args := []string{"login", "--server", server.URL}
			if noBrowser {
				args = append(args, "--no-browser")
			}
			if code := RunWithDeps(t.Context(), args, &out, &errOut, deps); code != 0 {
				t.Fatalf("exit=%d %s", code, errOut.String())
			}
			wantRefresh := int32(0)
			if eligible {
				wantRefresh = 1
			}
			if refreshes.Load() != wantRefresh {
				t.Fatalf("refresh count %d", refreshes.Load())
			}
			if eligible && !failed && (binds != 0 || launches != 0 || devices.Load() != 0 || exchanges.Load() != 0 || errOut.Len() != 0) {
				t.Fatalf("refresh started fresh flow: %s", errOut.String())
			}
			if mode == "failed device refresh" && (binds != 1 || launches != 1 || exchanges.Load() != 1 || devices.Load() != 0) {
				t.Fatal("failed refresh did not select code flow")
			}
			if noBrowser && (!eligible || failed) && devices.Load() != 1 {
				t.Fatal("missing device fallback")
			}
			stored, err := readToken(path, server.URL)
			if err != nil {
				t.Fatal(err)
			}
			wantClient := cachedClient
			if !eligible || failed {
				wantClient = "device-cli"
				if !noBrowser {
					wantClient = "code-cli"
				}
			}
			if stored.Client != wantClient {
				t.Fatal("wrong persisted client")
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("unsafe cache mode")
			}
			for _, secret := range []string{"access-sentinel", "refresh-sentinel", "rotated-sentinel", "code-sentinel"} {
				if strings.Contains(out.String()+errOut.String(), secret) {
					t.Fatal("secret leaked")
				}
			}
		})
	}
}

func TestLoginContextError(t *testing.T) {
	if err := loginContextError(fmt.Errorf("exchange: %w", context.DeadlineExceeded)); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "sign-in timed out") {
		t.Fatal(err)
	}
	if err := loginContextError(context.Canceled); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
		t.Fatal(err)
	}
}
