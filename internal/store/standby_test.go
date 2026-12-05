package store

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func TestPostgresStandbyGate(t *testing.T) {
	if os.Getenv("METRONOME_TEST_POSTGRES_URL") == "" {
		t.Skip("METRONOME_TEST_POSTGRES_URL is not set; skipping the PostgreSQL run")
	}
	t.Run("version changed while waiting", func(t *testing.T) {
		url := pgtest.URL(t)
		incumbent, err := OpenPostgresWriter(t.Context(), url, true)
		if err != nil {
			t.Fatal(err)
		}
		defer incumbent.Close()
		admin := adminConnection(t, url)
		var before uint64
		changed := false
		candidate, err := OpenPostgresStandby(t.Context(), url, true, func() {
			if changed {
				return
			}
			changed = true
			before = StandbyAttempts()
			tx, err := admin.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackPostgres(tx)
			if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1)`, postgresLockKey("metronome-gate-v1:", incumbent.schema)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), `INSERT INTO metronome_schema(version) VALUES (3)`); err != nil {
				t.Fatal(err)
			}
			if err := incumbent.Release(); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
		}, nil)
		if candidate != nil {
			candidate.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "version 3") || !changed || StandbyAttempts() != before {
			t.Fatalf("changed version: %v", err)
		}
	})
	t.Run("append waits for shared gate", func(t *testing.T) {
		url := pgtest.URL(t)
		writer := testPostgres(t, url)
		observer := adminConnection(t, url)
		gate := postgresLockKey("metronome-gate-v1:", writer.schema)
		if _, err := observer.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1)`, gate); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := writer.Append(context.Background(), []flow.Event{sampleEvent("one")}); done <- err }()
		select {
		case err := <-done:
			t.Fatalf("append completed while shared gate held: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if _, err := observer.Exec(t.Context(), `SELECT pg_advisory_unlock_shared($1)`, gate); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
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
		candidate, err := OpenPostgresStandby(t.Context(), url, true, nil, func() {
			if _, err := admin.Exec(t.Context(), `ALTER TABLE events DROP COLUMN auth`); err != nil {
				t.Fatal(err)
			}
		})
		if candidate != nil {
			candidate.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "incompatible events columns") {
			t.Fatalf("ungated change: %v", err)
		}
		var exists bool
		if err := admin.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='events' AND column_name='auth')`).Scan(&exists); err != nil || exists {
			t.Fatalf("catalog altered: %v, %v", exists, err)
		}
	})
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
		{name: "foreign", setup: `CREATE TABLE events (seq bigint)`, reject: true},
		{name: "empty version", setup: metadata, reject: true},
		{name: "v1", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (1)`, reject: true},
		{name: "v3", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (3)`, reject: true},
		{name: "missing events", setup: metadata + `INSERT INTO metronome_schema(version) VALUES (2)`, reject: true},
		{name: "v2"},
		{name: "unknown type", reject: true},
		{name: "later schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := pgtest.URL(t)
			if tc.name == "v2" || tc.name == "unknown type" {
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
			before := StandbyAttempts()
			writer, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
			if writer != nil {
				defer writer.Close()
			}
			if (err != nil) != tc.reject {
				t.Fatalf("standby: %v", err)
			}
			if tc.reject {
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
