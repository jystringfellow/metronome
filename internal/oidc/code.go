package oidc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

// NewPKCEVerifier returns a fresh RFC 7636 code verifier: 32 random bytes, base64url-encoded.
func NewPKCEVerifier() string {
	var raw [32]byte
	rand.Read(raw[:])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

// PKCEChallenge returns the S256 code challenge for verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type AuthorizeRequest struct {
	ClientID, RedirectURI, State, Nonce, Challenge string
	Scopes                                         []string
	Silent                                         bool
	AllowOfflineAccess                             bool
	IDPHint, IDPHintParam                          string
}

var ErrAuthorizationEndpoint = errors.New("issuer does not advertise a usable authorization endpoint")

// AuthorizeURL builds an authorization code request with PKCE S256 against the issuer's advertised
// authorization endpoint. Query parameters already on the endpoint are kept, except those the flow owns,
// which are overwritten. Interactive requests never carry a prompt; silent requests carry prompt=none.
func AuthorizeURL(d Discovery, req AuthorizeRequest) (string, error) {
	if !SecureURL(d.Authorization) {
		return "", ErrAuthorizationEndpoint
	}
	u, err := url.Parse(d.Authorization)
	if err != nil {
		return "", ErrAuthorizationEndpoint
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ErrAuthorizationEndpoint
	}
	param, err := ResolveIDPHintParam(d.Issuer, req.IDPHint, req.IDPHintParam)
	if err != nil {
		return "", err
	}
	if param != "" {
		query.Set(param, req.IDPHint)
	}
	var scopes []string
	for _, scope := range req.Scopes {
		if scope != "offline_access" || req.AllowOfflineAccess {
			scopes = append(scopes, scope)
		}
	}
	for name, value := range map[string]string{
		"response_type": "code", "response_mode": "query", "client_id": req.ClientID, "redirect_uri": req.RedirectURI,
		"scope": strings.Join(scopes, " "), "state": req.State, "nonce": req.Nonce,
		"code_challenge": req.Challenge, "code_challenge_method": "S256",
	} {
		query.Set(name, value)
	}
	if req.Silent {
		query.Set("prompt", "none")
	} else {
		query.Del("prompt")
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// ExchangeAuthCode redeems an authorization code as a public client: no client secret is sent.
// Errors carry only the OAuth error code or a generic message, never the issuer's description.
func ExchangeAuthCode(ctx context.Context, tokenEndpoint, clientID, code, redirectURI, verifier string) (Tokens, error) {
	return tokenExchange(ctx, tokenEndpoint, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
}

// IDTokenVerifier checks ID tokens issued to the supplied code-flow client. It is deliberately not an
// Authenticator: code-flow verification alone never authenticates an API request.
type IDTokenVerifier struct {
	Keys     *KeySet
	ClientID string
	Mapping  Mapping
}

// Verify checks signature, algorithm, issuer, audience, expiry, not-before, azp, nonce, subject and,
// when present, at_hash against accessToken.
func (v *IDTokenVerifier) Verify(ctx context.Context, raw, nonce, accessToken string) (Claims, error) {
	claims, err := v.verifyBase(ctx, raw, accessToken)
	if err != nil {
		return nil, err
	}
	got := claims.text("nonce")
	if nonce == "" || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) != 1 {
		return nil, errors.New("wrong nonce")
	}
	return claims, nil
}

// VerifyRefreshed checks an ID token returned by a refresh grant. It applies every check Verify does
// except the nonce, which a refreshed token need not carry, and requires the subject to equal
// expectedSubject.
func (v *IDTokenVerifier) VerifyRefreshed(ctx context.Context, raw, expectedSubject, accessToken string) (Claims, error) {
	claims, err := v.verifyBase(ctx, raw, accessToken)
	if err != nil {
		return nil, err
	}
	if expectedSubject == "" || subtle.ConstantTimeCompare([]byte(claims.text("sub")), []byte(expectedSubject)) != 1 {
		return nil, errors.New("wrong subject")
	}
	return claims, nil
}

func (v *IDTokenVerifier) verifyBase(ctx context.Context, raw, accessToken string) (Claims, error) {
	if v == nil || v.ClientID == "" {
		return nil, errors.New("ID token verification is not configured")
	}
	parts, claims, err := parse(raw)
	if err != nil {
		return nil, err
	}
	claims, err = Verifier{Keys: v.Keys, Audience: v.ClientID}.verify(ctx, parts, claims)
	if err != nil {
		return nil, err
	}
	if azp, present := claims["azp"]; present {
		var value string
		if json.Unmarshal(azp, &value) != nil || value != v.ClientID {
			return nil, errors.New("wrong authorized party")
		}
	} else {
		var aud []string
		if json.Unmarshal(claims["aud"], &aud) == nil && len(aud) > 1 {
			return nil, errors.New("missing authorized party")
		}
	}
	if claims.text("sub") == "" {
		return nil, errors.New("missing subject")
	}
	if hash, present := claims["at_hash"]; present {
		var value string
		if json.Unmarshal(hash, &value) != nil || accessToken == "" {
			return nil, errors.New("wrong access token hash")
		}
		sum := sha256.Sum256([]byte(accessToken))
		want := base64.RawURLEncoding.EncodeToString(sum[:sha256.Size/2])
		if !bytes.Equal([]byte(value), []byte(want)) {
			return nil, errors.New("wrong access token hash")
		}
	}
	return claims, nil
}
