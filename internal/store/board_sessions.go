package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"sort"
	"time"
)

// BoardSession is opaque session state outside the event log. KeyHash is the
// SHA-256 digest of a fresh session ID; Envelope belongs to the caller.
type BoardSession struct {
	KeyHash    [sha256.Size]byte
	Actor      string
	Expires    time.Time
	Generation int64
	Envelope   []byte
}

// BoardSessionStore stores sessions independently of events. Install atomically
// replaces named hashes, removes expiry <= now, reserves actor/global capacity,
// and inserts generation 1. Retained hash collisions fail without any changes.
// Callers must use a fresh hash for each sign-in, including after deletion.
// Get does not interpret expiry. Update ignores session.Generation and applies
// only to an existing expected generation, incrementing it without upserting.
type BoardSessionStore interface {
	GetBoardSession(context.Context, [sha256.Size]byte) (BoardSession, bool, error)
	InstallBoardSession(context.Context, BoardSession, [][sha256.Size]byte, time.Time) error
	UpdateBoardSession(context.Context, BoardSession, int64) (bool, error)
	DeleteBoardSession(context.Context, [sha256.Size]byte) error
	DeleteExpiredBoardSessions(context.Context, time.Time) error
	ClearBoardSessions(context.Context) error
}

const boardSessionActorLimit = 16
const boardSessionLimit = 1024

var (
	_                    BoardSessionStore = (*Memory)(nil)
	_                    BoardSessionStore = (*SQLite)(nil)
	_                    BoardSessionStore = (*Postgres)(nil)
	errSessionExpired                      = errors.New("cannot install expired board session")
	errSessionCollision                    = errors.New("board session hash already exists")
	errSessionGeneration                   = errors.New("invalid board session generation")
)

func copyBoardSession(s BoardSession) BoardSession {
	s.Envelope = append([]byte{}, s.Envelope...)
	s.Expires = s.Expires.UTC()
	return s
}

func validGeneration(g int64) error {
	if g == math.MaxInt64 {
		return errSessionGeneration
	}
	return nil
}

func (m *Memory) GetBoardSession(ctx context.Context, hash [sha256.Size]byte) (BoardSession, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return BoardSession{}, false, err
	}
	s, ok := m.sessions[hash]
	return copyBoardSession(s), ok, nil
}

func (m *Memory) InstallBoardSession(ctx context.Context, s BoardSession, replacements [][sha256.Size]byte, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.Expires.After(now) {
		return errSessionExpired
	}
	// Work on a copy so even a collision rolls back replacement and eviction.
	next := make(map[[sha256.Size]byte]BoardSession, len(m.sessions)+1)
	for h, row := range m.sessions {
		if row.Expires.After(now) {
			next[h] = row
		}
	}
	for _, h := range replacements {
		delete(next, h)
	}
	if _, exists := next[s.KeyHash]; exists {
		return errSessionCollision
	}
	ordered := make([]BoardSession, 0, len(next))
	for _, row := range next {
		ordered = append(ordered, row)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Expires.Equal(ordered[j].Expires) {
			return bytes.Compare(ordered[i].KeyHash[:], ordered[j].KeyHash[:]) < 0
		}
		return ordered[i].Expires.Before(ordered[j].Expires)
	})
	actorCount := 0
	for _, row := range ordered {
		if row.Actor == s.Actor {
			actorCount++
		}
	}
	for _, row := range ordered {
		if actorCount < boardSessionActorLimit {
			break
		}
		if row.Actor == s.Actor {
			delete(next, row.KeyHash)
			actorCount--
		}
	}
	for _, row := range ordered {
		if len(next) < boardSessionLimit {
			break
		}
		delete(next, row.KeyHash)
	}
	s.Generation = 1
	next[s.KeyHash] = copyBoardSession(s)
	m.sessions = next
	return nil
}

func (m *Memory) UpdateBoardSession(ctx context.Context, s BoardSession, expected int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	old, ok := m.sessions[s.KeyHash]
	if !ok || old.Generation != expected {
		return false, nil
	}
	if err := validGeneration(expected); err != nil {
		return false, err
	}
	s.Generation = expected + 1
	m.sessions[s.KeyHash] = copyBoardSession(s)
	return true, nil
}

func (m *Memory) DeleteBoardSession(ctx context.Context, hash [sha256.Size]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(m.sessions, hash)
	return nil
}

func (m *Memory) DeleteExpiredBoardSessions(ctx context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for h, s := range m.sessions {
		if !s.Expires.After(now) {
			delete(m.sessions, h)
		}
	}
	return nil
}

func (m *Memory) ClearBoardSessions(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	clear(m.sessions)
	return nil
}
