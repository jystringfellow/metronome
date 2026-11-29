package oidc_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestRejectsInvalidSignatures(t *testing.T) {
	i := oidctest.New(t)
	now := time.Now()
	v := oidc.Verifier{Keys: &oidc.KeySet{Issuer: i.URL, Now: func() time.Time { return now }}, Audience: "metronome"}
	claims := map[string]any{"iss": i.URL, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "email": "pat@example.com", "sub": "pat-id"}
	rs := strings.Split(oidctest.Sign(t, "RS256", "first", claims), ".")
	es := strings.Split(oidctest.Sign(t, "ES256", "ec", claims), ".")
	encoding := base64.RawURLEncoding

	t.Run("RS256 changed payload", func(t *testing.T) {
		claims["email"] = "acme@example.com"
		changed := strings.Split(oidctest.Sign(t, "RS256", "first", claims), ".")
		raw := strings.Join([]string{rs[0], changed[1], rs[2]}, ".")
		if _, err := v.Verify(t.Context(), raw); err == nil || err.Error() != "bad signature" {
			t.Fatalf("changed payload: got %v, want bad signature", err)
		}
	})
	t.Run("RS256 different key", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		unsigned := rs[0] + "." + rs[1]
		hash := sha256.Sum256([]byte(unsigned))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(t.Context(), unsigned+"."+encoding.EncodeToString(sig)); err == nil || err.Error() != "bad signature" {
			t.Fatalf("different signing key: got %v, want bad signature", err)
		}
	})
	t.Run("ES256 DER encoding", func(t *testing.T) {
		raw, err := encoding.DecodeString(es[2])
		if err != nil || len(raw) != 64 {
			t.Fatalf("invalid ES256 test fixture: length %d, error %v", len(raw), err)
		}
		sig, err := asn1.Marshal(struct{ R, S *big.Int }{
			new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:]),
		})
		if err != nil {
			t.Fatal(err)
		}
		token := es[0] + "." + es[1] + "." + encoding.EncodeToString(sig)
		if _, err := v.Verify(t.Context(), token); err == nil || err.Error() != "bad signature" {
			t.Fatalf("DER signature: got %v, want bad signature", err)
		}
	})
}

func TestVerificationAndRotation(t *testing.T) {
	i := oidctest.New(t)
	now := time.Now()
	keys := &oidc.KeySet{Issuer: i.URL, Now: func() time.Time { return now }}
	v := oidc.Issuers{i.URL: {Keys: keys, Audience: "metronome", Mapping: oidc.Mapping{Claim: "email", Domain: "example.com"}}}
	claims := map[string]any{"iss": i.URL, "aud": []string{"example", "metronome"}, "exp": now.Add(time.Hour).Unix(), "email": "pat@EXAMPLE.COM", "sub": "pat-id"}
	check := func(alg, kid, want string) {
		t.Helper()
		id, err := v.Authenticate(t.Context(), oidctest.Sign(t, alg, kid, claims))
		if want == "" {
			if err != nil || id.Actor != "pat" || id.Subject != "pat-id" {
				t.Fatalf("identity = %+v, %v", id, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %s", err, want)
		}
	}
	check("RS256", "first", "")
	check("ES256", "ec", "")
	check("none", "first", "unsupported")
	check("HS256", "first", "unsupported")
	claims["aud"] = "elsewhere"
	check("RS256", "first", "wrong audience")
	claims["aud"] = "metronome"
	claims["exp"] = now.Add(-time.Minute).Unix()
	check("RS256", "first", "expired")
	delete(claims, "exp")
	check("RS256", "first", "malformed")
	claims["exp"] = now.Add(-30 * time.Second).Unix()
	claims["email"] = "pat@elsewhere.example"
	check("RS256", "first", "domain")
	claims["email"] = "pat@example.com"
	check("RS256", "first", "")
	claims["exp"] = now.Add(time.Hour).Unix()
	i.Rotate("second")
	check("RS256", "second", "")
	check("RS256", "ec", "unknown key")
	check("RS256", "first", "unknown key")
	check("RS256", "random", "unknown key")
	if got := i.Fetches.Load(); got != 2 {
		t.Fatalf("JWKS fetched %d times", got)
	}
}
