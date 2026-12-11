package api

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

func sessionStorageEngine(t *testing.T) (*flow.Engine, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	cfg := flow.DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(eng.CreateWorkstream(t.Context(), "owner", "", "team", flow.PartialLimits{}))
	must(eng.AddCollaborator(t.Context(), "owner", "", "team", "collaborator"))
	return eng, now
}

func TestBoardSessionActorCapConcurrent(t *testing.T) {
	eng, now := sessionStorageEngine(t)
	s := NewService(AuthOptions{Now: func() time.Time { return now }})
	req := httptest.NewRequest("POST", "/v1/session/poll", nil)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			session := boardSession{Identity: oidc.Identity{Actor: "reader", Subject: fmt.Sprint(i)}, Expires: now.Add(time.Hour + time.Duration(i)*time.Minute)}
			if _, ok := s.installBoardSession(req, nil, session, eng); !ok {
				t.Error("actor replacement refused")
			}
		}(i)
	}
	wg.Wait()
	if len(s.sessions) != sessionsPerActor {
		t.Fatalf("session count: %d", len(s.sessions))
	}
	var oldest [32]byte
	var expires time.Time
	for key, session := range s.sessions {
		if expires.IsZero() || session.Expires.Before(expires) {
			oldest, expires = key, session.Expires
		}
	}
	_, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(3 * time.Hour)}, eng)
	if !ok || len(s.sessions) != sessionsPerActor {
		t.Fatal("cap changed")
	}
	if _, exists := s.sessions[oldest]; exists {
		t.Fatal("earliest session retained")
	}
}

func TestBoardSessionCapacityProtectsRoles(t *testing.T) {
	for _, actor := range []string{"operator", "owner", "collaborator"} {
		t.Run(actor, func(t *testing.T) {
			eng, now := sessionStorageEngine(t)
			s := NewService(AuthOptions{Now: func() time.Time { return now }})
			req := httptest.NewRequest("POST", "/v1/session/poll", nil)
			for i := 0; i < sessionLimit; i++ {
				if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: fmt.Sprintf("reader-%d", i)}, Expires: now.Add(time.Hour)}, eng); !ok {
					t.Fatal("unroled capacity refused early")
				}
			}
			id, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: actor}, Expires: now.Add(time.Minute)}, eng)
			if !ok || len(s.sessions) != sessionLimit {
				t.Fatal("role holder locked out")
			}
			for i := 0; i < 8; i++ {
				_, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: fmt.Sprintf("new-reader-%d", i)}, Expires: now.Add(time.Hour)}, eng)
				if !ok {
					t.Fatal("unroled replacement refused")
				}
			}
			if _, exists := s.sessions[boardID(id)]; !exists {
				t.Fatal("role-holder session evicted before unroled")
			}
		})
	}
}

func TestBoardSessionAllRoleCapacityAndReplacement(t *testing.T) {
	eng, now := sessionStorageEngine(t)
	s := NewService(AuthOptions{Now: func() time.Time { return now }})
	s.sessions = make(map[[32]byte]boardSession)
	for i := 0; i < sessionLimit; i++ {
		s.sessions[boardID(fmt.Sprint(i))] = boardSession{Identity: oidc.Identity{Actor: "operator"}, Expires: now.Add(time.Hour)}
	}
	prior := boardID("0")
	req := httptest.NewRequest("POST", "/v1/session/poll", nil)
	if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}, eng); ok {
		t.Fatal("unroled arrival evicted a role holder")
	}
	if len(s.sessions) != sessionLimit {
		t.Fatal("refusal removed sessions")
	}
	if _, exists := s.sessions[prior]; !exists {
		t.Fatal("refusal removed prior session")
	}
	if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "owner"}, Expires: now.Add(time.Hour)}, eng); !ok {
		t.Fatal("role holder refused")
	}
	for key := range s.sessions {
		prior = key
		break
	}
	s.sessions[prior] = boardSession{Identity: oidc.Identity{Actor: "operator"}, Expires: now}
	id, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}, eng)
	if !ok {
		t.Fatal("expired slot not reclaimed")
	}
	req.AddCookie(&http.Cookie{Name: s.boardCookieName(false), Value: id})
	other, ok := s.installBoardSession(req, [][32]byte{prior}, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}, eng)
	if !ok || other == id {
		t.Fatal("replacement refused")
	}
	if _, exists := s.sessions[boardID(id)]; exists {
		t.Fatal("completing cookie retained")
	}
}

func TestBoardSessionUnroledReplacementCannotUseReservedCapacity(t *testing.T) {
	for _, actor := range []string{"operator", "owner", "collaborator"} {
		for _, replacement := range []string{"cookie", "redirect", "both"} {
			t.Run(actor+"/"+replacement, func(t *testing.T) {
				eng, now := sessionStorageEngine(t)
				s := NewService(AuthOptions{Now: func() time.Time { return now }})
				s.sessions = make(map[[32]byte]boardSession)
				for i := 0; i < sessionLimit; i++ {
					s.sessions[boardID(fmt.Sprint(i))] = boardSession{Identity: oidc.Identity{Actor: "operator"}, Expires: now.Add(time.Hour)}
				}
				prior := boardID("0")
				s.sessions[prior] = boardSession{Identity: oidc.Identity{Actor: actor}, Expires: now.Add(time.Hour)}
				before := maps.Clone(s.sessions)
				req := httptest.NewRequest("POST", "/v1/session/poll", nil)
				var replace [][32]byte
				if replacement != "redirect" {
					req.AddCookie(&http.Cookie{Name: s.boardCookieName(false), Value: "0"})
				}
				if replacement != "cookie" {
					replace = append(replace, prior)
				}
				incoming := boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}
				if id, ok := s.installBoardSession(req, replace, incoming, eng); ok || id != "" {
					t.Fatal("unroled replacement admitted at full role-holder capacity")
				}
				if !maps.Equal(before, s.sessions) {
					t.Fatal("refused replacement changed live sessions")
				}
				s.sessions[prior] = boardSession{Identity: oidc.Identity{Actor: actor}, Expires: now}
				id, ok := s.installBoardSession(req, replace, incoming, eng)
				if !ok || id == "" || len(s.sessions) != sessionLimit {
					t.Fatal("expired replacement slot was not reclaimed")
				}
				if _, exists := s.sessions[prior]; exists {
					t.Fatal("successful replacement retained the old session")
				}
			})
		}
	}
}

func TestBoardSessionRevokedCollaboratorEviction(t *testing.T) {
	for _, change := range []string{"revoked", "archived", "collision"} {
		t.Run(change, func(t *testing.T) {
			eng, now := sessionStorageEngine(t)
			switch change {
			case "revoked":
				if _, err := eng.RemoveCollaborator(t.Context(), "owner", "", "team", "collaborator"); err != nil {
					t.Fatal(err)
				}
			case "archived":
				if _, err := eng.ArchiveWorkstream(t.Context(), "operator", "", "team"); err != nil {
					t.Fatal(err)
				}
			case "collision":
				if _, err := eng.SetRunAs(t.Context(), "owner", "", "team", "collaborator"); err != nil {
					t.Fatal(err)
				}
			}
			if eng.HasAnyRole("collaborator") || eng.RoleHolders()["collaborator"] {
				t.Fatal("inactive collaborator protected")
			}
			s := NewService(AuthOptions{Now: func() time.Time { return now }})
			s.sessions = make(map[[32]byte]boardSession)
			for i := 0; i < sessionLimit; i++ {
				s.sessions[boardID(fmt.Sprint(i))] = boardSession{Identity: oidc.Identity{Actor: "operator"}, Expires: now.Add(time.Minute)}
			}
			victim := boardID("0")
			s.sessions[victim] = boardSession{Identity: oidc.Identity{Actor: "collaborator"}, Expires: now.Add(time.Hour)}
			if _, ok := s.installBoardSession(httptest.NewRequest("POST", "/", nil), nil, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}, eng); !ok {
				t.Fatal("inactive collaborator not evictable")
			}
			if _, exists := s.sessions[victim]; exists {
				t.Fatal("role holder evicted before inactive collaborator")
			}
		})
	}
}

func TestBoardSessionFlatCollaboratorProjectionCost(t *testing.T) {
	var checks atomic.Int64
	cfg := flow.DefaultConfig()
	cfg.SignIn = true
	cfg.Operators = []string{"operator"}
	cfg.SafeIdentity = func(string) bool { checks.Add(1); return true }
	now := time.Now().UTC()
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	collaborators := make([]string, sessionLimit)
	for i := range collaborators {
		collaborators[i] = fmt.Sprintf("person-%d", i)
	}
	if _, err := eng.SeedCollaborators(t.Context(), "operator", map[string][]string{"default": collaborators}); err != nil {
		t.Fatal(err)
	}
	s := NewService(AuthOptions{Now: func() time.Time { return now }})
	s.sessions = make(map[[32]byte]boardSession)
	for _, actor := range collaborators {
		s.sessions[boardID(actor)] = boardSession{Identity: oidc.Identity{Actor: actor}, Expires: now.Add(time.Hour)}
	}
	checks.Store(0)
	req := httptest.NewRequest("POST", "/v1/session/poll", nil)
	if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "reader"}, Expires: now.Add(time.Hour)}, eng); ok {
		t.Fatal("unroled arrival evicted an active collaborator")
	}
	if got := checks.Load(); got > sessionLimit {
		t.Fatalf("one completion checked collaborator eligibility %d times; want at most %d", got, sessionLimit)
	}
	if len(s.sessions) != sessionLimit {
		t.Fatal("capacity refusal removed sessions")
	}
}

func TestBoardSessionGlobalCapTieBreak(t *testing.T) {
	lowest := func(s *Service, match func(boardSession) bool) [32]byte {
		var key [32]byte
		found := false
		for current, session := range s.sessions {
			if match(session) && (!found || bytes.Compare(current[:], key[:]) < 0) {
				key, found = current, true
			}
		}
		return key
	}
	for _, tc := range []struct {
		name, arrival string
		fill          func(i int) string
		evicted       func(boardSession) bool
	}{
		{"oldest", "owner", func(int) string { return "collaborator" }, func(boardSession) bool { return true }},
		{"unroled", "reader", func(i int) string {
			if i%2 == 0 {
				return "collaborator"
			}
			return fmt.Sprintf("reader-%d", i)
		}, func(session boardSession) bool { return session.Actor != "collaborator" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, now := sessionStorageEngine(t)
			req := httptest.NewRequest("POST", "/v1/session/poll", nil)
			for range 4 {
				s := NewService(AuthOptions{Now: func() time.Time { return now }})
				s.sessions = make(map[[32]byte]boardSession)
				for i := 0; i < sessionLimit; i++ {
					s.sessions[boardID(fmt.Sprint(i))] = boardSession{Identity: oidc.Identity{Actor: tc.fill(i)}, Expires: now.Add(time.Hour)}
				}
				overall := lowest(s, func(boardSession) bool { return true })
				want := lowest(s, tc.evicted)
				if tc.name == "unroled" && s.sessions[overall].Actor != "collaborator" {
					s.sessions[overall] = boardSession{Identity: oidc.Identity{Actor: "collaborator"}, Expires: now.Add(time.Hour)}
					want = lowest(s, tc.evicted)
				}
				before := maps.Clone(s.sessions)
				if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: tc.arrival}, Expires: now.Add(time.Hour)}, eng); !ok {
					t.Fatal("arrival refused")
				}
				for key := range before {
					if _, kept := s.sessions[key]; !kept && key != want {
						t.Fatalf("evicted %x, want lowest key hash %x", key, want)
					}
				}
				if _, kept := s.sessions[want]; kept {
					t.Fatal("lowest key hash survived the global cap")
				}
			}
		})
	}
}

func TestBoardSessionGlobalCapTieBreaksByLowestKeyHash(t *testing.T) {
	eng, now := sessionStorageEngine(t)
	for _, filler := range []string{"reader", "operator"} {
		t.Run(filler, func(t *testing.T) {
			s := NewService(AuthOptions{Now: func() time.Time { return now }})
			s.sessions = make(map[[32]byte]boardSession)
			for i := 0; i < sessionLimit; i++ {
				actor := filler
				if filler == "reader" {
					actor = fmt.Sprintf("reader-%d", i)
				}
				s.sessions[boardID(fmt.Sprint(i))] = boardSession{Identity: oidc.Identity{Actor: actor}, Expires: now.Add(time.Hour)}
			}
			var lowest [32]byte
			first := true
			for key := range s.sessions {
				if first || bytes.Compare(key[:], lowest[:]) < 0 {
					lowest, first = key, false
				}
			}
			before := maps.Clone(s.sessions)
			req := httptest.NewRequest("POST", "/v1/session/poll", nil)
			if _, ok := s.installBoardSession(req, nil, boardSession{Identity: oidc.Identity{Actor: "owner"}, Expires: now.Add(time.Hour)}, eng); !ok {
				t.Fatal("role holder refused")
			}
			if _, exists := s.sessions[lowest]; exists {
				t.Fatal("equal-expiry global cap kept the lowest key hash")
			}
			for key := range before {
				if _, kept := s.sessions[key]; !kept && key != lowest {
					t.Fatalf("global cap evicted %x besides the lowest key hash %x", key, lowest)
				}
			}
			if len(s.sessions) != sessionLimit {
				t.Fatalf("session count %d", len(s.sessions))
			}
		})
	}
}
