package cli_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestHTTPItemsRedirectAndTimeout(t *testing.T) {
	const bearer = "example-bearer-value"
	var outside, crossOrigin, chain atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossOrigin.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Error("cross-origin request leaked Authorization or Referer")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"items":[]}`)
	}))
	defer other.Close()
	insecure := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { outside.Add(1) }))
	defer insecure.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private/items" {
			outside.Add(1)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+bearer || r.Header.Get("Accept") != "application/json" {
			t.Error("HTTP connector did not send the configured headers")
		}
		switch r.URL.Path {
		case "/feed/inside":
			http.Redirect(w, r, "/feed/items", http.StatusFound)
		case "/feed/other-origin", "/feed/allowed-origin":
			http.Redirect(w, r, other.URL+"/feed/items", http.StatusFound)
		case "/feed/outside-path":
			http.Redirect(w, r, "/private/items", http.StatusFound)
		case "/feed/chain":
			chain.Add(1)
			http.Redirect(w, r, "/feed/chain", http.StatusFound)
		case "/feed/downgrade":
			http.Redirect(w, r, insecure.URL+"/feed/items", http.StatusFound)
		case "/feed/timeout":
			<-r.Context().Done()
		default:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			io.WriteString(w, `{"items":[]}`)
		}
	}))
	defer server.Close()
	client := *server.Client()
	for _, tc := range []struct {
		path, env string
		want      bool
	}{
		{"inside", "EXAMPLE_BEARER", true}, {"other-origin", "EXAMPLE_BEARER", false},
		{"outside-path", "EXAMPLE_BEARER", false}, {"allowed-origin", "EXAMPLE_BEARER", true},
		{"chain", "EXAMPLE_BEARER", false},
		{"downgrade", "EXAMPLE_BEARER", false},
		{"timeout", "EXAMPLE_BEARER", false}, {"items", "EXAMPLE_MISSING", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			client.Timeout = time.Second
			if tc.path == "timeout" {
				client.Timeout = 100 * time.Millisecond
			}
			var out, notes bytes.Buffer
			before := crossOrigin.Load()
			args := []string{"http", "items", "--url=" + server.URL + "/feed/" + tc.path,
				"--allow-prefix=" + server.URL + "/feed/", "--allow-prefix=" + insecure.URL + "/feed/", "--token-env=" + tc.env}
			wantCrossOrigin := before
			if tc.path == "allowed-origin" {
				args = append(args, "--allow-prefix="+other.URL+"/feed/")
				wantCrossOrigin++
			}
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{HTTP: &client, Getenv: func(name string) string {
				if name == "EXAMPLE_BEARER" {
					return bearer
				}
				return ""
			}})
			if tc.want && (code != 0 || out.String() != `{"items":[]}`) || !tc.want && (code == 0 || out.Len() != 0) {
				t.Fatalf("unexpected status %d, output bytes %d, error %q", code, out.Len(), notes.String())
			}
			if strings.Contains(notes.String(), bearer) || strings.Contains(out.String(), bearer) {
				t.Fatal("HTTP connector output exposed bearer")
			}
			if outside.Load() != 0 || crossOrigin.Load() != wantCrossOrigin {
				t.Fatal("request did not follow redirect policy")
			}
			if tc.path == "chain" && chain.Load() != 10 {
				t.Fatalf("handled %d requests in redirect chain, want 10", chain.Load())
			}
		})
	}
}

func TestServeHTTPIntakeSecretFile(t *testing.T) {
	const name = "EXAMPLE_BEARER"
	const bearer = "example-file-bearer"
	serveSecretFile(t, name, bearer)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	received := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case received <- req.Header.Get("Authorization") == "Bearer "+bearer:
		default:
		}
		io.WriteString(w, `{"items":[]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	data := map[string]any{
		"version": 1, "actor": "operator",
		"connectors":  []instance.Connector{{Name: "feed", Kind: "http", AllowedPrefixes: []string{server.URL + "/feed/"}, TokenEnvs: []string{name}}},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	deps := cli.Deps{Self: []string{os.Args[0], "metronome"}}
	client, _, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, deps, "--secret-file", name)
	defer stop()
	if err := client.Post(t.Context(), "/v1/workstreams/default/sources", "", flow.SourceSpec{
		Name: "feed", Command: "feed", Every: "1h", Params: map[string]string{"url": server.URL + "/feed/items", "token_env": name},
	}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-received:
		if !ok || os.Getenv(name) != "" {
			t.Fatal("bearer did not stay scoped to the HTTP child")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("HTTP child did not send a request")
	}
}

func TestServeHTTPIntakeOnly(t *testing.T) {
	const bearer = "example-reflectable-value"
	const item = `{"items":[{"ref":"FEED-1","title":"Example","owner":"owner"}]}`
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+bearer {
			t.Error("request did not use the configured bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/feed/malformed":
			io.WriteString(w, `{"items":[`)
		case "/feed/two-values":
			io.WriteString(w, item+item)
		case "/feed/wrong-type":
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, item)
		case "/feed/truncated":
			w.Header().Set("Content-Length", "1000")
			io.WriteString(w, item)
		case "/feed/too-large":
			bytes := strings.Repeat(" ", 1<<20)
			for range 17 {
				if _, err := io.WriteString(w, bytes); err != nil {
					return
				}
			}
		case "/feed/not-found":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, bearer)
		case "/feed/failed":
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, bearer)
		case "/feed/partial":
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, item)
		case "/feed/reflect":
			io.WriteString(w, `{"items":[{"ref":"FEED-1","title":"\u0065xample-reflectable-value","owner":"owner"}]}`)
		default:
			io.WriteString(w, item)
		}
	}))
	defer server.Close()
	t.Setenv("EXAMPLE_BEARER", bearer)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	profiles := []instance.Connector{{Name: "http-feed", Kind: "http", AllowedPrefixes: []string{server.URL + "/feed/"}, TokenEnvs: []string{"EXAMPLE_BEARER", "EXAMPLE_MISSING"}}}
	data := map[string]any{
		"version": 1, "actor": "operator", "connectors": profiles,
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	deps := cli.Deps{Self: []string{os.Args[0], "metronome"}}
	client, log, stop := startStoredLoopService(t, db, config, data, deps)
	const path = "/v1/workstreams/default/sources"
	post := func(path string, value any) {
		t.Helper()
		if err := client.Post(t.Context(), path, "", value, nil); err != nil {
			t.Fatal(err)
		}
	}
	board := func() api.Board {
		t.Helper()
		var board api.Board
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		return board
	}
	waitHealth := func(state string, after int64) int64 {
		t.Helper()
		var revision int64
		waitFor(t, func() bool {
			b := board()
			if len(b.Loops) != 1 || b.Loops[0].Kind != "intake" || b.Loops[0].Revision <= after || b.Loops[0].State != state {
				return false
			}
			row := b.Loops[0]
			if strings.Contains(row.LastError, bearer) || (state == "failing" && !strings.Contains(row.LastError, "nothing synced")) {
				t.Fatalf("unexpected health: %+v", row)
			}
			revision = row.Revision
			return true
		})
		return revision
	}
	for _, flags := range [][]string{
		{"--param", "url=" + server.URL + "/feed-other/items"},
		{"--param", "url=" + server.URL + "/feed/items", "--param", "token_env=UNAPPROVED"},
	} {
		runLoopCLI(t, client, 1, append([]string{"source", "add", "default", "feed", "--command", "http-feed"}, flags...)...)
	}
	if hits.Load() != 0 {
		t.Fatal("rejected configuration made a request")
	}
	post(path, flow.SourceSpec{Name: "feed", Command: "http-feed", Every: "1h", Params: map[string]string{"url": server.URL + "/feed/malformed", "token_env": "EXAMPLE_BEARER"}})
	revision := waitHealth("failing", 0)
	for _, endpoint := range []string{"two-values", "wrong-type", "truncated", "too-large", "not-found", "failed", "partial", "reflect", "missing"} {
		tokenEnv := "EXAMPLE_BEARER"
		if endpoint == "missing" {
			tokenEnv = "EXAMPLE_MISSING"
		}
		params := map[string]string{"url": server.URL + "/feed/" + endpoint, "token_env": tokenEnv}
		post(path+"/feed", flow.SourcePatch{Params: &params})
		revision = waitHealth("failing", revision)
		if len(board().Items) != 0 {
			t.Fatalf("%s synced a partial or invalid feed", endpoint)
		}
	}
	params := map[string]string{"url": server.URL + "/feed/items", "token_env": "EXAMPLE_BEARER"}
	post(path+"/feed", flow.SourcePatch{Params: &params})
	waitHealth("healthy", revision)
	if items := board().Items; len(items) != 1 || items[0].Source != "feed" || items[0].SourceTargetID != "" {
		t.Fatalf("HTTP did not sync as an intake-only source: %+v", items)
	}
	if strings.Contains(log.String(), bearer) {
		t.Fatal("service exposed bearer")
	}
	stop()
	previousHits := hits.Load()
	profiles[0].AllowedPrefixes = []string{server.URL + "/other/"}
	client, log, stop = startStoredLoopService(t, db, config, data, deps)
	waitHealth("stopped", 0)
	stop()
	if hits.Load() != previousHits || strings.Contains(log.String(), bearer) {
		t.Fatalf("changed policy fetched the old URL or leaked bearer: requests %d -> %d", previousHits, hits.Load())
	}
}
