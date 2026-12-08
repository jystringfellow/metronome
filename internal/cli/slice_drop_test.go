package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func sliceDropEnv(t *testing.T) (*env, *flow.Engine) {
	t.Helper()
	e, engine := newWriteEnv(t)
	service := api.NewService()
	service.Ready(engine, nil)
	e.http.Transport = handlerTransport{service}
	e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "pat"}, []flow.SliceSpec{{Title: "Export API", Repo: "acme/app"}, {Title: "Docs", Repo: "acme/docs"}})
	return e, engine
}

func TestSliceDropCLI(t *testing.T) {
	for _, reason := range []string{"", "Refile with new criteria"} {
		t.Run(reason, func(t *testing.T) {
			e, _ := sliceDropEnv(t)
			original := e.http.Transport
			var posts int
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == "POST" {
					posts++
					var body api.SliceDropRequest
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					if req.URL.Path != "/v1/slices/I1.1/drop" || body.Reason != reason || body.ExpectedStatus != nil || body.ExpectedRun != nil {
						t.Errorf("unexpected drop: %s %+v", req.URL, body)
					}
					req.Body, _ = req.GetBody()
				}
				return original.RoundTrip(req)
			})
			args := []string{"slice", "drop", "I1.1"}
			if reason != "" {
				args = append(args, "--reason", reason)
			}
			if out := e.ok("pat", args...); !strings.Contains(out, "slice_dropped") || posts != 1 {
				t.Fatal(out, posts)
			}
			text := e.ok("pat", "board")
			if strings.Contains(text, "I1.1") || !strings.Contains(text, "I1.2") {
				t.Fatal(text)
			}
			if text := e.ok("pat", "board", "--json"); !strings.Contains(text, `"dropped_by": "pat"`) || !strings.Contains(text, "I1.1") {
				t.Fatal(text)
			}
		})
	}
	for _, test := range []struct {
		name, actor string
		args        []string
		code        int
		message     string
	}{
		{"missing subcommand", "pat", []string{"slice"}, 2, "slice drop"},
		{"unknown subcommand", "pat", []string{"slice", "unknown"}, 2, "slice drop"},
		{"missing ID", "pat", []string{"slice", "drop"}, 2, "argument"},
		{"extra ID", "pat", []string{"slice", "drop", "I1.1", "I1.2"}, 2, "argument"},
		{"forbidden", "other", []string{"slice", "drop", "I1.1"}, 1, "only an item owner"},
		{"conflict", "pat", []string{"slice", "drop", "I1.1"}, 1, "terminal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, engine := sliceDropEnv(t)
			if test.name == "conflict" {
				e.ok("pat", "slice", "drop", "I1.1")
			}
			before := engine.LastSeq()
			var requests int
			original := e.http.Transport
			e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) { requests++; return original.RoundTrip(req) })
			out, code := e.run(test.actor, test.args...)
			if code != test.code || !strings.Contains(out, test.message) || engine.LastSeq() != before || (code == 2 && requests != 0) {
				t.Fatal(code, out, requests)
			}
		})
	}
}

func TestMCPDropSlice(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		for _, variant := range []string{"queued", "running", "optional reason", "decline", "cancel", "no form", "stale", "post race", "dropped", "retained PR", "PR changed", "submitted", "branch changed", "PR added"} {
			t.Run(version+"/"+variant, func(t *testing.T) {
				e, engine := sliceDropEnv(t)
				status, run := flow.SliceQueued, ""
				if variant == "retained PR" || variant == "PR changed" || variant == "submitted" || variant == "branch changed" || variant == "PR added" {
					e.ok("agent", "next", "--runner", "example", "--slice", "I1.1")
					e.ok("agent", "submit", "R1", "--branch", "topic")
					status = flow.SliceSubmitted
					if variant == "retained PR" || variant == "PR changed" {
						if _, err := engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc"); err != nil {
							t.Fatal(err)
						}
						status = flow.SlicePROpen
					}
				}
				if variant == "running" {
					e.ok("agent", "next", "--runner", "example", "--slice", "I1.1")
					status, run = flow.SliceRunning, "R1"
				}
				if variant == "dropped" {
					e.ok("pat", "slice", "drop", "I1.1")
				}
				if variant != "running" && variant != "dropped" && variant != "stale" && variant != "post race" {
					if _, err := engine.RaiseFlag(t.Context(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, flow.AskDecide, "Refile?", "pat"); err != nil {
						t.Fatal(err)
					}
				}
				var posts, forms atomic.Int32
				original := e.http.Transport
				var captured *http.Request
				var branchChanged atomic.Bool
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == "POST" {
						posts.Add(1)
						captured = req.Clone(t.Context())
						var body api.SliceDropRequest
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						expectedReason := "Edited in form"
						if variant == "optional reason" {
							expectedReason = ""
						}
						if req.URL.Path != "/v1/slices/I1.1/drop" || body.ExpectedStatus == nil || *body.ExpectedStatus != status || body.ExpectedRun == nil || *body.ExpectedRun != run || body.Reason != expectedReason {
							t.Errorf("unexpected POST: %s %+v", req.URL, body)
						}
						req.Body, _ = req.GetBody()
						if variant == "post race" {
							if _, err := engine.Claim(t.Context(), "agent", "", "example", "", "I1.1"); err != nil {
								return nil, err
							}
						}
					}
					response, err := original.RoundTrip(req)
					if err == nil && variant == "branch changed" && branchChanged.Load() && req.URL.Path == "/v1/board" {
						var board api.Board
						if err := json.NewDecoder(response.Body).Decode(&board); err != nil {
							return nil, err
						}
						response.Body.Close()
						for i := range board.Slices {
							if board.Slices[i].ID == "I1.1" {
								board.Slices[i].Branch = "changed"
							}
						}
						data, err := json.Marshal(board)
						if err != nil {
							return nil, err
						}
						response.Body = io.NopCloser(bytes.NewReader(data))
					}
					return response, err
				})
				options := mcpClientOptions{version: version, elicit: func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					forms.Add(1)
					if status == flow.SliceSubmitted {
						branch := "topic"
						if branchChanged.Load() {
							branch = "changed"
						}
						if !strings.Contains(request.Params.Message, flow.SubmittedWithoutPRWarning("I1.1", branch)) {
							t.Fatal(request.Params.Message)
						}
						branchChanged.Store(variant == "branch changed")
						if variant == "PR added" {
							if _, err := engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc"); err != nil {
								t.Fatal(err)
							}
						}
					}
					if variant == "retained PR" || variant == "PR changed" {
						for _, text := range []string{"acme/app#57", "recorded as open", "can still be merged"} {
							if !strings.Contains(request.Params.Message, text) {
								t.Fatal(request.Params.Message)
							}
						}
						if variant == "PR changed" {
							if _, err := engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 58, "abc"); err != nil {
								t.Fatal(err)
							}
						}
					}
					if variant != "running" && variant != "stale" && variant != "post race" && !strings.Contains(request.Params.Message, "Refile?") {
						t.Error(request.Params.Message)
					}
					for _, text := range []string{"I1.1", "Export API", "I1", "Export", "Status: " + string(status)} {
						if !strings.Contains(request.Params.Message, text) {
							t.Errorf("missing %q: %s", text, request.Params.Message)
						}
					}
					wantRun := "No open execution run."
					if run != "" {
						wantRun = run
					}
					if !strings.Contains(request.Params.Message, wantRun) {
						t.Error(request.Params.Message)
					}
					if variant == "decline" || variant == "cancel" {
						return &mcp.ElicitResult{Action: variant}, nil
					}
					if variant == "stale" {
						if _, err := engine.Claim(t.Context(), "agent", "", "example", "", "I1.1"); err != nil {
							return nil, err
						}
					}
					content := map[string]any{"confirm": true}
					if variant != "optional reason" {
						content["reason"] = "Edited in form"
					}
					return &mcp.ElicitResult{Action: "accept", Content: content}, nil
				}}
				if variant == "no form" {
					options.elicit = nil
				}
				peer := startMCPWith(t, e.deps(), options, mcpArgs("pat", "--write")...)
				result, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "drop_slice", Arguments: map[string]any{"slice_id": "I1.1"}})
				if err != nil {
					t.Fatal(err)
				}
				success := variant == "queued" || variant == "running" || variant == "optional reason" || variant == "retained PR" || variant == "submitted"
				wantPosts := int32(0)
				if success || variant == "post race" {
					wantPosts = 1
				}
				if posts.Load() != wantPosts {
					t.Fatal(posts.Load(), result)
				}
				if !success {
					if variant != "decline" && variant != "cancel" && !result.IsError {
						t.Fatal(result)
					}
					if variant == "branch changed" || variant == "PR added" {
						if variant == "PR added" {
							status = flow.SlicePROpen
						}
						fresh, err := peer.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "drop_slice", Arguments: map[string]any{"slice_id": "I1.1"}})
						if err != nil || fresh.IsError || posts.Load() != 1 || forms.Load() != 2 {
							t.Fatal(fresh, err)
						}
						engine.View(func(s *flow.State) {
							if s.Slices["I1.1"].Status != flow.SliceDropped {
								t.Fatal(s.Slices["I1.1"])
							}
						})
					}
					return
				}
				output, _ := result.StructuredContent.(map[string]any)
				if variant == "retained PR" && !strings.Contains(fmt.Sprint(output["notes"]), "acme/app#57") {
					t.Fatal(output)
				}
				if variant == "submitted" {
					if !strings.Contains(fmt.Sprint(output["notes"]), flow.SubmittedWithoutPRWarning("I1.1", "topic")) {
						t.Fatal(output)
					}
					seq := engine.LastSeq()
					captured.Body, _ = captured.GetBody()
					response, err := original.RoundTrip(captured)
					if err != nil {
						t.Fatal(err)
					}
					var replay flow.Result
					err = json.NewDecoder(response.Body).Decode(&replay)
					response.Body.Close()
					if err != nil || response.StatusCode != 200 || !replay.Duplicate || engine.LastSeq() != seq || !reflect.DeepEqual(replay.Notes, []string{flow.SubmittedWithoutPRWarning("I1.1", "topic")}) {
						t.Fatal(replay, err)
					}
				}
				if result.IsError || output["status"] != "dropped" || output["changed"] != true || forms.Load() != 1 {
					t.Fatal(result)
				}
				var work struct {
					Slices []flow.Slice `json:"slices"`
				}
				peer.ok("list_work", nil, &work)
				if len(work.Slices) != 1 || work.Slices[0].ID != "I1.2" {
					t.Fatal(work)
				}
				var detail struct {
					Item   flow.Item    `json:"item"`
					Slices []flow.Slice `json:"slices"`
				}
				peer.ok("get_item", map[string]any{"item_id": "I1"}, &detail)
				if len(detail.Slices) != 2 || detail.Slices[0].Status != flow.SliceDropped || detail.Slices[0].DroppedBy != "pat" || detail.Slices[0].DroppedAt.IsZero() {
					t.Fatal(detail)
				}
				engine.View(func(state *flow.State) {
					if run != "" && (!state.Runs[run].Closed || state.Runs[run].ClosedReason != flow.CloseSliceDropped) {
						t.Error(state.Runs[run])
					}
				})
			})
		}
	}
}

func TestSliceDropEscapedID(t *testing.T) {
	var output bytes.Buffer
	e := newEnv(t)
	deps := e.deps()
	deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.EscapedPath() != "/v1/slices/I1%2F2/drop" {
			t.Error(req.URL)
		}
		return nil, fmt.Errorf("unknown slice")
	})}
	if code := cli.RunWithDeps(t.Context(), as("pat", "slice", "drop", "I1/2"), &output, &output, deps); code != 1 {
		t.Fatal(code)
	}
}

func TestRunRealSliceDrop(t *testing.T) {
	e, engine := sliceDropEnv(t)
	dir := t.TempDir()
	cleanupStopHelpers(t, dir)
	original := e.http.Transport
	var dropped atomic.Bool
	e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/heartbeat") && fileExists(dir+"/ready") && dropped.CompareAndSwap(false, true) {
			if _, err := engine.DropSlice(t.Context(), "pat", "drop-real", "I1.1", "Refile"); err != nil {
				return nil, err
			}
		}
		return original.RoundTrip(req)
	})
	source := new(recordingPR)
	deps := e.deps()
	deps.PROpener, deps.GitHub = source, source
	args := []string{"run", "--runner", "example", "--slice", "I1.1", "--every", "5ms", "--open-pr", "--"}
	args = append(args, helper(t, "server-stop-helper", "trap", dir)...)
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("pat", args...), &output, &output, deps)
	if code != 7 || !dropped.Load() || source.creates != 0 || !fileExists(dir+"/cleaned") {
		t.Fatal(code, output.String(), source)
	}
	engine.View(func(state *flow.State) {
		if run := state.Runs["R1"]; !run.Closed || run.ClosedReason != flow.CloseSliceDropped {
			t.Error(run)
		}
		if sl := state.Slices["I1.1"]; sl.Status != flow.SliceDropped || sl.PR != nil {
			t.Error(sl)
		}
	})
}

func TestMCPDropSliceItemHistory(t *testing.T) {
	e, _ := sliceDropEnv(t)
	e.ok("pat", "slice", "drop", "I1.1", "--reason", "Refile")
	e.ok("pat", "slice", "drop", "I1.2")
	peer := startMCP(t, e.deps(), mcpArgs("pat")...)
	var detail struct {
		Item   flow.Item    `json:"item"`
		Slices []flow.Slice `json:"slices"`
	}
	peer.ok("get_item", map[string]any{"item_id": "I1"}, &detail)
	if len(detail.Item.DroppedSlices) != 2 || detail.Item.DroppedSlices[0] != "I1.1" || detail.Slices[0].DroppedReason != "Refile" {
		t.Fatal(detail)
	}
	var work struct {
		Slices []flow.Slice `json:"slices"`
	}
	peer.ok("list_work", nil, &work)
	if len(work.Slices) != 0 {
		t.Fatal(work)
	}
}

func TestSliceDropCLIRetainedPRWarning(t *testing.T) {
	e, engine := sliceDropEnv(t)
	e.ok("agent", "next", "--runner", "example", "--slice", "I1.1")
	e.ok("agent", "submit", "R1", "--branch", "topic")
	if _, err := engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 57, "abc"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		out := e.ok("pat", "--request-id", "drop-pr", "slice", "drop", "I1.1")
		for _, want := range []string{"I1.1", "acme/app#57", "recorded as open", "can still be merged", "Live GitHub state is not checked"} {
			if !strings.Contains(out, want) {
				t.Fatal(out)
			}
		}
	}
}

func TestSliceDropCLISubmittedWithoutPR(t *testing.T) {
	e, engine := sliceDropEnv(t)
	e.ok("agent", "next", "--runner", "example", "--slice", "I1.1")
	e.ok("agent", "submit", "R1", "--branch", "example/topic")
	out := e.ok("pat", "--request-id", "drop-submitted", "slice", "drop", "I1.1")
	for _, want := range []string{"I1.1", "example/topic", "any PR opened from it is not tracked", "Inspect GitHub and close it if it should not ship"} {
		if !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	seq := engine.LastSeq()
	retry := e.ok("pat", "--request-id", "drop-submitted", "slice", "drop", "I1.1")
	if !strings.Contains(retry, flow.SubmittedWithoutPRWarning("I1.1", "example/topic")) || engine.LastSeq() != seq {
		t.Fatal(retry)
	}
	engine.View(func(s *flow.State) {
		if sl := s.Slices["I1.1"]; sl.Status != flow.SliceDropped || sl.PR != nil {
			t.Fatal(sl)
		}
	})
}
