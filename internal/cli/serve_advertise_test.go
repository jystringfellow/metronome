package cli

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeAdvertiseAllowGlobalCIDR(t *testing.T) {
	sqlite := filepath.Join(t.TempDir(), "metronome.sqlite")
	postgres := "postgres://u@127.0.0.1:1/db"
	for _, test := range []struct {
		name, want string
		args       []string
	}{
		{"requires global", "--advertise-allow-global-cidr requires --advertise-allow-global", []string{"--db", sqlite, "--advertise-allow-global-cidr", "2001:db8::/64"}},
		{"global without cidr", "--advertise-allow-global requires --advertise-allow-global-cidr", []string{"--db", sqlite, "--advertise-allow-global"}},
		{"global without cidr with url", "--advertise-allow-global requires --advertise-allow-global-cidr", []string{"--db", postgres, "--advertise-url", "http://8.8.8.8:7340", "--advertise-allow-global"}},
		{"invalid", `invalid CIDR "bogus"`, []string{"--db", sqlite, "--advertise-allow-global", "--advertise-allow-global-cidr", "2001:db8::/64,bogus"}},
		{"outside", "--advertise-url: advertise URL host must be", []string{"--db", postgres, "--advertise-url", "http://8.8.8.8:7340", "--advertise-allow-global", "--advertise-allow-global-cidr", "2001:db8::/64", "--advertise-allow-global-cidr", "203.0.113.0/24"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var errOut bytes.Buffer
			args := append([]string{"serve", "--addr", "127.0.0.1:0"}, test.args...)
			if code := Run(t.Context(), args, io.Discard, &errOut); code != 2 || !strings.Contains(errOut.String(), test.want) {
				t.Fatalf("code %d, stderr %q, want %q", code, errOut.String(), test.want)
			}
		})
	}
}
