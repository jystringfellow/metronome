package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

type remoteTestWriter func([]byte) (int, error)

func (write remoteTestWriter) Write(data []byte) (int, error) { return write(data) }

func TestRemoteTerminalResultWinsServiceCancellationOnlyWhenRecorded(t *testing.T) {
	for _, state := range []string{"succeeded", "failed platform failure"} {
		for _, recorded := range []bool{false, true} {
			t.Run(state+map[bool]string{true: "/recorded", false: "/unrecorded"}[recorded], func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				local := app{group: true, wait: func(context.Context, time.Duration) error { return nil }, errOut: remoteTestWriter(func(data []byte) (int, error) {
					if strings.Contains(string(data), "status-exited") {
						cancel()
					}
					return len(data), nil
				})}
				task := remoteTask{Task: "T1", Status: []string{"sh", "-c", `printf status-exited >&2; printf '%s\n' "$1"`, "sh", state}}
				out := local.waitRemote(ctx, task, os.Environ(), time.Second, nil, nil, recorded)
				if !recorded && !out.stopped || recorded && (out.stopped || out.succeeded != (state == "succeeded") || out.platformState == "" && state != "succeeded") {
					t.Fatalf("unexpected outcome: %+v", out)
				}
			})
		}
	}
}

func TestRemoteTerminalResultAfterLeaseLossIsSuccessOnly(t *testing.T) {
	for _, state := range []string{"succeeded", "failed platform failure"} {
		t.Run(state, func(t *testing.T) {
			leaseDone := make(chan struct{})
			var pollCtx context.Context
			local := app{group: true, wait: func(ctx context.Context, _ time.Duration) error { pollCtx = ctx; return nil }, errOut: remoteTestWriter(func(data []byte) (int, error) {
				if strings.Contains(string(data), "status-exited") {
					close(leaseDone)
					<-pollCtx.Done()
				}
				return len(data), nil
			})}
			task := remoteTask{Task: "T1", Status: []string{"sh", "-c", `printf status-exited >&2; printf '%s\n' "$1"`, "sh", state}}
			out := local.waitRemote(t.Context(), task, os.Environ(), time.Second, nil, leaseDone, true)
			if out.succeeded != (state == "succeeded") || out.report || out.stopped {
				t.Fatalf("unexpected lease-loss outcome: %+v", out)
			}
		})
	}
}

func TestRemoteTerminalResultClosesDuringServiceShutdown(t *testing.T) {
	for _, state := range []string{"succeeded", "failed platform failure"} {
		t.Run(state, func(t *testing.T) {
			engine := diagnosticEngine(t, time.Now, true)
			lifetime, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := flow.WithDispatcher(withServiceLifetime(lifetime), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
			local := app{group: true, now: time.Now, wait: func(context.Context, time.Duration) error { return nil }, out: io.Discard,
				client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
				errOut: remoteTestWriter(func(data []byte) (int, error) {
					if strings.Contains(string(data), "status-exited") {
						cancel()
					}
					return len(data), nil
				}),
			}
			claim, err := local.claimWork(ctx, "execute", "example", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(remoteTask{Task: "T1", Resumable: []byte("true"), Status: []string{"sh", "-ec", `
				printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"
				printf status-exited >&2
				printf '%s\n' "$1"`, "sh", state}})
			if err != nil {
				t.Fatal(err)
			}
			options := runOptions{stage: "execute", runner: "example", every: time.Hour, poll: time.Second, remote: true,
				args: []string{"sh", "-c", `printf '%s\n' "$1"`, "sh", string(payload)}}
			result, err := local.runClaim(ctx, claim, options)
			var run flow.Run
			engine.View(func(state *flow.State) { run = *state.Runs[claim.Claim.RunID] })
			if result.leftOpen || run.RemoteTask != "T1" {
				t.Fatalf("result = %+v, run = %+v", result, run)
			}
			if state == "succeeded" {
				if err != nil || run.ClosedReason != flow.CloseSubmitted || result.branch != "example/finished" {
					t.Fatalf("result = %+v (%v), run = %+v", result, err, run)
				}
			} else if err != exitStatus(1) || run.ClosedReason != flow.CloseReleased || run.LastNote != "remote task T1 failed: platform failure" {
				t.Fatalf("result = %+v (%v), run = %+v", result, err, run)
			}
		})
	}
}

func TestResumeRemoteSynchronizesRenewalAndStatusOutput(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	ctx = flow.WithDispatcher(ctx, ref)
	transport := api.LocalHTTP(api.Handler(engine)).Transport
	statusStarted := make(chan struct{})
	var renewed bool
	client := &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: &http.Client{
		Transport: closeSignalTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/heartbeat") {
				if renewed {
					defer req.Body.Close()
					select {
					case <-statusStarted:
						return nil, errors.New("example renewal error")
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				renewed = true
			}
			return transport.RoundTrip(req)
		}),
	}}
	stopStatus := filepath.Join(t.TempDir(), "finish-status")
	status := []string{"sh", "-ec", `
		while [ ! -f "$1" ]; do printf '%s\n' 'example status output' >&2; done
		printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"
		printf '%s\n' succeeded`, "sh", stopStatus}
	seenStatus, renewalErrors := false, 0
	out, errOut := synchronizedOutputs(io.Discard, remoteTestWriter(func(data []byte) (int, error) {
		line := string(data)
		if !seenStatus && strings.Contains(line, "example status output") {
			seenStatus = true
			close(statusStarted)
		}
		if strings.Contains(line, "example renewal error") {
			renewalErrors++
			if renewalErrors == 8 {
				if err := os.WriteFile(stopStatus, nil, 0600); err != nil {
					t.Error(err)
					cancel()
				}
			}
		}
		return len(data), nil
	}))
	local := app{client: client, out: out, errOut: errOut, now: time.Now, wait: waitDelay}
	claim, err := local.claimWork(ctx, "execute", "example", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.RecordRemoteTask(ctx, "pat", "", claim.Claim.RunID, "T1", status); err != nil {
		t.Fatal(err)
	}
	records := engine.RecoverableRuns(ref, "pat", "execute", time.Now())
	if len(records) != 1 {
		t.Fatalf("recoverable run count = %d, want 1", len(records))
	}
	record := records[0]
	result := local.dispatchRun(ctx, record.RunID, func(child *app) (runResult, error) {
		return child.resumeClaim(ctx, record, runOptions{runner: "example", every: time.Millisecond, poll: time.Millisecond})
	})
	if result.err != nil || result.reason != flow.CloseSubmitted || !seenStatus || renewalErrors < 8 {
		t.Fatalf("resume = %+v, status seen = %v, renewal errors = %d", result, seenStatus, renewalErrors)
	}
}

func TestRemoteRecordRefusesCredentialsAndRunDirectory(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const tmp = "/tmp/metronome-run-example"
	const held = "example-issued-token"
	const secret = "example-redactor-secret"
	local := app{group: true, envSecrets: []string{secret}, client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{
		Transport: closeSignalTransport(func(*http.Request) (*http.Response, error) {
			t.Error("unsafe request reached the API")
			return nil, errors.New("unexpected request")
		}),
	}}}
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	for _, value := range []string{held, secret, "ghp_" + strings.Repeat("a", 36), flow.RunTokenPrefix + "R1_" + strings.Repeat("a", 43), tmp + "/branch", "/tmp/metronome-run-fixture", filepath.Join(os.TempDir(), "metronome-run-other", "branch")} {
		for _, inTask := range []bool{false, true} {
			var stderr bytes.Buffer
			local.errOut = &stderr
			task := remoteTask{Task: "T1", Status: []string{"status"}, Resumable: []byte("true")}
			if inTask {
				task.Task = value
			} else {
				task.Status = append(task.Status, value)
			}
			if local.recordRemoteTask(ctx, brief{runToken: held}, &task, tmp) || !strings.Contains(stderr.String(), "not resumable") || strings.Contains(stderr.String(), value) {
				t.Fatalf("refusal reported incorrectly (in task: %v): %s", inTask, &stderr)
			}
			if inTask && (task.displayRef() != "[REDACTED]" || task.Task != value) || !inTask && task.displayRef() != "T1" {
				t.Fatalf("incorrect display reference for refused task (in task: %v)", inTask)
			}
		}
	}
}

func TestRemoteRecordRequiresHostedDispatcher(t *testing.T) {
	local := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{
		Transport: closeSignalTransport(func(*http.Request) (*http.Response, error) {
			t.Error("run outside hosted execution tried to record")
			return nil, errors.New("unexpected request")
		}),
	}}}
	hosted := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	task := remoteTask{Task: "T1", Status: []string{"status"}, Resumable: []byte("true")}
	if local.recordRemoteTask(t.Context(), brief{}, &task, "/tmp/run") {
		t.Fatal("standalone run recorded")
	}
	local.group = true
	if local.recordRemoteTask(t.Context(), brief{}, &task, "/tmp/run") {
		t.Fatal("standalone dispatcher recorded")
	}
	local.errOut = io.Discard
	local.client.HTTP.Transport = closeSignalTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/runs/R1/remote-task" {
			t.Errorf("unexpected record request: %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"events":[{"type":"remote_task_recorded"}]}`))}, nil
	})
	plan := api.PlanBriefClaim(flow.PlanClaim{RunID: "R1"}).WithPlan(api.PlanningBrief{})
	if !local.recordRemoteTask(hosted, brief{Brief: plan}, &task, "/tmp/run") {
		t.Fatal("hosted plan did not record")
	}
	release := api.ReleaseBriefClaim(flow.ReleaseClaim{RunID: "R1"}).WithRelease(api.ReleaseBrief{})
	if !local.recordRemoteTask(hosted, brief{Brief: release}, &task, "/tmp/run") {
		t.Fatal("hosted release did not record")
	}
}

func TestSignInUnroledDispatcherResumesOverLocalLoop(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	cfg.ServiceActors = map[string]bool{"service": true}
	blob := hydrationBlob(t, false)
	policy := hydrationConfig(blob)
	policy.Workstreams = []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{{Name: "build", Skill: "review"}}}}
	cfg.Skills = policy
	pin, err := policy.ResolveSkill("review", false)
	if err != nil {
		t.Fatal(err)
	}
	storage := store.NewMemory()
	if err := storage.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
		t.Fatal(err)
	}
	engine, err := flow.NewEngine(t.Context(), cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(engine.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"owner"}}))
	must(engine.SyncBacklog(t.Context(), "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}))
	must(engine.StartPlan(t.Context(), "owner", "", "default", "I1"))
	must(engine.ProposePlan(t.Context(), "operator", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, "owner"))
	must(engine.ApprovePlan(t.Context(), "owner", "", "I1", nil))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	ctx := flow.WithDispatcher(t.Context(), ref)
	service := api.NewService()
	service.Ready(engine, storage)
	local := app{group: true, out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay,
		client: &api.Client{BaseURL: "http://example.com", Actor: "service", HTTP: api.LocalHTTP(service)}}
	claim, err := local.claimWork(ctx, "execute", "runner", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	task := remoteTask{Task: "T1", Resumable: []byte("true"), Status: []string{"sh", "-ec", `test -z "${METRONOME_RUN_TOKEN:-}"
		test -z "${METRONOME_SKILL_DIR:-}"
		test -z "${METRONOME_SKILL_ARCHIVE:-}"
		test "$METRONOME_SKILL_REF" = "$1"
		printf '%s\n' example/resumed > "$METRONOME_BRANCH_FILE"; printf '%s\n' succeeded`, "sh", flow.SkillRef(pin)}}
	if !local.recordRemoteTask(ctx, claim, &task, t.TempDir()) {
		t.Fatal("remote task was not recorded")
	}
	engine, err = flow.NewEngine(t.Context(), cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	engine.View(func(st *flow.State) {
		if slices.Contains(st.Workstreams["default"].Owners, "service") || st.IsActiveCollaborator(cfg, "default", "service") {
			t.Fatal("dispatcher actor unexpectedly has a workstream role")
		}
	})
	service = api.NewService()
	service.Ready(engine, storage)
	transport := api.LocalHTTP(service).Transport
	var callbacks, downloads atomic.Int32
	local.client.HTTP = &http.Client{Transport: closeSignalTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/skill") {
			downloads.Add(1)
			t.Error("resumed run downloaded its skill")
		}
		if strings.HasSuffix(req.URL.Path, "/heartbeat") || strings.HasSuffix(req.URL.Path, "/submit") {
			callbacks.Add(1)
			if req.Header.Get("Authorization") != "" {
				t.Error("resumed callback used a credential instead of the local loop")
			}
		}
		return transport.RoundTrip(req)
	})}
	records := engine.RecoverableRuns(ref, "service", "execute", time.Now())
	if len(records) != 1 || records[0].Task != "T1" {
		t.Fatal(records)
	}
	result := local.dispatchRun(ctx, records[0].RunID, func(child *app) (runResult, error) {
		return child.resumeClaim(ctx, records[0], runOptions{runner: "runner", every: time.Hour, poll: time.Second})
	})
	if result.err != nil || result.reason != flow.CloseSubmitted || callbacks.Load() < 2 || downloads.Load() != 0 {
		t.Fatalf("resume: %+v, callbacks: %d", result, callbacks.Load())
	}
	engine.View(func(st *flow.State) {
		run := st.Runs[claim.Claim.RunID]
		if run.SkillPin == nil || *run.SkillPin != pin || run.BundleHash != claim.Claim.BundleHash || run.ClosedReason != flow.CloseSubmitted || run.Dispatcher == nil || *run.Dispatcher != ref || run.RemoteTask != "T1" || st.Slices[run.SliceID].Branch != "example/resumed" {
			t.Fatalf("unexpected resumed run: %+v", run)
		}
	})
	before := engine.LastSeq()
	for _, path := range []string{"/v1/tick", "/v1/workstreams/default/limits"} {
		var status *api.StatusError
		err := local.client.Post(ctx, path, "", struct{}{}, nil)
		if !errors.As(err, &status) || status.Code != http.StatusForbidden || engine.LastSeq() != before {
			t.Fatalf("%s: %v, seq %d -> %d", path, err, before, engine.LastSeq())
		}
	}
}
