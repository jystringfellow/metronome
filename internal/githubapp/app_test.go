package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/validation"
)

func TestLoadWithCollectsActivatedAppErrors(t *testing.T) {
	values := map[string]string{"METRONOME_GITHUB_API_URL": "invalid"}
	getenv := func(name string) string { return values[name] }
	issues := &validation.Issues{All: true}
	if source := LoadWith(getenv, nil, issues); source != nil || issues.Count() != 0 {
		t.Fatal("API URL alone activated the App")
	}
	values[prefix+"INSTALLATION_ID"] = "invalid"
	if source := LoadWith(getenv, nil, issues.Scope("app", "")); source != nil {
		t.Fatal("invalid App produced a source")
	}
	var paths []string
	for _, issue := range issues.List {
		paths = append(paths, issue.Path)
	}
	if !reflect.DeepEqual(paths, []string{"app." + prefix + "ID", "app." + prefix + "INSTALLATION_ID", "app." + prefix + "PRIVATE_KEY", "app.METRONOME_GITHUB_API_URL"}) {
		t.Fatalf("paths = %v", paths)
	}
	if _, err := Load(getenv, nil); err == nil || !strings.HasPrefix(err.Error(), prefix+"ID") {
		t.Fatalf("fail-fast load: %v", err)
	}
}

func fixture(t *testing.T) (*rsa.PrivateKey, map[string]string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, map[string]string{prefix + "ID": "123", prefix + "INSTALLATION_ID": "456", prefix + "PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
}

func loadFixture(t *testing.T, vars map[string]string) *Source {
	t.Helper()
	s, err := Load(func(name string) string { return vars[name] }, nil)
	if err != nil || s == nil {
		t.Fatal("fixture configuration failed", err)
	}
	return s
}

func TestWithoutDispatchTokens(t *testing.T) {
	base := []string{"METRONOME_GITHUB_TOKEN=example", "METRONOME_GITHUB_TOKEN_ERROR=example", "metronome_github_token_acme=example", "GH_TOKEN=example", "METRONOME_GITHUB_TOKENOTHER=example"}
	want := []string{"GH_TOKEN=example", "METRONOME_GITHUB_TOKENOTHER=example"}
	if got := WithoutDispatchTokens(base); !reflect.DeepEqual(got, want) {
		t.Fatal("unexpected filtered environment")
	}
}

func TestLoad(t *testing.T) {
	if s, err := Load(func(string) string { return "" }, nil); s != nil || err != nil {
		t.Fatal("empty configuration")
	}
	key, vars := fixture(t)
	data, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	delete(vars, prefix+"PRIVATE_KEY")
	vars[prefix+"PRIVATE_KEY_FILE"] = "example-key"
	s, err := Load(func(name string) string { return vars[name] }, func(path string) ([]byte, error) {
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data}), nil
	})
	if err != nil || s == nil {
		t.Fatal("PKCS8 fixture failed", err)
	}
	vars[prefix+"PRIVATE_KEY"] = "invalid-fixture"
	if _, err := Load(func(name string) string { return vars[name] }, nil); err == nil || strings.Contains(err.Error(), "invalid-fixture") {
		t.Fatal("expected sanitized configuration failure")
	}
	delete(vars, prefix+"PRIVATE_KEY_FILE")
	if _, err := Load(func(name string) string { return vars[name] }, nil); err == nil || strings.Contains(err.Error(), "invalid-fixture") {
		t.Fatal("expected sanitized key failure")
	}
}

func TestWebURL(t *testing.T) {
	_, vars := fixture(t)
	for _, tc := range []struct{ api, web string }{
		{"", "https://github.com"},
		{"https://ghe.example.com/api/v3", "https://ghe.example.com"},
		{"https://api.acme.ghe.com", "https://acme.ghe.com"},
		{"https://API.acme.GHE.COM", "https://acme.GHE.COM"},
	} {
		vars["METRONOME_GITHUB_API_URL"] = tc.api
		if got := loadFixture(t, vars).WebURL(); got != tc.web {
			t.Errorf("WebURL for API %q = %q, want %q", tc.api, got, tc.web)
		}
	}
}

func TestDiscoveryTwoOwners(t *testing.T) {
	_, vars := fixture(t)
	delete(vars, prefix+"INSTALLATION_ID")
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	counts := map[string]int{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := r.URL.Path
		counts[path]++
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer eyJ") {
			t.Error("expected JWT authorization")
		}
		switch path {
		case "/repos/acme/app/installation":
			fmt.Fprint(w, `{"id":11}`)
		case "/orgs/example/installation":
			fmt.Fprint(w, `{"id":22}`)
		case "/orgs/pat/installation":
			w.WriteHeader(404)
		case "/users/pat/installation":
			fmt.Fprint(w, `{"id":22}`)
		case "/repos/nobody/app/installation":
			if counts[path] == 1 {
				w.WriteHeader(404)
				fmt.Fprint(w, "private-fixture")
				return
			}
			fmt.Fprint(w, `{"id":22}`)
		case "/app/installations/11/access_tokens":
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("fixture-acme-%d", counts[path]), "expires_at": now.Add(20 * time.Minute)})
		case "/app/installations/22/access_tokens":
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": "fixture-example", "expires_at": now.Add(time.Hour)})
		default:
			t.Errorf("unexpected path %s", path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	source.Now = func() time.Time { return now }
	if !source.Discovering() || !strings.Contains(source.String(), "per owner") {
		t.Fatal("expected discovery mode")
	}
	check := func(target, want string) {
		t.Helper()
		if got, err := source.Token(t.Context(), target, Full); err != nil || got != want {
			t.Fatalf("wrong token for %s: %v", target, err)
		}
	}
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() { check("acme/app", "fixture-acme-1") })
		group.Go(func() { check("example", "fixture-example") })
	}
	group.Wait()
	check("ACME/other", "fixture-acme-1")
	check("pat", "fixture-example")
	for range 2 {
		_, err := source.Token(t.Context(), "nobody/app", Full)
		if !errors.Is(err, ErrNotInstalled) || strings.Contains(err.Error(), "private-fixture") || !strings.Contains(err.Error(), "nobody") {
			t.Fatal("bad missing installation error", err)
		}
	}
	mu.Lock()
	if counts["/repos/acme/app/installation"] != 1 || counts["/orgs/example/installation"] != 1 || counts["/repos/nobody/app/installation"] != 1 || counts["/app/installations/11/access_tokens"] != 1 || counts["/app/installations/22/access_tokens"] != 1 {
		t.Error("requests were not cached", counts)
	}
	now = now.Add(11 * time.Minute)
	mu.Unlock()
	check("acme/app", "fixture-acme-2")
	check("example", "fixture-example")
	check("nobody/app", "fixture-example")
	for _, token := range []string{"fixture-acme-1", "fixture-acme-2", "fixture-example"} {
		if !source.Holds([]byte(token)) || source.Redact(token) != "[redacted]" {
			t.Error("issued token not protected")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if counts["/app/installations/11/access_tokens"] != 2 || counts["/app/installations/22/access_tokens"] != 1 || counts["/repos/nobody/app/installation"] != 2 {
		t.Fatal("incorrect refresh or negative-cache expiry", counts)
	}
}

func TestDiscoveryReplacesRemovedInstallation(t *testing.T) {
	_, vars := fixture(t)
	delete(vars, prefix+"INSTALLATION_ID")
	lookups := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/installation":
			lookups++
			fmt.Fprintf(w, `{"id":%d}`, lookups)
		case "/app/installations/1/access_tokens":
			w.WriteHeader(404)
		case "/app/installations/2/access_tokens":
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"token": "replacement-fixture", "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("unexpected path")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	if got, err := source.Token(t.Context(), "acme/app", Full); err != nil || got != "replacement-fixture" {
		t.Fatal("replacement installation not discovered", err)
	}
}

func TestLoadValidationAndEnvironment(t *testing.T) {
	_, vars := fixture(t)
	for _, test := range []struct{ name, value, rejected string }{
		{prefix + "ID", "", prefix + "ID"},
		{prefix + "PRIVATE_KEY", "", prefix + "PRIVATE_KEY"},
		{prefix + "INSTALLATION_ID", "0", prefix + "INSTALLATION_ID"},
		{prefix + "INSTALLATION_ID", "-2", prefix + "INSTALLATION_ID"},
		{prefix + "INSTALLATION_ID", "invalid-number", prefix + "INSTALLATION_ID"},
		{"METRONOME_GITHUB_API_URL", "http://example.com", "METRONOME_GITHUB_API_URL"},
	} {
		original := vars[test.name]
		vars[test.name] = test.value
		_, err := Load(func(name string) string { return vars[name] }, nil)
		vars[test.name] = original
		if err == nil || !strings.Contains(err.Error(), test.rejected) || (test.value != "" && strings.Contains(err.Error(), test.value)) {
			t.Fatalf("invalid %s was not safely rejected", test.name)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := vars[prefix+"PRIVATE_KEY"]
	vars[prefix+"PRIVATE_KEY"] = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}))
	if _, err := Load(func(name string) string { return vars[name] }, nil); err == nil || strings.Contains(err.Error(), "-----BEGIN") || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString(encoded)) {
		t.Fatal("non-RSA key was not safely rejected")
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(rsaKey), 0600); err != nil {
		t.Fatal(err)
	}
	delete(vars, prefix+"PRIVATE_KEY")
	vars[prefix+"PRIVATE_KEY_FILE"] = path
	for _, base := range []string{"", "https://API.GITHUB.COM", "http://LOCALHOST:1234"} {
		vars["METRONOME_GITHUB_API_URL"] = base
		s := loadFixture(t, vars)
		s.installations[installationKey{s.installationID, Full}] = &installationState{lock: make(chan struct{}, 1), token: "fixture-token", refreshAt: time.Now().Add(time.Hour)}
		env, err := s.EnvironFor(context.Background(), "", Full, []string{"GH_ENTERPRISE_TOKEN=stale"})
		want := []string{"GH_TOKEN=fixture-token"}
		if strings.HasPrefix(base, "http:") {
			want = append(want, "GH_ENTERPRISE_TOKEN=fixture-token")
		}
		if err != nil || !reflect.DeepEqual(env, want) {
			t.Fatal("unexpected API host environment", err)
		}
	}
}

func TestTokenRefresh(t *testing.T) {
	key, vars := fixture(t)
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	var calls, failures int
	status := http.StatusInternalServerError
	var waits []time.Duration
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/app/installations/456/access_tokens" || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Error("incorrect token request")
		}
		if body, err := io.ReadAll(r.Body); err != nil || len(body) != 0 {
			t.Error("full token request must be bodyless", err)
		}
		jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(jwt, ".")
		if len(parts) != 3 {
			t.Error("incorrect signing format")
			w.WriteHeader(400)
			return
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
		if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig) != nil {
			t.Error("invalid signing signature")
		}
		claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var decoded struct {
			Iss      string
			Iat, Exp int64
		}
		if json.Unmarshal(claims, &decoded) != nil || decoded.Iss != "123" || decoded.Iat != now.Add(-time.Minute).Unix() || decoded.Exp != now.Add(9*time.Minute).Unix() {
			t.Error("incorrect signing claims")
		}
		if failures > 0 {
			failures--
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"message": jwt + " fixture-one"})
			return
		}
		w.WriteHeader(201)
		token := "fixture-one"
		if calls > 1 {
			token = "fixture-two"
		}
		json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": now.Add(time.Hour)})
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	s.Now = func() time.Time { return now }
	s.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
	var log bytes.Buffer
	s.Log = &log
	ctx := context.Background()
	check := func(want string) {
		t.Helper()
		got, err := s.Token(ctx, "", Full)
		if err != nil || got != want {
			t.Fatal("unexpected token result", err)
		}
	}
	check("fixture-one")
	now = now.Add(49 * time.Minute)
	check("fixture-one")
	if calls != 1 {
		t.Fatal("cache missed")
	}
	now = now.Add(2 * time.Minute)
	failures = 2
	check("fixture-two")
	if calls != 4 || !reflect.DeepEqual(waits, []time.Duration{time.Second, 2 * time.Second}) {
		t.Fatal("wrong retry schedule", calls, waits)
	}
	env, err := s.EnvironFor(ctx, "", Full, []string{"GH_TOKEN=old", "GITHUB_TOKEN=old", "GH_ENTERPRISE_TOKEN=old", prefix + "PRIVATE_KEY=private", "OTHER=example"})
	if err != nil || !reflect.DeepEqual(env, []string{"OTHER=example", "GH_TOKEN=fixture-two", "GH_ENTERPRISE_TOKEN=fixture-two"}) {
		t.Fatal("incorrect environment")
	}
	if !s.Holds([]byte("fixture-one")) || !s.Holds([]byte("fixture-two")) || s.Holds([]byte("ghs_"+strings.Repeat("x", 20)+" eyJexample.payload.signature")) || s.Redact("fixture-one fixture-two") != "[redacted] [redacted]" {
		t.Fatal("previous token not protected")
	}
	now = now.Add(51 * time.Minute)
	status = 401
	failures = 1
	check("fixture-two")
	if calls != 5 || !strings.Contains(log.String(), "HTTP 401") || strings.Contains(log.String(), "fixture-") || strings.Contains(log.String(), "eyJ") {
		t.Fatal("incorrect fallback")
	}
	now = now.Add(10 * time.Minute)
	status = 500
	failures = 4
	waits = nil
	if _, err := s.Token(ctx, "", Full); err == nil || strings.Contains(err.Error(), "fixture-") || strings.Contains(err.Error(), "eyJ") {
		t.Fatal("expired token was accepted or error leaked")
	}
	if calls != 9 || !reflect.DeepEqual(waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
		t.Fatal("incorrect retry exhaustion", calls, waits)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", s, s, s), "fixture-") || strings.Contains(fmt.Sprintf("%#v", s), "PRIVATE KEY") {
		t.Fatal("formatting leaks credentials")
	}
}

func TestUnsetTokenKind(t *testing.T) {
	var unset Kind
	if got := unset.String(); got != "invalid" {
		t.Fatalf("unset kind string = %q, want invalid", got)
	}
	for _, test := range []struct{ name, target string }{
		{"pinned", ""},
		{"discovery", "acme/widgets"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, vars := fixture(t)
			if test.name == "discovery" {
				delete(vars, prefix+"INSTALLATION_ID")
			}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				writer.WriteHeader(http.StatusBadRequest)
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			source := loadFixture(t, vars)
			const invalidKind = "invalid GitHub App token kind"
			if token, err := source.Token(t.Context(), test.target, unset); token != "" || err == nil || !strings.Contains(err.Error(), invalidKind) {
				t.Error("Token did not reject the unset kind with an empty token")
			}
			if env, err := source.EnvironFor(t.Context(), test.target, unset, []string{"OTHER=example"}); env != nil || err == nil || !strings.Contains(err.Error(), invalidKind) {
				t.Error("EnvironFor did not reject the unset kind with a nil environment")
			}
			if count := requests.Load(); count != 0 {
				t.Errorf("unset kind made %d requests, want zero", count)
			}
			if len(source.installations) != 0 || len(source.owners) != 0 || len(source.issued) != 0 {
				t.Error("unset kind populated the cache")
			}
		})
	}
}

func TestReadOnlyTokenPermissions(t *testing.T) {
	_, vars := fixture(t)
	for _, tc := range []struct {
		name, target, held, granted string
		want                        map[string]string
		status, gets, posts         int
		valid                       bool
	}{
		{"organization", "Organization", `{"organization_projects":"write","metadata":"read","contents":"write","pull_requests":"write","issues":"write","checks":"write","actions":"write","statuses":"write"}`, `{"contents":"read"}`, map[string]string{"organization_projects": "read", "metadata": "read", "contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read"}, 201, 1, 1, true},
		{"user", "User", `{"contents":"write"}`, `{"contents":"read","metadata":"read"}`, map[string]string{"contents": "read"}, 201, 1, 1, true},
		{"enterprise", "Enterprise", `{"contents":"write"}`, "", nil, 0, 1, 0, false},
		{"missing target", "", `{"contents":"write"}`, "", nil, 0, 1, 0, false},
		{"empty intersection", "Organization", `{"statuses":"read"}`, "", nil, 0, 1, 0, false},
		{"no permissions", "Organization", `{"contents":"write"}`, "", map[string]string{"contents": "read"}, 201, 1, 1, false},
		{"unexpected permission", "Organization", `{"contents":"write"}`, `{"statuses":"read"}`, map[string]string{"contents": "read"}, 201, 1, 1, false},
		{"unexpected level", "Organization", `{"contents":"write"}`, `{"contents":"write"}`, map[string]string{"contents": "read"}, 201, 1, 1, false},
		{"stale grant", "Organization", `{"contents":"write"}`, "", map[string]string{"contents": "read"}, 422, 2, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets, posts, full atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/app/installations/456":
					gets.Add(1)
					fmt.Fprintf(w, `{"target_type":%q,"permissions":%s}`, tc.target, tc.held)
				case r.Method == "POST" && r.URL.Path == "/app/installations/456/access_tokens":
					if r.ContentLength == 0 {
						full.Add(1)
						writeFixtureToken(w, "full-fixture", time.Now().Add(time.Hour), "")
						return
					}
					posts.Add(1)
					var body struct{ Permissions map[string]string }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !maps.Equal(body.Permissions, tc.want) || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("bad scoped request: %v (%v)", body.Permissions, err)
					}
					if tc.status == 201 {
						writeFixtureToken(w, "read-fixture", time.Now().Add(time.Hour), tc.granted)
					} else {
						w.WriteHeader(tc.status)
					}
				default:
					t.Error("unexpected path", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			source := loadFixture(t, vars)
			checkToken(t, source, "", Full, "full-fixture")
			if tc.valid {
				checkToken(t, source, "", ReadOnly, "read-fixture")
			} else {
				if token, err := source.Token(t.Context(), "", ReadOnly); token != "" || err == nil {
					t.Fatal("invalid response was accepted", err)
				}
				if state := source.installations[installationKey{"456", ReadOnly}]; state.token != "" || source.Holds([]byte("read-fixture")) {
					t.Fatal("invalid token was cached or recorded")
				}
			}
			checkToken(t, source, "", Full, "full-fixture")
			if gets.Load() != int32(tc.gets) || posts.Load() != int32(tc.posts) || full.Load() != 1 {
				t.Fatal("wrong GET/scoped POST/full POST counts", gets.Load(), posts.Load(), full.Load())
			}
		})
	}
}

func TestReadOnlyTokenEndpointFailure(t *testing.T) {
	_, vars := fixture(t)
	var gets, scopedPosts, fullPosts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == "GET" && request.URL.Path == "/app/installations/456":
			gets.Add(1)
			fmt.Fprint(writer, `{"target_type":"Organization","permissions":{"contents":"write"}}`)
		case request.Method == "POST" && request.URL.Path == "/app/installations/456/access_tokens":
			if request.ContentLength == 0 {
				fullPosts.Add(1)
				writeFixtureToken(writer, "full-fixture", time.Now().Add(time.Hour), "")
				return
			}
			scopedPosts.Add(1)
			data, err := io.ReadAll(request.Body)
			var body map[string]map[string]string
			want := map[string]map[string]string{"permissions": {"contents": "read"}}
			if err != nil || json.Unmarshal(data, &body) != nil || !reflect.DeepEqual(body, want) {
				t.Error("wrong scoped access token request body")
			}
			writer.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintln(writer, request.Header.Get("Authorization"), "read-fixture-leak", "ghs_synthetic_fixture_token")
		default:
			t.Error("unexpected GitHub App request")
			writer.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	source.Wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	var log bytes.Buffer
	source.Log = &log
	checkToken(t, source, "", Full, "full-fixture")
	if token, err := source.Token(t.Context(), "", ReadOnly); token != "" || err == nil || !strings.Contains(err.Error(), "HTTP 500") ||
		strings.Contains(err.Error(), "read-fixture-leak") || strings.Contains(err.Error(), "ghs_") || strings.Contains(err.Error(), "eyJ") {
		t.Error("read-only mint failure did not return an empty token and a sanitized HTTP 500 error")
	}
	if state := source.installations[installationKey{"456", ReadOnly}]; state == nil || state.token != "" {
		t.Error("read-only installation state is missing or contains a token")
	}
	if _, hasFull := source.issued["full-fixture"]; len(source.issued) != 1 || !hasFull || source.Holds([]byte("read-fixture-leak")) {
		t.Error("issued credentials did not contain only the full token")
	}
	if log.Len() != 0 {
		t.Error("read-only mint failure logged a message")
	}
	checkToken(t, source, "", Full, "full-fixture")
	if gets.Load() != 1 || scopedPosts.Load() != 4 || fullPosts.Load() != 1 {
		t.Fatal("wrong GET/scoped POST/full POST counts", gets.Load(), scopedPosts.Load(), fullPosts.Load())
	}
}

func writeFixtureToken(w http.ResponseWriter, token string, expiry time.Time, permissions string) {
	result := map[string]any{"token": token, "expires_at": expiry}
	if permissions != "" {
		result["permissions"] = json.RawMessage(permissions)
	}
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(result)
}

func checkToken(t *testing.T, source *Source, target string, kind Kind, want string) {
	t.Helper()
	if token, err := source.Token(t.Context(), target, kind); token != want || err != nil {
		t.Errorf("unexpected %s token for %q: %v", kind, target, err)
	}
}

func TestReadOnlyTokenCacheAndFallback(t *testing.T) {
	_, vars := fixture(t)
	var elapsed, scopedFailure, fullFailure, readCalls, fullCalls atomic.Int32
	start := time.Now()
	now := func() time.Time { return start.Add(time.Duration(elapsed.Load()) * time.Minute) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"target_type":"User","permissions":{"issues":"write"}}`)
			return
		}
		if r.ContentLength == 0 {
			call := fullCalls.Add(1)
			if status := fullFailure.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
			writeFixtureToken(w, fmt.Sprintf("full-fixture-%d", call), now().Add(2*time.Hour), "")
			return
		}
		call := readCalls.Add(1)
		switch status := scopedFailure.Load(); status {
		case 0:
			writeFixtureToken(w, fmt.Sprintf("read-fixture-%d", call), now().Add(time.Hour), `{"issues":"read"}`)
		case 201:
			writeFixtureToken(w, "rejected-fixture", now().Add(time.Hour), `{"issues":"write"}`)
		default:
			w.WriteHeader(int(status))
		}
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	source.Now = now
	source.Wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	var log bytes.Buffer
	source.Log = &log
	checkToken(t, source, "", Full, "full-fixture-1")
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() { checkToken(t, source, "", ReadOnly, "read-fixture-1") })
	}
	group.Wait()
	if readCalls.Load() != 1 || !source.Holds([]byte("full-fixture-1")) || !source.Holds([]byte("read-fixture-1")) || source.Redact("full-fixture-1 read-fixture-1") != "[redacted] [redacted]" {
		t.Fatal("single flight or redaction did not cover both kinds")
	}
	elapsed.Store(51)
	checkToken(t, source, "", ReadOnly, "read-fixture-2")
	checkToken(t, source, "", Full, "full-fixture-1")
	if fullCalls.Load() != 1 {
		t.Fatal("read refresh also refreshed full token")
	}
	elapsed.Store(102)
	for _, status := range []int32{500, 422, 201, 404} {
		scopedFailure.Store(status)
		checkToken(t, source, "", ReadOnly, "read-fixture-2")
	}
	elapsed.Store(111)
	fullFailure.Store(404)
	checkToken(t, source, "", Full, "full-fixture-1")
	if strings.Count(log.String(), "read-only token refresh failed") != 4 || !strings.Contains(log.String(), "full token refresh failed") || source.Holds([]byte("rejected-fixture")) {
		t.Fatal("refresh failures were not isolated and logged")
	}
}

func TestReadOnlyTokenDiscovery404(t *testing.T) {
	_, vars := fixture(t)
	delete(vars, prefix+"INSTALLATION_ID")
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			var replaced atomic.Bool
			var discoveries atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/orgs/acme/installation" {
					discoveries.Add(1)
					id := 11
					if replaced.Load() {
						id = 22
					}
					fmt.Fprintf(w, `{"id":%d}`, id)
					return
				}
				if replaced.Load() && strings.HasPrefix(r.URL.Path, "/app/installations/11") && r.Method == method {
					w.WriteHeader(404)
					return
				}
				if r.Method == "GET" {
					fmt.Fprint(w, `{"target_type":"User","permissions":{"contents":"read"}}`)
					return
				}
				id := strings.Split(r.URL.Path, "/")[3]
				if r.ContentLength == 0 {
					writeFixtureToken(w, "full-"+id, time.Now().Add(2*time.Hour), "")
				} else {
					writeFixtureToken(w, "read-"+id, time.Now().Add(2*time.Hour), `{"contents":"read"}`)
				}
			}))
			defer server.Close()
			vars["METRONOME_GITHUB_API_URL"] = server.URL
			source := loadFixture(t, vars)
			checkToken(t, source, "acme", Full, "full-11")
			checkToken(t, source, "acme", ReadOnly, "read-11")
			source.installations[installationKey{"11", ReadOnly}].refreshAt = time.Time{}
			replaced.Store(true)
			checkToken(t, source, "acme", ReadOnly, "read-22")
			checkToken(t, source, "acme", Full, "full-22")
			if source.installations[installationKey{"11", Full}] != nil || source.installations[installationKey{"11", ReadOnly}] != nil || discoveries.Load() != 2 {
				t.Fatal("discovery 404 did not evict both kinds and rediscover once")
			}
		})
	}
}

func TestRefreshPrunesExpiredTokens(t *testing.T) {
	_, vars := fixture(t)
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	now := start
	expired := "ghs_" + strings.Repeat("x", 20)
	tokens := []string{expired, "fixture-previous", "fixture-current"}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"token": tokens[calls], "expires_at": now.Add(time.Hour)})
		calls++
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	source.Now = func() time.Time { return now }
	for index, want := range tokens {
		now = start.Add(time.Duration(index) * 50 * time.Minute)
		if got, err := source.Token(t.Context(), "", Full); err != nil || got != want {
			t.Fatal("expected a fresh token", err)
		}
	}
	if source.Holds([]byte(expired)) {
		t.Fatal("expired token still matches after refresh")
	}
	for _, token := range tokens[1:] {
		if !source.Holds([]byte(token)) {
			t.Fatal("unexpired token no longer matches after refresh")
		}
	}
	if source.Redact(strings.Join(tokens, " ")) != "[redacted] [redacted] [redacted]" {
		t.Fatal("expected format redaction for expired token and exact redaction for unexpired tokens")
	}
}

func TestRedactFormats(t *testing.T) {
	for _, value := range []string{
		"ghs_" + strings.Repeat("x", 20),
		"github_pat_" + strings.Repeat("x", 20),
		"eyJ" + strings.Repeat("x", 10) + ".payload.signature",
		"-----BEGIN " + "RSA PRIVATE KEY-----\nfixture\n-----END RSA PRIVATE KEY-----",
	} {
		if Redact("before "+value+" after") != "before [redacted] after" {
			t.Fatal("credential format not redacted")
		}
	}
	if got := WithoutAppSettings([]string{"GH_TOKEN=fixture", prefix + "PRIVATE_KEY=private", prefix + "ID=123"}); !reflect.DeepEqual(got, []string{"GH_TOKEN=fixture"}) {
		t.Fatal("App settings were not stripped")
	}
}

func TestTokenSingleFlight(t *testing.T) {
	_, vars := fixture(t)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"token": "fixture-token", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			if value, err := s.Token(context.Background(), "", Full); err != nil || value != "fixture-token" {
				t.Error("token request failed")
			}
		})
	}
	group.Wait()
	if calls != 1 {
		t.Fatal("concurrent requests were not coalesced")
	}
}

func TestRefreshCancellationAndShortLifetime(t *testing.T) {
	_, vars := fixture(t)
	now := time.Now()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > 2 {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"token": "fixture-token", "expires_at": now.Add(4 * time.Minute)})
	}))
	defer server.Close()
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	s := loadFixture(t, vars)
	s.Now = func() time.Time { return now }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Wait = func(ctx context.Context, d time.Duration) error { cancel(); return ctx.Err() }
	if _, err := s.Token(ctx, "", Full); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := s.Token(ctx, "", Full); err != nil || calls != 1 {
		t.Fatal("early refresh")
	}
	now = now.Add(time.Minute)
	if _, err := s.Token(ctx, "", Full); err != nil || calls != 2 {
		t.Fatal("missing half-life refresh")
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Token(ctx, "", Full); err != context.Canceled {
		t.Fatal("cancellation was not returned", err)
	}
}
