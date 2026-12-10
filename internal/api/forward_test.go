package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func readyWriter(t *testing.T) *api.Service {
	t.Helper()
	svc := api.NewService()
	db := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.Bootstrap(eng, db)
	svc.Ready(eng, db)
	return svc
}

func get(t *testing.T, base, path string, header ...string) (int, string, http.Header) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

func TestStandbyForwardsToWriter(t *testing.T) {
	writer := readyWriter(t)
	var forwarded atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Metronome-Forwarded") != "" {
			forwarded.Add(1)
		}
		writer.ServeHTTP(w, r)
	}))
	defer backend.Close()
	standby := api.NewService()
	standby.StartStandby(5 * time.Second)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	standby.SetWriterURL(backend.URL)

	for _, path := range []string{"/v1/workstreams", "/v1/board", "/v1/no-such-route"} {
		wantCode, wantBody, _ := get(t, backend.URL, path)
		code, body, _ := get(t, front.URL, path)
		if code != wantCode || body != wantBody {
			t.Fatalf("%s: forwarded %d %q, direct %d %q", path, code, body, wantCode, wantBody)
		}
	}
	if forwarded.Load() < 3 {
		t.Fatalf("writer saw %d forwarded requests, want at least 3", forwarded.Load())
	}
	// A standby answers its own probes, and names the writer it forwards to.
	code, body, _ := get(t, front.URL, "/readyz")
	if code != 200 || !strings.Contains(body, `"standby"`) || !strings.Contains(body, backend.URL) {
		t.Fatalf("standby readyz: %d %s", code, body)
	}
}

func TestStandbyHoldsThroughSwitchThenServes(t *testing.T) {
	var mode atomic.Int32 // 0: switching (writer answers starting), 1: new writer serves
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode.Load() == 0 {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-Metronome-Unavailable", "starting")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "served by new writer")
	}))
	defer backend.Close()
	t.Run("new writer advertised", func(t *testing.T) {
		mode.Store(0)
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(backend.URL)
		go func() {
			time.Sleep(300 * time.Millisecond)
			mode.Store(1)
			standby.SetWriterURL("")
			standby.SetWriterURL(backend.URL)
		}()
		start := time.Now()
		code, body, _ := get(t, front.URL, "/v1/workstreams")
		if code != 200 || body != "served by new writer" || time.Since(start) < 250*time.Millisecond {
			t.Fatalf("held request: %d %q after %s", code, body, time.Since(start))
		}
	})
	t.Run("standby takes over", func(t *testing.T) {
		mode.Store(0)
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(backend.URL)
		go func() {
			time.Sleep(300 * time.Millisecond)
			db := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
			if err != nil {
				t.Error(err)
				return
			}
			standby.Bootstrap(eng, db)
			standby.Ready(eng, db)
		}()
		code, _, _ := get(t, front.URL, "/v1/workstreams")
		if code != 200 {
			t.Fatalf("held request after takeover: %d", code)
		}
	})
	t.Run("held write keeps its body across takeover", func(t *testing.T) {
		mode.Store(0)
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(backend.URL)
		db := store.NewMemory()
		eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(300 * time.Millisecond)
			standby.Bootstrap(eng, db)
			standby.Ready(eng, db)
		}()
		request, err := http.NewRequest(http.MethodPost, front.URL+"/v1/workstreams", strings.NewReader(`{"name":"held"}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(api.HeaderActor, "pat")
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("held write after takeover: %d %s", resp.StatusCode, body)
		}
		code, list, _ := get(t, front.URL, "/v1/workstreams")
		if code != 200 || !strings.Contains(list, `"held"`) {
			t.Fatalf("workstream from held write missing: %d %s", code, list)
		}
	})
}

func TestStandbyHoldExpiresWith503(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	standby := api.NewService()
	standby.StartStandby(400 * time.Millisecond)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	for name, writer := range map[string]string{"unreachable writer": url, "no writer": ""} {
		standby.SetWriterURL(writer)
		start := time.Now()
		code, _, header := get(t, front.URL, "/v1/workstreams")
		if code != 503 || header.Get("Retry-After") != "1" || time.Since(start) < 350*time.Millisecond {
			t.Fatalf("%s: %d retry-after %q after %s", name, code, header.Get("Retry-After"), time.Since(start))
		}
	}
}

func TestStandbyDoesNotForwardForwardedRequests(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer backend.Close()
	standby := api.NewService()
	standby.StartStandby(200 * time.Millisecond)
	standby.SetStatus("standby")
	standby.SetWriterURL(backend.URL)
	front := httptest.NewServer(standby)
	defer front.Close()
	code, _, _ := get(t, front.URL, "/v1/workstreams", "X-Metronome-Forwarded", "1")
	if code != 503 || hits.Load() != 0 {
		t.Fatalf("forwarded request looped: %d, %d hits", code, hits.Load())
	}
}

func TestReadinessWithForwarding(t *testing.T) {
	standby := api.NewService()
	standby.StartStandby(time.Second)
	standby.SetWriterURL("http://192.0.2.1:7340")
	// Draining and fenced do not return to an earlier state, so the order matters.
	for _, step := range []struct {
		state string
		want  int
	}{{"standby", 200}, {"taking_over", 200}, {"draining", 503}, {"fenced", 503}} {
		state, want := step.state, step.want
		standby.SetStatus(state)
		response := httptest.NewRecorder()
		standby.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Code != want {
			t.Fatalf("%s readyz: %d", state, response.Code)
		}
	}
}
