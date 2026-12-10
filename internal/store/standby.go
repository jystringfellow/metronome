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

// standbyChecked is a barrier for package-local protocol tests.
var standbyChecked = func() {}

func checkStandbyColumns(ctx context.Context, tx pgx.Tx, schema, table string, expected []string, prefix bool) error {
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
	if prefix && len(columns) > len(expected) {
		columns = columns[:len(expected)]
	}
	if !slices.Equal(columns, expected) {
		return fmt.Errorf("standby: incompatible %s columns", table)
	}
	return nil
}

func postgresLockHolder(ctx context.Context, tx pgx.Tx, key, marker int64) (int32, bool, error) {
	var pid int32
	var marked bool
	err := tx.QueryRow(ctx, `SELECT main.pid, EXISTS (
		SELECT 1 FROM pg_locks m WHERE m.locktype='advisory' AND m.database=main.database
		AND m.pid=main.pid AND m.granted AND m.mode='ShareLock' AND m.objsubid=1
		AND m.classid::bigint=$3 AND m.objid::bigint=$4)
		FROM pg_locks main WHERE main.locktype='advisory' AND main.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND main.granted AND main.mode='ExclusiveLock' AND main.objsubid=1
		AND main.classid::bigint=$1 AND main.objid::bigint=$2`,
		int64(uint32(uint64(key)>>32)), int64(uint32(uint64(key))), int64(uint32(uint64(marker)>>32)), int64(uint32(uint64(marker)))).Scan(&pid, &marked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return pid, marked, postgresError("check writer holder", err)
}

// standbySchema is what a standby found. A behind schema is one this binary's
// own migrations repair; the standby leaves it untouched until it holds the lock.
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
				return standbySchema{}, fmt.Errorf("standby: foreign %s table", table)
			}
		}
		if eventsExist {
			return standbySchema{}, errors.New("standby: foreign events table")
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
		return standbySchema{}, errors.New("standby: empty version table")
	}
	newer := *version > current
	if newer {
		minReader, err := postgresMinReader(ctx, tx, schema, *version)
		if err != nil {
			return standbySchema{}, err
		}
		if minReader > current {
			return standbySchema{}, fmt.Errorf("standby: incompatible schema version %d needs a metronome that supports at least v%d (this one supports v%d)", *version, minReader, current)
		}
	} else if *version < postgresBaseVersion {
		return standbySchema{}, fmt.Errorf("standby: incompatible schema version %d; start a writer without --standby to migrate it to v%d", *version, current)
	}
	// Only the layout at the stored version is checked. Columns that later
	// migrations append (or a newer additive schema carries) may follow it.
	prefix := *version != postgresBaseVersion
	if !eventsExist {
		return standbySchema{}, errors.New("standby: missing events table")
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, "events"}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
		return standbySchema{}, postgresError("standby events lock", err)
	}
	metadata := []string{"version:integer", "applied_at:timestamp with time zone"}
	if *version > postgresBaseVersion {
		metadata = append(metadata, "min_reader:integer:nullable")
	}
	if err := checkStandbyColumns(ctx, tx, schema, "metronome_schema", metadata, prefix); err != nil {
		return standbySchema{}, err
	}
	if err := checkStandbyColumns(ctx, tx, schema, "events", []string{"seq:bigint", "id:text", "type:text", "at:text", "actor:text", "data:bytea", "auth:text"}, prefix); err != nil {
		return standbySchema{}, err
	}
	// A v3 schema written before the skill tables existed lacks both of them;
	// a writer creates them at startup, so a standby creates them at takeover.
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
			return standbySchema{}, fmt.Errorf("standby: missing %s table", table)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, table}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
			return standbySchema{}, postgresError("standby auxiliary lock", err)
		}
		if err := checkStandbyColumns(ctx, tx, schema, table, columns, prefix); err != nil {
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
			return standbySchema{}, errors.New("standby: unknown stored event type")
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
	conn, err := pgx.ConnectConfig(ctx, s.config.Copy())
	if err != nil {
		return nil, postgresError("standby connect", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = closePostgres(conn)
		}
	}()
	var current *string
	if err := conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&current); err != nil {
		return nil, postgresError("standby schema", err)
	}
	if current == nil {
		return nil, errors.New("standby: search_path has no current schema")
	}
	schema := *current
	if _, err := conn.Exec(ctx, `SET search_path TO `+pgx.Identifier{schema}.Sanitize()); err != nil {
		return nil, postgresError("standby search path", err)
	}
	main, marker, gate := postgresLockKey("metronome:", schema), postgresLockKey("metronome-handoff-v1:", schema), postgresLockKey("metronome-gate-v1:", schema)
	if advertise {
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, marker); err != nil {
			return nil, postgresError("standby marker", err)
		}
	}
	for {
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, gate); err != nil {
			return nil, postgresError("standby gate", err)
		}
		locked, err := standbyAttempt(ctx, conn, schema, main, marker, migrations)
		if err != nil {
			return nil, err
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock_shared($1)`, gate); err != nil {
			return nil, postgresError("release standby gate", err)
		}
		if locked {
			if acquired != nil {
				acquired()
			}
			break
		}
		if waiting != nil {
			waiting()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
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
		// The same steps a writer runs at startup, under the exclusive gate, so
		// a racing standby's next check sees either the old schema or the result.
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

func standbyAttempt(ctx context.Context, conn *pgx.Conn, schema string, main, marker int64, migrations []postgresMigration) (bool, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, postgresError("standby check", err)
	}
	defer rollbackPostgres(tx)
	if _, err := checkStandby(ctx, tx, schema, migrations); err != nil {
		return false, err
	}
	standbyChecked()
	pid, marked, err := postgresLockHolder(ctx, tx, main, marker)
	if err != nil {
		return false, err
	}
	if pid != 0 && !marked {
		return false, errors.New("standby: writer does not support handoff")
	}
	var locked bool
	standbyAttempts.Add(1)
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, main).Scan(&locked); err != nil {
		return false, postgresError("standby writer lock", err)
	}
	return locked, postgresError("standby check commit", tx.Commit(ctx))
}
