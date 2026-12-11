package cli

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/store"
)

func TestBracketAdvertiseHost(t *testing.T) {
	for _, test := range []struct{ raw, want string }{
		{"http://fd00:10:244::5:7340", "http://[fd00:10:244::5]:7340"},
		{"http://fd00::a:7340/", "http://[fd00::a]:7340/"},
		{"https://fd00::a", "https://[fd00::a]"},
		{"http://[fd00::a]:7340", "http://[fd00::a]:7340"},
		{"http://10.244.0.5:7340", "http://10.244.0.5:7340"},
		{"http://metronome.default.svc:7340", "http://metronome.default.svc:7340"},
		{"http://fe80::1%eth0:7340", "http://fe80::1%eth0:7340"},
		{"", ""},
	} {
		if got := bracketAdvertiseHost(test.raw); got != test.want {
			t.Errorf("bracketAdvertiseHost(%q) = %q, want %q", test.raw, got, test.want)
		}
	}
	// The chart passes http://$(POD_IP):7340; an IPv6 pod IP must still be accepted.
	for _, podIP := range []string{"fd00:10:244::5", "fd12:3456:789a:1::1f", "fd12:3456:789a:bcde:f012:3456:789a:bcde", "10.244.1.7"} {
		raw := "http://" + podIP + ":7340"
		if err := store.ValidateAdvertiseURL(bracketAdvertiseHost(raw)); err != nil {
			t.Errorf("pod IP %s: %q rejected: %v", podIP, bracketAdvertiseHost(raw), err)
		}
	}
	if store.ValidateAdvertiseURL("http://fd00:10:244::5:7340") == nil {
		t.Fatal("unbracketed IPv6 URL unexpectedly valid; the normalisation is unnecessary")
	}
}
