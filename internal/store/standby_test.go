package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func TestPostgresStandbyGate(t *testing.T) {
	if os.Getenv("METRONOME_TEST_POSTGRES_URL") == "" {
		t.Skip("METRONOME_TEST_POSTGRES_URL is not set; skipping the PostgreSQL run")
	}
	t.Run("version changed while waiting", func(t *testing.T) {
		dsn := pgtest.URL(t)
		incumbent, err := OpenPostgresWriter(t.Context(), dsn, true)
		if err != nil {
			t.Fatal(err)
		}
		defer incumbent.Close()
		admin := adminConnection(t, dsn)
		tx, err := admin.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackPostgres(tx)
		gate := postgresLockKey("metronome-gate-v1:", incumbent.schema)
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
			t.Fatal(err)
		}
		before := StandbyAttempts()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			candidate, err := OpenPostgresStandby(ctx, dsn, true, nil, nil)
			if candidate != nil {
				candidate.Close()
			}
			done <- err
		}()
		for {
			var waiting bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND mode='ShareLock' AND NOT granted AND classid::bigint=$1 AND objid::bigint=$2 AND objsubid=1)`, int64(uint32(uint64(gate)>>32)), int64(uint32(uint64(gate)))).Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("candidate never waited at gate")
			case <-time.After(time.Millisecond):
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO metronome_schema(version) VALUES ($1)`, postgresVersion+1); err != nil {
			t.Fatal(err)
		}
		if err := incumbent.Release(); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		err = <-done
		if err == nil || !strings.Contains(err.Error(), "version 4") || StandbyAttempts() != before {
			t.Fatalf("gated version change: %v", err)
		}
	})
	t.Run("append waits for candidate shared gate", func(t *testing.T) {
		dsn := pgtest.URL(t)
		writer, err := OpenPostgresWriter(t.Context(), dsn, true)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		observer := adminConnection(t, dsn)
		checked, resume := make(chan struct{}), make(chan struct{})
		old := standbyChecked
		standbyChecked = func() { close(checked); <-resume }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var resumeOnce sync.Once
		unblock := func() { resumeOnce.Do(func() { close(resume) }) }
		finished := make(chan struct{})
		defer func() { cancel(); unblock(); <-finished; standbyChecked = old }()
		candidateDone := make(chan error, 1)
		go func() {
			defer close(finished)
			candidate, err := OpenPostgresStandby(ctx, dsn, true, func() { cancel() }, nil)
			if candidate != nil {
				candidate.Close()
			}
			candidateDone <- err
		}()
		select {
		case <-checked:
		case err := <-candidateDone:
			t.Fatalf("candidate did not enter shared gate: %v", err)
		case <-ctx.Done():
			t.Fatal("candidate shared gate deadline")
		}
		appendDone := make(chan error, 1)
		go func() {
			_, err := writer.Append(context.Background(), []flow.Event{sampleEvent("one")})
			appendDone <- err
		}()
		waitPostgresLock(t, observer, int32(writer.conn.PgConn().PID()), false)
		unblock()
		<-candidateDone
		cancel()
		if err := <-appendDone; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ungated change after acquisition", func(t *testing.T) {
		url := pgtest.URL(t)
		writer := testPostgres(t, url)
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		admin := adminConnection(t, url)
		var catalog string
		candidate, err := OpenPostgresStandby(t.Context(), url, true, nil, func() {
			if _, err := admin.Exec(t.Context(), `ALTER TABLE events DROP COLUMN auth`); err != nil {
				t.Fatal(err)
			}
			catalog = postgresCatalog(t, admin)
		})
		if candidate != nil {
			candidate.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "incompatible events columns") {
			t.Fatalf("ungated change: %v", err)
		}
		if got := postgresCatalog(t, admin); got != catalog {
			t.Fatal("candidate changed catalog after failed check")
		}
		var exists bool
		if err := admin.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='events' AND column_name='auth')`).Scan(&exists); err != nil || exists {
			t.Fatalf("catalog altered: %v, %v", exists, err)
		}
	})
	for _, tc := range []struct{ name, ddl, want string }{
		{"sessions removed after acquisition", `DROP TABLE board_sessions`, "standby: missing board_sessions table"},
		{"sessions altered after acquisition", `ALTER TABLE board_sessions DROP COLUMN generation`, "standby: incompatible board_sessions columns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := pgtest.URL(t)
			writer := testPostgres(t, url)
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			admin := adminConnection(t, url)
			var catalog string
			candidate, err := OpenPostgresStandby(t.Context(), url, true, nil, func() {
				if _, err := admin.Exec(t.Context(), tc.ddl); err != nil {
					t.Fatal(err)
				}
				catalog = postgresCatalog(t, admin)
			})
			if candidate != nil {
				candidate.Close()
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("post-acquisition session check: %v, want %s", err, tc.want)
			}
			if postgresCatalog(t, admin) != catalog {
				t.Fatal("rejected standby repaired session schema")
			}
		})
	}
}

func TestPostgresLockHolderHighBit(t *testing.T) {
	url := pgtest.URL(t)
	checkLockHolder(t, url, url)
}

func TestPostgresStandbyUnprivilegedRole(t *testing.T) {
	url := pgtest.URL(t)
	checkLockHolder(t, url, pgtest.Role(t, url))
}

func checkLockHolder(t *testing.T, holderURL, observerURL string) {
	t.Helper()
	holder, observer := adminConnection(t, holderURL), adminConnection(t, observerURL)
	for _, key := range []int64{-2, -9223372034707292160} {
		marker := key + 1
		if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1), pg_advisory_lock($2)`, marker, key); err != nil {
			t.Fatal(err)
		}
		tx, err := observer.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pid, marked, err := postgresLockHolder(t.Context(), tx, key, marker)
		rollbackPostgres(tx)
		if err != nil || pid != int32(holder.PgConn().PID()) || !marked {
			t.Fatalf("holder %d marked=%v: %v", pid, marked, err)
		}
		if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_unlock_shared($1)`, marker); err != nil {
			t.Fatal(err)
		}
		tx, err = observer.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pid, marked, err = postgresLockHolder(t.Context(), tx, key, marker)
		rollbackPostgres(tx)
		if err != nil || pid != int32(holder.PgConn().PID()) || marked {
			t.Fatalf("unmarked holder %d marked=%v: %v", pid, marked, err)
		}
		if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresStandbyCheck(t *testing.T) {
	if os.Getenv("METRONOME_TEST_POSTGRES_URL") == "" {
		t.Skip("METRONOME_TEST_POSTGRES_URL is not set; skipping the PostgreSQL run")
	}
	const metadata = `CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());`
	errorsSeen := map[string]bool{}
	for _, tc := range []struct {
		name, setup string
		reject      bool
	}{
		{name: "empty"},
		{name: "no current schema", reject: true},
		{name: "foreign", setup: `CREATE TABLE events (seq bigint)`, reject: true},
		{name: "empty version", setup: metadata, reject: true},
		{name: "v1", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (1)`, reject: true},
		{name: "v2", setup: `DROP TABLE board_sessions; DROP TABLE skill_verified_pins; DROP TABLE skill_blobs; DELETE FROM metronome_schema; INSERT INTO metronome_schema(version) VALUES (2)`, reject: true},
		{name: "future", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (4)`, reject: true},
		{name: "foreign sessions", setup: `CREATE TABLE board_sessions (key_hash bytea)`, reject: true},
		{name: "missing events", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (3)`, reject: true},
		{name: "v3"},
		{name: "missing sessions", setup: `DROP TABLE board_sessions`, reject: true},
		{name: "altered sessions", setup: `ALTER TABLE board_sessions DROP COLUMN generation`, reject: true},
		{name: "altered events", setup: `ALTER TABLE events DROP COLUMN auth`, reject: true},
		{name: "unknown type", reject: true},
		{name: "later schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := pgtest.URL(t)
			if tc.name == "no current schema" {
				url = withoutCurrentSchema(t, url)
			}
			if tc.name == "v3" || tc.name == "v2" || tc.name == "unknown type" || tc.name == "missing sessions" || tc.name == "altered sessions" || tc.name == "altered events" {
				writer := testPostgres(t, url)
				if tc.name == "unknown type" {
					if _, err := writer.Append(t.Context(), []flow.Event{sampleEvent("unknown")}); err != nil {
						t.Fatal(err)
					}
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "later schema" {
				later := pgtest.URL(t)
				writer := testPostgres(t, later)
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				url = withLaterSchema(t, url, later)
			}
			if tc.setup != "" {
				admin := adminConnection(t, url)
				if _, err := admin.Exec(t.Context(), tc.setup); err != nil {
					t.Fatal(err)
				}
			}
			admin := adminConnection(t, url)
			catalog := postgresCatalog(t, admin)
			before := StandbyAttempts()
			writer, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
			if writer != nil {
				defer writer.Close()
			}
			if (err != nil) != tc.reject {
				t.Fatalf("standby: %v", err)
			}
			if !tc.reject {
				admin := adminConnection(t, url)
				var count int
				if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname IN ('events','metronome_schema','board_sessions','skill_blobs','skill_verified_pins')`).Scan(&count); err != nil || count != 5 {
					t.Fatal(fmt.Sprintf("target tables: %d, %v", count, err))
				}
			}
			if !tc.reject {
				var version, indexes int
				if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&version); err != nil || version != 3 {
					t.Fatal("standby version", version, err)
				}
				if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='board_sessions' AND indexname IN ('board_sessions_actor_expiry','board_sessions_expiry')`).Scan(&indexes); err != nil || indexes != 2 {
					t.Fatal("standby indexes", indexes, err)
				}
			}
			if tc.reject {
				if postgresCatalog(t, admin) != catalog {
					t.Fatal("rejected standby changed catalog")
				}
				if StandbyAttempts() != before {
					t.Fatal("incompatible standby attempted writer lock")
				}
				if errorsSeen[err.Error()] {
					t.Fatalf("duplicate error: %v", err)
				}
				errorsSeen[err.Error()] = true
			}
		})
	}
}

func withLaterSchema(t *testing.T, target, later string) string {
	t.Helper()
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	other, err := url.Parse(later)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", query.Get("search_path")+","+other.Query().Get("search_path"))
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// Wait for an observed advisory lock rather than assuming goroutine scheduling.
func waitPostgresLock(t *testing.T, conn *pgx.Conn, pid int32, granted bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var present bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=$1 AND granted=$2)`, pid, granted).Scan(&present); err != nil {
			t.Fatal("observe advisory lock:", err)
		}
		if present {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("advisory lock not observed")
		case <-time.After(time.Millisecond):
		}
	}
}

func postgresCatalog(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	var catalog string
	err := conn.QueryRow(t.Context(), `SELECT COALESCE(string_agg(c.relname || ':' || c.relkind::text || ':' || a.attname || ':' || a.atttypid::text || ':' || a.attnotnull::text, ',' ORDER BY c.relname,a.attnum),'') FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid WHERE n.nspname=current_schema() AND a.attnum>0 AND NOT a.attisdropped`).Scan(&catalog)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestPostgresStandbyLegacyHolderSwap(t *testing.T) {
	dsn := pgtest.URL(t)
	incumbent, err := OpenPostgresWriter(t.Context(), dsn, true)
	if err != nil {
		t.Fatal(err)
	}
	defer incumbent.Close()
	admin := adminConnection(t, dsn)
	var before uint64
	swapped := false
	candidate, err := OpenPostgresStandby(t.Context(), dsn, true, func() {
		if swapped {
			return
		}
		swapped = true
		tx, err := admin.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackPostgres(tx)
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, postgresLockKey("metronome-gate-v1:", incumbent.schema)); err != nil {
			t.Fatal(err)
		}
		if err := incumbent.Release(); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, postgresLockKey("metronome:", incumbent.schema)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		before = StandbyAttempts()
	}, nil)
	if candidate != nil {
		candidate.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "does not support handoff") || !swapped || StandbyAttempts() != before {
		t.Fatalf("legacy swap: %v", err)
	}
}

func withoutCurrentSchema(t *testing.T, dsn string) string {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid test URL")
	}
	query := parsed.Query()
	query.Set("search_path", query.Get("search_path")+"_absent")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func TestPostgresStandbySessionColumns(t *testing.T) {
	for _, ddl := range []string{
		`DROP TABLE board_sessions; CREATE TABLE board_sessions(key_hash text)`,
		`ALTER TABLE board_sessions ALTER COLUMN expires_at TYPE text`,
		`ALTER TABLE board_sessions ALTER COLUMN actor DROP NOT NULL`,
		`ALTER TABLE board_sessions ADD COLUMN extra text`,
		`ALTER TABLE board_sessions RENAME COLUMN envelope TO other`,
		`ALTER TABLE board_sessions DROP COLUMN generation; ALTER TABLE board_sessions ADD COLUMN generation bigint NOT NULL DEFAULT 1`,
	} {
		t.Run(ddl, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			s.Close()
			admin := adminConnection(t, url)
			if _, err := admin.Exec(t.Context(), ddl); err != nil {
				t.Fatal(err)
			}
			var version int
			if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&version); err != nil || version != 3 {
				t.Fatal("fixture is not v3", err)
			}
			before := postgresCatalog(t, admin)
			attempts := StandbyAttempts()
			s, err := OpenPostgresStandby(t.Context(), url, false, nil, nil)
			if s != nil {
				s.Close()
			}
			if err == nil || err.Error() != "standby: incompatible board_sessions columns" {
				t.Fatal("wrong columns accepted", err)
			}
			if StandbyAttempts() != attempts || postgresCatalog(t, admin) != before {
				t.Fatal("rejection changed database or attempted main")
			}
		})
	}
}

func TestPostgresStandbySkillRelations(t *testing.T) {
	for _, change := range []string{
		`DROP TABLE skill_verified_pins`,
		`DROP TABLE skill_verified_pins; DROP TABLE skill_blobs`,
		`ALTER TABLE skill_blobs ALTER COLUMN size TYPE integer`,
		`ALTER TABLE skill_verified_pins ALTER COLUMN verified_at DROP NOT NULL`,
	} {
		t.Run(change, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			s.Close()
			admin := adminConnection(t, url)
			if _, err := admin.Exec(t.Context(), change); err != nil {
				t.Fatal(err)
			}
			before := StandbyAttempts()
			other, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
			if other != nil {
				other.Close()
			}
			if err == nil || StandbyAttempts() != before {
				t.Fatalf("malformed skill relations accepted: %v", err)
			}
			if change == `DROP TABLE skill_verified_pins; DROP TABLE skill_blobs` && !strings.HasPrefix(err.Error(), "standby: missing skill_blobs table; ") {
				t.Fatalf("skill relations were not checked in lock order: %v", err)
			}
		})
	}
}
