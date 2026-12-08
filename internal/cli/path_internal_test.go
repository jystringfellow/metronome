package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func TestPathSegmentBuilders(t *testing.T) {
	for _, tc := range []struct{ name, value, encoded string }{
		{"example", "example", "example"},
		{"empty-value-builder-only", "", ""},
		{"AB#123", "AB#123", "AB%23123"},
		{"AB?123", "AB?123", "AB%3F123"},
		{"AB%123", "AB%123", "AB%25123"},
		{"AB/123", "AB/123", "AB%2F123"},
		{"AB%2F123", "AB%2F123", "AB%252F123"},
		{"dot-protected-from-ServeMux-path-cleaning", ".", "%2E"},
		{"dot-dot-protected-from-ServeMux-path-cleaning", "..", "%2E%2E"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapePathSegment(tc.value); got != tc.encoded {
				t.Fatalf("segment = %q, want %q", got, tc.encoded)
			}
			if got := workstreamPath(tc.value); got != "/v1/workstreams/"+tc.encoded {
				t.Fatal(got)
			}
			if got := dispatcherPath(tc.value, "d1"); got != "/v1/workstreams/"+tc.encoded+"/dispatchers/d1" {
				t.Fatal(got)
			}
			if got := dispatcherPath("example", tc.value); got != "/v1/workstreams/example/dispatchers/"+tc.encoded {
				t.Fatal(got)
			}
			if tc.value == "" {
				return
			}
			mux := http.NewServeMux()
			calls := 0
			mux.HandleFunc("GET /v1/workstreams/{name}/dispatchers/{loop}", func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.PathValue("name") != tc.value || r.PathValue("loop") != tc.value {
					t.Errorf("decoded values = %q, %q", r.PathValue("name"), r.PathValue("loop"))
				}
				w.WriteHeader(http.StatusNoContent)
			})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", dispatcherPath(tc.value, tc.value), nil))
			if rec.Code != http.StatusNoContent || calls != 1 {
				t.Fatalf("route = %d, calls = %d", rec.Code, calls)
			}
		})
	}
}

type scriptedPathRequest struct {
	method, uri string
	response    any
	status      int
}
type pathScriptTransport func(*http.Request) (*http.Response, error)

func (f pathScriptTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pathScriptApp(t *testing.T, script []scriptedPathRequest) *app {
	t.Helper()
	next := 0
	t.Cleanup(func() {
		if next != len(script) {
			t.Errorf("requests = %d, want %d", next, len(script))
		}
	})
	return &app{out: io.Discard, errOut: io.Discard, now: time.Now, random: func() float64 { return 0 }, client: &api.Client{
		BaseURL: "http://127.0.0.1", Actor: "pat", HTTP: &http.Client{Transport: pathScriptTransport(func(r *http.Request) (*http.Response, error) {
			if next >= len(script) {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
			}
			want := script[next]
			next++
			if r.Method != want.method || r.URL.RequestURI() != want.uri || r.URL.Fragment != "" {
				t.Fatalf("request = %s %s, want %s %s", r.Method, r.URL, want.method, want.uri)
			}
			rec := httptest.NewRecorder()
			status := want.status
			if status == 0 {
				status = http.StatusOK
			}
			rec.WriteHeader(status)
			if want.response != nil {
				if err := json.NewEncoder(rec).Encode(want.response); err != nil {
					t.Fatal(err)
				}
			} else {
				_, _ = rec.WriteString("{}")
			}
			return rec.Result(), nil
		})},
	}}
}

func TestDerivedClaimPaths(t *testing.T) {
	board := api.Board{Items: []flow.Item{{ID: "I#1", Ref: "AB#123", Workstream: "default"}}, Slices: []flow.Slice{{ID: "I1.1", ItemID: "I#1"}}}
	t.Run("execution-history-and-live-brief", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{
			{"GET", "/v1/board", board, 0},
			{"GET", "/v1/runs/R%23%2F1/history", flow.SliceHistory{ReviewCommentsUnstored: 1}, 0},
			{"GET", "/v1/runs/R%23%2F1/brief", api.Brief{}, 0},
		})
		if _, err := local.readBrief(t.Context(), flow.Claim{RunID: "R#/1", SliceID: "I1.1"}); err != nil {
			t.Fatal(err)
		}
	})
	for _, stage := range []string{"plan", "release"} {
		t.Run(stage, func(t *testing.T) {
			kind := flow.EvPlanClaimed
			if stage == "release" {
				kind = flow.EvReleaseClaimed
			}
			data := json.RawMessage(`{"run_id":"R#/1","item_id":"I#1","workstream":"default"}`)
			result := flow.Result{Events: []flow.Event{{Type: kind, Data: data}}, Duplicate: stage == "release"}
			script := []scriptedPathRequest{{"POST", "/v1/" + stage + "/claims", result, 0}}
			if stage == "release" {
				script = append(script, scriptedPathRequest{"GET", "/v1/runs/R%23%2F1", flow.Run{}, 0})
			}
			boardPath := "/v1/board"
			historyPath := "/v1/runs/R%23%2F1/plan-history"
			if stage == "release" {
				boardPath += "?workstream=default"
				historyPath = "/v1/items/I%231/release-history"
			}
			script = append(script, scriptedPathRequest{"GET", boardPath, board, 0}, scriptedPathRequest{"GET", historyPath, nil, 0})
			local := pathScriptApp(t, script)
			if _, err := local.claimWork(t.Context(), stage, "example", "", "default", "", false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDerivedRunPaths(t *testing.T) {
	t.Run("plan-failure", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{{"POST", "/v1/runs/R%23%2F1/heartbeat", nil, 0}})
		local.reportPlanFailure(t.Context(), "R#/1", errors.New("invalid plan"))
	})
	t.Run("close-attempt", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{{"POST", "/v1/runs/R%23%2F1/release", nil, 0}})
		if err := local.closeAttempt(t.Context(), newRunClose("R#/1", "", "example"), ""); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("remote-task", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{{"POST", "/v1/runs/R%23%2F1/remote-task", flow.Result{Events: []flow.Event{{Type: flow.EvRemoteTaskRecorded}}}, 0}})
		local.group = true
		ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "example", Name: "d1"})
		task := remoteTask{Task: "T1", Status: []string{"example-status"}, Resumable: []byte("true")}
		if !local.recordRemoteTask(ctx, brief{Brief: api.Brief{Claim: briefClaim{RunID: "R#/1"}}}, &task, "/tmp/example-run") {
			t.Fatal("task not recorded")
		}
	})
	t.Run("dispatcher-read", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{{"GET", "/v1/runs/R%23%2F1", flow.Run{ID: "R#/1", Closed: true}, 0}})
		result := local.dispatchRun(t.Context(), "R#/1", func(*app) (runResult, error) { return runResult{}, nil })
		if result.err != nil || !result.closed {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("recovered-brief-rejected-at-heartbeat-before-remote-polling", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{
			{"GET", "/v1/runs/R%23%2F1/brief", api.Brief{Claim: briefClaim{RunID: "R#/1"}}, 0},
			{"POST", "/v1/runs/R%23%2F1/heartbeat", nil, http.StatusInternalServerError},
		})
		if _, err := local.resumeClaim(t.Context(), flow.RecoverableRun{RunID: "R#/1"}, runOptions{}); err == nil {
			t.Fatal("expected heartbeat error")
		}
	})
}

func TestDerivedWorkstreamPaths(t *testing.T) {
	t.Run("config", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{
			{"GET", "/v1/workstreams?archived=true", []flow.WorkstreamView{{Name: "example#/team"}}, 0},
			{"POST", "/v1/workstreams/example%23%2Fteam/adopt-label", nil, 0},
		})
		label := "example"
		cfg := instance.Config{Workstreams: []instance.Workstream{{Name: "example#/team", AdoptLabel: &label}}}
		if err := local.applyInstance(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	})
	for _, rules := range []bool{false, true} {
		name, suffix := "notify", ""
		if rules {
			name = "notify-rules"
			suffix = "/rules"
		}
		t.Run(name, func(t *testing.T) {
			local := pathScriptApp(t, []scriptedPathRequest{{"POST", "/v1/workstreams/example%23%2Fteam/notify" + suffix + "/batch", nil, 0}})
			round := notifyRound("example#/team", instance.Notify{})
			if rules {
				round = notifyRulesRound("example#/team", instance.Notify{}, &notifyGate{})
			}
			if err := round(t.Context(), local); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("recoverable-stage-query", func(t *testing.T) {
		local := pathScriptApp(t, []scriptedPathRequest{{"GET", "/v1/workstreams/example%23%2Fteam/dispatchers/d%3F1/recoverable-runs?stage=plan%26%3F%23%2F", []flow.RecoverableRun{}, 0}})
		cfg := instance.DefaultDispatcher()
		cfg.Remote = true
		cfg.Stage = "plan&?#/"
		gate := make(chan struct{})
		close(gate)
		hooks := stageHooks{drain: gate, admit: func() bool { return false }, stopped: func(stopTrigger) {}}
		ctx := flow.WithDispatcher(context.Background(), flow.DispatcherRef{Workstream: "example#/team", Name: "d?1"})
		if err := local.dispatchRuns(ctx, cfg, runOptions{}, nil, &hooks); err != nil {
			t.Fatal(err)
		}
	})
}
