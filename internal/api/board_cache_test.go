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
			if get(tag).Code != 304 {
				t.Error("warm request failed")
			}
		})
	}
	group.Wait()
	count(1)
	if _, err := eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Excluded", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	changed := get(tag)
	count(2)
	if changed.Code != 200 || changed.Header().Get("ETag") == tag {
		t.Fatal("event did not invalidate")
	}
	// Registration and gaps change the loop-health representation without a log event.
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
	gen := reviewReadGen{repo: "acme/app", number: 1, headSHA: "head", headSeenAt: now}
	req := ReviewReadRequest{SliceID: "I1.1", Parts: []ReviewReadPart{{Part: "snapshot.reviews", Reason: "partial", ObservedAt: now}}}
	reads.apply(req, gen)
	changed = get(changed.Header().Get("ETag"))
	count(5)
	reads.apply(req, gen)
	if get(changed.Header().Get("ETag")).Code != 304 {
		t.Fatal("duplicate invalidated")
	}
	count(5)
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
