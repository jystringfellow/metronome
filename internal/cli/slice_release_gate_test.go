package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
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
	e.ok("operator", "workstream", "set", "default", "--release-slice-gate", "true")
	if got := last(); got.path != release || got.body != `{"slice_gate":true}` {
		t.Fatal(got)
	}
	e.ok("operator", "workstream", "set", "default", "--release-claim-tiers", "all")
	if got := last(); got.path != release || got.body != `{"claim_tiers":"all"}` {
		t.Fatal(got)
	}
	var views []flow.WorkstreamView
	if err := json.Unmarshal([]byte(e.ok("operator", "workstream", "list", "--json")), &views); err != nil || len(views) != 1 || views[0].Release != (flow.ReleaseSettings{ClaimTiers: "all", SliceGate: true}) {
		t.Fatal(views, err)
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
	if text, code := e.run("operator", "workstream", "set", "default", "--release-slice-gate", "true", "--ready", "3"); code != 2 || !strings.Contains(text, "cannot be combined with other settings") {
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

func TestListWorkNamesSliceReleaseWait(t *testing.T) {
	e := newEnv(t)
	e.ok("operator", "workstream", "set", "default", "--land-before-dependents", "on")
	e.ok("operator", "workstream", "set", "default", "--release-slice-gate", "true")
	item := flow.BacklogItem{Ref: "ACME-1", Title: "Publish", Owner: "pat", PredictedTier: intp(0), Slices: []flow.SliceSpec{
		{Title: "Publish the package", Repo: "acme/app", Release: true},
		{Title: "Consume the package", Repo: "acme/app", After: []int{1}},
	}}
	e.ok("pat", "backlog", "sync", e.file("gate-items.json", api.BacklogRequest{Items: []flow.BacklogItem{item}}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("builder", "next", "--runner", "builder")
	e.ok("builder", "submit", "R1", "--branch", "feature")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "42", "--head", "abc")
	e.ok("github", "github", "merged", "--slice", "I1.1", "--by", "pat")
	p := startMCP(t, e.deps(), mcpArgs("pat", "--runner", "r2")...)
	var work struct {
		Slices []struct {
			ID       string   `json:"id"`
			WaitsOn  []string `json:"waits_on"`
			WaitsFor []string `json:"waits_for"`
		} `json:"slices"`
	}
	p.ok("list_work", map[string]any{"workstream": "default"}, &work)
	if len(work.Slices) != 1 || work.Slices[0].ID != "I1.2" || len(work.Slices[0].WaitsFor) != 1 || work.Slices[0].WaitsFor[0] != "release of I1.1" {
		t.Fatalf("list_work slices = %+v", work.Slices)
	}
}
