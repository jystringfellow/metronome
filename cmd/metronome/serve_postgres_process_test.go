package main

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

type postgresChild struct {
	cmd  *exec.Cmd
	url  string
	done chan struct{}
	err  error
	log  syncBuffer
}

func standbyBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "metronome")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".") // deliberately no -race in children
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func startPostgresChild(t *testing.T, bin, dsn string, args ...string) *postgresChild {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	dir := t.TempDir()
	child := &postgresChild{url: "http://" + addr, done: make(chan struct{})}
	args = slices.Clone(args)
	for i := range args {
		if args[i] == "{url}" {
			args[i] = child.url
		}
	}
	child.cmd = exec.Command(bin, append([]string{"serve", "--addr", addr, "--db-env", "METRONOME_DB", "--tick", "1h"}, args...)...)
	child.cmd.Dir = dir
	child.cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(key, "METRONOME_") || key == "HOME" || key == "XDG_CONFIG_HOME"
	})
	child.cmd.Env = append(child.cmd.Env, "METRONOME_DB="+dsn, "METRONOME_ACTOR=owner", "HOME="+dir, "XDG_CONFIG_HOME="+dir)
	child.cmd.Stdout, child.cmd.Stderr = &child.log, &child.log
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { child.err = child.cmd.Wait(); close(child.done) }()
	t.Cleanup(func() {
		_ = child.cmd.Process.Kill()
		select {
		case <-child.done:
		case <-time.After(10 * time.Second):
			t.Error("child was not reaped")
		}
		// Logs are intentionally not emitted: startup diagnostics can include database metadata.
	})
	return child
}

func (child *postgresChild) wait(t *testing.T, success bool) {
	t.Helper()
	select {
	case <-child.done:
		t.Logf("child exited (success=%v)", child.err == nil)
		if (child.err == nil) != success {
			t.Fatalf("child exit: %v (success wanted %v)", child.err, success)
		}
	case <-time.After(40 * time.Second):
		t.Fatal("child exit deadline")
	}
}

func (child *postgresChild) signal(t *testing.T) {
	t.Helper()
	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

func probeState(base string) (int, string) {
	client := http.Client{Timeout: time.Second}
	resp, err := client.Get(base + "/readyz")
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	var body struct{ Status string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body.Status
}

func waitChildState(t *testing.T, child *postgresChild, state string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		code, got := probeState(child.url)
		if got == state {
			want := 200
			if state == "draining" || state == "fenced" {
				want = 503
			}
			if code != want {
				t.Fatalf("%s status %d", state, code)
			}
			return
		}
		select {
		case <-child.done:
			t.Fatalf("child exited before %s", state)
		case <-ctx.Done():
			t.Fatalf("readiness deadline for %s (last %s)", state, got)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func postgresAdmin(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("connect test observer")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	})
	return conn
}

func handoffKeys(t *testing.T, conn *pgx.Conn) (int64, int64, int64) {
	t.Helper()
	var schema string
	if err := conn.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	key := func(prefix string) int64 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(prefix + schema))
		return int64(h.Sum64())
	}
	return key("metronome:"), key("metronome-handoff-v1:"), key("metronome-gate-v1:")
}

func rawIncumbent(t *testing.T, dsn string, marked bool) *pgx.Conn {
	t.Helper()
	writer, err := store.OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	conn := postgresAdmin(t, dsn)
	main, marker, _ := handoffKeys(t, conn)
	if marked {
		if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1)`, marker); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, main); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestServePostgresLegacyHolder(t *testing.T) {
	dsn := pgtest.URL(t)
	bin := standbyBinary(t)
	t.Run("legacy", func(t *testing.T) {
		holder := rawIncumbent(t, dsn, false)
		defer holder.Close(context.Background())
		b := startPostgresChild(t, bin, dsn, "--standby")
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		for {
			code, state := probeState(b.url)
			if code == 200 || state == "standby" {
				t.Fatal("legacy standby advertised readiness before exit")
			}
			select {
			case <-b.done:
				b.wait(t, false)
				return
			case <-deadline.C:
				t.Fatal("legacy standby did not exit")
			case <-time.After(time.Millisecond):
			}
		}
	})
	t.Run("swapped holder", func(t *testing.T) {
		dsn := pgtest.URL(t)
		holder := rawIncumbent(t, dsn, true)
		b := startPostgresChild(t, bin, dsn, "--standby")
		waitChildState(t, b, "standby")
		replacement := postgresAdmin(t, dsn)
		main, _, gate := handoffKeys(t, replacement)
		tx, err := replacement.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
			t.Fatal(err)
		}
		holder.Close(t.Context())
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, main); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		b.wait(t, false)
	})
	t.Run("binary incumbent", func(t *testing.T) {
		dsn := pgtest.URL(t)
		a := startPostgresChild(t, bin, dsn)
		waitChildState(t, a, "ready")
		b := startPostgresChild(t, bin, dsn, "--standby")
		waitChildState(t, b, "standby")
		a.signal(t)
		waitChildState(t, b, "ready")
		a.wait(t, true)
		observer := postgresAdmin(t, dsn)
		main, marker, _ := handoffKeys(t, observer)
		var marked bool
		err := observer.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks a JOIN pg_locks m ON a.pid=m.pid AND a.database=m.database WHERE a.locktype='advisory' AND a.granted AND a.mode='ExclusiveLock' AND a.objsubid=1 AND a.classid::bigint=$1 AND a.objid::bigint=$2 AND m.locktype='advisory' AND m.granted AND m.mode='ShareLock' AND m.objsubid=1 AND m.classid::bigint=$3 AND m.objid::bigint=$4)`, int64(uint32(uint64(main)>>32)), int64(uint32(uint64(main))), int64(uint32(uint64(marker)>>32)), int64(uint32(uint64(marker)))).Scan(&marked)
		if err != nil || !marked {
			t.Fatalf("successor marker: %v %v", marked, err)
		}
		b.signal(t)
		b.wait(t, true)
	})
}

type heldResult struct {
	code    int
	retry   string
	latency time.Duration
	err     error
}

func heldRequest(base, path string) <-chan heldResult {
	done := make(chan heldResult, 1)
	go func() {
		start := time.Now()
		client := http.Client{Timeout: 35 * time.Second}
		resp, err := client.Get(base + path)
		result := heldResult{latency: time.Since(start), err: err}
		if err == nil {
			result.code, result.retry = resp.StatusCode, resp.Header.Get("Retry-After")
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		done <- result
	}()
	return done
}

func TestServePostgresStandbyHold(t *testing.T) {
	_ = pgtest.URL(t)
	bin := standbyBinary(t)
	for _, release := range []time.Duration{2 * time.Second, 6 * time.Second, 0} {
		t.Run(fmt.Sprint(release), func(t *testing.T) {
			dsn := pgtest.URL(t)
			holder := rawIncumbent(t, dsn, true)
			b := startPostgresChild(t, bin, dsn, "--standby", "--standby-hold", "4s")
			waitChildState(t, b, "standby")
			requests := []<-chan heldResult{heldRequest(b.url, "/v1/workstreams"), heldRequest(b.url, "/v1/board")}
			// Give each request time to reach the standby hold before signaling.
			for _, done := range requests {
				select {
				case result := <-done:
					t.Fatalf("request escaped standby hold: %+v", result)
				case <-time.After(100 * time.Millisecond):
				}
			}
			if release == 0 {
				b.signal(t)
			} else {
				time.Sleep(release)
				holder.Close(t.Context())
			}
			for _, done := range requests {
				r := <-done
				if r.err != nil || r.latency > 6*time.Second {
					t.Fatalf("held request: %+v", r)
				}
				if release == 2*time.Second {
					if r.code/100 != 2 {
						t.Fatalf("takeover: %+v", r)
					}
				} else if r.code != 503 || r.retry != "1" {
					t.Fatalf("timeout/shutdown: %+v", r)
				}
				if release == 6*time.Second && (r.latency < 3500*time.Millisecond || r.latency > 5*time.Second) {
					t.Fatalf("hold duration: %s", r.latency)
				}
				if release == 0 && r.latency > time.Second {
					t.Fatal("signal did not wake waiter promptly")
				}
			}
			if release == 0 {
				b.wait(t, true)
			} else {
				waitChildState(t, b, "ready")
				b.signal(t)
				b.wait(t, true)
			}
		})
	}
}

func TestServePostgresFenceExit(t *testing.T) {
	_ = pgtest.URL(t)
	bin := standbyBinary(t)
	for _, draining := range []bool{false, true} {
		t.Run(fmt.Sprint(draining), func(t *testing.T) {
			dsn := pgtest.URL(t)
			a := startPostgresChild(t, bin, dsn, "--drain-delay", "20s")
			waitChildState(t, a, "ready")
			if draining {
				a.signal(t)
				waitChildState(t, a, "draining")
			}
			admin := postgresAdmin(t, dsn)
			main, _, _ := handoffKeys(t, admin)
			var pid int32
			if err := admin.QueryRow(t.Context(), `SELECT pid FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND granted AND mode='ExclusiveLock' AND objsubid=1 AND classid::bigint=$1 AND objid::bigint=$2`, int64(uint32(uint64(main)>>32)), int64(uint32(uint64(main)))).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: time.Second}
			if draining {
				resp, err := client.Get(a.url + "/v1/workstreams")
				if err != nil {
					t.Fatal("draining application request:", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("draining application status=%d", resp.StatusCode)
				}
			}
			start := time.Now()
			deadline, cancel := context.WithDeadline(t.Context(), start.Add(7*time.Second))
			defer cancel()
			pgtest.TakeoverWriter(t, dsn, main, pid)
			if draining {
				// Shutdown can close the listener before another HTTP request arrives.
				// The in-process test pauses before Shutdown to assert live 503s;
				// here, terminal unavailability must never revert to serving.
				unavailable := false
			poll:
				for {
					select {
					case <-a.done:
						break poll
					case <-deadline.Done():
						t.Fatal("fence did not exit within 7s")
					default:
					}
					for _, path := range []string{"/readyz", "/v1/workstreams"} {
						req, err := http.NewRequestWithContext(deadline, http.MethodGet, a.url+path, nil)
						if err != nil {
							t.Fatal(err)
						}
						resp, err := client.Do(req)
						if err != nil {
							unavailable = true
							continue
						}
						var body struct{ Status string }
						if path == "/readyz" {
							_ = json.NewDecoder(resp.Body).Decode(&body)
						}
						resp.Body.Close()
						if body.Status == "fenced" {
							unavailable = true
						}
						if unavailable && resp.StatusCode != http.StatusServiceUnavailable {
							t.Fatalf("%s served after fence/unavailability: %d", path, resp.StatusCode)
						}
						// Draining readiness already returns 503 while the app serves.
						if path != "/readyz" && resp.StatusCode == http.StatusServiceUnavailable {
							unavailable = true
						}
					}
					select {
					case <-a.done:
						break poll
					case <-deadline.Done():
						t.Fatal("fence did not exit within 7s")
					case <-time.After(25 * time.Millisecond):
					}
				}
			}
			select {
			case <-a.done:
			case <-deadline.Done():
				t.Fatal("fence did not exit within 7s")
			}
			if time.Since(start) > 7*time.Second {
				t.Fatal("fenced exit exceeded 7s")
			}
			if a.err == nil || !strings.Contains(a.log.String(), store.ErrFenced.Error()) {
				t.Fatal("fence did not cause ErrFenced exit")
			}
			t.Logf("fenced exit (draining=%v) after %s", draining, time.Since(start))
		})
	}
}

func TestServePostgresShutdownOrder(t *testing.T) {
	dsn := pgtest.URL(t)
	bin := standbyBinary(t)
	a := startPostgresChild(t, bin, dsn, "--drain-delay", "3s")
	waitChildState(t, a, "ready")
	start := time.Now()
	a.signal(t)
	waitChildState(t, a, "draining")
	if time.Since(start) > time.Second {
		t.Fatal("readiness did not drain promptly")
	}
	// Readiness must be 503 while ordinary reads and writes still succeed.
	write := rolloutWrite(a.url, "during-drain")
	if write.err != nil || write.code/100 != 2 {
		t.Fatalf("drain write: %d %v", write.code, write.err)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(a.url + "/v1/workstreams")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("read during drain failed")
	}
	a.wait(t, true)
	if time.Since(start) < 2900*time.Millisecond {
		t.Fatal("signal skipped drain")
	}
	successor, err := store.OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	events, err := successor.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, ack := range write.events {
		count := 0
		for _, event := range events {
			if ack.ID == event.ID {
				count++
			}
		}
		if count != 1 {
			t.Fatal("drain write lost or duplicated")
		}
	}
}

func fetch(t *testing.T, url string) (int, string) {
	t.Helper()
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestServePostgresStandbyForwardsAndTakesOver(t *testing.T) {
	dsn := pgtest.URL(t)
	bin := standbyBinary(t)
	a := startPostgresChild(t, bin, dsn, "--advertise-url", "{url}")
	waitChildState(t, a, "ready")
	b := startPostgresChild(t, bin, dsn, "--standby", "--standby-hold", "6s", "--advertise-url", "{url}")
	waitChildState(t, b, "standby")

	deadline := time.Now().Add(15 * time.Second)
	for {
		if code, _ := fetch(t, b.url+"/v1/workstreams"); code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("standby never forwarded to the writer")
		}
	}
	if first := rolloutWrite(b.url, "forwarded-1"); first.err != nil || first.code != 201 && first.code != 200 {
		t.Fatalf("write through the standby: %+v", first)
	}
	if direct := rolloutWrite(a.url, "direct-1"); direct.err != nil || direct.code/100 != 2 {
		t.Fatalf("write on the writer: %+v", direct)
	}
	for _, path := range []string{"/v1/workstreams", "/v1/board", "/v1/workstreams/nope"} {
		directCode, directBody := fetch(t, a.url+path)
		forwardedCode, forwardedBody := fetch(t, b.url+path)
		if directCode != forwardedCode || directBody != forwardedBody {
			t.Fatalf("%s differs: direct %d %q, forwarded %d %q", path, directCode, directBody, forwardedCode, forwardedBody)
		}
	}
	if code, status := probeState(b.url); code != 200 || status != "standby" {
		t.Fatalf("waiting standby readiness %d %q", code, status)
	}

	observer := postgresAdmin(t, dsn)
	main, _, _ := handoffKeys(t, observer)
	var got bool
	if err := observer.QueryRow(t.Context(), `SELECT pg_try_advisory_lock($1)`, main).Scan(&got); err != nil || got {
		t.Fatalf("a second process could take the writer lock while forwarding (err %v)", err)
	}

	// Concurrent writers with a concurrently drained log keep writes in flight
	// through the standby when the writer is signalled and while it exits.
	type timedSample struct {
		rolloutSample
		start, end time.Time
	}
	var (
		mu      sync.Mutex
		samples []timedSample
		writers sync.WaitGroup
	)
	stop := make(chan struct{})
	for w := range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				sample := rolloutWrite(b.url, fmt.Sprintf("takeover-%d-%d", w, i))
				mu.Lock()
				samples = append(samples, timedSample{sample, start, time.Now()})
				mu.Unlock()
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	signalled := time.Now()
	a.signal(t)
	a.wait(t, true)
	exited := time.Now()
	waitChildState(t, b, "ready")
	time.Sleep(300 * time.Millisecond)
	close(stop)
	writers.Wait()
	created := map[string]int{}
	var atSignal, acrossExit int
	for _, sample := range samples {
		switch {
		case sample.err != nil:
			t.Fatalf("write failed outright: %+v", sample)
		case sample.code/100 == 2:
			created[sample.key]++
		case sample.code != 503:
			t.Fatalf("unexpected status: %+v", sample)
		}
		if sample.start.Before(signalled) && sample.end.After(signalled) {
			atSignal++
		}
		if sample.start.Before(exited) && sample.end.After(exited) && sample.code/100 == 2 {
			acrossExit++
		}
	}
	t.Logf("%d writes: %d in flight at SIGTERM, %d acknowledged across the writer exit", len(samples), atSignal, acrossExit)
	if atSignal == 0 {
		t.Fatal("no write was in flight through the standby when the writer was signalled")
	}
	if acrossExit == 0 {
		t.Fatal("no write in flight across the writer exit was acknowledged")
	}
	_, body := fetch(t, b.url+"/v1/workstreams")
	for key := range created {
		if strings.Count(body, `"`+key+`"`) == 0 {
			t.Fatalf("acknowledged write %s is missing after takeover", key)
		}
	}
	if err := observer.QueryRow(t.Context(), `SELECT pg_try_advisory_lock($1)`, main).Scan(&got); err != nil || got {
		t.Fatalf("the new writer does not hold the lock (err %v)", err)
	}
	if code, status := probeState(b.url); code != 200 || status != "ready" {
		t.Fatalf("takeover readiness %d %q", code, status)
	}
	b.signal(t)
	b.wait(t, true)
}

func TestServePostgresIPv6AdvertiseURL(t *testing.T) {
	dsn := pgtest.URL(t)
	bin := standbyBinary(t)
	// The chart's http://$(POD_IP):7340 on an IPv6 pod.
	a := startPostgresChild(t, bin, dsn, "--advertise-url", "http://::1:7340")
	waitChildState(t, a, "ready")
	observer := postgresAdmin(t, dsn)
	var published int
	if err := observer.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE strpos(application_name, 'http://[::1]:7340') > 0`).Scan(&published); err != nil || published == 0 {
		t.Fatalf("bracketed IPv6 advertise URL not published (count %d, err %v)", published, err)
	}
	a.signal(t)
	a.wait(t, true)
}
