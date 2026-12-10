package store

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

// knownEvent is an event whose type a standby's compatibility check accepts.
func knownEvent(id string) flow.Event {
	e := sampleEvent(id)
	e.Type = flow.EvSkillFetchFailed
	return e
}

func requirePostgres(t *testing.T) {
	t.Helper()
	if os.Getenv("METRONOME_TEST_POSTGRES_URL") == "" {
		t.Skip("METRONOME_TEST_POSTGRES_URL is not set; skipping the PostgreSQL run")
	}
}

type observedWriter struct {
	mu   sync.Mutex
	seen []string
}

func (o *observedWriter) set(url string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seen = append(o.seen, url)
}

func (o *observedWriter) last() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.seen) == 0 {
		return "<none>"
	}
	return o.seen[len(o.seen)-1]
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPostgresStandbyReadsAdvertisedWriter(t *testing.T) {
	requirePostgres(t)
	dsn := pgtest.URL(t)
	const writerURL = "http://10.1.2.3:7340"
	writer, err := OpenPostgresWriter(WithAdvertiseURL(t.Context(), writerURL), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	observed := &observedWriter{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ctx = WithStandbyObserver(ctx, observed.set, nil)
	type result struct {
		s   *Postgres
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := OpenPostgresStandby(ctx, dsn, true, nil, nil)
		done <- result{s, err}
	}()
	waitFor(t, "advertised writer", func() bool { return observed.last() == writerURL })
	select {
	case r := <-done:
		t.Fatalf("standby returned while the writer held the lock: %v", r.err)
	default:
	}
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()
	if observed.last() != "" {
		t.Fatalf("writer still reported after takeover: %q", observed.last())
	}
	// The successor does not advertise unless asked, so a later standby sees no writer.
	if _, err := r.s.Append(t.Context(), []flow.Event{sampleEvent("after-takeover")}); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStandbyCheapWait(t *testing.T) {
	requirePostgres(t)
	oldFast, oldSlow := standbyPollFast, standbyPollSlow
	standbyPollFast, standbyPollSlow = 10*time.Millisecond, 10*time.Millisecond
	defer func() { standbyPollFast, standbyPollSlow = oldFast, oldSlow }()
	dsn := pgtest.URL(t)
	writer, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	appendMedian := func(n int, tag string) time.Duration {
		var samples []time.Duration
		for i := range n {
			start := time.Now()
			if _, err := writer.Append(t.Context(), []flow.Event{knownEvent(fmt.Sprintf("%s-%d", tag, i))}); err != nil {
				t.Fatal(err)
			}
			samples = append(samples, time.Since(start))
		}
		slices.Sort(samples)
		return samples[len(samples)/2]
	}
	appendMedian(20, "warm")
	alone := appendMedian(200, "alone")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts, checks := StandbyAttempts(), standbyFullChecks.Load()
	var waiting sync.WaitGroup
	waiting.Add(1)
	polls := 0
	var pollMu sync.Mutex
	go func() {
		defer waiting.Done()
		_, err := OpenPostgresStandby(ctx, dsn, true, func() { pollMu.Lock(); polls++; pollMu.Unlock() }, nil)
		t.Log("standby ended:", err)
	}()
	waitFor(t, "standby polling", func() bool { pollMu.Lock(); defer pollMu.Unlock(); return polls >= 50 })
	with := appendMedian(200, "with-standby")
	pollMu.Lock()
	total := polls
	pollMu.Unlock()
	cancel()
	waiting.Wait()
	if total < 50 {
		t.Fatalf("standby polled only %d times", total)
	}
	if got := standbyFullChecks.Load() - checks; got != 1 {
		t.Fatalf("standby ran the full events check %d times over %d polls, want once", got, total)
	}
	if got := StandbyAttempts() - attempts; got != 1 {
		t.Fatalf("standby tried the writer lock %d times over %d polls, want once", got, total)
	}
	// Stated bound: with a standby waiting, the median append is within 2x of the
	// median without one, plus 5ms of scheduling noise.
	if limit := 2*alone + 5*time.Millisecond; with > limit {
		t.Fatalf("median append with a waiting standby %s exceeds bound %s (alone %s)", with, limit, alone)
	}
	t.Logf("%d standby polls, one full check; median append alone %s, with standby %s", total, alone, with)
}

func TestPostgresStandbyReconnects(t *testing.T) {
	requirePostgres(t)
	oldMin, oldMax := standbyRetryMin, standbyRetryMax
	standbyRetryMin, standbyRetryMax = 20*time.Millisecond, 100*time.Millisecond
	defer func() { standbyRetryMin, standbyRetryMax = oldMin, oldMax }()
	dsn := pgtest.URL(t)
	writer, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	admin := adminConnection(t, dsn)
	const standbyName = "http://10.9.9.9:7340"
	var mu sync.Mutex
	var retries []error
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithAdvertiseURL(ctx, standbyName)
	ctx = WithStandbyObserver(ctx, nil, func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() })
	type result struct {
		s   *Postgres
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := OpenPostgresStandby(ctx, dsn, true, nil, nil)
		done <- result{s, err}
	}()
	terminate := func() int {
		var n int
		err := admin.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1) t`, advertisedName(standbyName)).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitFor(t, "standby connection", func() bool { return terminate() > 0 })
	waitFor(t, "standby retry", func() bool { mu.Lock(); defer mu.Unlock(); return len(retries) > 0 })
	select {
	case r := <-done:
		t.Fatalf("standby exited after losing its connection: %v", r.err)
	case <-time.After(200 * time.Millisecond):
	}
	// It reconnected and keeps waiting: the writer's release lets it take over.
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("standby after reconnect: %v", r.err)
	}
	defer r.s.Close()
}

func TestAdvertiseURL(t *testing.T) {
	for _, ok := range []string{"http://10.0.0.5:7340", "https://metronome-0.example.com:7340/", "http://[2001:db8::1]:7340"} {
		if err := ValidateAdvertiseURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "10.0.0.5:7340", "ftp://10.0.0.5", "http://", "http://u:p@10.0.0.5:1", "http://10.0.0.5/path", "http://10.0.0.5/?q=1", "http://averyveryveryveryveryveryveryverylonghostname.example.com:7340"} {
		if ValidateAdvertiseURL(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if advertisedURL("mtr-writer=http://10.0.0.5:7340") != "http://10.0.0.5:7340" || advertisedURL("psql") != "" || advertisedURL("mtr-writer=javascript:1") != "" {
		t.Error("advertisedURL parse")
	}
}
