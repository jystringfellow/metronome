package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// sliceGateStore records release.slice_gate as true by rewriting the log; the setter refuses true.
func sliceGateStore(t *testing.T) *store.Memory {
	t.Helper()
	seed := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), seed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SetReleaseSettings(t.Context(), "operator", "", flow.DefaultWorkstream, flow.PartialReleaseSettings{SliceGate: new(false)}); err != nil {
		t.Fatal(err)
	}
	events, err := seed.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		if events[i].Type != flow.EvWorkstreamReleaseSet {
			continue
		}
		var data map[string]json.RawMessage
		var settings map[string]any
		if err := json.Unmarshal(events[i].Data, &data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data["settings"], &settings); err != nil {
			t.Fatal(err)
		}
		settings["slice_gate"] = true
		data["settings"], _ = json.Marshal(settings)
		events[i].Data, _ = json.Marshal(data)
	}
	gated := store.NewMemory()
	if _, err := gated.Append(t.Context(), events); err != nil {
		t.Fatal(err)
	}
	return gated
}

func mergedMarkedSliceEnv(t *testing.T, tier int, slices ...flow.SliceSpec) *env {
	t.Helper()
	e := newEnvWithStore(t, sliceGateStore(t))
	e.ok("operator", "workstream", "set", "default", "--land-before-dependents", "on")
	item := flow.BacklogItem{Ref: "ACME-1", Title: "Publish", Owner: "pat", PredictedTier: intp(tier), Slices: slices}
	e.ok("pat", "backlog", "sync", e.file("gate-items.json", api.BacklogRequest{Items: []flow.BacklogItem{item}}))
	e.ok("pat", "plan", "start", "I1")
	e.ok("pat", "plan", "approve", "I1")
	e.ok("builder", "next", "--runner", "builder")
	e.ok("builder", "submit", "R1", "--branch", "feature")
	e.ok("github", "github", "pr-opened", "--slice", "I1.1", "--repo", "acme/app", "--number", "42", "--head", "abc")
	e.ok("github", "github", "merged", "--slice", "I1.1", "--by", "pat")
	return e
}

var publishThenConsume = []flow.SliceSpec{
	{Title: "Publish the package", Repo: "acme/app", Release: true, Criteria: []string{"Package published"}},
	{Title: "Consume the package", Repo: "acme/app", After: []int{1}},
}

func TestListWorkNamesSliceReleaseWait(t *testing.T) {
	e := mergedMarkedSliceEnv(t, 0, publishThenConsume...)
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

func TestNextSliceReleaseBrief(t *testing.T) {
	e := mergedMarkedSliceEnv(t, 0, publishThenConsume...)
	var gets []string
	next := e.http.Transport
	e.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			gets = append(gets, req.URL.RequestURI())
		}
		return next.RoundTrip(req)
	})}
	out := e.ok("deploy", "--request-id", "slice-release", "next", "--stage", "release", "--runner", "deploy", "--json")
	var b api.ReleaseBrief
	if err := json.Unmarshal([]byte(out), &b); err != nil || b.Claim.SliceID != "I1.1" || b.Slice == nil || b.Slice.ID != "I1.1" || len(b.PRs) != 1 || b.PRs[0].Number != 42 ||
		!slices.Equal(b.Slice.Dependents, []string{"I1.2"}) || !slices.Equal(b.Slice.Criteria, []string{"Package published"}) {
		t.Fatal(out, err)
	}
	if !slices.Contains(gets, "/v1/items/I1/release-history?slice=I1.1") {
		t.Fatal(gets)
	}
	e.requireServedBrief(out, e.claimToken("deploy", "/v1/release/claims", "slice-release", api.ReleaseClaimRequest{Runner: "deploy"}))
	text := e.ok("deploy", "--request-id", "slice-release", "next", "--stage", "release", "--runner", "deploy")
	for _, want := range []string{"claimed slice I1.1 of item I1 for release", "dependents waiting on this release: I1.2"} {
		if !strings.Contains(text, want) {
			t.Fatal(want, text)
		}
	}
}

func TestPrepareFinishReleaseRefusesSliceWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tier  int
		specs []flow.SliceSpec
	}{
		{"executing", 0, publishThenConsume},
		{"releasing", 2, []flow.SliceSpec{{Title: "Publish the package", Repo: "acme/app", Release: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := mergedMarkedSliceEnv(t, tc.tier, tc.specs...)
			result := runItemWrite(t, e, "", itemWriteTest{tool: "finish_release", args: map[string]any{"item_id": "I1"}, noForm: true, conflict: true})
			if text := result.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "item I1 waits on the release of slice I1.1") {
				t.Fatal(text)
			}
		})
	}
}
