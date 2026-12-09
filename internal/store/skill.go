package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/skill"
)

var ErrSkillNotFound = errors.New("skill not found")

type SkillStorage interface {
	PutSkillBlob(context.Context, SkillBlob) error
	GetSkillBlob(context.Context, string) (SkillBlob, error)
	PutSkillVerifiedPin(context.Context, SkillVerifiedPin) error
	GetSkillVerifiedPin(context.Context, SkillVerifiedPin) (SkillVerifiedPin, error)
}
type SkillBlob struct {
	Digest        string
	Archive       []byte
	ArchiveSHA256 string
	Size          int64
	ScriptBearing bool
	CreatedAt     string
}
type SkillVerifiedPin struct{ SourceURL, Path, CommitSHA, Digest, VerifiedAt string }

func (p SkillVerifiedPin) key() [4]string {
	return [4]string{p.SourceURL, p.Path, p.CommitSHA, p.Digest}
}
func BlobRecord(b skill.Blob) SkillBlob {
	return SkillBlob{Digest: b.Digest, Archive: b.Archive, ArchiveSHA256: b.ArchiveSHA256, Size: b.Size, ScriptBearing: b.ScriptBearing}
}

type SkillLimits = skill.Limits

func NewMemoryWithSkillLimits(limits SkillLimits) (*Memory, error) {
	l, err := skill.ResolveLimits(limits)
	if err != nil {
		return nil, err
	}
	m := NewMemory()
	m.skillLimits = l
	return m, nil
}
func OpenSQLiteWithSkillLimits(ctx context.Context, path string, limits SkillLimits) (*SQLite, error) {
	l, err := skill.ResolveLimits(limits)
	if err != nil {
		return nil, err
	}
	s, err := OpenSQLite(ctx, path)
	if err != nil {
		return nil, err
	}
	s.skillLimits = l
	return s, nil
}
func OpenPostgresWithSkillLimits(ctx context.Context, url string, limits SkillLimits) (*Postgres, error) {
	l, err := skill.ResolveLimits(limits)
	if err != nil {
		return nil, err
	}
	s, err := OpenPostgres(ctx, url)
	if err != nil {
		return nil, err
	}
	s.skillLimits = l
	return s, nil
}
func verifySkillBlob(b SkillBlob, limits ...SkillLimits) error {
	l := SkillLimits{}
	if len(limits) > 0 {
		l = limits[0]
	}
	return skill.Verify(skill.Blob{Digest: b.Digest, Archive: b.Archive, ArchiveSHA256: b.ArchiveSHA256, Size: b.Size, ScriptBearing: b.ScriptBearing}, l)
}
func timestamp(s string) (string, error) {
	if s == "" {
		return time.Now().UTC().Format(time.RFC3339Nano), nil
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return s, err
}
func cloneBlob(b SkillBlob) SkillBlob { b.Archive = append([]byte(nil), b.Archive...); return b }
func (m *Memory) PutSkillBlob(ctx context.Context, b SkillBlob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifySkillBlob(b, m.skillLimits); err != nil {
		return err
	}
	if old, ok := m.skillBlobs[b.Digest]; ok && verifySkillBlob(old, m.skillLimits) == nil {
		return nil
	}
	var err error
	b.CreatedAt, err = timestamp(b.CreatedAt)
	if err != nil {
		return err
	}
	if m.skillBlobs == nil {
		m.skillBlobs = map[string]SkillBlob{}
	}
	m.skillBlobs[b.Digest] = cloneBlob(b)
	return nil
}
func (m *Memory) GetSkillBlob(ctx context.Context, d string) (SkillBlob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return SkillBlob{}, err
	}
	b, ok := m.skillBlobs[d]
	if !ok {
		return SkillBlob{}, ErrSkillNotFound
	}
	if err := verifySkillBlob(b, m.skillLimits); err != nil {
		return SkillBlob{}, err
	}
	return cloneBlob(b), nil
}
func (m *Memory) PutSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := skill.ValidatePin(p.SourceURL, p.Path, p.CommitSHA, p.Digest); err != nil {
		return err
	}
	b, ok := m.skillBlobs[p.Digest]
	if !ok {
		return ErrSkillNotFound
	}
	if err := verifySkillBlob(b, m.skillLimits); err != nil {
		return err
	}
	var err error
	p.VerifiedAt, err = timestamp(p.VerifiedAt)
	if err != nil {
		return err
	}
	if m.skillPins == nil {
		m.skillPins = map[[4]string]SkillVerifiedPin{}
	}
	if _, ok := m.skillPins[p.key()]; !ok {
		m.skillPins[p.key()] = p
	}
	return nil
}
func (m *Memory) GetSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) (SkillVerifiedPin, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return SkillVerifiedPin{}, err
	}
	p, ok := m.skillPins[p.key()]
	if !ok {
		return p, ErrSkillNotFound
	}
	return p, nil
}

const sqliteSkillsDDL = `CREATE TABLE IF NOT EXISTS skill_blobs (digest TEXT PRIMARY KEY, archive BLOB NOT NULL, archive_sha256 TEXT NOT NULL, size INTEGER NOT NULL, script_bearing INTEGER NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS skill_verified_pins (source_url TEXT NOT NULL, path TEXT NOT NULL, commit_sha TEXT NOT NULL, digest TEXT NOT NULL REFERENCES skill_blobs(digest), verified_at TEXT NOT NULL, PRIMARY KEY(source_url,path,commit_sha,digest));`
const postgresSkillsDDL = `CREATE TABLE skill_blobs (digest text PRIMARY KEY, archive bytea NOT NULL, archive_sha256 text NOT NULL, size bigint NOT NULL, script_bearing boolean NOT NULL, created_at text NOT NULL);
CREATE TABLE skill_verified_pins (source_url text NOT NULL, path text NOT NULL, commit_sha text NOT NULL, digest text NOT NULL REFERENCES skill_blobs(digest), verified_at text NOT NULL, PRIMARY KEY(source_url,path,commit_sha,digest));`

func postgresSkillsSchemaDDL(schema string) string {
	blobs := pgx.Identifier{schema, "skill_blobs"}.Sanitize()
	pins := pgx.Identifier{schema, "skill_verified_pins"}.Sanitize()
	return fmt.Sprintf(`CREATE TABLE %s (digest text PRIMARY KEY, archive bytea NOT NULL, archive_sha256 text NOT NULL, size bigint NOT NULL, script_bearing boolean NOT NULL, created_at text NOT NULL);
 CREATE TABLE %s (source_url text NOT NULL, path text NOT NULL, commit_sha text NOT NULL, digest text NOT NULL REFERENCES %s(digest), verified_at text NOT NULL, PRIMARY KEY(source_url,path,commit_sha,digest));`, blobs, pins, blobs)
}

const blobColumns = `digest,archive,archive_sha256,size,script_bearing,created_at`
const pinColumns = `source_url,path,commit_sha,digest,verified_at`

type rowScanner interface{ Scan(...any) error }
type skillQueries struct {
	limits SkillLimits
	row    func(context.Context, string, ...any) rowScanner
	exec   func(context.Context, string, ...any) error
}

func sqlSkillQueries(tx *sql.Tx) skillQueries {
	return skillQueries{
		row: func(ctx context.Context, q string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, q, args...)
		},
		exec: func(ctx context.Context, q string, args ...any) error {
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		},
	}
}
func pgQuery(q string) string {
	for i := 1; strings.Contains(q, "?"); i++ {
		q = strings.Replace(q, "?", "$"+strconv.Itoa(i), 1)
	}
	return q
}

type pgSkillRow struct{ pgx.Row }

func (r pgSkillRow) Scan(args ...any) error {
	err := r.Row.Scan(args...)
	if errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return postgresError("read skill", err)
}
func pgSkillQueries(tx pgx.Tx) skillQueries {
	return skillQueries{
		row: func(ctx context.Context, q string, args ...any) rowScanner {
			return pgSkillRow{tx.QueryRow(ctx, pgQuery(q), args...)}
		},
		exec: func(ctx context.Context, q string, args ...any) error {
			_, err := tx.Exec(ctx, pgQuery(q), args...)
			return postgresError("write skill", err)
		},
	}
}
func scanBlob(row rowScanner) (SkillBlob, error) {
	var b SkillBlob
	err := row.Scan(&b.Digest, &b.Archive, &b.ArchiveSHA256, &b.Size, &b.ScriptBearing, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
		return b, ErrSkillNotFound
	}
	return b, err
}
func scanPin(row rowScanner) (SkillVerifiedPin, error) {
	var p SkillVerifiedPin
	err := row.Scan(&p.SourceURL, &p.Path, &p.CommitSHA, &p.Digest, &p.VerifiedAt)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
		return p, ErrSkillNotFound
	}
	return p, err
}
func getBlob(ctx context.Context, q skillQueries, d string) (SkillBlob, error) {
	return scanBlob(q.row(ctx, `SELECT `+blobColumns+` FROM skill_blobs WHERE digest=?`, d))
}
func getPin(ctx context.Context, q skillQueries, p SkillVerifiedPin) (SkillVerifiedPin, error) {
	return scanPin(q.row(ctx, `SELECT `+pinColumns+` FROM skill_verified_pins WHERE source_url=? AND path=? AND commit_sha=? AND digest=?`, p.SourceURL, p.Path, p.CommitSHA, p.Digest))
}
func putBlob(ctx context.Context, q skillQueries, b SkillBlob) error {
	if err := verifySkillBlob(b, q.limits); err != nil {
		return err
	}
	old, err := getBlob(ctx, q, b.Digest)
	if err == nil && verifySkillBlob(old, q.limits) == nil {
		return nil
	}
	if err != nil && !errors.Is(err, ErrSkillNotFound) {
		return err
	}
	b.CreatedAt, err = timestamp(b.CreatedAt)
	if err != nil {
		return err
	}
	return q.exec(ctx, `INSERT INTO skill_blobs (`+blobColumns+`) VALUES (?,?,?,?,?,?) ON CONFLICT(digest) DO UPDATE SET archive=excluded.archive,archive_sha256=excluded.archive_sha256,size=excluded.size,script_bearing=excluded.script_bearing,created_at=excluded.created_at`, b.Digest, b.Archive, b.ArchiveSHA256, b.Size, b.ScriptBearing, b.CreatedAt)
}
func putPin(ctx context.Context, q skillQueries, p SkillVerifiedPin) error {
	if err := skill.ValidatePin(p.SourceURL, p.Path, p.CommitSHA, p.Digest); err != nil {
		return err
	}
	b, err := getBlob(ctx, q, p.Digest)
	if err != nil {
		return err
	}
	if err = verifySkillBlob(b, q.limits); err != nil {
		return err
	}
	p.VerifiedAt, err = timestamp(p.VerifiedAt)
	if err != nil {
		return err
	}
	return q.exec(ctx, `INSERT INTO skill_verified_pins (`+pinColumns+`) VALUES (?,?,?,?,?) ON CONFLICT(source_url,path,commit_sha,digest) DO NOTHING`, p.SourceURL, p.Path, p.CommitSHA, p.Digest, p.VerifiedAt)
}
func (s *SQLite) skillTx(ctx context.Context, f func(skillQueries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := sqlSkillQueries(tx)
	q.limits = s.skillLimits
	if err = f(q); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *SQLite) PutSkillBlob(ctx context.Context, b SkillBlob) error {
	return s.skillTx(ctx, func(q skillQueries) error { return putBlob(ctx, q, b) })
}
func (s *SQLite) GetSkillBlob(ctx context.Context, d string) (b SkillBlob, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error {
		b, err = getBlob(ctx, q, d)
		if err != nil {
			return err
		}
		return verifySkillBlob(b, s.skillLimits)
	})
	if err != nil {
		return SkillBlob{}, err
	}
	return
}
func (s *SQLite) PutSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) error {
	return s.skillTx(ctx, func(q skillQueries) error { return putPin(ctx, q, p) })
}
func (s *SQLite) GetSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) (out SkillVerifiedPin, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error { out, err = getPin(ctx, q, p); return err })
	return
}

func (s *Postgres) skillTx(ctx context.Context, f func(skillQueries) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSequence(ctx); err != nil {
		return err
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return postgresError("begin skill transaction", err)
	}
	defer rollbackPostgres(tx)
	q := pgSkillQueries(tx)
	q.limits = s.skillLimits
	if err = f(q); err != nil {
		return err
	}
	return postgresError("commit skill transaction", tx.Commit(ctx))
}
func (s *Postgres) PutSkillBlob(ctx context.Context, b SkillBlob) error {
	return s.skillTx(ctx, func(q skillQueries) error { return putBlob(ctx, q, b) })
}
func (s *Postgres) GetSkillBlob(ctx context.Context, d string) (b SkillBlob, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error {
		b, err = getBlob(ctx, q, d)
		if err != nil {
			return err
		}
		return verifySkillBlob(b, s.skillLimits)
	})
	if err != nil {
		return SkillBlob{}, err
	}
	return
}
func (s *Postgres) PutSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) error {
	return s.skillTx(ctx, func(q skillQueries) error { return putPin(ctx, q, p) })
}
func (s *Postgres) GetSkillVerifiedPin(ctx context.Context, p SkillVerifiedPin) (out SkillVerifiedPin, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error { out, err = getPin(ctx, q, p); return err })
	return
}

func (m *Memory) SetSkillLimits(l SkillLimits) error {
	resolved, err := skill.ResolveLimits(l)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.skillLimits = resolved
	return nil
}
func (s *SQLite) SetSkillLimits(l SkillLimits) error {
	resolved, err := skill.ResolveLimits(l)
	if err == nil {
		s.skillLimits = resolved
	}
	return err
}
func (s *Postgres) SetSkillLimits(l SkillLimits) error {
	resolved, err := skill.ResolveLimits(l)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skillLimits = resolved
	return nil
}
func expiredSkill(created string, cutoff time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, created)
	return err == nil && at.Before(cutoff)
}
func (m *Memory) CollectSkillBlobs(ctx context.Context, cutoff time.Time, keep map[string]bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for digest, b := range m.skillBlobs {
		if !keep[digest] && expiredSkill(b.CreatedAt, cutoff) {
			for key, p := range m.skillPins {
				if p.Digest == digest {
					delete(m.skillPins, key)
				}
			}
			delete(m.skillBlobs, digest)
		}
	}
	return nil
}
func collectSkillBlobs(ctx context.Context, q skillQueries, cutoff time.Time, keep map[string]bool) error {
	cursor := ""
	for {
		var digest, created string
		err := q.row(ctx, `SELECT digest,created_at FROM skill_blobs WHERE digest>? ORDER BY digest LIMIT 1`, cursor).Scan(&digest, &created)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		cursor = digest
		if keep[digest] || !expiredSkill(created, cutoff) {
			continue
		}
		if err = q.exec(ctx, `DELETE FROM skill_verified_pins WHERE digest=?`, digest); err != nil {
			return err
		}
		if err = q.exec(ctx, `DELETE FROM skill_blobs WHERE digest=?`, digest); err != nil {
			return err
		}
	}
}
func (s *SQLite) CollectSkillBlobs(ctx context.Context, cutoff time.Time, keep map[string]bool) error {
	return s.skillTx(ctx, func(q skillQueries) error { return collectSkillBlobs(ctx, q, cutoff, keep) })
}
func (s *Postgres) CollectSkillBlobs(ctx context.Context, cutoff time.Time, keep map[string]bool) error {
	return s.skillTx(ctx, func(q skillQueries) error { return collectSkillBlobs(ctx, q, cutoff, keep) })
}

func (s *Memory) VerifiedSkillArchive(ctx context.Context, digest string) ([]byte, error) {
	b, err := s.GetSkillBlob(ctx, digest)
	return b.Archive, err
}

func (s *SQLite) VerifiedSkillArchive(ctx context.Context, digest string) ([]byte, error) {
	b, err := s.GetSkillBlob(ctx, digest)
	return b.Archive, err
}

func (s *Postgres) VerifiedSkillArchive(ctx context.Context, digest string) ([]byte, error) {
	b, err := s.GetSkillBlob(ctx, digest)
	return b.Archive, err
}

func (m *Memory) SkillBlobDigests(ctx context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(m.skillBlobs))
	for digest := range m.skillBlobs {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	return digests, nil
}
func skillBlobDigests(ctx context.Context, q skillQueries) ([]string, error) {
	var digests []string
	cursor := ""
	for {
		var digest string
		err := q.row(ctx, `SELECT digest FROM skill_blobs WHERE digest>? ORDER BY digest LIMIT 1`, cursor).Scan(&digest)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
			return digests, nil
		}
		if err != nil {
			return nil, err
		}
		digests = append(digests, digest)
		cursor = digest
	}
}
func (s *SQLite) SkillBlobDigests(ctx context.Context) (out []string, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error { out, err = skillBlobDigests(ctx, q); return err })
	return
}
func (s *Postgres) SkillBlobDigests(ctx context.Context) (out []string, err error) {
	err = s.skillTx(ctx, func(q skillQueries) error { out, err = skillBlobDigests(ctx, q); return err })
	return
}
