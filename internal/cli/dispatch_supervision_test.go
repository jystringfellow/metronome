package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestIntakeSummary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		types []string
		want  string
	}{
		{nil, "found nothing new"},
		{[]string{flow.EvItemAdded}, "added 1 item"},
		{[]string{flow.EvItemRestored, flow.EvItemUpdated, flow.EvItemUnlisted, flow.EvItemAdded, flow.EvItemAdded}, "added 2 items, updated 1, unlisted 1, restored 1"},
		{[]string{flow.EvItemShelved}, "shelved 1"},
	} {
		var result flow.Result
		for _, typ := range tt.types {
			result.Events = append(result.Events, flow.Event{Type: typ})
		}
		if got := intakeSummary(result); got != tt.want {
			t.Errorf("%v: got %q; want %q", tt.types, got, tt.want)
		}
	}
}

func TestDispatchSupervisionStopsUntilShutdown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		local := app{client: &api.Client{BaseURL: "http://example.com", HTTP: api.LocalHTTP(api.Handler(engine))}, out: &log, errOut: &log, now: time.Now, wait: waitDelay, random: func() float64 { return 0 }}
		dispatcher := instance.DefaultDispatcher()
		dispatcher.Name, dispatcher.Runner, dispatcher.Actor, dispatcher.Stage = "plans", "planner", "pat", "plan"
		dispatcher.Command = []string{filepath.Join(t.TempDir(), "missing")}
		dispatcher.MaxFailures = 1
		loops := local.instanceLoops(instance.Config{Workstreams: []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{dispatcher}}}})
		health := supervise.NewHealth(time.Now, nil)
		done := make(chan struct{})
		go func() {
			supervise.Run(ctx, loops, supervise.Options{Health: health, Out: &log, Err: &log})
			close(done)
		}()
		synctest.Wait()
		if !strings.Contains(log.String(), "stopped dispatching for runner planner") {
			t.Fatal(log.String())
		}
		if got := health.Snapshot().Loops[0]; got.State != "stopped" || got.Running || got.Failures != 1 ||
			!strings.Contains(got.LastError, "after 1 consecutive failed runs") {
			t.Fatal(got)
		}
		select {
		case <-done:
			t.Fatal("supervisor would restart the stopped dispatcher")
		default:
		}
		cancel()
		<-done
	})
}

func TestDispatchSupervisionDiagnostics(t *testing.T) {
	t.Parallel()
	const localBaseline = "released, command exited 3"
	const remoteBaseline = "released, command exited 1"
	const clean = "open config.yaml: no such file"
	const secret = "example-secret-value"
	for _, test := range []struct {
		name, script, status, ref, detail, note string
		remote, stored, stop                    bool
	}{
		{name: "local", script: `echo first >&2; echo "open config.yaml: no such file" >&2; exit 3`, detail: localBaseline + ": " + clean, stop: true},
		{name: "loop redaction", script: `echo 'push to acme/widgets refused' >&2; exit 3`, detail: localBaseline, stored: true},
		{name: "env redaction", script: `echo first >&2; echo 'example-secret-value' >&2; exit 3`, detail: localBaseline},
		{name: "no stderr", script: `exit 3`, detail: localBaseline},
		{name: "failed", remote: true, status: `echo 'failed HTTP 403 from platform'`, detail: "released, remote task failed: HTTP 403 from platform", note: "remote task T1 failed: HTTP 403 from platform"},
		{name: "cancelled", remote: true, status: `echo 'cancelled REASON'`, detail: "released, remote task cancelled: REASON", note: "remote task T1 cancelled: REASON"},
		{name: "long reference", remote: true, ref: strings.Repeat("t", 256), status: `echo 'failed HTTP 403 from platform'`, detail: "released, remote task failed: HTTP 403 from platform", note: "remote task " + strings.Repeat("t", 256) + " failed: HTTP 403 from platform"},
		{name: "remote env redaction", remote: true, status: `echo 'failed denied example-secret-value'`, detail: remoteBaseline, note: "remote task T1 failed: denied [redacted]"},
		{name: "submit stderr", remote: true, script: `echo 'HTTP 403 from platform API' >&2; exit 4`, detail: "released, command exited 4: HTTP 403 from platform API"},
		{name: "status stderr on failure", remote: true, status: `echo 'ignored status stderr' >&2; echo 'failed X'`, detail: "released, remote task failed: X", note: "remote task T1 failed: X"},
		{name: "status stderr after five errors", remote: true, status: `echo 'ignored status stderr' >&2; exit 3`, detail: remoteBaseline, note: "remote task T1 status command failed 5 times: exit status 3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			engine := diagnosticEngine(t, time.Now, false)
			var log bytes.Buffer
			backoff, proceed := make(chan struct{}), make(chan struct{})
			const poll = 10 * time.Millisecond
			local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
				out: &log, errOut: &log, now: time.Now, random: func() float64 { return 0 }, envSecrets: []string{secret},
				wait: func(ctx context.Context, delay time.Duration) error {
					if test.remote && delay == poll {
						return waitDelay(ctx, delay)
					}
					close(backoff)
					select {
					case <-proceed:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
			dispatcher := instance.DefaultDispatcher()
			dispatcher.Name, dispatcher.Runner, dispatcher.Actor, dispatcher.Stage = "plans", "planner", "pat", "plan"
			dispatcher.MaxFailures, dispatcher.Remote, dispatcher.Poll = 2, test.remote, poll.String()
			dispatcher.Command = []string{"sh", "-c", test.script}
			if test.status != "" {
				ref := test.ref
				if ref == "" {
					ref = "T1"
				}
				dispatcher.Command = remoteDiagnosticCommand(t, ref, []string{"sh", "-c", test.status})
			}
			loops := local.instanceLoops(instance.Config{Workstreams: []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{dispatcher}}}})
			if test.stored {
				loops[0].Redact = local.loopRedactor(dispatcher.Command, map[string]string{"repo": "acme/widgets"})
			}
			health := supervise.NewHealth(time.Now, local.redact)
			done := make(chan struct{})
			go func() {
				defer close(done)
				supervise.Run(ctx, loops, supervise.Options{Health: health, Out: &log, Err: &log})
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-backoff:
			case <-ctx.Done():
				t.Fatal("dispatcher did not back off")
			}
			want := fmt.Sprintf("run R1 failed (%s); 1/2 consecutive failures", test.detail)
			if got := health.Snapshot().Loops[0]; got.State != "failing" || got.Failures != 1 || got.LastError != want {
				t.Fatalf("got %+v, want %q", got, want)
			}
			if test.stop {
				close(proceed)
				for health.Snapshot().Loops[0].State != "stopped" {
					if err := waitDelay(ctx, time.Millisecond); err != nil {
						t.Fatal("dispatcher did not stop")
					}
				}
				if got := health.Snapshot().Loops[0]; got.Failures != 2 || !strings.Contains(got.LastError, "last: R2 ("+test.detail+"); fix the command and restart") {
					t.Fatal(got)
				}
			}
			cancel()
			<-done
			if test.stop {
				for _, line := range []string{"R1: first\n", "R1: " + clean + "\n", "metronome dispatch: run R1 failed (" + localBaseline + "); 1/2 consecutive failures\n",
					"metronome dispatch: stopped dispatching for runner planner (plan) after 2 consecutive failed runs; last: R2 (" + localBaseline + "); fix the command and start dispatch again\n"} {
					if !strings.Contains(log.String(), line) {
						t.Errorf("missing log line %q:\n%s", line, log.String())
					}
				}
			}
			var events []flow.Event
			if err := local.client.Get(t.Context(), "/v1/events", &events); err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if strings.Contains(string(event.Data), "no such file") || strings.Contains(string(event.Data), "ignored status stderr") || strings.Contains(string(event.Data), "platform API") {
					t.Fatalf("stderr in event: %+v", event)
				}
			}
			notes := diagnosticHeartbeatNotes(t, events)
			if test.note == "" && len(notes) != 0 || test.note != "" && (len(notes) != 1 || notes[0] != test.note) {
				t.Fatalf("got notes %q, want %q", notes, test.note)
			}
		})
	}
}

func remoteDiagnosticCommand(t *testing.T, ref string, status []string) []string {
	t.Helper()
	data, err := json.Marshal(remoteTask{Task: ref, Status: status})
	if err != nil {
		t.Fatal(err)
	}
	return []string{"printf", "%s\n", string(data)}
}

func diagnosticHeartbeatNotes(t *testing.T, events []flow.Event) []string {
	t.Helper()
	var notes []string
	for _, event := range events {
		if event.Type != flow.EvHeartbeat {
			continue
		}
		var req api.ReportRequest
		if err := json.Unmarshal(event.Data, &req); err != nil {
			t.Fatal(err)
		}
		if req.Note != "" {
			notes = append(notes, req.Note)
		}
	}
	return notes
}

func waitDiagnosticFile(ctx context.Context, path string) error {
	for {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return err
		}
		if err := waitDelay(ctx, time.Millisecond); err != nil {
			return err
		}
	}
}
