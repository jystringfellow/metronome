package github

import (
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPollReviewUsesInheritedTrustedBots(t *testing.T) {
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	bots, empty := []string{"example-bot"}, []string{}
	config.WorkstreamDefaults.Review.TrustedBots = &bots
	eng, err := flow.NewEngine(t.Context(), config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "own", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SetReviewSettings(t.Context(), "pat", "", "own", flow.PartialReviewSettings{TrustedBots: &empty}); err != nil {
		t.Fatal(err)
	}
	check := func(engine *flow.Engine, inherited bool) {
		t.Helper()
		server := httptest.NewServer(api.Handler(engine))
		defer server.Close()
		client := api.Client{BaseURL: server.URL, HTTP: server.Client(), Actor: "pat"}
		var board api.Board
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		var result PollResult
		result.reviewSettings(board)
		comment := Comment{ID: "example", Author: Author{Login: "example-bot[bot]", Bot: true}}
		for name, want := range map[string]bool{"default": inherited, "own": false} {
			got, err := Counted(comment, result.settings[name], flow.Slice{}, &Activity{}, nil)
			if err != nil || got != want {
				t.Fatal(name, got, want, err)
			}
		}
	}
	check(eng, true)
	config.WorkstreamDefaults.Review.TrustedBots = nil
	eng, err = flow.NewEngine(t.Context(), config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(eng, false)
}
