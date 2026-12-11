package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

const refreshServeOrigin = "http://127.0.0.1:9"

// refreshServe is a running PostgreSQL-backed serve whose board session is signed in and whose identity
// provider can hold a refresh in flight, with a clock the test moves forward to make the token due.
type refreshServe struct {
	t         *testing.T
	dsn       string
	base      string
	writer    *store.Postgres
	cookie    *http.Cookie
	hash      [sha256.Size]byte
	offset    atomic.Int64
	entered   chan struct{}
	abandoned chan struct{}
	release   func()
	cancel    context.CancelFunc
	done      chan int
}

// startRefreshServe starts serve with durable board sessions and signs one operator in. The identity
// provider holds every refresh_token grant until release is called or the call is abandoned; the grant
// then returns a rotated refresh token and a fresh access token.
func startRefreshServe(t *testing.T, budget time.Duration) *refreshServe {
	t.Helper()
	dsn := pgtest.URL(t)
	cleanStartupEnv(t)
	t.Setenv("METRONOME_TEST_DB", dsn)
	t.Setenv(boardSessionKeyEnv, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, api.BoardSessionKeySize)))
	address := cliPostgresListener(t)
	r := &refreshServe{t: t, dsn: dsn, entered: make(chan struct{}), abandoned: make(chan struct{})}
	var enterOnce, abandonOnce, releaseOnce sync.Once
	freed := make(chan struct{})
	r.release = func() { releaseOnce.Do(func() { close(freed) }) }
	t.Cleanup(r.release)
	now := func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())) }

	issuer := oidctest.New(t)
	access := func(at time.Time) string {
		return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome", "sub": "owner-sub",
			"preferred_username": "owner", "exp": at.Add(time.Hour).Unix()})
	}
	issuer.Device = func(url.Values) map[string]any {
		return map[string]any{"device_code": "example-device", "user_code": "EXAMPLE", "verification_uri": issuer.URL + "/verify", "expires_in": 600, "interval": 1}
	}
	issuer.Token = func(form url.Values) map[string]any {
		if form.Get("grant_type") == "refresh_token" {
			return map[string]any{"access_token": access(now()), "refresh_token": "refresh-2"}
		}
		return map[string]any{"access_token": access(time.Now()), "refresh_token": "refresh-1"}
	}
	issuer.Hook = func(req *http.Request) {
		if req.URL.Path != "/token" {
			return
		}
		// Reading the body to its end lets the server notice when the client abandons the call.
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if form, err := url.ParseQuery(string(body)); err != nil || form.Get("grant_type") != "refresh_token" {
			return
		}
		enterOnce.Do(func() { close(r.entered) })
		select {
		case <-req.Context().Done():
			abandonOnce.Do(func() { close(r.abandoned) })
		case <-freed:
		}
	}

	config := filepath.Join(t.TempDir(), "instance.json")
	data, err := json.Marshal(map[string]any{"version": 1, "actor": "owner", "operators": []string{"owner"},
		"auth": map[string]any{"issuer": issuer.URL, "audience": "metronome", "actor_claim": "preferred_username", "client_id": "board",
			"board_origin": refreshServeOrigin, "board_durable_sessions": true},
		"workstreams": []map[string]any{{"name": "default", "owners": []string{"owner"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, data, 0o600); err != nil {
		t.Fatal(err)
	}

	oldOpen, oldBudget := servePostgresWriter, serveShutdownBudget
	opened := make(chan *store.Postgres, 1)
	servePostgresWriter = func(ctx context.Context, dsn string, marker bool) (*store.Postgres, error) {
		writer, err := oldOpen(ctx, dsn, marker)
		if err == nil {
			opened <- writer
		}
		return writer, err
	}
	serveShutdownBudget = budget
	t.Cleanup(func() { servePostgresWriter, serveShutdownBudget = oldOpen, oldBudget })

	ctx, cancel := context.WithCancel(t.Context())
	r.cancel = cancel
	r.done = make(chan int, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		r.done <- RunWithDeps(ctx, []string{"serve", "--config", config, "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h"},
			io.Discard, io.Discard, Deps{Now: now})
	}()
	t.Cleanup(func() { cancel(); r.release(); awaitCLIValue(t, exited) })
	r.base = awaitCLIValue(t, address)
	cliPostgresState(t, r.base, "ready")
	r.writer = awaitCLIValue(t, opened)
	r.cookie = r.signIn()
	r.hash = sha256.Sum256([]byte(r.cookie.Value))
	return r
}

func (r *refreshServe) post(path string, cookies ...*http.Cookie) *http.Response {
	r.t.Helper()
	request, err := http.NewRequestWithContext(r.t.Context(), http.MethodPost, r.base+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	request.Header.Set("Origin", refreshServeOrigin)
	request.Header.Set("X-Metronome-Board", "1")
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	response.Body.Close()
	return response
}

func namedCookie(response *http.Response, name string) *http.Cookie {
	for _, cookie := range response.Cookies() {
		if cookie.Name == name && cookie.Value != "" {
			return cookie
		}
	}
	return nil
}

func (r *refreshServe) signIn() *http.Cookie {
	r.t.Helper()
	started := r.post("/v1/session/start")
	pending := namedCookie(started, "metronome-pending")
	if started.StatusCode != http.StatusOK || pending == nil {
		r.t.Fatalf("device start: %d", started.StatusCode)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		polled := r.post("/v1/session/poll", pending)
		if polled.StatusCode == http.StatusOK {
			if session := namedCookie(polled, "metronome-session"); session != nil {
				return session
			}
			r.t.Fatal("device sign-in set no session cookie")
		}
		if polled.StatusCode != http.StatusAccepted {
			r.t.Fatalf("device poll: %d", polled.StatusCode)
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.t.Fatal("device sign-in did not complete")
	return nil
}

// whoamiDue moves the clock to just before the access token expires and asks who the session is in the
// background, which sends a refresh to the identity provider. The returned channel carries the status
// code, or 0 when the client gave up. cancelClient abandons the request.
func (r *refreshServe) whoamiDue() (status <-chan int, cancelClient context.CancelFunc) {
	r.t.Helper()
	r.offset.Store(int64(55 * time.Minute))
	ctx, cancel := context.WithCancel(r.t.Context())
	result := make(chan int, 1)
	go func() {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/v1/whoami", nil)
		if err != nil {
			result <- 0
			return
		}
		request.AddCookie(r.cookie)
		response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
		if err != nil {
			result <- 0
			return
		}
		response.Body.Close()
		result <- response.StatusCode
	}()
	awaitCLIValue(r.t, r.entered)
	return result, cancel
}

func (r *refreshServe) row() store.BoardSession {
	r.t.Helper()
	row, found, err := r.writer.GetBoardSession(r.t.Context(), r.hash)
	if err != nil || !found {
		r.t.Fatalf("stored session: found %t, %v", found, err)
	}
	return row
}

// assertWriterHeld fails when the writer lock was already released, which is when a successor can open.
func (r *refreshServe) assertWriterHeld(when string) {
	r.t.Helper()
	successor, err := store.OpenPostgres(r.t.Context(), r.dsn)
	if err == nil {
		successor.Close()
		r.t.Errorf("writer lock was released %s", when)
	} else if !errors.Is(err, store.ErrLocked) {
		r.t.Errorf("probe for the writer lock %s: %v", when, err)
	}
}

// A refresh whose rotated token has already arrived finishes persisting before the writer is released, and
// the successor sees the rotated row.
func TestServePostgresShutdownPersistsFetchedRefresh(t *testing.T) {
	r := startRefreshServe(t, 15*time.Second)
	before := r.row()
	oldHook := serveBeforeHTTPShutdown
	paused, resume := make(chan struct{}), make(chan struct{})
	var pauseOnce, resumeOnce sync.Once
	unblock := func() { resumeOnce.Do(func() { close(resume) }) }
	serveBeforeHTTPShutdown = func(*api.Service) { pauseOnce.Do(func() { close(paused); <-resume }) }
	t.Cleanup(func() { unblock(); serveBeforeHTTPShutdown = oldHook })

	status, _ := r.whoamiDue()
	r.cancel()
	awaitCLIValue(t, paused)
	// Shutdown has begun and the writer is still open. The provider now answers: the rotated token arrives,
	// is verified and is persisted while serve waits for the handlers.
	r.release()
	deadline := time.Now().Add(10 * time.Second)
	for r.row().Generation == before.Generation {
		if time.Now().After(deadline) {
			t.Fatal("the fetched refresh was not persisted during shutdown")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code := awaitCLIValue(t, status); code != http.StatusOK {
		t.Fatalf("the caller of the refreshed session got %d", code)
	}
	unblock()
	if code := awaitCLIValue(t, r.done); code != 0 {
		t.Fatalf("serve exit=%d", code)
	}
	successor, err := store.OpenPostgres(t.Context(), r.dsn)
	if err != nil {
		t.Fatal("serve kept the writer lock after shutdown:", err)
	}
	defer successor.Close()
	after, found, err := successor.GetBoardSession(t.Context(), r.hash)
	if err != nil || !found || after.Generation != before.Generation+1 || bytes.Equal(after.Envelope, before.Envelope) {
		t.Fatalf("the successor does not see the rotated session: found %t, generation %d (was %d), %v", found, after.Generation, before.Generation, err)
	}
}

// A refresh still waiting on the identity provider is cancelled by the main shutdown path, and
// WaitRefreshes joins it before the writer is released.
func TestServePostgresShutdownCancelsAndJoinsBlockedRefresh(t *testing.T) {
	r := startRefreshServe(t, 15*time.Second)
	oldCancel := serveCancelRefreshes
	reached := make(chan struct{})
	serveCancelRefreshes = func(svc *api.Service) {
		defer close(reached)
		select {
		case <-r.abandoned:
			t.Error("the refresh was cancelled before the shutdown cancel step ran")
		default:
		}
		oldCancel(svc)
		select {
		case <-r.abandoned:
		case <-time.After(5 * time.Second):
			t.Error("the identity provider call was not cancelled")
			return
		}
		joined := make(chan struct{})
		go func() { svc.WaitRefreshes(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("WaitRefreshes did not return while the provider still held the refresh")
		}
		if _, _, err := r.writer.GetBoardSession(context.Background(), r.hash); err != nil {
			t.Errorf("the writer refused a read before the refresh was joined: %v", err)
		}
		r.assertWriterHeld("before the refresh was joined")
	}
	t.Cleanup(func() { serveCancelRefreshes = oldCancel })

	status, cancelClient := r.whoamiDue()
	cancelClient()
	awaitCLIValue(t, status)
	r.cancel()
	awaitCLIValue(t, reached)
	if code := awaitCLIValue(t, r.done); code != 0 {
		t.Fatalf("serve exit=%d", code)
	}
	successor, err := store.OpenPostgres(t.Context(), r.dsn)
	if err != nil {
		t.Fatal("serve kept the writer lock after shutdown:", err)
	}
	defer successor.Close()
}

// When the shutdown budget runs out, admission closes and the refresh is cancelled by the deadline itself.
// A write that arrives afterwards sees ErrReleased, and the refresh is still joined before the release.
func TestServePostgresShutdownDeadlineCancelsRefresh(t *testing.T) {
	r := startRefreshServe(t, 20*time.Millisecond)
	row := r.row()
	oldCutoff, oldCancel, oldHook := serveAdmissionClosed, serveCancelRefreshes, serveBeforeHTTPShutdown
	cutoff, reached := make(chan struct{}), make(chan struct{})
	serveAdmissionClosed = func() { close(cutoff) }
	// Keep shutdown busy past the budget so the deadline, not the main path, is what closes admission.
	serveBeforeHTTPShutdown = func(*api.Service) {
		select {
		case <-cutoff:
		case <-time.After(5 * time.Second):
			t.Error("the shutdown deadline never closed admission")
		}
	}
	serveCancelRefreshes = func(svc *api.Service) {
		defer close(reached)
		select {
		case <-r.abandoned:
		default:
			t.Error("the shutdown deadline did not cancel the refresh")
		}
		joined := make(chan struct{})
		go func() { svc.WaitRefreshes(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("WaitRefreshes did not return while the provider still held the refresh")
		}
		r.assertWriterHeld("before the refresh was joined")
		oldCancel(svc)
	}
	t.Cleanup(func() {
		serveAdmissionClosed, serveCancelRefreshes, serveBeforeHTTPShutdown = oldCutoff, oldCancel, oldHook
	})

	status, cancelClient := r.whoamiDue()
	cancelClient()
	awaitCLIValue(t, status)
	r.cancel()
	awaitCLIValue(t, cutoff)
	awaitCLIValue(t, r.abandoned)
	// A refresh that finished its provider call after the cutoff would persist now.
	applied, err := r.writer.UpdateBoardSession(t.Context(), row, row.Generation)
	if applied || !errors.Is(err, store.ErrReleased) {
		t.Fatalf("a late UpdateBoardSession: applied %t, %v; want ErrReleased", applied, err)
	}
	awaitCLIValue(t, reached)
	_ = awaitCLIValue(t, r.done) // deadline expiry is allowed to report a shutdown error
	successor, err := store.OpenPostgres(t.Context(), r.dsn)
	if err != nil {
		t.Fatal("serve kept the writer lock after shutdown:", err)
	}
	defer successor.Close()
	if stored, found, err := successor.GetBoardSession(t.Context(), r.hash); err != nil || !found || stored.Generation != row.Generation {
		t.Fatalf("the cancelled refresh changed the stored session: found %t, generation %d, %v", found, stored.Generation, err)
	}
}
