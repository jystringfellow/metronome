package oidc_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/oidc"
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
