package api_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// hungWriter accepts connections and never answers, like a writer that
// vanished without a reset.
func hungWriter(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go io.Copy(io.Discard, conn)
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	return "http://" + listener.Addr().String()
}

func post(t *testing.T, url, body string) (int, string, http.Header) {
	t.Helper()
	return postWith(t, url, body)
}

func postWith(t *testing.T, url, body string, header ...string) (int, string, http.Header) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got), resp.Header
}

func echoWriter(t *testing.T) *httptest.Server {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		io.WriteString(w, "echo:"+string(body))
	}))
	t.Cleanup(backend.Close)
	return backend
}

func TestStandbyAbandonsHungWriter(t *testing.T) {
	hung := hungWriter(t)
	t.Run("hold expires", func(t *testing.T) {
		standby := api.NewService()
		standby.StartStandby(500 * time.Millisecond)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(hung)
		// A keyed write is safe to repeat, so the client is told to retry.
		start := time.Now()
		code, _, header := postWith(t, front.URL+"/v1/workstreams", `{"name":"x"}`, "Idempotency-Key", "k1")
		if code != 503 || header.Get("Retry-After") != "1" || time.Since(start) > 3*time.Second {
			t.Fatalf("hung writer: %d retry-after %q after %s", code, header.Get("Retry-After"), time.Since(start))
		}
		// An unkeyed write reached the writer, which may have committed it: say so
		// instead of inviting a blind retry.
		code, _, header = post(t, front.URL+"/v1/workstreams", `{"name":"x"}`)
		if code != 502 || header.Get("Retry-After") != "" || header.Get("X-Metronome-Unavailable") != "" {
			t.Fatalf("hung writer, unkeyed write: %d retry-after %q unavailable %q", code, header.Get("Retry-After"), header.Get("X-Metronome-Unavailable"))
		}
	})
	t.Run("replayed to the next writer", func(t *testing.T) {
		var hits atomic.Int32
		good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			body, _ := io.ReadAll(r.Body)
			io.WriteString(w, "echo:"+string(body))
		}))
		defer good.Close()
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(hung)
		go func() {
			time.Sleep(300 * time.Millisecond)
			standby.SetWriterURL(good.URL)
		}()
		code, body, _ := postWith(t, front.URL+"/v1/workstreams", `{"name":"x"}`, "Idempotency-Key", "k2")
		if code != 200 || body != `echo:{"name":"x"}` {
			t.Fatalf("replayed request: %d %q", code, body)
		}
	})
	t.Run("unkeyed write is not replayed to the next writer", func(t *testing.T) {
		var hits atomic.Int32
		good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		defer good.Close()
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(hung)
		go func() {
			time.Sleep(300 * time.Millisecond)
			standby.SetWriterURL(good.URL)
		}()
		code, _, _ := post(t, front.URL+"/v1/workstreams", `{"name":"x"}`)
		if code != 502 || hits.Load() != 0 {
			t.Fatalf("unkeyed write after a writer switch: %d, %d hits on the new writer", code, hits.Load())
		}
	})
	t.Run("write that never reached the writer is replayed", func(t *testing.T) {
		dead, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadURL := "http://" + dead.Addr().String()
		dead.Close()
		good := echoWriter(t)
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		defer front.Close()
		standby.SetWriterURL(deadURL)
		go func() {
			time.Sleep(300 * time.Millisecond)
			standby.SetWriterURL(good.URL)
		}()
		code, body, _ := post(t, front.URL+"/v1/workstreams", `{"name":"x"}`)
		if code != 200 || body != `echo:{"name":"x"}` {
			t.Fatalf("unsent write: %d %q", code, body)
		}
	})
}

func TestStandbyReplaysAfterBrokenConnection(t *testing.T) {
	// breakingWriter drops the first `broken` connections after reading the
	// request, like a writer that dies or is force-closed mid-request.
	breakingWriter := func(t *testing.T, broken int32, reset bool) (*httptest.Server, *atomic.Int32) {
		var attempts atomic.Int32
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if attempts.Add(1) <= broken {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				if tcp, ok := conn.(*net.TCPConn); ok && reset {
					tcp.SetLinger(0)
				}
				conn.Close()
				return
			}
			io.WriteString(w, "echo:"+string(body))
		}))
		t.Cleanup(backend.Close)
		return backend, &attempts
	}
	standbyFor := func(t *testing.T, writer string) string {
		standby := api.NewService()
		standby.StartStandby(5 * time.Second)
		standby.SetStatus("standby")
		front := httptest.NewServer(standby)
		t.Cleanup(front.Close)
		standby.SetWriterURL(writer)
		return front.URL
	}
	for name, reset := range map[string]bool{"eof": false, "reset": true} {
		t.Run(name, func(t *testing.T) {
			t.Run("keyed write is replayed", func(t *testing.T) {
				backend, attempts := breakingWriter(t, 2, reset)
				code, body, _ := postWith(t, standbyFor(t, backend.URL)+"/v1/workstreams", `{"name":"y"}`, "Idempotency-Key", "k3")
				if code != 200 || body != `echo:{"name":"y"}` || attempts.Load() < 3 {
					t.Fatalf("after broken connection: %d %q, %d attempts", code, body, attempts.Load())
				}
			})
			t.Run("unkeyed write is not replayed", func(t *testing.T) {
				backend, attempts := breakingWriter(t, 2, reset)
				code, _, header := post(t, standbyFor(t, backend.URL)+"/v1/workstreams", `{"name":"y"}`)
				if code != 502 || attempts.Load() != 1 || header.Get("Retry-After") != "" || header.Get("X-Metronome-Unavailable") != "" {
					t.Fatalf("unkeyed write after broken connection: %d, %d attempts, retry-after %q", code, attempts.Load(), header.Get("Retry-After"))
				}
			})
			t.Run("write keyed only by X-Idempotency-Key is not replayed", func(t *testing.T) {
				backend, attempts := breakingWriter(t, 2, reset)
				code, _, _ := postWith(t, standbyFor(t, backend.URL)+"/v1/workstreams", `{"name":"y"}`, "X-Idempotency-Key", "k4")
				if code != 502 || attempts.Load() != 1 {
					t.Fatalf("X-Idempotency-Key write after broken connection: %d, %d attempts", code, attempts.Load())
				}
			})
			t.Run("read is replayed", func(t *testing.T) {
				backend, attempts := breakingWriter(t, 2, reset)
				code, _, _ := get(t, standbyFor(t, backend.URL), "/v1/workstreams")
				if code != 200 || attempts.Load() < 3 {
					t.Fatalf("read after broken connection: %d, %d attempts", code, attempts.Load())
				}
			})
		})
	}
}

func TestStandbyCapsHeldBodies(t *testing.T) {
	var hits, excessHits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "excess") {
			excessHits.Add(1)
		}
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-Metronome-Unavailable", "starting")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer backend.Close()
	standby := api.NewService()
	standby.SetHeldBodyLimit(1)
	standby.StartStandby(time.Second)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	standby.SetWriterURL(backend.URL)

	first := make(chan int, 1)
	go func() {
		code, _, _ := post(t, front.URL+"/v1/workstreams", `{"name":"held"}`)
		first <- code
	}()
	for hits.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	code, _, header := post(t, front.URL+"/v1/workstreams", `{"name":"excess"}`)
	if code != 503 || header.Get("Retry-After") != "1" || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("excess held request: %d retry-after %q after %s", code, header.Get("Retry-After"), time.Since(start))
	}
	// Past the cap a body is streamed once and not replayed; the held request's own retries are not counted.
	if got := excessHits.Load(); got > 1 {
		t.Fatalf("excess request reached the writer %d times, want at most once", got)
	}
	if code := <-first; code != 503 {
		t.Fatalf("held request: %d", code)
	}
	// The slot frees when the held request finishes.
	hits.Store(0)
	go func() {
		code, _, _ := post(t, front.URL+"/v1/workstreams", `{"name":"again"}`)
		first <- code
	}()
	<-first
	if hits.Load() == 0 {
		t.Fatal("held-body slot was not released")
	}
}

func TestStandbyForwardsClientAddress(t *testing.T) {
	seen := make(chan string, 2)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- strings.Join(r.Header.Values("X-Forwarded-For"), ", ")
	}))
	defer backend.Close()
	standby := api.NewService()
	standby.StartStandby(time.Second)
	standby.SetStatus("standby")
	standby.SetWriterURL(backend.URL)
	front := httptest.NewServer(standby)
	defer front.Close()
	get(t, front.URL, "/v1/workstreams")
	if got := <-seen; got != "127.0.0.1" {
		t.Fatalf("X-Forwarded-For without a proxy: %q", got)
	}
	get(t, front.URL, "/v1/workstreams", "X-Forwarded-For", "203.0.113.7")
	if got := <-seen; got != "203.0.113.7, 127.0.0.1" {
		t.Fatalf("X-Forwarded-For through a proxy: %q", got)
	}
}

// A burst of bodied writes larger than the buffer limit is still served while
// the writer is healthy: the excess is streamed to the writer unbuffered.
func TestStandbyServesBurstBeyondHeldBodyLimit(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandlers := func() { releaseOnce.Do(func() { close(release) }) }
	var arrived atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		arrived.Add(1)
		<-release
		io.WriteString(w, "echo:"+string(body))
	}))
	defer backend.Close()
	standby := api.NewService()
	standby.SetHeldBodyLimit(1)
	standby.StartStandby(5 * time.Second)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	// Deferred last so it runs first: closing the servers waits for handlers
	// blocked on release, so a failure must free them before it unwinds.
	defer releaseHandlers()
	standby.SetWriterURL(backend.URL)

	const requests = 4
	type result struct {
		code int
		body string
	}
	results := make(chan result, requests)
	for i := range requests {
		go func() {
			code, body, _ := post(t, front.URL+"/v1/workstreams", fmt.Sprintf(`{"n":%d}`, i))
			results <- result{code, body}
		}()
	}
	// All of them are in flight at the writer at once, though only one buffer slot exists.
	deadline := time.Now().Add(5 * time.Second)
	for arrived.Load() < requests && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := arrived.Load(); got != requests {
		t.Fatalf("%d of %d concurrent writes reached the writer", got, requests)
	}
	releaseHandlers()
	for range requests {
		if r := <-results; r.code != 200 || !strings.HasPrefix(r.body, "echo:") {
			t.Fatalf("burst request: %d %q", r.code, r.body)
		}
	}
}

// A zero hold leaves no time to forward: bodied writes get the retryable 503,
// not a bare 400.
func TestStandbyZeroHoldAnswersRetryable(t *testing.T) {
	backend := echoWriter(t)
	standby := api.NewService()
	standby.StartStandby(0)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	standby.SetWriterURL(backend.URL)
	code, _, header := post(t, front.URL+"/v1/workstreams", `{"name":"x"}`)
	if code != 503 || header.Get("Retry-After") != "1" {
		t.Fatalf("zero hold: %d retry-after %q", code, header.Get("Retry-After"))
	}
}

// A client that stalls mid-body is told to retry, not that its request is malformed.
func TestStandbySlowBodyAnswersRetryable(t *testing.T) {
	backend := echoWriter(t)
	standby := api.NewService()
	standby.SetBodyReadTimeout(200 * time.Millisecond)
	standby.StartStandby(5 * time.Second)
	standby.SetStatus("standby")
	front := httptest.NewServer(standby)
	defer front.Close()
	standby.SetWriterURL(backend.URL)

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Promise ten bytes and send two, then stall.
	fmt.Fprint(conn, "POST /v1/workstreams HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n{\"")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" {
		t.Fatalf("stalled body: %d retry-after %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

// A standby that stops, drains or is fenced does not switch writers, so a
// forward already sent to a healthy writer finishes instead of being cancelled.
func TestStandbyStopLetsInFlightForwardsFinish(t *testing.T) {
	for _, status := range []string{"draining", "stopped", "fenced"} {
		t.Run(status, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseHandlers := func() { releaseOnce.Do(func() { close(release) }) }
			var arrived atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				arrived.Add(1)
				<-release
				io.WriteString(w, "echo:"+string(body))
			}))
			defer backend.Close()
			standby := api.NewService()
			standby.StartStandby(5 * time.Second)
			standby.SetStatus("standby")
			front := httptest.NewServer(standby)
			defer front.Close()
			defer releaseHandlers()
			standby.SetWriterURL(backend.URL)

			type result struct {
				code int
				body string
			}
			results := make(chan result, 2)
			go func() {
				code, body, _ := post(t, front.URL+"/v1/workstreams", `{"name":"unkeyed"}`)
				results <- result{code, body}
			}()
			go func() {
				code, body, _ := postWith(t, front.URL+"/v1/workstreams", `{"name":"keyed"}`, "Idempotency-Key", "k-"+status)
				results <- result{code, body}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for arrived.Load() < 2 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := arrived.Load(); got != 2 {
				t.Fatalf("%d of 2 forwards reached the writer", got)
			}
			standby.SetStatus(status)
			select {
			case r := <-results:
				t.Fatalf("forward ended when the standby became %s: %d %q", status, r.code, r.body)
			case <-time.After(300 * time.Millisecond):
			}
			releaseHandlers()
			for range 2 {
				select {
				case r := <-results:
					if r.code != 200 || !strings.HasPrefix(r.body, "echo:") {
						t.Fatalf("forward after the standby became %s: %d %q", status, r.code, r.body)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("forward did not finish after the standby became %s", status)
				}
			}
		})
	}
}
