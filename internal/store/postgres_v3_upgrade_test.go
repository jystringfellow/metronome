package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

const sessionOnlyV3Events = `CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '')`

func createSessionOnlyV3(t *testing.T, admin *pgx.Conn) {
	t.Helper()
	for _, statement := range []string{
		`CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`,
		`INSERT INTO metronome_schema(version) VALUES (3)`,
		sessionOnlyV3Events,
		`INSERT INTO events(seq, id, type, at, actor, data) VALUES (1, 'old/0', 'example', '2026-12-01T00:00:00Z', 'pat', '{}')`,
		postgresBoardSessionsDDL, boardSessionsActorIndex, boardSessionsExpiryIndex,
	} {
		if _, err := admin.Exec(t.Context(), statement); err != nil {
			t.Fatalf("cannot build the session-only v3 schema: %v", err)
		}
	}
}

func postgresTableExists(t *testing.T, admin *pgx.Conn, table string) bool {
	t.Helper()
	var exists bool
	if err := admin.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestPostgresUpgradesSessionOnlyV3(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	createSessionOnlyV3(t, admin)
	want := []flow.Event{{Seq: 1, ID: "old/0", Type: "example", At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Actor: "pat", Data: []byte(`{}`)}}
	for round := 0; round < 2; round++ {
		s := testPostgres(t, url)
		events, err := s.Load(t.Context())
		if err != nil || !reflect.DeepEqual(events, want) {
			t.Fatalf("round %d events: %+v, %v", round, events, err)
		}
		for _, table := range []string{"skill_blobs", "skill_verified_pins"} {
			if !postgresTableExists(t, admin, table) {
				t.Fatalf("round %d: %s was not created", round, table)
			}
		}
		var versions int
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM metronome_schema WHERE version = $1`, postgresVersion).Scan(&versions); err != nil || versions != 1 {
			t.Fatalf("round %d: schema version rows %d: %v", round, versions, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresSessionOnlyV3WriterRace(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	createSessionOnlyV3(t, admin)
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			s, err := OpenPostgres(context.Background(), url)
			if err == nil {
				err = s.Close()
			}
			results <- err
		}()
	}
	var opened int
	for i := 0; i < 2; i++ {
		if err := <-results; err == nil {
			opened++
		} else if !errors.Is(err, ErrLocked) {
			t.Fatalf("unexpected error from a racing writer: %v", err)
		}
	}
	if opened == 0 {
		t.Fatal("no writer opened the session-only v3 schema")
	}
	for _, table := range []string{"skill_blobs", "skill_verified_pins"} {
		if !postgresTableExists(t, admin, table) {
			t.Fatalf("%s was not created", table)
		}
	}
}

func TestPostgresV3PartialShapesStillRefused(t *testing.T) {
	for _, shape := range []struct {
		name, extra, missing string
	}{
		{"one skill table only", `CREATE TABLE skill_blobs (digest text PRIMARY KEY)`, "skill_verified_pins"},
		{"no sessions table", `DROP TABLE board_sessions`, "board_sessions"},
		{"no events table", `DROP TABLE events`, "events"},
	} {
		t.Run(shape.name, func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			createSessionOnlyV3(t, admin)
			if _, err := admin.Exec(t.Context(), shape.extra); err != nil {
				t.Fatal(err)
			}
			s, err := OpenPostgres(t.Context(), url)
			if err == nil {
				s.Close()
				t.Fatal("a damaged v3 schema was accepted")
			}
			if !strings.Contains(err.Error(), "missing "+shape.missing+" table") {
				t.Fatalf("error %q does not name %s", err, shape.missing)
			}
			if shape.name == "one skill table only" && postgresTableExists(t, admin, "skill_verified_pins") {
				t.Fatal("refusing a partial shape created a table")
			}
		})
	}
}

func TestPostgresStandbyDoesNotCreateSkillTables(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	createSessionOnlyV3(t, admin)
	s, err := OpenPostgresStandby(t.Context(), url, false, func() {}, func() {})
	if err == nil {
		s.Close()
		t.Fatal("a standby accepted a schema without the skill tables")
	}
	if !strings.Contains(err.Error(), "missing skill_blobs table") {
		t.Fatalf("standby error: %v", err)
	}
	for _, table := range []string{"skill_blobs", "skill_verified_pins"} {
		if postgresTableExists(t, admin, table) {
			t.Fatalf("a standby created %s", table)
		}
	}
}
