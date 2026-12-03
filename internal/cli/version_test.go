package cli_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/buildinfo"
	"github.com/jystringfellow/metronome/internal/cli"
)

const healthBuild = `{"status":"ok","version":"v9.9.9","commit":"0123456789012345678901234567890123456789","modified":false}`

type reportedVersion struct {
	CLI         buildinfo.Info  `json:"cli"`
	ServerURL   string          `json:"server_url"`
	Server      *buildinfo.Info `json:"server"`
	ServerError string          `json:"server_error"`
}

func versionJSON(t *testing.T, server string) reportedVersion {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := cli.Run(t.Context(), []string{"--server", server, "version", "--json"}, &out, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	var got reportedVersion
	var fields map[string]json.RawMessage
	if json.Unmarshal(out.Bytes(), &got) != nil || json.Unmarshal(out.Bytes(), &fields) != nil || len(fields) != 4 ||
		fields["cli"] == nil || fields["server_url"] == nil || fields["server"] == nil || fields["server_error"] == nil {
		t.Fatalf("incorrect JSON output: %s", &out)
	}
	return got
}

func TestVersionPrintsCLIBuild(t *testing.T) {
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"--server", "invalid", "version"}, &out, &stderr)
	commit := buildinfo.Get().Commit
	if commit == "" {
		commit = "none"
	}
	if code != 0 || !strings.Contains(out.String(), "cli:     version "+buildinfo.Get().Version+" commit "+commit) {
		t.Fatalf("exit %d: %s %s", code, &out, &stderr)
	}
}

func TestVersionPrintsServerBuild(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.String() != "/prefix/healthz" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected request: %s %s %v", r.Method, r.URL, r.Header)
		}
		_, _ = io.WriteString(w, healthBuild)
	}))
	defer server.Close()
	base := server.URL + "/prefix"
	got := versionJSON(t, base+"?omit=query#fragment")
	if got.ServerURL != base || got.Server == nil || got.Server.Version != "v9.9.9" || got.Server.Commit != "0123456789012345678901234567890123456789" ||
		got.Server.Modified == nil || *got.Server.Modified || got.ServerError != "" {
		t.Fatalf("incorrect server build: %+v", got)
	}
	var out, stderr bytes.Buffer
	if code := cli.Run(t.Context(), []string{"--server", base, "version"}, &out, &stderr); code != 0 ||
		!strings.Contains(out.String(), "version v9.9.9 commit 0123456789012345678901234567890123456789 modified false") {
		t.Fatalf("exit %d: %s %s", code, &out, &stderr)
	}
}

func TestVersionSendsNoCredentials(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		for _, header := range []string{"Authorization", "X-Metronome-Actor", "X-Request-ID"} {
			if len(r.Header.Values(header)) != 0 {
				t.Errorf("unexpected %s header", header)
			}
		}
		_, _ = io.WriteString(w, healthBuild)
	}))
	defer server.Close()
	t.Setenv("METRONOME_TOKEN", "example-user-token")
	t.Setenv("METRONOME_RUN_TOKEN", "mrt_example-run-token")
	t.Setenv("METRONOME_ACTOR", "example-actor")
	t.Setenv("METRONOME_CREDENTIALS", "")
	config := t.TempDir()
	dir := filepath.Join(config, "metronome", "credentials")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(server.URL))))
	cache := fmt.Sprintf(`{"server":%q,"issuer":"https://example.com","token_endpoint":"https://example.com/token","cli_token":"access_token","access_token":"example-cached-token","expiry":%q}`, server.URL, time.Now().Add(time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(path, []byte(cache), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	ctx := cli.WithRunTokenContext(t.Context())
	code := cli.RunWithDeps(ctx, []string{"--request-id", "example-id", "--server", server.URL, "version"}, &out, &stderr, cli.Deps{ConfigDir: config})
	if code != 0 || requests.Load() != 1 || !strings.Contains(out.String(), "version v9.9.9") {
		t.Fatalf("exit %d, requests %d: %s %s", code, requests.Load(), &out, &stderr)
	}
	if strings.Contains(out.String()+stderr.String(), "-token") {
		t.Fatal("version leaked credentials")
	}
}

func TestVersionRefusesUserinfo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("userinfo URL was requested")
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.User = url.UserPassword("example-login", "example-secret")
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"--server", endpoint.String(), "version", "--json"}, &out, &stderr)
	if code != 2 || out.Len() != 0 || strings.Contains(stderr.String(), "example-") || !strings.Contains(stderr.String(), "must not contain credentials") {
		t.Fatal("expected a usage error without the URL or credentials")
	}
}

func TestVersionDoesNotFollowRedirects(t *testing.T) {
	var requests atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, healthBuild)
	}))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/healthz", http.StatusFound)
	}))
	defer server.Close()
	got := versionJSON(t, server.URL)
	if got.Server != nil || got.ServerError != "unexpected HTTP 302" || requests.Load() != 0 {
		t.Fatalf("redirect result %+v; destination requests %d", got, requests.Load())
	}
}

func TestVersionStatusOnlyBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer server.Close()
	got := versionJSON(t, server.URL)
	if got.Server == nil || *got.Server != (buildinfo.Info{Version: "unknown"}) || got.ServerError != "" {
		t.Fatalf("incorrect old server result: %+v", got)
	}
}

func TestVersionBadResponses(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		body string
	}{
		{"HTTP error", 500, healthBuild},
		{"non-JSON", 200, "<html>sign in</html>"},
		{"non-ok status", 200, `{"status":"starting"}`},
		{"missing status", 200, `{}`},
		{"control characters", 200, `{"status":"ok","version":"v1\u001b[31m"}`},
		{"oversized body", 200, healthBuild + strings.Repeat(" ", 64<<10)},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.code)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			got := versionJSON(t, server.URL)
			if got.Server != nil || got.ServerError == "" {
				t.Fatalf("accepted bad response: %+v", got)
			}
		})
	}
}

func TestVersionUnreachable(t *testing.T) {
	t.Cleanup(cli.SetVersionTimeout(200 * time.Millisecond))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	for name, endpoint := range map[string]string{"refused": refused, "no response": server.URL} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			got := versionJSON(t, endpoint)
			if elapsed := time.Since(start); elapsed >= 2*time.Second || got.Server != nil || got.ServerError == "" {
				t.Fatalf("elapsed %v, result %+v", elapsed, got)
			}
		})
	}
}

func TestVersionUsage(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := cli.Run(t.Context(), []string{"help"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "version [--json]") {
		t.Fatalf("exit %d; help does not list version", code)
	}
	if code := cli.Run(t.Context(), []string{"version", "extra"}, &out, &stderr); code != 2 {
		t.Fatalf("exit %d, want usage error", code)
	}
}
