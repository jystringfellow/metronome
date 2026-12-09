package store

import (
	"context"
	"errors"
	neturl "net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

// shippedPostgresShapes lists every PostgreSQL schema shape a release has
// written. Add a fixture here whenever setup starts creating something new.
var shippedPostgresShapes = []string{"empty", "v1", "v2", "v3-sessions", "v3-skills"}

func loadPostgresFixture(t *testing.T, admin *pgx.Conn, shape string) {
	t.Helper()
	if shape == "empty" {
		return
	}
	ddl, err := os.ReadFile(filepath.Join("testdata", "postgres", shape+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), string(ddl)); err != nil {
		t.Fatalf("load %s fixture: %v", shape, err)
	}
}

type postgresEventRow struct {
	Seq                       int64
	ID, Type, At, Actor, Auth string
	Data                      []byte
}

func postgresEventRows(t *testing.T, admin *pgx.Conn) []postgresEventRow {
	t.Helper()
	rows, err := admin.Query(t.Context(), `SELECT seq,id,type,at,actor,data,auth FROM events ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (postgresEventRow, error) {
		var r postgresEventRow
		err := row.Scan(&r.Seq, &r.ID, &r.Type, &r.At, &r.Actor, &r.Data, &r.Auth)
		return r, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func postgresVersionRows(t *testing.T, admin *pgx.Conn) []int {
	t.Helper()
	rows, err := admin.Query(t.Context(), `SELECT version FROM metronome_schema ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

// sessionOnlyV3Fixture builds the session-only v3 shape and fills its event
// log with a real engine history recorded on a separate current schema.
func sessionOnlyV3Fixture(t *testing.T) (string, *pgx.Conn, *flow.Engine) {
	t.Helper()
	ctx := flow.WithAuth(t.Context(), "https://example.com", "pat")
	clock := func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 123, time.UTC) }
	source := testPostgres(t, pgtest.URL(t))
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), source, clock)
	if err != nil {
		t.Fatal(err)
	}
	check := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(eng.CreateWorkstream(ctx, "pat", "create", "example", flow.PartialLimits{}))
	check(eng.SyncBacklog(ctx, "pat", "sync", "example", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	check(eng.StartPlan(ctx, "pat", "start", "example", "I1"))
	check(eng.ProposePlan(ctx, "planner", "propose", "I1", []flow.SliceSpec{{Title: "export", Repo: "acme/app"}}, ""))
	check(eng.RaiseFlag(ctx, "pat", "ask", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	events, err := source.Load(t.Context())
	if err != nil || len(events) == 0 {
		t.Fatal("source events", err)
	}
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	for _, ev := range events {
		auth, err := encodeAuth(ev.Auth)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq,id,type,at,actor,data,auth) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			ev.Seq, ev.ID, ev.Type, ev.At.Format(time.RFC3339Nano), ev.Actor, []byte(ev.Data), auth); err != nil {
			t.Fatal(err)
		}
	}
	return url, admin, eng
}

func TestPostgresUpgradesSessionOnlyV3(t *testing.T) {
	url, admin, source := sessionOnlyV3Fixture(t)
	events, versions := postgresEventRows(t, admin), postgresVersionRows(t, admin)
	s := testPostgres(t, url)
	if got := s.CreatedTables(); !reflect.DeepEqual(got, []string{"skill_blobs", "skill_verified_pins"}) {
		t.Fatalf("created tables = %v", got)
	}
	if !reflect.DeepEqual(postgresEventRows(t, admin), events) {
		t.Fatal("upgrade changed stored events")
	}
	if got := postgresVersionRows(t, admin); !reflect.DeepEqual(got, versions) || !reflect.DeepEqual(got, []int{3}) {
		t.Fatalf("upgrade changed schema version rows: %v", got)
	}
	ctx := t.Context()
	replayed, err := flow.NewEngine(ctx, flow.DefaultConfig(), s, func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 123, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source.EventsAfter(0, 0), replayed.EventsAfter(0, 0)) {
		t.Fatal("replayed events differ")
	}
	source.View(func(want *flow.State) {
		replayed.View(func(got *flow.State) {
			if !reflect.DeepEqual(want, got) {
				t.Error("replayed state differs")
			}
		})
	})
	blob := testSkillBlob(t, "# Example\n")
	if err := s.PutSkillBlob(ctx, blob); err != nil {
		t.Fatal("skill blob on upgraded schema:", err)
	}
	if err := s.PutSkillVerifiedPin(ctx, testSkillPin(blob)); err != nil {
		t.Fatal("skill pin on upgraded schema:", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	catalog := postgresCatalog(t, admin)
	again := testPostgres(t, url)
	if got := again.CreatedTables(); got != nil {
		t.Fatalf("second start created %v", got)
	}
	if got, err := again.GetSkillBlob(ctx, blob.Digest); err != nil || !reflect.DeepEqual(got, blob) {
		t.Fatal("skill blob after restart", err)
	}
	if postgresCatalog(t, admin) != catalog || !reflect.DeepEqual(postgresVersionRows(t, admin), []int{3}) {
		t.Fatal("second start changed the schema")
	}
	if got := postgresEventRows(t, admin); len(got) != len(events) || !reflect.DeepEqual(got, events) {
		t.Fatal("second start changed stored events")
	}
}

func TestPostgresUpgradeAddsOnlyMissingSkillTable(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-skills")
	if _, err := admin.Exec(t.Context(), `DROP TABLE skill_verified_pins`); err != nil {
		t.Fatal(err)
	}
	s := testPostgres(t, url)
	if got := s.CreatedTables(); !reflect.DeepEqual(got, []string{"skill_verified_pins"}) {
		t.Fatalf("created tables = %v", got)
	}
}

func TestPostgresUpgradeRacingWriters(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	const writers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	stores := make([]*Postgres, writers)
	errs := make([]error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			stores[i], errs[i] = OpenPostgres(t.Context(), url)
		}()
	}
	close(start)
	wg.Wait()
	opened, created := 0, 0
	for i, s := range stores {
		if s == nil {
			if !errors.Is(errs[i], ErrLocked) {
				t.Fatalf("racing writer: %v", errs[i])
			}
			continue
		}
		opened++
		if len(s.CreatedTables()) != 0 {
			created++
		}
		defer s.Close()
	}
	if opened != 1 || created != 1 {
		t.Fatalf("opened %d writers, %d created tables", opened, created)
	}
	var count int
	if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_class WHERE relnamespace=current_schema()::regnamespace AND relname IN ('skill_blobs','skill_verified_pins')`).Scan(&count); err != nil || count != 2 {
		t.Fatal("skill tables after race", count, err)
	}
}

func TestPostgresUpgradeFailureLeavesNoPartialTable(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	// An enum has no relation, so the pins table looks absent, but its row
	// type name is taken: the second CREATE fails after skill_blobs was
	// created in the same transaction.
	if _, err := admin.Exec(t.Context(), `CREATE TYPE skill_verified_pins AS ENUM ('example')`); err != nil {
		t.Fatal(err)
	}
	before := postgresCatalog(t, admin)
	s, err := OpenPostgres(t.Context(), url)
	if s != nil {
		s.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "add skill tables") {
		t.Fatal("blocked upgrade accepted", err)
	}
	var blobs bool
	if err := admin.QueryRow(t.Context(), `SELECT to_regclass('skill_blobs') IS NOT NULL`).Scan(&blobs); err != nil || blobs {
		t.Fatal("failed upgrade kept skill_blobs", err)
	}
	if postgresCatalog(t, admin) != before {
		t.Fatal("failed upgrade left a partial schema")
	}
	if _, err := admin.Exec(t.Context(), `DROP TYPE skill_verified_pins`); err != nil {
		t.Fatal(err)
	}
	if s := testPostgres(t, url); len(s.CreatedTables()) != 2 {
		t.Fatal("upgrade after clearing the conflict", s.CreatedTables())
	}
}

func TestPostgresUpgradeUnprivilegedWriterChangesNothing(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	role := pgtest.Role(t, url)
	parsed, err := neturl.Parse(role)
	if err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := admin.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), `REVOKE CREATE ON SCHEMA `+pgx.Identifier{schema}.Sanitize()+` FROM `+pgx.Identifier{parsed.User.Username()}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	before := postgresCatalog(t, admin)
	s, err := OpenPostgres(t.Context(), role)
	if s != nil {
		s.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "add skill tables failed (SQLSTATE 42501)") {
		t.Fatal("upgrade without CREATE privilege", err)
	}
	if postgresCatalog(t, admin) != before {
		t.Fatal("refused upgrade changed the schema")
	}
}

func TestPostgresStandbyRefusesSessionOnlyV3(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	before, attempts := postgresCatalog(t, admin), StandbyAttempts()
	standby, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
	if standby != nil {
		standby.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "missing skill_blobs table") || !strings.Contains(err.Error(), "without --standby") {
		t.Fatal("standby accepted or gave no upgrade order", err)
	}
	if postgresCatalog(t, admin) != before || StandbyAttempts() != attempts {
		t.Fatal("refused standby changed the schema or tried the writer lock")
	}
	writer := testPostgres(t, url)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	standby, err = OpenPostgresStandby(t.Context(), url, true, nil, nil)
	if err != nil {
		t.Fatal("standby after writer upgrade:", err)
	}
	standby.Close()
}

func TestPostgresSessionOnlyV3StillRefused(t *testing.T) {
	for _, tc := range []struct{ name, change, want string }{
		{"missing events", `DROP TABLE events`, "missing events table"},
		{"empty version table", `DELETE FROM metronome_schema`, "events table metronome did not create"},
		{"newer version", `INSERT INTO metronome_schema(version) VALUES (4)`, "newer than this metronome supports"},
		{"events column type", `ALTER TABLE events ALTER COLUMN at TYPE varchar`, "unexpected events columns"},
		{"events missing auth", `ALTER TABLE events DROP COLUMN auth`, "unexpected events columns"},
		{"sessions column type", `ALTER TABLE board_sessions ALTER COLUMN generation TYPE integer`, "unexpected board_sessions columns"},
		{"version column type", `ALTER TABLE metronome_schema ALTER COLUMN applied_at TYPE timestamp`, "unexpected metronome_schema columns"},
		{"existing blob column type", `CREATE TABLE skill_blobs (digest text PRIMARY KEY, archive bytea NOT NULL, archive_sha256 text NOT NULL, size integer NOT NULL, script_bearing boolean NOT NULL, created_at text NOT NULL)`, "unexpected skill_blobs columns"},
		{"existing pins column", `CREATE TABLE skill_verified_pins (source_url text)`, "unexpected skill_verified_pins columns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			loadPostgresFixture(t, admin, "v3-sessions")
			if _, err := admin.Exec(t.Context(), tc.change); err != nil {
				t.Fatal(err)
			}
			before := postgresCatalog(t, admin)
			s, err := OpenPostgres(t.Context(), url)
			if s != nil {
				s.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if postgresCatalog(t, admin) != before {
				t.Fatal("refused start changed the schema")
			}
		})
	}
}

func TestPostgresReconnectDoesNotAddSkillTables(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	admin := adminConnection(t, url)
	terminateWriter(t, admin, s)
	if err := closePostgres(s.conn); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), `DROP TABLE skill_verified_pins; DROP TABLE skill_blobs`); err != nil {
		t.Fatal(err)
	}
	before := postgresCatalog(t, admin)
	if err := s.Ping(t.Context()); err == nil || !strings.Contains(err.Error(), "missing skill_blobs table") {
		t.Fatal("reconnect accepted a changed schema", err)
	}
	if postgresCatalog(t, admin) != before {
		t.Fatal("reconnect changed the schema")
	}
}

// sessionOnlyV3Accepts reproduces what a binary built before the skill tables
// existed checked at startup: the ordinary writer required version 3 with
// events and board_sessions, and the standby validated exactly the version,
// event and session columns.
func sessionOnlyV3Accepts(ctx context.Context, conn *pgx.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackPostgres(tx)
	var schema string
	if err := tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0) FROM metronome_schema`).Scan(&version); err != nil {
		return err
	}
	if version != 3 {
		return errors.New("not schema v3")
	}
	for _, table := range []string{"events", "board_sessions"} {
		exists, err := postgresRelationExists(ctx, tx, schema, table)
		if err != nil {
			return err
		}
		if !exists {
			return errors.New("missing " + table)
		}
	}
	for _, relation := range []postgresRelation{{"metronome_schema", postgresVersionColumns}, {"events", postgresEventColumns}, postgresAuxiliaryRelations[0]} {
		if err := checkStandbyColumns(ctx, tx, schema, relation.name, relation.columns); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func TestPostgresUpgradedV3OpensWithSessionOnlyBinary(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	loadPostgresFixture(t, admin, "v3-sessions")
	if err := sessionOnlyV3Accepts(t.Context(), admin); err != nil {
		t.Fatal("fixture rejected by its own check:", err)
	}
	s := testPostgres(t, url)
	if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sessionOnlyV3Accepts(t.Context(), admin); err != nil {
		t.Fatal("session-only binary would reject the upgraded schema:", err)
	}
	if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq,id,type,at,actor,data,auth) VALUES (2,'old-binary','example','2026-12-01T00:00:00Z','pat','{}','')`); err != nil {
		t.Fatal("session-only binary append:", err)
	}
	if s := testPostgres(t, url); s.CreatedTables() != nil {
		t.Fatal("restart after an older writer re-created tables")
	}
}

// TestPostgresShippedSchemaShapes starts a writer against every schema shape
// a release has written and requires the result to match a fresh database.
// Adding a table at the same version without upgrading these shapes fails.
func TestPostgresShippedSchemaShapes(t *testing.T) {
	fresh := pgtest.URL(t)
	testPostgres(t, fresh).Close()
	want := postgresCatalog(t, adminConnection(t, fresh))
	for _, shape := range shippedPostgresShapes {
		t.Run(shape, func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			loadPostgresFixture(t, admin, shape)
			if shape != "empty" {
				if _, err := admin.Exec(t.Context(), `INSERT INTO events(seq,id,type,at,actor,data) VALUES (1,'old/0',$1,'2026-11-29T00:00:00Z','pat','{}')`, flow.EvWorkstreamCreated); err != nil {
					t.Fatal(err)
				}
			}
			s, err := OpenPostgres(t.Context(), url)
			if err != nil {
				t.Fatalf("writer refused shipped shape %s: %v", shape, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if got := postgresCatalog(t, admin); got != want {
				t.Fatalf("shape %s after writer start differs from a fresh schema:\n got %s\nwant %s", shape, got, want)
			}
			if versions := postgresVersionRows(t, admin); versions[len(versions)-1] != postgresVersion {
				t.Fatal("writer did not leave the current version", versions)
			}
			standby, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
			if err != nil {
				t.Fatalf("standby refused shape %s after writer start: %v", shape, err)
			}
			standby.Close()
		})
	}
}
