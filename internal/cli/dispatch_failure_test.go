package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func diagnosticReporter(t *testing.T, redact func(string) string) *supervise.Reporter {
	t.Helper()
	health := supervise.NewHealth(time.Now, nil)
	var reporter *supervise.Reporter
	supervise.Run(t.Context(), []supervise.Loop{{Name: "test", Redact: redact, Round: func(ctx context.Context) error {
		reporter = supervise.ReporterFrom(ctx)
		return nil
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
	if reporter == nil {
		t.Fatal("missing supervisor reporter")
	}
	return reporter
}

func baselineFailure(result finishedRun, failures, limit int) (string, string) {
	detail := result.reason
	if result.err != nil {
		detail += ", " + result.err.Error()
	}
	return fmt.Sprintf("run %s failed (%s); %d/%d consecutive failures", result.id, detail, failures, limit),
		fmt.Sprintf("stopped after %d consecutive failed runs; last: %s (%s); fix the command and restart", failures, result.id, detail)
}

func TestFailureMessages(t *testing.T) {
	reporter := diagnosticReporter(t, nil)
	redact := func(text string) string { return text }
	result := finishedRun{id: "R9223372036854775807", reason: "not known to be closed", err: exitStatus(255), stderr: strings.Repeat("界", 400)}
	_, baseline := baselineFailure(result, math.MaxInt, math.MaxInt)
	unbudgeted := strings.Replace(baseline, "command exited 255)", "command exited 255: "+strings.Repeat("界", 160)+")", 1)
	if utf8.RuneCountInString(unbudgeted) <= 300 {
		t.Fatal("fixture does not exceed the stopped budget")
	}
	failing, stopped := failureMessages(reporter, redact, result, math.MaxInt, math.MaxInt)
	if utf8.RuneCountInString(stopped) != 300 || !strings.Contains(stopped, ": "+strings.Repeat("界", 138)+"…)") ||
		!strings.HasSuffix(stopped, "; fix the command and restart") {
		t.Fatal(stopped)
	}
	if !reporter.Shows(stopped, stopped) {
		t.Fatal("sanitizer changed the stopped message")
	}
	if utf8.RuneCountInString(failing) > 300 || !strings.Contains(failing, ": "+strings.Repeat("界", 159)+"…)") {
		t.Fatal(failing)
	}
	narrow := finishedRun{id: "R1", err: exitStatus(3), stderr: "boom"}
	shortFailing, _ := baselineFailure(narrow, 1, 2)
	narrow.reason = strings.Repeat("x", 300-len(shortFailing)-len(": ")-1)
	for _, result := range []finishedRun{
		{id: "R1", reason: "released", err: exitStatus(3)},
		{id: "R1", reason: "released", err: exitStatus(3), stderr: " \t "},
		{id: "R1", reason: "released", err: errors.Join(exitStatus(3), errors.New("read failed")), stderr: "boom"},
		{id: "R1", reason: "released", err: errors.New("start failed"), stderr: "boom"},
		narrow,
	} {
		assertBaselineFailure(t, reporter, redact, result)
	}
	for _, replace := range []func(string) string{
		func(text string) string { return strings.ReplaceAll(text, "3: open", "[redacted]") },
		func(text string) string { return strings.ReplaceAll(text, "released", strings.Repeat("x", 300)) },
	} {
		masked := diagnosticReporter(t, replace)
		assertBaselineFailure(t, masked, redact, finishedRun{id: "R1", reason: "released", err: exitStatus(3), stderr: "open config.yaml"})
	}
	for _, state := range []string{"failed", "cancelled"} {
		for _, err := range []error{nil, exitStatus(1)} {
			result := finishedRun{id: "R1", reason: "released", err: err, remoteState: state, remoteReason: strings.Repeat("界", 400)}
			failing, stopped := failureMessages(reporter, redact, result, 1, 2)
			for _, message := range []string{failing, stopped} {
				prefix := "remote task " + state + ": "
				want := "released, " + prefix + strings.Repeat("界", 159-len(prefix)) + "…)"
				if !strings.Contains(message, want) || strings.Contains(message, "command exited") || utf8.RuneCountInString(message) > 300 {
					t.Fatal(message)
				}
			}
		}
	}
}

func assertBaselineFailure(t *testing.T, reporter *supervise.Reporter, redact func(string) string, result finishedRun) {
	t.Helper()
	wantFailing, wantStopped := baselineFailure(result, 1, 2)
	failing, stopped := failureMessages(reporter, redact, result, 1, 2)
	if failing != wantFailing || stopped != wantStopped {
		t.Fatalf("got %q and %q; want %q and %q", failing, stopped, wantFailing, wantStopped)
	}
}

func diagnosticEngine(t *testing.T, now func() time.Time, execute bool) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	if execute {
		if _, err := engine.StartPlan(ctx, "agent", "", "default", "I1"); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.ProposePlan(ctx, "agent", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/widgets"}}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.ApprovePlan(ctx, "pat", "", "I1", nil); err != nil {
			t.Fatal(err)
		}
	}
	return engine
}

func TestDispatchChildDiagnosticRealExit(t *testing.T) {
	reporter := diagnosticReporter(t, nil)
	for _, test := range []struct {
		name, script string
		stop         bool
	}{
		{name: "nonzero exit", script: `echo boom >&2; exit 3`},
		{name: "signal", script: `echo boom >&2; kill -TERM $$`},
		{name: "cancelled", script: `trap 'exit 3' TERM; echo boom >&2; : > "$1"; while :; do sleep 1; done`, stop: true},
		{name: "missing branch", script: `echo boom >&2`},
		{name: "refused branch", script: `echo boom >&2; printf '%s\n' example-secret > "$METRONOME_BRANCH_FILE"`},
		{name: "start failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			engine := diagnosticEngine(t, time.Now, true)
			local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
				out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay, envSecrets: []string{"example-secret"}}
			claim, err := local.claimWork(ctx, "execute", "example", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(t.TempDir(), "ready")
			argv := []string{"sh", "-c", test.script, "sh", ready}
			if test.script == "" {
				argv = []string{filepath.Join(t.TempDir(), "missing")}
			}
			options := runOptions{stage: "execute", runner: "example", every: time.Hour, args: argv}
			var result finishedRun
			if test.stop {
				done := make(chan finishedRun, 1)
				go func() { done <- local.dispatchChild(ctx, claim, options) }()
				// A child that dies before it is ready must fail with its status, not at the deadline.
				readyCtx, stopReady := context.WithCancel(ctx)
				readyErr := make(chan error, 1)
				go func() { readyErr <- waitDiagnosticFile(readyCtx, ready) }()
				select {
				case err := <-readyErr:
					stopReady()
					cancel()
					result = <-done
					if err != nil {
						t.Fatalf("child never became ready: %v (%s)", err, describeFinished(result))
					}
				case result = <-done:
					stopReady()
					<-readyErr
					t.Fatalf("child exited before it was ready to be cancelled: %s", describeFinished(result))
				}
			} else {
				result = local.dispatchChild(ctx, claim, options)
			}
			if test.name == "nonzero exit" {
				failing, _ := failureMessages(reporter, local.redact, result, 1, 2)
				if result.stderr != "boom" || failing != "run R1 failed (released, command exited 3: boom); 1/2 consecutive failures" {
					t.Fatal(result, failing)
				}
			} else {
				if result.stderr != "" {
					t.Fatal(result)
				}
				assertBaselineFailure(t, reporter, local.redact, result)
			}
		})
	}
}

type diagnosticTransport func(*http.Request) (*http.Response, error)

func (transport diagnosticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestDispatchChildDiagnosticRemoteClosure(t *testing.T) {
	reporter := diagnosticReporter(t, nil)
	for _, test := range []struct {
		name, reason        string
		expire, retain      bool
		refuseRenewal       bool
		every, clockAdvance time.Duration
	}{
		{name: "drop note conflict", reason: flow.CloseReleased, retain: true, every: time.Hour},
		{name: "expiry note conflict", reason: flow.CloseLeaseExpired, retain: true, expire: true, refuseRenewal: true, every: 20 * time.Millisecond, clockAdvance: time.Second},
		{name: "renewal expiry", reason: flow.CloseLeaseExpired, expire: true, refuseRenewal: true, every: 20 * time.Millisecond, clockAdvance: closeLeaseGrace + time.Second},
		{name: "renewal sees drop", reason: flow.CloseReleased, every: 20 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := time.Now()
			var serviceOffset, runnerOffset atomic.Int64
			now := func() time.Time { return start.Add(time.Duration(runnerOffset.Load())) }
			engine := diagnosticEngine(t, func() time.Time { return start.Add(time.Duration(serviceOffset.Load())) }, false)
			httpClient := api.LocalHTTP(api.Handler(engine))
			original := httpClient.Transport
			type noteAttempt struct {
				text   string
				status int
			}
			var attempts []noteAttempt
			refused := make(chan struct{})
			var renewal sync.Once
			httpClient.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/heartbeat") {
					return original.RoundTrip(req)
				}
				data, err := io.ReadAll(req.Body)
				_ = req.Body.Close()
				if err != nil {
					return nil, err
				}
				var report api.ReportRequest
				if err := json.Unmarshal(data, &report); err != nil {
					return nil, err
				}
				if report.Note == "" && test.refuseRenewal {
					renewal.Do(func() { close(refused) })
					return nil, errors.New("renewal unavailable")
				}
				req.Body = io.NopCloser(strings.NewReader(string(data)))
				resp, err := original.RoundTrip(req)
				if report.Note != "" && err == nil {
					attempts = append(attempts, noteAttempt{report.Note, resp.StatusCode})
				}
				return resp, err
			})
			var stderr strings.Builder
			local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: httpClient},
				out: io.Discard, errOut: &stderr, now: now, wait: waitDelay}
			claim, err := local.claimWork(ctx, "plan", "example", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name+".tmp"), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(dir, name+".tmp"), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			ready := "identity"
			if test.retain {
				write("state-1", "running")
			} else {
				write("trap", "")
				ready = "ready"
			}
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
			argv := remoteDiagnosticCommand(t, "T1", []string{os.Args[0], "remote-status", dir})
			options := runOptions{stage: "plan", runner: "example", every: test.every, poll: 10 * time.Millisecond, remote: true, args: argv}
			done := make(chan struct{})
			var result finishedRun
			go func() {
				defer close(done)
				result = local.dispatchChild(ctx, claim, options)
			}()
			defer func() { cancel(); <-done }()
			if err := waitDiagnosticFile(ctx, filepath.Join(dir, ready)); err != nil {
				t.Fatal(err)
			}
			if test.refuseRenewal {
				select {
				case <-refused:
				case <-ctx.Done():
					t.Fatal("no refused renewal")
				}
			}
			if test.expire {
				serviceOffset.Store(int64(flow.DefaultConfig().Lease + test.clockAdvance))
				if _, err := engine.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				runnerOffset.Store(serviceOffset.Load())
			} else if err := local.client.Post(ctx, "/v1/runs/R1/release", "", struct{}{}, nil); err != nil {
				t.Fatal(err)
			}
			if test.retain {
				write("state", "failed X")
			}
			<-done
			if ctx.Err() != nil || result.reason != test.reason || !result.closed {
				t.Fatal(ctx.Err(), result, stderr.String())
			}
			if test.expire && (result.err != exitStatus(1) || !strings.Contains(stderr.String(), "lease expired on R1")) || !test.expire && result.err != nil {
				t.Fatal(result, stderr.String())
			}
			if test.retain {
				want := noteAttempt{"remote task T1 failed: X", http.StatusConflict}
				if len(attempts) != 1 || attempts[0] != want {
					t.Fatalf("note attempts: %+v; want %+v", attempts, want)
				}
				failing, _ := failureMessages(reporter, local.redact, result, 1, 2)
				if want := "run R1 failed (" + test.reason + ", remote task failed: X); 1/2 consecutive failures"; failing != want {
					t.Fatalf("got %q, want %q", failing, want)
				}
			} else {
				if len(attempts) != 0 || result.remoteState != "" || result.remoteReason != "" {
					t.Fatal(attempts, result)
				}
				if _, err := os.Stat(filepath.Join(dir, "signal")); err != nil {
					t.Fatal("status child did not receive termination:", err)
				}
				if !test.expire && !strings.Contains(stderr.String(), "stopped renewing") {
					t.Fatal(stderr.String())
				}
				assertBaselineFailure(t, reporter, local.redact, result)
			}
			var events []flow.Event
			if err := local.client.Get(ctx, "/v1/events", &events); err != nil {
				t.Fatal(err)
			}
			if notes := diagnosticHeartbeatNotes(t, events); len(notes) != 0 {
				t.Fatal("unexpected notes:", notes)
			}
		})
	}
}
