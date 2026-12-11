package api_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc"
)

func TestAuthRouteTable(t *testing.T) {
	t.Run("auto merge routes refuse run tokens", checkAutoMergeRoutesRejectRunTokens)
	eng, storage := boardEngine(t)
	branding := boardBrand()
	branding.Theme = []byte(":root { --accent: red; }")
	public := map[string]int{
		"/": 200, "/items/I1": 200, "/favicon.svg": 200,
		"/brand/logo": 200, "/brand/logo-dark": 200, "/brand/favicon": 200, "/brand/theme.css": 200,
		"/v1/auth/config": 200, "/healthz": 200, "/readyz": 200,
		"/ui-v2": 301, "/ui-v2/": 301, "/ui-v2/items/I1": 301,
	}
	for _, asset := range boardAssetPaths(t) {
		public[asset] = 200
	}
	reads := map[string]bool{"/v1/board": true, "/v1/events": true, "/v1/workstreams": true, "/v1/team-notify/unroutable": true}
	localOnly := map[string]string{
		"/v1/runs/sample/dispatch-tokens":                            http.MethodPost,
		"/v1/runs/sample/remote-task":                                http.MethodPost,
		"/v1/workstreams/sample/dispatchers/sample/recoverable-runs": http.MethodGet,
	}
	localRoute := func(method, target string) bool {
		return localOnly[target] == method || method == http.MethodHead && localOnly[target] == http.MethodGet
	}
	blocked := []string{"/board.js", "/board.css", "/ui-v2/assets/index.js", "/ui-v2/assets/index.css",
		"/assets/x", "/items/", "/items/I1/extra", "/items/..", "/items/../v1/inbox/pat", "/items/I1%2Fx",
		"/ui-v2/assets/x", "/ui-v2/items/", "/ui-v2/items/I1/extra", "/ui-v2/items/..",
		"/ui-v2/../v1/whoami", "/ui-v2/items/I1%2Fx", "/nope"}

	type route struct{ method, target string }
	var routes []route
	seen := map[string]bool{}
	wildcard := regexp.MustCompile(`\{[^}]+\}`)
	for _, pattern := range api.RoutePatterns(eng, branding) {
		if seen[pattern] {
			t.Fatalf("duplicate pattern %q", pattern)
		}
		seen[pattern] = true
		method, target, specified := strings.Cut(pattern, " ")
		if !specified {
			if strings.HasPrefix(pattern, "/v1/") {
				t.Fatalf("API pattern %q has no method", pattern)
			}
			method, target = "", pattern
		}
		target = wildcard.ReplaceAllString(strings.ReplaceAll(target, "{$}", ""), "sample")
		switch pattern {
		case "GET /items/{id}":
			public[target] = 200
		case "GET /ui-v2/items/{id}":
			public[target] = 301
		}
		routes = append(routes, route{method, target})
	}
	routes = append(routes, route{http.MethodPost, "/v1/github/auto-merge-hold-expire"}, route{http.MethodPost, "/v1/slices/sample/auto-merge/veto"}, route{http.MethodPost, "/v1/slices/sample/auto-merge/veto/clear"})
	for _, pattern := range []string{"POST /v1/github/triage-ask", "POST /v1/github/triage-ask-cleared", "POST /v1/github/auto-merge-start", "POST /v1/github/auto-merge-result", "POST /v1/repos/rename", "POST /v1/criteria/revise", "POST /v1/github/criteria-synced", "POST /v1/slices/{id}/drop"} {
		if !seen[pattern] {
			t.Errorf("missing required write route %s", pattern)
		}
	}
	management := []string{"GET /owners", "POST /owners/add", "POST /owners/remove", "GET /members", "POST /members/add", "POST /members/remove"}
	for _, kind := range []string{"/sources", "/dispatchers", "/publishers"} {
		management = append(management, "GET "+kind, "POST "+kind, "POST "+kind+"/{loop}", "POST "+kind+"/{loop}/remove")
	}
	management = append(management, "POST /dispatchers/{loop}/pause", "POST /dispatchers/{loop}/resume", "GET /dispatchers/{loop}/status", "POST /publishers/{loop}/pause", "POST /publishers/{loop}/resume")
	for _, pattern := range management {
		method, suffix, _ := strings.Cut(pattern, " ")
		full := method + " /v1/workstreams/{name}" + suffix
		if !seen[full] {
			t.Errorf("missing recorded management pattern %q", full)
		}
	}

	for _, anonymous := range []bool{false, true} {
		t.Run(fmt.Sprintf("anonymous=%t", anonymous), func(t *testing.T) {
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: anonymous})
			svc.Brand(branding)
			svc.Ready(eng, storage)
			check := func(method, target, auth string, want int) {
				t.Helper()
				for _, cookie := range []bool{false, true} {
					req := httptest.NewRequest(method, target, nil)
					if auth != "" {
						req.Header.Set("Authorization", auth)
					}
					if cookie {
						req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale"})
					}
					rec := httptest.NewRecorder()
					before := eng.LastSeq()
					svc.ServeHTTP(rec, req)
					if (want == 401 || want == 403) && eng.LastSeq() != before {
						t.Fatalf("refused %s %s mutated the event log", method, target)
					}
					if rec.Code != want || len(rec.Result().Cookies()) != 0 {
						t.Errorf("%s %s (Authorization %q, cookie=%v): %d, want %d and no Set-Cookie", method, target, auth, cookie, rec.Code, want)
					}
				}
			}
			paths := map[string]bool{}
			for target := range public {
				paths[target] = true
			}
			for _, target := range blocked {
				paths[target] = true
			}
			for target := range reads {
				paths[target] = true
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					check(method, target, "Bearer invalid", 401)
					check(method, target, "Basic invalid", 401)
				}
			}
			for _, row := range routes {
				paths[row.target] = true
				if !strings.HasPrefix(row.target, "/v1/") {
					continue
				}
				want := 401
				if anonymous && reads[row.target] && (row.method == http.MethodGet || row.method == http.MethodHead) {
					want = 200
				}
				if localRoute(row.method, row.target) {
					want = 403
				}
				check(row.method, row.target, "", want)
			}
			for target := range paths {
				want := 401
				if status, ok := public[target]; ok {
					want = status
				} else if anonymous && reads[target] {
					want = 200
				}
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					if localRoute(method, target) {
						check(method, target, "", 403)
					} else {
						check(method, target, "", want)
					}
				}
				for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
					if localRoute(method, target) {
						check(method, target, "", 403)
					} else {
						check(method, target, "", 401)
					}
				}
			}
			for _, target := range []string{sessionStart, sessionPoll, sessionSignOut, sessionCallback} {
				for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions, http.MethodTrace, http.MethodConnect} {
					check(method, target, "", 404)
				}
			}
			svc.Bootstrap(eng, storage)
			check(http.MethodGet, "/readyz", "", 503)
		})
	}
}

func TestAuthConfigBoardSignIn(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, test := range []struct {
		name    string
		options api.AuthOptions
		want    string
	}{
		{"board off", api.AuthOptions{BoardClientID: "board-web", BoardAutoSignIn: true}, `"browser_sessions":false}`},
		{"device", api.AuthOptions{BoardOrigin: "https://board.example.com", BoardAutoSignIn: true}, `"browser_sessions":true,"board_sign_in":"device"}`},
		{"redirect", api.AuthOptions{BoardOrigin: "https://board.example.com", BoardClientID: "board-web"}, `"browser_sessions":true,"board_sign_in":"redirect"}`},
		{"redirect with auto sign-in", api.AuthOptions{BoardOrigin: "https://board.example.com", BoardClientID: "board-web", BoardAutoSignIn: true}, `"browser_sessions":true,"board_sign_in":"redirect","board_auto_sign_in":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.options.Authenticator = oidc.Issuers{}
			test.options.Config = api.AuthConfig{Issuer: "https://issuer.example.com", Audience: "metronome", CLIToken: "access_token"}
			svc := api.NewService(test.options)
			svc.Ready(eng, storage)
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/config", nil))
			if rec.Code != 200 || !strings.HasSuffix(strings.TrimSpace(rec.Body.String()), test.want) || strings.Contains(rec.Body.String(), "board-web") {
				t.Fatalf("auth config %d: %s, want suffix %s", rec.Code, rec.Body, test.want)
			}
		})
	}
}

func TestAuthConfigInstanceID(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, board := range []string{"", "device", "redirect"} {
		t.Run(board, func(t *testing.T) {
			options := api.AuthOptions{Authenticator: oidc.Issuers{}, Config: api.AuthConfig{InstanceID: "supplied"}}
			if board != "" {
				options.BoardOrigin = "https://board.example.com"
			}
			if board == "redirect" {
				options.BoardClientID = "board-web"
			}
			ids := map[string]bool{}
			for range 3 {
				service := api.NewService(options)
				read := func() string {
					t.Helper()
					rec := httptest.NewRecorder()
					service.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/auth/config", nil))
					var config api.AuthConfig
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &config) != nil || rec.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("config: %d %s", rec.Code, rec.Body)
					}
					raw, err := hex.DecodeString(config.InstanceID)
					if err != nil || len(raw) != 16 {
						t.Fatalf("instance ID %q is not 128 bits", config.InstanceID)
					}
					return config.InstanceID
				}
				id := read()
				service.Bootstrap(eng, storage)
				if read() != id {
					t.Fatal("ID changed during bootstrap")
				}
				service.Ready(eng, storage)
				if read() != id || read() != id {
					t.Fatal("ID changed on ready service")
				}
				if ids[id] {
					t.Fatal("new Service reused instance ID")
				}
				ids[id] = true
			}
		})
	}
	off := api.NewService(api.AuthOptions{Config: api.AuthConfig{InstanceID: "supplied"}})
	off.Ready(eng, storage)
	for _, test := range []struct {
		path   string
		status int
	}{{"/v1/auth/config", 404}, {"/v1/whoami", 200}} {
		rec := httptest.NewRecorder()
		off.ServeHTTP(rec, httptest.NewRequest("GET", test.path, nil))
		if rec.Code != test.status || strings.Contains(rec.Body.String(), "instance_id") {
			t.Fatalf("auth off: %d %s", rec.Code, rec.Body)
		}
	}
}

func TestAuthConfigCLIFlowAndHint(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, tc := range []struct{ name, client, flow, code, hint, param, wantFlow, wantCode, wantParam string }{
		{name: "device default", client: "device-cli", wantFlow: "device"},
		{name: "dual flow", client: "device-cli", flow: "code", wantFlow: "code", wantCode: "device-cli"},
		{name: "separate client", client: "device-cli", code: "code-cli", wantFlow: "code", wantCode: "code-cli"},
		{name: "board only"},
		{name: "keycloak hint", client: "device-cli", hint: "example", wantFlow: "device", wantParam: "kc_idp_hint"},
		{name: "custom hint", client: "device-cli", hint: "example", param: "domain_hint", wantFlow: "device", wantParam: "domain_hint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, BoardOrigin: "https://board.example.com", BoardClientID: "private-board-client",
				Config: api.AuthConfig{Issuer: "https://issuer.example.com/realms/acme", ClientID: tc.client, CLISignIn: tc.flow, CLICodeClientID: tc.code, IDPHint: tc.hint, IDPHintParam: tc.param}})
			svc.Ready(eng, storage)
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/auth/config", nil))
			var cfg api.AuthConfig
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &cfg) != nil {
				t.Fatalf("config: %d %s", rec.Code, rec.Body.String())
			}
			if cfg.CLISignIn != tc.wantFlow || cfg.CLICodeClientID != tc.wantCode || cfg.IDPHint != tc.hint || cfg.IDPHintParam != tc.wantParam {
				t.Fatalf("wrong config: %+v", cfg)
			}
			if strings.Contains(rec.Body.String(), "private-board-client") || strings.Contains(rec.Body.String(), "board_client_id") {
				t.Fatal("board client exposed")
			}
			if tc.hint == "" && strings.Contains(rec.Body.String(), "idp_hint") {
				t.Fatal("unset hint exposed")
			}
		})
	}
}
