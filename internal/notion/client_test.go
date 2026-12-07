package notion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testSource = "00000000-0000-0000-0000-000000000001"
const testPage = "00000000-0000-0000-0000-000000000002"
const testUser = "00000000-0000-0000-0000-000000000003"
const testToken = "notion_secret_for_test"

type object = map[string]any

func testJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func testClient(t *testing.T, handler http.HandlerFunc) Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("Notion-Version") != "2025-09-03" || r.Header.Get("Accept") != "application/json" ||
			((r.Method == "PATCH" || r.Method == "POST") && r.Header.Get("Content-Type") != "application/json") {
			t.Error("incorrect Notion request headers")
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return Client{BaseURL: server.URL, Token: testToken}
}

func TestRequestRetryRefusesRedirectAndHidesToken(t *testing.T) {
	calls := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case r.URL.Path != "/page":
			t.Error("followed redirect")
			w.WriteHeader(500)
		case calls == 1:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
		default:
			w.Header().Set("Location", "/"+testToken)
			w.WriteHeader(307)
			fmt.Fprint(w, testToken)
		}
	})
	client.Wait = func(_ context.Context, delay time.Duration) error {
		if delay != 3*time.Second {
			t.Errorf("retry delay: %v", delay)
		}
		return nil
	}
	var result object
	err := client.request(t.Context(), "GET", "page", nil, nil, &result)
	if err == nil || strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "307") || calls != 2 {
		t.Fatal(err, calls)
	}
}

func TestSourceResolvesDatabaseWithExactlyOneDataSource(t *testing.T) {
	for _, count := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			const database = "00000000-0000-0000-0000-00000000000a"
			var calls []string
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/data_sources/" + database:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"code":"object_not_found"}`)
				case "/databases/" + database:
					sources := make([]object, count)
					for index := range sources {
						sources[index] = object{"id": testSource}
					}
					testJSON(w, object{"object": "database", "data_sources": sources})
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
				default:
					t.Errorf("unexpected request: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			id, _, err := client.source(t.Context(), strings.ToUpper(compactID(database)))
			if count == 1 {
				if id != testSource || err != nil || len(calls) != 3 || calls[2] != "GET /data_sources/"+testSource {
					t.Fatal(id, err, calls)
				}
			} else if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("has %d data sources", count)) || len(calls) != 2 {
				t.Fatal(err, calls)
			}
		})
	}
}
