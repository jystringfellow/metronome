package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestBoardCacheHTTPVersions(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Excluded", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	health := supervise.NewHealth(func() time.Time { return now }, nil)
	reads := newReviewReadStore()
	h := handler(eng, health, nil, nil, reads, nil)
	get := func(tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/board?label=selected", nil)
		req.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	count := func(want uint64) {
		t.Helper()
		builds, serializations := BoardCacheCounts(h)
		if builds != want || serializations != want {
			t.Fatalf("build/serialize = %d/%d want %d", builds, serializations, want)
		}
	}
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			if get("").Code != 200 {
				t.Error("cold request failed")
			}
		})
	}
	group.Wait()
	count(1)
	initial := get("")
	tag := initial.Header().Get("ETag")
	for range 32 {
		group.Go(func() {
			if res := get(tag); res.Code != 304 || res.Body.Len() != 0 {
				t.Error("warm request failed")
			}
		})
	}
	group.Wait()
	count(1)
	if _, err := eng.SetOwner(t.Context(), "pat", "", "I1", "lee"); err != nil {
		t.Fatal(err)
	}
	changed := get(tag)
	count(2)
	if changed.Code != 200 || changed.Header().Get("ETag") == tag || !bytes.Equal(initial.Body.Bytes(), changed.Body.Bytes()) {
		t.Fatal("event did not invalidate")
	}
	loop := supervise.Loop{Name: "poll", Every: time.Minute, Round: func(ctx context.Context) error {
		supervise.ReporterFrom(ctx).SetGaps([]supervise.LoopGap{{Target: "example", ExpiresAt: now.Add(time.Second)}})
		return nil
	}}
	health.Register([]supervise.Loop{loop})
	supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
	changed = get(changed.Header().Get("ETag"))
	count(3)
	now = now.Add(time.Second)
	changed = get(changed.Header().Get("ETag"))
	count(4)
	if changed.Code != 200 {
		t.Fatal("gap expiry did not invalidate")
	}
	health.Register([]supervise.Loop{loop})
	health.Unregister("unknown")
	if get(changed.Header().Get("ETag")).Code != 304 {
		t.Fatal("no-op health writes invalidated")
	}
	count(4)
	health.Unregister(loop.Name)
	changed = get(changed.Header().Get("ETag"))
	if changed.Code != 200 {
		t.Fatal("loop removal did not invalidate")
	}
	count(5)
	gen := reviewReadGen{repo: "acme/app", number: 1, headSHA: "head", headSeenAt: now}
	req := ReviewReadRequest{SliceID: "I1.1", Parts: []ReviewReadPart{{Part: "snapshot.reviews", Reason: "partial", ObservedAt: now}}}
	reads.apply(req, gen)
	changed = get(changed.Header().Get("ETag"))
	count(6)
	reads.apply(req, gen)
	if get(changed.Header().Get("ETag")).Code != 304 {
		t.Fatal("duplicate invalidated")
	}
	count(6)
}

func TestBoardCacheCoalesces(t *testing.T) {
	cache := newBoardCache()
	version := boardVersion{seq: 1}
	var builds atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	build := func() (*boardEntry, error) {
		if builds.Add(1) == 1 {
			close(started)
		}
		<-release
		return encodeBoard(version, "tip", Board{})
	}
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			if _, err := cache.get(boardQueryKey{}, version, build); err != nil {
				t.Error(err)
			}
		})
	}
	<-started
	close(release)
	group.Wait()
	if builds.Load() != 1 {
		t.Fatalf("builds = %d", builds.Load())
	}
}

func TestBoardCacheEviction(t *testing.T) {
	cache := newBoardCache()
	version := boardVersion{seq: 1}
	for index := range boardCacheLimit + 1 {
		_, err := cache.get(boardQueryKey{label: fmt.Sprint(index)}, version, func() (*boardEntry, error) {
			return encodeBoard(version, "tip", Board{})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) != boardCacheLimit || cache.entries[boardQueryKey{label: "0"}] != nil {
		t.Fatal("FIFO bound not enforced")
	}
}

func TestBoardCacheOlderBuild(t *testing.T) {
	cache := newBoardCache()
	old, fresh := boardVersion{seq: 1}, boardVersion{seq: 2, health: 1}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_, err := cache.get(boardQueryKey{}, old, func() (*boardEntry, error) {
			close(started)
			<-release
			return encodeBoard(old, "old", Board{})
		})
		if err != nil {
			t.Error(err)
		}
	}()
	<-started
	entry, err := cache.get(boardQueryKey{}, fresh, func() (*boardEntry, error) { return encodeBoard(fresh, "fresh", Board{}) })
	close(release)
	<-finished
	if err != nil || cache.entries[boardQueryKey{}].entry != entry {
		t.Fatal("old build overwrote new generation", err)
	}
	for _, version := range []boardVersion{old, {seq: 3}} {
		if _, err := cache.get(boardQueryKey{}, version, func() (*boardEntry, error) { t.Error("built stale generation"); return nil, nil }); err != errBoardResample {
			t.Fatal(err)
		}
	}
}

func TestBoardConditionalHTTP(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler(eng)
	get := func(method, encoding, tag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/v1/board", nil)
		request.Header.Set("Accept-Encoding", encoding)
		request.Header.Set("If-None-Match", tag)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	identity := get(http.MethodGet, "", "")
	tag := identity.Header().Get("ETag")
	if identity.Code != 200 || tag == "" || identity.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("identity: %d %v", identity.Code, identity.Header())
	}
	for _, malformed := range []string{`"unclosed, ` + tag, `*, ` + tag, `"other" ` + tag} {
		if response := get(http.MethodGet, "", malformed); response.Code != 200 {
			t.Fatalf("malformed validator matched: %q", malformed)
		}
	}
	for _, encoding := range []string{"", "gzip", "*", "gzip;q=0, *"} {
		response := get(http.MethodGet, encoding, "")
		head := get(http.MethodHead, encoding, "")
		if head.Code != 200 || head.Body.Len() != 0 {
			t.Fatal("HEAD body or status")
		}
		for _, key := range []string{"ETag", "Vary", "Cache-Control", "Content-Type", "Content-Length", "Content-Encoding"} {
			if head.Header().Get(key) != response.Header().Get(key) {
				t.Fatalf("HEAD differs: %s", key)
			}
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, condition := range []string{tag, `"other,tag", W/` + tag, "*"} {
			response := get(method, "gzip;q=0", condition)
			if response.Code != 304 || response.Body.Len() != 0 || response.Header().Get("ETag") != tag || response.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("conditional: %d %v %s", response.Code, response.Header(), response.Body)
			}
		}
	}
	compressed := get(http.MethodGet, "gzip; q = 0.5", tag)
	if compressed.Code != 200 || compressed.Header().Get("Content-Encoding") != "gzip" || compressed.Header().Get("ETag") == tag {
		t.Fatalf("gzip: %d %v", compressed.Code, compressed.Header())
	}
	reader, err := gzip.NewReader(compressed.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	payload, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(payload, identity.Body.Bytes()) {
		t.Fatal("gzip payload differs", err)
	}
	if response := get(http.MethodGet, "gzip", compressed.Header().Get("ETag")); response.Code != 304 || response.Body.Len() != 0 {
		t.Fatal("gzip validator did not match")
	}
	handler = Handler(eng)
	if response := get(http.MethodGet, "", tag); response.Code != 200 || response.Header().Get("ETag") == tag {
		t.Fatal("validator survived service replacement")
	}
}

func TestBoardCacheInFlightCapacity(t *testing.T) {
	cache := newBoardCache()
	version := boardVersion{seq: 1}
	started := make(chan struct{}, boardCacheLimit)
	release := make(chan struct{})
	var workers sync.WaitGroup
	for index := range boardCacheLimit {
		workers.Go(func() {
			_, err := cache.get(boardQueryKey{label: fmt.Sprint(index)}, version, func() (*boardEntry, error) {
				started <- struct{}{}
				<-release
				return encodeBoard(version, "tip", Board{})
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	for range boardCacheLimit {
		<-started
	}
	query := boardQueryKey{label: "overflow"}
	var builds int
	for range 2 {
		if _, err := cache.get(query, version, func() (*boardEntry, error) {
			builds++
			return encodeBoard(version, "tip", Board{})
		}); err != nil {
			t.Error(err)
		}
	}
	cache.mu.Lock()
	bounded := len(cache.entries) == boardCacheLimit && cache.entries[query] == nil && len(cache.completed) == 0
	cache.mu.Unlock()
	close(release)
	workers.Wait()
	if !bounded || builds != 2 || len(cache.completed) != boardCacheLimit {
		t.Fatal("overflow was retained or a running flight was evicted")
	}
	oldest := cache.completed[0]
	if _, err := cache.get(query, version, func() (*boardEntry, error) { return encodeBoard(version, "tip", Board{}) }); err != nil {
		t.Fatal(err)
	}
	if cache.entries[oldest] != nil || len(cache.entries) != boardCacheLimit || len(cache.completed) != boardCacheLimit {
		t.Fatal("completed FIFO eviction failed")
	}
}

func TestBoardCacheFailedAndMismatchedBuilds(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(fmt.Sprint(mismatch), func(t *testing.T) {
			cache := newBoardCache()
			query := boardQueryKey{}
			version := boardVersion{seq: 1}
			_, err := cache.get(query, version, func() (*boardEntry, error) {
				if mismatch {
					return encodeBoard(boardVersion{seq: 2}, "new tip", Board{})
				}
				return nil, io.ErrUnexpectedEOF
			})
			if (!mismatch && err != io.ErrUnexpectedEOF) || len(cache.entries) != 0 || len(cache.completed) != 0 {
				t.Fatal("failed/mismatched entry retained", err)
			}
			entry, err := cache.get(query, version, func() (*boardEntry, error) { return encodeBoard(version, "tip", Board{}) })
			if err != nil || cache.entries[query].entry != entry || len(cache.completed) != 1 {
				t.Fatal("retry did not populate cache", err)
			}
		})
	}
}

func TestBoardEncodingNegotiation(t *testing.T) {
	for _, test := range []struct {
		header string
		gzip   bool
	}{
		{"", false}, {"br", false}, {"gzip", true}, {"GZip ; Q = 0.2", true},
		{"gzip;q=0", false}, {"gzip;q=0, *;q=1", false}, {"*;q=.5", true},
		{"gzip;q=bogus", false}, {"gzip;q=-1", false}, {"gzip;q=2", false},
		{"gzip;q=NaN", false}, {"br, gzip;q=0.001", true}, {"*;q=0", false},
	} {
		t.Run(test.header, func(t *testing.T) {
			if acceptsGzip(test.header) != test.gzip {
				t.Fatalf("Accept-Encoding %q: want gzip %v", test.header, test.gzip)
			}
		})
	}
}

func TestBoardConditionalHeaders(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(eng)
	request := func(method string, encodings, validators []string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/board", nil)
		for _, value := range encodings {
			req.Header.Add("Accept-Encoding", value)
		}
		for _, value := range validators {
			req.Header.Add("If-None-Match", value)
		}
		res := httptest.NewRecorder()
		res.Header().Add("Vary", "Origin, accept-encoding")
		res.Header().Add("Vary", "Origin")
		h.ServeHTTP(res, req)
		return res
	}
	identity := request("GET", nil, nil)
	gzip := request("GET", []string{"br", "GZip; q=0.5"}, nil)
	if gzip.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("multiline encoding was ignored")
	}
	for _, tag := range []string{identity.Header().Get("ETag"), gzip.Header().Get("ETag")} {
		if len(tag) != 66 || tag[0] != '"' || tag[len(tag)-1] != '"' {
			t.Fatal("not a quoted strong SHA-256 validator", tag)
		}
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, tc := range []struct {
			encoding []string
			tag      string
		}{
			{nil, identity.Header().Get("ETag")}, {[]string{"gzip"}, gzip.Header().Get("ETag")},
		} {
			response := request(method, tc.encoding, []string{`"other"`, "W/" + tc.tag})
			if response.Code != 304 || response.Body.Len() != 0 || len(response.Header().Values("Vary")) != 1 || response.Header().Get("Vary") != "Origin, accept-encoding" {
				t.Fatalf("multiline conditional: %d %v", response.Code, response.Header())
			}
			mismatch := request(method, tc.encoding, []string{`"other"`})
			if mismatch.Code != 200 || mismatch.Header().Get("Vary") != "Origin, accept-encoding" || (method == "HEAD" && mismatch.Body.Len() != 0) {
				t.Fatal("mismatch or Vary", mismatch.Code, mismatch.Header())
			}
		}
	}
	if builds, serializations := BoardCacheCounts(h); builds != 1 || serializations != 1 {
		t.Fatalf("representation variants rebuilt: %d/%d", builds, serializations)
	}
}

func TestBoardCacheFIFOWithRunningFlight(t *testing.T) {
	cache := newBoardCache()
	version := boardVersion{seq: 1}
	query := boardQueryKey{label: "running"}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_, err := cache.get(query, version, func() (*boardEntry, error) {
			close(started)
			<-release
			return encodeBoard(version, "tip", Board{})
		})
		if err != nil {
			t.Error(err)
		}
	}()
	<-started
	for index := range boardCacheLimit {
		_, err := cache.get(boardQueryKey{label: fmt.Sprint(index)}, version, func() (*boardEntry, error) { return encodeBoard(version, "tip", Board{}) })
		if err != nil {
			t.Error(err)
		}
	}
	cache.mu.Lock()
	retained := cache.entries[query] != nil && cache.entries[boardQueryKey{label: "0"}] == nil && len(cache.entries) == boardCacheLimit
	cache.mu.Unlock()
	close(release)
	<-finished
	if !retained || len(cache.completed) != boardCacheLimit {
		t.Fatal("running flight evicted or FIFO bookkeeping leaked")
	}
}

func TestBoardConcurrentGzip(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(eng)
	identity := httptest.NewRecorder()
	h.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/v1/board", nil))
	if identity.Code != http.StatusOK {
		t.Fatal("identity request failed", identity.Code)
	}
	responses := make([]*httptest.ResponseRecorder, 32)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for index := range responses {
		workers.Go(func() {
			<-start
			req := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			responses[index] = httptest.NewRecorder()
			h.ServeHTTP(responses[index], req)
		})
	}
	close(start)
	workers.Wait()
	for _, response := range responses {
		if response.Code != http.StatusOK || response.Header().Get("Content-Encoding") != "gzip" || response.Header().Get("ETag") == identity.Header().Get("ETag") {
			t.Fatalf("gzip response: %d %v", response.Code, response.Header())
		}
		if response.Header().Get("ETag") != responses[0].Header().Get("ETag") || !bytes.Equal(response.Body.Bytes(), responses[0].Body.Bytes()) {
			t.Fatal("concurrent gzip responses differ")
		}
		reader, err := gzip.NewReader(bytes.NewReader(response.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		payload, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || !bytes.Equal(payload, identity.Body.Bytes()) {
			t.Fatalf("gzip payload differs: read %v, close %v", readErr, closeErr)
		}
	}
	if builds, serializations := BoardCacheCounts(h); builds != 1 || serializations != 1 {
		t.Fatalf("concurrent gzip rebuilt: %d/%d", builds, serializations)
	}
}

func TestBoardCacheNoWorkLoopRun(t *testing.T) {
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := supervise.NewHealth(func() time.Time { return now }, nil)
	loop := supervise.Loop{Name: "poll", Every: time.Minute, Round: func(context.Context) error { return nil }}
	run := func() {
		supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{
			Health: health, Now: func() time.Time { return now },
			Wait: func(context.Context, time.Duration) error { return context.Canceled },
		})
	}
	run()
	h := handler(eng, health, nil, nil, newReviewReadStore(), nil)
	get := func(tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
		req.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	initial := get("")
	if initial.Code != http.StatusOK || get(initial.Header().Get("ETag")).Code != http.StatusNotModified {
		t.Fatal("board did not settle after the first run")
	}
	seq, version := eng.LastSeq(), health.Version()
	now = now.Add(time.Second)
	run()
	changed := get(initial.Header().Get("ETag"))
	if eng.LastSeq() != seq || health.Version() <= version || changed.Code != http.StatusOK || changed.Header().Get("ETag") == initial.Header().Get("ETag") || bytes.Equal(initial.Body.Bytes(), changed.Body.Bytes()) {
		t.Fatal("healthy no-work round did not invalidate the board independently of flow events")
	}
	if get(changed.Header().Get("ETag")).Code != http.StatusNotModified {
		t.Fatal("board did not settle after the second run")
	}
	if builds, serializations := BoardCacheCounts(h); builds != 2 || serializations != 2 {
		t.Fatalf("no-work round builds/serializations: %d/%d", builds, serializations)
	}
}
