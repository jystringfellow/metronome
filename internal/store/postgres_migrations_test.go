package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

// postgresSchemaDigests records the digest of the fresh-schema DDL for each
// schema version. A DDL change without a new version and entry fails
// TestPostgresSchemaDDLHasVersion. Never edit an existing entry.
var postgresSchemaDigests = map[int]string{
	3: "e9d46d439ebb0f7f70f50ab70d12bf3468d9e1fce303f38c98a5b2574c5dd719",
}

// frozenPostgresShapes lists every released schema shape under
// testdata/postgres with the digest of its frozen DDL. Never edit a frozen
// file or its digest; add a new vN.sql for each new schema version.
var frozenPostgresShapes = []struct {
	file    string
	version int
	digest  string
}{
	{"v1.sql", 1, "f64d795bfe2152b5db2731d1343f45a3d696480827018a086cd8ca661fe2f2e1"},
	{"v2.sql", 2, "1d223bb2546bd8541f75ff78f8414dfca888461e098713e2fca7e09e8c9c523b"},
	{"v3-sessions.sql", 3, "126494c0a8ecc72c1030af95828c3987903fc279ab6c92f020f05ba7306b4062"},
	{"v3.sql", 3, "1f1b13c01ed6c364ddf07e78c32562f5fe7f7b15158bea82f24bf642c1585f2c"},
}

func postgresFreshDDL(migrations []postgresMigration) string {
	parts := []string{postgresSchemaTableDDL, postgresEventsDDL, postgresBoardSessionsDDL, boardSessionsActorIndex, boardSessionsExpiryIndex, postgresSkillsDDL}
	for _, step := range migrations {
		parts = append(parts, fmt.Sprintf("-- v%d min_reader=%d", step.version, step.minReader), postgresMinReaderDDL("schema"))
		parts = append(parts, step.ddl("schema")...)
	}
	return strings.Join(parts, "\n;\n")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func checkPostgresMigrationList(t *testing.T, migrations []postgresMigration) {
	t.Helper()
	version, minReader := postgresBaseVersion, postgresBaseVersion
	for _, step := range migrations {
		if step.version != version+1 {
			t.Fatalf("migration v%d does not follow v%d", step.version, version)
		}
		if step.minReader < minReader || step.minReader > step.version {
			t.Fatalf("migration v%d minimum reader v%d must be between v%d and v%d", step.version, step.minReader, minReader, step.version)
		}
		if step.name == "" || len(step.ddl("schema")) == 0 {
			t.Fatalf("migration v%d needs a name and DDL", step.version)
		}
		version, minReader = step.version, step.minReader
	}
}

func TestPostgresMigrationsOrdered(t *testing.T) {
	checkPostgresMigrationList(t, postgresMigrations)
	checkPostgresMigrationList(t, examplePostgresMigrations)
	if postgresVersion != postgresSchemaVersion(postgresMigrations) {
		t.Fatalf("postgresVersion %d does not match the migration list", postgresVersion)
	}
}

func TestPostgresSchemaDDLHasVersion(t *testing.T) {
	got := sha256Hex([]byte(postgresFreshDDL(postgresMigrations)))
	want, ok := postgresSchemaDigests[postgresVersion]
	if !ok {
		t.Fatalf("schema v%d has no recorded DDL digest; record %s after adding testdata/postgres/v%d.sql", postgresVersion, got, postgresVersion)
	}
	if got != want {
		t.Fatalf("the PostgreSQL schema DDL changed without a version bump (digest %s, v%d recorded %s): add a migration step, a frozen testdata/postgres/vN.sql and a digest for the new version", got, postgresVersion, want)
	}
	latest := 0
	for _, shape := range frozenPostgresShapes {
		data, err := os.ReadFile(filepath.Join("testdata", "postgres", shape.file))
		if err != nil {
			t.Fatal(err)
		}
		if digest := sha256Hex(data); digest != shape.digest {
			t.Fatalf("frozen shape %s changed (digest %s, recorded %s); frozen shapes are never edited", shape.file, digest, shape.digest)
		}
		latest = max(latest, shape.version)
	}
	if latest != postgresVersion {
		t.Fatalf("no frozen shape for schema v%d; add testdata/postgres/v%d.sql", postgresVersion, postgresVersion)
	}
	entries, err := os.ReadDir(filepath.Join("testdata", "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(frozenPostgresShapes) {
		t.Fatalf("testdata/postgres holds %d files but %d frozen shapes are listed", len(entries), len(frozenPostgresShapes))
	}
}

func TestAppliedMigrationString(t *testing.T) {
	got := AppliedMigration{From: 3, To: 4, MinReader: 3, Name: "add example notes"}.String()
	if got != "PostgreSQL schema migrated v3 -> v4: add example notes (minimum reader v3)" {
		t.Fatal(got)
	}
}

// examplePostgresMigrations stand in for future steps: v4 is additive, so its
// minimum reader stays v3; v5 renames a column, so it raises it to v5.
var examplePostgresMigrations = append(slices.Clone(postgresMigrations),
	postgresMigration{version: 4, minReader: 3, name: "add example notes", ddl: func(schema string) []string {
		return []string{
			`CREATE TABLE ` + pgx.Identifier{schema, "example_notes"}.Sanitize() + ` (id text PRIMARY KEY, note text)`,
			`ALTER TABLE ` + pgx.Identifier{schema, "events"}.Sanitize() + ` ADD COLUMN example_note text`,
			`CREATE INDEX example_events_actor ON ` + pgx.Identifier{schema, "events"}.Sanitize() + ` (actor)`,
		}
	}},
	postgresMigration{version: 5, minReader: 5, name: "rename example notes", ddl: func(schema string) []string {
		return []string{`ALTER TABLE ` + pgx.Identifier{schema, "events"}.Sanitize() + ` RENAME COLUMN example_note TO example_label`}
	}},
)

func postgresShape(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	var schema string
	if err := conn.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, query := range []string{
		`SELECT 'column ' || c.relname || '.' || a.attnum || ' ' || a.attname || ' ' || pg_catalog.format_type(a.atttypid,a.atttypmod) || CASE WHEN a.attnotnull THEN ' not null' ELSE '' END || COALESCE(' default ' || pg_catalog.pg_get_expr(d.adbin, d.adrelid), '')
			FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid=a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
			WHERE n.nspname=$1 AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped`,
		`SELECT 'constraint ' || c.relname || ' ' || k.conname || ' ' || pg_catalog.pg_get_constraintdef(k.oid)
			FROM pg_catalog.pg_constraint k JOIN pg_catalog.pg_class c ON c.oid=k.conrelid JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=$1`,
		`SELECT 'index ' || indexname || ' ' || replace(indexdef, quote_ident(schemaname) || '.', '') FROM pg_catalog.pg_indexes WHERE schemaname=$1`,
	} {
		rows, err := conn.Query(t.Context(), query, schema)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(out)
	return out
}

func freshPostgresShape(t *testing.T, migrations []postgresMigration) []string {
	t.Helper()
	url := pgtest.URL(t)
	s, err := openPostgresWriter(t.Context(), url, false, migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return postgresShape(t, adminConnection(t, url))
}

func diffCatalogs(want, got []string) string {
	var lines []string
	for _, line := range want {
		if !slices.Contains(got, line) {
			lines = append(lines, "- "+line)
		}
	}
	for _, line := range got {
		if !slices.Contains(want, line) {
			lines = append(lines, "+ "+line)
		}
	}
	return strings.Join(lines, "\n")
}

func buildFrozenShape(t *testing.T, admin *pgx.Conn, file string) {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join("testdata", "postgres", file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), string(ddl)); err != nil {
		t.Fatalf("cannot build frozen shape %s: %v", file, err)
	}
}

func seedOldEvents(t *testing.T, admin *pgx.Conn) []flow.Event {
	t.Helper()
	if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq, id, type, at, actor, data) VALUES (1, 'old/0', $1, '2026-12-01T00:00:00Z', 'pat', '{}'), (2, 'old/1', $1, '2026-12-01T00:00:01.5Z', 'sam', '{"n":1}')`, flow.EvSkillRegistered); err != nil {
		t.Fatal(err)
	}
	return []flow.Event{
		{Seq: 1, ID: "old/0", Type: flow.EvSkillRegistered, At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Actor: "pat", Data: []byte(`{}`)},
		{Seq: 2, ID: "old/1", Type: flow.EvSkillRegistered, At: time.Date(2026, 12, 1, 0, 0, 1, 500000000, time.UTC), Actor: "sam", Data: []byte(`{"n":1}`)},
	}
}

type schemaRow struct {
	Version   int
	MinReader *int
}

func schemaRows(t *testing.T, admin *pgx.Conn) []schemaRow {
	t.Helper()
	var hasMinReader bool
	if err := admin.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='metronome_schema' AND column_name='min_reader')`).Scan(&hasMinReader); err != nil {
		t.Fatal(err)
	}
	query := `SELECT version, NULL::integer FROM metronome_schema ORDER BY version`
	if hasMinReader {
		query = `SELECT version, min_reader FROM metronome_schema ORDER BY version`
	}
	rows, err := admin.Query(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[schemaRow])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPostgresFreshSchemaMatchesFrozenShape(t *testing.T) {
	fresh := freshPostgresShape(t, postgresMigrations)
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, fmt.Sprintf("v%d.sql", postgresVersion))
	if diff := diffCatalogs(postgresShape(t, admin), fresh); diff != "" {
		t.Fatalf("a fresh schema differs from frozen v%d; a schema change needs a version bump and migration step:\n%s", postgresVersion, diff)
	}
	standbyURL := pgtest.URL(t)
	standby, err := OpenPostgresStandby(t.Context(), standbyURL, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer standby.Close()
	if diff := diffCatalogs(fresh, postgresShape(t, adminConnection(t, standbyURL))); diff != "" {
		t.Fatalf("a standby-created schema differs from a writer-created one:\n%s", diff)
	}
}

func TestPostgresUpgradesEveryFrozenShape(t *testing.T) {
	for _, migrations := range [][]postgresMigration{postgresMigrations, examplePostgresMigrations} {
		current := postgresSchemaVersion(migrations)
		fresh := freshPostgresShape(t, migrations)
		for _, shape := range frozenPostgresShapes {
			t.Run(fmt.Sprintf("%s to v%d", shape.file, current), func(t *testing.T) {
				url := pgtest.URL(t)
				admin := adminConnection(t, url)
				buildFrozenShape(t, admin, shape.file)
				want := seedOldEvents(t, admin)
				for round := 0; round < 2; round++ {
					s, err := openPostgresWriter(t.Context(), url, false, migrations)
					if err != nil {
						t.Fatalf("round %d: %v", round, err)
					}
					events, err := s.Load(t.Context())
					if err != nil || !reflect.DeepEqual(events, want) {
						t.Fatalf("round %d events: %+v, %v", round, events, err)
					}
					if round == 1 && len(s.AppliedMigrations()) != 0 {
						t.Fatalf("a second start applied %v", s.AppliedMigrations())
					}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					if diff := diffCatalogs(fresh, postgresShape(t, admin)); diff != "" {
						t.Fatalf("round %d: upgraded %s differs from a fresh v%d schema:\n%s", round, shape.file, current, diff)
					}
					rows := schemaRows(t, admin)
					if rows[len(rows)-1].Version != current {
						t.Fatalf("round %d: schema rows %+v", round, rows)
					}
				}
			})
		}
	}
}

func TestPostgresMigrationRunsOnceAndReportsSteps(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	want := seedOldEvents(t, admin)
	first, err := openPostgresWriter(t.Context(), url, false, examplePostgresMigrations)
	if err != nil {
		t.Fatal(err)
	}
	applied := first.AppliedMigrations()
	if !reflect.DeepEqual(applied, []AppliedMigration{{From: 3, To: 4, MinReader: 3, Name: "add example notes"}, {From: 4, To: 5, MinReader: 5, Name: "rename example notes"}}) {
		t.Fatalf("applied %+v", applied)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	rows, catalog := schemaRows(t, admin), postgresShape(t, admin)
	additive, raised := 3, 5
	if !reflect.DeepEqual(rows, []schemaRow{{3, nil}, {4, &additive}, {5, &raised}}) {
		t.Fatalf("schema rows %+v", rows)
	}
	second, err := openPostgresWriter(t.Context(), url, false, examplePostgresMigrations)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if len(second.AppliedMigrations()) != 0 {
		t.Fatalf("second start applied %+v", second.AppliedMigrations())
	}
	if events, err := second.Load(t.Context()); err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("events after a second start: %+v, %v", events, err)
	}
	if !reflect.DeepEqual(schemaRows(t, admin), rows) || diffCatalogs(catalog, postgresShape(t, admin)) != "" {
		t.Fatal("a second start changed the schema")
	}
}

func TestPostgresMigrationWriterRace(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	seedOldEvents(t, admin)
	type result struct {
		applied []AppliedMigration
		err     error
	}
	results := make(chan result, 4)
	start := make(chan struct{})
	for i := 0; i < cap(results); i++ {
		go func() {
			<-start
			s, err := openPostgresWriter(context.Background(), url, false, examplePostgresMigrations[:1])
			if err != nil {
				results <- result{err: err}
				return
			}
			results <- result{applied: s.AppliedMigrations(), err: s.Close()}
		}()
	}
	close(start)
	var opened, applied int
	for i := 0; i < cap(results); i++ {
		r := <-results
		switch {
		case r.err == nil:
			opened++
			applied += len(r.applied)
		case !errors.Is(r.err, ErrLocked):
			t.Fatalf("unexpected error from a racing writer: %v", r.err)
		}
	}
	if opened == 0 || applied != 1 {
		t.Fatalf("%d writers opened and applied %d steps; want the step applied once", opened, applied)
	}
	additive := 3
	if rows := schemaRows(t, admin); !reflect.DeepEqual(rows, []schemaRow{{3, nil}, {4, &additive}}) {
		t.Fatalf("schema rows %+v", rows)
	}
}

func TestPostgresOlderReaderAfterAdditiveMigration(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	want := seedOldEvents(t, admin)
	newer, err := openPostgresWriter(t.Context(), url, false, examplePostgresMigrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}
	catalog := postgresShape(t, admin)

	older, err := OpenPostgres(t.Context(), url)
	if err != nil {
		t.Fatalf("a v%d reader refused an additive v4 schema: %v", postgresVersion, err)
	}
	if len(older.AppliedMigrations()) != 0 {
		t.Fatalf("an older reader applied %+v", older.AppliedMigrations())
	}
	if events, err := older.Load(t.Context()); err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("older reader events: %+v, %v", events, err)
	}
	later := sampleEvent("after-rollback")
	later.Type = flow.EvSkillRegistered
	appended, err := older.Append(t.Context(), []flow.Event{later})
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, appended...)
	var pid int32
	if err := older.conn.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), `SELECT pg_terminate_backend($1, 5000)`, pid); err != nil {
		t.Fatal(err)
	}
	if events, err := older.Load(t.Context()); err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("older reader after reconnect: %+v, %v", events, err)
	}
	if err := older.Close(); err != nil {
		t.Fatal(err)
	}

	standby, err := OpenPostgresStandby(t.Context(), url, false, nil, nil)
	if err != nil {
		t.Fatalf("a v%d standby refused an additive v4 schema: %v", postgresVersion, err)
	}
	if err := standby.Close(); err != nil {
		t.Fatal(err)
	}
	if diff := diffCatalogs(catalog, postgresShape(t, admin)); diff != "" {
		t.Fatalf("an older reader changed the schema:\n%s", diff)
	}

	again, err := openPostgresWriter(t.Context(), url, false, examplePostgresMigrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if events, err := again.Load(t.Context()); err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("newer writer after an older one: %+v, %v", events, err)
	}
}

func TestPostgresOlderReaderRefusesNonAdditiveMigration(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	seedOldEvents(t, admin)
	newer, err := openPostgresWriter(t.Context(), url, false, examplePostgresMigrations)
	if err != nil {
		t.Fatal(err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}
	rows, catalog := schemaRows(t, admin), postgresShape(t, admin)
	for _, reader := range [][]postgresMigration{postgresMigrations, examplePostgresMigrations[:1]} {
		version := postgresSchemaVersion(reader)
		s, err := openPostgresWriter(t.Context(), url, false, reader)
		if err == nil {
			s.Close()
			t.Fatalf("a v%d writer accepted a v5 schema that needs v5 readers", version)
		}
		if want := fmt.Sprintf("schema version 5 is newer than this metronome supports (%d) and needs one that supports at least v5; upgrade metronome", version); err.Error() != want {
			t.Fatalf("v%d writer error %q", version, err)
		}
		s, err = openPostgresStandby(t.Context(), url, false, nil, nil, reader)
		if err == nil {
			s.Close()
			t.Fatalf("a v%d standby accepted a v5 schema that needs v5 readers", version)
		}
		if want := fmt.Sprintf("standby: incompatible schema version 5 needs a metronome that supports at least v5 (this one supports v%d)", version); err.Error() != want {
			t.Fatalf("v%d standby error %q", version, err)
		}
	}
	if !reflect.DeepEqual(schemaRows(t, admin), rows) || diffCatalogs(catalog, postgresShape(t, admin)) != "" {
		t.Fatal("a refusing reader changed the schema")
	}
}

func TestPostgresStandbyCreatesCurrentSchema(t *testing.T) {
	fresh := freshPostgresShape(t, examplePostgresMigrations[:1])
	url := pgtest.URL(t)
	s, err := openPostgresStandby(t.Context(), url, false, nil, nil, examplePostgresMigrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.AppliedMigrations()) != 1 {
		t.Fatalf("standby applied %+v", s.AppliedMigrations())
	}
	if diff := diffCatalogs(fresh, postgresShape(t, adminConnection(t, url))); diff != "" {
		t.Fatalf("a standby-created v4 schema differs from a writer-created one:\n%s", diff)
	}
}

func TestPostgresStandbyRefusesPendingMigration(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	buildFrozenShape(t, admin, "v3.sql")
	s, err := openPostgresStandby(t.Context(), url, false, nil, nil, examplePostgresMigrations[:1])
	if err == nil {
		s.Close()
		t.Fatal("a standby accepted a schema that needs migrating")
	}
	if err.Error() != "standby: incompatible schema version 3; start a writer without --standby to migrate it to v4" {
		t.Fatal(err)
	}
}
