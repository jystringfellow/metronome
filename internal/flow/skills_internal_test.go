package flow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/skill"
)

func TestRunClosedTimestampAllStages(t *testing.T) {
	at := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	for _, stage := range []string{"", "execute", "plan", "release"} {
		t.Run(stage, func(t *testing.T) {
			s := NewState()
			s.Items["I1"] = &Item{ID: "I1"}
			s.Slices["I1.1"] = &Slice{ID: "I1.1"}
			s.Runs["R1"] = &Run{ID: "R1", Stage: stage, ItemID: "I1", SliceID: "I1.1"}
			data, _ := json.Marshal(runClosed{RunID: "R1", Reason: CloseReleased})
			if err := s.Apply(Event{ID: "close", Type: EvRunClosed, At: at, Data: data}); err != nil {
				t.Fatal(err)
			}
			if !s.Runs["R1"].ClosedAt.Equal(at) {
				t.Fatal("closure time not recorded")
			}
		})
	}
}

type collectionProbe struct {
	Store
	engine *Engine
	keep   map[string]bool
	err    error
}

func (p *collectionProbe) CollectSkillBlobs(_ context.Context, _ time.Time, keep map[string]bool) error {
	if p.engine.mu.TryLock() {
		p.engine.mu.Unlock()
		panic("GC ran without Engine.mu")
	}
	p.keep = keep
	return p.err
}
func TestSkillCollectionReferencesAndLock(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	s := NewState()
	s.Skills = map[string]SkillPin{"review": {Digest: "registry"}}
	s.Workstreams["default"].Dispatchers = map[string]*StoredDispatcher{"build": {SkillPin: SkillPin{Digest: "dispatcher"}, Pending: &PendingDispatcherUpdate{SkillPin: SkillPin{Digest: "pending-unregistered"}}}}
	for _, tt := range []struct {
		digest string
		closed bool
		at     time.Time
	}{
		{"open", false, now.Add(-1000 * time.Hour)},
		{"closed-recent", true, now.Add(-time.Hour)},
		{"closed-boundary", true, now.Add(-24 * time.Hour)},
		{"closed-old", true, now.Add(-25 * time.Hour)},
		{"legacy-closure", true, time.Time{}},
	} {
		s.Runs[tt.digest] = &Run{Closed: tt.closed, ClosedAt: tt.at, SkillPin: &SkillPin{Digest: tt.digest}}
	}
	e := &Engine{state: s, cfg: Config{SkillRetention: 24 * time.Hour}}
	p := &collectionProbe{engine: e}
	e.store = p
	e.mu.Lock()
	err := e.collectSkillsLocked(context.Background(), now)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{"registry", "dispatcher", "pending-unregistered", "open", "closed-recent", "closed-boundary", "legacy-closure"} {
		if !p.keep[digest] {
			t.Fatal("missing retention reference", digest)
		}
	}
	if p.keep["closed-old"] {
		t.Fatal("expired closure retained")
	}
	p.err = errors.New("collection failed")
	e.mu.Lock()
	err = e.collectSkillsLocked(context.Background(), now)
	e.mu.Unlock()
	if !errors.Is(err, p.err) {
		t.Fatal("collection error lost", err)
	}
}

func TestSkillPinWithoutKindKeepsPreKindEncodingAndBundleHashOnlyPluginDiffers(t *testing.T) {
	legacy := `{"name":"review","repo":"acme/skills","source_url":"https://github.com/acme/skills.git","path":"review","commit":"` + strings.Repeat("a", 40) + `","digest":"sha256:` + strings.Repeat("b", 64) + `","scripts":"none"}`
	var pin SkillPin
	if err := json.Unmarshal([]byte(legacy), &pin); err != nil {
		t.Fatal(err)
	}
	if pin.Kind != "" {
		t.Fatalf("pin written before kinds existed decoded kind %q, want empty", pin.Kind)
	}
	again, err := json.Marshal(pin)
	if err != nil || string(again) != legacy {
		t.Fatalf("pin written before kinds existed must re-encode identically: %s %v", again, err)
	}
	legacyHash := skill.Hash([]byte(`{"stage":"execute","workstream":"default","target":"I1","skill_pin":` + legacy + `}`))
	if got := claimBundleHash("execute", "default", "I1", &pin); got != legacyHash {
		t.Fatalf("skill pin must keep the claim bundle hash written before kinds existed: %s != %s", got, legacyHash)
	}
	plugin := pin
	plugin.Kind = "plugin"
	if claimBundleHash("execute", "default", "I1", &plugin) == legacyHash {
		t.Fatal("plugin pin hashes like a skill pin: only a plugin pin may change the bundle hash")
	}
}
