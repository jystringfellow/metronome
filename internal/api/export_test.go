package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

func testBoardCache(handler http.Handler) *boardCache {
	if service, ok := handler.(*Service); ok {
		return service.ready.Load().handler.(*routeMux).boardCache
	}
	return handler.(*routeMux).boardCache
}

func BoardCacheCounts(handler http.Handler) (uint64, uint64) {
	cache := testBoardCache(handler)
	return cache.builds.Load(), cache.serializations.Load()
}

func ResetBoardCache(handler http.Handler) {
	cache := testBoardCache(handler)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries = make(map[boardQueryKey]*boardFlight)
	cache.completed = nil
}

func PendingBoardFlows(s *Service) []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var done []bool
	for _, pending := range s.pending {
		done = append(done, pending.done)
	}
	return done
}

func FillBoardSessions(s *Service, unrelated string, identity oidc.Identity, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[[32]byte]boardSession)
	}
	s.sessions[boardID(unrelated)] = boardSession{Identity: identity, Expires: expiry}
	for len(s.sessions) < sessionLimit {
		s.sessions[boardID(newBoardID())] = boardSession{Identity: identity, Expires: expiry.Add(time.Minute)}
	}
}

func FillDurableBoardSessions(s *Service, unrelated string, identity oidc.Identity, expiry time.Time, filler func(int) string) error {
	durable := s.durableSessions()
	ctx, now := context.Background(), s.boardNow()
	mode := s.auth.Config.BoardSignIn
	row := store.BoardSession{KeyHash: boardID(unrelated), Actor: identity.Actor, Expires: expiry.UTC(), Generation: 1}
	sealed, err := durable.seal(row, sessionEnvelope{Issuer: identity.Issuer, Subject: identity.Subject, Mode: mode, ClientID: s.boardModeClientID(mode), TokenExpires: row.Expires})
	if err != nil {
		return err
	}
	row.Envelope = sealed
	if err := durable.store.InstallBoardSession(ctx, row, nil, now); err != nil {
		return err
	}
	for i := 1; i < sessionLimit; i++ {
		fill := store.BoardSession{KeyHash: boardID(newBoardID()), Actor: filler(i), Expires: expiry.Add(time.Minute).UTC(), Envelope: []byte{0}}
		if err := durable.store.InstallBoardSession(ctx, fill, nil, now); err != nil {
			return err
		}
	}
	rows, err := durable.store.ListBoardSessions(ctx, now)
	if err != nil {
		return err
	}
	if len(rows) != sessionLimit {
		return fmt.Errorf("filled %d durable sessions", len(rows))
	}
	return nil
}

func OpenBoardSessionEnvelope(s *Service, row store.BoardSession) (map[string]any, bool) {
	envelope, ok := s.durableSessions().open(row)
	if !ok {
		return nil, false
	}
	data, err := json.Marshal(envelope)
	if err != nil {
		return nil, false
	}
	var fields map[string]any
	return fields, json.Unmarshal(data, &fields) == nil
}

func StoredBoardSessionFields(s *Service) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, session := range s.sessions {
		var names []string
		for _, field := range reflect.VisibleFields(reflect.TypeOf(session)) {
			if !field.Anonymous {
				names = append(names, field.Name)
			}
		}
		return names
	}
	return nil
}

func RoutePatterns(eng *flow.Engine, assets *brand.Assets) []string {
	return slices.Clone(handler(eng, nil, assets, nil, newReviewReadStore(), nil).(*routeMux).patterns)
}

func (s *Service) SetHeldBodyLimit(limit int) { s.heldLimit = limit }

func (s *Service) SetBodyReadTimeout(timeout time.Duration) { s.bodyTimeout = timeout }
