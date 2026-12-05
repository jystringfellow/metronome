package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var encoding = base64.RawURLEncoding.Strict()
var malformed = errors.New("malformed")

type Claims map[string]json.RawMessage

func (c Claims) text(name string) string {
	var value string
	if json.Unmarshal(c[name], &value) != nil {
		return ""
	}
	return value
}

// Text returns the named claim when it is a JSON string, and "" otherwise.
func (c Claims) Text(name string) string { return c.text(name) }

func (c Claims) number(name string) (float64, bool) {
	var value *float64
	if json.Unmarshal(c[name], &value) != nil || value == nil {
		return 0, false
	}
	return *value, true
}

func parse(raw string) ([]string, Claims, error) {
	if len(raw) > 16<<10 || strings.ContainsAny(raw, "\r\n") {
		return nil, nil, malformed
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, nil, malformed
	}
	body, err := encoding.DecodeString(parts[1])
	var claims Claims
	if err != nil || !utf8.Valid(body) || json.Unmarshal(body, &claims) != nil || claims == nil {
		return nil, nil, malformed
	}
	return parts, claims, nil
}

func Expiry(raw string) time.Time {
	_, claims, err := parse(raw)
	if err == nil {
		if exp, ok := claims.number("exp"); ok && exp > 0 && exp < 253402300800 {
			return time.Unix(int64(exp), 0)
		}
	}
	return time.Time{}
}

type Verifier struct {
	Keys     *KeySet
	Audience string
	// ExcludeAudience, when set, refuses tokens whose aud names it, so a token minted for the board's
	// browser client is never accepted as an API bearer even if it also names Audience.
	ExcludeAudience string
	Mapping         Mapping
}

func (v Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	parts, claims, err := parse(raw)
	if err != nil {
		return nil, err
	}
	return v.verify(ctx, parts, claims)
}

func (v Verifier) verify(ctx context.Context, parts []string, claims Claims) (Claims, error) {
	var header struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
	}
	h, he := encoding.DecodeString(parts[0])
	sig, se := encoding.DecodeString(parts[2])
	if he != nil || se != nil || json.Unmarshal(h, &header) != nil || len(header.Crit) != 0 {
		return nil, malformed
	}
	if header.Alg != "RS256" && header.Alg != "ES256" {
		return nil, errors.New("unsupported algorithm")
	}
	if claims.text("iss") != v.Keys.Issuer {
		return nil, errors.New("wrong issuer")
	}
	var aud []string
	if claims.text("aud") != v.Audience && (json.Unmarshal(claims["aud"], &aud) != nil || !slices.Contains(aud, v.Audience)) {
		return nil, errors.New("wrong audience")
	}
	if v.ExcludeAudience != "" && (claims.text("aud") == v.ExcludeAudience || slices.Contains(aud, v.ExcludeAudience)) {
		return nil, errors.New("wrong audience")
	}
	exp, ok := claims.number("exp")
	if !ok {
		return nil, malformed
	}
	clock := v.Keys.now()
	now := float64(clock.Unix()) + float64(clock.Nanosecond())/float64(time.Second)
	const skew = 60
	if now >= exp+skew {
		return nil, errors.New("expired")
	}
	if _, present := claims["nbf"]; present {
		nbf, ok := claims.number("nbf")
		if !ok || now < nbf-skew {
			return nil, errors.New("not yet valid")
		}
	}
	k, err := v.Keys.lookup(ctx, header.Kid, header.Alg)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	valid := false
	switch public := k.(type) {
	case *rsa.PublicKey:
		valid = rsa.VerifyPKCS1v15(public, crypto.SHA256, hash[:], sig) == nil
	case *ecdsa.PublicKey:
		valid = len(sig) == 64 && ecdsa.Verify(public, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	}
	if !valid {
		return nil, errors.New("bad signature")
	}
	return claims, nil
}
