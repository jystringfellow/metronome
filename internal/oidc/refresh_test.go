package oidc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestRefreshErrorClassification(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		body      string
		transient bool
	}{
		{"server_error", 200, `{"error":"server_error","error_description":"secret detail"}`, true},
		{"temporarily_unavailable", 503, `{"error":"temporarily_unavailable"}`, true},
		{"HTTP 500", 500, `oops`, true},
		{"HTTP 502", 502, ``, true},
		{"HTTP 429", 429, ``, true},
		{"invalid_grant", 400, `{"error":"invalid_grant","error_description":"secret detail"}`, false},
		{"invalid_grant on 500", 500, `{"error":"invalid_grant"}`, false},
		{"HTTP 401", 401, ``, false},
		{"HTTP 403", 403, ``, false},
		{"HTTP 404", 404, ``, false},
		{"malformed 200", 200, `not json`, true},
		{"oversized 200", 200, `{"access_token":"` + strings.Repeat("a", 1<<20) + `"}`, true},
		{"oversized 400", 400, `<html>` + strings.Repeat("a", 1<<20) + `</html>`, false},
		{"oversized 404", 404, `<html>` + strings.Repeat("a", 1<<20) + `</html>`, false},
		{"wrongly typed 200", 200, `{"access_token":5}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			_, err := oidc.Refresh(t.Context(), server.URL, "example-client", "example-refresh")
			if err == nil || oidc.Transient(err) != test.transient {
				t.Fatalf("Transient(%v) = %t, want %t", err, oidc.Transient(err), test.transient)
			}
			if got := err.Error(); got == "secret detail" || len(got) > 40 {
				t.Fatalf("error exposes issuer text: %q", got)
			}
		})
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	if _, err := oidc.Refresh(t.Context(), url, "example-client", "example-refresh"); !oidc.Transient(err) || !errors.Is(err, oidc.ErrUnavailable) {
		t.Fatalf("network failure: %v", err)
	}
	if oidc.Transient(context.Canceled) || oidc.Transient(nil) {
		t.Fatal("unrelated errors are not transient")
	}
}

func TestRefreshBodyFailures(t *testing.T) {
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":`))
	}))
	defer truncated.Close()
	if _, err := oidc.Refresh(t.Context(), truncated.URL, "example-client", "example-refresh"); !oidc.Transient(err) || !errors.Is(err, oidc.ErrUnavailable) {
		t.Fatalf("body cut short: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":`))
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		cancel()
		<-r.Context().Done()
	}))
	defer held.Close()
	if _, err := oidc.Refresh(ctx, held.URL, "example-client", "example-refresh"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while reading the body: %v", err)
	}
}

func TestVerifyRefreshed(t *testing.T) {
	issuer := oidctest.New(t)
	verifier := &oidc.IDTokenVerifier{Keys: &oidc.KeySet{Issuer: issuer.URL}, ClientID: "board"}
	claims := func(change func(map[string]any)) string {
		c := map[string]any{"iss": issuer.URL, "aud": "board", "sub": "user-sub", "exp": time.Now().Add(time.Hour).Unix()}
		if change != nil {
			change(c)
		}
		return oidctest.Sign(t, "RS256", "first", c)
	}
	if _, err := verifier.VerifyRefreshed(t.Context(), claims(nil), "user-sub", ""); err != nil {
		t.Fatalf("token without nonce: %v", err)
	}
	if _, err := verifier.VerifyRefreshed(t.Context(), oidctest.Sign(t, "ES256", "ec", map[string]any{"iss": issuer.URL, "aud": []string{"board"}, "sub": "user-sub", "exp": time.Now().Add(time.Hour).Unix()}), "user-sub", ""); err != nil {
		t.Fatalf("ES256 token: %v", err)
	}
	for name, test := range map[string]struct {
		raw, subject, access string
	}{
		"wrong subject":     {claims(nil), "other-sub", ""},
		"empty expected":    {claims(nil), "", ""},
		"missing subject":   {claims(func(c map[string]any) { delete(c, "sub") }), "user-sub", ""},
		"wrong audience":    {claims(func(c map[string]any) { c["aud"] = "other" }), "user-sub", ""},
		"wrong issuer":      {claims(func(c map[string]any) { c["iss"] = "https://other.example.com" }), "user-sub", ""},
		"wrong azp":         {claims(func(c map[string]any) { c["azp"] = "other" }), "user-sub", ""},
		"expired":           {claims(func(c map[string]any) { c["exp"] = time.Now().Add(-2 * time.Minute).Unix() }), "user-sub", ""},
		"not yet valid":     {claims(func(c map[string]any) { c["nbf"] = time.Now().Add(5 * time.Minute).Unix() }), "user-sub", ""},
		"wrong at_hash":     {claims(func(c map[string]any) { c["at_hash"] = "AAAA" }), "user-sub", "access"},
		"at_hash no access": {claims(func(c map[string]any) { c["at_hash"] = "AAAA" }), "user-sub", ""},
	} {
		if _, err := verifier.VerifyRefreshed(t.Context(), test.raw, test.subject, test.access); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
