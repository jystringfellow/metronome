// Package skill ingests pinned Git trees and verifies bounded, deterministic archives.
// It never executes skill content.
package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
)

const DefaultMaxBytes int64 = 25 << 20
const DefaultMaxEntries = 10000

var (
	ErrPath         = errors.New("unsafe skill path")
	ErrSymlink      = errors.New("escaping, cyclic, or overlong skill symlink")
	ErrSubmodule    = errors.New("skill submodule is forbidden")
	ErrLFS          = errors.New("skill Git LFS pointer is forbidden")
	ErrLimit        = errors.New("skill limit exceeded")
	ErrVerification = errors.New("skill verification failed")
)

type Limits struct {
	MaxBytes, MaxExpanded int64
	MaxEntries            int
}

// ResolveLimits fills defaults and validates arithmetic before any I/O.
func ResolveLimits(l Limits) (Limits, error) { return l.normalized() }

func (l Limits) normalized() (Limits, error) {
	if l.MaxBytes == 0 {
		l.MaxBytes = DefaultMaxBytes
	}
	if l.MaxBytes < 0 || l.MaxBytes > (1<<63-1)/4 {
		return l, fmt.Errorf("invalid skill_max_bytes")
	}
	if l.MaxExpanded == 0 {
		l.MaxExpanded = 4 * l.MaxBytes
	}
	if l.MaxEntries == 0 {
		l.MaxEntries = DefaultMaxEntries
	}
	if l.MaxExpanded < 1 || l.MaxEntries < 1 || uint64(l.MaxEntries) > uint64((1<<63-1-1024)/16384) {
		return l, fmt.Errorf("invalid skill limits")
	}
	if l.MaxExpanded > (1<<63-1)-int64(l.MaxEntries)*16384-1024 {
		return l, fmt.Errorf("invalid expanded budget")
	}
	return l, nil
}

type Entry struct {
	Path string
	Mode uint32
	Data []byte
	file string
	size int64
}

func (e Entry) length() int64 {
	if e.file != "" {
		return e.size
	}
	return int64(len(e.Data))
}
func (e Entry) open() (io.ReadCloser, error) {
	if e.file != "" {
		return os.Open(e.file)
	}
	return io.NopCloser(newBytesReader(e.Data)), nil
}

type Warning struct{ Field, Message string }
type Blob struct {
	Digest        string
	Archive       []byte
	ArchiveSHA256 string
	Size          int64
	ScriptBearing bool
	Scripts       []string
	Warnings      []Warning
}

func Hash(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }
func ValidDigest(s string) bool {
	if len(s) != 71 || s[:7] != "sha256:" {
		return false
	}
	b, err := hex.DecodeString(s[7:])
	return err == nil && len(b) == 32 && s == "sha256:"+hex.EncodeToString(b)
}

type SizeError struct {
	Kind          string
	Actual, Limit int64
	Largest       []string
}

func (e *SizeError) Error() string {
	return fmt.Sprintf("%v: %s actual %d, limit %d; largest files: %v", ErrLimit, e.Kind, e.Actual, e.Limit, e.Largest)
}
func (e *SizeError) Unwrap() error { return ErrLimit }
func sizeError(kind string, actual, limit int64, entries []Entry) error {
	entries = append([]Entry(nil), entries...)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].length() == entries[j].length() {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].length() > entries[j].length()
	})
	var largest []string
	for i, e := range entries {
		if i == 5 {
			break
		}
		largest = append(largest, fmt.Sprintf("%s (%d)", e.Path, e.length()))
	}
	return &SizeError{kind, actual, limit, largest}
}
func bounds(entries []Entry, l Limits) error {
	var total int64
	for _, e := range entries {
		n := e.length()
		if n < 0 || n > 1<<63-1-total {
			return sizeError("expanded bytes", 1<<63-1, l.MaxExpanded, entries)
		}
		total += n
	}
	if len(entries) > l.MaxEntries {
		return sizeError("entries", int64(len(entries)), int64(l.MaxEntries), entries)
	}
	if total > l.MaxExpanded {
		return sizeError("expanded bytes", total, l.MaxExpanded, entries)
	}
	return nil
}
