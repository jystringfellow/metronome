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
	BoardSessionKeySize = 32
	envelopeV1          = byte(1)
	envelopeNonceSize   = 12
	envelopeDomain      = "metronome board session"
)

var (
	errSessionKey      = errors.New("board session key must be 32 bytes")
	errSessionCapacity = errors.New("board session capacity reserved for workstream role holders")
	errSessionExpired  = errors.New("board sign-in expired before its session was installed")
)

type durableBoardSessions struct {
	store       store.BoardSessionStore
	aead        cipher.AEAD
	maxLifetime time.Duration
}

type sessionEnvelope struct {
	Issuer         string    `json:"issuer"`
	Subject        string    `json:"subject"`
	Mode           string    `json:"mode"`
	ClientID       string    `json:"client_id"`
	TokenExpires   time.Time `json:"token_expires"`
	TokenLifetime  int64     `json:"token_lifetime"`
	RefreshToken   string    `json:"refresh_token"`
	TokenEndpoint  string    `json:"token_endpoint"`
	RefreshExpires int64     `json:"refresh_expires"`
}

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
	sessionRefreshUnavailable
)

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
	if refreshDue(row, envelope, now) {
		return s.refreshBoardSession(ctx, durable, key, row, envelope)
	}
	return durableSession(row, envelope), sessionFound
}

func durableSession(row store.BoardSession, envelope sessionEnvelope) boardSession {
	return boardSession{Identity: oidc.Identity{Actor: row.Actor, Issuer: envelope.Issuer, Subject: envelope.Subject}, Expires: row.Expires}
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

type refreshGrant struct {
	token    string
	endpoint string
}

func (g refreshGrant) usable() bool { return g.token != "" && oidc.SecureURL(g.endpoint) }

func (s *Service) installSession(r *http.Request, replace [][sha256.Size]byte, identity oidc.Identity, tokenExpires time.Time, mode string, grant refreshGrant, eng *flow.Engine) (string, boardSession, error) {
	session := boardSession{Identity: identity, Expires: tokenExpires.UTC()}
	durable := s.durableSessions()
	if durable == nil {
		id, installed := s.installBoardSession(r, replace, session, eng)
		if !installed {
			return "", boardSession{}, errSessionCapacity
		}
		return id, session, nil
	}
	s.installMu.Lock()
	defer s.installMu.Unlock()
	now := s.boardNow()
	if !now.Before(tokenExpires) {
		return "", boardSession{}, errSessionExpired
	}
	rows, err := durable.store.ListBoardSessions(r.Context(), now)
	if err != nil {
		return "", boardSession{}, err
	}
	var actors map[string]bool
	if len(rows) >= sessionLimit {
		actors = eng.RoleHolders()
	}
	remove := make(map[[sha256.Size]byte]bool)
	for _, key := range replace {
		remove[key] = true
	}
	for _, cookie := range r.Cookies() {
		if cookie.Name == s.boardCookieName(false) {
			remove[boardID(cookie.Value)] = true
		}
	}
	slots := make([]sessionSlot, 0, len(rows))
	for _, row := range rows {
		slots = append(slots, sessionSlot{key: row.KeyHash, actor: row.Actor, expires: row.Expires})
	}
	if !admitSession(slots, remove, identity.Actor, actors) {
		return "", boardSession{}, errSessionCapacity
	}
	replace = make([][sha256.Size]byte, 0, len(remove))
	for key := range remove {
		replace = append(replace, key)
	}
	id := newBoardID()
	key := boardID(id)
	limit := now.Add(durable.maxLifetime).UTC()
	refreshable := grant.usable()
	if refreshable {
		session.Expires = limit
	} else if limit.Before(session.Expires) {
		session.Expires = limit
	}
	row := store.BoardSession{KeyHash: key, Actor: identity.Actor, Expires: session.Expires, Generation: 1}
	envelope := sessionEnvelope{Issuer: identity.Issuer, Subject: identity.Subject, Mode: mode, ClientID: s.boardModeClientID(mode),
		TokenExpires: tokenExpires.UTC(), TokenLifetime: int64(tokenExpires.Sub(now) / time.Second)}
	if refreshable {
		envelope.RefreshToken, envelope.TokenEndpoint = grant.token, grant.endpoint
	}
	sealed, err := durable.seal(row, envelope)
	if err != nil {
		return "", boardSession{}, err
	}
	row.Envelope = sealed
	if err := durable.store.InstallBoardSession(r.Context(), row, replace, now); errors.Is(err, store.ErrBoardSessionExpired) {
		return "", boardSession{}, errSessionExpired
	} else if err != nil {
		return "", boardSession{}, err
	}
	return id, session, nil
}
