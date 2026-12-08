package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func BenchmarkBoard(b *testing.B) {
	cfg := flow.DefaultConfig()
	cfg.Limits.Ready = 200
	cfg.Limits.Plan = 200
	cfg.Limits.Execute = 500
	eng, err := flow.NewEngine(b.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		b.Fatal(err)
	}
	items := make([]flow.BacklogItem, 150)
	for index := range items {
		items[index] = flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", index+1), Title: "Export reports", Owner: "pat", PredictedTier: new(1), Slices: []flow.SliceSpec{
			{Title: "API", Repo: "acme/app", Criteria: []string{"Export data"}},
			{Title: "UI", Repo: "acme/app", Criteria: []string{"Display data"}},
			{Title: "Docs", Repo: "acme/app", Criteria: []string{"Document usage"}},
		}}
	}
	if _, err := eng.SyncBacklog(b.Context(), "pat", "", "", items); err != nil {
		b.Fatal(err)
	}
	for index := range items {
		id := fmt.Sprintf("I%d", index+1)
		if _, err := eng.StartPlan(b.Context(), "pat", "", "", id); err != nil {
			b.Fatal(err)
		}
		if _, err := eng.ApprovePlan(b.Context(), "pat", "", id, nil); err != nil {
			b.Fatal(err)
		}
	}
	eng.View(func(state *flow.State) {
		if len(state.Items) < 150 || len(state.Slices) < 400 {
			b.Fatalf("board has %d items and %d slices", len(state.Items), len(state.Slices))
		}
	})
	for _, mode := range []string{"miss", "miss-gzip", "hit-identity", "hit-gzip", "304", "304-gzip"} {
		b.Run(mode, func(b *testing.B) {
			handler := Handler(eng)
			request := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
			gzip := strings.HasSuffix(mode, "-gzip")
			conditional := strings.HasPrefix(mode, "304")
			miss := strings.HasPrefix(mode, "miss")
			if gzip {
				request.Header.Set("Accept-Encoding", "gzip")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Body.Len() == 0 || (gzip && response.Header().Get("Content-Encoding") != "gzip") {
				b.Fatalf("priming response: %d %v", response.Code, response.Header())
			}
			if conditional {
				request.Header.Set("If-None-Match", response.Header().Get("ETag"))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if miss {
					ResetBoardCache(handler)
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if conditional {
					if response.Code != http.StatusNotModified || response.Body.Len() != 0 {
						b.Fatalf("conditional response: %d, %d bytes", response.Code, response.Body.Len())
					}
				} else if response.Code != http.StatusOK || response.Body.Len() == 0 || (gzip && response.Header().Get("Content-Encoding") != "gzip") {
					b.Fatalf("board response: %d %v", response.Code, response.Header())
				}
			}
		})
	}
}
