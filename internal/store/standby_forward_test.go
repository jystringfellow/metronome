package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

func TestPostgresStandbyRefusesNewEventTypeWhileWaiting(t *testing.T) {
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
	if _, err := writer.Append(t.Context(), []flow.Event{knownEvent("known")}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var polls atomic.Int64
	done := make(chan error, 1)
	checks := standbyFullChecks.Load()
	go func() {
		s, err := OpenPostgresStandby(ctx, dsn, true, func() { polls.Add(1) }, nil)
		if s != nil {
			s.Close()
		}
		done <- err
	}()
	waitFor(t, "standby polling", func() bool { return polls.Load() >= 3 })
	if _, err := writer.Append(t.Context(), []flow.Event{knownEvent("known-2")}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "standby polling past a known append", func() bool { return polls.Load() >= 6 })
	select {
	case err := <-done:
		t.Fatalf("standby ended after a known event type: %v", err)
	default:
	}
	// A newer writer appends a forward-only type without a schema version change.
	if _, err := writer.Append(t.Context(), []flow.Event{sampleEvent("from-newer-writer")}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "unknown stored event type") {
			t.Fatalf("standby behind a newer writer: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("standby kept waiting behind a writer that appended a type it cannot replay")
	}
	if got := standbyFullChecks.Load() - checks; got != 1 {
		t.Fatalf("standby ran the full events check %d times, want once", got)
	}
}

func TestPostgresStandbyReconnects(t *testing.T) {
	requirePostgres(t)
	oldMin, oldMax := standbyRetryMin, standbyRetryMax
	standbyRetryMin, standbyRetryMax = 20*time.Millisecond, 100*time.Millisecond
	defer func() { standbyRetryMin, standbyRetryMax = oldMin, oldMax }()
	dsn := pgtest.URL(t)
	const writerURL = "http://10.1.2.3:7340"
	writer, err := OpenPostgresWriter(WithAdvertiseURL(t.Context(), writerURL), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	admin := adminConnection(t, dsn)
	const standbyName = "http://10.9.9.9:7340"
	observed := &observedWriter{}
	var mu sync.Mutex
	var retries []error
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithAdvertiseURL(ctx, standbyName)
	ctx = WithStandbyObserver(ctx, observed.set, func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() })
	type result struct {
		s   *Postgres
		err error
	}
	done := make(chan result, 1)
	var waits atomic.Int64
	go func() {
		s, err := OpenPostgresStandby(ctx, dsn, true, func() { waits.Add(1) }, nil)
		done <- result{s, err}
	}()
	terminate := func() int {
		var n int
		err := admin.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1) t`, advertisedName(standbyName, "")).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Kill the session only once setup finished and the standby is polling:
	// a failure during the first connection's setup is not retried by design.
	waitFor(t, "standby waiting", func() bool { return waits.Load() > 0 })
	waitFor(t, "standby connection", func() bool { return terminate() > 0 })
	waitFor(t, "standby retry", func() bool { mu.Lock(); defer mu.Unlock(); return len(retries) > 0 })
	select {
	case r := <-done:
		t.Fatalf("standby exited after losing its connection: %v", r.err)
	case <-time.After(200 * time.Millisecond):
	}
	// Losing its own connection says nothing about the writer, so forwards to it are not abandoned.
	observed.mu.Lock()
	seen := slices.Clone(observed.seen)
	observed.mu.Unlock()
	if !slices.Equal(seen, []string{writerURL}) {
		t.Fatalf("writer reported through the standby's reconnect: %q", seen)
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
	for _, ok := range []string{"http://10.0.0.5:7340", "https://metronome-0.metronome.default.svc:7340/", "http://[fd00::1]:7340",
		"http://127.0.0.1:7340", "http://100.64.1.2:7340", "http://192.168.1.4:7340", "http://172.16.0.9:7340", "http://writer.ns.svc.cluster.local:7340"} {
		if err := ValidateAdvertiseURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "10.0.0.5:7340", "ftp://10.0.0.5", "http://", "http://u:p@10.0.0.5:1", "http://10.0.0.5/path", "http://10.0.0.5/?q=1",
		"http://averyveryveryveryveryveryveryverylonghostname.default.svc:7340",
		"https://metronome-0.example.com:7340/", "http://8.8.8.8:7340", "http://[2001:db8::1]:7340", "http://169.254.169.254:80", "http://169.254.1.1:7340", "http://[fe80::1]:7340", "http://attacker.example:80", "http://evil.svc.example.com:80"} {
		if ValidateAdvertiseURL(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if advertisedURL("mtr-writer=http://10.0.0.5:7340") != "http://10.0.0.5:7340" || advertisedURL("psql") != "" || advertisedURL("mtr-writer=javascript:1") != "" {
		t.Error("advertisedURL parse")
	}
	if advertisedURL("mtr-writer=http://10.0.0.5:7340 billing-api") != "http://10.0.0.5:7340" {
		t.Error("advertisedURL with operator tag")
	}
	// An unauthenticated advertisement naming an off-cluster host is never a forwarding target.
	for _, bogus := range []string{"mtr-writer=https://attacker.example:443", "mtr-writer=http://8.8.8.8:80", "mtr-writer=http://[2001:4860::8888]:80",
		"mtr-writer=http://169.254.169.254:80", "mtr-writer=http://[fe80::1]:80"} {
		if got := advertisedURL(bogus); got != "" {
			t.Errorf("advertisedURL(%q) = %q, want rejected", bogus, got)
		}
	}
}

func TestAdvertisedNameKeepsOperatorTag(t *testing.T) {
	const writer = "http://10.0.0.5:7340"
	if got := advertisedName(writer, ""); got != "mtr-writer=http://10.0.0.5:7340" {
		t.Fatalf("no operator tag: %q", got)
	}
	if got := advertisedName(writer, "billing-api"); got != "mtr-writer=http://10.0.0.5:7340 billing-api" {
		t.Fatalf("operator tag dropped: %q", got)
	}
	long := advertisedName(writer, strings.Repeat("x", 80))
	if len(long) != maxApplicationName || advertisedURL(long) != writer {
		t.Fatalf("long operator tag: %d bytes %q", len(long), long)
	}
	if got := advertisedName(writer, "mtr-writer=http://10.0.0.9:1"); got != "mtr-writer=http://10.0.0.5:7340" {
		t.Fatalf("stale advertisement kept: %q", got)
	}
	// A full-width IPv6 pod IP does not fit after advertisePrefix, so it is published under the compact prefix.
	const wide = "http://[fd12:3456:789a:bcde:f012:3456:789a:bcde]:7340"
	if err := ValidateAdvertiseURL(wide); err != nil {
		t.Fatalf("full-width IPv6 advertise URL rejected: %v", err)
	}
	if got := advertisedName(wide, "billing-api"); !strings.HasPrefix(got, "mtr-w="+wide+" ") || len(got) > maxApplicationName || advertisedURL(got) != wide {
		t.Fatalf("full-width IPv6 advertisement %q", got)
	}
	if got := advertisedName("https://[fd12:3456:789a:bcde:f012:3456:789a:bcde]:65535", ""); len(got) > maxApplicationName || advertisedURL(got) == "" {
		t.Fatalf("longest IPv6 advertisement %q", got)
	}
	if got := advertisedName(writer, "mtr-w=http://10.0.0.9:1"); got != "mtr-writer=http://10.0.0.5:7340" {
		t.Fatalf("stale compact advertisement kept: %q", got)
	}
	s, err := newPostgres("postgres://u@127.0.0.1:1/db?application_name=billing-api", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.advertiseFrom(WithAdvertiseURL(t.Context(), writer)); err != nil {
		t.Fatal(err)
	}
	if got := s.config.RuntimeParams["application_name"]; got != "mtr-writer=http://10.0.0.5:7340 billing-api" {
		t.Fatalf("connection application_name %q", got)
	}
}

func TestPostgresAdvertisedNamePreservedOnServer(t *testing.T) {
	requirePostgres(t)
	dsn := pgtest.URL(t)
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("application_name", "billing-api")
	parsed.RawQuery = query.Encode()
	const writerURL = "http://10.1.2.3:7340"
	writer, err := OpenPostgresWriter(WithAdvertiseURL(t.Context(), writerURL), parsed.String(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	admin := adminConnection(t, dsn)
	var name string
	if err := admin.QueryRow(t.Context(), `SELECT application_name FROM pg_stat_activity WHERE pid=$1`, writer.conn.PgConn().PID()).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, " billing-api") || advertisedURL(name) != writerURL {
		t.Fatalf("server application_name %q", name)
	}
}

// pgProxy forwards TCP to PostgreSQL until stop, after which connections are refused.
type pgProxy struct {
	ln       net.Listener
	mu       sync.Mutex
	conns    []net.Conn
	accepted atomic.Int64
	holed    atomic.Int64
}

// blackhole silently drops all traffic on the connections accepted so far,
// leaving them open, as a network fault that loses packets without a reset does.
func (p *pgProxy) blackhole() { p.holed.Store(p.accepted.Load()) }

func (p *pgProxy) copy(dst, src net.Conn, id int64) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 && p.holed.Load() < id {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	dst.Close()
}

func startPGProxy(t *testing.T, target string) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgProxy{ln: ln}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			id := p.accepted.Add(1)
			p.mu.Lock()
			p.conns = append(p.conns, client, server)
			p.mu.Unlock()
			go p.copy(server, client, id)
			go p.copy(client, server, id)
		}
	}()
	t.Cleanup(p.stop)
	return p
}

func (p *pgProxy) stop() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

func TestPostgresStandbyGivesUpOnLostDatabase(t *testing.T) {
	requirePostgres(t)
	oldMin, oldMax, oldGiveUp := standbyRetryMin, standbyRetryMax, standbyGiveUpAfter
	standbyRetryMin, standbyRetryMax, standbyGiveUpAfter = 20*time.Millisecond, 50*time.Millisecond, 500*time.Millisecond
	defer func() { standbyRetryMin, standbyRetryMax, standbyGiveUpAfter = oldMin, oldMax, oldGiveUp }()
	dsn := pgtest.URL(t)
	writer, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	target := parsed.Host
	if parsed.Port() == "" {
		target = net.JoinHostPort(parsed.Hostname(), "5432")
	}
	proxy := startPGProxy(t, target)
	parsed.Host = proxy.ln.Addr().String()
	var mu sync.Mutex
	var retries []error
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithStandbyObserver(ctx, nil, func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() })
	var waits atomic.Int64
	done := make(chan error, 1)
	go func() {
		s, err := OpenPostgresStandby(ctx, parsed.String(), true, func() { waits.Add(1) }, nil)
		if s != nil {
			s.Close()
		}
		done <- err
	}()
	waitFor(t, "standby waiting", func() bool { return waits.Load() > 0 })
	lost := time.Now()
	proxy.stop()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "database unavailable") {
			t.Fatalf("standby ended with %v, want a give-up error", err)
		}
		if elapsed := time.Since(lost); elapsed < standbyGiveUpAfter {
			t.Fatalf("standby gave up after %s, before the %s bound", elapsed, standbyGiveUpAfter)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("standby kept waiting on an unreachable database")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(retries) == 0 {
		t.Fatal("standby gave up without retrying")
	}
	if ctx.Err() != nil {
		t.Fatal("standby ended by context, not by the bound")
	}
}

func TestPostgresStandbyReconnectsFromBlackholedConnection(t *testing.T) {
	requirePostgres(t)
	oldMin, oldMax, oldTimeout := standbyRetryMin, standbyRetryMax, standbyAttemptTimeout
	standbyRetryMin, standbyRetryMax, standbyAttemptTimeout = 20*time.Millisecond, 50*time.Millisecond, 500*time.Millisecond
	defer func() { standbyRetryMin, standbyRetryMax, standbyAttemptTimeout = oldMin, oldMax, oldTimeout }()
	dsn := pgtest.URL(t)
	writer, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	target := parsed.Host
	if parsed.Port() == "" {
		target = net.JoinHostPort(parsed.Hostname(), "5432")
	}
	proxy := startPGProxy(t, target)
	parsed.Host = proxy.ln.Addr().String()
	var mu sync.Mutex
	var retries []error
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithStandbyObserver(ctx, nil, func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() })
	var waits atomic.Int64
	type result struct {
		s   *Postgres
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := OpenPostgresStandby(ctx, parsed.String(), true, func() { waits.Add(1) }, nil)
		done <- result{s, err}
	}()
	waitFor(t, "standby waiting", func() bool { return waits.Load() > 0 })
	before, connections := waits.Load(), proxy.accepted.Load()
	proxy.blackhole()
	lost := time.Now()
	waitFor(t, "standby retry", func() bool { mu.Lock(); defer mu.Unlock(); return len(retries) > 0 })
	if elapsed := time.Since(lost); elapsed > 10*standbyAttemptTimeout {
		t.Fatalf("standby noticed the stalled connection after %s, want about %s", elapsed, standbyAttemptTimeout)
	}
	mu.Lock()
	if !errors.Is(retries[0], context.DeadlineExceeded) {
		t.Errorf("first retry error %v, want a deadline", retries[0])
	}
	mu.Unlock()
	// It reconnected through the proxy, so the writer's release still lets it take over.
	waitFor(t, "standby reconnect", func() bool { return proxy.accepted.Load() > connections && waits.Load() > before })
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("standby after reconnect: %v", r.err)
		}
		r.s.Close()
	case <-time.After(15 * time.Second):
		t.Fatal("standby did not take over after reconnecting")
	}
}

func TestPostgresStandbyWaitsOutHeldGate(t *testing.T) {
	requirePostgres(t)
	oldMin, oldMax, oldGiveUp, oldTimeout := standbyRetryMin, standbyRetryMax, standbyGiveUpAfter, standbyAttemptTimeout
	// Loose enough that a slow connect on a loaded machine stays within the
	// attempt deadline; the gate is then held well past attempt + give-up.
	standbyRetryMin, standbyRetryMax, standbyGiveUpAfter, standbyAttemptTimeout = 20*time.Millisecond, 50*time.Millisecond, 2*time.Second, time.Second
	defer func() {
		standbyRetryMin, standbyRetryMax, standbyGiveUpAfter, standbyAttemptTimeout = oldMin, oldMax, oldGiveUp, oldTimeout
	}()
	dsn := pgtest.URL(t)
	writer, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	admin := adminConnection(t, dsn)
	tx, err := admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackPostgres(tx)
	gate := postgresLockKey("metronome-gate-v1:", writer.schema)
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var retries []error
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithStandbyObserver(ctx, nil, func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() })
	var waits atomic.Int64
	type result struct {
		s   *Postgres
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := OpenPostgresStandby(ctx, dsn, true, func() { waits.Add(1) }, nil)
		done <- result{s, err}
	}()
	ended := func(r result) {
		t.Helper()
		if r.s != nil {
			r.s.Close()
		}
		t.Fatalf("standby ended while a writer held the gate: %v", r.err)
	}
	atGate := time.Now().Add(20 * time.Second)
	for {
		var waiting bool
		err := admin.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND mode='ShareLock' AND NOT granted AND classid::bigint=$1 AND objid::bigint=$2 AND objsubid=1)`, int64(uint32(uint64(gate)>>32)), int64(uint32(uint64(gate)))).Scan(&waiting)
		if err == nil && waiting {
			break
		}
		select {
		case r := <-done:
			ended(r)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(atGate) {
			t.Fatal("timed out waiting for standby at the gate")
		}
	}
	select {
	case r := <-done:
		ended(r)
	case <-time.After(2 * (standbyAttemptTimeout + standbyGiveUpAfter)):
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "standby waiting", func() bool { return waits.Load() > 0 })
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("standby after the gate was released: %v", r.err)
		}
		r.s.Close()
	case <-time.After(15 * time.Second):
		t.Fatal("standby did not take over after the gate was released")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(retries) != 0 {
		t.Fatalf("standby treated a held gate as a lost connection: %v", retries)
	}
}

func TestAdvertiseURLGlobal(t *testing.T) {
	for _, raw := range []string{"http://8.8.8.8:7340", "http://[2001:db8::1]:7340", "http://[2a01:4f8::1]:7340"} {
		if ValidateAdvertiseURL(raw) == nil {
			t.Errorf("%q accepted by default", raw)
		}
		if err := ValidateAdvertiseURLGlobal(raw); err != nil {
			t.Errorf("%q rejected when global addresses are allowed: %v", raw, err)
		}
		name := advertisedName(raw, "")
		if advertisedURL(name) != "" || advertisedURLFor(name, globalAdvertise{allowed: true}) != raw {
			t.Errorf("%q read back wrongly from %q", raw, name)
		}
	}
	for _, raw := range []string{"http://169.254.169.254:80", "http://[fe80::1]:7340", "http://0.0.0.0:7340", "http://224.0.0.1:7340", "http://attacker.example:80"} {
		if ValidateAdvertiseURLGlobal(raw) == nil {
			t.Errorf("%q accepted when global addresses are allowed", raw)
		}
	}
	s, err := newPostgres("postgres://u@127.0.0.1:1/db", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.advertiseFrom(WithAdvertiseURL(t.Context(), "http://[2001:db8::1]:7340")); err == nil {
		t.Error("writer advertised a global address by default")
	}
	if err := s.advertiseFrom(WithGlobalAdvertise(WithAdvertiseURL(t.Context(), "http://[2001:db8::1]:7340"))); err != nil {
		t.Errorf("writer refused a global address it was allowed: %v", err)
	}
}

func TestAdvertiseURLGlobalCIDRs(t *testing.T) {
	var prefixes []netip.Prefix
	for _, raw := range []string{"2001:db8:1::/64", " 203.0.113.0/24"} {
		prefix, err := ParseAdvertiseCIDR(raw)
		if err != nil {
			t.Fatal(err)
		}
		prefixes = append(prefixes, prefix)
	}
	for _, raw := range []string{"bogus", "10.0.0.1", "::ffff:203.0.113.0/120"} {
		if _, err := ParseAdvertiseCIDR(raw); err == nil {
			t.Errorf("CIDR %q accepted", raw)
		}
	}
	scoped := globalAdvertise{allowed: true, prefixes: prefixes}
	for _, raw := range []string{"http://[2001:db8:1::5]:7340", "http://203.0.113.9:7340", "http://10.1.2.3:7340", "http://100.64.0.1:7340", "http://127.0.0.1:7340", "http://metronome.team.svc:7340"} {
		if err := ValidateAdvertiseURLGlobalCIDRs(raw, prefixes); err != nil {
			t.Errorf("%q refused inside the configured CIDRs: %v", raw, err)
		}
		if got := advertisedURLFor(advertisedName(raw, ""), scoped); got != raw {
			t.Errorf("standby read %q back as %q", raw, got)
		}
	}
	for _, raw := range []string{"http://[2001:db8:2::5]:7340", "http://8.8.8.8:7340", "http://198.51.100.1:7340", "http://169.254.169.254:80", "http://[fe80::1]:7340", "http://224.0.0.1:7340", "http://attacker.example:80"} {
		if ValidateAdvertiseURLGlobalCIDRs(raw, prefixes) == nil {
			t.Errorf("%q accepted outside the configured CIDRs", raw)
		}
		if got := advertisedURLFor(advertisedName(raw, ""), scoped); got != "" {
			t.Errorf("standby forwards to %q outside the configured CIDRs", got)
		}
		if ValidateAdvertiseURL(raw) == nil {
			t.Errorf("%q accepted by default", raw)
		}
	}
	if ValidateAdvertiseURLGlobalCIDRs("http://8.8.8.8:7340", nil) != nil {
		t.Error("no CIDRs must accept any global-unicast address")
	}
	s, err := newPostgres("postgres://u@127.0.0.1:1/db", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithAdvertiseURL(t.Context(), "http://[2001:db8:2::1]:7340")
	if err := s.advertiseFrom(WithGlobalAdvertiseCIDRs(ctx, prefixes)); err == nil {
		t.Error("writer advertised a global address outside the configured CIDRs")
	}
	if err := s.advertiseFrom(WithGlobalAdvertise(ctx)); err != nil {
		t.Errorf("writer refused a global address with no CIDRs configured: %v", err)
	}
}
