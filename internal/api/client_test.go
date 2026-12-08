package api

import (
	"context"
	"fmt"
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
		{http.MethodDelete, "/v1/items/AB?123/extra", "AB?123"},
		{http.MethodHead, "/v1/items/I1?after=acme/app", "I1?after=acme"},
		{http.MethodPost, "?value/extra", "?value"},
		{http.MethodPost, "/v1/items/I1?", "I1?"},
		{http.MethodPost, "/v1/items/?/extra", "?"},
		{http.MethodPost, "/v1/items/AB?123?456/extra", "AB?123?456"},
		{http.MethodPost, "/v1/items/AB?123/other#value", "other#value"},
		{http.MethodGet, "/v1/items/#/extra", "#"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			for _, tokenConfigured := range []bool{false, true} {
				t.Run(fmt.Sprintf("token=%t", tokenConfigured), func(t *testing.T) {
					for _, baseURL := range []string{"http://example.com", "://invalid"} {
						client := Client{BaseURL: baseURL, HTTP: &http.Client{Transport: rejectPathTestTransport{t}}}
						if tokenConfigured {
							client.Token = func(context.Context) (string, error) {
								t.Fatal("token callback invoked for invalid path")
								return "", nil
							}
						}
						// An unmarshalable body also proves validation runs before serialization.
						err := client.do(context.Background(), tc.method, tc.path, "", make(chan int), nil)
						delimiter := "?"
						if strings.Contains(tc.path, "#") {
							delimiter = "#"
						}
						want := fmt.Sprintf("unescaped %s in request path segment %q", delimiter, tc.segment)
						if err == nil || err.Error() != want {
							t.Fatalf("want %q, got %v", want, err)
						}
					}
				})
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
		"/v1/board?value=acme/app??extra&value=a%2Fb",
	} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != path {
					t.Errorf("expected GET %s, got %s %s", path, r.Method, r.URL.RequestURI())
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			for _, tokenConfigured := range []bool{false, true} {
				t.Run(fmt.Sprintf("token=%t", tokenConfigured), func(t *testing.T) {
					client := Client{BaseURL: server.URL, HTTP: server.Client()}
					if tokenConfigured {
						client.Token = func(context.Context) (string, error) { return "synthetic-token", nil }
					}
					if err := client.Get(context.Background(), path, nil); err != nil {
						t.Fatal(err)
					}
				})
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

func TestClientPreservesEncodedPathSegments(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, encoded := range []string{"%23", "%3F", "%25", "%2F", "%2E", "%2E%2E"} {
			t.Run(method+"/"+encoded, func(t *testing.T) {
				path := "/v1/items/" + encoded + "/action"
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != method || r.URL.RequestURI() != path || r.URL.RawQuery != "" || r.URL.Fragment != "" {
						t.Errorf("request = %s %s", r.Method, r.URL)
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				defer server.Close()
				client := Client{BaseURL: server.URL, HTTP: server.Client(), Token: func(context.Context) (string, error) { return "synthetic-token", nil }}
				if err := client.do(t.Context(), method, path, "", nil, nil); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
