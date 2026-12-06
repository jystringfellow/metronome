package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPublisherSliceLifecycleQuery(t *testing.T) {
	ctx := t.Context()
	cfg := operatedConfig()
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Loops = policy
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.AddSource(ctx, "operator", "", "default", flow.SourceSpec{Name: "example", Command: "issues", Params: map[string]string{"repo": "acme/app", "project": "acme/3"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.IntakeSource(ctx, "operator", "", "default", "example", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "team", Slices: []flow.SliceSpec{{Title: "Slice", Repo: "acme/app"}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.StartPlan(ctx, "team", "", "default", "I1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.ApprovePlan(ctx, "team", "", "I1", nil)
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService(api.AuthOptions{})
	service.Ready(eng, storage)
	client := api.LocalHTTP(service)
	for _, path := range []string{"/v1/workstreams/default/publishers/example/batch", "/v1/workstreams/default/sources/example/publisher/batch"} {
		for _, query := range []string{"", "?slice_lifecycle=", "?slice_lifecycle=1", "?slice_lifecycle=0", "?slice_lifecycle=true", "?slice_lifecycle=bad"} {
			req, err := http.NewRequestWithContext(ctx, "GET", "http://example.com"+path+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(api.HeaderActor, "team")
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if query != "" && query != "?slice_lifecycle=" && query != "?slice_lifecycle=1" {
				if res.StatusCode != 400 {
					t.Fatalf("%s%s: %d %s", path, query, res.StatusCode, body)
				}
				continue
			}
			var batch flow.PublishBatch
			if res.StatusCode != 200 || json.Unmarshal(body, &batch) != nil {
				t.Fatalf("%s%s: %d %s", path, query, res.StatusCode, body)
			}
			if query != "?slice_lifecycle=1" {
				var wire struct {
					Transitions []map[string]json.RawMessage `json:"transitions"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatal(err)
				}
				for _, record := range wire.Transitions {
					for _, field := range []string{"plan_gen", "slice_created_seq", "slice_title", "slice_after", "slice_after_seq", "slice_cutover", "superseded"} {
						if _, exists := record[field]; exists {
							t.Fatalf("legacy field %s in %s", field, body)
						}
					}
				}
			}
			created := false
			for _, record := range batch.Transitions {
				if record.Transition == flow.TransitionSliceCreated {
					created = true
					if record.PlanGen != 1 || record.SliceCreatedSeq == 0 {
						t.Fatal(record)
					}
				}
			}
			if created != (query == "?slice_lifecycle=1") {
				t.Fatalf("%s%s: %s", path, query, body)
			}
		}
	}
}
