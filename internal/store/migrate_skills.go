package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"reflect"

	"github.com/jystringfellow/metronome/internal/skill"
)

// walkSQLiteSkills detects each optional relation independently. A read-only
// transaction pins one snapshot; only one archive row is retained at a time.
func walkSQLiteSkills(ctx context.Context, source *SQLite, blob func(SkillBlob) error, pin func(SkillVerifiedPin) error) (string, error) {
	tx, err := source.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	h := sha256.New()
	for _, table := range []string{"skill_blobs", "skill_verified_pins"} {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table).Scan(&exists); err != nil {
			return "", err
		}
		hashRow(h, []any{table, exists})
		if !exists {
			continue
		}
		columns, order := blobColumns, "digest"
		if table == "skill_verified_pins" {
			columns, order = pinColumns, "source_url,path,commit_sha,digest"
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM `+table+` ORDER BY `+order)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			if table == "skill_blobs" {
				b, err := scanBlob(rows)
				if err == nil {
					err = verifySkillBlob(b, source.skillLimits)
				}
				if err == nil {
					err = blob(b)
				}
				if err != nil {
					rows.Close()
					return "", fmt.Errorf("copy skill blob: %w", err)
				}
				hashRow(h, b)
			} else {
				p, err := scanPin(rows)
				if err == nil {
					err = skill.ValidatePin(p.SourceURL, p.Path, p.CommitSHA, p.Digest)
				}
				if err == nil {
					err = pin(p)
				}
				if err != nil {
					rows.Close()
					return "", fmt.Errorf("copy verified pin: %w", err)
				}
				hashRow(h, p)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
func hashRow(h hash.Hash, v any) {
	b, _ := json.Marshal(v)
	_, _ = h.Write(b)
	_, _ = h.Write([]byte{'\n'})
}
func sameBlob(a, b SkillBlob) bool {
	return a.Digest == b.Digest && bytes.Equal(a.Archive, b.Archive) && a.ArchiveSHA256 == b.ArchiveSHA256 && a.Size == b.Size && a.ScriptBearing == b.ScriptBearing && a.CreatedAt == b.CreatedAt
}
func copySQLiteSkills(ctx context.Context, source *SQLite, dst *Postgres) (string, error) {
	dst.mu.Lock()
	defer dst.mu.Unlock()
	if err := dst.checkSequence(ctx); err != nil {
		return "", err
	}
	tx, err := dst.conn.Begin(ctx)
	if err != nil {
		return "", postgresError("begin skill copy", err)
	}
	defer rollbackPostgres(tx)
	q := pgSkillQueries(tx)
	q.limits = dst.skillLimits
	fingerprint, err := walkSQLiteSkills(ctx, source, func(b SkillBlob) error {
		old, err := getBlob(ctx, q, b.Digest)
		if err == nil && !sameBlob(old, b) {
			return errors.New("conflicting destination skill blob")
		}
		if err != nil && !errors.Is(err, ErrSkillNotFound) {
			return err
		}
		if errors.Is(err, ErrSkillNotFound) {
			if err = q.exec(ctx, `INSERT INTO skill_blobs (`+blobColumns+`) VALUES (?,?,?,?,?,?)`, b.Digest, b.Archive, b.ArchiveSHA256, b.Size, b.ScriptBearing, b.CreatedAt); err != nil {
				return err
			}
		}
		copied, err := getBlob(ctx, q, b.Digest)
		if err != nil {
			return err
		}
		if !sameBlob(copied, b) {
			return errors.New("copied skill blob differs")
		}
		return verifySkillBlob(copied, dst.skillLimits)
	}, func(p SkillVerifiedPin) error {
		b, err := getBlob(ctx, q, p.Digest)
		if err != nil {
			return err
		}
		if err = verifySkillBlob(b, dst.skillLimits); err != nil {
			return err
		}
		old, err := getPin(ctx, q, p)
		if err == nil && !reflect.DeepEqual(old, p) {
			return errors.New("conflicting destination verified pin")
		}
		if err != nil && !errors.Is(err, ErrSkillNotFound) {
			return err
		}
		if errors.Is(err, ErrSkillNotFound) {
			if err = q.exec(ctx, `INSERT INTO skill_verified_pins (`+pinColumns+`) VALUES (?,?,?,?,?)`, p.SourceURL, p.Path, p.CommitSHA, p.Digest, p.VerifiedAt); err != nil {
				return err
			}
		}
		copied, err := getPin(ctx, q, p)
		if err != nil {
			return err
		}
		if copied != p {
			return errors.New("copied verified pin differs")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", postgresError("commit skill copy", err)
	}
	return fingerprint, nil
}
