package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrUnavailable = errors.New("issuer unavailable")

type Discovery struct {
	Issuer        string `json:"issuer"`
	JWKS          string `json:"jwks_uri"`
	Device        string `json:"device_authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	Authorization string `json:"authorization_endpoint"`
}

func (d *Discovery) UnmarshalJSON(data []byte) error {
	type discoveryFields Discovery
	var fields struct {
		discoveryFields
		Authorization json.RawMessage `json:"authorization_endpoint"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*d = Discovery(fields.discoveryFields)
	_ = json.Unmarshal(fields.Authorization, &d.Authorization)
	return nil
}

func SecureURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || u.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())
}

func ValidIssuer(raw string) bool {
	return SecureURL(raw) && !strings.ContainsAny(raw, "?#")
}

func Discover(ctx context.Context, issuer string) (Discovery, error) {
	var d Discovery
	if !ValidIssuer(issuer) {
		return d, errors.New("invalid issuer URL")
	}
	if err := exchange(ctx, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil, &d); err != nil {
		return d, err
	}
	if d.Issuer != issuer {
		return d, errors.New("discovery issuer mismatch")
	}
	if !SecureURL(d.JWKS) || d.Device != "" && !SecureURL(d.Device) || d.Token != "" && !SecureURL(d.Token) {
		return d, errors.New("invalid discovery endpoint")
	}
	return d, nil
}

var httpClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type oauthError struct{ code string }

func (e oauthError) Error() string { return e.code }

type statusError struct{ status int }

func (e statusError) Error() string { return fmt.Sprintf("issuer HTTP status %d", e.status) }

// errMalformedResponse is an issuer response that is not JSON or is larger than the size bound. A proxy or
// an overloaded issuer produces these, so they say the issuer could not answer properly right now.
var errMalformedResponse = errors.New("invalid issuer response")

// Transient reports whether err says the issuer could not answer right now, so the same request may
// succeed later: the OAuth errors server_error and temporarily_unavailable, HTTP 5xx and 429 responses,
// network failures (ErrUnavailable), and responses that are not JSON or exceed the size bound.
// invalid_grant and every other 4xx are definite. The result never exposes the issuer's
// error_description or any token.
func Transient(err error) bool {
	var oauth oauthError
	var status statusError
	switch {
	case errors.Is(err, ErrUnavailable), errors.Is(err, errMalformedResponse):
		return true
	case errors.As(err, &oauth):
		return oauth.code == "server_error" || oauth.code == "temporarily_unavailable"
	case errors.As(err, &status):
		return status.status >= 500 || status.status == http.StatusTooManyRequests
	}
	return false
}

func exchange(ctx context.Context, endpoint string, form url.Values, out any) error {
	if !SecureURL(endpoint) {
		return errors.New("invalid endpoint URL")
	}
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("invalid endpoint request")
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	defer resp.Body.Close()
	const max = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	if len(data) > max {
		return errMalformedResponse
	}
	if form != nil {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &failure) == nil {
			switch failure.Error {
			case "authorization_pending", "slow_down", "access_denied", "expired_token", "invalid_grant", "invalid_request", "invalid_client", "unauthorized_client", "unsupported_grant_type", "invalid_scope", "server_error", "temporarily_unavailable":
				return oauthError{failure.Error}
			}
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusError{resp.StatusCode}
	}
	if !json.Valid(data) {
		return errMalformedResponse
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("invalid issuer response")
	}
	return nil
}
