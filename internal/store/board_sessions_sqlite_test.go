package store

import (
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"
)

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
