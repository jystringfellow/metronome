package api_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

// holdRefresh makes the token endpoint hold every refresh_token grant it receives until the test calls
// release or the caller abandons the request. entered closes when the first refresh reaches the issuer and
// abandoned closes when a held request's connection is cancelled, which is what a cancelled refresh
// context does to the in-flight call. Other grants pass through to the fixture's handler.
func (f *boardFixture) holdRefresh() (entered, abandoned <-chan struct{}, release func()) {
	f.t.Helper()
	enter, abandon, free := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var enterOnce, abandonOnce, freeOnce sync.Once
	release = func() { freeOnce.Do(func() { close(free) }) }
	f.t.Cleanup(release)
	hook := func(r *http.Request) {
		if r.URL.Path != "/token" {
			return
		}
		// Reading the body to its end lets the server notice when the client goes away.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if form, err := url.ParseQuery(string(body)); err != nil || form.Get("grant_type") != "refresh_token" {
			return
		}
		enterOnce.Do(func() { close(enter) })
		select {
		case <-r.Context().Done():
			abandonOnce.Do(func() { close(abandon) })
		case <-free:
		}
	}
	f.issuerHook.Store(&hook)
	return enter, abandon, release
}

func (f *boardFixture) refreshingSession(t *testing.T, issuerToken func(url.Values) map[string]any) *http.Cookie {
	t.Helper()
	f.refresh = "refresh-1"
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	f.issuer.Token = issuerToken
	return cookie
}

func TestDurableBoardSessionRefreshDevice(t *testing.T) {
	f := newBoardFixture(t, false)
	var calls atomic.Int64
	cookie := f.refreshingSession(t, func(form url.Values) map[string]any {
		calls.Add(1)
		if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "refresh-1" || form.Get("client_id") != "board" {
			t.Errorf("unexpected refresh form: %v", form)
		}
		return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour), "refresh_token": "refresh-2"}
	})
	row, _ := storedSession(t, f.storage, cookie)
	if !row.Expires.Equal(f.now().Add(24 * time.Hour)) {
		t.Fatalf("session Expires is not fixed to the maximum lifetime: %v", row.Expires)
	}
	f.assertSession(cookie, "operator")
	if calls.Load() != 0 {
		t.Fatal("refreshed before the token neared expiry")
	}
	f.offset.Add(int64(59 * time.Minute))
	id := f.assertSession(cookie, "operator")
	if calls.Load() != 1 || !id.SessionExpires.Equal(row.Expires) {
		t.Fatalf("calls %d, session expires %v, want fixed %v", calls.Load(), id.SessionExpires, row.Expires)
	}
	updated, _ := storedSession(t, f.storage, cookie)
	envelope, ok := api.OpenBoardSessionEnvelope(f.backend.Load(), updated)
	if !ok || updated.Generation != 2 || envelope["refresh_token"] != "refresh-2" ||
		envelope["token_expires"] != f.now().Add(time.Hour).UTC().Format(time.RFC3339) {
		t.Fatalf("updated envelope: %v, %t, generation %d", envelope, ok, updated.Generation)
	}
	f.assertSession(cookie, "operator")
	if calls.Load() != 1 {
		t.Fatal("refreshed again with a fresh token")
	}
}

func TestDurableBoardSessionRefreshRejectsMismatch(t *testing.T) {
	for name, result := range map[string]func(*boardFixture) map[string]any{
		"revoked": func(*boardFixture) map[string]any { return map[string]any{"error": "invalid_grant"} },
		"other subject": func(f *boardFixture) map[string]any {
			return map[string]any{"id_token": f.token("operator", "other-sub", time.Hour)}
		},
		"other actor": func(f *boardFixture) map[string]any {
			return map[string]any{"id_token": f.token("intruder", "operator-sub", time.Hour)}
		},
		"no ID token": func(*boardFixture) map[string]any { return map[string]any{"access_token": "opaque"} },
		"expired ID token": func(f *boardFixture) map[string]any {
			return map[string]any{"id_token": f.token("operator", "operator-sub", -time.Second)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t, false)
			cookie := f.refreshingSession(t, func(url.Values) map[string]any { return result(f) })
			f.offset.Add(int64(59 * time.Minute))
			assertSignedOut(t, f, f.storage, cookie)
		})
	}
}

func TestDurableBoardSessionRefreshTransient(t *testing.T) {
	for _, code := range []string{"server_error", "temporarily_unavailable"} {
		t.Run(code, func(t *testing.T) {
			f := newBoardFixture(t, false)
			cookie := f.refreshingSession(t, func(url.Values) map[string]any { return map[string]any{"error": code} })
			f.offset.Add(int64(59 * time.Minute))
			f.assertSession(cookie, "operator")
			f.offset.Add(int64(2 * time.Minute))
			f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 503)
			if _, found := storedSession(t, f.storage, cookie); !found {
				t.Fatal("transient failure deleted the session")
			}
			f.issuer.Token = func(url.Values) map[string]any {
				return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)}
			}
			f.offset.Add(int64(6 * time.Second))
			f.assertSession(cookie, "operator")
		})
	}
}

func TestDurableBoardSessionRefreshAfterSignOutCannotRestore(t *testing.T) {
	f := newBoardFixture(t, false)
	release, entered := make(chan struct{}), make(chan struct{})
	cookie := f.refreshingSession(t, func(url.Values) map[string]any {
		close(entered)
		<-release
		return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour), "refresh_token": "refresh-2"}
	})
	f.offset.Add(int64(59 * time.Minute))
	done := make(chan boardResponse, 1)
	go func() {
		done <- f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
	}()
	<-entered
	f.request(f.marked(sessionSignOut, cookie)).check(t, 200, "-"+sessionCookie)
	close(release)
	(<-done).check(t, 401, "-"+sessionCookie)
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("a refresh finishing after sign-out restored the session")
	}
}

func TestDurableBoardSessionCancelRefreshes(t *testing.T) {
	f := newBoardFixture(t, false)
	f.refresh = "refresh-1"
	svc := f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	f.issuer.Token = func(url.Values) map[string]any { return map[string]any{"error": "server_error"} }
	// The issuer holds the refresh until the test releases it, so only a cancelled refresh context can end the call.
	entered, abandoned, release := f.holdRefresh()
	calls := f.tokens.Load()
	f.offset.Add(int64(59 * time.Minute))
	done := make(chan boardResponse, 1)
	go func() {
		done <- f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
	}()
	awaitBoard(t, entered, "refresh to reach the issuer")
	select {
	case <-abandoned:
		t.Fatal("refresh was abandoned before it was cancelled")
	default:
	}
	svc.CancelRefreshes()
	svc.CancelRefreshes()
	awaitBoard(t, abandoned, "the issuer call to be abandoned")
	joined := make(chan struct{})
	go func() { svc.WaitRefreshes(); close(joined) }()
	awaitBoard(t, joined, "WaitRefreshes while the issuer still holds the refresh")
	// The token is not yet expired, so the caller keeps its session and the row survives the cancelled refresh.
	if response := awaitBoard(t, done, "the request"); response.status != 200 {
		t.Fatalf("cancelled refresh before token expiry: %d", response.status)
	}
	if _, found := storedSession(t, f.storage, cookie); !found {
		t.Fatal("cancelling the refresh deleted the session")
	}
	// Admission is closed: later requests are served from the stored session and never reach the issuer again.
	after := f.tokens.Load()
	f.assertSession(cookie, "operator")
	if f.tokens.Load() != after || after != calls+1 {
		t.Fatalf("token endpoint calls: %d after cancel, %d after the next request, %d before the refresh", after, f.tokens.Load(), calls)
	}
	release()
	svc.WaitRefreshes()
}

// refreshInFlight signs in a refreshable session and holds its refresh at the issuer until release is called.
func (f *boardFixture) refreshInFlight(t *testing.T) (cookie *http.Cookie, release func(), done <-chan boardResponse) {
	t.Helper()
	f.refresh = "refresh-1"
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie = f.signIn("operator", "operator-sub", time.Hour)
	f.issuer.Token = func(form url.Values) map[string]any {
		if form.Get("grant_type") == "refresh_token" {
			return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour), "refresh_token": "refresh-2"}
		}
		return *f.result.Load()
	}
	entered, _, release := f.holdRefresh()
	f.offset.Add(int64(59 * time.Minute))
	response := make(chan boardResponse, 1)
	go func() {
		response <- f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
	}()
	awaitBoard(t, entered, "refresh to reach the issuer")
	return cookie, release, response
}

func TestDurableBoardSessionRefreshAfterEvictionCannotRestore(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie, release, done := f.refreshInFlight(t)
	// Sixteen newer sign-ins for the actor push the older, earlier-expiring session out of the per-actor cap.
	for range 16 {
		f.signIn("operator", "operator-sub", time.Hour)
	}
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("the per-actor cap did not evict the session being refreshed")
	}
	release()
	awaitBoard(t, done, "the request").check(t, 401, "-"+sessionCookie)
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("a refresh finishing after eviction restored the session")
	}
}

func TestDurableBoardSessionRefreshAfterExpiryCannotRestore(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie, release, done := f.refreshInFlight(t)
	// The session reaches its fixed expiry and is swept while the refresh is still at the issuer.
	f.offset.Add(int64(24 * time.Hour))
	if err := f.storage.DeleteExpiredBoardSessions(t.Context(), f.now()); err != nil {
		t.Fatal(err)
	}
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("the expiry sweep kept the session being refreshed")
	}
	release()
	awaitBoard(t, done, "the request").check(t, 401, "-"+sessionCookie)
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("a refresh finishing after expiry restored the session")
	}
}

func TestDurableBoardSessionRefreshAfterNewerRefreshCannotOverwrite(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie, release, done := f.refreshInFlight(t)
	// Another refresh lands first and moves the row to the next generation.
	newer, _ := storedSession(t, f.storage, cookie)
	original := newer.Generation
	if applied, err := f.storage.UpdateBoardSession(t.Context(), newer, original); err != nil || !applied {
		t.Fatalf("newer refresh: applied %t, %v", applied, err)
	}
	release()
	awaitBoard(t, done, "the request").check(t, 401, "-"+sessionCookie)
	row, found := storedSession(t, f.storage, cookie)
	if !found || row.Generation != original+1 || !bytes.Equal(row.Envelope, newer.Envelope) {
		t.Fatalf("the older refresh overwrote or removed the newer row: found %t, generation %d, want %d", found, row.Generation, original+1)
	}
}

// TestDurableBoardSessionBindingMismatchDispatchesNoRefresh proves that a session sealed under another
// issuer, sign-in mode or client ID is refused before any refresh is dispatched, even when its token is due.
func TestDurableBoardSessionBindingMismatchDispatchesNoRefresh(t *testing.T) {
	spy := func(t *testing.T, f *boardFixture) (*oidc.IDTokenVerifier, *atomic.Int64) {
		upstream, requests := oidctest.New(t), new(atomic.Int64)
		upstream.Hook = func(*http.Request) { requests.Add(1) }
		return &oidc.IDTokenVerifier{Keys: &oidc.KeySet{Issuer: upstream.URL, Now: f.now}, ClientID: "board"}, requests
	}
	device := map[string]func(*api.AuthOptions){
		"issuer":    func(o *api.AuthOptions) { o.Config.Issuer = "https://issuer.example.com" },
		"mode":      func(o *api.AuthOptions) { o.BoardClientID = "board"; o.Config.Scopes = []string{"openid"} },
		"device ID": func(o *api.AuthOptions) { o.Config.ClientID = "other-board" },
	}
	for name, change := range device {
		t.Run("device/"+name, func(t *testing.T) {
			f := newBoardFixture(t, false)
			f.refresh = "refresh-1"
			f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
			cookie := f.signIn("operator", "operator-sub", time.Hour)
			f.offset.Add(int64(59 * time.Minute))
			before := f.tokens.Load()
			verifier, touched := spy(t, f)
			changed := f.options
			changed.BoardIDVerifier = verifier
			change(&changed)
			f.useDurable(changed, f.storage, durableKey, 24*time.Hour)
			assertSignedOut(t, f, f.storage, cookie)
			if f.tokens.Load() != before {
				t.Fatalf("a refresh was dispatched for a mismatched session: %d token endpoint calls", f.tokens.Load()-before)
			}
			if touched.Load() != 0 {
				t.Fatalf("the board ID verifier was used for a mismatched session: %d requests", touched.Load())
			}
		})
	}
	t.Run("redirect/client ID", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{})
		f.refresh = "refresh-1"
		f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
		cookie, _ := f.redirectSignIn("operator")
		f.offset.Add(int64(3*time.Hour - time.Minute))
		before := f.tokens.Load()
		changed := f.options
		changed.BoardClientID = "other-board-web"
		f.useDurable(changed, f.storage, durableKey, 24*time.Hour)
		assertSignedOut(t, f, f.storage, cookie)
		if f.tokens.Load() != before {
			t.Fatalf("a refresh was dispatched for a mismatched session: %d token endpoint calls", f.tokens.Load()-before)
		}
	})
}

// TestDurableBoardSessionRefreshContract runs the refresh contract for every combination of sign-in mode
// and selected token. The refresh response always carries both tokens: the selected one is valid for the
// stored identity and the other names a different subject, so only the selected token can pass.
func TestDurableBoardSessionRefreshContract(t *testing.T) {
	for _, mode := range []string{"device", "redirect"} {
		for _, selected := range []string{"id_token", "access_token"} {
			t.Run(mode+"/"+selected, func(t *testing.T) {
				var f *boardFixture
				var cookie *http.Cookie
				var good, other func(time.Duration) string
				if mode == "device" {
					f = newBoardFixture(t, false)
					f.options.Config.CLIToken = selected
					f.refresh = "refresh-1"
					f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
					good = func(d time.Duration) string { return f.token("operator", "operator-sub", d) }
					other = func(d time.Duration) string { return f.token("operator", "other-sub", d) }
					pending := f.started().cookies[0]
					response := f.finish(pending, map[string]any{"id_token": good(time.Hour), "access_token": good(time.Hour), "refresh_token": f.refresh})
					response.check(t, 200, "-"+pendingCookie, sessionCookie)
					cookie = response.cookies[1]
				} else {
					f = newRedirectFixture(t, redirectOptions{cliToken: selected})
					f.refresh = "refresh-1"
					f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
					sign := func(aud, sub string, d time.Duration) string {
						return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": f.issuer.URL, "aud": aud, "sub": sub,
							"preferred_username": "operator@example.com", "email_verified": true, "exp": f.now().Add(d).Unix()})
					}
					cookie, _ = f.redirectSignIn("operator")
					redirectID := func(d time.Duration, sub string) string { return sign(boardClient, sub, d) }
					redirectAccess := func(d time.Duration, sub string) string { return sign("metronome", sub, d) }
					good = func(d time.Duration) string {
						if selected == "id_token" {
							return redirectID(d, "operator-sub")
						}
						return redirectAccess(d, "operator-sub")
					}
					other = func(d time.Duration) string {
						if selected == "id_token" {
							return redirectAccess(d, "other-sub")
						}
						return redirectID(d, "other-sub")
					}
				}
				row, _ := storedSession(t, f.storage, cookie)
				if !row.Expires.Equal(f.now().Add(24 * time.Hour)) {
					t.Fatalf("session Expires is not fixed to the maximum lifetime: %v", row.Expires)
				}
				var calls atomic.Int64
				const lifetime = 90 * time.Minute
				f.issuer.Token = func(form url.Values) map[string]any {
					calls.Add(1)
					if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "refresh-1" {
						t.Errorf("unexpected refresh form: %v", form)
					}
					result := map[string]any{"refresh_token": "refresh-2"}
					if selected == "id_token" {
						result["id_token"], result["access_token"] = good(lifetime), other(10*time.Hour)
					} else {
						result["access_token"], result["id_token"] = good(lifetime), other(10*time.Hour)
					}
					return result
				}
				// Device tokens last an hour and redirect tokens three; step to just inside the refresh lead.
				signedIn := time.Hour
				if mode == "redirect" {
					signedIn = 3 * time.Hour
				}
				f.offset.Add(int64(signedIn - time.Minute))
				id := f.assertSession(cookie, "operator")
				if calls.Load() != 1 || !id.SessionExpires.Equal(row.Expires) {
					t.Fatalf("calls %d, session expires %v, want fixed %v", calls.Load(), id.SessionExpires, row.Expires)
				}
				updated, _ := storedSession(t, f.storage, cookie)
				envelope, ok := api.OpenBoardSessionEnvelope(f.backend.Load(), updated)
				want := f.now().Add(lifetime).UTC().Format(time.RFC3339)
				if !ok || updated.Generation != 2 || envelope["refresh_token"] != "refresh-2" || envelope["token_expires"] != want {
					t.Fatalf("updated envelope: %v, %t, generation %d, want token_expires %s", envelope, ok, updated.Generation, want)
				}
				// The selected token naming another subject ends the session.
				f.offset.Add(int64(lifetime - 30*time.Second))
				f.issuer.Token = func(url.Values) map[string]any {
					if selected == "id_token" {
						return map[string]any{"id_token": other(time.Hour), "access_token": good(time.Hour)}
					}
					return map[string]any{"access_token": other(time.Hour), "id_token": good(time.Hour)}
				}
				assertSignedOut(t, f, f.storage, cookie)
			})
		}
	}
}

func TestDurableBoardSessionRefreshBacksOffAfterTransientFailure(t *testing.T) {
	f := newBoardFixture(t, false)
	var calls atomic.Int64
	cookie := f.refreshingSession(t, func(url.Values) map[string]any {
		calls.Add(1)
		return map[string]any{"error": "server_error"}
	})
	f.offset.Add(int64(59 * time.Minute))
	f.assertSession(cookie, "operator")
	f.assertSession(cookie, "operator")
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls right after a transient failure: %d, want 1", calls.Load())
	}
	f.offset.Add(int64(6 * time.Second))
	f.assertSession(cookie, "operator")
	if calls.Load() != 2 {
		t.Fatalf("token endpoint calls after the backoff: %d, want 2", calls.Load())
	}
}

// A refresh response that is not JSON, or is too large to be one, says the issuer could not answer
// properly right now. The session stays and the refresh is retried once the backoff ends.
func TestDurableBoardSessionRefreshKeepsSessionOnMalformedResponse(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":  "<html>bad gateway</html>",
		"oversized": strings.Repeat("a", 1<<20+1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t, false)
			cookie := f.refreshingSession(t, func(url.Values) map[string]any {
				return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)}
			})
			f.issuer.TokenBody = func(form url.Values) (string, bool) {
				return body, form.Get("grant_type") == "refresh_token"
			}
			f.offset.Add(int64(59 * time.Minute))
			f.assertSession(cookie, "operator")
			f.offset.Add(int64(2 * time.Minute))
			f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 503)
			if _, found := storedSession(t, f.storage, cookie); !found {
				t.Fatal("a malformed refresh response deleted the session")
			}
			f.issuer.TokenBody = nil
			f.offset.Add(int64(6 * time.Second))
			f.assertSession(cookie, "operator")
		})
	}
}

// While the backoff after a transient failure lasts, a request is answered without another provider
// refresh, whether or not the stored token has expired.
func TestDurableBoardSessionRefreshBackoffHoldsPastTokenExpiry(t *testing.T) {
	for name, step := range map[string]time.Duration{"token valid": 59 * time.Minute, "token expired": 61 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t, false)
			var calls atomic.Int64
			cookie := f.refreshingSession(t, func(url.Values) map[string]any {
				calls.Add(1)
				return map[string]any{"error": "server_error"}
			})
			f.offset.Add(int64(step))
			expired := step > time.Hour
			status := 200
			if expired {
				status = 503
			}
			ask := func() {
				t.Helper()
				f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, status)
			}
			ask()
			if calls.Load() != 1 {
				t.Fatalf("token endpoint calls after the failed refresh: %d, want 1", calls.Load())
			}
			// A further refresh would now wait on the issuer until the refresh times out.
			entered, _, release := f.holdRefresh()
			defer release()
			start := time.Now()
			ask()
			ask()
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("requests inside the backoff took %v", elapsed)
			}
			select {
			case <-entered:
				t.Fatal("a request inside the backoff started another refresh")
			default:
			}
			if _, found := storedSession(t, f.storage, cookie); !found {
				t.Fatal("the session was deleted")
			}
			release()
			f.issuer.Token = func(url.Values) map[string]any {
				calls.Add(1)
				return map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)}
			}
			f.offset.Add(int64(6 * time.Second))
			f.assertSession(cookie, "operator")
			if calls.Load() != 2 {
				t.Fatalf("token endpoint calls after the backoff: %d, want 2", calls.Load())
			}
		})
	}
}

type failingUpdates struct {
	*store.Memory
	down atomic.Bool
}

func (f *failingUpdates) UpdateBoardSession(ctx context.Context, row store.BoardSession, generation int64) (bool, error) {
	if f.down.Load() {
		return false, errors.New("example session store outage")
	}
	return f.Memory.UpdateBoardSession(ctx, row, generation)
}

// rotatingIssuer issues refresh-N+1 for refresh-N and rejects any refresh token it has already consumed.
func rotatingIssuer(t *testing.T, f *boardFixture, idToken func() string) func(url.Values) map[string]any {
	var mu sync.Mutex
	consumed := map[string]bool{}
	return func(form url.Values) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		presented := form.Get("refresh_token")
		if consumed[presented] {
			return map[string]any{"error": "invalid_grant"}
		}
		consumed[presented] = true
		var n int
		if _, err := fmt.Sscanf(presented, "refresh-%d", &n); err != nil {
			t.Errorf("unexpected refresh token %q", presented)
		}
		return map[string]any{"id_token": idToken(), "refresh_token": fmt.Sprintf("refresh-%d", n+1)}
	}
}

func TestDurableBoardSessionRefreshKeepsRotatedTokenWhenSaveFails(t *testing.T) {
	f := newBoardFixture(t, false)
	f.refresh = "refresh-1"
	sessions := &failingUpdates{Memory: f.storage}
	f.useDurable(f.options, sessions, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	f.issuer.Token = rotatingIssuer(t, f, func() string { return f.token("operator", "operator-sub", time.Hour) })
	sessions.down.Store(true)
	f.offset.Add(int64(59 * time.Minute))
	f.assertSession(cookie, "operator")
	sessions.down.Store(false)
	f.offset.Add(int64(6 * time.Second))
	f.assertSession(cookie, "operator")
	row, _ := storedSession(t, f.storage, cookie)
	envelope, ok := api.OpenBoardSessionEnvelope(f.backend.Load(), row)
	if !ok || envelope["refresh_token"] != "refresh-3" {
		t.Fatalf("envelope after the store recovered: %v, %t", envelope, ok)
	}
}

func TestDurableBoardSessionRefreshKeepsRotatedTokenWhenVerificationIsTransient(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie := f.refreshingSession(t, nil)
	// A refreshed ID token signed with a new key makes the key set reload, and the reload is cut off.
	f.issuer.Token = rotatingIssuer(t, f, func() string {
		return oidctest.Sign(f.t, "RS256", "second", map[string]any{"iss": f.issuer.URL, "aud": "metronome", "sub": "operator-sub",
			"preferred_username": "operator", "exp": f.now().Add(time.Hour).Unix()})
	})
	hook := func(r *http.Request) {
		if r.URL.Path == "/keys" {
			panic(http.ErrAbortHandler)
		}
	}
	f.issuerHook.Store(&hook)
	f.offset.Add(int64(59 * time.Minute))
	f.assertSession(cookie, "operator")
	row, found := storedSession(t, f.storage, cookie)
	if !found {
		t.Fatal("a transient verification failure deleted the session")
	}
	envelope, ok := api.OpenBoardSessionEnvelope(f.backend.Load(), row)
	if !ok || envelope["refresh_token"] != "refresh-2" || envelope["token_expires"] != f.now().Add(time.Minute).UTC().Format(time.RFC3339) {
		t.Fatalf("envelope after a transient verification failure: %v, %t", envelope, ok)
	}
}
