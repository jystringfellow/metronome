package api

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

type deniedSkillStore struct {
	*store.Memory
	reads int
}

func (s *deniedSkillStore) VerifiedSkillArchive(context.Context, string) ([]byte, error) {
	s.reads++
	return nil, errors.New("private archive")
}
func TestSkillArchiveRefusesBoardSessionBeforeStorage(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	storage := &deniedSkillStore{Memory: store.NewMemory()}
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := server{eng: eng, authEnabled: true}
	ctx := context.WithValue(flow.WithAuth(t.Context(), "https://example.com", "operator"), boardSessionKey{}, boardSession{})
	req := httptest.NewRequest("GET", "/v1/runs/R1/skill", nil).WithContext(ctx)
	req.SetPathValue("id", "R1")
	req.Header.Set(HeaderActor, "operator")
	res := httptest.NewRecorder()
	s.runSkill(res, req)
	if res.Code != 403 || storage.reads != 0 {
		t.Fatal("board cookie exposed archive", res.Code, storage.reads)
	}
}
