package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/flow"
)

var standbyAttempts atomic.Uint64

// standbyFullChecks counts runs of the full schema and event-type check. A
// waiting standby runs it once per connection, then only when the writer lock
// looks free or the recorded schema version changes.
var standbyFullChecks atomic.Uint64

var (
	standbyPollFast    = 100 * time.Millisecond
	standbyPollSlow    = 500 * time.Millisecond
	standbyPollFastFor = 5 * time.Second
	standbyRetryMin    = 500 * time.Millisecond
	standbyRetryMax    = 10 * time.Second
	// standbyGiveUpAfter bounds how long a standby keeps retrying a lost
	// database before it fails, so a supervisor can restart or replace it
	// instead of it reporting ready while it cannot take over.
	standbyGiveUpAfter = 2 * time.Minute
	// standbyAttemptTimeout bounds each connect and each cheap poll of the lock
	// table and recorded version. A connection that a network fault silently
	// black-holes never errors on its own, so without it the standby would keep
	// reporting ready for as long as the kernel retransmits, up to about 15
	// minutes. An attempt that exceeds it is treated as a lost connection and
	// reconnected after the retry backoff. The gate wait and full compatibility
	// check are not bounded by it: a writer may hold the gate through a long
	// migration, and the full check scans every event.
	standbyAttemptTimeout = 30 * time.Second
)

// fatalStandbyError marks a standby failure that waiting cannot clear, such as
// an incompatible schema. Any other error is treated as transient.
type fatalStandbyError struct{ err error }

func (e *fatalStandbyError) Error() string { return e.err.Error() }
func (e *fatalStandbyError) Unwrap() error { return e.err }

func fatalStandby(format string, args ...any) error {
	return &fatalStandbyError{fmt.Errorf(format, args...)}
}

func isFatalStandby(err error) bool {
	var fatal *fatalStandbyError
	if errors.As(err, &fatal) {
		return true
	}
	var state *sqlStateError
	if !errors.As(err, &state) || len(state.code) < 2 {
		return false
	}
	switch state.code[:2] {
	case "08", "40", "53", "57", "58":
		return false
	}
	return true
}

// standbyChecked is a barrier for package-local protocol tests.
var standbyChecked = func() {}

func checkStandbyColumns(ctx context.Context, tx pgx.Tx, schema, table string, expected []string, allowAppendedColumns bool) error {
	rows, err := tx.Query(ctx, `SELECT a.attname || ':' || pg_catalog.format_type(a.atttypid,a.atttypmod) || CASE WHEN a.attnotnull THEN '' ELSE ':nullable' END
		FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid=a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped
		ORDER BY a.attnum`, schema, table)
	if err != nil {
		return postgresError("standby catalog check", err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return postgresError("standby column", err)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return postgresError("standby catalog check", err)
	}
	if allowAppendedColumns && len(columns) > len(expected) {
		columns = columns[:len(expected)]
	}
	if !slices.Equal(columns, expected) {
		return fatalStandby("standby: incompatible %s columns", table)
	}
	return nil
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func postgresLockHolder(ctx context.Context, tx rowQuerier, key, marker int64) (int32, bool, error) {
	pid, marked, _, err := postgresLockHolderName(ctx, tx, key, marker)
	return pid, marked, err
}

// postgresLockHolderName also returns the holder's application_name, which a
// writer started with an advertise URL uses to publish its address.
func postgresLockHolderName(ctx context.Context, tx rowQuerier, key, marker int64) (int32, bool, string, error) {
	var pid int32
	var marked bool
	var name string
	err := tx.QueryRow(ctx, `SELECT main.pid, EXISTS (
		SELECT 1 FROM pg_locks m WHERE m.locktype='advisory' AND m.database=main.database
		AND m.pid=main.pid AND m.granted AND m.mode='ShareLock' AND m.objsubid=1
		AND m.classid::bigint=$3 AND m.objid::bigint=$4),
		COALESCE((SELECT a.application_name FROM pg_catalog.pg_stat_activity a WHERE a.pid=main.pid), '')
		FROM pg_locks main WHERE main.locktype='advisory' AND main.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND main.granted AND main.mode='ExclusiveLock' AND main.objsubid=1
		AND main.classid::bigint=$1 AND main.objid::bigint=$2`,
		int64(uint32(uint64(key)>>32)), int64(uint32(uint64(key))), int64(uint32(uint64(marker)>>32)), int64(uint32(uint64(marker)))).Scan(&pid, &marked, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, "", nil
	}
	return pid, marked, name, postgresError("check writer holder", err)
}

type standbySchema struct {
	empty        bool
	seq          int64
	version      int
	repairSkills bool
}

func (found standbySchema) behind(current int) bool {
	return !found.empty && (found.version < current || found.repairSkills)
}

func checkStandby(ctx context.Context, tx pgx.Tx, schema string, migrations []postgresMigration) (standbySchema, error) {
	standbyFullChecks.Add(1)
	current := postgresSchemaVersion(migrations)
	versionExists, err := postgresRelationExists(ctx, tx, schema, "metronome_schema")
	if err != nil {
		return standbySchema{}, err
	}
	eventsExist, err := postgresRelationExists(ctx, tx, schema, "events")
	if err != nil {
		return standbySchema{}, err
	}
	if !versionExists {
		for _, table := range []string{"board_sessions", "skill_blobs", "skill_verified_pins"} {
			exists, err := postgresRelationExists(ctx, tx, schema, table)
			if err != nil {
				return standbySchema{}, err
			}
			if exists {
				return standbySchema{}, fatalStandby("standby: foreign %s table", table)
			}
		}
		if eventsExist {
			return standbySchema{}, fatalStandby("standby: foreign events table")
		}
		return standbySchema{empty: true}, nil
	}
	// Keep the inspected relations stable through validation and create-only
	// setup. ACCESS SHARE is legal in the read-only attempt and permits appends.
	if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
		return standbySchema{}, postgresError("standby metadata lock", err)
	}
	var version *int
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()).Scan(&version); err != nil {
		return standbySchema{}, postgresError("standby schema version", err)
	}
	if version == nil {
		return standbySchema{}, fatalStandby("standby: empty version table")
	}
	newer := *version > current
	if newer {
		minReader, err := postgresMinReader(ctx, tx, schema, *version)
		if err != nil {
			return standbySchema{}, err
		}
		if minReader > current {
			return standbySchema{}, fatalStandby("standby: incompatible schema version %d needs a metronome that supports at least v%d (this one supports v%d)", *version, minReader, current)
		}
	} else if *version < postgresBaseVersion {
		return standbySchema{}, fatalStandby("standby: incompatible schema version %d; start a writer without --standby to migrate it to v%d", *version, current)
	}
	allowAppendedColumns := *version != postgresBaseVersion
	if !eventsExist {
		return standbySchema{}, fatalStandby("standby: missing events table")
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, "events"}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
		return standbySchema{}, postgresError("standby events lock", err)
	}
	metadata := []string{"version:integer", "applied_at:timestamp with time zone"}
	if *version > postgresBaseVersion {
		metadata = append(metadata, "min_reader:integer:nullable")
	}
	if err := checkStandbyColumns(ctx, tx, schema, "metronome_schema", metadata, allowAppendedColumns); err != nil {
		return standbySchema{}, err
	}
	if err := checkStandbyColumns(ctx, tx, schema, "events", []string{"seq:bigint", "id:text", "type:text", "at:text", "actor:text", "data:bytea", "auth:text"}, allowAppendedColumns); err != nil {
		return standbySchema{}, err
	}
	repairSkills := false
	if *version == postgresBaseVersion {
		blobs, err := postgresRelationExists(ctx, tx, schema, "skill_blobs")
		if err != nil {
			return standbySchema{}, err
		}
		pins, err := postgresRelationExists(ctx, tx, schema, "skill_verified_pins")
		if err != nil {
			return standbySchema{}, err
		}
		repairSkills = !blobs && !pins
	}
	for _, relation := range []struct {
		name    string
		columns []string
	}{
		{"board_sessions", []string{"key_hash:bytea", "actor:text", "expires_at:bigint", "generation:bigint", "envelope:bytea"}},
		{"skill_blobs", []string{"digest:text", "archive:bytea", "archive_sha256:text", "size:bigint", "script_bearing:boolean", "created_at:text"}},
		{"skill_verified_pins", []string{"source_url:text", "path:text", "commit_sha:text", "digest:text", "verified_at:text"}},
	} {
		table, columns := relation.name, relation.columns
		if repairSkills && (table == "skill_blobs" || table == "skill_verified_pins") {
			continue
		}
		exists, err := postgresRelationExists(ctx, tx, schema, table)
		if err != nil {
			return standbySchema{}, err
		}
		if !exists {
			return standbySchema{}, fatalStandby("standby: missing %s table", table)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, table}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
			return standbySchema{}, postgresError("standby auxiliary lock", err)
		}
		if err := checkStandbyColumns(ctx, tx, schema, table, columns, allowAppendedColumns); err != nil {
			return standbySchema{}, err
		}
	}
	var hasSessions bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+pgx.Identifier{schema, "board_sessions"}.Sanitize()+`)`).Scan(&hasSessions); err != nil {
		return standbySchema{}, postgresError("standby board_sessions read", err)
	}
	name := pgx.Identifier{schema, "events"}.Sanitize()
	rows, err := tx.Query(ctx, `SELECT DISTINCT type FROM `+name)
	if err != nil {
		return standbySchema{}, postgresError("standby event types", err)
	}
	defer rows.Close()
	for rows.Next() {
		var eventType string
		if err := rows.Scan(&eventType); err != nil {
			return standbySchema{}, postgresError("standby event type", err)
		}
		if !flow.KnownEventType(eventType) {
			return standbySchema{}, fatalStandby("standby: unknown stored event type")
		}
	}
	if err := rows.Err(); err != nil {
		return standbySchema{}, postgresError("standby event types", err)
	}
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+name).Scan(&seq); err != nil {
		return standbySchema{}, postgresError("standby sequence", err)
	}
	return standbySchema{seq: seq, version: *version, repairSkills: repairSkills}, nil
}

func OpenPostgresStandby(ctx context.Context, url string, advertise bool, waiting, acquired func()) (*Postgres, error) {
	return openPostgresStandby(ctx, url, advertise, waiting, acquired, postgresMigrations)
}

func openPostgresStandby(ctx context.Context, url string, advertise bool, waiting, acquired func(), migrations []postgresMigration) (*Postgres, error) {
	s, err := newPostgres(url, advertise)
	if err != nil {
		return nil, err
	}
	s.migrations = migrations
	if err := s.advertiseFrom(ctx); err != nil {
		return nil, err
	}
	conn, schema, err := s.standbyWait(ctx, advertise, waiting, acquired, migrations)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = closePostgres(conn)
		}
	}()
	gate := postgresLockKey("metronome-gate-v1:", schema)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, postgresError("standby recheck", err)
	}
	defer rollbackPostgres(tx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, gate); err != nil {
		return nil, postgresError("standby exclusive gate", err)
	}
	found, err := checkStandby(ctx, tx, schema, migrations)
	if err != nil {
		return nil, err
	}
	seq, version := found.seq, found.version
	if found.empty {
		if _, err := tx.Exec(ctx, `CREATE TABLE `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+` (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
			CREATE TABLE `+pgx.Identifier{schema, "events"}.Sanitize()+` (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '');
			INSERT INTO `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+`(version) VALUES (`+fmt.Sprint(postgresBaseVersion)+`)`); err != nil {
			return nil, postgresError("standby create schema", err)
		}
		for _, ddl := range []string{postgresBoardSessionsDDL, boardSessionsActorIndex, boardSessionsExpiryIndex} {
			if _, err := tx.Exec(ctx, ddl); err != nil {
				return nil, postgresError("standby create board sessions", err)
			}
		}
		if _, err := tx.Exec(ctx, postgresSkillsSchemaDDL(schema)); err != nil {
			return nil, postgresError("standby create skills", err)
		}
		if s.applied, err = applyPostgresMigrations(ctx, tx, schema, postgresBaseVersion, migrations); err != nil {
			return nil, err
		}
		version = postgresSchemaVersion(migrations)
	} else if found.behind(postgresSchemaVersion(migrations)) {
		if found.repairSkills {
			if _, err := tx.Exec(ctx, postgresSkillsSchemaDDL(schema)); err != nil {
				return nil, postgresError("standby create skills", err)
			}
		}
		if s.applied, err = applyPostgresMigrations(ctx, tx, schema, version, migrations); err != nil {
			return nil, err
		}
		version = postgresSchemaVersion(migrations)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, postgresError("standby commit", err)
	}
	s.conn, s.schema, s.lastSeq, s.version = conn, schema, seq, version
	keep = true
	return s, nil
}

// standbyConnect opens the standby's connection. dialed reports whether the
// connection was established, even when a later setup step failed: a server
// that accepted us and then dropped the session is worth retrying, while one
// that never accepted us (bad address or credentials) is not.
func standbyConnect(ctx context.Context, s *Postgres, advertise bool) (*pgx.Conn, string, bool, error) {
	conn, err := pgx.ConnectConfig(ctx, s.config.Copy())
	if err != nil {
		return nil, "", false, postgresError("standby connect", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = closePostgres(conn)
		}
	}()
	var current *string
	if err := conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&current); err != nil {
		return nil, "", true, postgresError("standby schema", err)
	}
	if current == nil {
		return nil, "", true, fatalStandby("standby: search_path has no current schema")
	}
	schema := *current
	if _, err := conn.Exec(ctx, `SET search_path TO `+pgx.Identifier{schema}.Sanitize()); err != nil {
		return nil, "", true, postgresError("standby search path", err)
	}
	if advertise {
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, postgresLockKey("metronome-handoff-v1:", schema)); err != nil {
			return nil, "", true, postgresError("standby marker", err)
		}
	}
	ok = true
	return conn, schema, true, nil
}

func sleepStandby(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// standbyWait blocks until this process holds the writer lock. The first
// attempt on each connection runs the full compatibility check under the
// shared gate. Later attempts while a writer holds the lock only look at the
// lock table and the recorded schema version, so a standby that waits for
// hours never scans events or takes the gate that appends need exclusively; a
// version change (a newer writer migrated) reruns the full check. A lost
// connection is retried with backoff for up to standbyGiveUpAfter, and so is a
// connect or cheap poll that outlasts standbyAttemptTimeout; the gate wait and
// full check run without that deadline. The last
// advertised writer stays reported meanwhile, since losing this standby's own
// connection says nothing about the writer; errors that
// cannot clear (an incompatible schema, a writer that does not support
// handoff) end the wait at once.
func (s *Postgres) standbyWait(ctx context.Context, advertise bool, waiting, acquired func(), migrations []postgresMigration) (*pgx.Conn, string, error) {
	options := optionsFrom(ctx)
	var conn *pgx.Conn
	keep := false
	defer func() {
		if !keep && conn != nil {
			_ = closePostgres(conn)
		}
	}()
	var schema string
	var main, marker, gate int64
	writer := ""
	report := func(url string) {
		if url != writer {
			writer = url
			if options.writer != nil {
				options.writer(url)
			}
		}
	}
	started, backoff, connected := time.Now(), standbyRetryMin, false
	var progress standbyProgress
	var failingSince time.Time
	transient := func(err error) error {
		if ctx.Err() != nil || isFatalStandby(err) || !connected {
			return err
		}
		if failingSince.IsZero() {
			failingSince = time.Now()
		} else if down := time.Since(failingSince); down > standbyGiveUpAfter {
			return fmt.Errorf("standby: database unavailable for %s: %w", down.Round(time.Second), err)
		}
		if conn != nil {
			_ = closePostgres(conn)
			conn = nil
		}
		if options.retry != nil {
			options.retry(err)
		}
		if err := sleepStandby(ctx, backoff); err != nil {
			return err
		}
		backoff = min(backoff*2, standbyRetryMax)
		return nil
	}
	for {
		if conn == nil {
			attempt, cancelAttempt := context.WithTimeout(ctx, standbyAttemptTimeout)
			c, sc, dialed, err := standbyConnect(attempt, s, advertise)
			cancelAttempt()
			if err != nil {
				connected = connected || dialed
				if err = transient(err); err != nil {
					return nil, "", err
				}
				continue
			}
			conn, schema, progress, connected = c, sc, standbyProgress{}, true
			main, marker, gate = postgresLockKey("metronome:", schema), postgresLockKey("metronome-handoff-v1:", schema), postgresLockKey("metronome-gate-v1:", schema)
		}
		locked, url, err := s.standbyStep(ctx, conn, schema, main, marker, gate, migrations, &progress)
		if err != nil {
			if err = transient(err); err != nil {
				return nil, "", err
			}
			continue
		}
		backoff, failingSince = standbyRetryMin, time.Time{}
		if locked {
			report("")
			if acquired != nil {
				acquired()
			}
			keep = true
			return conn, schema, nil
		}
		report(url)
		if waiting != nil {
			waiting()
		}
		interval := standbyPollFast
		if time.Since(started) > standbyPollFastFor {
			interval = standbyPollSlow
		}
		if err := sleepStandby(ctx, interval); err != nil {
			return nil, "", err
		}
	}
}

// standbyProgress records what the last full check on a connection saw.
type standbyProgress struct {
	checked bool
	version int // 0 when there was no version table
	seq     int64
}

// postgresRecordedVersion reads the highest recorded schema version without
// the gate: 0 when the version table is missing or empty.
func postgresRecordedVersion(ctx context.Context, conn *pgx.Conn, schema string) (int, error) {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='metronome_schema')`, schema).Scan(&exists); err != nil {
		return 0, postgresError("standby version probe", err)
	}
	if !exists {
		return 0, nil
	}
	var version int
	if err := conn.QueryRow(ctx, `SELECT COALESCE(MAX(version),0) FROM `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()).Scan(&version); err != nil {
		return 0, postgresError("standby version probe", err)
	}
	return version, nil
}

func (s *Postgres) standbyStep(ctx context.Context, conn *pgx.Conn, schema string, main, marker, gate int64, migrations []postgresMigration, progress *standbyProgress) (bool, string, error) {
	if progress.checked {
		waiting, url, err := standbyPoll(ctx, conn, schema, main, marker, progress)
		if err != nil || waiting {
			return false, url, err
		}
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, gate); err != nil {
		return false, "", postgresError("standby gate", err)
	}
	locked, name, found, err := standbyAttempt(ctx, conn, schema, main, marker, migrations)
	if err != nil {
		return false, "", err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock_shared($1)`, gate); err != nil {
		return false, "", postgresError("release standby gate", err)
	}
	*progress = standbyProgress{checked: true, version: found.version, seq: found.seq}
	return locked, advertisedURLFor(name, optionsFrom(ctx).global), nil
}

// standbyPoll is the cheap check while a writer holds the lock, bounded by
// standbyAttemptTimeout. waiting is false when the full check must run.
func standbyPoll(ctx context.Context, conn *pgx.Conn, schema string, main, marker int64, progress *standbyProgress) (waiting bool, url string, err error) {
	attempt, cancel := context.WithTimeout(ctx, standbyAttemptTimeout)
	defer cancel()
	pid, marked, name, err := postgresLockHolderName(attempt, conn, main, marker)
	if err != nil || pid == 0 {
		return false, "", err
	}
	if !marked {
		return false, "", fatalStandby("standby: writer does not support handoff")
	}
	version, err := postgresRecordedVersion(attempt, conn, schema)
	if err != nil || version != progress.version {
		return false, "", err
	}
	if version != 0 {
		if progress.seq, err = checkNewEventTypes(attempt, conn, schema, progress.seq); err != nil {
			return false, "", err
		}
	}
	return true, advertisedURLFor(name, optionsFrom(ctx).global), nil
}

func standbyAttempt(ctx context.Context, conn *pgx.Conn, schema string, main, marker int64, migrations []postgresMigration) (bool, string, standbySchema, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, "", standbySchema{}, postgresError("standby check", err)
	}
	defer rollbackPostgres(tx)
	found, err := checkStandby(ctx, tx, schema, migrations)
	if err != nil {
		return false, "", standbySchema{}, err
	}
	standbyChecked()
	pid, marked, name, err := postgresLockHolderName(ctx, tx, main, marker)
	if err != nil {
		return false, "", standbySchema{}, err
	}
	if pid != 0 && !marked {
		return false, "", standbySchema{}, fatalStandby("standby: writer does not support handoff")
	}
	var locked bool
	standbyAttempts.Add(1)
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, main).Scan(&locked); err != nil {
		return false, "", standbySchema{}, postgresError("standby writer lock", err)
	}
	return locked, name, found, postgresError("standby check commit", tx.Commit(ctx))
}

// checkNewEventTypes reads the types of events appended after seq, an index
// range on the primary key that takes no gate, and returns the new high-water
// sequence. A type this build cannot replay ends the wait, as the full check
// would on takeover, so an older standby does not stay ready behind a newer
// writer it could never succeed.
func checkNewEventTypes(ctx context.Context, conn *pgx.Conn, schema string, seq int64) (int64, error) {
	rows, err := conn.Query(ctx, `SELECT type, MAX(seq) FROM `+pgx.Identifier{schema, "events"}.Sanitize()+` WHERE seq > $1 GROUP BY type`, seq)
	if err != nil {
		return 0, postgresError("standby new event types", err)
	}
	defer rows.Close()
	high := seq
	for rows.Next() {
		var eventType string
		var last int64
		if err := rows.Scan(&eventType, &last); err != nil {
			return 0, postgresError("standby new event type", err)
		}
		if !flow.KnownEventType(eventType) {
			return 0, fatalStandby("standby: unknown stored event type")
		}
		high = max(high, last)
	}
	if err := rows.Err(); err != nil {
		return 0, postgresError("standby new event types", err)
	}
	return high, nil
}
