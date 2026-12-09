package githubapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func scopedResponse() map[string]any {
	return map[string]any{"token": "opaque-dispatch-secret", "expires_at": time.Now().Add(time.Hour), "permissions": map[string]string{"actions": "read", "metadata": "read"}, "repository_selection": "selected", "repositories": []any{map[string]any{"full_name": "acme/app", "name": "app", "owner": map[string]string{"login": "acme"}}}}
}

func TestScopedTokenValidatesGrantAndScope(t *testing.T) {
	_, vars := fixture(t)
	cases := []struct {
		name   string
		change func(map[string]any)
	}{
		{"valid", func(map[string]any) {}},
		{"all", func(r map[string]any) { r["repository_selection"] = "all" }},
		{"missing selection", func(r map[string]any) { delete(r, "repository_selection") }},
		{"empty repos", func(r map[string]any) { r["repositories"] = []any{} }},
		{"missing repos", func(r map[string]any) { delete(r, "repositories") }},
		{"wrong owner same bare name", func(r map[string]any) { r["repositories"] = []any{map[string]string{"full_name": "example/app"}} }},
		{"missing full name", func(r map[string]any) { r["repositories"] = []any{map[string]string{"name": "app"}} }},
		{"extra", func(r map[string]any) {
			r["repositories"] = []any{map[string]string{"full_name": "acme/app"}, map[string]string{"full_name": "acme/other"}}
		}},
		{"malformed", func(r map[string]any) { r["repositories"] = []any{map[string]string{"full_name": "acme/app/other"}} }},
		{"name disagreement", func(r map[string]any) {
			r["repositories"] = []any{map[string]string{"full_name": "acme/app", "name": "other"}}
		}},
		{"null name", func(r map[string]any) {
			r["repositories"] = []any{map[string]any{"full_name": "acme/app", "name": nil}}
		}},
		{"null owner", func(r map[string]any) {
			r["repositories"] = []any{map[string]any{"full_name": "acme/app", "owner": nil}}
		}},
		{"owner disagreement", func(r map[string]any) {
			r["repositories"] = []any{map[string]any{"full_name": "acme/app", "owner": map[string]string{"login": "example"}}}
		}},
		{"write", func(r map[string]any) { r["permissions"] = map[string]string{"actions": "write"} }},
		{"undeclared", func(r map[string]any) { r["permissions"] = map[string]string{"actions": "read", "contents": "read"} }},
		{"unknown", func(r map[string]any) { r["permissions"] = map[string]string{"actions": "read", "issues": "read"} }},
		{"missing permission", func(r map[string]any) { r["permissions"] = map[string]string{"metadata": "read"} }},
		{"empty permissions", func(r map[string]any) { r["permissions"] = map[string]string{} }},
		{"missing permissions", func(r map[string]any) { delete(r, "permissions") }},
		{"expired", func(r map[string]any) { r["expires_at"] = time.Now().Add(-time.Minute) }},
		{"empty token", func(r map[string]any) { r["token"] = "" }},
		{"newline token", func(r map[string]any) { r["token"] = "secret\nvalue" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"account":{"login":"acme"}}`)
					return
				}
				posts++
				var body struct {
					Repositories []string          `json:"repositories"`
					Permissions  map[string]string `json:"permissions"`
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body.Repositories, []string{"app"}) || !reflect.DeepEqual(body.Permissions, map[string]string{"actions": "read"}) {
					t.Error("incorrect scoped request")
				}
				result := scopedResponse()
				tc.change(result)
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			s := loadFixture(t, vars)
			s.installations[installationKey{"456", Full}] = &installationState{token: "cached-full"}
			token, err := s.ScopedToken(t.Context(), "ACME", []string{"Acme/app", "acme/APP"}, map[string]string{"actions": "read"})
			if tc.name == "valid" {
				if err != nil || token != "opaque-dispatch-secret" || !s.Holds([]byte(token)) || strings.Contains(s.Redact(token), token) {
					t.Fatal("valid token not protected", err)
				}
			} else if err == nil || token != "" || strings.Contains(err.Error(), "opaque-dispatch-secret") {
				t.Fatal("unsafe response accepted", err)
			}
			if posts != 1 || len(s.installations) != 1 || s.installations[installationKey{"456", Full}].token != "cached-full" {
				t.Fatal("scoped mint touched cache or retried")
			}
		})
	}
}

func TestScopedLimitOwnerMismatch(t *testing.T) {
	_, vars := fixture(t)
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(scopedResponse())
			return
		}
		fmt.Fprint(w, `{"account":{"login":"example"}}`)
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"})
	if err == nil || token != "" || posts.Load() != 0 {
		t.Fatal("wrong-owner installation minted for identical repository name")
	}
}

func TestScopedFreshConcurrentAndRetryBudget(t *testing.T) {
	_, vars := fixture(t)
	for _, status := range []int{201, 422, 500, 404} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var posts, lookups atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					lookups.Add(1)
					fmt.Fprint(w, `{"id":456,"account":{"login":"acme"}}`)
					return
				}
				n := posts.Add(1)
				w.WriteHeader(status)
				result := scopedResponse()
				result["token"] = fmt.Sprintf("opaque-token-%d", n)
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			delete(vars, prefix+"INSTALLATION_ID")
			s := loadFixture(t, vars)
			s.Wait = func(context.Context, time.Duration) error { return nil }
			if status == 201 {
				var wg sync.WaitGroup
				for range 4 {
					wg.Go(func() {
						token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"})
						if err != nil || !s.Holds([]byte(token)) {
							t.Error("fresh mint failed", err)
						}
					})
				}
				wg.Wait()
				if posts.Load() != 4 || lookups.Load() != 1 || len(s.issued) != 4 {
					t.Fatal("tokens cached or lookup not synchronized")
				}
			} else {
				token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"})
				want := int32(2)
				if status == 422 {
					want = 1
				}
				if err == nil || token != "" || posts.Load() != want || len(s.issued) != 0 {
					t.Fatal("retry budget or failure policy", posts.Load(), err)
				}
			}
			if len(s.installations) != 0 {
				t.Fatal("dispatch populated installation cache")
			}
		})
	}
}

func TestDispatchPreflightAndAPIURL(t *testing.T) {
	if token, err := (&Source{}).ScopedToken(t.Context(), "aKme", []string{"akme/app"}, map[string]string{"actions": "read"}); err == nil || token != "" {
		t.Fatal("invalid owner accepted before case folding")
	}
	for _, repos := range [][]string{nil, {"acme/app", "error/app"}, {"acme/app", "invalid"}, {"acme/app", "acme/../app"}} {
		if _, _, err := DispatchGroups(repos); err == nil {
			t.Fatal("invalid repositories accepted", repos)
		}
	}
	groups, names, err := DispatchGroups([]string{"Acme/app", "ACME/other"})
	if err != nil || len(groups) != 1 || names["acme"] != "METRONOME_GITHUB_TOKEN" {
		t.Fatal("case-folded grouping failed")
	}
	_, names, err = DispatchGroups([]string{"acme-team/app", "example/app"})
	if err != nil || names["acme-team"] != "METRONOME_GITHUB_TOKEN_ACME_TEAM" {
		t.Fatal("owner mapping failed")
	}
	_, vars := fixture(t)
	s := loadFixture(t, vars)
	if s.APIURL() != "" || (*Source)(nil).APIURL() != "" {
		t.Fatal("implicit API URL exposed")
	}
	vars["METRONOME_GITHUB_API_URL"] = "https://api.github.com"
	if loadFixture(t, vars).APIURL() != vars["METRONOME_GITHUB_API_URL"] {
		t.Fatal("explicit API URL lost")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if token, err := s.ScopedToken(ctx, "acme", []string{"acme/app"}, map[string]string{"actions": "read"}); token != "" || err == nil {
		t.Fatal("cancelled mint succeeded")
	}
}

func TestScopedRediscoveryScopeCompletenessAndExpiry(t *testing.T) {
	_, vars := fixture(t)
	delete(vars, prefix+"INSTALLATION_ID")
	var posts, lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			lookups.Add(1)
			fmt.Fprint(w, `{"id":456}`)
			return
		}
		if posts.Add(1) == 1 {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(scopedResponse())
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	s.issued["expired-secret"] = time.Now().Add(-time.Minute)
	token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"})
	if err != nil || token == "" || posts.Load() != 2 || lookups.Load() != 2 || s.Holds([]byte("expired-secret")) {
		t.Fatal("rediscovery or pruning failed", err)
	}
	if token, err = s.ScopedToken(t.Context(), "acme", []string{"acme/app", "acme/other"}, map[string]string{"actions": "read"}); err == nil || token != "" {
		t.Fatal("missing repository accepted")
	}
}

func TestScopedLimitOwnerCacheAndCancellation(t *testing.T) {
	_, vars := fixture(t)
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			lookups.Add(1)
			fmt.Fprint(w, `{"account":{"login":"ACME"}}`)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(scopedResponse())
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	for range 2 {
		if _, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"}); err != nil {
			t.Fatal(err)
		}
	}
	if lookups.Load() != 1 {
		t.Fatal("limit owner lookup was not cached")
	}
	s.limitOwner.lock <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if token, err := s.ScopedToken(ctx, "acme", []string{"acme/app"}, map[string]string{"actions": "read"}); err == nil || token != "" {
		t.Fatal("cancelled lock wait returned token")
	}
	<-s.limitOwner.lock
}

func TestScopedRejectsAmbiguousJSON(t *testing.T) {
	for _, data := range []string{`{"permissions":{"actions":"write","actions":"read"}}`, `{"repository_selection":"all","Repository_Selection":"selected"}`, `{"repository_selection":"all","repository_selection":"selected"}`, `{} {}`, `{"repositories":[{"full_name":"example/app","full_name":"acme/app"}]}`} {
		if uniqueScopedJSON([]byte(data)) {
			t.Fatal("ambiguous response accepted")
		}
	}
}

func TestScopedRejectsMalformedCaseFolding(t *testing.T) {
	_, vars := fixture(t)
	for _, field := range []string{"full_name", "name", "owner"} {
		t.Run(field, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"account":{"login":"acme"}}`)
					return
				}
				repo := map[string]any{"full_name": "acme/K", "name": "K", "owner": map[string]string{"login": "acme"}}
				switch field {
				case "full_name":
					repo[field] = "acme/K"
				case "name":
					repo[field] = "K"
				case "owner":
					repo[field] = map[string]string{"login": "aKme"}
				}
				result := scopedResponse()
				result["repositories"] = []any{repo}
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			s := loadFixture(t, vars)
			if token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/K"}, map[string]string{"actions": "read"}); err == nil || token != "" {
				t.Fatal("malformed repository case folding accepted")
			}
		})
	}
}

func TestScopedLimitRejectsAmbiguousOwner(t *testing.T) {
	_, vars := fixture(t)
	for _, body := range []string{
		`{"account":{"login":"example","login":"acme"}}`,
		`{"account":{"login":"example"},"Account":{"login":"acme"}}`,
		`{"account":{"login":"acme"}} {}`,
	} {
		t.Run(body, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, body)
					return
				}
				posts.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(scopedResponse())
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			s := loadFixture(t, vars)
			token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/app"}, map[string]string{"actions": "read"})
			if err == nil || token != "" || posts.Load() != 0 || s.limitOwner.id != "" {
				t.Fatal("ambiguous installation owner accepted or cached")
			}
		})
	}
}

func TestScopedMultipleRepositoriesPreserveCaches(t *testing.T) {
	_, vars := fixture(t)
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprint(duplicate), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"account":{"login":"acme"}}`)
					return
				}
				var body struct {
					Repositories []string          `json:"repositories"`
					Permissions  map[string]string `json:"permissions"`
				}
				permissions := map[string]string{"contents": "read", "checks": "read"}
				if json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body.Repositories, []string{"app", "other"}) || !reflect.DeepEqual(body.Permissions, permissions) {
					t.Error("incorrect multi-repository request")
				}
				second := "ACME/OTHER"
				if duplicate {
					second = "ACME/APP"
				}
				result := scopedResponse()
				result["permissions"] = permissions
				result["repositories"] = []any{map[string]string{"full_name": "acme/app"}, map[string]string{"full_name": second}}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			s := loadFixture(t, vars)
			full, read := &installationState{token: "cached-full"}, &installationState{token: "cached-read"}
			s.installations[installationKey{"456", Full}] = full
			s.installations[installationKey{"456", ReadOnly}] = read
			token, err := s.ScopedToken(t.Context(), "acme", []string{"acme/other", "acme/app"}, map[string]string{"contents": "read", "checks": "read"})
			if duplicate {
				if err == nil || token != "" || len(s.issued) != 0 {
					t.Fatal("duplicate response repository accepted")
				}
			} else if err != nil || token == "" || !s.Holds([]byte(token)) {
				t.Fatal("complete multi-repository grant refused", err)
			}
			if len(s.installations) != 2 || s.installations[installationKey{"456", Full}] != full || s.installations[installationKey{"456", ReadOnly}] != read || full.token != "cached-full" || read.token != "cached-read" {
				t.Fatal("dispatch modified installation caches")
			}
		})
	}
}
