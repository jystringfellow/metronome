package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func migrationSkills(t *testing.T, path string) (*SQLite, SkillBlob, []SkillVerifiedPin) {
	t.Helper()
	s, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b := testSkillBlob(t, "ordinary prose\n")
	b.CreatedAt = "2026-12-01T01:02:03.123456789+00:00"
	if err := s.PutSkillBlob(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	p := testSkillPin(b)
	p.VerifiedAt = "2026-12-02T01:02:03.123456789+00:00"
	other := p
	other.CommitSHA = strings.Repeat("b", 40)
	pins := []SkillVerifiedPin{p, other}
	for _, pin := range pins {
		if err := s.PutSkillVerifiedPin(t.Context(), pin); err != nil {
			t.Fatal(err)
		}
	}
	return s, b, pins
}
func TestPostgresCopySQLiteSkills(t *testing.T) {
	for _, mode := range []string{"fresh", "event prefix", "full event retry", "legacy", "blobs only", "pins only"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			url := pgtest.URL(t)
			dst := testPostgres(t, url)
			path, events := migrationSource(t)
			s, b, pins := migrationSkills(t, path)
			sourceSession := testBoardSession()
			destinationSession := testBoardSession()
			destinationSession.KeyHash[0] ^= 1
			if err := s.InstallBoardSession(ctx, sourceSession, nil, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := dst.InstallBoardSession(ctx, destinationSession, nil, time.Now()); err != nil {
				t.Fatal(err)
			}
			destinationSession.Generation = 1
			checkSessions := func() {
				t.Helper()
				if _, found, err := dst.GetBoardSession(ctx, sourceSession.KeyHash); err != nil || found {
					t.Fatal("copied source session", err)
				}
				if got, found, err := dst.GetBoardSession(ctx, destinationSession.KeyHash); err != nil || !found || !reflect.DeepEqual(got, destinationSession) {
					t.Fatal("lost destination session", err)
				}
				if _, found, err := s.GetBoardSession(ctx, sourceSession.KeyHash); err != nil || !found {
					t.Fatal("changed source session", err)
				}
			}

			extra := testSkillBlob(t, "unrelated durable state")
			if err := dst.PutSkillBlob(ctx, extra); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "event prefix":
				if _, err := dst.Append(ctx, events[:1]); err != nil {
					t.Fatal(err)
				}
			case "full event retry":
				if _, err := dst.Append(ctx, events); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				if _, err := s.db.Exec(`DROP TABLE skill_verified_pins; DROP TABLE skill_blobs`); err != nil {
					t.Fatal(err)
				}
			case "blobs only":
				if _, err := s.db.Exec(`DROP TABLE skill_verified_pins`); err != nil {
					t.Fatal(err)
				}
			case "pins only":
				if _, err := s.db.Exec(`DROP TABLE skill_blobs`); err != nil {
					t.Fatal(err)
				}
				if err := dst.PutSkillBlob(ctx, b); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := range 2 {
				result, err := CopySQLite(ctx, path, dst)
				if err != nil {
					t.Fatal(err)
				}
				if attempt == 1 && result.Copied != 0 {
					t.Fatal("rerun copied events twice")
				}
				checkSessions()
				gotEvents, err := dst.Load(ctx)
				if err != nil || !reflect.DeepEqual(gotEvents, events) {
					t.Fatal("events changed")
				}
				gotExtra, err := dst.GetSkillBlob(ctx, extra.Digest)
				if err != nil || !sameBlob(gotExtra, extra) {
					t.Fatal("unrelated durable state lost")
				}
				if mode != "legacy" {
					got, err := dst.GetSkillBlob(ctx, b.Digest)
					if err != nil || !sameBlob(got, b) {
						t.Fatalf("blob exact copy differs: %v", err)
					}
				}
				if mode != "legacy" && mode != "blobs only" {
					for _, pin := range pins {
						got, err := dst.GetSkillVerifiedPin(ctx, pin)
						if err != nil || got != pin {
							t.Fatalf("pin exact copy differs: %+v %v", got, err)
						}
					}
				}
			}
			// Reopening proves the auxiliary copy is durable independently of events.
			dst.Close()
			dst = testPostgres(t, url)
			checkSessions()
			if mode != "legacy" {
				got, err := dst.GetSkillBlob(ctx, b.Digest)
				if err != nil || !sameBlob(got, b) {
					t.Fatal("copied blob was not durable")
				}
			}
		})
	}
}
func TestPostgresCopySQLiteSkillConflicts(t *testing.T) {
	for _, mode := range []string{"blob", "pin", "corrupt destination", "corrupt source", "missing reference"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dst := testPostgres(t, pgtest.URL(t))
			path, events := migrationSource(t)
			source, b, pins := migrationSkills(t, path)
			// An existing event prefix must survive refusal, without appending the suffix.
			if _, err := dst.Append(ctx, events[:1]); err != nil {
				t.Fatal(err)
			}
			var wantBlob *SkillBlob
			var wantPin *SkillVerifiedPin
			switch mode {
			case "blob":
				conflict := b
				conflict.CreatedAt = "2026-12-03T00:00:00Z"
				if err := dst.PutSkillBlob(ctx, conflict); err != nil {
					t.Fatal(err)
				}
				wantBlob = &conflict
			case "pin":
				if err := dst.PutSkillBlob(ctx, b); err != nil {
					t.Fatal(err)
				}
				conflict := pins[0]
				conflict.VerifiedAt = "2026-12-03T00:00:00Z"
				if err := dst.PutSkillVerifiedPin(ctx, conflict); err != nil {
					t.Fatal(err)
				}
				wantBlob = &b
				wantPin = &conflict
			case "corrupt destination":
				if err := dst.PutSkillBlob(ctx, b); err != nil {
					t.Fatal(err)
				}
				if _, err := dst.conn.Exec(ctx, `UPDATE skill_blobs SET archive_sha256='corrupt' WHERE digest=$1`, b.Digest); err != nil {
					t.Fatal(err)
				}
			case "corrupt source":
				if _, err := source.db.Exec(`UPDATE skill_blobs SET archive_sha256='corrupt'`); err != nil {
					t.Fatal(err)
				}
			case "missing reference":
				if _, err := source.db.Exec(`DROP TABLE skill_blobs`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := CopySQLite(ctx, path, dst); err == nil {
				t.Fatal("conflicting or unverified data silently accepted")
			}
			gotEvents, err := dst.Load(ctx)
			if err != nil || !reflect.DeepEqual(gotEvents, events[:1]) {
				t.Fatal("conflict changed event prefix")
			}
			if wantBlob != nil {
				got, err := dst.GetSkillBlob(ctx, b.Digest)
				if err != nil || !sameBlob(got, *wantBlob) {
					t.Fatal("conflict overwrote durable blob")
				}
			}
			if wantPin != nil {
				got, err := dst.GetSkillVerifiedPin(ctx, *wantPin)
				if err != nil || got != *wantPin {
					t.Fatal("conflict overwrote durable pin")
				}
			}
			// The auxiliary transaction rolls back all rows, including rows before a
			// conflicting pin. Source corruption can be repaired and retried normally.
			if mode == "corrupt source" {
				if err := source.PutSkillBlob(ctx, b); err != nil {
					t.Fatal(err)
				}
				if _, err := CopySQLite(ctx, path, dst); err != nil {
					t.Fatalf("retry after repair: %v", err)
				}
			}
		})
	}
}
func TestWalkSQLiteOptionalSkillTables(t *testing.T) {
	// Runs without PostgreSQL and verifies optional-table detection independently.
	for _, mode := range []string{"both", "none", "blobs", "pins"} {
		t.Run(mode, func(t *testing.T) {
			s, b, pins := migrationSkills(t, filepath.Join(t.TempDir(), "source.db"))
			if mode == "none" || mode == "blobs" {
				if _, err := s.db.Exec(`DROP TABLE skill_verified_pins`); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "none" || mode == "pins" {
				if _, err := s.db.Exec(`DROP TABLE skill_blobs`); err != nil {
					t.Fatal(err)
				}
			}
			var blobs []SkillBlob
			var actualPins []SkillVerifiedPin
			fingerprint, err := walkSQLiteSkills(t.Context(), s, func(b SkillBlob) error { blobs = append(blobs, b); return nil }, func(p SkillVerifiedPin) error { actualPins = append(actualPins, p); return nil })
			if err != nil {
				t.Fatal(err)
			}
			if mode == "both" || mode == "blobs" {
				if len(blobs) != 1 || !sameBlob(blobs[0], b) {
					t.Fatal("blob differs")
				}
			} else if len(blobs) != 0 {
				t.Fatal("read missing table")
			}
			if mode == "both" || mode == "pins" {
				if !reflect.DeepEqual(actualPins, pins) {
					t.Fatal("pins differ")
				}
			} else if len(actualPins) != 0 {
				t.Fatal("read missing pins")
			}
			again, err := walkSQLiteSkills(t.Context(), s, func(SkillBlob) error { return nil }, func(SkillVerifiedPin) error { return nil })
			if err != nil || fingerprint != again {
				t.Fatal("unstable auxiliary fingerprint")
			}
			if mode == "both" {
				if _, err := s.db.Exec(`UPDATE skill_verified_pins SET verified_at='2026-12-04T00:00:00Z'`); err != nil {
					t.Fatal(err)
				}
				changed, err := walkSQLiteSkills(t.Context(), s, func(SkillBlob) error { return nil }, func(SkillVerifiedPin) error { return nil })
				if err != nil || fingerprint == changed {
					t.Fatal("fingerprint ignored changed source state")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := walkSQLiteSkills(ctx, s, func(SkillBlob) error { return nil }, func(SkillVerifiedPin) error { return nil }); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation: %v", err)
			}
		})
	}
}

func TestPostgresCopySkillErrorsKeepSQLSTATE(t *testing.T) {
	for _, table := range []string{"skill_blobs", "skill_verified_pins"} {
		t.Run(table, func(t *testing.T) {
			source, b, _ := migrationSkills(t, filepath.Join(t.TempDir(), "source.db"))
			dst := testPostgres(t, pgtest.URL(t))
			if err := dst.PutSkillBlob(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			// Fixed table names above are test-owned identifiers, never external input.
			if _, err := dst.conn.Exec(t.Context(), `ALTER TABLE `+table+` RENAME TO example_old`); err != nil {
				t.Fatal(err)
			}
			_, err := copySQLiteSkills(t.Context(), source, dst)
			if err == nil || !strings.Contains(err.Error(), "SQLSTATE 42P01") {
				t.Fatalf("copy lost SQLSTATE: %v", err)
			}
			if strings.Contains(err.Error(), "example_old") {
				t.Fatal("copy exposed raw PostgreSQL details")
			}
		})
	}
}
