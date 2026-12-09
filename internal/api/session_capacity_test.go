package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestBoardCapacityOIDCCompletions(t *testing.T) {
	const capacity = 1024
	for _, redirect := range []bool{false, true} {
		for _, cohort := range []string{"collaborators", "operators", "unroled"} {
			t.Run(fmt.Sprintf("redirect=%t/%s", redirect, cohort), func(t *testing.T) {
				var f *boardFixture
				if redirect {
					f = newRedirectFixture(t, redirectOptions{})
				} else {
					f = newBoardFixture(t, false)
				}
				actors := make([]string, capacity)
				for i := range actors {
					actors[i] = fmt.Sprintf("person-%d", i)
				}
				f.cfg.SignIn = true
				if cohort == "operators" {
					f.cfg.Operators = append(f.cfg.Operators, actors...)
				}
				db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				f.eng, err = flow.NewEngine(t.Context(), f.cfg, db, f.now)
				if err != nil {
					t.Fatal(err)
				}
				ok := boardRequireResult(t)
				if cohort == "collaborators" {
					ok(f.eng.SeedCollaborators(t.Context(), "operator", map[string][]string{"default": actors}))
				}
				ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "owner"))
				ok(f.eng.AddCollaborator(t.Context(), "operator", "", "default", "collaborator"))
				f.options.Wait = func(context.Context, time.Duration) error { return nil }
				svc := api.NewService(f.options)
				svc.Ready(f.eng, db)
				f.backend.Store(svc)

				var tokens sync.Map
				var device atomic.Int64
				f.issuer.Device = func(url.Values) map[string]any {
					code := strconv.FormatInt(device.Add(1)-1, 10)
					return map[string]any{"device_code": code, "user_code": "EXAMPLE", "verification_uri": f.issuer.URL + "/verify", "expires_in": 600}
				}
				f.issuer.Token = func(form url.Values) map[string]any {
					code := form.Get("device_code")
					if redirect {
						code = form.Get("code")
					}
					result, found := tokens.Load(code)
					if !found {
						t.Errorf("unknown authorization code %q", code)
						return map[string]any{"error": "invalid_grant"}
					}
					return result.(map[string]any)
				}
				allActors := append(append([]string{}, actors...), "reader")
				if cohort != "unroled" {
					allActors = append(allActors, "reader")
				}
				allActors = append(allActors, "operator", "owner", "collaborator", "reader")
				if !redirect {
					for i, actor := range allActors {
						tokens.Store(strconv.Itoa(i), map[string]any{"id_token": f.token(actor, actor+"-sub", time.Hour)})
					}
				}
				var loginIndex atomic.Int64
				complete := func(actor string, previous ...*http.Cookie) boardResponse {
					t.Helper()
					index := loginIndex.Add(1)
					remote := fmt.Sprintf("192.0.%d.%d:1234", index/250, index%250+1)
					start := f.marked(sessionStart, previous...)
					start.remote = remote
					started := f.request(start)
					if started.status != 200 || len(started.cookies) != 1 {
						t.Fatalf("start: %d %s", started.status, started.data)
					}
					pending := started.cookies[0]
					cookies := append([]*http.Cookie{pending}, previous...)
					if redirect {
						body := boardDecode[map[string]any](t, started)
						authURL, err := url.Parse(body["authorization_url"].(string))
						if err != nil {
							t.Fatal(err)
						}
						query := authURL.Query()
						flow := startedRedirect{nonce: query.Get("nonce")}
						claims := f.tokenClaims(flow, actor)
						code := strconv.FormatInt(index, 10)
						tokens.Store(code, map[string]any{"id_token": oidctest.Sign(t, "RS256", "first", claims.id),
							"access_token": oidctest.Sign(t, "RS256", "first", claims.access), "token_type": "Bearer"})
						callback := f.callbackRequest(url.Values{"state": {query.Get("state")}, "code": {code}}.Encode(), cookies, nil)
						callback.remote = remote
						return f.request(callback)
					}
					poll := f.marked(sessionPoll, cookies...)
					poll.remote = remote
					deadline := time.Now().Add(15 * time.Second)
					for time.Now().Before(deadline) {
						response := f.request(poll)
						if response.status != 202 {
							return response
						}
						runtime.Gosched()
					}
					t.Fatal("device completion exceeded live-test deadline")
					return boardResponse{}
				}
				login := func(actor string) *http.Cookie {
					t.Helper()
					started := time.Now()
					response := complete(actor)
					want := 200
					if redirect {
						want = 303
					}
					if response.status != want || len(response.cookies) != 2 {
						t.Fatalf("completion: %d %s", response.status, response.data)
					}
					if elapsed := time.Since(started); elapsed > 15*time.Second {
						t.Errorf("completion exceeded live-test deadline: %v", elapsed)
					}
					return response.cookies[1]
				}
				cookies := make([]*http.Cookie, capacity)
				started := time.Now()
				for batch := 0; batch < capacity; batch += 16 {
					var wg sync.WaitGroup
					for i := batch; i < batch+16; i++ {
						wg.Add(1)
						go func() {
							defer wg.Done()
							cookies[i] = login(actors[i])
						}()
					}
					wg.Wait()
				}
				t.Logf("1024 %s completed in %v with 16 concurrent sign-ins", cohort, time.Since(started))
				live := func(cookie *http.Cookie) bool {
					return cookie != nil && f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}}).status == 200
				}
				for _, cookie := range cookies {
					if !live(cookie) {
						t.Fatal("cohort session missing before capacity control")
					}
				}
				refusal := complete("reader")
				if cohort == "unroled" {
					want := 200
					if redirect {
						want = 303
					}
					if refusal.status != want || len(refusal.cookies) != 2 {
						t.Fatalf("unroled replacement: %d %s", refusal.status, refusal.data)
					}
				} else {
					if refusal.status != 429 || len(refusal.cookies) != 1 {
						t.Fatalf("fresh unroled arrival at role-holder capacity: %d %s", refusal.status, refusal.data)
					}
					before := f.eng.LastSeq()
					replacement := complete("reader", cookies[0])
					if replacement.status != 429 || len(replacement.cookies) != 1 || replacement.cookies[0].Name == cookies[0].Name {
						t.Fatalf("unroled replacement at role-holder capacity: %d %s", replacement.status, replacement.data)
					}
					if f.eng.LastSeq() != before {
						t.Fatal("refused replacement appended events")
					}
					for _, cookie := range cookies {
						if !live(cookie) {
							t.Fatal("capacity refusal removed a live role-holder session")
						}
					}
				}
				protected := make([]*http.Cookie, 0, 3)
				for _, actor := range []string{"operator", "owner", "collaborator"} {
					cookie := login(actor)
					if !live(cookie) {
						t.Fatal("incoming role holder locked out at capacity")
					}
					protected = append(protected, cookie)
				}
				if cohort == "unroled" {
					login("reader")
					for _, cookie := range protected {
						if !live(cookie) {
							t.Fatal("role-holder session displaced before unroled sessions")
						}
					}
				}
			})
		}
	}
}
