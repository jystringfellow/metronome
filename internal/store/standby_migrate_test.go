package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func olderLog(t *testing.T) []flow.Event {
	t.Helper()
	db, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "older.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		if _, err := eng.CreateWorkstream(t.Context(), "owner", name, name, flow.PartialLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.Load(t.Context())
	if err != nil || len(events) == 0 {
		t.Fatalf("older log: %d events, %v", len(events), err)
	}
	return events
}

func insertEvents(t *testing.T, admin *pgx.Conn, events []flow.Event) {
	t.Helper()
	for _, ev := range events {
		auth, err := encodeAuth(ev.Auth)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq, id, type, at, actor, data, auth) VALUES ($1, $2, $3, $4, $5, $6, $7)`, ev.Seq, ev.ID, ev.Type, ev.At.UTC().Format(time.RFC3339Nano), ev.Actor, []byte(ev.Data), auth); err != nil {
			t.Fatal(err)
		}
	}
}

func holdOlderWriter(t *testing.T, url string) func() {
	t.Helper()
	holder := adminConnection(t, url)
	var schema string
	if err := holder.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1), pg_advisory_lock($2)`, postgresLockKey("metronome-handoff-v1:", schema), postgresLockKey("metronome:", schema)); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
	}
}

type standbyResult struct {
	s   *Postgres
	err error
}

func startStandby(ctx context.Context, url string, migrations []postgresMigration) (<-chan struct{}, <-chan standbyResult) {
	waiting, done := make(chan struct{}, 1024), make(chan standbyResult, 1)
	go func() {
		s, err := openPostgresStandby(ctx, url, true, func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}, nil, migrations)
		done <- standbyResult{s, err}
	}()
	return waiting, done
}

func awaitWaiting(t *testing.T, waiting <-chan struct{}, done <-chan standbyResult, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for range n {
		select {
		case <-waiting:
		case r := <-done:
			if r.s != nil {
				r.s.Close()
			}
			t.Fatalf("standby stopped waiting: %v", r.err)
		case <-deadline:
			t.Fatal("standby did not wait")
		}
	}
}

func awaitStandby(t *testing.T, done <-chan standbyResult) *Postgres {
	t.Helper()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		t.Cleanup(func() { r.s.Close() })
		return r.s
	case <-time.After(10 * time.Second):
		t.Fatal("standby did not take over")
		return nil
	}
}

func TestPostgresStandbyBehindSchema(t *testing.T) {
	addNotes := AppliedMigration{From: 3, To: 4, MinReader: 3, Name: "add example notes"}
	for _, tc := range []struct {
		name, shape string
		migrations  []postgresMigration
		applied     []AppliedMigration
	}{
		{"one version behind", "v3.sql", examplePostgresMigrations[:1], []AppliedMigration{addNotes}},
		{"missing skill tables", "v3-sessions.sql", postgresMigrations, nil},
		{"missing skill tables and one version behind", "v3-sessions.sql", examplePostgresMigrations[:1], []AppliedMigration{addNotes}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := freshPostgresShape(t, tc.migrations)
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			buildFrozenShape(t, admin, tc.shape)
			older := olderLog(t)
			insertEvents(t, admin, older)
			release := holdOlderWriter(t, url)
			catalog, rows := postgresShape(t, admin), schemaRows(t, admin)

			waiting, done := startStandby(t.Context(), url, tc.migrations)
			awaitWaiting(t, waiting, done, 3)
			if diff := diffCatalogs(catalog, postgresShape(t, admin)); diff != "" {
				t.Fatalf("a waiting standby changed the schema:\n%s", diff)
			}
			if !reflect.DeepEqual(schemaRows(t, admin), rows) {
				t.Fatal("a waiting standby recorded a schema version")
			}
			var count int
			if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM events`).Scan(&count); err != nil || count != len(older) {
				t.Fatalf("a waiting standby wrote events: %d, %v", count, err)
			}

			release()
			s := awaitStandby(t, done)
			if !reflect.DeepEqual(s.AppliedMigrations(), tc.applied) {
				t.Fatalf("takeover applied %+v, want %+v", s.AppliedMigrations(), tc.applied)
			}
			if diff := diffCatalogs(fresh, postgresShape(t, admin)); diff != "" {
				t.Fatalf("a migrated standby schema differs from a fresh one:\n%s", diff)
			}
			if got := schemaRows(t, admin); got[len(got)-1].Version != postgresSchemaVersion(tc.migrations) {
				t.Fatalf("schema rows after takeover %+v", got)
			}
			loaded, err := s.Load(t.Context())
			if err != nil || len(loaded) != len(older) {
				t.Fatalf("events after takeover: %d, %v", len(loaded), err)
			}
			for i := range older {
				if !sameEvent(older[i], loaded[i]) {
					t.Fatalf("event %d changed across the migration", i+1)
				}
			}
			if err := compareReplay(t.Context(), older, loaded); err != nil {
				t.Fatal(err)
			}
			later := sampleEvent("after-takeover")
			later.Type = flow.EvSkillRegistered
			if _, err := s.Append(t.Context(), []flow.Event{later}); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			migrated := postgresShape(t, admin)
			again, err := openPostgresStandby(t.Context(), url, true, nil, nil, tc.migrations)
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if len(again.AppliedMigrations()) != 0 {
				t.Fatalf("a later standby applied %+v", again.AppliedMigrations())
			}
			if diff := diffCatalogs(migrated, postgresShape(t, admin)); diff != "" {
				t.Fatalf("a later standby changed the schema:\n%s", diff)
			}
		})
	}
}

func TestPostgresStandbyBehindMigrationRace(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	insertEvents(t, admin, olderLog(t))
	release := holdOlderWriter(t, url)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waitingA, doneA := startStandby(ctx, url, examplePostgresMigrations[:1])
	waitingB, doneB := startStandby(ctx, url, examplePostgresMigrations[:1])
	awaitWaiting(t, waitingA, doneA, 1)
	awaitWaiting(t, waitingB, doneB, 1)
	release()

	var winner *Postgres
	loserWaiting, loserDone := waitingB, doneB
	select {
	case r := <-doneA:
		winner = r.s
		if r.err != nil {
			t.Fatal(r.err)
		}
	case r := <-doneB:
		winner, loserWaiting, loserDone = r.s, waitingA, doneA
		if r.err != nil {
			t.Fatal(r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no standby took over")
	}
	if len(winner.AppliedMigrations()) != 1 {
		t.Fatalf("winner applied %+v", winner.AppliedMigrations())
	}
	for len(loserWaiting) > 0 {
		<-loserWaiting
	}
	awaitWaiting(t, loserWaiting, loserDone, 2)
	if err := winner.Close(); err != nil {
		t.Fatal(err)
	}
	loser := awaitStandby(t, loserDone)
	if len(loser.AppliedMigrations()) != 0 {
		t.Fatalf("loser applied %+v", loser.AppliedMigrations())
	}
	additive := 3
	if rows := schemaRows(t, admin); !reflect.DeepEqual(rows, []schemaRow{{3, nil}, {4, &additive}}) {
		t.Fatalf("schema rows %+v", rows)
	}
}

func TestPostgresStandbyBehindDamageRefused(t *testing.T) {
	for _, tc := range []struct{ name, ddl, want string }{
		{"empty version table", `DELETE FROM metronome_schema`, "standby: empty version table"},
		{"pre-baseline version", `UPDATE metronome_schema SET version = 2`, "standby: incompatible schema version 2; start a writer without --standby to migrate it to v4"},
		{"missing events", `DROP TABLE events`, "standby: missing events table"},
		{"events column type", `ALTER TABLE events ALTER COLUMN data TYPE text`, "standby: incompatible events columns"},
		{"metadata columns", `ALTER TABLE metronome_schema ADD COLUMN extra text`, "standby: incompatible metronome_schema columns"},
		{"missing sessions", `DROP TABLE board_sessions`, "standby: missing board_sessions table"},
		{"one skill table", `DROP TABLE skill_verified_pins`, "standby: missing skill_verified_pins table"},
		{"skill column type", `ALTER TABLE skill_blobs ALTER COLUMN size TYPE integer`, "standby: incompatible skill_blobs columns"},
		{"unknown event type", `INSERT INTO events(seq, id, type, at, actor, data) VALUES (1, 'x', 'example', '2026-12-01T00:00:00Z', 'pat', '{}')`, "standby: unknown stored event type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			buildFrozenShape(t, admin, "v3.sql")
			if _, err := admin.Exec(t.Context(), tc.ddl); err != nil {
				t.Fatal(err)
			}
			catalog, attempts := postgresCatalog(t, admin), StandbyAttempts()
			s, err := openPostgresStandby(t.Context(), url, true, nil, nil, examplePostgresMigrations[:1])
			if err == nil {
				s.Close()
				t.Fatal("a damaged behind schema was accepted")
			}
			if err.Error() != tc.want {
				t.Fatalf("error %q, want %q", err, tc.want)
			}
			if StandbyAttempts() != attempts || postgresCatalog(t, admin) != catalog {
				t.Fatal("a refused standby attempted the lock or changed the schema")
			}
		})
	}
}

func TestPostgresStandbyRollingUpgrade(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	older := olderLog(t)
	insertEvents(t, admin, older)
	old, err := openPostgresWriter(t.Context(), url, true, postgresMigrations)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()

	waiting, done := startStandby(t.Context(), url, examplePostgresMigrations[:1])
	awaitWaiting(t, waiting, done, 2)
	during := sampleEvent("during-overlap")
	during.Type = flow.EvSkillRegistered
	if _, err := old.Append(t.Context(), []flow.Event{during}); err != nil {
		t.Fatalf("the old writer stopped serving while the new pod waited: %v", err)
	}
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	upgraded := awaitStandby(t, done)
	if len(upgraded.AppliedMigrations()) != 1 {
		t.Fatalf("upgrade applied %+v", upgraded.AppliedMigrations())
	}
	events, err := upgraded.Load(t.Context())
	if err != nil || len(events) != len(older)+1 || events[len(older)].ID != "during-overlap" {
		t.Fatalf("events after upgrade: %d, %v", len(events), err)
	}
	if err := compareReplay(t.Context(), older, events[:len(older)]); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	rollback, err := openPostgresStandby(t.Context(), url, true, nil, nil, postgresMigrations)
	if err != nil {
		t.Fatalf("an earlier standby refused the additive v4 schema: %v", err)
	}
	defer rollback.Close()
	if len(rollback.AppliedMigrations()) != 0 {
		t.Fatalf("rollback applied %+v", rollback.AppliedMigrations())
	}
	if got, err := rollback.Load(t.Context()); err != nil || len(got) != len(events) {
		t.Fatalf("rollback events: %d, %v", len(got), err)
	}
}

// A newer writer that applies a migration this standby cannot read while the
// standby waits must end the wait, not leave it reporting a healthy standby.
func TestPostgresStandbyNoticesNewerSchemaWhileWaiting(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	insertEvents(t, admin, olderLog(t))
	release := holdOlderWriter(t, url)
	defer release()
	checks := standbyFullChecks.Load()
	waiting, done := startStandby(t.Context(), url, postgresMigrations)
	awaitWaiting(t, waiting, done, 3)
	if got := standbyFullChecks.Load() - checks; got != 1 {
		t.Fatalf("waiting standby ran %d full checks before the migration, want 1", got)
	}
	if _, err := admin.Exec(t.Context(), `ALTER TABLE metronome_schema ADD COLUMN IF NOT EXISTS min_reader integer; INSERT INTO metronome_schema(version, min_reader) VALUES (4, 4)`); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.s != nil {
			r.s.Close()
		}
		if r.err == nil || !strings.Contains(r.err.Error(), "needs a metronome that supports at least v4") {
			t.Fatalf("standby ended with %v, want an incompatible-schema error", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("standby kept waiting behind a schema it cannot read")
	}
}
