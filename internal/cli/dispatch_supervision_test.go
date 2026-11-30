package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestIntakeSummary(t *testing.T) {
	for _, tt := range []struct {
		types []string
		want  string
	}{
		{nil, "found nothing new"},
		{[]string{flow.EvItemAdded}, "added 1 item"},
		{[]string{flow.EvItemRestored, flow.EvItemUpdated, flow.EvItemUnlisted, flow.EvItemAdded, flow.EvItemAdded}, "added 2 items, updated 1, unlisted 1, restored 1"},
		{[]string{flow.EvItemShelved}, "shelved 1"},
	} {
		var result flow.Result
		for _, typ := range tt.types {
			result.Events = append(result.Events, flow.Event{Type: typ})
		}
		if got := intakeSummary(result); got != tt.want {
			t.Errorf("%v: got %q; want %q", tt.types, got, tt.want)
		}
	}
}

func TestDispatchSupervisionStopsUntilShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		local := app{client: &api.Client{BaseURL: "http://example.com", HTTP: api.LocalHTTP(api.Handler(engine))}, out: &log, errOut: &log, now: time.Now, wait: waitDelay, random: func() float64 { return 0 }}
		dispatcher := instance.DefaultDispatcher()
		dispatcher.Name, dispatcher.Runner, dispatcher.Actor, dispatcher.Stage = "plans", "planner", "pat", "plan"
		dispatcher.Command = []string{filepath.Join(t.TempDir(), "missing")}
		dispatcher.MaxFailures = 1
		loops := local.instanceLoops(instance.Config{Workstreams: []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{dispatcher}}}})
		health := supervise.NewHealth(time.Now, nil)
		done := make(chan struct{})
		go func() {
			supervise.Run(ctx, loops, supervise.Options{Health: health, Out: &log, Err: &log})
			close(done)
		}()
		synctest.Wait()
		if !strings.Contains(log.String(), "stopped dispatching for runner planner") {
			t.Fatal(log.String())
		}
		if got := health.Snapshot().Loops[0]; got.State != "stopped" || got.Running || got.Failures != 1 ||
			!strings.Contains(got.LastError, "after 1 consecutive failed runs") {
			t.Fatal(got)
		}
		select {
		case <-done:
			t.Fatal("supervisor would restart the stopped dispatcher")
		default:
		}
		cancel()
		<-done
	})
}
