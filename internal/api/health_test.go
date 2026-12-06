package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/buildinfo"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestStandbyReadinessAndHold(t *testing.T) {
	svc := api.NewService()
	svc.StartStandby(time.Millisecond)
	for _, state := range []struct {
		name string
		code int
	}{{"starting", 503}, {"standby", 200}, {"taking_over", 200}} {
		svc.SetStatus(state.name)
		response := httptest.NewRecorder()
		svc.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Code != state.code || !strings.Contains(response.Body.String(), state.name) {
			t.Fatalf("%s: %d %s", state.name, response.Code, response.Body.String())
		}
	}
	response := httptest.NewRecorder()
	svc.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/workstreams", nil))
	if response.Code != 503 || response.Header().Get("Retry-After") != "1" {
		t.Fatalf("hold timeout: %d %s", response.Code, response.Body.String())
	}
	db := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.Bootstrap(eng, db)
	svc.Ready(eng, db)
	response = httptest.NewRecorder()
	svc.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "ready") {
		t.Fatalf("ready: %d %s", response.Code, response.Body.String())
	}
	svc.SetStatus("draining")
	svc.Ready(eng, db)
	response = httptest.NewRecorder()
	svc.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != 503 || !strings.Contains(response.Body.String(), "draining") {
		t.Fatalf("draining: %d %s", response.Code, response.Body.String())
	}
	svc.SetStatus("fenced")
	response = httptest.NewRecorder()
	svc.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/workstreams", nil))
	if response.Code != 503 {
		t.Fatalf("fenced: %d", response.Code)
	}
	svc.WaitHandlers()
}

type unexpectedSlackKeyAuth struct{ t *testing.T }

func (auth unexpectedSlackKeyAuth) Authenticate(context.Context, string) (oidc.Identity, error) {
	auth.t.Error("a reserved Slack key reached authentication")
	return oidc.Identity{}, fmt.Errorf("unexpected authentication")
}

func TestReservedSlackRequestID(t *testing.T) {
	db := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"handler", "starting", "bootstrapping", "ready"} {
		t.Run(state, func(t *testing.T) {
			var handler http.Handler = api.Handler(eng)
			if state != "handler" {
				svc := api.NewService(api.AuthOptions{Authenticator: unexpectedSlackKeyAuth{t}})
				if state == "bootstrapping" {
					svc.Bootstrap(eng, db)
				} else if state == "ready" {
					svc.Ready(eng, db)
				}
				handler = svc
			}
			for _, keys := range [][]string{{"slack:internal"}, {"slack:internal", "normal"}, {"normal", "slack:internal"}, {"normal, slack:internal"}} {
				req := httptest.NewRequest(http.MethodPost, "/v1/proposals", nil)
				req.Header.Set("Authorization", "Bearer example")
				for _, key := range keys {
					req.Header.Add(api.HeaderRequestID, key)
				}
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "reserved idempotency key") || strings.Contains(res.Body.String(), "slack:internal") {
					t.Fatalf("reserved key returned %d: %s", res.Code, res.Body.String())
				}
			}
		})
	}
}

func TestHealthReportsBuild(t *testing.T) {
	for _, state := range []string{"starting", "ready", "authenticated service"} {
		t.Run(state, func(t *testing.T) {
			svc := api.NewService()
			if state == "authenticated service" {
				svc = api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}})
			}
			if state != "starting" {
				db := store.NewMemory()
				eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
				if err != nil {
					t.Fatal(err)
				}
				svc.Ready(eng, db)
			}
			server := httptest.NewServer(svc)
			defer server.Close()
			body := checkProbe(t, server, "/healthz", 200, `"status":"ok"`)
			var info buildinfo.Info
			var fields map[string]json.RawMessage
			if json.Unmarshal(body, &info) != nil || json.Unmarshal(body, &fields) != nil || !reflect.DeepEqual(info, buildinfo.Get()) {
				t.Fatalf("incorrect build body: %s", body)
			}
			for _, key := range []string{"version", "commit", "modified"} {
				if fields[key] == nil {
					t.Errorf("missing %s in %s", key, body)
				}
			}
			resp, body := request(t, server, http.MethodHead, "/healthz")
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" || len(body) != 0 {
				t.Fatalf("HEAD: status=%d headers=%v body=%s", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

func checkProbe(t *testing.T, server *httptest.Server, path string, code int, want string) []byte {
	t.Helper()
	resp, body := request(t, server, http.MethodGet, path)
	if resp.StatusCode != code || resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), want) {
		t.Fatalf("%s: status=%d headers=%v body=%s", path, resp.StatusCode, resp.Header, body)
	}
	return body
}

func TestProbesBeforeReady(t *testing.T) {
	server := httptest.NewServer(api.NewService())
	defer server.Close()
	checkProbe(t, server, "/healthz", 200, `"status":"ok"`)
	checkProbe(t, server, "/readyz", 503, `"status":"starting"`)
	resp, body := request(t, server, http.MethodGet, "/v1/board")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || !strings.Contains(string(body), `"code":"unavailable"`) {
		t.Fatalf("board: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	resp, body = request(t, server, http.MethodHead, "/healthz")
	if resp.StatusCode != 200 || len(body) != 0 {
		t.Fatalf("HEAD: %d %s", resp.StatusCode, body)
	}
}

func TestBootstrapKeepsManagementLocal(t *testing.T) {
	ctx := t.Context()
	db := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Bootstrap(eng, db)
	httpServer := httptest.NewServer(svc)
	defer httpServer.Close()
	checkProbe(t, httpServer, "/readyz", 503, `"status":"starting"`)
	const path = "/v1/workstreams"
	remote := api.Client{BaseURL: httpServer.URL, Actor: "owner"}
	if err := remote.Post(ctx, path, "", api.WorkstreamCreateRequest{Name: "outside"}, nil); err == nil || eng.LastSeq() != 0 {
		t.Fatalf("outside request ran during bootstrap: %v", err)
	}
	local := api.Client{BaseURL: httpServer.URL, Actor: "owner", HTTP: api.LocalHTTP(svc)}
	if err := local.Post(ctx, path, "", api.WorkstreamCreateRequest{Name: "inside"}, nil); err != nil {
		t.Fatal(err)
	}
	svc.Ready(eng, db)
	checkProbe(t, httpServer, "/readyz", 200, `"last_seq":2`)
	if err := remote.Post(ctx, path, "", api.WorkstreamCreateRequest{Name: "outside"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestProbesAfterReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metronome.db")
	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if eng.LastSeq() != 0 {
		t.Fatal("nonzero empty sequence")
	}
	result, err := eng.SyncBacklog(t.Context(), "pat", "sync", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "first", Owner: "pat"}, {Ref: "ACME-2", Title: "second", Owner: "pat"}})
	if err != nil || len(result.Events) != 2 || eng.LastSeq() != 2 {
		t.Fatalf("sync: %+v err=%v seq=%d", result, err, eng.LastSeq())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eng, err = flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.Ready(eng, db)
	server := httptest.NewServer(svc)
	defer server.Close()
	checkProbe(t, server, "/readyz", 200, fmt.Sprintf(`"last_seq":%d`, len(result.Events)))
	checkProbe(t, server, "/healthz", 200, `"status":"ok"`)
	resp, body := request(t, server, http.MethodGet, "/v1/board")
	var board api.Board
	if err := json.Unmarshal(body, &board); err != nil || resp.StatusCode != 200 || len(board.Items) != 2 {
		t.Fatalf("board: %d %s %v", resp.StatusCode, body, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	body = checkProbe(t, server, "/readyz", 503, `"status":"unavailable"`)
	var failure map[string]string
	if err := json.Unmarshal(body, &failure); err != nil || failure["error"] == "" {
		t.Fatalf("failure: %s %v", body, err)
	}
	checkProbe(t, server, "/healthz", 200, `"status":"ok"`)
}

func TestStandbyBootstrapAndTerminalAdmission(t *testing.T) {
	for _, terminal := range []string{"stopped", "fenced"} {
		t.Run(terminal, func(t *testing.T) {
			svc := api.NewService()
			svc.StartStandby(time.Second)
			svc.SetStatus("taking_over")
			db := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
			if err != nil {
				t.Fatal(err)
			}
			svc.Bootstrap(eng, db)
			remote := &api.Client{BaseURL: "http://example.com", Actor: "owner", HTTP: api.LocalHTTP(svc)}
			if err := remote.Post(t.Context(), "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: "inside"}, nil); err != nil {
				t.Fatal(err)
			}
			probe := httptest.NewRecorder()
			svc.ServeHTTP(probe, httptest.NewRequest("GET", "/readyz", nil))
			if probe.Code != 200 || !strings.Contains(probe.Body.String(), "taking_over") {
				t.Fatal("bootstrap changed readiness")
			}
			// All application routes, including pre-authentication routes, stay held.
			done := make(chan int, 3)
			for _, path := range []string{"/v1/workstreams", "/v1/auth/config", "/"} {
				go func() {
					r := httptest.NewRecorder()
					svc.ServeHTTP(r, httptest.NewRequest("GET", path, nil))
					done <- r.Code
				}()
			}
			svc.SetStatus(terminal)
			svc.Ready(eng, db)
			for range 3 {
				select {
				case code := <-done:
					if code != 503 {
						t.Fatalf("terminal response: %d", code)
					}
				case <-time.After(time.Second):
					t.Fatal("terminal did not wake waiter")
				}
			}
			svc.WaitHandlers()
			probe = httptest.NewRecorder()
			svc.ServeHTTP(probe, httptest.NewRequest("GET", "/readyz", nil))
			if probe.Code != 503 || !strings.Contains(probe.Body.String(), terminal) {
				t.Fatal("late Ready reopened admission")
			}
		})
	}
}

func TestStandbyPublishesSourceReaderBeforeReady(t *testing.T) {
	ctx := t.Context()
	db := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	policy, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "feed", Kind: "intake", Command: []string{"true"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops = policy
	eng, err := flow.NewEngine(ctx, cfg, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := []flow.BacklogItem{{Ref: "example-1", Title: "Example", Owner: "operator"}}
	if _, err := eng.IntakeBacklog(ctx, "operator", "", "default", items); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AddSource(ctx, "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "feed"}); err != nil {
		t.Fatal(err)
	}
	svc := api.NewService()
	svc.StartStandby(time.Second)
	svc.SetStatus("taking_over")
	svc.Bootstrap(eng, db)
	var reads atomic.Int32
	svc.Sources(func(context.Context, string, flow.StoredSource) ([]flow.BacklogItem, error) {
		reads.Add(1)
		return items, nil
	})
	request := func() *http.Request {
		req := httptest.NewRequest("POST", "http://example.com/v1/workstreams/default/sources/incoming/adopt", strings.NewReader(`{"refs":["example-1"],"dry_run":true}`))
		req.Header.Set(api.HeaderActor, "operator")
		req.RequestURI = ""
		return req
	}
	// Even trusted local Bootstrap requests cannot use the final source reader.
	resp, err := api.LocalHTTP(svc).Do(request())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 409 || reads.Load() != 0 {
		t.Fatalf("bootstrap exposed source reader: status=%d reads=%d", resp.StatusCode, reads.Load())
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		response := httptest.NewRecorder()
		svc.ServeHTTP(response, request())
		done <- response
	}()
	defer func() { svc.SetStatus("stopped"); <-exited; svc.WaitHandlers() }()
	select {
	case response := <-done:
		t.Fatalf("adoption escaped hold: %d %s", response.Code, response.Body)
	case <-time.After(20 * time.Millisecond):
	}
	if reads.Load() != 0 {
		t.Fatal("held request queried the source")
	}
	svc.Ready(eng, db)
	select {
	case response := <-done:
		if response.Code != 200 || reads.Load() != 1 || !strings.Contains(response.Body.String(), `"dry_run":true`) {
			t.Fatalf("ready handler lost source reader: %d %s reads=%d", response.Code, response.Body, reads.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("Ready did not wake held adoption")
	}
}
