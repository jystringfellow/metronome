package api_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
)

func TestBoardCacheReaderScope(t *testing.T) {
	eng, storage := boardEngine(t)
	for _, origin := range []string{"", "https://example.com"} {
		svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"reader-a": "pat", "reader-b": "lee"}, AnonymousReads: true, BoardOrigin: origin})
		svc.Ready(eng, storage)
		get := func(reader, tag string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
			if reader != "" {
				req.Header.Set("Authorization", "Bearer "+reader)
			}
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
		if get("revoked", previous).Code != 401 {
			t.Fatal("invalid identity accepted")
		}
	}
}
