package supervise

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSuperviseBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out, errOut bytes.Buffer
	var delays []time.Duration
	now := time.Unix(0, 0)
	round := 0
	Run(ctx, []Loop{{Name: "intake example", Every: 5 * time.Second, Round: func(context.Context) error {
		round++
		now = now.Add(time.Second)
		if round == 1 {
			panic("example panic")
		}
		if round == 5 {
			return nil
		}
		return errors.New("example failure")
	}}}, Options{Out: &out, Err: &errOut, Now: func() time.Time { return now }, Wait: func(ctx context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		if len(delays) == 6 {
			cancel()
		}
		return ctx.Err()
	}})
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 4 * time.Second, time.Second}
	if !slices.Equal(delays, want) {
		t.Fatal(delays)
	}
	if !strings.Contains(out.String(), "round 5 ok in 1s") || !strings.Contains(errOut.String(), "round 1 failed in 1s: panic: example panic; retrying in 1s") || strings.Count(errOut.String(), "failed") != 5 {
		t.Fatal(out.String(), errOut.String())
	}
}

func TestSuperviseScheduledRetry(t *testing.T) {
	const every = time.Hour
	now := time.Unix(0, 0).UTC()
	clock := func() time.Time { return now }
	health := NewHealth(clock, nil)
	failure := errors.New("example failure")
	var errOut bytes.Buffer
	var delays []time.Duration
	var start time.Time
	round := 0
	Run(t.Context(), []Loop{{Name: "manager example", Every: every, RetryOnSchedule: true, Redact: func(message string) string {
		return strings.ReplaceAll(message, failure.Error(), "[redacted]")
	}, Round: func(ctx context.Context) error {
		round++
		start = now
		now = now.Add(time.Second)
		switch round {
		case 3:
			return nil
		case 5:
			ReporterFrom(ctx).Stopped(failure)
		}
		return failure
	}}}, Options{Health: health, Err: &errOut, Now: clock, Wait: func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		if got := health.Snapshot().Loops[0].NextRunAt; got != start.Add(every) {
			t.Errorf("round %d next run = %v, want %v", round, got, start.Add(every))
		}
		if round >= 5 {
			return errors.New("unexpected wait after stop")
		}
		now = now.Add(delay)
		return nil
	}})
	delay := every - time.Second
	if want := []time.Duration{delay, delay, delay, delay}; !slices.Equal(delays, want) || round != 5 {
		t.Fatalf("ran %d rounds with delays %v, want 5 rounds with delays %v", round, delays, want)
	}
	if logs := errOut.String(); strings.Contains(logs, failure.Error()) ||
		strings.Count(logs, "[redacted]; retrying in 59m59s") != 3 ||
		!strings.Contains(logs, "round 5 failed in 1s: [redacted]; stopped\n") {
		t.Fatal(logs)
	}
	if got := health.Snapshot().Loops[0]; got.State != "stopped" || got.LastError != "[redacted]" {
		t.Fatalf("unexpected stopped health: %+v", got)
	}
}

func TestLoopHealthTransitions(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Date(2026, 11, 30, 9, 14, 0, 0, time.FixedZone("example", 3600))
	clock := func() time.Time { return now }
	health := NewHealth(clock, func(s string) string { return strings.ReplaceAll(s, "custom-secret", "[redacted]") })
	loop := Loop{Name: "intake example", Kind: "intake", Workstream: "example", Every: 10 * time.Second}
	health.Register([]Loop{loop})
	first := health.Snapshot()
	first.Loops[0].Name = "changed"
	if got := health.Snapshot(); len(got.Loops) != 1 || got.Loops[0].Name != loop.Name || got.Loops[0].State != "never_run" ||
		got.Loops[0].Running || !got.Loops[0].LastRunAt.IsZero() || got.Since != now.UTC() {
		t.Fatal(got)
	}
	round := 0
	var firstFailure time.Time
	loop.Round = func(ctx context.Context) error {
		round++
		status := health.Snapshot().Loops[0]
		if !status.Running || !status.NextRunAt.IsZero() || round == 1 && status.State != "never_run" {
			t.Errorf("round %d start: %+v", round, status)
		}
		now = now.Add(time.Second)
		switch round {
		case 1:
			firstFailure = now.UTC()
			panic("custom-secret\nghs_" + strings.Repeat("x", 24) + " mrt_R1_" + strings.Repeat("y", 43) + " " + strings.Repeat("界", 400))
		case 2:
			return errors.New("command exited 1")
		case 3:
			ReporterFrom(ctx).Summarize("added 2 items")
			return nil
		default:
			cancel()
			return ctx.Err()
		}
	}
	Run(ctx, []Loop{loop}, Options{Health: health, Now: clock, Wait: func(_ context.Context, delay time.Duration) error {
		got := health.Snapshot().Loops[0]
		if got.Running || got.LastRunAt != now.UTC() || got.NextRunAt != now.Add(delay).UTC() {
			t.Errorf("round %d finish: %+v", round, got)
		}
		switch round {
		case 1:
			if got.State != "failing" || got.Failures != 1 || got.FailingSince != firstFailure || got.LastErrorAt != firstFailure ||
				!strings.HasPrefix(got.LastError, "panic: [redacted] [redacted] [redacted] ") ||
				!strings.HasSuffix(got.LastError, "…") || utf8.RuneCountInString(got.LastError) != 301 || delay != time.Second {
				t.Error(got)
			}
		case 2:
			if got.State != "failing" || got.Failures != 2 || got.FailingSince != firstFailure || delay != 2*time.Second {
				t.Error(got)
			}
		case 3:
			if got.State != "healthy" || got.Failures != 0 || !got.FailingSince.IsZero() || got.LastSuccessAt != now.UTC() ||
				got.Summary != "added 2 items" || got.LastError != "command exited 1" || delay != 9*time.Second {
				t.Error(got)
			}
		}
		now = now.Add(delay)
		return nil
	}})
	if got := health.Snapshot().Loops[0]; round != 4 || got.Running || got.State != "healthy" || got.LastRunAt != got.LastSuccessAt {
		t.Fatal(round, got)
	}
}

func TestLoopHealthReporter(t *testing.T) {
	r := ReporterFrom(context.Background())
	if r != nil {
		t.Fatal("unexpected reporter outside supervision")
	}
	r.Summarize("ignored")
	r.Succeeded("ignored")
	r.Failed(errors.New("ignored"))
	r.Ran("ignored")
	r.Stopped(errors.New("ignored"))
	now := time.Now()
	clock := func() time.Time { return now }
	health := NewHealth(clock, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	Run(ctx, []Loop{{Name: "dispatch example/planner", Round: func(ctx context.Context) error {
		r := ReporterFrom(ctx)
		r.Succeeded("no work to claim")
		now = now.Add(time.Second)
		r.Failed(errors.New("example run failed"))
		now = now.Add(time.Second)
		r.Ran("no work to claim")
		if got := health.Snapshot().Loops[0]; got.State != "failing" || got.Failures != 1 || got.LastRunAt != now.UTC() ||
			got.LastErrorAt != now.Add(-time.Second).UTC() || got.LastSuccessAt != now.Add(-2*time.Second).UTC() {
			t.Error(got)
		}
		r.Stopped(errors.New("failure limit reached"))
		r.Succeeded("another child drained")
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}}}, Options{Health: health, Now: clock})
	if got := health.Snapshot().Loops[0]; got.State != "stopped" || got.LastError != "failure limit reached" ||
		got.StoppedAt != now.UTC() || got.Running || !got.NextRunAt.IsZero() {
		t.Fatal(got)
	}
}

func TestSuperviseIndependentCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	failed := make(chan struct{})
	healthy := make(chan struct{})
	var out, errOut bytes.Buffer
	Run(ctx, []Loop{
		{Name: "bad", Every: time.Hour, Round: func(ctx context.Context) error { close(failed); return errors.New("failure") }},
		{Name: "good", Every: time.Hour, Round: func(ctx context.Context) error { <-failed; close(healthy); <-ctx.Done(); return ctx.Err() }},
	}, Options{Out: &out, Err: &errOut, Wait: func(ctx context.Context, _ time.Duration) error { <-healthy; cancel(); return ctx.Err() }})
	if !strings.Contains(errOut.String(), "bad: round 1 failed") || strings.Contains(errOut.String(), "good:") {
		t.Fatal(errOut.String())
	}
}

func TestSuperviseStopCause(t *testing.T) {
	parent, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	supervisor := New(parent, Options{})
	for _, test := range []struct {
		name  string
		cause error
	}{
		{"loop", ErrLoopStopped},
		{"service", errors.New("service ended")},
	} {
		observed := make(chan error, 1)
		started := make(chan struct{})
		supervisor.Start(Loop{Name: test.name, Round: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			observed <- context.Cause(ctx)
			return ctx.Err()
		}})
		<-started
		if test.name == "service" {
			cancel(test.cause)
		}
		supervisor.Stop(test.name)
		if got := <-observed; got != test.cause {
			t.Fatalf("%s cause = %v, want %v", test.name, got, test.cause)
		}
	}
}

func TestSuperviseStopAfterParentDonePreservesCause(t *testing.T) {
	const count = 32
	parent, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	supervisor := New(parent, Options{})
	started := make(chan struct{}, count)
	observed := make(chan error, count)
	var stoppers sync.WaitGroup
	for index := range count {
		name := "loop-" + strconv.Itoa(index)
		supervisor.Start(Loop{Name: name, Round: func(ctx context.Context) error {
			started <- struct{}{}
			<-ctx.Done()
			observed <- context.Cause(ctx)
			return ctx.Err()
		}})
		stoppers.Go(func() {
			<-parent.Done()
			supervisor.Stop(name)
		})
	}
	for range count {
		<-started
	}
	cause := errors.New("service ended")
	cancel(cause)
	stoppers.Wait()
	for range count {
		if got := <-observed; got != cause {
			t.Errorf("loop cause = %v, want %v", got, cause)
		}
	}
}
