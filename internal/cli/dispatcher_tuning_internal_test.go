package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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

func TestDispatcherTuningWakesBackoffAndUpdatesFailureLimit(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	spec := flow.DefaultDispatcherSpec()
	spec.Idle, spec.MaxIdle, spec.MaxFailures, spec.Every = "1h", "2h", 2, "1h"
	tuning := newDispatcherTuning(spec)
	var waits []time.Duration
	wait := func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		if len(waits) == 1 {
			updated := spec
			updated.Idle, updated.MaxIdle, updated.MaxFailures = "10s", "20s", 4
			tuning.update(updated)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	local, mints := dispatchAppFixture(t, "")
	local.group, local.now, local.wait, local.random = true, time.Now, wait, func() float64 { return 0 }
	local.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
	invocations := filepath.Join(t.TempDir(), "token-invocations")
	spec.Runner = "builder"
	config := instance.NewDispatcher(spec, instance.RegisteredCommand{
		GitHubToken: &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}},
		Command: []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"
 printf '%s\n' "$METRONOME_RUN_ID" >> "$1"; exit 1`, "sh", invocations},
	})
	options := dispatcherOptions(config, "default")
	options.tuning = tuning
	err := local.dispatchRuns(ctx, config, options, nil, nil)
	if !errors.Is(err, errDispatchStopped) || ctx.Err() != nil {
		t.Fatalf("dispatcher did not stop at the tuned failure limit: %v, %v", err, ctx.Err())
	}
	if want := []time.Duration{30 * time.Minute, 5 * time.Second, 5 * time.Second}; !slices.Equal(waits, want) {
		t.Fatalf("backoff = %v, want %v", waits, want)
	}
	raw, readErr := os.ReadFile(invocations)
	if readErr != nil || mints.Load() != 4 || !slices.Equal(strings.Fields(string(raw)), []string{"R1", "R2", "R3", "R4"}) {
		t.Fatalf("tuning lost token policy for subsequent children: mints=%d, invocations=%q, err=%v", mints.Load(), raw, readErr)
	}
	engine.View(func(s *flow.State) {
		if len(s.Runs) != 4 {
			t.Fatalf("attempts = %d, want tuned limit 4", len(s.Runs))
		}
		for _, run := range s.Runs {
			if !run.Closed || run.ClosedReason != flow.CloseReleased {
				t.Fatalf("failed attempt not closed: %+v", run)
			}
		}
	})
}

func TestDispatcherTuningUpdatesIdleBackoffCap(t *testing.T) {
	engine := diagnosticEngine(t, time.Now, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	spec := flow.DefaultDispatcherSpec()
	spec.Idle, spec.MaxIdle = "1h", "2h"
	tuning := newDispatcherTuning(spec)
	var waits []time.Duration
	wait := func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		if len(waits) == 1 {
			updated := spec
			updated.Idle, updated.MaxIdle = "10s", "20s"
			tuning.update(updated)
			<-ctx.Done()
			return ctx.Err()
		}
		if len(waits) == 4 {
			cancel()
		}
		return nil
	}
	local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
		out: io.Discard, errOut: io.Discard, now: time.Now, wait: wait, random: func() float64 { return 0 }}
	if err := local.dispatchRuns(ctx, instance.Dispatcher{Concurrency: 1, MaxFailures: 3, Idle: "1h", MaxIdle: "2h"},
		runOptions{stage: "execute", runner: "builder", tuning: tuning}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{30 * time.Minute, 5 * time.Second, 10 * time.Second, 10 * time.Second}; !slices.Equal(waits, want) {
		t.Fatalf("idle backoff = %v, want %v", waits, want)
	}
}

type tuningLoopPolicy struct{}

func (tuningLoopPolicy) ValidateLoop(_, _, _, _ string, _ map[string]string) error { return nil }

func tuningEngine(t *testing.T, count int) *flow.Engine {
	t.Helper()
	cfg := flow.DefaultConfig()
	cfg.Loops = tuningLoopPolicy{}
	cfg.Limits.Execute = count
	cfg.Limits.Review = count
	engine, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(engine.SeedOwners(t.Context(), "pat", map[string][]string{"default": {"pat"}}))
	must(engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	must(engine.StartPlan(t.Context(), "planner", "", "default", "I1"))
	var slices []flow.SliceSpec
	for i := 0; i < count; i++ {
		slices = append(slices, flow.SliceSpec{Title: fmt.Sprintf("Example %d", i), Repo: "acme/app"})
	}
	must(engine.ProposePlan(t.Context(), "planner", "", "I1", slices, ""))
	must(engine.ApprovePlan(t.Context(), "pat", "", "I1", nil))
	return engine
}

func TestPendingRemoteSubmitNeverStartedConfirmsNoLaunch(t *testing.T) {
	engine := tuningEngine(t, 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "builder", true
	added, err := engine.AddDispatcher(t.Context(), "pat", "", "default", spec)
	if err != nil {
		t.Fatal(err)
	}
	ctx := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq})
	local := app{group: true, client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
		out: io.Discard, errOut: io.Discard, now: time.Now, wait: waitDelay}
	claim, err := local.claimWork(ctx, "execute", "builder", "", "default", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SetDispatcher(t.Context(), "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}); err != nil {
		t.Fatal(err)
	}
	_, err = local.runClaim(ctx, claim, runOptions{stage: "execute", runner: "builder", remote: true, poll: time.Second, every: time.Hour,
		args: []string{filepath.Join(t.TempDir(), "missing-executable")}})
	if err == nil {
		t.Fatal("missing executable started")
	}
	engine.View(func(s *flow.State) {
		if run := s.Runs[claim.Claim.RunID]; !run.Closed || run.ClosedReason != flow.CloseReleased {
			t.Fatalf("failed launch did not close: %+v", run)
		}
		for _, flag := range s.Flags {
			if flag.UnconfirmedRemote != nil {
				t.Fatal("a command that never started raised a termination hold")
			}
		}
		if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending != nil || d.Runner != "next" {
			t.Fatalf("failed launch did not drain pending: %+v", d)
		}
	})
	confirmed := false
	for _, ev := range engine.EventsAfter(0, 1000) {
		if ev.Type == flow.EvRunClosed {
			confirmed = strings.Contains(string(ev.Data), `"remote_terminated":true`)
		}
	}
	if !confirmed {
		t.Fatal("missing trusted no-launch evidence")
	}
}

func TestDispatcherAdoptsMoreThanCompletionBufferWithoutSubmitting(t *testing.T) {
	const count = 65
	engine := tuningEngine(t, count)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}
	ctx = flow.WithDispatcher(ctx, ref)
	status := []string{"sh", "-ec", `printf '%s\n' example/finished > "$METRONOME_BRANCH_FILE"; echo succeeded`}
	for i := 1; i <= count; i++ {
		result, err := engine.Claim(ctx, "pat", "", "builder", "default", fmt.Sprintf("I1.%d", i))
		if err != nil {
			t.Fatal(err)
		}
		claim, _ := flow.ClaimFrom(result)
		if _, err := engine.RecordRemoteTask(ctx, "pat", "", claim.RunID, fmt.Sprintf("T%d", i), status); err != nil {
			t.Fatal(err)
		}
	}
	signals := make(chan os.Signal, 1)
	signals <- os.Interrupt
	var completions atomic.Int32
	log := remoteTestWriter(func(data []byte) (int, error) {
		if strings.Contains(string(data), "metronome dispatch: run ") && strings.Contains(string(data), " submitted") {
			completions.Add(1)
		}
		return len(data), nil
	})
	local := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))},
		out: io.Discard, errOut: log, now: time.Now, wait: waitDelay, random: func() float64 { return 0 }}
	config := instance.Dispatcher{Concurrency: 1, MaxFailures: 1, Idle: "1ms", MaxIdle: "1ms", Remote: true, Stage: "execute"}
	if err := local.dispatchRuns(ctx, config, runOptions{stage: "execute", runner: "builder", remote: true, poll: time.Millisecond, every: time.Hour,
		args: []string{filepath.Join(t.TempDir(), "submit-must-not-start")}}, signals, nil); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil || completions.Load() != count {
		t.Fatalf("adoption did not finish: %v, completions=%d", ctx.Err(), completions.Load())
	}
	engine.View(func(s *flow.State) {
		if len(s.Runs) != count {
			t.Fatalf("recovery claimed new work: %d runs", len(s.Runs))
		}
		for _, run := range s.Runs {
			if !run.Closed || run.ClosedReason != flow.CloseSubmitted {
				t.Fatalf("adopted run did not complete: %+v", run)
			}
		}
	})
}
