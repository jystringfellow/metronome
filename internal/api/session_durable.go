package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	sessionPerActor = 16
	// BoardSessionKeySize is the length of the AES-256-GCM key that seals durable board sessions.
	BoardSessionKeySize = 32
	envelopeV1          = byte(1)
	envelopeNonceSize   = 12
	envelopeDomain      = "metronome board session"
)

var errSessionKey = errors.New("board session key must be 32 bytes")

type durableBoardSessions struct {
	store       store.BoardSessionStore
	aead        cipher.AEAD
	maxLifetime time.Duration
}

// sessionEnvelope is the sealed payload of a version 1 board session row. Refresh fields stay empty
// until the board keeps refresh tokens.
type sessionEnvelope struct {
	Issuer         string    `json:"issuer"`
	Subject        string    `json:"subject"`
	Mode           string    `json:"mode"`
	ClientID       string    `json:"client_id"`
	TokenExpires   time.Time `json:"token_expires"`
	TokenLifetime  int64     `json:"token_lifetime"`
	RefreshToken   string    `json:"refresh_token"`
	RefreshExpires int64     `json:"refresh_expires"`
}

// DurableBoardSessions keeps board sessions in sessions instead of process memory, sealed with key, and
// bounds each session to maxLifetime from sign-in. Call it before Ready.
func (s *Service) DurableBoardSessions(sessions store.BoardSessionStore, key []byte, maxLifetime time.Duration) error {
	if len(key) != BoardSessionKeySize {
		return errSessionKey
	}
	block, err := aes.NewCipher(bytes.Clone(key))
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCMWithNonceSize(block, envelopeNonceSize)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.durable = &durableBoardSessions{store: sessions, aead: aead, maxLifetime: maxLifetime}
	return nil
}

func (s *Service) durableSessions() *durableBoardSessions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.durable
}

// sessionAAD binds a sealed envelope to its row, so a ciphertext copied to another row, actor, expiry or
// generation fails to open. Every field is length-prefixed.
func sessionAAD(version byte, row store.BoardSession) []byte {
	var aad []byte
	field := func(value []byte) {
		aad = binary.BigEndian.AppendUint32(aad, uint32(len(value)))
		aad = append(aad, value...)
	}
	field([]byte(envelopeDomain))
	field([]byte{version})
	field(row.KeyHash[:])
	field([]byte(row.Actor))
	field(binary.BigEndian.AppendUint64(nil, uint64(row.Expires.UTC().UnixNano())))
	field(binary.BigEndian.AppendUint64(nil, uint64(row.Generation)))
	return aad
}

func (d *durableBoardSessions) seal(row store.BoardSession, envelope sessionEnvelope) ([]byte, error) {
	plain, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, envelopeNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := append([]byte{envelopeV1}, nonce...)
	return d.aead.Seal(sealed, nonce, plain, sessionAAD(envelopeV1, row)), nil
}

func (d *durableBoardSessions) open(row store.BoardSession) (sessionEnvelope, bool) {
	var envelope sessionEnvelope
	data := row.Envelope
	if len(data) < 1+envelopeNonceSize+d.aead.Overhead() || data[0] != envelopeV1 {
		return envelope, false
	}
	nonce, sealed := data[1:1+envelopeNonceSize], data[1+envelopeNonceSize:]
	plain, err := d.aead.Open(nil, nonce, sealed, sessionAAD(envelopeV1, row))
	if err != nil || json.Unmarshal(plain, &envelope) != nil || envelope.Issuer == "" || envelope.Subject == "" ||
		(envelope.Mode != "device" && envelope.Mode != "redirect") {
		return sessionEnvelope{}, false
	}
	return envelope, true
}

// boundToConfig reports whether a sealed session was issued under the current issuer, sign-in mode and
// that mode's client.
func (s *Service) boundToConfig(envelope sessionEnvelope) bool {
	return envelope.Issuer == s.auth.Config.Issuer && envelope.Mode == s.auth.Config.BoardSignIn &&
		envelope.ClientID == s.boardModeClientID(envelope.Mode)
}

func (s *Service) boardModeClientID(mode string) string {
	if mode == "redirect" {
		return s.auth.BoardClientID
	}
	return s.auth.Config.ClientID
}

func boardSessionsUnavailable(w http.ResponseWriter) {
	writeError(w, &flow.Error{Code: "unavailable", Message: "board sessions are unavailable"})
}

type sessionLookup int

const (
	sessionFound sessionLookup = iota
	sessionMissing
	sessionUnavailable
)

// lookupBoardSession returns the live session under key. Expired, undecryptable, unknown-version and
// rebound rows are deleted and reported missing.
func (s *Service) lookupBoardSession(ctx context.Context, key [sha256.Size]byte) (boardSession, sessionLookup) {
	durable := s.durableSessions()
	now := s.boardNow()
	if durable == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		session, ok := s.sessions[key]
		if ok && !now.Before(session.Expires) {
			delete(s.sessions, key)
			ok = false
		}
		if !ok {
			return boardSession{}, sessionMissing
		}
		return session, sessionFound
	}
	row, found, err := durable.store.GetBoardSession(ctx, key)
	if err != nil {
		return boardSession{}, sessionUnavailable
	}
	if !found {
		return boardSession{}, sessionMissing
	}
	envelope, ok := durable.open(row)
	if !ok || !now.Before(row.Expires) || !s.boundToConfig(envelope) {
		if durable.store.DeleteBoardSession(ctx, key) != nil {
			return boardSession{}, sessionUnavailable
		}
		return boardSession{}, sessionMissing
	}
	return boardSession{Identity: oidc.Identity{Actor: row.Actor, Issuer: envelope.Issuer, Subject: envelope.Subject}, Expires: row.Expires}, sessionFound
}

func (s *Service) forgetBoardSession(ctx context.Context, key [sha256.Size]byte) error {
	if durable := s.durableSessions(); durable != nil {
		return durable.store.DeleteBoardSession(ctx, key)
	}
	s.mu.Lock()
	delete(s.sessions, key)
	s.mu.Unlock()
	return nil
}

// installBoardSession replaces the sessions in replace and those named by the request's session cookies,
// keeps at most sessionPerActor sessions for the actor and sessionLimit in memory, evicting the soonest
// expiring (then lowest key hash) first, and installs a session for identity under a new ID. The caller
// has already refused a token that expired by now.
func (s *Service) installBoardSession(r *http.Request, replace [][sha256.Size]byte, identity oidc.Identity, tokenExpires time.Time, mode string) (string, boardSession, error) {
	id := newBoardID()
	key := boardID(id)
	replace = append([][sha256.Size]byte(nil), replace...)
	for _, cookie := range r.Cookies() {
		if cookie.Name == s.boardCookieName(false) {
			replace = append(replace, boardID(cookie.Value))
		}
	}
	session := boardSession{Identity: identity, Expires: tokenExpires.UTC()}
	if durable := s.durableSessions(); durable != nil {
		now := s.boardNow()
		if limit := now.Add(durable.maxLifetime).UTC(); limit.Before(session.Expires) {
			session.Expires = limit
		}
		row := store.BoardSession{KeyHash: key, Actor: identity.Actor, Expires: session.Expires, Generation: 1}
		envelope := sessionEnvelope{Issuer: identity.Issuer, Subject: identity.Subject, Mode: mode, ClientID: s.boardModeClientID(mode),
			TokenExpires: tokenExpires.UTC(), TokenLifetime: int64(tokenExpires.Sub(now) / time.Second)}
		sealed, err := durable.seal(row, envelope)
		if err != nil {
			return "", boardSession{}, err
		}
		row.Envelope = sealed
		if err := durable.store.InstallBoardSession(r.Context(), row, replace, now); err != nil {
			return "", boardSession{}, err
		}
		return id, session, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[[sha256.Size]byte]boardSession)
	}
	for _, old := range replace {
		delete(s.sessions, old)
	}
	evict := func(match func(boardSession) bool) {
		var victim [sha256.Size]byte
		var oldest time.Time
		found := false
		for candidate, current := range s.sessions {
			if !match(current) {
				continue
			}
			if !found || current.Expires.Before(oldest) || current.Expires.Equal(oldest) && bytes.Compare(candidate[:], victim[:]) < 0 {
				victim, oldest, found = candidate, current.Expires, true
			}
		}
		if found {
			delete(s.sessions, victim)
		}
	}
	owned := 0
	for _, current := range s.sessions {
		if current.Actor == identity.Actor {
			owned++
		}
	}
	for ; owned >= sessionPerActor; owned-- {
		evict(func(current boardSession) bool { return current.Actor == identity.Actor })
	}
	if len(s.sessions) >= sessionLimit {
		evict(func(boardSession) bool { return true })
	}
	s.sessions[key] = session
	return id, session, nil
}
