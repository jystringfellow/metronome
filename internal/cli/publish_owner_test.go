package cli

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestPairedPublisherDiscoveryOwner(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/acme/installation":
			fmt.Fprint(w, `{"id":11}`)
		case "/orgs/example/installation":
			fmt.Fprint(w, `{"id":22}`)
		case "/app/installations/11", "/app/installations/22":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write"}}`)
		case "/app/installations/11/access_tokens", "/app/installations/22/access_tokens":
			if r.Method != "POST" || r.ContentLength > 0 {
				t.Error("publisher must mint a full token")
			}
			token := "fixture-acme-full"
			if strings.Contains(r.URL.Path, "/22/") {
				token = "fixture-example-full"
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("unexpected App request", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	settings := map[string]string{"METRONOME_GITHUB_APP_ID": "1", "METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), "METRONOME_GITHUB_API_URL": server.URL}
	for _, tc := range []struct{ name, mode, project, owner, want string }{
		{"projectless comment", "write", "", "", "fixture-acme-full"},
		{"comment ignores project owner", "write", "example/3", "", "fixture-acme-full"},
		{"explicit owner wins", "write", "example/3", "example", "fixture-example-full"},
		{"label keeps project owner", "", "example/3", "", "fixture-example-full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := instance.Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", ClaimLogin: "example-app[bot]", Publish: true, Repos: []string{"acme/app"}, Projects: []string{"example/3"}}
			policy, err := (instance.Config{Connectors: []instance.Connector{profile}}).LoopPolicy(nil, true)
			if err != nil {
				t.Fatal(err)
			}
			params := map[string]string{"repo": "acme/app"}
			if tc.project != "" {
				params["project"] = tc.project
			}
			if tc.mode != "" {
				params["comment_claims"] = tc.mode
			}
			resolved, err := policy.ResolveSource("default", "incoming", "issues", params)
			if err != nil {
				t.Fatal(err)
			}
			var advances int
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/publisher/advance" {
					t.Error(req.URL.Path)
				}
				advances++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: io.Discard, auth: &appAuth{getenv: func(name string) string { return settings[name] }}}
			// The child asserts the token without returning credentials in output or state.
			args := append([]string{"sh", "-ec", `test "$GH_TOKEN" = "$1"; test "$METRONOME_PUBLISHER_REPO" = acme/app; cat >/dev/null`, "sh", tc.want}, resolved.Publish...)
			_, committed, err := a.publishBatch(t.Context(), "/publisher", api.PublishBatch{Transitions: []flow.Transition{{Seq: 1}}}, tc.owner, "", args, publishOptions{provider: resolved.Provider, repo: resolved.PublishRepo})
			if err != nil || !committed || advances != 1 {
				t.Fatal(committed, advances, err)
			}
		})
	}
}

func TestPairedPublisherInferredOwnerNamedRepoIsLiteral(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/repo/installation":
			fmt.Fprint(w, `{"id":44}`)
		case "/app/installations/44":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","issues":"write","pull_requests":"write","metadata":"read"}}`)
		case "/app/installations/44/access_tokens":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"token": "fixture-repo-owner", "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Error("unexpected App request", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	settings := map[string]string{"METRONOME_GITHUB_APP_ID": "1", "METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), "METRONOME_GITHUB_API_URL": server.URL}
	var advances int
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		advances++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: io.Discard, auth: &appAuth{getenv: func(name string) string { return settings[name] }}}
	// Per-repository mode would leave GH_TOKEN unset and set METRONOME_GITHUB_OWNERS.
	args := []string{"sh", "-ec", `test "$GH_TOKEN" = fixture-repo-owner; test "${METRONOME_GITHUB_OWNERS-unset}" = unset; cat >/dev/null`}
	_, committed, err := a.publishBatch(t.Context(), "/publisher", api.PublishBatch{Transitions: []flow.Transition{{Seq: 1}}}, "", "", args, publishOptions{provider: "github", repo: "repo/app"})
	if err != nil || !committed || advances != 1 {
		t.Fatal(committed, advances, err)
	}
}
