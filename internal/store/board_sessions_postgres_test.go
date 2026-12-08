package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func testBoardSession() BoardSession {
	return BoardSession{KeyHash: sha256.Sum256([]byte("example-session")), Actor: "pat", Expires: time.Now().UTC().Add(time.Hour), Envelope: []byte{1, 2, 3}}
}

func TestPostgresBoardSessionPrivileges(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	s.Close()
	role := pgtest.Role(t, url)
	// Tables belong to the administrator, so schema CREATE grants no table rights.
	s = testPostgres(t, role)
	if err := s.ClearBoardSessions(t.Context()); err != nil {
		t.Fatal("empty clear needs no DELETE", err)
	}
	s.Close()
	candidate, err := OpenPostgresStandby(t.Context(), role, false, nil, nil)
	if err != nil {
		t.Fatal("SELECT-only inspection", err)
	}
	candidate.Close()
	row := testBoardSession()
	s = testPostgres(t, role)
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err == nil {
		t.Fatal("install without DELETE succeeded")
	}
	s.Close()
	pgtest.BoardSessionPrivileges(t, url, role, "INSERT")
	s = testPostgres(t, role)
	if err := s.ClearBoardSessions(t.Context()); err == nil {
		t.Fatal("empty clear without SELECT succeeded")
	}
	s.Close()
	candidate, err = OpenPostgresStandby(t.Context(), role, false, nil, nil)
	if candidate != nil {
		candidate.Close()
	}
	if err == nil {
		t.Fatal("standby without SELECT succeeded")
	}
	pgtest.BoardSessionPrivileges(t, url, role, "SELECT", "INSERT", "UPDATE", "DELETE")
	s = testPostgres(t, role)
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateBoardSession(t.Context(), row, 1); err != nil || !ok {
		t.Fatal("full rights update", ok, err)
	}
	s.Close()
	pgtest.BoardSessionPrivileges(t, url, role, "SELECT", "INSERT")
	s = testPostgres(t, role)
	if err := s.ClearBoardSessions(t.Context()); err == nil {
		t.Fatal("nonempty clear without DELETE succeeded")
	}
	if _, ok, err := s.GetBoardSession(t.Context(), row.KeyHash); err != nil || !ok {
		t.Fatal("failed clear changed row", err)
	}
	s.Close()
	pgtest.BoardSessionPrivileges(t, url, role, "SELECT", "INSERT", "UPDATE", "DELETE")
	s = testPostgres(t, role)
	if err := s.DeleteBoardSession(t.Context(), row.KeyHash); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteExpiredBoardSessions(t.Context(), row.Expires); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearBoardSessions(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresBoardSessionClearWithStandbyLock(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	row := testBoardSession()
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	observer := adminConnection(t, url)
	tx, err := observer.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackPostgres(tx)
	if _, err := tx.Exec(t.Context(), `LOCK TABLE board_sessions IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := s.ClearBoardSessions(ctx); err != nil {
		t.Fatal("clear conflicts with standby ACCESS SHARE", err)
	}
}

func TestPostgresStandbyBoardSessionRequiresSelect(t *testing.T) {
	for _, privilege := range []string{"INSERT", "UPDATE", "DELETE"} {
		t.Run(privilege, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			s.Close()
			role := pgtest.Role(t, url)
			pgtest.BoardSessionPrivileges(t, url, role, privilege)
			admin := adminConnection(t, url)
			catalog := postgresCatalog(t, admin)
			attempts := StandbyAttempts()
			// Each write grant permits ACCESS SHARE, even without SELECT.
			conn := adminConnection(t, role)
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackPostgres(tx)
			if _, err := tx.Exec(t.Context(), `LOCK TABLE board_sessions IN ACCESS SHARE MODE`); err != nil {
				t.Fatal("write privilege must permit inspection lock", err)
			}
			rollbackPostgres(tx)
			candidate, err := OpenPostgresStandby(t.Context(), role, false, nil, nil)
			if candidate != nil {
				candidate.Close()
			}
			if err == nil || err.Error() != "PostgreSQL standby board_sessions read failed (SQLSTATE 42501)" {
				t.Fatal("standby must require SELECT on empty sessions", err)
			}
			if StandbyAttempts() != attempts || postgresCatalog(t, admin) != catalog {
				t.Fatal("rejected standby changed catalog or attempted writer lock")
			}
			pgtest.BoardSessionPrivileges(t, url, role, "SELECT", privilege)
			candidate, err = OpenPostgresStandby(t.Context(), role, false, nil, nil)
			if err != nil {
				t.Fatal("standby with SELECT", err)
			}
			candidate.Close()
		})
	}
}

func sessionOperations(s *Postgres) []func(context.Context) error {
	row := testBoardSession()
	return []func(context.Context) error{
		func(ctx context.Context) error { _, _, err := s.GetBoardSession(ctx, row.KeyHash); return err },
		func(ctx context.Context) error { return s.InstallBoardSession(ctx, row, nil, time.Now()) },
		func(ctx context.Context) error { _, err := s.UpdateBoardSession(ctx, row, 1); return err },
		func(ctx context.Context) error { return s.DeleteBoardSession(ctx, row.KeyHash) },
		func(ctx context.Context) error { return s.DeleteExpiredBoardSessions(ctx, time.Now()) },
		s.ClearBoardSessions,
	}
}

func TestPostgresBoardSessionFencing(t *testing.T) {
	for _, mode := range []string{"fenced", "stopped", "released", "queued"} {
		t.Run(mode, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			row := testBoardSession()
			if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
				t.Fatal(err)
			}
			expected := ErrReleased
			switch mode {
			case "fenced":
				pgtest.TakeoverWriter(t, url, postgresLockKey("metronome:", s.schema), int32(s.conn.PgConn().PID()))
				expected = ErrFenced
			case "stopped":
				s.StopAdmission()
			case "released":
				if err := s.Release(); err != nil {
					t.Fatal(err)
				}
			case "queued":
				s.mu.Lock()
				result := make(chan error, 1)
				go func() { result <- s.ClearBoardSessions(t.Context()) }()
				s.StopAdmission()
				s.mu.Unlock()
				if err := <-result; !errors.Is(err, ErrReleased) {
					t.Fatal("queued operation admitted", err)
				}
			}
			for i, op := range sessionOperations(s) {
				if err := op(t.Context()); !errors.Is(err, expected) {
					t.Fatalf("operation %d: %v, want %v", i, err, expected)
				}
			}
		})
	}
}

func TestPostgresBoardSessionStandbyTakeover(t *testing.T) {
	url := pgtest.URL(t)
	s := testPostgres(t, url)
	row := testBoardSession()
	if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := OpenPostgresStandby(t.Context(), url, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	got, ok, err := next.GetBoardSession(t.Context(), row.KeyHash)
	if err != nil || !ok || got.Generation != 1 || string(got.Envelope) != string(row.Envelope) {
		t.Fatal("takeover lost session", err)
	}
}
