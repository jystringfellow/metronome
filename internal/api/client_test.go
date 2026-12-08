package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type rejectPathTestTransport struct{ t *testing.T }

func (transport rejectPathTestTransport) RoundTrip(*http.Request) (*http.Response, error) {
	transport.t.Fatal("HTTP dispatch invoked for invalid path")
	return nil, nil
}

func TestClientRejectsUnescapedPathDelimiters(t *testing.T) {
	for _, tc := range []struct {
		method, path, segment string
	}{
		{http.MethodGet, "/v1/items/AB#123", "AB#123"},
		{http.MethodGet, "/v1/board?label=AB#123", "board?label=AB#123"},
		{http.MethodPost, "/v1/items/AB#123/release-done", "AB#123"},
		{http.MethodPost, "/v1/items/AB?123/release-done", "AB?123"},
		{http.MethodPut, "/v1/items/AB?123", "AB?123"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			for _, tokenConfigured := range []bool{false, true} {
				client := Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: rejectPathTestTransport{t}}}
				if tokenConfigured {
					client.Token = func(context.Context) (string, error) {
						t.Fatal("token callback invoked for invalid path")
						return "", nil
					}
				}
				err := client.do(context.Background(), tc.method, tc.path, "", nil, nil)
				if err == nil || !strings.Contains(err.Error(), "unescaped") || !strings.Contains(err.Error(), tc.segment) {
					t.Fatalf("expected path error naming %q, got %v", tc.segment, err)
				}
				if strings.Contains(err.Error(), "without HTTPS") || strings.Contains(err.Error(), "refusing to send credentials") {
					t.Fatalf("unexpected credential error: %v", err)
				}
			}
		})
	}
}

func TestClientPreservesGETQueries(t *testing.T) {
	for _, path := range []string{
		"/v1/board?archived=true",
		"/v1/board?workstream=default&label=a%2Fb",
		"/v1/team-notify/unroutable?after=acme%2Fapp%2320",
		"/v1/runs/R1/brief?review_page=2",
		"/v1/events?after=0&limit=20",
		"/v1/workstreams/example/publishers/board/batch?limit=100",
		"/v1/workstreams/default/rules?shared=1",
		"/v1/handoffs/preview?from=laptop&to=cloud&workstream=default",
		"/v1/workstreams/default/dispatchers/d1/recoverable-runs?stage=plan",
	} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != path {
					t.Errorf("expected GET %s, got %s %s", path, r.Method, r.URL.RequestURI())
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			client := Client{BaseURL: server.URL, HTTP: server.Client()}
			if err := client.Get(context.Background(), path, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestClientStillRejectsInsecureBearerURL(t *testing.T) {
	client := Client{
		BaseURL: "http://example.com",
		HTTP:    &http.Client{Transport: rejectPathTestTransport{t}},
		Token:   func(context.Context) (string, error) { return "synthetic-token", nil },
	}
	err := client.Get(context.Background(), "/v1/board", nil)
	if err == nil || !strings.Contains(err.Error(), "without HTTPS") {
		t.Fatalf("expected credential refusal, got %v", err)
	}
}
