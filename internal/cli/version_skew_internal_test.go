package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/buildinfo"
)

func TestVersionSkewIsEmptyUnlessBothAreReleaseVersions(t *testing.T) {
	for _, test := range []struct {
		cli, server string
		warn        bool
	}{
		{"v1.2.0", "v1.2.9", false},
		{"v1.2.3", "v1.2.3", false},
		{"v1.2.0-rc.1", "v1.2.4", false},
		{"v1.2.3", "v1.3.0", true},
		{"v1.4.0", "v1.2.0", true},
		{"v2.0.0", "v1.9.9", true},
		{"v1.2.3+build", "v1.3.0", true},
		{"devel", "v1.3.0", false},
		{"v1.3.0", "unknown", false},
		{"v1.3", "v1.4.0", false},
		{"v01.3.0", "v1.4.0", false},
	} {
		got := versionSkew(test.cli, test.server)
		if (got != "") != test.warn {
			t.Errorf("versionSkew(%q, %q) = %q, want warning %v (no warning unless both are release versions)", test.cli, test.server, got, test.warn)
		}
	}
}

func TestVersionWarnsOnSkew(t *testing.T) {
	serverVersion := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok","version":"`+serverVersion+`","commit":"","modified":null}`)
	}))
	defer server.Close()
	previous := cliBuild
	cliBuild = func() buildinfo.Info { return buildinfo.Info{Version: "v1.2.0"} }
	t.Cleanup(func() { cliBuild = previous })
	for _, test := range []struct {
		server string
		json   bool
		warn   bool
	}{
		{"v1.4.1", false, true},
		{"v1.4.1", true, true},
		{"v1.2.7", false, false},
		{"devel", false, false},
	} {
		serverVersion = test.server
		args := []string{"--server", server.URL, "version"}
		if test.json {
			args = append(args, "--json")
		}
		var out, stderr bytes.Buffer
		if code := Run(t.Context(), args, &out, &stderr); code != 0 {
			t.Fatalf("%v exit %d: %s %s", args, code, &out, &stderr)
		}
		warned := strings.Contains(stderr.String(), "warning: this CLI is v1.2.0 but the server is "+test.server)
		if warned != test.warn || strings.Contains(out.String(), "warning") {
			t.Fatalf("server %s json %v: stdout %q stderr %q", test.server, test.json, &out, &stderr)
		}
	}
}
