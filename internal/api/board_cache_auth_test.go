package api_test

import (
	"bytes"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
)

func TestBoardCacheReaderScope(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, origin := range []string{"", "https://example.com"} {
		for _, encoding := range []string{"", "gzip"} {
			svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"reader-a": "pat", "reader-b": "lee"}, AnonymousReads: true, BoardOrigin: origin})
			svc.Ready(eng, storage)
			get := func(reader, tag string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
				if reader != "" {
					req.Header.Set("Authorization", "Bearer "+reader)
				}
				req.Header.Set("Accept-Encoding", encoding)
				req.Header.Set("If-None-Match", tag)
				res := httptest.NewRecorder()
				svc.ServeHTTP(res, req)
				return res
			}
			var previous string
			var payload []byte
			vary := "Accept-Encoding, Authorization"
			if origin != "" {
				vary = "Accept-Encoding, Cookie, Authorization"
			}
			for _, reader := range []string{"", "reader-a", "reader-b"} {
				res := get(reader, previous)
				tag := res.Header().Get("ETag")
				if res.Code != 200 || tag == previous || res.Header().Get("Vary") != vary || res.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("reader %q: %d %v", reader, res.Code, res.Header())
				}
				if payload != nil && !bytes.Equal(payload, res.Body.Bytes()) {
					t.Fatal("reader-dependent body")
				}
				payload = res.Body.Bytes()
				previous = tag
				res = get(reader, tag)
				if res.Code != 304 || res.Body.Len() != 0 || res.Header().Get("Vary") != vary || res.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("conditional: %d %v", res.Code, res.Header())
				}
			}
			if builds, serializations := api.BoardCacheCounts(svc); builds != 1 || serializations != 1 {
				t.Fatalf("readers built/serialized %d/%d times", builds, serializations)
			}
			if get("revoked", previous).Code != 401 {
				t.Fatal("invalid identity accepted")
			}
		}
	}
}

func TestBoardConditionalAuthentication(t *testing.T) {
	eng, _ := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", Slices: []flow.SliceSpec{{Title: "API", Repo: "acme/app"}}}}))
	ok(eng.StartPlan(t.Context(), "pat", "", "default", "I1"))
	ok(eng.ApprovePlan(t.Context(), "pat", "", "I1", new(0)))
	claim, err := eng.Claim(t.Context(), "runner", "claim", "runner", "", "I1.1")
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"reader": "pat"}, BoardSignIn: "roles", BoardOrigin: "https://example.com"})
	svc.Ready(eng, nil)
	api.FillBoardSessions(svc, "valid-session", oidc.Identity{Actor: "operator", Issuer: "example", Subject: "operator"}, time.Now().Add(time.Hour))
	api.FillBoardSessions(svc, "revoked-session", oidc.Identity{Actor: "ineligible", Issuer: "example", Subject: "ineligible"}, time.Now().Add(time.Hour))
	request := func(method, token, cookie, tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/board", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "__Host-metronome-session", Value: cookie})
		}
		req.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		svc.ServeHTTP(res, req)
		return res
	}
	tag := request("GET", "reader", "", "").Header().Get("ETag")
	if tag == "" {
		t.Fatal("missing initial validator")
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, tc := range []struct {
			token, cookie string
			status        int
		}{
			{"", "", 401}, {"revoked", "", 401}, {claim.RunToken, "", 403},
			{"", "unknown-session", 401}, {"", "revoked-session", 403},
		} {
			if tc.cookie == "revoked-session" {
				api.FillBoardSessions(svc, tc.cookie, oidc.Identity{Actor: "ineligible"}, time.Now().Add(time.Hour))
			}
			res := request(method, tc.token, tc.cookie, tag)
			if res.Code != tc.status {
				t.Fatalf("%s token/cookie request: got %d want %d: %s", method, res.Code, tc.status, res.Body)
			}
		}
		for _, cookie := range []string{"", "valid-session"} {
			token := "reader"
			if cookie != "" {
				token = ""
			}
			initial := request(method, token, cookie, "")
			if initial.Code != 200 {
				t.Fatalf("initial %s: %d %s", method, initial.Code, initial.Body)
			}
			conditional := request(method, token, cookie, initial.Header().Get("ETag"))
			if conditional.Code != 304 || conditional.Body.Len() != 0 || conditional.Header().Get("Cache-Control") != "no-store" || conditional.Header().Get("Vary") != "Accept-Encoding, Cookie, Authorization" {
				t.Fatalf("conditional %s: %d %v", method, conditional.Code, conditional.Header())
			}
		}
	}
}
