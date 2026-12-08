package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func pathDeps(t *testing.T, hc *http.Client) cli.Deps {
	t.Helper()
	return cli.Deps{HTTP: hc, ConfigDir: t.TempDir(), Getenv: func(key string) string {
		if key == "METRONOME_TOKEN" {
			return "synthetic-token"
		}
		return ""
	}}
}

type pathObservation struct {
	method, path, query, fragment, pattern, id, authorization string
}

func observePath(r *http.Request, key string) pathObservation {
	return pathObservation{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.URL.Fragment, r.Pattern, r.PathValue(key), r.Header.Get("Authorization")}
}

func TestReleaseDoneExternalRefPath(t *testing.T) {
	engine, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "AB#123", Title: "Example", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	before := engine.LastSeq()
	handler := api.Handler(engine)
	observations := make(chan pathObservation, 1)
	responses := make(chan *httptest.ResponseRecorder, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		observations <- observePath(r, "id")
		responses <- rec
		for key, values := range rec.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer server.Close()
	var out, stderr bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"--server", server.URL, "--as", "pat", "release-done", "AB#123"}, &out, &stderr, pathDeps(t, server.Client()))
	if code != 1 || !strings.Contains(stderr.String(), "not_found") || strings.Contains(stderr.String(), "without HTTPS") {
		t.Fatalf("exit %d: %s %s", code, &out, &stderr)
	}
	select {
	case got := <-observations:
		want := pathObservation{method: "POST", path: "/v1/items/AB%23123/release-done", pattern: "POST /v1/items/{id}/release-done", id: "AB#123", authorization: "Bearer synthetic-token"}
		if got != want {
			t.Fatalf("request = %+v, want %+v", got, want)
		}
	default:
		t.Fatal("no request reached the API")
	}
	rec := <-responses
	var failure flow.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound || failure.Code != flow.CodeNotFound || failure.Message != "unknown item \"AB#123\"" {
		t.Fatalf("response %d: %s", rec.Code, rec.Body)
	}
	if engine.LastSeq() != before {
		t.Fatal("failed release changed the event log")
	}
	engine.View(func(s *flow.State) {
		if s.Items["I1"].Ref != "AB#123" || s.Items["I1"].Status != flow.ItemReady {
			t.Fatalf("item changed: %+v", s.Items["I1"])
		}
	})
}

func TestCLIRequestPathSegments(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "slices.json")
	if err := os.WriteFile(plan, []byte(`[{"title":"Example","repo":"acme/app"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	commands := []struct {
		name, prefix, suffix, key string
		existing                  bool
		args                      func(string) []string
	}{
		{"release-done", "/v1/items/", "/release-done", "id", false, func(id string) []string { return []string{"release-done", id} }},
		{"plan-drop", "/v1/items/", "/plan/drop", "id", false, func(id string) []string { return []string{"plan", "drop", id} }},
		{"plan-propose", "/v1/items/", "/plan/propose", "id", false, func(id string) []string { return []string{"plan", "propose", id, "--slices", plan} }},
		{"plan-approve", "/v1/items/", "/plan/approve", "id", false, func(id string) []string { return []string{"plan", "approve", id} }},
		{"slice-drop", "/v1/slices/", "/drop", "id", true, func(id string) []string { return []string{"slice", "drop", id} }},
		{"merge-veto", "/v1/slices/", "/auto-merge/veto", "id", true, func(id string) []string { return []string{"merge", "veto", id, "--reason", "Wait"} }},
		{"merge-hold-release", "/v1/slices/", "/merge-hold/release", "id", true, func(id string) []string { return []string{"merge-hold", "release", id} }},
		{"answer", "/v1/flags/", "/resolve", "id", false, func(id string) []string { return []string{"answer", id, "Go"} }},
		{"ask-run", "/v1/runs/", "/flag", "id", false, func(id string) []string {
			return []string{"ask", "--run", id, "--type", "decide", "--question", "Proceed?"}
		}},
		{"propose-run", "/v1/runs/", "/propose", "id", false, func(id string) []string { return []string{"plan", "propose", "I1", "--run", id, "--slices", plan} }},
		{"report", "/v1/runs/", "/heartbeat", "id", false, func(id string) []string { return []string{"report", id} }},
		{"submit", "/v1/runs/", "/submit", "id", false, func(id string) []string { return []string{"submit", id, "--branch", "example"} }},
		{"drop", "/v1/runs/", "/release", "id", false, func(id string) []string { return []string{"drop", id} }},
		{"github-event", "/v1/github/", "", "event", false, func(id string) []string { return []string{"github", id, "--slice", "I1.1"} }},
	}
	for _, command := range commands {
		for _, value := range []struct{ input, encoded string }{
			{"AB#123", "AB%23123"}, {"AB?123", "AB%3F123"}, {"AB%123", "AB%25123"}, {"AB/123", "AB%2F123"}, {"AB%2F123", "AB%252F123"}, {".", "%2E"}, {"..", "%2E%2E"},
		} {
			if command.existing && (value.input == "." || value.input == "..") {
				continue
			}
			t.Run(command.name+"/"+value.input, func(t *testing.T) {
				pattern := "POST " + command.prefix + "{" + command.key + "}" + command.suffix
				mux := http.NewServeMux()
				observations := make(chan pathObservation, 2)
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
					observations <- observePath(r, command.key)
					_, _ = w.Write([]byte("{}"))
				})
				server := httptest.NewServer(mux)
				defer server.Close()
				var out, stderr bytes.Buffer
				args := append([]string{"--server", server.URL, "--as", "pat"}, command.args(value.input)...)
				code := cli.RunWithDeps(t.Context(), args, &out, &stderr, pathDeps(t, server.Client()))
				if code != 0 {
					t.Fatalf("exit %d: %s %s", code, &out, &stderr)
				}
				select {
				case got := <-observations:
					want := pathObservation{method: "POST", path: command.prefix + value.encoded + command.suffix, pattern: pattern, id: value.input, authorization: "Bearer synthetic-token"}
					if got != want {
						t.Fatalf("request = %+v, want %+v", got, want)
					}
				default:
					t.Fatal("request did not match route")
				}
				if len(observations) != 0 {
					t.Fatal("multiple requests")
				}
			})
		}
	}
}
