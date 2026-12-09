package api

import (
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
	for filler := 0; len(s.sessions) < sessionLimit; filler++ {
		filled := oidc.Identity{Actor: fmt.Sprintf("filler-%d", filler), Issuer: identity.Issuer, Subject: fmt.Sprintf("filler-%d-sub", filler)}
		s.sessions[boardID(newBoardID())] = boardSession{Identity: filled, Expires: expiry.Add(time.Minute)}
	}
}

// OpenBoardSessionEnvelope opens a stored row with the service's durable session key.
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
