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
)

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
		done := make(chan error, 1)
		go func() { done <- loops[0].Round(ctx) }()
		synctest.Wait()
		if !strings.Contains(log.String(), "stopped dispatching for runner planner") {
			t.Fatal(log.String())
		}
		select {
		case <-done:
			t.Fatal("supervisor would restart the stopped dispatcher")
		default:
		}
		cancel()
		if err := <-done; err == nil || err.Error() != context.Canceled.Error() {
			t.Fatal(err)
		}
	})
}
