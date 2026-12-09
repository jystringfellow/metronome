package store

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jystringfellow/metronome/internal/flow"
)

var (
	ErrInvalidPostgresURL = errors.New("invalid PostgreSQL connection string")
	ErrLocked             = errors.New("another metronome instance holds the writer lock; only one writer runs")
	ErrFenced             = errors.New("metronome lost its PostgreSQL writer lock and the event log may have changed; restart to replay")
	ErrReleased           = errors.New("PostgreSQL writer lock released")
)

const postgresVersion = 3

type Postgres struct {
	mu             sync.Mutex
	skillLimits    SkillLimits
	config         *pgx.ConnConfig
	conn           *pgx.Conn
	schema         string
	lastSeq        int64
	fenced, closed bool
	marker         bool
	released       atomic.Bool
	fencedCh       chan struct{}
	releaseOnce    sync.Once
	releaseErr     error
	createdTables  []string
}

func OpenPostgres(ctx context.Context, url string) (*Postgres, error) {
	return OpenPostgresWriter(ctx, url, false)
}

func OpenPostgresWriter(ctx context.Context, url string, marker bool) (*Postgres, error) {
	s, err := newPostgres(url, marker)
	if err != nil {
		return nil, err
	}
	if err := s.connect(ctx, true); err != nil {
		return nil, err
	}
	return s, nil
}

func newPostgres(url string, marker bool) (*Postgres, error) {
	config, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, ErrInvalidPostgresURL
	}
	config.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: time.Second}
	}
	return &Postgres{config: config, marker: marker, fencedCh: make(chan struct{})}, nil
}

func (s *Postgres) Fenced() <-chan struct{} { return s.fencedCh }

func (s *Postgres) setFenced() {
	if !s.fenced {
		s.fenced = true
		close(s.fencedCh)
	}
}

func (s *Postgres) Description() string {
	return fmt.Sprintf("PostgreSQL database %q on %q:%d", s.config.Database, s.config.Host, s.config.Port)
}

func postgresError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("PostgreSQL %s: %w", operation, contextError(err))
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("PostgreSQL %s failed (SQLSTATE %s)", operation, pgErr.Code)
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("PostgreSQL %s failed: connection refused", operation)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("PostgreSQL %s failed: hostname lookup failed", operation)
	}
	return fmt.Errorf("PostgreSQL %s failed", operation)
}

func contextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return context.DeadlineExceeded
}

func postgresLockKey(prefix, schema string) int64 {
	key := fnv.New64a()
	_, _ = key.Write([]byte(prefix + schema))
	return int64(key.Sum64())
}

func (s *Postgres) connect(ctx context.Context, initial bool) error {
	conn, err := pgx.ConnectConfig(ctx, s.config.Copy())
	if err != nil {
		return fmt.Errorf("connect to %s: %w", s.Description(), postgresError("connection", err))
	}
	keep := false
	defer func() {
		if !keep {
			_ = closePostgres(conn)
		}
	}()
	var schema *string
	if err := conn.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return postgresError("read schema", err)
	}
	if schema == nil {
		if !initial {
			s.setFenced()
			return ErrFenced
		}
		return errors.New("PostgreSQL search_path has no current schema")
	}
	if !initial && *schema != s.schema {
		s.setFenced()
		return ErrFenced
	}
	var locked bool
	if s.marker {
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, postgresLockKey("metronome-handoff-v1:", *schema)); err != nil {
			return postgresError("acquire handoff marker", err)
		}
	}
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, postgresLockKey("metronome:", *schema)).Scan(&locked); err != nil {
		return postgresError("acquire writer lock", err)
	}
	if !locked {
		if !initial {
			s.setFenced()
			return ErrFenced
		}
		return fmt.Errorf("%w (%s, schema %q)", ErrLocked, s.Description(), *schema)
	}
	if _, err := conn.Exec(ctx, `SET search_path TO `+pgx.Identifier{*schema}.Sanitize()); err != nil {
		return postgresError("set schema", err)
	}
	created, err := setupPostgres(ctx, conn, *schema, initial)
	if err != nil {
		if errors.Is(err, ErrFenced) {
			s.setFenced()
		}
		return err
	}
	var seq int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&seq); err != nil {
		return postgresError("read sequence", err)
	}
	if !initial && seq != s.lastSeq {
		s.setFenced()
		return ErrFenced
	}
	if initial {
		s.createdTables = created
	}
	s.conn, s.schema, s.lastSeq = conn, *schema, seq
	keep = true
	return nil
}

func setupPostgres(ctx context.Context, conn *pgx.Conn, schema string, initial bool) ([]string, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, postgresError("begin schema migration", err)
	}
	defer rollbackPostgres(tx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, postgresLockKey("metronome-gate-v1:", schema)); err != nil {
		return nil, postgresError("acquire schema gate", err)
	}
	hasVersionTable, err := postgresRelationExists(ctx, tx, schema, "metronome_schema")
	if err != nil {
		return nil, err
	}
	var version int
	if hasVersionTable {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0) FROM metronome_schema`).Scan(&version); err != nil {
			var pgErr *pgconn.PgError
			if !initial && errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703") {
				return nil, ErrFenced
			}
			return nil, postgresError("read schema version", err)
		}
	}
	if !initial && version != postgresVersion {
		return nil, ErrFenced
	}
	if version < 0 {
		return nil, errors.New("unsupported negative PostgreSQL schema version")
	}
	if version > postgresVersion {
		return nil, fmt.Errorf("schema version %d is newer than this metronome supports (%d); upgrade metronome", version, postgresVersion)
	}
	if version == postgresVersion {
		var missingSkills []string
		for _, table := range []string{"events", "board_sessions", "skill_blobs", "skill_verified_pins"} {
			exists, err := postgresRelationExists(ctx, tx, schema, table)
			if err != nil {
				return nil, err
			}
			if exists {
				continue
			}
			if !initial || table == "events" || table == "board_sessions" {
				return nil, fmt.Errorf("incompatible PostgreSQL schema v%d: missing %s table; restore a compatible backup", postgresVersion, table)
			}
			missingSkills = append(missingSkills, table)
		}
		if len(missingSkills) != 0 {
			if err := addPostgresSkillTables(ctx, tx, schema, missingSkills); err != nil {
				return nil, err
			}
		}
		return missingSkills, postgresError("commit schema check", tx.Commit(ctx))
	}
	exists, err := postgresRelationExists(ctx, tx, schema, "events")
	if err != nil {
		return nil, err
	}
	if !exists && (version == 1 || version == 2) {
		return nil, errors.New("PostgreSQL schema version requires an existing events table")
	}
	if exists && version != 1 && version != 2 {
		return nil, errors.New("PostgreSQL schema has an events table metronome did not create")
	}

	for _, table := range []string{"board_sessions", "skill_blobs", "skill_verified_pins"} {
		foreign, err := postgresRelationExists(ctx, tx, schema, table)
		if err != nil {
			return nil, err
		}
		if foreign {
			return nil, fmt.Errorf("PostgreSQL schema has a %s table metronome did not create", table)
		}
	}
	if !hasVersionTable {
		if _, err := tx.Exec(ctx, `CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return nil, postgresError("create schema version table", err)
		}
	}
	if version == 1 {
		if _, err := tx.Exec(ctx, `ALTER TABLE events ADD COLUMN auth text NOT NULL DEFAULT ''`); err != nil {
			return nil, postgresError("upgrade event table", err)
		}
	} else if version == 0 {
		if _, err := tx.Exec(ctx, `CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '')`); err != nil {
			return nil, postgresError("create event table", err)
		}
	}
	for _, ddl := range []string{postgresBoardSessionsDDL, boardSessionsActorIndex, boardSessionsExpiryIndex} {
		if _, err := tx.Exec(ctx, ddl); err != nil {
			return nil, postgresError("create board sessions", err)
		}
	}
	if _, err := tx.Exec(ctx, postgresSkillsDDL); err != nil {
		return nil, postgresError("create skill tables", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO metronome_schema(version) VALUES ($1)`, postgresVersion); err != nil {
		return nil, postgresError("record schema version", err)
	}
	return nil, postgresError("commit schema migration", tx.Commit(ctx))
}

func postgresRelationExists(ctx context.Context, conn pgx.Tx, schema, name string) (bool, error) {
	var exists bool
	err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2)`, schema, name).Scan(&exists)
	return exists, postgresError("check schema relation", err)
}

// addPostgresSkillTables upgrades a v3 schema created before the skill tables
// existed. The change is additive, so the version stays 3 and older v3
// binaries keep accepting the database.
func addPostgresSkillTables(ctx context.Context, tx pgx.Tx, schema string, missing []string) error {
	relations := append([]postgresRelation{{"metronome_schema", postgresVersionColumns}, {"events", postgresEventColumns}}, postgresAuxiliaryRelations...)
	for _, relation := range relations {
		if slices.Contains(missing, relation.name) {
			continue
		}
		matches, err := postgresColumnsMatch(ctx, tx, schema, relation.name, relation.columns)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("incompatible PostgreSQL schema v%d: unexpected %s columns; cannot add the missing skill tables, restore a compatible backup", postgresVersion, relation.name)
		}
	}
	for _, table := range missing {
		ddl := postgresSkillBlobsDDL
		if table == "skill_verified_pins" {
			ddl = postgresSkillPinsDDL
		}
		if _, err := tx.Exec(ctx, ddl); err != nil {
			return postgresError("add skill tables", err)
		}
	}
	return nil
}

// CreatedTables names the tables the opening writer added to an existing
// current-version schema, or nil when it added none.
func (s *Postgres) CreatedTables() []string { return slices.Clone(s.createdTables) }

func (s *Postgres) ensure(ctx context.Context) error {
	if s.released.Load() {
		return ErrReleased
	}
	if s.fenced {
		return ErrFenced
	}
	if s.closed {
		return errors.New("PostgreSQL store is closed")
	}
	if s.conn.IsClosed() {
		return s.connect(ctx, false)
	}
	return nil
}

func (s *Postgres) checkSequence(ctx context.Context) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	var seq int64
	err := s.conn.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&seq)
	if err != nil && s.conn.IsClosed() && ctx.Err() == nil {
		return s.connect(ctx, false)
	}
	if err != nil {
		return postgresError("read sequence", err)
	}
	if seq != s.lastSeq {
		s.setFenced()
		return ErrFenced
	}
	return nil
}

func (s *Postgres) Ping(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkSequence(ctx)
}

func (s *Postgres) Close() error {
	err := s.Release()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return errors.Join(err, postgresError("close", closePostgres(s.conn)))
}

func (s *Postgres) StopAdmission() { s.released.Store(true) }

func (s *Postgres) Release() error {
	s.StopAdmission()
	s.releaseOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.conn == nil {
			return
		}
		if s.conn.IsClosed() {
			s.setFenced()
			s.releaseErr = ErrFenced
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var unlocked bool
		if err := s.conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, postgresLockKey("metronome:", s.schema)).Scan(&unlocked); err != nil {
			s.setFenced()
			s.releaseErr = errors.Join(ErrFenced, postgresError("release writer lock", err))
			return
		}
		if !unlocked {
			s.setFenced()
			s.releaseErr = ErrFenced
			return
		}
		if s.marker {
			if err := s.conn.QueryRow(ctx, `SELECT pg_advisory_unlock_shared($1)`, postgresLockKey("metronome-handoff-v1:", s.schema)).Scan(&unlocked); err != nil {
				s.releaseErr = postgresError("release handoff marker", err)
			} else if !unlocked {
				s.releaseErr = errors.New("PostgreSQL handoff marker not held")
			}
		}
	})
	return s.releaseErr
}

func closePostgres(conn *pgx.Conn) error {
	if conn == nil || conn.IsClosed() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Close(ctx)
}

func rollbackPostgres(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func (s *Postgres) Load(ctx context.Context) ([]flow.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSequence(ctx); err != nil {
		return nil, err
	}
	rows, err := s.conn.Query(ctx, `SELECT seq,id,type,at,actor,data,auth FROM events ORDER BY seq`)
	if err != nil {
		return nil, postgresError("load events", err)
	}
	defer rows.Close()
	var out []flow.Event
	for rows.Next() {
		var ev flow.Event
		var at, auth string
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &at, &ev.Actor, &ev.Data, &auth); err != nil {
			return nil, postgresError("read event", err)
		}
		if err := decodeAuth(&ev, auth); err != nil {
			return nil, err
		}
		if ev.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, errors.New("invalid PostgreSQL event timestamp")
		}
		out = append(out, ev)
	}
	return out, postgresError("load events", rows.Err())
}

func (s *Postgres) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := s.checkSequence(ctx); err != nil {
		return nil, err
	}
	return s.append(ctx, events)
}

func (s *Postgres) append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	ids := make([]string, 0, len(events))
	seen := make(map[string]bool, len(events))
	for _, ev := range events {
		if seen[ev.ID] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateID, ev.ID)
		}
		seen[ev.ID] = true
		ids = append(ids, ev.ID)
	}
	out := make([]flow.Event, len(events))
	if len(events) == 0 {
		return out, nil
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, postgresError("begin append", err)
	}
	defer rollbackPostgres(tx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, postgresLockKey("metronome-gate-v1:", s.schema)); err != nil {
		return nil, postgresError("acquire append gate", err)
	}
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&seq); err != nil {
		return nil, postgresError("read sequence", err)
	}
	if seq != s.lastSeq {
		s.setFenced()
		return nil, ErrFenced
	}
	var duplicate string
	err = tx.QueryRow(ctx, `SELECT id FROM events WHERE id = ANY($1) LIMIT 1`, ids).Scan(&duplicate)
	if err == nil {
		return nil, fmt.Errorf("%w: %s", ErrDuplicateID, duplicate)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, postgresError("check duplicate IDs", err)
	}
	for index, ev := range events {
		ev.Seq = seq + int64(index) + 1
		ev.At = ev.At.UTC()
		out[index] = ev
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"events"}, []string{"seq", "id", "type", "at", "actor", "data", "auth"}, pgx.CopyFromSlice(len(out), func(index int) ([]any, error) {
		ev := out[index]
		auth, err := encodeAuth(ev.Auth)
		return []any{ev.Seq, ev.ID, ev.Type, ev.At.Format(time.RFC3339Nano), ev.Actor, []byte(ev.Data), auth}, err
	}))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "events_id_key" {
			return nil, ErrDuplicateID
		}
		return nil, postgresError("append events", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, postgresError("commit append", err)
	}
	s.lastSeq = out[len(out)-1].Seq
	return out, nil
}
