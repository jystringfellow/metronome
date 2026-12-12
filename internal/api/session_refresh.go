package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	refreshSaveTimeout = 5 * time.Second
	refreshLeadMin     = 10 * time.Second
	refreshLeadMax     = 2 * time.Minute
	refreshLeadUnknown = 30 * time.Second
	refreshRetryAfter  = 5 * time.Second
)

var (
	errRefreshNoIdentityToken = errors.New("refresh returned no usable token")
	errRefreshIdentity        = errors.New("refreshed token identity does not match the session")
	errRefreshExpired         = errors.New("refreshed token is already expired")
)

type refreshState int

const (
	refreshed refreshState = iota
	refreshEnded
	refreshTransient
	refreshStoreDown
)

type refreshResult struct {
	state   refreshState
	session boardSession
}

// refreshMemo is what this process remembers about a session between refreshes: when a failed refresh may
// next be retried, and a rotated refresh token the provider issued in
// exchange for consumed that could not be saved yet.
type refreshMemo struct {
	retryAfter time.Time
	consumed   string
	rotated    string
	expires    time.Time
}

// refreshTracker owns the cancellable context that every provider refresh runs under, counts the
// refreshes in flight so shutdown can wait for them, and keeps each session's refreshMemo.
type refreshTracker struct {
	group   singleflight.Group
	mu      sync.Mutex
	idle    *sync.Cond
	ctx     context.Context
	cancel  context.CancelFunc
	active  int
	stopped bool
	memos   map[[sha256.Size]byte]refreshMemo
}

func (t *refreshTracker) init() {
	if t.ctx == nil {
		t.ctx, t.cancel = context.WithCancel(context.Background())
		t.idle = sync.NewCond(&t.mu)
		t.memos = map[[sha256.Size]byte]refreshMemo{}
	}
}

func (t *refreshTracker) memo(key [sha256.Size]byte) refreshMemo {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	return t.memos[key]
}

func (t *refreshTracker) update(key [sha256.Size]byte, now time.Time, change func(*refreshMemo)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	for k, m := range t.memos {
		if !now.Before(m.expires) || m.rotated == "" && !now.Before(m.retryAfter) {
			delete(t.memos, k)
		}
	}
	m := t.memos[key]
	change(&m)
	if m.rotated == "" && !now.Before(m.retryAfter) {
		delete(t.memos, key)
		return
	}
	t.memos[key] = m
}

func (t *refreshTracker) forget(key [sha256.Size]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	delete(t.memos, key)
}

func (t *refreshTracker) begin() (context.Context, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	if t.stopped {
		return nil, false
	}
	t.active++
	return t.ctx, true
}

func (t *refreshTracker) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active--
	if t.active == 0 {
		t.idle.Broadcast()
	}
}

// CancelRefreshes aborts every provider refresh that is waiting on the identity provider and refuses to
// start new ones. It is idempotent. A refresh whose tokens have already arrived still persists them.
func (s *Service) CancelRefreshes() {
	t := &s.refreshes
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	t.stopped = true
	t.cancel()
}

// WaitRefreshes blocks until no refresh is in flight.
func (s *Service) WaitRefreshes() {
	t := &s.refreshes
	t.mu.Lock()
	defer t.mu.Unlock()
	t.init()
	for t.active > 0 {
		t.idle.Wait()
	}
}

func refreshLead(lifetimeSeconds int64) time.Duration {
	if lifetimeSeconds <= 0 {
		return refreshLeadUnknown
	}
	return min(max(time.Duration(lifetimeSeconds)*time.Second/5, refreshLeadMin), refreshLeadMax)
}

func refreshDue(row store.BoardSession, envelope sessionEnvelope, now time.Time) bool {
	if envelope.RefreshToken == "" || !envelope.TokenExpires.Before(row.Expires) {
		return false
	}
	return !now.Before(envelope.TokenExpires.Add(-refreshLead(envelope.TokenLifetime)))
}

func contextEnded(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// refreshBoardSession refreshes a session whose token is near expiry. The refresh is shared by every request
// for the session, runs detached from the requests, and never holds a lock. A transient failure serves the
// stored session until its token expires; after that it reports the session as unavailable. For a short
// while after a failed refresh, requests skip the retry instead of waiting on a provider that is likely
// still failing: they are served while the stored token is valid and reported as unavailable once it has
// expired.
func (s *Service) refreshBoardSession(ctx context.Context, durable *durableBoardSessions, key [sha256.Size]byte, row store.BoardSession, envelope sessionEnvelope) (boardSession, sessionLookup) {
	if now := s.boardNow(); now.Before(s.refreshes.memo(key).retryAfter) {
		if now.Before(envelope.TokenExpires) {
			return durableSession(row, envelope), sessionFound
		}
		return boardSession{}, sessionRefreshUnavailable
	}
	flight := s.refreshes.group.DoChan(hex.EncodeToString(key[:]), func() (any, error) {
		return s.refreshFlight(durable, key), nil
	})
	var result refreshResult
	select {
	case outcome := <-flight:
		result = outcome.Val.(refreshResult)
	case <-ctx.Done():
		return boardSession{}, sessionUnavailable
	}
	switch result.state {
	case refreshed:
		return result.session, sessionFound
	case refreshEnded:
		return boardSession{}, sessionMissing
	}
	if !s.boardNow().Before(envelope.TokenExpires) {
		if result.state == refreshStoreDown {
			return boardSession{}, sessionUnavailable
		}
		return boardSession{}, sessionRefreshUnavailable
	}
	return durableSession(row, envelope), sessionFound
}

func (s *Service) refreshFlight(durable *durableBoardSessions, key [sha256.Size]byte) refreshResult {
	refreshCtx, ok := s.refreshes.begin()
	if !ok {
		return refreshResult{state: refreshTransient}
	}
	defer s.refreshes.end()
	saveCtx, cancelSave := context.WithTimeout(context.Background(), refreshSaveTimeout)
	row, found, err := durable.store.GetBoardSession(saveCtx, key)
	cancelSave()
	if err != nil {
		return refreshResult{state: refreshStoreDown}
	}
	now := s.boardNow()
	if !found {
		return refreshResult{state: refreshEnded}
	}
	envelope, opened := durable.open(row)
	if !opened || !now.Before(row.Expires) || !s.boundToConfig(envelope) {
		return s.endRefreshed(durable, key)
	}
	if !refreshDue(row, envelope, now) {
		return refreshResult{state: refreshed, session: durableSession(row, envelope)}
	}
	// A rotated token that arrived but could not be saved replaces the one it consumed, which the provider
	// may no longer accept.
	stored := envelope.RefreshToken
	if memo := s.refreshes.memo(key); memo.rotated != "" && memo.consumed == stored {
		envelope.RefreshToken = memo.rotated
	}
	result := s.refreshProvider(refreshCtx, durable, key, row, envelope, stored)
	switch result.state {
	case refreshTransient, refreshStoreDown:
		s.refreshes.update(key, s.boardNow(), func(m *refreshMemo) {
			m.retryAfter, m.expires = s.boardNow().Add(refreshRetryAfter), row.Expires
		})
	default:
		s.refreshes.forget(key)
	}
	return result
}

// refreshProvider exchanges envelope's refresh token and saves the result over row, whose envelope holds
// the refresh token stored.
func (s *Service) refreshProvider(refreshCtx context.Context, durable *durableBoardSessions, key [sha256.Size]byte, row store.BoardSession, envelope sessionEnvelope, stored string) refreshResult {
	refreshCtx, cancelRefresh := context.WithTimeout(refreshCtx, callbackExchangeTime)
	defer cancelRefresh()
	tokens, err := oidc.Refresh(refreshCtx, envelope.TokenEndpoint, envelope.ClientID, envelope.RefreshToken)
	if err != nil {
		return s.refreshFailed(durable, key, err)
	}
	envelope.RefreshToken = tokens.Refresh
	tokenExpires, err := s.verifyRefreshed(refreshCtx, row, envelope, tokens)
	if err != nil {
		if tokens.Refresh == stored || !oidc.Transient(err) && !contextEnded(err) {
			return s.refreshFailed(durable, key, err)
		}
		// The provider may have consumed the stored token, so its replacement is kept with the stored expiry.
		if result := s.saveRefreshed(durable, key, row, envelope, stored); result.state != refreshed {
			return result
		}
		return refreshResult{state: refreshTransient}
	}
	now := s.boardNow()
	envelope.TokenLifetime = int64(tokenExpires.Sub(now) / time.Second)
	envelope.TokenExpires = tokenExpires
	if row.Expires.Before(tokenExpires) {
		envelope.TokenExpires = row.Expires
	}
	envelope.TokenExpires = envelope.TokenExpires.UTC()
	return s.saveRefreshed(durable, key, row, envelope, stored)
}

// saveRefreshed stores envelope over row, whose envelope holds the refresh token stored. When the store
// cannot take it, a rotated refresh token is kept in memory so the next refresh presents it instead of the
// consumed one.
func (s *Service) saveRefreshed(durable *durableBoardSessions, key [sha256.Size]byte, row store.BoardSession, envelope sessionEnvelope, stored string) refreshResult {
	next := row
	next.Generation = row.Generation + 1
	sealed, err := durable.seal(next, envelope)
	if err == nil {
		next.Envelope = sealed
		saveCtx, cancelSave := context.WithTimeout(context.Background(), refreshSaveTimeout)
		defer cancelSave()
		var applied bool
		if applied, err = durable.store.UpdateBoardSession(saveCtx, next, row.Generation); err == nil {
			if !applied {
				return refreshResult{state: refreshEnded}
			}
			return refreshResult{state: refreshed, session: durableSession(row, envelope)}
		}
	}
	if envelope.RefreshToken != stored {
		s.refreshes.update(key, s.boardNow(), func(m *refreshMemo) {
			m.consumed, m.rotated, m.expires = stored, envelope.RefreshToken, row.Expires
		})
	}
	return refreshResult{state: refreshStoreDown}
}

func (s *Service) refreshFailed(durable *durableBoardSessions, key [sha256.Size]byte, err error) refreshResult {
	if oidc.Transient(err) || contextEnded(err) {
		return refreshResult{state: refreshTransient}
	}
	return s.endRefreshed(durable, key)
}

func (s *Service) endRefreshed(durable *durableBoardSessions, key [sha256.Size]byte) refreshResult {
	saveCtx, cancel := context.WithTimeout(context.Background(), refreshSaveTimeout)
	defer cancel()
	if durable.store.DeleteBoardSession(saveCtx, key) != nil {
		return refreshResult{state: refreshStoreDown}
	}
	return refreshResult{state: refreshEnded}
}

// verifyRefreshed checks the tokens a refresh returned against the identity the session was signed in with,
// and returns the expiry of the token the session's cli_token selects.
func (s *Service) verifyRefreshed(ctx context.Context, row store.BoardSession, envelope sessionEnvelope, tokens oidc.Tokens) (time.Time, error) {
	var identity oidc.Identity
	var expires time.Time
	var err error
	if s.auth.Config.CLIToken == "id_token" {
		if tokens.ID == "" {
			return time.Time{}, errRefreshNoIdentityToken
		}
		if envelope.Mode == "redirect" {
			verifier := s.auth.BoardIDVerifier
			if verifier == nil {
				return time.Time{}, errRefreshNoIdentityToken
			}
			var claims oidc.Claims
			if claims, err = verifier.VerifyRefreshed(ctx, tokens.ID, envelope.Subject, tokens.Access); err == nil {
				identity, err = verifier.Mapping.Identity(claims)
			}
		} else {
			identity, err = s.auth.Authenticator.Authenticate(ctx, tokens.ID)
		}
		expires = oidc.Expiry(tokens.ID)
	} else {
		if tokens.Access == "" {
			return time.Time{}, errRefreshNoIdentityToken
		}
		identity, err = s.auth.Authenticator.Authenticate(ctx, tokens.Access)
		expires = oidc.Expiry(tokens.Access)
	}
	if err != nil {
		return time.Time{}, err
	}
	if identity.Issuer != envelope.Issuer || identity.Subject != envelope.Subject || identity.Actor != row.Actor {
		return time.Time{}, errRefreshIdentity
	}
	if expires.IsZero() || !s.boardNow().Before(expires) {
		return time.Time{}, errRefreshExpired
	}
	return expires.UTC(), nil
}
