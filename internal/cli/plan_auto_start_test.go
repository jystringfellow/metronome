package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestWorkstreamSetPlanAutoStart(t *testing.T) {
	ctx := t.Context()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	engine, err := flow.NewEngine(ctx, config, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	service := app{client: &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(engine))}, out: &output}
	list := func(want bool) {
		t.Helper()
		output.Reset()
		if err := service.workstream(ctx, []string{"list", "--json"}); err != nil {
			t.Fatal(err)
		}
		var views []flow.WorkstreamView
		if err := json.Unmarshal(output.Bytes(), &views); err != nil || len(views) != 1 || views[0].PlanAutoStart != want {
			t.Fatal(output.String(), err)
		}
		if !strings.Contains(output.String(), `"plan_auto_start"`) {
			t.Fatal(output.String())
		}
		output.Reset()
		if err := service.workstream(ctx, []string{"list"}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(output.String(), "default plan auto-start: on\n"); got != want {
			t.Fatal(output.String())
		}
	}
	list(false)
	for _, args := range [][]string{
		{"set", "default", "--plan-auto-start", "yes"},
		{"set", "default", "--plan-auto-start", "on", "--plan", "2"},
	} {
		var usage usageError
		if err := service.workstream(ctx, args); !errors.As(err, &usage) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	list(false)
	service.client.Actor = "sam"
	if err := service.workstream(ctx, []string{"set", "default", "--plan-auto-start", "on"}); err == nil {
		t.Fatal("a person without a workstream role changed the setting")
	}
	service.client.Actor = "operator"
	if err := service.workstream(ctx, []string{"set", "default", "--plan-auto-start", "on"}); err != nil {
		t.Fatal(err)
	}
	list(true)
	if err := service.workstream(ctx, []string{"set", "default", "--plan-auto-start", "off"}); err != nil {
		t.Fatal(err)
	}
	list(false)
}
