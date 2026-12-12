package oidctest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
)

var keys = sync.OnceValues(func() (*rsa.PrivateKey, *ecdsa.PrivateKey) {
	r, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return r, e
})

type Issuer struct {
	URL     string
	Fetches atomic.Int64
	Kid     atomic.Pointer[string]
	Device  func(url.Values) map[string]any
	Token   func(url.Values) map[string]any
	// TokenBody, when set and returning true for a token request, answers it with the returned body as it
	// is, so a test can serve a response that is not JSON.
	TokenBody func(url.Values) (string, bool)
	Hook      func(*http.Request)
	// Discovery, when set, may change the metadata document before it is served.
	Discovery func(map[string]any)
	// Authorize, when set, receives the query of each request to the authorization endpoint.
	Authorize func(url.Values)
	// AuthorizeRedirect, when set and returning a non-empty URL, answers the authorization endpoint with a
	// 302 to that URL, as an issuer does when it sends the browser back to the client.
	AuthorizeRedirect func(url.Values) string
	// AuthorizePage, when set and returning true for a request, sends the browser to AuthorizeRedirect's URL
	// from a committed HTML page with a meta refresh, as an issuer's own sign-in page does, instead of a 302.
	// A navigation from that page is initiated by the issuer's site, not by the site that started sign-in.
	AuthorizePage func(url.Values) bool
}

func New(t testing.TB) *Issuer {
	t.Helper()
	i := &Issuer{}
	i.Rotate("first")
	rsaKey, ec := keys()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i.Hook != nil {
			i.Hook(r)
		}
		var response any
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			metadata := map[string]any{"issuer": i.URL, "jwks_uri": i.URL + "/keys", "device_authorization_endpoint": i.URL + "/device",
				"token_endpoint": i.URL + "/token", "authorization_endpoint": i.URL + "/authorize"}
			if i.Discovery != nil {
				i.Discovery(metadata)
			}
			response = metadata
		case "/authorize":
			if i.Authorize != nil {
				i.Authorize(r.URL.Query())
			}
			if i.AuthorizeRedirect != nil {
				if location := i.AuthorizeRedirect(r.URL.Query()); location != "" {
					if i.AuthorizePage != nil && i.AuthorizePage(r.URL.Query()) {
						w.Header().Set("Content-Type", "text/html; charset=utf-8")
						w.Header().Set("Cache-Control", "no-store")
						_, _ = io.WriteString(w, `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Issuer sign-in</title><link rel="icon" href="data:,">`+
							`<meta http-equiv="refresh" content="0;url=`+html.EscapeString(location)+`"></head><body><p>Signing in.</p></body></html>`)
						return
					}
					http.Redirect(w, r, location, http.StatusFound)
					return
				}
			}
			w.WriteHeader(204)
			return
		case "/keys":
			i.Fetches.Add(1)
			response = map[string]any{"keys": []map[string]string{
				{"kid": *i.Kid.Load(), "kty": "RSA", "n": enc(rsaKey.N.Bytes()), "e": enc(big.NewInt(int64(rsaKey.E)).Bytes())},
				{"kid": "ec", "kty": "EC", "crv": "P-256", "x": enc(ec.X.FillBytes(make([]byte, 32))), "y": enc(ec.Y.FillBytes(make([]byte, 32)))},
			}}
		case "/device":
			if i.Device == nil {
				response = map[string]any{"device_code": "example-secret-device", "user_code": "EXAMPLE", "verification_uri": i.URL + "/verify", "expires_in": 600}
				break
			}
			if r.ParseForm() != nil {
				w.WriteHeader(400)
				return
			}
			response = i.Device(r.PostForm)
		case "/token":
			if r.ParseForm() != nil || i.Token == nil {
				w.WriteHeader(400)
				return
			}
			if i.TokenBody != nil {
				if body, ok := i.TokenBody(r.PostForm); ok {
					_, _ = io.WriteString(w, body)
					return
				}
			}
			response = i.Token(r.PostForm)
		default:
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	i.URL = server.URL
	t.Cleanup(server.Close)
	return i
}

func (i *Issuer) Rotate(kid string) { i.Kid.Store(&kid) }

func enc(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func Sign(t testing.TB, alg, kid string, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid})
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	unsigned := enc(header) + "." + enc(body)
	hash := sha256.Sum256([]byte(unsigned))
	rsaKey, ec := keys()
	var sig []byte
	switch alg {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, hash[:])
	case "ES256":
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, ec, hash[:])
		if err == nil {
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + enc(sig)
}
