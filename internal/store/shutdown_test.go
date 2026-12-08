package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

// A transaction gate is an observable barrier inside Append's admitted critical
// section. Closing admission must not need that section's mutex.
func TestPostgresReleaseAdmittedAppend(t *testing.T) {
	dsn := pgtest.URL(t)
	writer := testPostgres(t, dsn)
	admin := adminConnection(t, dsn)
	gate := postgresLockKey("metronome-gate-v1:", writer.schema)
	tx, err := admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackPostgres(tx)
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		_, err := writer.Append(context.Background(), []flow.Event{sampleEvent("admitted")})
		first <- err
	}()
	waitPostgresLock(t, admin, int32(writer.conn.PgConn().PID()), false)
	queued := make(chan error, 1)
	go func() {
		_, err := writer.Append(context.Background(), []flow.Event{sampleEvent("queued")})
		queued <- err
	}()
	writer.StopAdmission()
	released := make(chan error, 1)
	go func() { released <- writer.Release() }()
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, done := range []chan error{first, queued, released} {
		select {
		case err := <-done:
			if done == queued {
				if !errors.Is(err, ErrReleased) {
					t.Fatalf("queued: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		case <-time.After(35 * time.Second):
			t.Fatal("append/release did not settle")
		}
	}
	var count int
	if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE id='admitted'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("admitted count %d: %v", count, err)
	}
	if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE id='queued'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("queued count %d: %v", count, err)
	}
	successor, err := OpenPostgres(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	// The released session remains open: acquisition proves explicit main unlock.
	if writer.conn.IsClosed() {
		t.Fatal("release closed session")
	}
}

// Inspect real server locks immediately before marker unlock. Reaching this
// query also proves Release observed a true result from explicit main unlock.
type postgresReleaseTrace struct {
	observer     *pgx.Conn
	main, marker int64
	pid          int32
	observed     bool
	err          error
}

func (trace *postgresReleaseTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "pg_advisory_unlock_shared") {
		return ctx
	}
	var acquired, marked bool
	trace.err = trace.observer.QueryRow(ctx, `SELECT pg_try_advisory_lock($1), EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=$2 AND granted AND mode='ShareLock' AND objsubid=1 AND classid::bigint=$3 AND objid::bigint=$4)`, trace.main, trace.pid, int64(uint32(uint64(trace.marker)>>32)), int64(uint32(uint64(trace.marker)))).Scan(&acquired, &marked)
	trace.observed = acquired && marked
	if acquired {
		_, err := trace.observer.Exec(ctx, `SELECT pg_advisory_unlock($1)`, trace.main)
		trace.err = errors.Join(trace.err, err)
	}
	return ctx
}
func (*postgresReleaseTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPostgresReleaseLockOrder(t *testing.T) {
	dsn := pgtest.URL(t)
	trace := &postgresReleaseTrace{observer: adminConnection(t, dsn)}
	writer, err := newPostgres(dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	writer.config.Tracer = trace
	if err := writer.connect(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	trace.main = postgresLockKey("metronome:", writer.schema)
	trace.marker = postgresLockKey("metronome-handoff-v1:", writer.schema)
	trace.pid = int32(writer.conn.PgConn().PID())
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	if trace.err != nil || !trace.observed {
		t.Fatalf("main/marker release order: observed=%v, %v", trace.observed, trace.err)
	}
	if writer.conn.IsClosed() {
		t.Fatal("session closed before explicit release finished")
	}
	var markerHeld bool
	if err := trace.observer.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=$1 AND granted)`, trace.pid).Scan(&markerHeld); err != nil || markerHeld {
		t.Fatalf("locks retained after Release: %v %v", markerHeld, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !writer.conn.IsClosed() {
		t.Fatal("session did not close after main and marker release")
	}
}

func TestPostgresReleaseLostMain(t *testing.T) {
	writer := testPostgres(t, pgtest.URL(t))
	if _, err := writer.conn.Exec(t.Context(), `SELECT pg_advisory_unlock($1)`, postgresLockKey("metronome:", writer.schema)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Release(); !errors.Is(err, ErrFenced) {
		t.Fatalf("missing explicit unlock proof: %v", err)
	}
	select {
	case <-writer.Fenced():
	default:
		t.Fatal("release did not notify fence")
	}
}
