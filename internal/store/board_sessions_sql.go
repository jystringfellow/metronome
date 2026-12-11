package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const sqliteBoardSessionsDDL = `CREATE TABLE IF NOT EXISTS board_sessions (
 key_hash BLOB PRIMARY KEY NOT NULL CHECK(length(key_hash)=32),
 actor TEXT NOT NULL, expires_at INTEGER NOT NULL,
 generation INTEGER NOT NULL CHECK(generation>0), envelope BLOB NOT NULL)`
const postgresBoardSessionsDDL = `CREATE TABLE board_sessions (
 key_hash bytea PRIMARY KEY CHECK(octet_length(key_hash)=32),
 actor text NOT NULL, expires_at bigint NOT NULL,
 generation bigint NOT NULL CHECK(generation>0), envelope bytea NOT NULL)`
const boardSessionsActorIndex = `CREATE INDEX IF NOT EXISTS board_sessions_actor_expiry ON board_sessions(actor, expires_at, key_hash)`
const boardSessionsExpiryIndex = `CREATE INDEX IF NOT EXISTS board_sessions_expiry ON board_sessions(expires_at, key_hash)`

type sessionQueries struct {
	exec func(string, ...any) (int64, error)
	scan func(string, []any, ...any) error
	each func(string, []any, func(func(...any) error) error) error
}

func sqliteSessionQueries(ctx context.Context, tx *sql.Tx) sessionQueries {
	return sessionQueries{
		exec: func(q string, args ...any) (int64, error) {
			r, e := tx.ExecContext(ctx, q, args...)
			if e != nil {
				return 0, e
			}
			return r.RowsAffected()
		},
		scan: func(q string, args []any, dest ...any) error {
			return tx.QueryRowContext(ctx, q, args...).Scan(dest...)
		},
		each: func(q string, args []any, fn func(func(...any) error) error) error {
			rows, err := tx.QueryContext(ctx, q, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				if err := fn(rows.Scan); err != nil {
					return err
				}
			}
			return rows.Err()
		},
	}
}

func postgresSessionQueries(ctx context.Context, tx pgx.Tx) sessionQueries {
	return sessionQueries{
		exec: func(q string, args ...any) (int64, error) {
			r, e := tx.Exec(ctx, q, args...)
			return r.RowsAffected(), e
		},
		scan: func(q string, args []any, dest ...any) error { return tx.QueryRow(ctx, q, args...).Scan(dest...) },
		each: func(q string, args []any, fn func(func(...any) error) error) error {
			rows, err := tx.Query(ctx, q, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				if err := fn(rows.Scan); err != nil {
					return err
				}
			}
			return rows.Err()
		},
	}
}

func (s *SQLite) withBoardSessions(ctx context.Context, fn func(sessionQueries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(sqliteSessionQueries(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Postgres) withBoardSessions(ctx context.Context, fn func(sessionQueries) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSequence(ctx); err != nil {
		return err
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return postgresError("begin board sessions", err)
	}
	defer rollbackPostgres(tx)
	if err := fn(postgresSessionQueries(ctx, tx)); err != nil {
		if errors.Is(err, ErrBoardSessionExpired) || errors.Is(err, errSessionGeneration) || errors.Is(err, errSessionCollision) {
			return err
		}
		return postgresError("board sessions", err)
	}
	return postgresError("commit board sessions", tx.Commit(ctx))
}

func getBoardSession(q sessionQueries, hash [sha256.Size]byte) (BoardSession, bool, error) {
	var s BoardSession
	var expiry int64
	err := q.scan(`SELECT actor, expires_at, generation, envelope FROM board_sessions WHERE key_hash=$1`, []any{hash[:]}, &s.Actor, &expiry, &s.Generation, &s.Envelope)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	s.KeyHash, s.Expires = hash, time.Unix(0, expiry).UTC()
	return s, true, nil
}

func listBoardSessions(q sessionQueries, now time.Time) ([]BoardSession, error) {
	var rows []BoardSession
	err := q.each(`SELECT key_hash, actor, expires_at, generation FROM board_sessions WHERE expires_at > $1 ORDER BY expires_at, key_hash`, []any{now.UTC().UnixNano()}, func(scan func(...any) error) error {
		var row BoardSession
		var hash []byte
		var expiry int64
		if err := scan(&hash, &row.Actor, &expiry, &row.Generation); err != nil {
			return err
		}
		if len(hash) != sha256.Size {
			return errors.New("board session hash has the wrong length")
		}
		copy(row.KeyHash[:], hash)
		row.Expires = time.Unix(0, expiry).UTC()
		rows = append(rows, row)
		return nil
	})
	return rows, err
}

func installBoardSession(q sessionQueries, s BoardSession, replacements [][sha256.Size]byte, now time.Time) error {
	if !s.Expires.After(now) {
		return ErrBoardSessionExpired
	}
	for _, h := range replacements {
		if _, err := q.exec(`DELETE FROM board_sessions WHERE key_hash=$1`, h[:]); err != nil {
			return err
		}
	}
	if _, err := q.exec(`DELETE FROM board_sessions WHERE expires_at <= $1`, now.UTC().UnixNano()); err != nil {
		return err
	}
	var exists bool
	if err := q.scan(`SELECT EXISTS(SELECT 1 FROM board_sessions WHERE key_hash=$1)`, []any{s.KeyHash[:]}, &exists); err != nil {
		return err
	}
	if exists {
		return errSessionCollision
	}
	if _, err := q.exec(`DELETE FROM board_sessions WHERE key_hash IN (
 SELECT key_hash FROM board_sessions WHERE actor=$1 ORDER BY expires_at, key_hash
 LIMIT (SELECT CASE WHEN COUNT(*) >= $2 THEN COUNT(*)-($2-1) ELSE 0 END FROM board_sessions WHERE actor=$1))`, s.Actor, boardSessionActorLimit); err != nil {
		return err
	}
	if _, err := q.exec(`DELETE FROM board_sessions WHERE key_hash IN (
 SELECT key_hash FROM board_sessions ORDER BY expires_at, key_hash
 LIMIT (SELECT CASE WHEN COUNT(*) >= $1 THEN COUNT(*)-($1-1) ELSE 0 END FROM board_sessions))`, boardSessionLimit); err != nil {
		return err
	}
	_, err := q.exec(`INSERT INTO board_sessions(key_hash, actor, expires_at, generation, envelope) VALUES ($1,$2,$3,1,$4)`, s.KeyHash[:], s.Actor, s.Expires.UTC().UnixNano(), append([]byte{}, s.Envelope...))
	return err
}

func updateBoardSession(q sessionQueries, s BoardSession, expected int64) (bool, error) {
	if expected < 1 {
		return false, nil
	}
	if err := validGeneration(expected); err != nil {
		var matches bool
		if readErr := q.scan(`SELECT EXISTS(SELECT 1 FROM board_sessions WHERE key_hash=$1 AND generation=$2)`, []any{s.KeyHash[:], expected}, &matches); readErr != nil {
			return false, readErr
		}
		if matches {
			return false, err
		}
		return false, nil
	}
	n, err := q.exec(`UPDATE board_sessions SET expires_at=$1, generation=$2, envelope=$3 WHERE key_hash=$4 AND generation=$5`, s.Expires.UTC().UnixNano(), expected+1, append([]byte{}, s.Envelope...), s.KeyHash[:], expected)
	return n == 1, err
}

func clearBoardSessions(q sessionQueries) error {
	var exists bool
	if err := q.scan(`SELECT EXISTS(SELECT 1 FROM board_sessions)`, nil, &exists); err != nil {
		return err
	}
	if exists {
		_, err := q.exec(`DELETE FROM board_sessions`)
		return err
	}
	return nil
}

func (s *SQLite) GetBoardSession(ctx context.Context, hash [sha256.Size]byte) (row BoardSession, found bool, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var readErr error
		row, found, readErr = getBoardSession(q, hash)
		return readErr
	})
	return
}

func (s *SQLite) ListBoardSessions(ctx context.Context, now time.Time) (rows []BoardSession, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var readErr error
		rows, readErr = listBoardSessions(q, now)
		return readErr
	})
	return
}

func (s *SQLite) InstallBoardSession(ctx context.Context, row BoardSession, replacements [][sha256.Size]byte, now time.Time) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error { return installBoardSession(q, row, replacements, now) })
}

func (s *SQLite) UpdateBoardSession(ctx context.Context, row BoardSession, expected int64) (applied bool, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var updateErr error
		applied, updateErr = updateBoardSession(q, row, expected)
		return updateErr
	})
	if err != nil {
		applied = false
	}
	return
}

func (s *SQLite) DeleteBoardSession(ctx context.Context, hash [sha256.Size]byte) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error {
		_, err := q.exec(`DELETE FROM board_sessions WHERE key_hash=$1`, hash[:])
		return err
	})
}

func (s *SQLite) DeleteExpiredBoardSessions(ctx context.Context, now time.Time) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error {
		_, err := q.exec(`DELETE FROM board_sessions WHERE expires_at <= $1`, now.UTC().UnixNano())
		return err
	})
}

func (s *SQLite) ClearBoardSessions(ctx context.Context) error {
	return s.withBoardSessions(ctx, clearBoardSessions)
}

func (s *Postgres) GetBoardSession(ctx context.Context, hash [sha256.Size]byte) (row BoardSession, found bool, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var readErr error
		row, found, readErr = getBoardSession(q, hash)
		return readErr
	})
	return
}

func (s *Postgres) ListBoardSessions(ctx context.Context, now time.Time) (rows []BoardSession, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var readErr error
		rows, readErr = listBoardSessions(q, now)
		return readErr
	})
	return
}

func (s *Postgres) InstallBoardSession(ctx context.Context, row BoardSession, replacements [][sha256.Size]byte, now time.Time) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error { return installBoardSession(q, row, replacements, now) })
}

func (s *Postgres) UpdateBoardSession(ctx context.Context, row BoardSession, expected int64) (applied bool, err error) {
	err = s.withBoardSessions(ctx, func(q sessionQueries) error {
		var updateErr error
		applied, updateErr = updateBoardSession(q, row, expected)
		return updateErr
	})
	if err != nil {
		applied = false
	}
	return
}

func (s *Postgres) DeleteBoardSession(ctx context.Context, hash [sha256.Size]byte) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error {
		_, err := q.exec(`DELETE FROM board_sessions WHERE key_hash=$1`, hash[:])
		return err
	})
}

func (s *Postgres) DeleteExpiredBoardSessions(ctx context.Context, now time.Time) error {
	return s.withBoardSessions(ctx, func(q sessionQueries) error {
		_, err := q.exec(`DELETE FROM board_sessions WHERE expires_at <= $1`, now.UTC().UnixNano())
		return err
	})
}

func (s *Postgres) ClearBoardSessions(ctx context.Context) error {
	return s.withBoardSessions(ctx, clearBoardSessions)
}
