package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	_ "modernc.org/sqlite"
)

var ErrDuplicateID = errors.New("duplicate event id")

type Memory struct {
	mu          sync.Mutex
	events      []flow.Event
	ids         map[string]bool
	skillBlobs  map[string]SkillBlob
	skillPins   map[[4]string]SkillVerifiedPin
	skillLimits SkillLimits
	sessions    map[[sha256.Size]byte]BoardSession
}

func NewMemory() *Memory { return &Memory{ids: map[string]bool{}} }

func (m *Memory) Ping(context.Context) error { return nil }

func (m *Memory) Load(context.Context) ([]flow.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]flow.Event(nil), m.events...), nil
}

func (m *Memory) Append(_ context.Context, events []flow.Event) ([]flow.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]bool, len(events))
	for _, ev := range events {
		if m.ids[ev.ID] || seen[ev.ID] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateID, ev.ID)
		}
		seen[ev.ID] = true
	}
	out := make([]flow.Event, len(events))
	for i, ev := range events {
		ev.Seq = int64(len(m.events) + 1)
		ev.At = ev.At.UTC()
		m.ids[ev.ID] = true
		m.events = append(m.events, ev)
		out[i] = ev
	}
	return out, nil
}

type SQLite struct {
	db          *sql.DB
	hasAuth     bool
	skillLimits SkillLimits
}

func OpenSQLite(ctx context.Context, path string) (*SQLite, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA busy_timeout=5000`,
		sqliteSkillsDDL,
		sqliteBoardSessionsDDL,
		boardSessionsActorIndex,
		boardSessionsExpiryIndex,
		`CREATE TABLE IF NOT EXISTS events (
			seq   INTEGER PRIMARY KEY AUTOINCREMENT,
			id    TEXT NOT NULL UNIQUE,
			type  TEXT NOT NULL,
			at    TEXT NOT NULL,
			actor TEXT NOT NULL,
			data  BLOB NOT NULL,
			auth  TEXT NOT NULL DEFAULT ''
		)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init %s: %w", path, err)
		}
	}
	hasAuth, err := sqliteHasAuth(ctx, db)
	if err == nil && !hasAuth {
		_, err = db.ExecContext(ctx, `ALTER TABLE events ADD COLUMN auth TEXT NOT NULL DEFAULT ''`)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init %s: %w", path, err)
	}
	return &SQLite{db: db, hasAuth: true}, nil
}

func sqliteHasAuth(ctx context.Context, db *sql.DB) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('events') WHERE name='auth')`).Scan(&exists)
	return exists, err
}

func encodeAuth(auth *flow.EventAuth) (string, error) {
	if auth == nil {
		return "", nil
	}
	data, err := json.Marshal(auth)
	return string(data), err
}

func decodeAuth(ev *flow.Event, raw string) error {
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &ev.Auth); err != nil || ev.Auth == nil {
		return fmt.Errorf("event %s: invalid authentication metadata", ev.ID)
	}
	return nil
}

func (s *SQLite) Close() error { return s.db.Close() }

func (s *SQLite) Ping(ctx context.Context) error {
	var seq int64
	return s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&seq)
}

func (s *SQLite) Load(ctx context.Context) ([]flow.Event, error) {
	query := `SELECT seq, id, type, at, actor, data, '' FROM events ORDER BY seq`
	if s.hasAuth {
		query = `SELECT seq, id, type, at, actor, data, auth FROM events ORDER BY seq`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []flow.Event
	for rows.Next() {
		var ev flow.Event
		var at, auth string
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &at, &ev.Actor, &ev.Data, &auth); err != nil {
			return nil, err
		}
		if err := decodeAuth(&ev, auth); err != nil {
			return nil, err
		}
		if ev.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, fmt.Errorf("event %s: %w", ev.ID, err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *SQLite) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make([]flow.Event, len(events))
	for i, ev := range events {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE id = ?)`, ev.ID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateID, ev.ID)
		}
		auth, err := encodeAuth(ev.Auth)
		if err != nil {
			return nil, err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO events (id, type, at, actor, data, auth) VALUES (?, ?, ?, ?, ?, ?)`,
			ev.ID, ev.Type, ev.At.UTC().Format(time.RFC3339Nano), ev.Actor, []byte(ev.Data), auth)
		if err != nil {
			return nil, err
		}
		if ev.Seq, err = res.LastInsertId(); err != nil {
			return nil, err
		}
		ev.At = ev.At.UTC()
		out[i] = ev
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}
