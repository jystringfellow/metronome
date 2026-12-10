package api_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestDispatcherUpdateWaitsOnCancellerWithinBudget(t *testing.T) {
	for _, wired := range []bool{false, true} {
		t.Run(map[bool]string{false: "unwired", true: "wired"}[wired], func(t *testing.T) {
			ctx := t.Context()
			storage := store.NewMemory()
			cfg := flow.DefaultConfig()
			cfg.Loops = managementTestPolicy{}
			cfg.Operators = []string{"owner"}
			eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			svc := api.NewService(api.AuthOptions{})
			var calls atomic.Int32
			var gotSeq atomic.Int64
			if wired {
				svc.SetDispatcherCancelWait(50 * time.Millisecond)
				svc.DispatcherCanceller(func(ctx context.Context, staged flow.DispatcherChange, seq int64) *flow.DispatcherChange {
					calls.Add(1)
					gotSeq.Store(seq)
					<-ctx.Done()
					staged.CancelledRuns = []string{}
					return &staged
				})
			}
			svc.Ready(eng, storage)
			client := api.Client{BaseURL: "http://example.com", Actor: "owner", HTTP: api.LocalHTTP(svc)}
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added, err := eng.AddDispatcher(ctx, "owner", "", "default", spec)
			if err != nil {
				t.Fatal(err)
			}
			hosted := flow.WithDispatcher(ctx, flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq})
			if _, err := eng.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "owner", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.StartPlan(ctx, "owner", "", "default", "I1"); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.ApprovePlan(ctx, "owner", "", "I1", new(1)); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.Claim(hosted, "runner", "", "runner", "default", "I1.1"); err != nil {
				t.Fatal(err)
			}
			const path = "/v1/workstreams/default/dispatchers/build"
			var tuned flow.Result
			if err := client.Post(ctx, path, "", flow.DispatcherPatch{Concurrency: new(2)}, &tuned); err != nil || tuned.Dispatcher.Outcome != "applied_in_place" {
				t.Fatalf("tuned = %+v, %v", tuned.Dispatcher, err)
			}
			started := time.Now()
			var result flow.Result
			if err := client.Post(ctx, path, "", flow.DispatcherPatch{Runner: new("next")}, &result); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Fatalf("handler waited %s", elapsed)
			}
			c := result.Dispatcher
			if c.Outcome != "pending" || !slices.Equal(c.AffectedRuns, []string{"R1"}) || !slices.Equal(c.PendingRuns, []string{"R1"}) || c.CancelledRuns == nil {
				t.Fatalf("change = %+v", c)
			}
			want := int32(0)
			if wired {
				want = 1
				if result.Events[0].Type != flow.EvDispatcherUpdatePending || gotSeq.Load() != result.Events[0].Seq {
					t.Fatalf("canceller seq %d for %+v", gotSeq.Load(), result.Events)
				}
			}
			if calls.Load() != want {
				t.Fatalf("canceller calls = %d, want %d", calls.Load(), want)
			}
		})
	}
}
