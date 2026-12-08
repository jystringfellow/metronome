package store

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSQLiteBoardSessionSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	for _, stage := range []string{"new", "reopened"} {
		t.Run(stage, func(t *testing.T) {
			s, err := OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			rows, err := s.db.QueryContext(t.Context(), `SELECT name, type, "notnull", pk FROM pragma_table_info('board_sessions') ORDER BY cid`)
			if err != nil {
				t.Fatal(err)
			}
			type column struct {
				name, kind    string
				required, key int
			}
			var columns []column
			for rows.Next() {
				var c column
				if err := rows.Scan(&c.name, &c.kind, &c.required, &c.key); err != nil {
					t.Fatal(err)
				}
				columns = append(columns, c)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			want := []column{{"key_hash", "BLOB", 1, 1}, {"actor", "TEXT", 1, 0}, {"expires_at", "INTEGER", 1, 0}, {"generation", "INTEGER", 1, 0}, {"envelope", "BLOB", 1, 0}}
			if !reflect.DeepEqual(columns, want) {
				t.Fatalf("session columns: %+v", columns)
			}
			for index, want := range map[string]string{"board_sessions_actor_expiry": "actor,expires_at,key_hash", "board_sessions_expiry": "expires_at,key_hash"} {
				var got string
				if err := s.db.QueryRowContext(t.Context(), `SELECT group_concat(name, ',') FROM (SELECT name FROM pragma_index_info($1) ORDER BY seqno)`, index).Scan(&got); err != nil || got != want {
					t.Fatalf("index %s: %s, %v", index, got, err)
				}
			}
			for _, tc := range []struct {
				hash       []byte
				generation int64
			}{{make([]byte, 31), 1}, {make([]byte, 33), 1}, {make([]byte, 32), 0}, {make([]byte, 32), -1}} {
				if _, err := s.db.ExecContext(t.Context(), `INSERT INTO board_sessions VALUES ($1,'pat',1,$2,x'01')`, tc.hash, tc.generation); err == nil {
					t.Fatal("invalid hash length or generation accepted")
				}
			}
		})
	}
}

func TestSQLiteBoardSessionInstallRollback(t *testing.T) {
	s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	original := testBoardSession()
	if err := s.InstallBoardSession(t.Context(), original, nil, now); err != nil {
		t.Fatal(err)
	}
	// Force failure at insertion, after replacement and cleanup have executed.
	if _, err := s.db.ExecContext(t.Context(), `CREATE TRIGGER reject_session BEFORE INSERT ON board_sessions BEGIN SELECT RAISE(ABORT, 'rejected'); END`); err != nil {
		t.Fatal(err)
	}
	incoming := original
	incoming.KeyHash[0]++
	if err := s.InstallBoardSession(t.Context(), incoming, [][32]byte{original.KeyHash}, now); err == nil {
		t.Fatal("trigger did not reject insert")
	}
	if _, ok, err := s.GetBoardSession(t.Context(), original.KeyHash); err != nil || !ok {
		t.Fatal("failed install removed original", err)
	}
	if _, ok, err := s.GetBoardSession(t.Context(), incoming.KeyHash); err != nil || ok {
		t.Fatal("failed install inserted row", err)
	}
}

func TestBoardSessionGenerationOverflow(t *testing.T) {
	row := testBoardSession()
	row.Generation = math.MaxInt64
	memory := NewMemory()
	memory.sessions = map[[32]byte]BoardSession{row.KeyHash: row}
	if ok, err := memory.UpdateBoardSession(t.Context(), row, math.MaxInt64); ok || !errors.Is(err, errSessionGeneration) {
		t.Fatal("memory overflow", ok, err)
	}
	s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `UPDATE board_sessions SET generation=$1`, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateBoardSession(t.Context(), row, math.MaxInt64); ok || !errors.Is(err, errSessionGeneration) {
		t.Fatal("SQLite overflow", ok, err)
	}
	if got, ok, err := s.GetBoardSession(t.Context(), row.KeyHash); err != nil || !ok || got.Generation != math.MaxInt64 {
		t.Fatal("overflow changed generation", err)
	}
}
