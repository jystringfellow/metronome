package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type recordedPost struct {
	path string
	body string
}

func recordPosts(e *env) *[]recordedPost {
	var posts []recordedPost
	next := e.http.Transport
	e.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.Body != nil {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			var compact bytes.Buffer
			if json.Compact(&compact, body) == nil {
				body = compact.Bytes()
			}
			posts = append(posts, recordedPost{path: req.URL.Path, body: string(body)})
		}
		return next.RoundTrip(req)
	})}
	return &posts
}

func TestWorkstreamSetReleaseSliceGate(t *testing.T) {
	e := newEnv(t)
	posts := recordPosts(e)
	last := func() recordedPost {
		t.Helper()
		if len(*posts) == 0 {
			t.Fatal("nothing posted")
		}
		return (*posts)[len(*posts)-1]
	}
	release := "/v1/workstreams/default/release"
	if text, code := e.run("operator", "workstream", "set", "default", "--release-slice-gate", "true"); code == 0 || !strings.Contains(text, "not yet implemented") {
		t.Fatal(code, text)
	}
	if len(*posts) != 0 {
		t.Fatal("a refused slice gate posted", *posts)
	}
	e.ok("operator", "workstream", "set", "default", "--release-slice-gate", "false")
	if got := last(); got.path != release || got.body != `{"slice_gate":false}` {
		t.Fatal(got)
	}
	e.ok("operator", "workstream", "set", "default", "--release-claim-tiers", "none", "--release-slice-gate", "false")
	if got := last(); got.path != release || got.body != `{"claim_tiers":"none","slice_gate":false}` {
		t.Fatal(got)
	}
	e.ok("operator", "workstream", "set", "default", "--inherit", "release.slice_gate")
	if got := last(); got.path != "/v1/workstreams/default/inherit" || got.body != `{"fields":["release.slice_gate"]}` {
		t.Fatal(got)
	}
	count := len(*posts)
	if text, code := e.run("operator", "workstream", "set", "default", "--release-slice-gate", "false", "--ready", "3"); code != 2 || !strings.Contains(text, "cannot be combined with other settings") {
		t.Fatal(code, text)
	}
	if text, code := e.run("operator", "workstream", "set", "default", "--release-slice-gate", "maybe"); code != 2 || !strings.Contains(text, "true or false") {
		t.Fatal(code, text)
	}
	if len(*posts) != count {
		t.Fatal("a usage error posted", (*posts)[count:])
	}
	if text := e.ok("owner", "help"); !strings.Contains(text, "--release-slice-gate true|false") {
		t.Fatal(text)
	}
}
