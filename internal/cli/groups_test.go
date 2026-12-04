package cli

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestInstanceConfigWorkstreamGroups(t *testing.T) {
	ctx := t.Context()
	cfg, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":[
		{"name":"billing","groups":["Platform","pat"]},
		{"name":"search","groups":[]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workstreams[0].Groups == nil || !reflect.DeepEqual(*cfg.Workstreams[0].Groups, []string{"Platform", "pat"}) {
		t.Fatalf("unexpected groups: %+v", cfg.Workstreams[0].Groups)
	}
	if cfg.Workstreams[1].Groups == nil || len(*cfg.Workstreams[1].Groups) != 0 {
		t.Fatalf("expected empty groups slice: %+v", cfg.Workstreams[1].Groups)
	}
	if _, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"billing","groups":["bad/group"]}]}`)); err == nil {
		t.Fatal("expected invalid group error")
	}

	engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(c instance.Config) string {
		t.Helper()
		var out bytes.Buffer
		service := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}, out: &out}
		if err := service.applyInstance(ctx, c); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	out := apply(cfg)
	if !strings.Contains(out, "config: workstream billing groups set") {
		t.Fatalf("expected groups set output:\n%s", out)
	}
	engine.View(func(st *flow.State) {
		if !reflect.DeepEqual(st.Workstreams["billing"].Groups, []string{"pat", "platform"}) {
			t.Fatalf("unexpected applied groups: %v", st.Workstreams["billing"].Groups)
		}
	})

	omitCfg, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"billing"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out = apply(omitCfg)
	if !strings.Contains(out, "config: workstream billing unchanged") {
		t.Fatalf("expected unchanged when groups omitted:\n%s", out)
	}

	clearCfg, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"billing","groups":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out = apply(clearCfg)
	if !strings.Contains(out, "config: workstream billing groups set") {
		t.Fatalf("expected groups cleared output:\n%s", out)
	}
	engine.View(func(st *flow.State) {
		if len(st.Workstreams["billing"].Groups) != 0 {
			t.Fatalf("expected cleared groups: %v", st.Workstreams["billing"].Groups)
		}
	})
}
