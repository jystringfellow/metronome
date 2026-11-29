package oidc

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Device struct {
	Code     string `json:"device_code"`
	UserCode string `json:"user_code"`
	URI      string `json:"verification_uri"`
	Complete string `json:"verification_uri_complete"`
	Expires  int64  `json:"expires_in"`
	Interval int64  `json:"interval"`
}

type Tokens struct {
	Access  string `json:"access_token"`
	ID      string `json:"id_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"-"`
}

func (t Tokens) Selected(kind string) string {
	if kind == "id_token" {
		return t.ID
	}
	return t.Access
}

func tokenExchange(ctx context.Context, endpoint string, values url.Values) (Tokens, error) {
	var response struct {
		Tokens
		Expires any `json:"expires_in"`
	}
	if err := exchange(ctx, endpoint, values, &response); err != nil {
		return Tokens{}, err
	}
	switch n := response.Expires.(type) {
	case float64:
		if n > 0 && n < 1<<31 {
			response.Tokens.Expires = int64(n)
		}
	case string:
		seconds, err := strconv.ParseInt(n, 10, 32)
		if err == nil && seconds > 0 {
			response.Tokens.Expires = seconds
		}
	}
	if response.Access == "" && response.ID == "" {
		return Tokens{}, errors.New("issuer returned no token")
	}
	return response.Tokens, nil
}

func DeviceFlow(ctx context.Context, d Discovery, client string, scopes []string, show func(Device), wait func(context.Context, time.Duration) error) (Tokens, error) {
	if d.Device == "" || d.Token == "" {
		return Tokens{}, errors.New("issuer does not advertise device sign-in")
	}
	var device Device
	if err := exchange(ctx, d.Device, url.Values{"client_id": {client}, "scope": {strings.Join(scopes, " ")}}, &device); err != nil {
		return Tokens{}, err
	}
	if device.Code == "" || device.UserCode == "" || !SecureURL(device.URI) || device.Expires <= 0 || device.Expires > 1<<31 || device.Interval > 1<<31 {
		return Tokens{}, errors.New("invalid device authorization response")
	}
	ctx, cancel := context.WithTimeoutCause(ctx, time.Duration(device.Expires)*time.Second, oauthError{"expired_token"})
	defer cancel()
	show(device)
	if device.Interval <= 0 {
		device.Interval = 5
	}
	interval := time.Duration(device.Interval) * time.Second
	for {
		if err := wait(ctx, interval); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return Tokens{}, cause
			}
			return Tokens{}, err
		}
		if err := context.Cause(ctx); err != nil {
			return Tokens{}, err
		}
		tokens, err := tokenExchange(ctx, d.Token, url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "client_id": {client}, "device_code": {device.Code},
		})
		if cause := context.Cause(ctx); cause != nil {
			return Tokens{}, cause
		}
		switch err {
		case oauthError{"slow_down"}:
			interval += 5 * time.Second
		case oauthError{"authorization_pending"}:
		default:
			return tokens, err
		}
	}
}

func Refresh(ctx context.Context, endpoint, client, refresh string) (Tokens, error) {
	tokens, err := tokenExchange(ctx, endpoint, url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}})
	if err == nil && tokens.Refresh == "" {
		tokens.Refresh = refresh
	}
	return tokens, err
}
