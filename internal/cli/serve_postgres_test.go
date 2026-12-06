package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func cliPostgresAdmin(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal("connect PostgreSQL observer")
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}
func cliPostgresKey(prefix, schema string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix + schema))
	return int64(h.Sum64())
}

func cliPostgresListener(t *testing.T) <-chan string {
	t.Helper()
	old := serveListen
	address := make(chan string, 1)
	serveListen = func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if err == nil {
			address <- "http://" + ln.Addr().String()
		}
		return ln, err
	}
	t.Cleanup(func() { serveListen = old })
	return address
}
func cliPostgresState(t *testing.T, base, state string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := &http.Client{Timeout: time.Second}
	for {
		var body struct{ Status string }
		code := 0
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := client.Do(req); err == nil {
			code = resp.StatusCode
			_ = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
		}
		if body.Status == state {
			want := http.StatusServiceUnavailable
			if state == "standby" || state == "taking_over" || state == "ready" {
				want = http.StatusOK
			}
			if code != want {
				t.Fatalf("%s readiness status=%d, want %d", state, code, want)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("state %s not observed (last %s)", state, body.Status)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestServePostgresStandbyConfigStartup(t *testing.T) {
	_ = pgtest.URL(t)
	for _, mode := range []string{"success", "startup failure", "startup and release failure"} {
		t.Run(mode, func(t *testing.T) {
			fail := mode != "success"
			startupErr := errors.New("example startup failure")
			var cleanupErr error
			oldRun, oldOpen := serveRun, serveOpenStandby
			returned := make(chan error, 1)
			opened := make(chan *store.Postgres, 1)
			serveRun = func(a *app, ctx context.Context) error {
				err := oldRun(a, ctx)
				returned <- err
				return err
			}
			serveOpenStandby = func(ctx context.Context, dsn string, marker bool, waiting, acquired func()) (*store.Postgres, error) {
				writer, err := oldOpen(ctx, dsn, marker, waiting, acquired)
				if err == nil {
					opened <- writer
				}
				return writer, err
			}
			t.Cleanup(func() { serveRun, serveOpenStandby = oldRun, oldOpen })
			dsn := pgtest.URL(t)
			incumbent, err := store.OpenPostgresWriter(t.Context(), dsn, true)
			if err != nil {
				t.Fatal(err)
			}
			defer incumbent.Close()
			cleanStartupEnv(t)
			t.Setenv("METRONOME_TEST_DB", dsn)
			config := startupConfig(t, `{"version":1,"actor":"owner","operators":["owner"],
                "commands":[{"name":"feed","kind":"intake","command":["printf","{\"items\":[{\"ref\":\"example-1\",\"title\":\"Example\",\"owner\":\"owner\"}]}"]}],
                "workstreams":[{"name":"team","owners":["owner"]}]}`)
			address := cliPostgresListener(t)
			entered, resume := make(chan struct{}), make(chan struct{})
			var resumeOnce sync.Once
			unblock := func() { resumeOnce.Do(func() { close(resume) }) }
			old := serveSeedOwners
			serveSeedOwners = func(eng *flow.Engine, ctx context.Context, actor string, seeds map[string][]string) (flow.Result, error) {
				result, err := old(eng, ctx, actor, seeds)
				if err == nil {
					_, err = eng.IntakeBacklog(ctx, actor, "", "team", []flow.BacklogItem{{Ref: "example-1", Title: "Example", Owner: "owner"}})
				}
				if err == nil {
					_, err = eng.AddSource(ctx, actor, "", "team", flow.SourceSpec{Name: "incoming", Command: "feed", Every: "1h"})
				}
				close(entered)
				<-resume
				if fail {
					return flow.Result{}, startupErr
				}
				return result, err
			}
			t.Cleanup(func() { serveSeedOwners = old })
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan int, 1)
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				done <- RunWithDeps(ctx, []string{"serve", "--standby", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--config", config, "--tick", "1h"}, io.Discard, io.Discard, Deps{})
			}()
			t.Cleanup(func() { cancel(); unblock(); awaitCLIValue(t, exited) })
			base := awaitCLIValue(t, address)
			cliPostgresState(t, base, "standby")
			if err := incumbent.Release(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("local apply/seed did not complete")
			}
			cliPostgresState(t, base, "taking_over")
			request := make(chan int, 1)
			go func() {
				client := http.Client{Timeout: 5 * time.Second}
				req, err := http.NewRequest(http.MethodPost, base+"/v1/workstreams/team/sources/incoming/adopt", strings.NewReader(`{"refs":["example-1"],"dry_run":true}`))
				if err != nil {
					request <- 0
					return
				}
				req.Header.Set(api.HeaderActor, "owner")
				resp, err := client.Do(req)
				if err != nil {
					request <- 0
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				request <- resp.StatusCode
			}()
			select {
			case code := <-request:
				t.Fatalf("external request escaped startup hold: %d", code)
			case <-time.After(100 * time.Millisecond):
			}
			// The seed barrier proves real local startup calls completed before admission.
			var killedPID int32
			var replacement *pgx.Conn
			if mode == "startup and release failure" {
				writer := awaitCLIValue(t, opened)
				admin := cliPostgresAdmin(t, dsn)
				killedPID, replacement = replaceCLIWriter(t, dsn, admin)
				cleanupErr = writer.Release()
				if !errors.Is(cleanupErr, store.ErrFenced) {
					t.Fatalf("release after session termination: %v", cleanupErr)
				}
			}
			unblock()
			code := awaitCLIValue(t, request)
			if fail {
				if code != 503 {
					t.Fatalf("failed startup admitted request: %d", code)
				}
			} else {
				if code != 200 {
					t.Fatalf("successful startup held request: %d", code)
				}
				cliPostgresState(t, base, "ready")
			}
			cancel()
			exit := awaitCLIValue(t, done)
			if (exit != 0) != fail {
				t.Fatalf("startup exit %d, fail=%v", exit, fail)
			}
			serveErr := awaitCLIValue(t, returned)
			if fail && !errors.Is(serveErr, startupErr) {
				t.Fatalf("startup cause lost: %v", serveErr)
			}
			if cleanupErr != nil {
				if !errors.Is(serveErr, store.ErrFenced) || strings.Count(serveErr.Error(), cleanupErr.Error()) != 1 || strings.Count(serveErr.Error(), store.ErrFenced.Error()) != 1 {
					t.Fatalf("cleanup cause must appear once: %v", serveErr)
				}
				assertCLIWriterGone(t, cliPostgresAdmin(t, dsn), killedPID)
				if err := replacement.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			successor, err := store.OpenPostgres(t.Context(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			successor.Close()
		})
	}
}

func TestServePostgresShutdownOrder(t *testing.T) {
	dsn := pgtest.URL(t)
	cleanStartupEnv(t)
	t.Setenv("METRONOME_TEST_DB", dsn)
	address := cliPostgresListener(t)
	loopStarted, loopCancelled, loopExited := observeServeLoop(t)
	oldOpen := servePostgresWriter
	var writer *store.Postgres
	servePostgresWriter = func(ctx context.Context, dsn string, marker bool) (*store.Postgres, error) {
		var err error
		writer, err = oldOpen(ctx, dsn, marker)
		return writer, err
	}
	t.Cleanup(func() { servePostgresWriter = oldOpen })
	oldBudget, oldCutoff := serveShutdownBudget, serveAdmissionClosed
	serveShutdownBudget = 20 * time.Millisecond
	cutoff := make(chan struct{})
	serveAdmissionClosed = func() { close(cutoff) }
	t.Cleanup(func() { serveShutdownBudget, serveAdmissionClosed = oldBudget, oldCutoff })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- RunWithDeps(ctx, []string{"serve", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h", "--drain-delay", "20s"}, io.Discard, io.Discard, Deps{})
	}()
	t.Cleanup(func() { cancel(); awaitCLIValue(t, exited) })
	base := awaitCLIValue(t, address)
	cliPostgresState(t, base, "ready")
	admin := cliPostgresAdmin(t, dsn)
	var schema string
	if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	gate := cliPostgresKey("metronome-gate-v1:", schema)
	tx, err := admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
		t.Fatal(err)
	}
	awaitCLIValue(t, loopStarted)
	first := make(chan error, 1)
	go func() {
		client := api.Client{BaseURL: base, Actor: "owner", HTTP: &http.Client{Timeout: 5 * time.Second}}
		first <- client.Post(context.Background(), "/v1/workstreams", "admitted", api.WorkstreamCreateRequest{Name: "admitted"}, nil)
	}()
	waitCtx, stopWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopWait()
	for {
		var waiting bool
		err := tx.QueryRow(waitCtx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND classid::bigint=$1 AND objid::bigint=$2)`, int64(uint32(uint64(gate)>>32)), int64(uint32(uint64(gate)))).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("append never admitted")
		case <-time.After(time.Millisecond):
		}
	}
	queued := make(chan error, 1)
	queuedStarted := make(chan struct{})
	go func() {
		close(queuedStarted)
		_, err := writer.Append(context.Background(), []flow.Event{{ID: "queued", At: time.Now()}})
		queued <- err
	}()
	awaitCLIValue(t, queuedStarted)
	start := time.Now()
	cancel() // parent cancellation must skip the configured 20s signal drain
	select {
	case <-cutoff:
	case <-time.After(time.Second):
		t.Fatal("shutdown deadline did not close store admission")
	}
	// The real HTTP handler still owns the blocked transaction at cutoff.
	// Its cancellation-independent append must settle before handler/store release.
	select {
	case <-done:
		t.Fatal("serve returned with admitted HTTP write blocked")
	default:
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Forced HTTP close may lose the response; the durable IDs below are decisive.
	_ = awaitCLIValue(t, first)
	awaitCLIValue(t, loopCancelled)
	awaitCLIValue(t, loopExited)
	if err := awaitCLIValue(t, queued); !errors.Is(err, store.ErrReleased) {
		t.Fatalf("queued append: %v", err)
	}
	_ = awaitCLIValue(t, done) // deadline expiry is allowed to report a shutdown error
	if time.Since(start) > 5*time.Second {
		t.Fatal("parent cancellation added drain")
	}
	var admitted, owner, queuedCount int
	if err := admin.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE id='admitted/0'),count(*) FILTER(WHERE id='admitted/1'),count(*) FILTER(WHERE id='queued') FROM events`).Scan(&admitted, &owner, &queuedCount); err != nil || admitted != 1 || owner != 1 || queuedCount != 0 {
		t.Fatalf("commits: %d %d %d: %v", admitted, owner, queuedCount, err)
	}
	successor, err := store.OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	successor.Close()
}

// Keep the direct store error identity assertion alongside process exit evidence.
func TestPostgresFenceIdentity(t *testing.T) {
	dsn := pgtest.URL(t)
	writer, err := store.OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	admin := cliPostgresAdmin(t, dsn)
	if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq,id,type,at,actor,data) VALUES(1,'outside','future','2026-01-01T00:00:00Z','owner','{}')`); err != nil {
		t.Fatal(err)
	}
	if err := writer.Ping(t.Context()); !errors.Is(err, store.ErrFenced) {
		t.Fatalf("fence error: %v", err)
	}
	select {
	case <-writer.Fenced():
	default:
		t.Fatal("fence notification missing")
	}
}

func TestServePostgresStandbyUnderLockRejection(t *testing.T) {
	dsn := pgtest.URL(t)
	incumbent, err := store.OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer incumbent.Close()
	cleanStartupEnv(t)
	t.Setenv("METRONOME_TEST_DB", dsn)
	address := cliPostgresListener(t)
	admin := cliPostgresAdmin(t, dsn)
	acquired, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	unblock := func() { resumeOnce.Do(func() { close(resume) }) }
	old := serveOpenStandby
	serveOpenStandby = func(ctx context.Context, dsn string, marker bool, waiting, onAcquired func()) (*store.Postgres, error) {
		return old(ctx, dsn, marker, waiting, func() {
			onAcquired()
			// Deliberately bypass the protocol gate between main acquisition and recheck.
			if _, err := admin.Exec(ctx, `INSERT INTO metronome_schema(version) VALUES(3)`); err != nil {
				t.Error("fixture mutation failed")
			}
			close(acquired)
			<-resume
		})
	}
	t.Cleanup(func() { serveOpenStandby = old })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- RunWithDeps(ctx, []string{"serve", "--standby", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0"}, io.Discard, io.Discard, Deps{})
	}()
	t.Cleanup(func() { cancel(); unblock(); awaitCLIValue(t, exited) })
	base := awaitCLIValue(t, address)
	cliPostgresState(t, base, "standby")
	if err := incumbent.Release(); err != nil {
		t.Fatal(err)
	}
	awaitCLIValue(t, acquired)
	cliPostgresState(t, base, "taking_over")
	request := make(chan int, 1)
	go func() {
		client := http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(base + "/v1/workstreams")
		if err != nil {
			request <- 0
			return
		}
		resp.Body.Close()
		request <- resp.StatusCode
	}()
	select {
	case code := <-request:
		t.Fatalf("under-lock recheck admitted request: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	if code := awaitCLIValue(t, request); code != 503 {
		t.Fatalf("failed recheck response: %d", code)
	}
	if code := awaitCLIValue(t, done); code != 1 {
		t.Fatalf("failed recheck exit: %d", code)
	}
	var count int
	if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM metronome_schema WHERE version=3`).Scan(&count); err != nil || count != 1 {
		t.Fatal("candidate altered incompatible metadata")
	}
	var mainReleased bool
	var schema string
	if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(t.Context(), `SELECT pg_try_advisory_lock($1)`, cliPostgresKey("metronome:", schema)).Scan(&mainReleased); err != nil || !mainReleased {
		t.Fatal("candidate retained lock after failed recheck")
	}
}

func awaitCLIValue[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	timer := time.NewTimer(40 * time.Second)
	defer timer.Stop()
	select {
	case value := <-done:
		return value
	case <-timer.C:
		t.Fatal("PostgreSQL CLI fixture deadline")
	}
	var zero T
	return zero
}

func observeServeLoop(t *testing.T) (started, cancelled, exited <-chan struct{}) {
	t.Helper()
	begin, stop, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
	original := serveSuperviseRun
	serveSuperviseRun = func(ctx context.Context, loops []supervise.Loop, options supervise.Options) {
		defer close(joined)
		original(ctx, append(loops, supervise.Loop{Name: "example-lifecycle", Every: time.Hour, Round: func(ctx context.Context) error { close(begin); <-ctx.Done(); close(stop); return nil }}), options)
	}
	t.Cleanup(func() { serveSuperviseRun = original })
	return begin, stop, joined
}

func TestServePostgresFenceExit(t *testing.T) {
	_ = pgtest.URL(t)
	for _, draining := range []bool{false, true} {
		t.Run(fmt.Sprint(draining), func(t *testing.T) {
			dsn := pgtest.URL(t)
			cleanStartupEnv(t)
			t.Setenv("METRONOME_TEST_DB", dsn)
			address := cliPostgresListener(t)
			loopStarted, loopCancelled, loopExited := observeServeLoop(t)
			paused, resume := make(chan struct{}), make(chan struct{})
			var once, resumeOnce sync.Once
			unblock := func() { resumeOnce.Do(func() { close(resume) }) }
			oldShutdown := serveBeforeHTTPShutdown
			serveBeforeHTTPShutdown = func(*api.Service) { once.Do(func() { close(paused); <-resume }) }
			t.Cleanup(func() { serveBeforeHTTPShutdown = oldShutdown })
			oldRun := serveRun
			returned := make(chan error, 1)
			serveRun = func(a *app, ctx context.Context) error { err := oldRun(a, ctx); returned <- err; return err }
			t.Cleanup(func() { serveRun = oldRun })
			ctx, cancel := context.WithCancel(t.Context())
			done, exited := make(chan int, 1), make(chan struct{})
			go func() {
				defer close(exited)
				done <- RunWithDeps(ctx, []string{"serve", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h", "--drain-delay", "20s"}, io.Discard, io.Discard, Deps{})
			}()
			t.Cleanup(func() { cancel(); unblock(); awaitCLIValue(t, exited) })
			base := awaitCLIValue(t, address)
			cliPostgresState(t, base, "ready")
			awaitCLIValue(t, loopStarted)
			if draining {
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				cliPostgresState(t, base, "draining")
				resp, err := (&http.Client{Timeout: time.Second}).Get(base + "/v1/workstreams")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatal("drain stopped serving before fence")
				}
			}
			admin := cliPostgresAdmin(t, dsn)
			var schema string
			if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
				t.Fatal(err)
			}
			main := cliPostgresKey("metronome:", schema)
			var pid int32
			if err := admin.QueryRow(t.Context(), `SELECT pid FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND granted AND mode='ExclusiveLock' AND objsubid=1 AND classid::bigint=$1 AND objid::bigint=$2`, int64(uint32(uint64(main)>>32)), int64(uint32(uint64(main)))).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			fenceDeadline, stopFence := context.WithDeadline(t.Context(), start.Add(7*time.Second))
			defer stopFence()
			pgtest.TakeoverWriter(t, dsn, main, pid)
			// No incoming request after session loss triggers detection in the idle case.
			select {
			case <-paused:
			case <-fenceDeadline.Done():
				t.Fatal("fence never reached HTTP shutdown")
			}
			select {
			case <-loopCancelled:
			case <-fenceDeadline.Done():
				t.Fatal("fence did not cancel loop")
			}
			select {
			case <-loopExited:
			case <-fenceDeadline.Done():
				t.Fatal("fenced loop was not joined")
			}
			select {
			case <-returned:
				t.Fatal("serve reported fence only at return")
			default:
			}
			for _, path := range []string{"/readyz", "/v1/workstreams"} {
				req, err := http.NewRequestWithContext(fenceDeadline, http.MethodGet, base+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := (&http.Client{Timeout: time.Second}).Do(req)
				if err != nil {
					t.Fatal("fenced listener closed before admission could be observed:", err)
				}
				resp.Body.Close()
				if resp.StatusCode != 503 {
					t.Fatalf("fenced %s was served: %d", path, resp.StatusCode)
				}
			}
			unblock()
			select {
			case err := <-returned:
				if !errors.Is(err, store.ErrFenced) || strings.Count(err.Error(), store.ErrFenced.Error()) != 1 {
					t.Fatalf("serve returned %v, want one wrapped ErrFenced", err)
				}
			case <-fenceDeadline.Done():
				t.Fatal("serve did not exit within 7s")
			}
			if code := awaitCLIValue(t, done); code != 1 {
				t.Fatalf("fenced CLI exit=%d", code)
			}
			if time.Since(start) > 7*time.Second {
				t.Fatal("fenced exit exceeded 7s")
			}
		})
	}
}

func TestServePostgresOverdueLoopReleases(t *testing.T) {
	dsn := pgtest.URL(t)
	cleanStartupEnv(t)
	t.Setenv("METRONOME_TEST_DB", dsn)
	address := cliPostgresListener(t)
	oldOpen, oldLoops, oldBudget := servePostgresWriter, serveSuperviseRun, serveShutdownBudget
	var writer *store.Postgres
	servePostgresWriter = func(ctx context.Context, dsn string, marker bool) (*store.Postgres, error) {
		var err error
		writer, err = oldOpen(ctx, dsn, marker)
		return writer, err
	}
	serveShutdownBudget = 20 * time.Millisecond
	started, resume, loopExited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	lateWrite := make(chan error, 1)
	serveSuperviseRun = func(ctx context.Context, _ []supervise.Loop, _ supervise.Options) {
		defer close(loopExited)
		close(started)
		<-ctx.Done()
		<-resume // deliberately ignores cancellation until the test allows it to finish
		_, err := writer.Append(context.Background(), []flow.Event{{ID: "late", At: time.Now()}})
		lateWrite <- err
	}
	t.Cleanup(func() { servePostgresWriter, serveSuperviseRun, serveShutdownBudget = oldOpen, oldLoops, oldBudget })
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	ctx, cancel := context.WithCancel(t.Context())
	done, exited := make(chan int, 1), make(chan struct{})
	go func() {
		defer close(exited)
		done <- RunWithDeps(ctx, []string{"serve", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h"}, io.Discard, io.Discard, Deps{})
	}()
	t.Cleanup(func() { cancel(); unblock(); awaitCLIValue(t, loopExited); awaitCLIValue(t, exited) })
	base := awaitCLIValue(t, address)
	cliPostgresState(t, base, "ready")
	awaitCLIValue(t, started)
	cancel()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("overdue loop shutdown exit=%d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("overdue loop retained writer beyond shutdown deadline")
	}
	select {
	case <-loopExited:
		t.Fatal("fixture loop exited before release was checked")
	default:
	}
	successor, err := store.OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal("overdue loop retained main:", err)
	}
	defer successor.Close()
	unblock()
	if err := awaitCLIValue(t, lateWrite); !errors.Is(err, store.ErrReleased) {
		t.Fatalf("overdue loop wrote after release: %v", err)
	}
	awaitCLIValue(t, loopExited)
}

// Replace only this schema's writer, preventing a watchdog reconnect from reacquiring main.
func replaceCLIWriter(t *testing.T, dsn string, admin *pgx.Conn) (int32, *pgx.Conn) {
	t.Helper()
	var schema string
	if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	main := cliPostgresKey("metronome:", schema)
	var pid int32
	if err := admin.QueryRow(t.Context(), `SELECT pid FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND granted AND mode='ExclusiveLock' AND objsubid=1 AND classid::bigint=$1 AND objid::bigint=$2`, int64(uint32(uint64(main)>>32)), int64(uint32(uint64(main)))).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid, pgtest.TakeoverWriter(t, dsn, main, pid)
}

func assertCLIWriterGone(t *testing.T, admin *pgx.Conn, pid int32) {
	t.Helper()
	var remains bool
	if err := admin.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1) OR EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1)`, pid).Scan(&remains); err != nil || remains {
		t.Fatalf("writer session or locks remain: %v (remains=%v)", err, remains)
	}
}

func TestServePostgresReleaseErrorOnce(t *testing.T) {
	dsn := pgtest.URL(t)
	cleanStartupEnv(t)
	t.Setenv("METRONOME_TEST_DB", dsn)
	address := cliPostgresListener(t)
	oldOpen, oldRun, oldShutdown := servePostgresWriter, serveRun, serveBeforeHTTPShutdown
	opened := make(chan *store.Postgres, 1)
	returned := make(chan error, 1)
	paused, resume := make(chan struct{}), make(chan struct{})
	var pauseOnce, resumeOnce sync.Once
	unblock := func() { resumeOnce.Do(func() { close(resume) }) }
	servePostgresWriter = func(ctx context.Context, dsn string, marker bool) (*store.Postgres, error) {
		writer, err := oldOpen(ctx, dsn, marker)
		if err == nil {
			opened <- writer
		}
		return writer, err
	}
	serveRun = func(a *app, ctx context.Context) error { err := oldRun(a, ctx); returned <- err; return err }
	serveBeforeHTTPShutdown = func(*api.Service) { pauseOnce.Do(func() { close(paused); <-resume }) }
	t.Cleanup(func() { servePostgresWriter, serveRun, serveBeforeHTTPShutdown = oldOpen, oldRun, oldShutdown })
	ctx, cancel := context.WithCancel(t.Context())
	done, exited := make(chan int, 1), make(chan struct{})
	go func() {
		defer close(exited)
		done <- RunWithDeps(ctx, []string{"serve", "--db-env", "METRONOME_TEST_DB", "--addr", "127.0.0.1:0", "--tick", "1h"}, io.Discard, io.Discard, Deps{})
	}()
	t.Cleanup(func() { cancel(); unblock(); awaitCLIValue(t, exited) })
	base := awaitCLIValue(t, address)
	cliPostgresState(t, base, "ready")
	writer := awaitCLIValue(t, opened)
	cancel()
	awaitCLIValue(t, paused)
	admin := cliPostgresAdmin(t, dsn)
	pid, replacement := replaceCLIWriter(t, dsn, admin)
	// Cache a failed release before serve's sequenced Release and deferred Close.
	releaseErr := writer.Release()
	if !errors.Is(releaseErr, store.ErrFenced) {
		t.Fatalf("release error: %v", releaseErr)
	}
	unblock()
	err := awaitCLIValue(t, returned)
	if !errors.Is(err, store.ErrFenced) || strings.Count(err.Error(), releaseErr.Error()) != 1 || strings.Count(err.Error(), store.ErrFenced.Error()) != 1 {
		t.Fatalf("release failure must be reported once: %v", err)
	}
	if code := awaitCLIValue(t, done); code != 1 {
		t.Fatalf("release failure exit=%d", code)
	}
	assertCLIWriterGone(t, admin, pid)
	if err := replacement.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	successor, err := store.OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal("release retained main:", err)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
}
