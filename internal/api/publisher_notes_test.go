package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestStoredPublisherListShowsLoopNotes(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "chat", Kind: "publish", Command: []string{"true"}, GitHubOwner: "repo"},
		{Name: "other", Kind: "publish", Command: []string{"true"}, GitHubOwner: "acme"},
	}}).LoopPolicy(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	config.Loops = registry
	eng, err := flow.NewEngine(ctx, config, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []flow.PublisherSpec{
		{SourceSpec: flow.SourceSpec{Name: "chat", Command: "chat", Every: "1m"}, Batch: 10, GitHubOwner: "repo"},
		{SourceSpec: flow.SourceSpec{Name: "other", Command: "other", Every: "1m"}, Batch: 10},
	} {
		if _, err := eng.AddPublisher(ctx, "operator", "", "default", spec); err != nil {
			t.Fatal(err)
		}
	}
	const note = "owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)"
	health := supervise.NewHealth(nil, nil)
	supervise.Run(ctx, []supervise.Loop{{
		Name: api.StoredPublisherLoopName("default", "chat"), Kind: "publish", Origin: "stored", Workstream: "default", Target: "chat", Every: time.Hour,
		Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).SetNotes([]string{note})
			return errors.New(note)
		},
	}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return errors.New("stop") }})
	service := api.NewService()
	service.Health(health)
	service.Ready(eng, storage)
	req := httptest.NewRequest(http.MethodGet, "/v1/workstreams/default/publishers", nil)
	req.Header.Set("X-Metronome-Actor", "operator")
	res := httptest.NewRecorder()
	service.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatal(res.Code, res.Body)
	}
	var views []api.PublisherView
	if err := json.Unmarshal(res.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].Name != "chat" || views[0].GitHubOwner != "repo" || !reflect.DeepEqual(views[0].Notes, []string{note}) || views[1].Notes != nil {
		t.Fatalf("views = %+v", views)
	}
}
