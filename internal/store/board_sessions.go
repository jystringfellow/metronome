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

type BoardSession struct {
	KeyHash    [sha256.Size]byte
	Actor      string
	Expires    time.Time
	Generation int64
	Envelope   []byte
}

type BoardSessionStore interface {
	GetBoardSession(context.Context, [sha256.Size]byte) (BoardSession, bool, error)
	// ListBoardSessions returns every unexpired row ordered by expiry then key hash, without envelopes.
	ListBoardSessions(context.Context, time.Time) ([]BoardSession, error)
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

func (m *Memory) ListBoardSessions(ctx context.Context, now time.Time) ([]BoardSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rows []BoardSession
	for _, row := range m.sessions {
		if row.Expires.After(now) {
			rows = append(rows, BoardSession{KeyHash: row.KeyHash, Actor: row.Actor, Expires: row.Expires.UTC(), Generation: row.Generation})
		}
	}
	sortBoardSessions(rows)
	return rows, nil
}

func sortBoardSessions(rows []BoardSession) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Expires.Equal(rows[j].Expires) {
			return bytes.Compare(rows[i].KeyHash[:], rows[j].KeyHash[:]) < 0
		}
		return rows[i].Expires.Before(rows[j].Expires)
	})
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
	sortBoardSessions(ordered)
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
	s.Actor = old.Actor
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
