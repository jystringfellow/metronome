package oidc_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
)

func TestDeviceFlowTerminalErrorsAreSafe(t *testing.T) {
	for _, code := range []string{"access_denied", "expired_token", "cancelled"} {
		t.Run(code, func(t *testing.T) {
			i := oidctest.New(t)
			i.Token = func(v url.Values) map[string]any {
				return map[string]any{"error": code, "error_description": v.Get("device_code")}
			}
			discovery, err := oidc.Discover(t.Context(), i.URL)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err = oidc.DeviceFlow(ctx, discovery, "example", []string{"openid"}, func(oidc.Device) {
				if code == "cancelled" {
					cancel()
				}
			}, func(context.Context, time.Duration) error { return nil })
			if code == "cancelled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled flow: %v", err)
				}
			} else if err == nil || !strings.EqualFold(err.Error(), code) {
				t.Fatalf("unsafe or unexpected provider error: %v", err)
			}
		})
	}
}
