package oidc_test

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestPKCEChallenge(t *testing.T) {
	// RFC 7636 appendix B.
	if got := oidc.PKCEChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("challenge = %q", got)
	}
	first, second := oidc.NewPKCEVerifier(), oidc.NewPKCEVerifier()
	if len(first) != 43 || first == second {
		t.Fatalf("verifiers %q, %q", first, second)
	}
}

func TestAuthorizeURL(t *testing.T) {
	request := oidc.AuthorizeRequest{ClientID: "board-web", RedirectURI: "https://board.example.com/v1/session/callback",
		State: "example-state", Nonce: "example-nonce", Challenge: "example-challenge", Scopes: []string{"openid", "offline_access", "email"}}
	for _, endpoint := range []string{"", "http://issuer.example.com/authorize", "https://issuer.example.com/authorize#fragment", "https://user@issuer.example.com/authorize", "not a URL"} {
		if _, err := oidc.AuthorizeURL(oidc.Discovery{Authorization: endpoint}, request); err == nil {
			t.Errorf("accepted authorization endpoint %q", endpoint)
		}
	}
	endpoint := "https://issuer.example.com/authorize?tenant=acme&foo=bar&client_id=other&state=old&scope=admin&response_type=token&redirect_uri=https://elsewhere.example.com&prompt=login&response_mode=fragment&nonce=old&code_challenge_method=plain"
	want := url.Values{
		"tenant": {"acme"}, "foo": {"bar"}, "client_id": {"board-web"}, "state": {"example-state"}, "scope": {"openid email"},
		"response_type": {"code"}, "response_mode": {"query"}, "redirect_uri": {request.RedirectURI}, "nonce": {"example-nonce"},
		"code_challenge": {"example-challenge"}, "code_challenge_method": {"S256"},
	}
	for _, silent := range []bool{false, true} {
		request.Silent = silent
		raw, err := oidc.AuthorizeURL(oidc.Discovery{Authorization: endpoint}, request)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != "issuer.example.com" || u.Path != "/authorize" {
			t.Fatalf("authorization URL %q: %v", raw, err)
		}
		expected := maps.Clone(want)
		if silent {
			expected["prompt"] = []string{"none"}
		}
		if got := u.Query(); !maps.EqualFunc(got, expected, slices.Equal) {
			t.Fatalf("silent=%t query = %v, want %v", silent, got, expected)
		}
	}
}

func TestExchangeAuthCode(t *testing.T) {
	i := oidctest.New(t)
	var form url.Values
	i.Token = func(values url.Values) map[string]any {
		form = values
		return map[string]any{"access_token": "example-access", "id_token": "example-id", "expires_in": 60}
	}
	tokens, err := oidc.ExchangeAuthCode(t.Context(), i.URL+"/token", "board-web", "example-code", "https://board.example.com/v1/session/callback", "example-verifier")
	if err != nil || tokens.Access != "example-access" || tokens.ID != "example-id" {
		t.Fatalf("tokens = %+v, %v", tokens, err)
	}
	want := url.Values{"grant_type": {"authorization_code"}, "code": {"example-code"}, "redirect_uri": {"https://board.example.com/v1/session/callback"},
		"client_id": {"board-web"}, "code_verifier": {"example-verifier"}}
	if !maps.EqualFunc(form, want, slices.Equal) {
		t.Fatalf("token form = %v", form)
	}
	i.Token = func(values url.Values) map[string]any {
		return map[string]any{"error": "invalid_grant", "error_description": "bad " + values.Get("code") + " " + values.Get("code_verifier")}
	}
	_, err = oidc.ExchangeAuthCode(t.Context(), i.URL+"/token", "board-web", "example-code", "https://board.example.com/v1/session/callback", "example-verifier")
	if err == nil || err.Error() != "invalid_grant" {
		t.Fatalf("exchange error leaked or changed: %v", err)
	}
	i.Token = func(url.Values) map[string]any {
		return map[string]any{"error": "custom", "error_description": "example-code"}
	}
	_, err = oidc.ExchangeAuthCode(t.Context(), i.URL+"/token", "board-web", "example-code", "https://board.example.com/v1/session/callback", "example-verifier")
	if err == nil || strings.Contains(err.Error(), "example-code") || strings.Contains(err.Error(), "example-verifier") {
		t.Fatalf("exchange error leaked: %v", err)
	}
}

func atHash(access string) string {
	sum := sha256.Sum256([]byte(access))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func TestIDTokenVerifier(t *testing.T) {
	i := oidctest.New(t)
	now := time.Now()
	v := &oidc.IDTokenVerifier{Keys: &oidc.KeySet{Issuer: i.URL, Now: func() time.Time { return now }}, ClientID: "board-web"}
	base := func() map[string]any {
		return map[string]any{"iss": i.URL, "aud": "board-web", "sub": "pat-id", "nonce": "example-nonce", "exp": now.Add(time.Hour).Unix(),
			"at_hash": atHash("example-access")}
	}
	for _, test := range []struct {
		name          string
		alg           string
		change        func(map[string]any)
		nonce, access string
		want          string
	}{
		{name: "valid"},
		{name: "valid ES256", alg: "ES256"},
		{name: "valid azp", change: func(c map[string]any) { c["azp"] = "board-web" }},
		{name: "valid multiple audiences", change: func(c map[string]any) { c["aud"] = []string{"board-web", "metronome"}; c["azp"] = "board-web" }},
		{name: "no at_hash", change: func(c map[string]any) { delete(c, "at_hash") }, access: "-"},
		{name: "wrong issuer", change: func(c map[string]any) { c["iss"] = "https://issuer.example.com" }, want: "wrong issuer"},
		{name: "wrong audience", change: func(c map[string]any) { c["aud"] = "metronome" }, want: "wrong audience"},
		{name: "expired", change: func(c map[string]any) { c["exp"] = now.Add(-2 * time.Minute).Unix() }, want: "expired"},
		{name: "not yet valid", change: func(c map[string]any) { c["nbf"] = now.Add(2 * time.Minute).Unix() }, want: "not yet valid"},
		{name: "alg none", alg: "none", want: "unsupported"},
		{name: "alg HS256", alg: "HS256", want: "unsupported"},
		{name: "wrong azp", change: func(c map[string]any) { c["azp"] = "other" }, want: "authorized party"},
		{name: "empty azp", change: func(c map[string]any) { c["azp"] = "" }, want: "authorized party"},
		{name: "number azp", change: func(c map[string]any) { c["azp"] = 7 }, want: "authorized party"},
		{name: "multiple audiences without azp", change: func(c map[string]any) { c["aud"] = []string{"board-web", "metronome"} }, want: "authorized party"},
		{name: "wrong nonce", nonce: "other", want: "nonce"},
		{name: "empty expected nonce", nonce: "-", change: func(c map[string]any) { c["nonce"] = "" }, want: "nonce"},
		{name: "missing nonce", change: func(c map[string]any) { delete(c, "nonce") }, want: "nonce"},
		{name: "empty subject", change: func(c map[string]any) { c["sub"] = "" }, want: "subject"},
		{name: "at_hash mismatch", access: "other-access", want: "access token hash"},
		{name: "at_hash without access token", access: "-", want: "access token hash"},
		{name: "non-string at_hash", change: func(c map[string]any) { c["at_hash"] = 1 }, want: "access token hash"},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := base()
			if test.change != nil {
				test.change(claims)
			}
			alg, kid := test.alg, "first"
			if alg == "" {
				alg = "RS256"
			}
			if alg == "ES256" {
				kid = "ec"
			}
			nonce, access := "example-nonce", "example-access"
			if test.nonce != "" {
				nonce = strings.TrimPrefix(test.nonce, "-")
			}
			if test.access != "" {
				access = strings.TrimPrefix(test.access, "-")
			}
			got, err := v.Verify(t.Context(), oidctest.Sign(t, alg, kid, claims), nonce, access)
			if test.want == "" {
				if err != nil || got.Text("sub") != "pat-id" {
					t.Fatalf("Verify = %v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Verify error = %v, want %q", err, test.want)
			}
		})
	}
	var unset *oidc.IDTokenVerifier
	if _, err := unset.Verify(t.Context(), oidctest.Sign(t, "RS256", "first", base()), "example-nonce", "example-access"); err == nil {
		t.Fatal("unset verifier accepted a token")
	}
}

func TestAuthorizeURLCLIAndHints(t *testing.T) {
	for _, test := range []struct {
		issuer, hint, param, want string
		invalid                   bool
	}{
		{issuer: "https://issuer.example.com/realms/acme", hint: "example", want: "kc_idp_hint"},
		{issuer: "https://issuer.example.com/auth/realms/acme", hint: "example", want: "kc_idp_hint"},
		{issuer: "https://issuer.example.com", hint: "example", param: "domain_hint", want: "domain_hint"},
		{issuer: "https://issuer.example.com"},
		{issuer: "https://issuer.example.com", hint: "example", invalid: true},
		{issuer: "https://issuer.example.com", param: "domain_hint", invalid: true},
		{issuer: "https://issuer.example.com", hint: " \t", param: "domain_hint", invalid: true},
		{issuer: "https://issuer.example.com", hint: "example\n", param: "domain_hint", invalid: true},
	} {
		for _, offline := range []bool{false, true} {
			req := oidc.AuthorizeRequest{Scopes: []string{"openid", "offline_access"}, AllowOfflineAccess: offline, IDPHint: test.hint, IDPHintParam: test.param}
			raw, err := oidc.AuthorizeURL(oidc.Discovery{Issuer: test.issuer, Authorization: "https://issuer.example.com/authorize?tenant=acme"}, req)
			if (err != nil) != test.invalid {
				t.Fatalf("unexpected hint validation: %v", err)
			}
			if err != nil {
				continue
			}
			u, _ := url.Parse(raw)
			wantScope := "openid"
			if offline {
				wantScope += " offline_access"
			}
			q := u.Query()
			if q.Get("scope") != wantScope || q.Get("tenant") != "acme" {
				t.Fatal("scope or endpoint fields lost")
			}
			if test.want != "" && q.Get(test.want) != test.hint {
				t.Fatal("hint not forwarded")
			}
			if test.want == "" && (q.Has("kc_idp_hint") || q.Has("domain_hint")) {
				t.Fatal("unexpected hint")
			}
		}
	}
	for _, param := range []string{"response_type", "response_mode", "client_id", "redirect_uri", "scope", "state", "nonce", "code_challenge", "code_challenge_method", "prompt", "code_verifier", "client_secret", "STATE", "bad&name", "request", "REQUEST", "request_uri", "REQUEST_URI", "id_token_hint", "ID_TOKEN_HINT", "login_hint", "LOGIN_HINT", "claims", "CLAIMS"} {
		if _, err := oidc.ResolveIDPHintParam("https://issuer.example.com", "example", param); err == nil {
			t.Errorf("accepted reserved or invalid param %s", param)
		}
		if _, err := oidc.AuthorizeURL(oidc.Discovery{Issuer: "https://issuer.example.com", Authorization: "https://issuer.example.com/authorize"}, oidc.AuthorizeRequest{IDPHint: "example", IDPHintParam: param}); err == nil {
			t.Errorf("authorization accepted reserved or invalid hint param %s", param)
		}
	}
	for _, issuer := range []string{"https://issuer.example.com/realms", "https://issuer.example.com/realms/", "https://issuer.example.com/realms/acme/extra"} {
		if oidc.IsKeycloakIssuer(issuer) {
			t.Errorf("misidentified Keycloak issuer %s", issuer)
		}
	}
}

func TestAuthorizeURLEndpointErrors(t *testing.T) {
	for _, endpoint := range []string{"", "https://issuer.example.com/authorize?bad=%zz", "https://issuer.example.com/authorize?bad=one;two", "ftp://issuer.example.com/authorize"} {
		if _, err := oidc.AuthorizeURL(oidc.Discovery{Authorization: endpoint}, oidc.AuthorizeRequest{}); !errors.Is(err, oidc.ErrAuthorizationEndpoint) {
			t.Fatalf("endpoint error = %v", err)
		}
	}
	if _, err := oidc.AuthorizeURL(oidc.Discovery{Issuer: "https://issuer.example.com", Authorization: "https://issuer.example.com/authorize"}, oidc.AuthorizeRequest{IDPHint: "example", IDPHintParam: "state"}); err == nil || errors.Is(err, oidc.ErrAuthorizationEndpoint) {
		t.Fatalf("hint error = %v", err)
	}
}
