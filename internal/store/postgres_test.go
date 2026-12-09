package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func testPostgres(t *testing.T, url string) *Postgres {
	t.Helper()
	s, err := OpenPostgres(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

type loseSlackReceiptCommitAck struct {
	*Postgres
	admin *pgx.Conn
}

func (st loseSlackReceiptCommitAck) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if len(events) != 1 || (events[0].Type != flow.EvSlackAskMessage && events[0].Type != flow.EvSlackDigestSent) {
		return st.Postgres.Append(ctx, events)
	}
	event := events[0]
	_, err := st.admin.Exec(ctx, `INSERT INTO events (seq,id,type,at,actor,data,auth)
		SELECT COALESCE(MAX(seq),0)+1,$1,$2,$3,$4,$5,'' FROM events`,
		event.ID, event.Type, event.At.UTC().Format(time.RFC3339Nano), event.Actor, []byte(event.Data))
	if err != nil {
		return nil, err
	}
	return nil, errors.New("simulated lost commit acknowledgement")
}

func TestPostgresFencedSlackAskReceiptRequiresReopen(t *testing.T) {
	url := pgtest.URL(t)
	ctx := t.Context()
	st := testPostgres(t, url)
	cfg := flow.DefaultConfig()
	eng, err := flow.NewEngine(ctx, cfg, loseSlackReceiptCommitAck{st, adminConnection(t, url)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Question", ""); err != nil {
		t.Fatal(err)
	}
	span := eng.SlackAsks()[0].SlackAskSpan
	message := flow.SlackAskMessage{SlackAskSpan: span, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "123.456"}}
	if result, err := eng.RecordSlackAskMessage(ctx, message); !errors.Is(err, ErrFenced) || result.Duplicate || eng.Seen(message.RequestID()) {
		t.Fatalf("treated a fenced append as confirmed: %+v, %v", result, err)
	}
	if _, err := eng.SetOwner(ctx, "pat", "move", "I1", "sam"); !errors.Is(err, ErrFenced) || eng.Seen("move") {
		t.Fatalf("normal append bypassed the writer fence: %v", err)
	}
	if result, err := eng.RecordSlackAskMessage(ctx, message); !errors.Is(err, ErrFenced) || result.Duplicate {
		t.Fatalf("retry bypassed the writer fence: %+v, %v", result, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := testPostgres(t, url)
	eng, err = flow.NewEngine(ctx, cfg, reopened, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := eng.RecordSlackAskMessage(ctx, message); err != nil || !result.Duplicate {
		t.Fatalf("controlled reopen did not find committed receipt: %+v, %v", result, err)
	}
}

func TestPostgresFencedSlackDigestReceiptRequiresReopen(t *testing.T) {
	url := pgtest.URL(t)
	ctx := flow.WithAuth(t.Context(), "https://example.com", "pat")
	st := testPostgres(t, url)
	cfg := flow.DefaultConfig()
	now := time.Now()
	clock := func() time.Time { return now }
	eng, err := flow.NewEngine(ctx, cfg, loseSlackReceiptCommitAck{st, adminConnection(t, url)}, clock)
	if err != nil {
		t.Fatal(err)
	}
	pref := flow.SlackPreference{Mode: "digest", Every: "1h"}
	if _, err := eng.SetSlackPreference(ctx, "pat", "settings", pref); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	key := eng.DueSlackDigests()[0]
	receipt := flow.SlackDigestSent{SlackDigestKey: key, Channel: "D123", TS: "123.456", Listed: 1}
	if result, err := eng.RecordSlackDigestSent(ctx, receipt); !errors.Is(err, ErrFenced) || result.Duplicate || eng.Seen(key.RequestID()) {
		t.Fatalf("treated fenced digest append as confirmed: %+v, %v", result, err)
	}
	if len(eng.DueSlackDigests()) != 0 {
		t.Fatal("fenced engine offered an unconfirmed digest for delivery")
	}
	if _, err := eng.SetSlackPreference(ctx, "pat", "change-settings", flow.SlackPreference{Mode: "off"}); !errors.Is(err, ErrFenced) {
		t.Fatalf("settings bypassed the fence: %v", err)
	}
	if _, err := eng.TickRequest(ctx, "tick"); !errors.Is(err, ErrFenced) {
		t.Fatalf("tick bypassed the fence: %v", err)
	}
	if _, err := eng.RecordSlackDigestSent(ctx, receipt); !errors.Is(err, ErrFenced) {
		t.Fatalf("receipt retry bypassed the fence: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	eng, err = flow.NewEngine(ctx, cfg, testPostgres(t, url), clock)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := eng.RecordSlackDigestSent(ctx, receipt); err != nil || !result.Duplicate || len(eng.DueSlackDigests()) != 0 {
		t.Fatalf("controlled reopen did not recover the digest schedule: %+v, %v", result, err)
	}
}

func adminConnection(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal("cannot connect to test database")
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func TestPostgresWriterLock(t *testing.T) {
	url := pgtest.URL(t)
	first := testPostgres(t, url)
	if other, err := OpenPostgres(t.Context(), url); !errors.Is(err, ErrLocked) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("second writer: %v", err)
	}
	otherURL := pgtest.URL(t)
	testPostgres(t, otherURL)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	testPostgres(t, url)
}

func TestPostgresUpgradesV1(t *testing.T) {
	url := pgtest.URL(t)
	admin := adminConnection(t, url)
	_, err := admin.Exec(t.Context(), `CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
			INSERT INTO metronome_schema(version) VALUES (1);
			CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL);
			INSERT INTO events VALUES (1,'old/0','example','2026-11-29T00:00:00Z','pat','{}')`)
	if err != nil {
		t.Fatal(err)
	}
	s := testPostgres(t, url)
	events, err := s.Load(t.Context())
	want := []flow.Event{{Seq: 1, ID: "old/0", Type: "example", At: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), Actor: "pat", Data: []byte(`{}`)}}
	if err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("legacy events: %+v, %v", events, err)
	}
	checkPostgresMigratedSessions(t, url, s, want)
	var version int
	if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&version); err != nil || version != postgresVersion {
		t.Fatalf("version %d: %v", version, err)
	}
}

func TestPostgresSchemaVersion(t *testing.T) {
	url := pgtest.URL(t)
	first := testPostgres(t, url)
	admin := adminConnection(t, url)
	var version int
	if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&version); err != nil || version != postgresVersion {
		t.Fatalf("version %d: %v", version, err)
	}
	first.Close()
	if _, err := admin.Exec(t.Context(), `INSERT INTO metronome_schema(version) VALUES (99)`); err != nil {
		t.Fatal("cannot set test schema version")
	}
	if other, err := OpenPostgres(t.Context(), url); err == nil || !strings.Contains(err.Error(), "newer") {
		if other != nil {
			other.Close()
		}
		t.Fatalf("newer schema: %v", err)
	}
	url = pgtest.URL(t)
	admin = adminConnection(t, url)
	if _, err := admin.Exec(t.Context(), `CREATE TABLE events (id text)`); err != nil {
		t.Fatal("cannot create foreign event table")
	}
	if other, err := OpenPostgres(t.Context(), url); err == nil || !strings.Contains(err.Error(), "did not create") {
		if other != nil {
			other.Close()
		}
		t.Fatalf("foreign event table: %v", err)
	}
	var untouched bool
	if err := admin.QueryRow(t.Context(), `SELECT to_regclass('metronome_schema') IS NULL`).Scan(&untouched); err != nil || !untouched {
		t.Fatal("refusing a foreign event table changed the schema")
	}
}

func TestPostgresFenceOnSchemaVersionChange(t *testing.T) {
	for _, change := range []struct {
		name, modify, restore string
	}{
		{"missing-table", `ALTER TABLE metronome_schema RENAME TO old_version`, `ALTER TABLE old_version RENAME TO metronome_schema`},
		{"missing-column", `ALTER TABLE metronome_schema RENAME COLUMN version TO old_version`, `ALTER TABLE metronome_schema RENAME COLUMN old_version TO version`},
		{"missing-version", `DELETE FROM metronome_schema`, `INSERT INTO metronome_schema(version) VALUES (3)`},
		{"newer-version", `INSERT INTO metronome_schema(version) VALUES (99)`, `DELETE FROM metronome_schema WHERE version=99`},
	} {
		t.Run(change.name, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			admin := adminConnection(t, url)
			terminateWriter(t, admin, s)
			if err := closePostgres(s.conn); err != nil {
				t.Fatal("cannot close test writer connection")
			}
			if _, err := admin.Exec(t.Context(), change.modify); err != nil {
				t.Fatal("cannot change test schema version")
			}
			if err := s.Ping(t.Context()); !errors.Is(err, ErrFenced) {
				t.Fatalf("ping after schema change: %v", err)
			}
			if _, err := admin.Exec(t.Context(), change.restore); err != nil {
				t.Fatal("cannot restore test schema version")
			}
			if err := s.Ping(t.Context()); !errors.Is(err, ErrFenced) {
				t.Fatalf("ping after restoring schema: %v", err)
			}
			if _, err := s.Load(t.Context()); !errors.Is(err, ErrFenced) {
				t.Fatalf("load after restoring schema: %v", err)
			}
			if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")}); !errors.Is(err, ErrFenced) {
				t.Fatalf("append after restoring schema: %v", err)
			}
		})
	}
}

func sampleEvent(id string) flow.Event {
	return flow.Event{ID: id, Type: "example", At: time.Date(2026, 11, 28, 12, 0, 0, 123, time.UTC), Actor: "pat", Data: []byte(`{}`)}
}

func terminateWriter(t *testing.T, admin *pgx.Conn, s *Postgres) {
	t.Helper()
	var terminated bool
	if err := admin.QueryRow(t.Context(), `SELECT pg_terminate_backend($1, 5000)`, s.conn.PgConn().PID()).Scan(&terminated); err != nil || !terminated {
		t.Fatal("cannot terminate test writer")
	}
}

func TestPostgresReconnectAndFence(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	admin := adminConnection(t, url)
	if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")}); err != nil {
		t.Fatal(err)
	}
	terminateWriter(t, admin, s)
	out, err := s.Append(t.Context(), []flow.Event{sampleEvent("two")})
	if err != nil || len(out) != 1 || out[0].Seq != 2 {
		t.Fatalf("reconnected append: %v, %v", out, err)
	}
	terminateWriter(t, admin, s)
	other := testPostgres(t, url)
	if _, err := other.Append(t.Context(), []flow.Event{sampleEvent("three")}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("four")}); !errors.Is(err, ErrFenced) {
		t.Fatalf("append after log moved: %v", err)
	}
	if err := s.Ping(t.Context()); !errors.Is(err, ErrFenced) {
		t.Fatalf("ping after fencing: %v", err)
	}
}

func TestPostgresFenceWhenWriterLockTaken(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	admin := adminConnection(t, url)
	terminateWriter(t, admin, s)
	other := testPostgres(t, url)
	if err := s.Ping(t.Context()); !errors.Is(err, ErrFenced) {
		t.Fatalf("ping while lock taken: %v", err)
	}
	other.Close()
	if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")}); !errors.Is(err, ErrFenced) {
		t.Fatalf("append after fence: %v", err)
	}
}

func TestPostgresCancelledAppend(t *testing.T) {
	s := testPostgres(t, pgtest.URL(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := s.Append(ctx, []flow.Event{sampleEvent("one")})
	if err != nil || len(out) != 1 || out[0].Seq != 1 {
		t.Fatalf("cancelled append: %v, %v", out, err)
	}
	out, err = s.Append(t.Context(), []flow.Event{sampleEvent("two")})
	if err != nil || len(out) != 1 || out[0].Seq != 2 {
		t.Fatalf("next append: %v, %v", out, err)
	}
}

func TestPostgresAppendGate(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	admin := adminConnection(t, url)
	gate := postgresLockKey("metronome-gate-v1:", s.schema)
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_lock_shared($1)`, gate); err != nil {
		t.Fatal(err)
	}
	if _, err := s.conn.Exec(t.Context(), `SET lock_timeout = '100ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")}); err == nil || !strings.Contains(err.Error(), "acquire append gate") {
		t.Fatalf("append with shared gate held: %v", err)
	}
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_unlock_shared($1)`, gate); err != nil {
		t.Fatal(err)
	}
	events, err := s.Append(t.Context(), []flow.Event{sampleEvent("one")})
	if err != nil || len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("append after gate release: %v, %v", events, err)
	}
}

func TestPostgresConnectionErrorsRedactURL(t *testing.T) {
	for _, url := range []string{
		"postgres://pat:s3cret-example@127.0.0.1:1/metronome?application_name=acme&connect_timeout=1",
		"postgres://pat:s3cret-example@%invalid/metronome",
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		s, err := OpenPostgres(ctx, url)
		cancel()
		if s != nil {
			s.Close()
		}
		if err == nil {
			t.Fatal("unexpected connection success")
		}
		for _, secret := range []string{url, "s3cret-example", "pat:", "application_name", "connect_timeout"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatal("connection error disclosed URL contents")
			}
		}
	}
}

func TestPostgresUpgradesV2(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	original, err := s.Append(t.Context(), []flow.Event{{ID: "auth", Type: flow.EvWorkstreamCreated, At: time.Now().UTC(), Actor: "pat", Data: []byte(`{}`), Auth: &flow.EventAuth{Issuer: "https://example.com", Subject: "pat"}}})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	admin := adminConnection(t, url)
	if _, err := admin.Exec(t.Context(), `DROP TABLE board_sessions; DROP TABLE skill_verified_pins; DROP TABLE skill_blobs; DELETE FROM metronome_schema; INSERT INTO metronome_schema(version) VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	s = testPostgres(t, url)
	rows, err := s.Load(t.Context())
	if err != nil || !reflect.DeepEqual(rows, original) {
		t.Fatal("migration changed events", err)
	}
	var version int
	if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&version); err != nil || version != 3 {
		t.Fatal("migration version", version, err)
	}
	checkPostgresMigratedSessions(t, url, s, original)
}

func checkPostgresMigratedSessions(t *testing.T, url string, s *Postgres, events []flow.Event) {
	t.Helper()
	row := testBoardSession()
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal("migrated session install", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testPostgres(t, url)
	want := row
	want.Generation = 1
	if got, found, err := s.GetBoardSession(t.Context(), row.KeyHash); err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated session after reopen: %+v, %v, %v", got, found, err)
	}
	if got, err := s.Load(t.Context()); err != nil || !reflect.DeepEqual(got, events) {
		t.Fatal("reopen changed migrated events", err)
	}
	var indexes int
	if err := s.conn.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='board_sessions' AND indexname IN ('board_sessions_actor_expiry','board_sessions_expiry')`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatal("migrated session indexes", indexes, err)
	}
}

func TestPostgresForeignBoardSessions(t *testing.T) {
	for _, version := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			if version > 0 {
				auth := ""
				if version == 2 {
					auth = ", auth text NOT NULL DEFAULT ''"
				}
				_, err := admin.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE metronome_schema(version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now()); INSERT INTO metronome_schema(version) VALUES (%d); CREATE TABLE events(seq bigint PRIMARY KEY, id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL%s); INSERT INTO events(seq,id,type,at,actor,data) VALUES (1,'old','example','2026-12-01T00:00:00Z','pat','{}')`, version, auth))
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := admin.Exec(t.Context(), `CREATE TABLE board_sessions(key_hash text)`); err != nil {
				t.Fatal(err)
			}
			before := postgresCatalog(t, admin)
			s, err := OpenPostgres(t.Context(), url)
			if s != nil {
				s.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "board_sessions table metronome did not create") {
				t.Fatal("foreign sessions accepted", err)
			}
			if postgresCatalog(t, admin) != before {
				t.Fatal("foreign schema changed")
			}
			if version > 0 {
				var got, events int
				if err := admin.QueryRow(t.Context(), `SELECT (SELECT MAX(version) FROM metronome_schema),(SELECT count(*) FROM events)`).Scan(&got, &events); err != nil || got != version || events != 1 {
					t.Fatal("foreign migration mutated data", err)
				}
			}
		})
	}
}

func TestPostgresV3WriterDoesNotRepairSessions(t *testing.T) {
	for _, ddl := range []string{`DROP TABLE board_sessions`, `ALTER TABLE board_sessions DROP COLUMN generation`} {
		t.Run(ddl, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			s.Close()
			admin := adminConnection(t, url)
			if _, err := admin.Exec(t.Context(), ddl); err != nil {
				t.Fatal(err)
			}
			before := postgresCatalog(t, admin)
			s, err := OpenPostgres(t.Context(), pgtest.Role(t, url))
			if s != nil {
				s.Close()
			}
			if ddl == `DROP TABLE board_sessions` && (err == nil || !strings.Contains(err.Error(), "missing board_sessions table")) {
				t.Fatal("partial v3 accepted", err)
			}
			if ddl != `DROP TABLE board_sessions` && err != nil {
				t.Fatal("ordinary setup inspected session columns", err)
			}
			if postgresCatalog(t, admin) != before {
				t.Fatal("v3 writer repaired schema")
			}
		})
	}
}

func TestPostgresPartialV3RefusedWithoutRepair(t *testing.T) {
	for _, ddl := range []string{`DROP TABLE events`, `DROP TABLE events; DROP TABLE skill_verified_pins; DROP TABLE skill_blobs`, `DROP TABLE board_sessions; DROP TABLE skill_verified_pins; DROP TABLE skill_blobs`} {
		t.Run(ddl, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			s.Close()
			admin := adminConnection(t, url)
			if _, err := admin.Exec(t.Context(), ddl); err != nil {
				t.Fatal(err)
			}
			before := postgresCatalog(t, admin)
			s, err := OpenPostgres(t.Context(), url)
			if s != nil {
				s.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "incompatible PostgreSQL schema v3: missing") {
				t.Fatal("partial v3 accepted", err)
			}
			if postgresCatalog(t, admin) != before {
				t.Fatal("partial v3 repaired")
			}
		})
	}
}
