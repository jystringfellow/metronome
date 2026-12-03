package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

type dispatcherTransport func(*http.Request) (*http.Response, error)

func (transport dispatcherTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestDispatcherDoesNotLaunchWhenClaimRetryFindsClosedRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	eng, err := flow.NewEngine(ctx, config, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
	service := api.NewService()
	service.Ready(eng, storage)
	localHTTP := api.LocalHTTP(service).Transport
	var requestID string
	var claims, reads, waits int
	var retryCode int
	transport := dispatcherTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/plan/claims" {
			if req.URL.Path != dispatcherPath("default", "build")+"/status" {
				t.Errorf("unexpected read or child request: %s %s", req.Method, req.URL.Path)
			}
			reads++
			return localHTTP.RoundTrip(req)
		}
		claims++
		resp, err := localHTTP.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		id := req.Header.Get(api.HeaderRequestID)
		if claims == 1 {
			defer resp.Body.Close()
			var res flow.Result
			if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
				return nil, err
			}
			claim, ok := flow.PlanClaimFrom(res)
			if !ok {
				t.Fatal("first claim did not commit")
			}
			requestID = id
			must(eng.ReleaseRun(ctx, "builder", "", claim.RunID))
			return nil, errors.New("lost first response")
		}
		if id == "" || id != requestID {
			t.Errorf("retry ID %q, want %q", id, requestID)
		}
		retryCode = resp.StatusCode
		return resp, nil
	})
	local := app{
		client: &api.Client{BaseURL: "http://example.com", Actor: "builder", HTTP: &http.Client{Transport: transport}},
		out:    io.Discard, errOut: io.Discard,
		random: func() float64 { return 0 },
		wait: func(context.Context, time.Duration) error {
			waits++
			if waits == 2 {
				cancel()
			}
			return nil
		},
	}
	hosted := flow.WithDispatcher(ctx, flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	options := runOptions{stage: "plan", runner: "builder", workstream: "default"}
	if err := local.dispatchRuns(hosted, instance.Dispatcher{
		Concurrency: 1, MaxFailures: 1, Idle: "1ms", MaxIdle: "1ms",
	}, options, nil, nil); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if claims != 2 || reads != 1 || retryCode != http.StatusConflict {
		t.Fatalf("claims = %d, status reads = %d, retry HTTP %d", claims, reads, retryCode)
	}
}

func TestMCPChangeOmitsPrivateRemoteTaskArguments(t *testing.T) {
	res := flow.Result{Duplicate: true, Events: []flow.Event{{Seq: 42, Type: flow.EvRemoteTaskRecorded,
		Data: json.RawMessage(`{"run_id":"R1","task":"T1","status":["private-argv"]}`)}}}
	data, err := json.Marshal(newChange("R1", res))
	if err != nil || strings.Contains(string(data), "private-argv") || !strings.Contains(string(data), `"events":[{"seq":42,"type":"remote_task_recorded"}]`) {
		t.Fatalf("MCP change: %s, %v", data, err)
	}
}
