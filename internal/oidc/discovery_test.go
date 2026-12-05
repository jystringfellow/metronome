package oidc_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestDiscoverOptionalAuthorizationEndpoint(t *testing.T) {
	for _, test := range []struct {
		name  string
		value any
		want  string
	}{
		{name: "missing"},
		{name: "null"},
		{name: "valid", value: "https://example.com/authorize", want: "https://example.com/authorize"},
		{name: "unusable", value: "not a URL", want: "not a URL"},
		{name: "object", value: map[string]string{"endpoint": "example"}},
		{name: "number", value: 42},
		{name: "array", value: []string{"https://example.com/authorize"}},
		{name: "bool", value: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				issuer := "http://" + r.Host
				metadata := map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys", "device_authorization_endpoint": issuer + "/device", "token_endpoint": issuer + "/token"}
				if test.name != "missing" {
					metadata["authorization_endpoint"] = test.value
				}
				_ = json.NewEncoder(w).Encode(metadata)
			}))
			defer server.Close()
			discovery, err := oidc.Discover(t.Context(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			if discovery.Authorization != test.want || discovery.JWKS != server.URL+"/keys" || discovery.Device != server.URL+"/device" || discovery.Token != server.URL+"/token" {
				t.Fatalf("unexpected discovery: %+v", discovery)
			}
		})
	}
}

func TestDeviceAndKeysIgnoreUnusableAuthorizationEndpoint(t *testing.T) {
	for name, value := range map[string]any{"number": 42, "insecure": "http://issuer.example.com/authorize", "array": []string{"x"}, "bool": true} {
		t.Run(name, func(t *testing.T) {
			i := oidctest.New(t)
			i.Discovery = func(metadata map[string]any) { metadata["authorization_endpoint"] = value }
			i.Token = func(url.Values) map[string]any { return map[string]any{"access_token": "example-access"} }
			keys := &oidc.KeySet{Issuer: i.URL}
			if err := keys.Warm(t.Context()); err != nil {
				t.Fatalf("JWKS warm-up refused discovery: %v", err)
			}
			discovery, err := oidc.Discover(t.Context(), i.URL)
			if err != nil {
				t.Fatal(err)
			}
			tokens, err := oidc.DeviceFlow(t.Context(), discovery, "example", []string{"openid"}, func(oidc.Device) {},
				func(context.Context, time.Duration) error { return nil })
			if err != nil || tokens.Access != "example-access" {
				t.Fatalf("device flow: %+v, %v", tokens, err)
			}
			if _, err := oidc.AuthorizeURL(discovery, oidc.AuthorizeRequest{ClientID: "board"}); err == nil {
				t.Fatal("authorization URL built from an unusable endpoint")
			}
		})
	}
}
