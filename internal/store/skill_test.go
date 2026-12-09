package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func testSkillBlob(t *testing.T, body string) SkillBlob {
	t.Helper()
	b, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte(body)}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	out := BlobRecord(b)
	out.CreatedAt = "2026-12-01T01:02:03.123456789Z"
	return out
}
func testSkillPin(b SkillBlob) SkillVerifiedPin {
	return SkillVerifiedPin{SourceURL: "https://example.com/acme/skills.git", Path: "example", CommitSHA: strings.Repeat("a", 40), Digest: b.Digest, VerifiedAt: "2026-12-02T01:02:03.123456789Z"}
}
func TestSkillStorage(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var st SkillStorage
			var reopen func() SkillStorage
			switch backend {
			case "memory":
				st = NewMemory()
			case "sqlite":
				path := filepath.Join(t.TempDir(), "skills.db")
				s, err := OpenSQLite(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				st = s
				reopen = func() SkillStorage {
					s.Close()
					s, err = OpenSQLite(t.Context(), path)
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
			case "postgres":
				url := pgtest.URL(t)
				s := testPostgres(t, url)
				st = s
				reopen = func() SkillStorage { s.Close(); return testPostgres(t, url) }
			}
			ctx := t.Context()
			b := testSkillBlob(t, "ordinary prose\n")
			p := testSkillPin(b)
			if _, err := st.GetSkillBlob(ctx, b.Digest); !errors.Is(err, ErrSkillNotFound) {
				t.Fatalf("missing blob: %v", err)
			}
			if err := st.PutSkillVerifiedPin(ctx, p); !errors.Is(err, ErrSkillNotFound) {
				t.Fatalf("pin without blob: %v", err)
			}
			if err := st.PutSkillBlob(ctx, b); err != nil {
				t.Fatal(err)
			}
			if err := st.PutSkillVerifiedPin(ctx, p); err != nil {
				t.Fatal(err)
			}
			assertSkillValidationErrors(t, st, b, p)
			warned, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("---\nname: " + strings.Repeat("é", 65) + "\ndescription: " + strings.Repeat("é", 1025) + "\n---\n" + strings.Repeat("body text body text body text body text body text\n", 501))}}, skill.Limits{})
			if err != nil || len(warned.Warnings) != 4 {
				t.Fatalf("guidance fixture: %v, %+v", err, warned.Warnings)
			}
			warnedRecord := BlobRecord(warned)
			if err := st.PutSkillBlob(ctx, warnedRecord); err != nil {
				t.Fatal("guidance refused blob", err)
			}
			warnedPin := testSkillPin(warnedRecord)
			if err := st.PutSkillVerifiedPin(ctx, warnedPin); err != nil {
				t.Fatal("guidance refused pin", err)
			}
			if _, err := st.GetSkillBlob(ctx, warned.Digest); err != nil {
				t.Fatal(err)
			}
			if _, err := st.GetSkillVerifiedPin(ctx, warnedPin); err != nil {
				t.Fatal(err)
			}

			duplicate := b
			duplicate.CreatedAt = "2026-12-03T00:00:00Z"
			if err := st.PutSkillBlob(ctx, duplicate); err != nil {
				t.Fatal(err)
			}
			duplicatePin := p
			duplicatePin.VerifiedAt = duplicate.CreatedAt
			if err := st.PutSkillVerifiedPin(ctx, duplicatePin); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetSkillBlob(ctx, b.Digest)
			if err != nil || !sameBlob(got, b) {
				t.Fatalf("deduplication changed first blob timestamp or bytes: %v", err)
			}
			got.Archive[0] ^= 1
			got, err = st.GetSkillBlob(ctx, b.Digest)
			if err != nil || !bytes.Equal(got.Archive, b.Archive) {
				t.Fatal("archive aliases durable storage")
			}
			gotPin, err := st.GetSkillVerifiedPin(ctx, p)
			if err != nil || gotPin != p {
				t.Fatalf("deduplication changed first pin timestamp: %+v %v", gotPin, err)
			}
			wrong := p
			wrong.Path = "different"
			if _, err := st.GetSkillVerifiedPin(ctx, wrong); !errors.Is(err, ErrSkillNotFound) {
				t.Fatal("pin identity ignored path")
			}
			other := testSkillBlob(t, "different prose")
			if err := st.PutSkillBlob(ctx, other); err != nil {
				t.Fatal(err)
			}
			otherPin := p
			otherPin.Digest = other.Digest
			if err := st.PutSkillVerifiedPin(ctx, otherPin); err != nil {
				t.Fatalf("historical digest for the same source tuple refused: %v", err)
			}
			invalid := b
			invalid.Archive = []byte("corrupt")
			if err := st.PutSkillBlob(ctx, invalid); err == nil {
				t.Fatal("invalid replacement accepted")
			}
			got, err = st.GetSkillBlob(ctx, b.Digest)
			if err != nil || !sameBlob(got, b) {
				t.Fatal("invalid incoming data removed good blob")
			}
			large := testSkillBlob(t, strings.Repeat("line\n", 501))
			if err := st.PutSkillBlob(ctx, large); err != nil {
				t.Fatal("guidance refused persistence", err)
			}
			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for range 8 {
				wg.Go(func() {
					if err := st.PutSkillBlob(ctx, b); err != nil {
						errs <- err
						return
					}
					if _, err := st.GetSkillBlob(ctx, b.Digest); err != nil {
						errs <- err
						return
					}
					if err := st.PutSkillVerifiedPin(ctx, p); err != nil {
						errs <- err
						return
					}
					_, err := st.GetSkillVerifiedPin(ctx, p)
					errs <- err
				})
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			log := st.(interface {
				Load(context.Context) ([]flow.Event, error)
			})
			events, err := log.Load(ctx)
			if err != nil || len(events) != 0 {
				t.Fatal("skill storage changed event log")
			}
			if reopen != nil {
				st = reopen()
				got, err = st.GetSkillBlob(ctx, b.Digest)
				if err != nil || !sameBlob(got, b) {
					t.Fatal("blob not durable")
				}
				gotPin, err = st.GetSkillVerifiedPin(ctx, p)
				if err != nil || gotPin != p {
					t.Fatal("pin not durable")
				}
			}
		})
	}
}
func TestSkillBlobRepair(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var st SkillStorage
			var corrupt func(string, SkillBlob)
			switch backend {
			case "memory":
				m := NewMemory()
				st = m
				corrupt = func(field string, b SkillBlob) { m.mu.Lock(); defer m.mu.Unlock(); m.skillBlobs[b.Digest] = b }
			case "sqlite":
				s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "skills.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				st = s
				corrupt = func(field string, b SkillBlob) {
					_, err := s.db.ExecContext(t.Context(), `UPDATE skill_blobs SET archive=?,archive_sha256=?,size=?,script_bearing=? WHERE digest=?`, b.Archive, b.ArchiveSHA256, b.Size, b.ScriptBearing, b.Digest)
					if err != nil {
						t.Fatal(err)
					}
				}
			case "postgres":
				s := testPostgres(t, pgtest.URL(t))
				st = s
				corrupt = func(field string, b SkillBlob) {
					s.mu.Lock()
					defer s.mu.Unlock()
					_, err := s.conn.Exec(t.Context(), `UPDATE skill_blobs SET archive=$1,archive_sha256=$2,size=$3,script_bearing=$4 WHERE digest=$5`, b.Archive, b.ArchiveSHA256, b.Size, b.ScriptBearing, b.Digest)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			b := testSkillBlob(t, "ordinary prose")
			if err := st.PutSkillBlob(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"archive", "hash", "size", "script", "canonical digest"} {
				bad := cloneBlob(b)
				switch field {
				case "archive":
					bad.Archive[0] ^= 1
				case "hash":
					bad.ArchiveSHA256 = skill.Hash(nil)
				case "size":
					bad.Size++
				case "script":
					bad.ScriptBearing = true
				case "canonical digest":
					other := testSkillBlob(t, "different bytes")
					other.Digest = b.Digest
					bad = other
				}
				corrupt(field, bad)
				if _, err := st.GetSkillBlob(t.Context(), b.Digest); !errors.Is(err, skill.ErrVerification) {
					t.Fatalf("%s corruption accepted: %v", field, err)
				}
				if err := st.PutSkillVerifiedPin(t.Context(), testSkillPin(b)); err == nil {
					t.Fatal("verified pin accepted corrupt blob")
				}
				if err := st.PutSkillBlob(t.Context(), b); err != nil {
					t.Fatalf("%s repair: %v", field, err)
				}
				got, err := st.GetSkillBlob(t.Context(), b.Digest)
				if err != nil || !sameBlob(got, b) {
					t.Fatalf("%s repair differs: %v", field, err)
				}
			}
		})
	}
}
func TestPostgresSkillFence(t *testing.T) {
	for _, mode := range []string{"released", "sequence moved", "reconnect", "schema changed"} {
		t.Run(mode, func(t *testing.T) {
			url := pgtest.URL(t)
			s := testPostgres(t, url)
			b := testSkillBlob(t, "text")
			p := testSkillPin(b)
			ctx := t.Context()
			if err := s.PutSkillBlob(ctx, b); err != nil {
				t.Fatal(err)
			}
			if err := s.PutSkillVerifiedPin(ctx, p); err != nil {
				t.Fatal(err)
			}
			var want error
			switch mode {
			case "released":
				if err := s.Release(); err != nil {
					t.Fatal(err)
				}
				want = ErrReleased
			case "sequence moved":
				admin := adminConnection(t, url)
				_, err := admin.Exec(ctx, `INSERT INTO events(seq,id,type,at,actor,data,auth) VALUES(1,'external','example','2026-12-01T00:00:00Z','pat','{}','')`)
				if err != nil {
					t.Fatal(err)
				}
				want = ErrFenced
			case "reconnect":
				terminateWriter(t, adminConnection(t, url), s)
				if err := closePostgres(s.conn); err != nil {
					t.Fatal(err)
				}
			case "schema changed":
				terminateWriter(t, adminConnection(t, url), s)
				if err := closePostgres(s.conn); err != nil {
					t.Fatal(err)
				}
				admin := adminConnection(t, url)
				if _, err := admin.Exec(ctx, `INSERT INTO metronome_schema(version) VALUES (99)`); err != nil {
					t.Fatal(err)
				}
				want = ErrFenced
			}
			calls := []func() error{func() error {
				return s.CollectSkillBlobs(ctx, time.Now().Add(-24*time.Hour), map[string]bool{b.Digest: true})
			}, func() error { return s.PutSkillBlob(ctx, b) }, func() error { _, err := s.GetSkillBlob(ctx, b.Digest); return err }, func() error { return s.PutSkillVerifiedPin(ctx, p) }, func() error { _, err := s.GetSkillVerifiedPin(ctx, p); return err }}
			for _, call := range calls {
				err := call()
				if !errors.Is(err, want) {
					t.Fatalf("skill fence want %v got %v", want, err)
				}
			}
		})
	}
}
func TestPostgresSkillUpgrades(t *testing.T) {
	for _, version := range []int{0, 1, 2} {
		t.Run(string(rune('0'+version)), func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			if version != 0 {
				ddl := `CREATE TABLE metronome_schema(version integer PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now()); INSERT INTO metronome_schema(version) VALUES (` + string(rune('0'+version)) + `); CREATE TABLE events(seq bigint PRIMARY KEY CHECK(seq>0),id text NOT NULL UNIQUE,type text NOT NULL,at text NOT NULL,actor text NOT NULL,data bytea NOT NULL`
				if version == 2 {
					ddl += `,auth text NOT NULL DEFAULT ''`
				}
				ddl += `);`
				if _, err := admin.Exec(t.Context(), ddl); err != nil {
					t.Fatal(err)
				}
				auth := ""
				columns := "seq,id,type,at,actor,data"
				values := `1,'old','example','2026-12-01T00:00:00Z','pat','{}'`
				if version == 2 {
					columns += ",auth"
					auth = `{"issuer":"https://example.com","subject":"pat"}`
					values += `,'` + auth + `'`
				}
				if _, err := admin.Exec(t.Context(), `INSERT INTO events(`+columns+`) VALUES (`+values+`)`); err != nil {
					t.Fatal(err)
				}
			}
			s := testPostgres(t, url)
			var got int
			if err := admin.QueryRow(t.Context(), `SELECT MAX(version) FROM metronome_schema`).Scan(&got); err != nil || got != 3 {
				t.Fatalf("upgrade version %d: %v", got, err)
			}
			events, err := s.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if version > 0 {
				if len(events) != 1 || events[0].ID != "old" || version == 2 && events[0].Auth == nil {
					t.Fatal("upgrade lost event/auth")
				}
			}
			b := testSkillBlob(t, "text")
			if err := s.PutSkillBlob(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			p := testSkillPin(b)
			if err := s.PutSkillVerifiedPin(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			actual, err := s.GetSkillVerifiedPin(t.Context(), p)
			if err != nil || !reflect.DeepEqual(actual, p) {
				t.Fatal("upgrade skill tables unavailable")
			}
			row := testBoardSession()
			if err := s.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
				t.Fatal("upgrade session table unavailable", err)
			}
			s.Close()
			s = testPostgres(t, url)
			row.Generation = 1
			if got, found, err := s.GetBoardSession(t.Context(), row.KeyHash); err != nil || !found || !reflect.DeepEqual(got, row) {
				t.Fatal("upgraded session not durable", err)
			}
			if got, err := s.GetSkillBlob(t.Context(), b.Digest); err != nil || !sameBlob(got, b) {
				t.Fatal("upgraded blob not durable", err)
			}
			if got, err := s.GetSkillVerifiedPin(t.Context(), p); err != nil || got != p {
				t.Fatal("upgraded pin not durable", err)
			}
			if got, err := s.Load(t.Context()); err != nil || !reflect.DeepEqual(got, events) {
				t.Fatal("reopen changed migrated events", err)
			}
			var indexes int
			if err := s.conn.QueryRow(t.Context(), `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='board_sessions' AND indexname IN ('board_sessions_actor_expiry','board_sessions_expiry')`).Scan(&indexes); err != nil || indexes != 2 {
				t.Fatal("upgraded session indexes", indexes, err)
			}

		})
	}
}

func TestSkillStoreConfiguredLimits(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			b := testSkillBlob(t, strings.Repeat("prose\n", 1000))
			var open func(SkillLimits) SkillStorage
			switch backend {
			case "memory":
				open = func(l SkillLimits) SkillStorage {
					s, err := NewMemoryWithSkillLimits(l)
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
			case "sqlite":
				open = func(l SkillLimits) SkillStorage {
					s, err := OpenSQLiteWithSkillLimits(t.Context(), filepath.Join(t.TempDir(), "skills.db"), l)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { s.Close() })
					return s
				}
			case "postgres":
				open = func(l SkillLimits) SkillStorage {
					s, err := OpenPostgresWithSkillLimits(t.Context(), pgtest.URL(t), l)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { s.Close() })
					return s
				}
			}
			limited := open(SkillLimits{MaxBytes: 1000, MaxExpanded: 5000})
			if err := limited.PutSkillBlob(t.Context(), b); !errors.Is(err, skill.ErrLimit) {
				t.Fatalf("configured expanded limit ignored: %v", err)
			}
			if _, err := limited.GetSkillBlob(t.Context(), b.Digest); !errors.Is(err, ErrSkillNotFound) {
				t.Fatal("over-limit blob partially stored")
			}
			allowed := open(SkillLimits{MaxBytes: 2000, MaxExpanded: 8000})
			if err := allowed.PutSkillBlob(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			if got, err := allowed.GetSkillBlob(t.Context(), b.Digest); err != nil || !sameBlob(got, b) {
				t.Fatalf("configured bounds not used on read: %v", err)
			}
			if err := allowed.PutSkillVerifiedPin(t.Context(), testSkillPin(b)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresSkillUpgradeRefusesIncompleteSchema(t *testing.T) {
	for _, version := range []string{"-1", "1", "2"} {
		t.Run(version, func(t *testing.T) {
			url := pgtest.URL(t)
			admin := adminConnection(t, url)
			if _, err := admin.Exec(t.Context(), `CREATE TABLE metronome_schema(version integer PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now()); INSERT INTO metronome_schema(version) VALUES (`+version+`)`); err != nil {
				t.Fatal(err)
			}
			st, err := OpenPostgres(t.Context(), url)
			if st != nil {
				st.Close()
			}
			if err == nil {
				t.Fatal("incomplete schema accepted")
			}
			var count int
			if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relname IN ('board_sessions','skill_blobs','skill_verified_pins')`).Scan(&count); err != nil || count != 0 {
				t.Fatal("refusal changed schema")
			}
		})
	}
}

func assertSkillValidationErrors(t *testing.T, st SkillStorage, b SkillBlob, p SkillVerifiedPin) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		change   func(*SkillVerifiedPin)
		want     string
		sentinel error
	}{
		{"path", func(p *SkillVerifiedPin) { p.Path = "../escape" }, "", skill.ErrPath},
		{"URL", func(p *SkillVerifiedPin) { p.SourceURL = "https://example.com/repo?query=forbidden" }, "invalid skill source URL", nil},
		{"commit", func(p *SkillVerifiedPin) { p.CommitSHA = "main" }, "skill commit must be a full 40-character SHA", nil},
	} {
		invalid := p
		tc.change(&invalid)
		err := st.PutSkillVerifiedPin(t.Context(), invalid)
		if tc.sentinel != nil {
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("%s validation identity lost: %v", tc.name, err)
			}
		} else if err == nil || err.Error() != tc.want {
			t.Fatalf("%s validation error: %v", tc.name, err)
		}
		if _, err := st.GetSkillVerifiedPin(t.Context(), invalid); !errors.Is(err, ErrSkillNotFound) {
			t.Fatalf("invalid %s pin persisted: %v", tc.name, err)
		}
	}
	invalid := testSkillBlob(t, "new blob with invalid timestamp")
	invalid.CreatedAt = "invalid"
	var parseErr *time.ParseError
	if err := st.PutSkillBlob(t.Context(), invalid); !errors.As(err, &parseErr) {
		t.Fatalf("blob timestamp validation type lost: %v", err)
	}
	if _, err := st.GetSkillBlob(t.Context(), invalid.Digest); !errors.Is(err, ErrSkillNotFound) {
		t.Fatal("invalid timestamp blob persisted")
	}
	badPin := p
	badPin.Path = "timestamp"
	badPin.VerifiedAt = "invalid"
	if err := st.PutSkillVerifiedPin(t.Context(), badPin); !errors.As(err, &parseErr) {
		t.Fatalf("pin timestamp validation type lost: %v", err)
	}
	if _, err := st.GetSkillVerifiedPin(t.Context(), badPin); !errors.Is(err, ErrSkillNotFound) {
		t.Fatal("invalid timestamp pin persisted")
	}
	got, err := st.GetSkillBlob(t.Context(), b.Digest)
	if err != nil || !sameBlob(got, b) {
		t.Fatal("validation failure changed valid blob")
	}
}

func TestPostgresSkillErrorsKeepSQLSTATE(t *testing.T) {
	for _, operation := range []string{"read", "write"} {
		t.Run(operation, func(t *testing.T) {
			st := testPostgres(t, pgtest.URL(t))
			b := testSkillBlob(t, "prose")
			var err error
			if operation == "read" {
				if _, err = st.conn.Exec(t.Context(), `ALTER TABLE skill_blobs RENAME TO example_blobs`); err != nil {
					t.Fatal(err)
				}
				_, err = st.GetSkillBlob(t.Context(), b.Digest)
			} else {
				if _, err = st.conn.Exec(t.Context(), `ALTER TABLE skill_blobs ADD CONSTRAINT example_size CHECK (size < 0)`); err != nil {
					t.Fatal(err)
				}
				err = st.PutSkillBlob(t.Context(), b)
			}
			state := "42P01"
			if operation == "write" {
				state = "23514"
			}
			if err == nil || !strings.Contains(err.Error(), "SQLSTATE "+state) {
				t.Fatalf("SQLSTATE lost: %v", err)
			}
			if strings.Contains(err.Error(), "example_") {
				t.Fatal("raw PostgreSQL details escaped sanitization")
			}
		})
	}
}

func TestSQLiteBackupRetainsSkillsAndSessions(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath, backupPath := filepath.Join(dir, "source.db"), filepath.Join(dir, "backup.db")
	source, err := OpenSQLite(ctx, sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	b := testSkillBlob(t, "backed up skill")
	p := testSkillPin(b)
	if err := source.PutSkillBlob(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := source.PutSkillVerifiedPin(ctx, p); err != nil {
		t.Fatal(err)
	}
	row := testBoardSession()
	if err := source.InstallBoardSession(ctx, row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(ctx, sourcePath, backupPath); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenSQLite(ctx, backupPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got, err := restored.GetSkillBlob(ctx, b.Digest); err != nil || !sameBlob(got, b) {
		t.Fatal("backup changed skill blob", err)
	}
	if got, err := restored.GetSkillVerifiedPin(ctx, p); err != nil || got != p {
		t.Fatal("backup changed verified pin", err)
	}
	row.Generation = 1
	if got, found, err := restored.GetBoardSession(ctx, row.KeyHash); err != nil || !found || !reflect.DeepEqual(got, row) {
		t.Fatal("backup changed session", err)
	}
}

func TestSkillBlobCollection(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var st interface {
				SkillStorage
				CollectSkillBlobs(context.Context, time.Time, map[string]bool) error
			}
			switch backend {
			case "memory":
				st = NewMemory()
			case "sqlite":
				s, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "gc.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				st = s
			case "postgres":
				st = testPostgres(t, pgtest.URL(t))
			}
			now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
			cutoff := now.Add(-24 * time.Hour)
			old := testSkillBlob(t, "expired")
			kept := testSkillBlob(t, "referenced")
			young := testSkillBlob(t, "young")
			boundary := testSkillBlob(t, "boundary")
			young.CreatedAt = now.Format(time.RFC3339Nano)
			boundary.CreatedAt = cutoff.Format(time.RFC3339Nano)
			for _, b := range []SkillBlob{old, kept, young, boundary} {
				if err := st.PutSkillBlob(t.Context(), b); err != nil {
					t.Fatal(err)
				}
				if err := st.PutSkillVerifiedPin(t.Context(), testSkillPin(b)); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := st.CollectSkillBlobs(t.Context(), cutoff, map[string]bool{kept.Digest: true}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.GetSkillBlob(t.Context(), old.Digest); !errors.Is(err, ErrSkillNotFound) {
				t.Fatal("expired blob", err)
			}
			if _, err := st.GetSkillVerifiedPin(t.Context(), testSkillPin(old)); !errors.Is(err, ErrSkillNotFound) {
				t.Fatal("verified tuple survived collection", err)
			}
			for _, b := range []SkillBlob{kept, young, boundary} {
				if _, err := st.GetSkillBlob(t.Context(), b.Digest); err != nil {
					t.Fatal("retained blob", err)
				}
			}
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			if err := st.CollectSkillBlobs(cancelled, now, nil); err == nil {
				t.Fatal("ignored cancellation")
			}
		})
	}
}

func TestSkillCollectionRollback(t *testing.T) {
	st, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := testSkillBlob(t, "rollback")
	p := testSkillPin(b)
	if err := st.PutSkillBlob(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSkillVerifiedPin(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_skill_delete BEFORE DELETE ON skill_blobs BEGIN SELECT RAISE(ABORT, 'test refusal'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.CollectSkillBlobs(t.Context(), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), nil); err == nil {
		t.Fatal("ignored deletion failure")
	}
	if _, err := st.GetSkillVerifiedPin(t.Context(), p); err != nil {
		t.Fatal("partial verified-pin deletion", err)
	}
	if _, err := st.GetSkillBlob(t.Context(), b.Digest); err != nil {
		t.Fatal("partial blob deletion", err)
	}
}
