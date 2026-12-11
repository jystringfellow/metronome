package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

var (
	durableKey = bytes.Repeat([]byte{7}, api.BoardSessionKeySize)
	rotatedKey = bytes.Repeat([]byte{9}, api.BoardSessionKeySize)
)

type flakySessions struct {
	*store.Memory
	down atomic.Bool
}

var errSessionOutage = errors.New("example session store outage")

func (f *flakySessions) GetBoardSession(ctx context.Context, hash [sha256.Size]byte) (store.BoardSession, bool, error) {
	if f.down.Load() {
		return store.BoardSession{}, false, errSessionOutage
	}
	return f.Memory.GetBoardSession(ctx, hash)
}

func (f *flakySessions) InstallBoardSession(ctx context.Context, row store.BoardSession, replace [][sha256.Size]byte, now time.Time) error {
	if f.down.Load() {
		return errSessionOutage
	}
	return f.Memory.InstallBoardSession(ctx, row, replace, now)
}

func (f *flakySessions) DeleteBoardSession(ctx context.Context, hash [sha256.Size]byte) error {
	if f.down.Load() {
		return errSessionOutage
	}
	return f.Memory.DeleteBoardSession(ctx, hash)
}

func (f *boardFixture) useDurable(options api.AuthOptions, sessions store.BoardSessionStore, key []byte, lifetime time.Duration) *api.Service {
	f.t.Helper()
	svc := api.NewService(options)
	if err := svc.DurableBoardSessions(sessions, key, lifetime); err != nil {
		f.t.Fatal(err)
	}
	branding := boardBrand()
	branding.Theme = []byte(":root {}")
	svc.Brand(branding)
	svc.Ready(f.eng, f.storage)
	f.backend.Store(svc)
	return svc
}

func storedSession(t *testing.T, sessions store.BoardSessionStore, cookie *http.Cookie) (store.BoardSession, bool) {
	t.Helper()
	row, found, err := sessions.GetBoardSession(t.Context(), sha256.Sum256([]byte(cookie.Value)))
	if err != nil {
		t.Fatal(err)
	}
	return row, found
}

func assertSignedOut(t *testing.T, f *boardFixture, sessions store.BoardSessionStore, cookie *http.Cookie) {
	t.Helper()
	f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 401, "-"+sessionCookie)
	if _, found := storedSession(t, sessions, cookie); found {
		t.Fatal("refused session row was not deleted")
	}
}

func TestDurableBoardSessionsSurviveRestart(t *testing.T) {
	f := newBoardFixture(t, false)
	svc := f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	if fields := api.StoredBoardSessionFields(svc); fields != nil {
		t.Fatalf("durable sign-in kept an in-memory session: %v", fields)
	}
	row, found := storedSession(t, f.storage, cookie)
	if !found || row.Actor != "operator" || row.Generation != 1 || !row.Expires.Equal(f.now().Add(time.Hour)) {
		t.Fatalf("stored row: %+v, %t", row, found)
	}
	if len(row.Envelope) < 1+12+16 || row.Envelope[0] != 1 {
		t.Fatalf("envelope is not version 1 with a 12-byte nonce: %d bytes", len(row.Envelope))
	}
	for _, secret := range []string{cookie.Value, "operator-sub", f.issuer.URL, "must-not-be-kept"} {
		if bytes.Contains(row.Envelope, []byte(secret)) {
			t.Fatalf("envelope holds %q in the clear", secret)
		}
	}
	envelope, ok := api.OpenBoardSessionEnvelope(svc, row)
	if !ok || envelope["issuer"] != f.issuer.URL || envelope["subject"] != "operator-sub" || envelope["mode"] != "device" ||
		envelope["client_id"] != "board" || envelope["token_lifetime"] != float64(3600) || envelope["refresh_token"] != "" ||
		envelope["token_expires"] != f.now().Add(time.Hour).UTC().Format(time.RFC3339) {
		t.Fatalf("envelope (refresh fields stay empty until the board keeps refresh tokens): %v, %t", envelope, ok)
	}
	again := f.signIn("operator", "operator-sub", time.Hour)
	other, _ := storedSession(t, f.storage, again)
	if bytes.Equal(other.Envelope[1:13], row.Envelope[1:13]) {
		t.Fatal("two sessions share a nonce")
	}
	moved := row
	moved.Actor = "other"
	if _, ok := api.OpenBoardSessionEnvelope(svc, moved); ok {
		t.Fatal("envelope opened under another actor")
	}
	moved = row
	moved.Generation = 2
	if _, ok := api.OpenBoardSessionEnvelope(svc, moved); ok {
		t.Fatal("envelope opened under another generation")
	}
	moved = row
	moved.Expires = moved.Expires.Add(time.Second)
	if _, ok := api.OpenBoardSessionEnvelope(svc, moved); ok {
		t.Fatal("envelope opened under another expiry")
	}

	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	if id := f.assertSession(cookie, "operator"); id.Issuer != f.issuer.URL || id.Subject != "operator-sub" || !id.SessionExpires.Equal(f.now().Add(time.Hour)) {
		t.Fatalf("restored identity: %+v", id)
	}
	f.request(f.marked(sessionSignOut, cookie)).check(t, 200, "-"+sessionCookie)
	if _, found := storedSession(t, f.storage, cookie); found {
		t.Fatal("sign-out left the stored session")
	}
	f.assertSession(again, "operator")

	f.useDurable(f.options, f.storage, rotatedKey, 24*time.Hour)
	assertSignedOut(t, f, f.storage, again)
}

func TestDurableBoardSessionUnknownEnvelope(t *testing.T) {
	for _, mode := range []string{"version", "truncated", "tampered"} {
		t.Run(mode, func(t *testing.T) {
			f := newBoardFixture(t, false)
			f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
			cookie := f.signIn("operator", "operator-sub", time.Hour)
			row, _ := storedSession(t, f.storage, cookie)
			switch mode {
			case "version":
				row.Envelope[0] = 2
			case "truncated":
				row.Envelope = row.Envelope[:10]
			default:
				row.Envelope[len(row.Envelope)-1] ^= 1
			}
			if err := f.storage.DeleteBoardSession(t.Context(), row.KeyHash); err != nil {
				t.Fatal(err)
			}
			if err := f.storage.InstallBoardSession(t.Context(), row, nil, f.now()); err != nil {
				t.Fatal(err)
			}
			response := f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
			response.check(t, 401, "-"+sessionCookie)
			if strings.Contains(string(response.data), cookie.Value) || strings.Contains(string(response.data), "operator-sub") {
				t.Fatalf("refusal leaked session data: %s", response.data)
			}
			if _, found := storedSession(t, f.storage, cookie); found {
				t.Fatal("unreadable row was not deleted")
			}
		})
	}
}

func TestDurableBoardSessionIssuerBinding(t *testing.T) {
	f := newBoardFixture(t, false)
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	changed := f.options
	changed.Config.Issuer = "https://issuer.example.com"
	f.useDurable(changed, f.storage, durableKey, 24*time.Hour)
	assertSignedOut(t, f, f.storage, cookie)
}

func TestDurableBoardSessionModeBinding(t *testing.T) {
	f := newBoardFixture(t, false)
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	redirect := f.options
	redirect.BoardClientID = "board"
	redirect.Config.Scopes = []string{"openid"}
	f.useDurable(redirect, f.storage, durableKey, 24*time.Hour)
	assertSignedOut(t, f, f.storage, cookie)
}

func TestDurableBoardSessionDeviceClientBinding(t *testing.T) {
	f := newBoardFixture(t, false)
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie := f.signIn("operator", "operator-sub", time.Hour)
	unchanged := f.options
	unchanged.BoardIDVerifier = nil
	f.useDurable(unchanged, f.storage, durableKey, 24*time.Hour)
	f.assertSession(cookie, "operator")
	changed := f.options
	changed.Config.ClientID = "other-board"
	f.useDurable(changed, f.storage, durableKey, 24*time.Hour)
	assertSignedOut(t, f, f.storage, cookie)
}

func TestDurableBoardSessionRedirectClientBinding(t *testing.T) {
	f := newRedirectFixture(t, redirectOptions{})
	svc := f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	cookie, _ := f.redirectSignIn("operator")
	row, _ := storedSession(t, f.storage, cookie)
	if envelope, ok := api.OpenBoardSessionEnvelope(svc, row); !ok || envelope["mode"] != "redirect" || envelope["client_id"] != boardClient {
		t.Fatalf("redirect envelope: %v, %t", envelope, ok)
	}
	device := f.options
	device.Config.ClientID = "other-cli"
	f.useDurable(device, f.storage, durableKey, 24*time.Hour)
	f.assertSession(cookie, "operator")
	changed := f.options
	changed.BoardClientID = "other-board-web"
	f.useDurable(changed, f.storage, durableKey, 24*time.Hour)
	assertSignedOut(t, f, f.storage, cookie)
}

func TestDurableBoardSessionMaxLifetime(t *testing.T) {
	f := newBoardFixture(t, false)
	f.useDurable(f.options, f.storage, durableKey, 10*time.Minute)
	pending := f.started().cookies[0]
	response := f.finish(pending, map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)})
	response.check(t, 200, "-"+pendingCookie, sessionCookie)
	if id := boardDecode[api.Identity](t, response); !id.SessionExpires.Equal(f.now().Add(10 * time.Minute)) {
		t.Fatalf("session expiry not capped: %v", id.SessionExpires)
	}
	cookie := response.cookies[1]
	f.offset.Add(int64(10 * time.Minute))
	assertSignedOut(t, f, f.storage, cookie)
}

func TestBoardDeviceSkewExpiry(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "durable"}[durable], func(t *testing.T) {
			f := newBoardFixture(t, false)
			if durable {
				f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
			}
			prior := f.signIn("operator", "operator-sub", time.Hour)
			pending := f.started(prior).cookies[0]
			f.finish(pending, map[string]any{"id_token": f.token("operator", "operator-sub", -30*time.Second)}, prior).check(t, 401, "-"+pendingCookie)
			f.assertSession(prior, "operator")
		})
	}
}

func TestDurableBoardRedirectSkewExpiry(t *testing.T) {
	f := newRedirectFixture(t, redirectOptions{})
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	prior, _ := f.redirectSignIn("operator")
	started := f.beginRedirect(`{"return_to":"/items/I1"}`, prior)
	tokens := f.tokenClaims(started, "operator")
	tokens.id["exp"] = f.now().Add(-30 * time.Second).Unix()
	f.issue(tokens)
	response := f.callback(started.callbackQuery(), started.cookie)
	assertCallbackPage(t, response, http.StatusForbidden, "/items/I1")
	if len(response.cookies) != 1 {
		t.Fatalf("skew-expired callback set %d cookies", len(response.cookies))
	}
	f.assertSession(prior, "operator")
}

func TestBoardSessionActorCap(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "durable"}[durable], func(t *testing.T) {
			f := newBoardFixture(t, false)
			boardRequireResult(t)(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
			if durable {
				f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
			}
			other := f.signIn("pat", "pat-sub", time.Minute)
			var cookies []*http.Cookie
			for range 16 {
				cookies = append(cookies, f.signIn("operator", "operator-sub", time.Hour))
			}
			slices.SortFunc(cookies, func(a, b *http.Cookie) int {
				left, right := sha256.Sum256([]byte(a.Value)), sha256.Sum256([]byte(b.Value))
				return bytes.Compare(left[:], right[:])
			})
			newest := f.signIn("operator", "operator-sub", time.Hour)
			status, _ := f.whoami(cookies[0])
			if status != 401 {
				t.Fatalf("lowest key hash survived the cap: %d", status)
			}
			for _, cookie := range append(cookies[1:], newest) {
				f.assertSession(cookie, "operator")
			}
			f.assertSession(other, "pat")
		})
	}
}

func TestDurableBoardSessionStoreErrors(t *testing.T) {
	t.Run("read and sign-out", func(t *testing.T) {
		f := newBoardFixture(t, false)
		sessions := &flakySessions{Memory: f.storage}
		f.useDurable(f.options, sessions, durableKey, 24*time.Hour)
		cookie := f.signIn("operator", "operator-sub", time.Hour)
		sessions.down.Store(true)
		f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 503)
		f.request(boardRequest{method: http.MethodGet, path: "/v1/board", cookies: []*http.Cookie{cookie}}).check(t, 503)
		f.request(f.marked(boardAssign, cookie)).check(t, 503)
		f.request(f.marked(sessionSignOut, cookie)).check(t, 503)
		sessions.down.Store(false)
		f.assertSession(cookie, "operator")
		f.offset.Add(int64(2 * time.Hour))
		sessions.down.Store(true)
		f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).check(t, 503)
		sessions.down.Store(false)
		assertSignedOut(t, f, sessions, cookie)
	})
	t.Run("device install", func(t *testing.T) {
		f := newBoardFixture(t, false)
		sessions := &flakySessions{Memory: f.storage}
		f.useDurable(f.options, sessions, durableKey, 24*time.Hour)
		pending := f.started().cookies[0]
		sessions.down.Store(true)
		f.finish(pending, map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)}).check(t, 503)
		sessions.down.Store(false)
		retried := f.request(f.marked(sessionPoll, pending))
		retried.check(t, 200, "-"+pendingCookie, sessionCookie)
		f.assertSession(retried.cookies[len(retried.cookies)-1], "operator")
	})
	t.Run("redirect install", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{})
		sessions := &flakySessions{Memory: f.storage}
		f.useDurable(f.options, sessions, durableKey, 24*time.Hour)
		started := f.beginRedirect(`{"return_to":"/items/I1"}`)
		f.issue(f.tokenClaims(started, "operator"))
		sessions.down.Store(true)
		response := f.callback(started.callbackQuery(), started.cookie)
		assertCallbackPage(t, response, http.StatusServiceUnavailable, "/items/I1")
		if len(response.cookies) != 1 {
			t.Fatalf("failed install set %d cookies", len(response.cookies))
		}
		assertExpiredCookie(t, response, started.cookie.Name)
	})
}

type expiringSessions struct {
	*store.Memory
}

func (e expiringSessions) InstallBoardSession(ctx context.Context, row store.BoardSession, replace [][sha256.Size]byte, _ time.Time) error {
	return e.Memory.InstallBoardSession(ctx, row, replace, row.Expires)
}

func TestDurableBoardSessionExpiresDuringInstall(t *testing.T) {
	t.Run("device", func(t *testing.T) {
		f := newBoardFixture(t, false)
		sessions := expiringSessions{Memory: f.storage}
		f.useDurable(f.options, sessions, durableKey, 24*time.Hour)
		pending := f.started().cookies[0]
		f.finish(pending, map[string]any{"id_token": f.token("operator", "operator-sub", time.Hour)}).check(t, 401, "-"+pendingCookie)
		if count := durableSessionCount(t, f.storage, f.now()); count != 0 {
			t.Fatalf("expired install left %d sessions", count)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		f := newRedirectFixture(t, redirectOptions{})
		f.useDurable(f.options, expiringSessions{Memory: f.storage}, durableKey, 24*time.Hour)
		started := f.beginRedirect(`{"return_to":"/items/I1"}`)
		f.issue(f.tokenClaims(started, "operator"))
		response := f.callback(started.callbackQuery(), started.cookie)
		assertCallbackPage(t, response, http.StatusForbidden, "/items/I1")
		if len(response.cookies) != 1 {
			t.Fatalf("expired install set %d cookies", len(response.cookies))
		}
		assertExpiredCookie(t, response, started.cookie.Name)
	})
}

func TestDurableBoardSessionsRefuseShortKey(t *testing.T) {
	svc := api.NewService(api.AuthOptions{})
	for _, key := range [][]byte{nil, make([]byte, 16), make([]byte, 33)} {
		if svc.DurableBoardSessions(store.NewMemory(), key, time.Hour) == nil {
			t.Fatalf("accepted a %d-byte key", len(key))
		}
	}
}

func durableSessionCount(t *testing.T, sessions store.BoardSessionStore, now time.Time) int {
	t.Helper()
	rows, err := sessions.ListBoardSessions(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func TestDurableBoardSessionCapacityProtectsRoles(t *testing.T) {
	f := newBoardFixture(t, false)
	boardPermissions(t, f, "")
	f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
	operator := &http.Cookie{Name: sessionCookie, Value: "operator-session"}
	if err := api.FillDurableBoardSessions(f.backend.Load(), operator.Value, oidc.Identity{Actor: "operator", Issuer: f.issuer.URL, Subject: "operator-sub"}, f.now().Add(time.Minute),
		func(i int) string { return fmt.Sprintf("reader-%d", i) }); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		f.signIn(fmt.Sprintf("new-reader-%d", i), "reader-sub", time.Hour)
		if n := durableSessionCount(t, f.storage, f.now()); n != 1024 {
			t.Fatalf("durable session count: %d", n)
		}
	}
	f.assertSession(operator, "operator")
}

func TestDurableBoardSessionAllRoleCapacity(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		for _, actor := range []string{"reader", "owner"} {
			t.Run(fmt.Sprintf("redirect=%t/%s", redirect, actor), func(t *testing.T) {
				var f *boardFixture
				if redirect {
					f = newRedirectFixture(t, redirectOptions{})
				} else {
					f = newBoardFixture(t, false)
				}
				for i := 1; i < 1024; i++ {
					f.cfg.Operators = append(f.cfg.Operators, fmt.Sprintf("operator-%d", i))
				}
				boardPermissions(t, f, "")
				boardRequireResult(t)(f.eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
				svc := f.useDurable(f.options, f.storage, durableKey, 24*time.Hour)
				if err := api.FillDurableBoardSessions(svc, "prior", oidc.Identity{Actor: "operator", Issuer: f.issuer.URL, Subject: "operator-sub"}, f.now().Add(time.Hour),
					func(i int) string { return fmt.Sprintf("operator-%d", i) }); err != nil {
					t.Fatal(err)
				}
				allowed := actor != "reader"
				if redirect {
					started := f.beginRedirect("")
					f.issue(f.tokenClaims(started, actor))
					response := f.callback(started.callbackQuery(), started.cookie)
					if allowed {
						assertSignedIn(t, response, started, "/")
						f.assertSession(response.cookies[1], actor)
					} else {
						assertCallbackPage(t, response, 429, "/")
					}
				} else {
					pending := f.started().cookies[0]
					response := f.finish(pending, map[string]any{"id_token": f.token(actor, actor+"-sub", time.Hour)})
					if allowed {
						response.check(t, 200, "-"+pendingCookie, sessionCookie)
					} else {
						response.check(t, 429, "-"+pendingCookie)
					}
				}
				if n := durableSessionCount(t, f.storage, f.now()); n != 1024 {
					t.Fatalf("durable session count: %d", n)
				}
				if !allowed {
					f.assertSession(&http.Cookie{Name: sessionCookie, Value: "prior"}, "operator")
				}
			})
		}
	}
}
