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

type postgresRelation struct {
	name    string
	columns []string
}

var (
	postgresVersionColumns = []string{"version:integer", "applied_at:timestamp with time zone"}
	postgresEventColumns   = []string{"seq:bigint", "id:text", "type:text", "at:text", "actor:text", "data:bytea", "auth:text"}
	// Auxiliary v3 relations in standby lock order.
	postgresAuxiliaryRelations = []postgresRelation{
		{"board_sessions", []string{"key_hash:bytea", "actor:text", "expires_at:bigint", "generation:bigint", "envelope:bytea"}},
		{"skill_blobs", []string{"digest:text", "archive:bytea", "archive_sha256:text", "size:bigint", "script_bearing:boolean", "created_at:text"}},
		{"skill_verified_pins", []string{"source_url:text", "path:text", "commit_sha:text", "digest:text", "verified_at:text"}},
	}
)

func checkStandbyColumns(ctx context.Context, tx pgx.Tx, schema, table string, expected []string) error {
	matches, err := postgresColumnsMatch(ctx, tx, schema, table, expected)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("standby: incompatible %s columns", table)
	}
	return nil
}

func postgresColumnsMatch(ctx context.Context, tx pgx.Tx, schema, table string, expected []string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT a.attname || ':' || pg_catalog.format_type(a.atttypid,a.atttypmod) || CASE WHEN a.attnotnull THEN '' ELSE ':nullable' END
		FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid=a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped
		ORDER BY a.attnum`, schema, table)
	if err != nil {
		return false, postgresError("catalog check", err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return false, postgresError("catalog column", err)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return false, postgresError("catalog check", err)
	}
	return slices.Equal(columns, expected), nil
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

func checkStandby(ctx context.Context, tx pgx.Tx, schema string) (bool, int64, error) {
	versionExists, err := postgresRelationExists(ctx, tx, schema, "metronome_schema")
	if err != nil {
		return false, 0, err
	}
	eventsExist, err := postgresRelationExists(ctx, tx, schema, "events")
	if err != nil {
		return false, 0, err
	}
	if !versionExists {
		for _, table := range []string{"board_sessions", "skill_blobs", "skill_verified_pins"} {
			exists, err := postgresRelationExists(ctx, tx, schema, table)
			if err != nil {
				return false, 0, err
			}
			if exists {
				return false, 0, fmt.Errorf("standby: foreign %s table", table)
			}
		}
		if eventsExist {
			return false, 0, errors.New("standby: foreign events table")
		}
		return true, 0, nil
	}
	// Keep the inspected relations stable through validation and create-only
	// setup. ACCESS SHARE is legal in the read-only attempt and permits appends.
	if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
		return false, 0, postgresError("standby metadata lock", err)
	}
	var version *int
	if err := tx.QueryRow(ctx, `SELECT MAX(version) FROM `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()).Scan(&version); err != nil {
		return false, 0, postgresError("standby schema version", err)
	}
	if version == nil {
		return false, 0, errors.New("standby: empty version table")
	}
	if *version != postgresVersion {
		return false, 0, fmt.Errorf("standby: incompatible schema version %d", *version)
	}
	if !eventsExist {
		return false, 0, errors.New("standby: missing events table")
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, "events"}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
		return false, 0, postgresError("standby events lock", err)
	}
	if err := checkStandbyColumns(ctx, tx, schema, "metronome_schema", postgresVersionColumns); err != nil {
		return false, 0, err
	}
	if err := checkStandbyColumns(ctx, tx, schema, "events", postgresEventColumns); err != nil {
		return false, 0, err
	}
	for _, relation := range postgresAuxiliaryRelations {
		table, columns := relation.name, relation.columns
		exists, err := postgresRelationExists(ctx, tx, schema, table)
		if err != nil {
			return false, 0, err
		}
		if !exists && table != "board_sessions" {
			return false, 0, fmt.Errorf("standby: missing %s table; stop all writers, start this version once without --standby to add the skill tables, then start standbys", table)
		}
		if !exists {
			return false, 0, fmt.Errorf("standby: missing %s table", table)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE `+pgx.Identifier{schema, table}.Sanitize()+` IN ACCESS SHARE MODE`); err != nil {
			return false, 0, postgresError("standby auxiliary lock", err)
		}
		if err := checkStandbyColumns(ctx, tx, schema, table, columns); err != nil {
			return false, 0, err
		}
	}
	var hasSessions bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+pgx.Identifier{schema, "board_sessions"}.Sanitize()+`)`).Scan(&hasSessions); err != nil {
		return false, 0, postgresError("standby board_sessions read", err)
	}
	name := pgx.Identifier{schema, "events"}.Sanitize()
	rows, err := tx.Query(ctx, `SELECT DISTINCT type FROM `+name)
	if err != nil {
		return false, 0, postgresError("standby event types", err)
	}
	defer rows.Close()
	for rows.Next() {
		var eventType string
		if err := rows.Scan(&eventType); err != nil {
			return false, 0, postgresError("standby event type", err)
		}
		if !flow.KnownEventType(eventType) {
			return false, 0, errors.New("standby: unknown stored event type")
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, postgresError("standby event types", err)
	}
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+name).Scan(&seq); err != nil {
		return false, 0, postgresError("standby sequence", err)
	}
	return false, seq, nil
}

func OpenPostgresStandby(ctx context.Context, url string, advertise bool, waiting, acquired func()) (*Postgres, error) {
	s, err := newPostgres(url, advertise)
	if err != nil {
		return nil, err
	}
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
		locked, err := standbyAttempt(ctx, conn, schema, main, marker)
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
	empty, seq, err := checkStandby(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	if empty {
		if _, err := tx.Exec(ctx, `CREATE TABLE `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+` (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
			CREATE TABLE `+pgx.Identifier{schema, "events"}.Sanitize()+` (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '');
			INSERT INTO `+pgx.Identifier{schema, "metronome_schema"}.Sanitize()+`(version) VALUES (3)`); err != nil {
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
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, postgresError("standby commit", err)
	}
	s.conn, s.schema, s.lastSeq = conn, schema, seq
	keep = true
	return s, nil
}

func standbyAttempt(ctx context.Context, conn *pgx.Conn, schema string, main, marker int64) (bool, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, postgresError("standby check", err)
	}
	defer rollbackPostgres(tx)
	if _, _, err := checkStandby(ctx, tx, schema); err != nil {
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
