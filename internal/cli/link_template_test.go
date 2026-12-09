package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestDispatcherTemplateReconcilePreservesLifecycle(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "stopped"}[stopped], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				registry, err := (instance.Config{Commands: []instance.RegisteredCommand{{Name: "worker", Kind: "dispatch", Command: []string{"true"}, Actor: "pat"}}}).LoopPolicy(nil)
				if err != nil {
					t.Fatal(err)
				}
				cfg := flow.DefaultConfig()
				cfg.Loops = registry
				cfg.Operators = []string{"pat"}
				engine, err := flow.NewEngine(ctx, cfg, store.NewMemory(), nil)
				if err != nil {
					t.Fatal(err)
				}
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
				added, err := engine.AddDispatcher(ctx, "pat", "", "default", spec)
				if err != nil {
					t.Fatal(err)
				}
				revision := added.Events[0].Seq
				var log bytes.Buffer
				var logMutex sync.Mutex
				output := lockedOutput{mu: &logMutex, w: &log}
				logText := func() string {
					logMutex.Lock()
					defer logMutex.Unlock()
					return log.String()
				}
				local := &app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}, out: output, errOut: output, now: time.Now, wait: waitDelay, random: func() float64 { return 0 }}
				health := supervise.NewHealth(time.Now, nil)
				super := supervise.New(ctx, supervise.Options{Health: health, Out: output, Err: output})
				const name = "stored dispatch default/build"
				defer super.Stop(name)
				rounds := 0
				super.Start(supervise.Loop{Name: name, Revision: revision, Origin: "stored", Every: time.Minute, Round: func(ctx context.Context) error {
					rounds++
					if stopped {
						err := errors.New("failure limit")
						supervise.ReporterFrom(ctx).Stopped(err)
						return err
					}
					<-ctx.Done()
					return ctx.Err()
				}})
				synctest.Wait()
				before := health.Snapshot().Loops[0]
				loops := &storedLoops{app: local, registry: registry, super: super, health: health,
					current: map[string]int64{name: revision}, configs: map[string]int64{name: revision},
					tunings: map[string]*dispatcherTuning{name: newDispatcherTuning(spec)}, restartAfterDrain: map[string]bool{},
				}
				for _, template := range []string{"https://example.com/{task}", ""} {
					if _, err := engine.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}); err != nil {
						t.Fatal(err)
					}
					loops.reconcile(engine)
					synctest.Wait()
					after := health.Snapshot().Loops[0]
					if rounds != 1 || after.Revision != before.Revision || after.State != before.State || after.StoppedAt != before.StoppedAt || strings.Contains(logText(), "replaced") {
						t.Fatalf("template changed lifecycle: before=%+v after=%+v rounds=%d log=%s", before, after, rounds, logText())
					}
				}
				if _, err := engine.SetDispatcher(ctx, "pat", "", "default", "build", flow.DispatcherPatch{Runner: new("other")}); err != nil {
					t.Fatal(err)
				}
				loops.reconcile(engine)
				synctest.Wait()
				if loops.current[name] <= revision || !strings.Contains(logText(), "replaced") {
					t.Fatal("execution change failed to replace loop")
				}
				cancel()
				super.Stop(name)
			})
		})
	}
}

func TestDispatcherLinkTemplateRefusal(t *testing.T) {
	ctx := t.Context()
	registry, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "worker", Kind: "dispatch", Command: []string{"true"}},
	}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := flow.DefaultConfig()
	cfg.Loops, cfg.Operators = registry, []string{"operator"}
	engine, err := flow.NewEngine(ctx, cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := RunWithDeps(ctx, append([]string{"--server", "http://example.com", "--as", "operator"}, args...), &out, &stderr, Deps{
			HTTP: api.LocalHTTP(api.Handler(engine)), Getenv: func(string) string { return "" },
		})
		return code, out.String(), stderr.String()
	}
	if code, out, stderr := run("dispatcher", "add", "default", "build", "--command", "worker", "--runner", "runner", "--link-template", "https://example.com/tasks/{task}"); code != 0 {
		t.Fatalf("valid add: exit %d, %s%s", code, out, stderr)
	}
	definitions := func() string {
		t.Helper()
		var data []byte
		engine.View(func(s *flow.State) { data, err = json.Marshal(s.Workstreams["default"].Dispatchers) })
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	beforeDefinitions := definitions()
	beforeEvents := len(engine.EventsAfter(0, 1000))
	for _, raw := range []string{
		"http://example.com/refused-template", "javascript:refused-template",
		"https://user@example.com/refused-template", "https://example.com/refused-template#",
		"https://{task}.example.com/refused-template", "https://example.com/{unknown}/refused-template",
		"https://example.com/{task/refused-template", "https://example.com/../refused-template",
	} {
		for _, action := range []string{"add", "set"} {
			name, wantCode := "rejected", 2
			if action == "set" {
				name, wantCode = "build", 1
			}
			args := []string{"dispatcher", action, "default", name, "--link-template", raw}
			if action == "add" {
				args = append(args, "--command", "worker", "--runner", "runner")
			}
			code, out, stderr := run(args...)
			if code != wantCode {
				t.Fatalf("%s invalid template: exit %d, want %d", action, code, wantCode)
			}
			if strings.Contains(out, raw) || strings.Contains(stderr, raw) {
				t.Fatalf("%s echoed raw template", action)
			}
			if !strings.Contains(out+stderr, "invalid link template") {
				t.Fatalf("%s failed for an unrelated reason: %s%s", action, out, stderr)
			}
			if definitions() != beforeDefinitions || len(engine.EventsAfter(0, 1000)) != beforeEvents {
				t.Fatalf("%s invalid template changed stored state or events", action)
			}
		}
	}
}
