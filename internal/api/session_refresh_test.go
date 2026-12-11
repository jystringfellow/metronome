package api_test

import (
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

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
	entered := make(chan struct{})
	cookie := f.refreshingSession(t, func(url.Values) map[string]any {
		close(entered)
		time.Sleep(200 * time.Millisecond)
		return map[string]any{"error": "server_error"}
	})
	f.offset.Add(int64(59 * time.Minute))
	svc := f.backend.Load()
	done := make(chan boardResponse, 1)
	go func() {
		done <- f.request(boardRequest{method: http.MethodGet, path: "/v1/whoami", cookies: []*http.Cookie{cookie}})
	}()
	<-entered
	svc.CancelRefreshes()
	svc.CancelRefreshes()
	svc.WaitRefreshes()
	if response := <-done; response.status != 200 {
		t.Fatalf("cancelled refresh before token expiry: %d", response.status)
	}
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
