package instance

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestDispatcherLinkTemplateConfig(t *testing.T) {
	for _, raw := range []string{"", "https://example.com/{task}?run={run}&slice={slice}", "http://localhost:8080/{task}", "http://[::1]/{run}", "http://example.com/private", "https://{task}/", "https://example.com/#", "https://example.com/../private"} {
		encoded, _ := json.Marshal(raw)
		body := []byte(`{"version":1,"actor":"example","workstreams":[{"name":"default","dispatch":[{"name":"build","runner":"runner","command":["true"],"link_template":` + string(encoded) + `}]}]}`)
		cfg, err := ParseWith(body)
		valid := flow.ValidateLinkTemplate(raw) == nil
		if (err == nil) != valid {
			t.Fatalf("parse parity: %v", err)
		}
		if !valid {
			if strings.Contains(err.Error(), raw) {
				t.Fatal("raw template leaked")
			}
			continue
		}
		policy, err := cfg.LoopPolicy(nil)
		if err != nil {
			t.Fatal(err)
		}
		if policy.FileDispatcherLinkTemplate("default", "build") != raw || policy.FileDispatcherLinkTemplate("other", "build") != "" {
			t.Fatal("file template lookup")
		}
		spec := flow.DefaultDispatcherSpec()
		spec.LinkTemplate = raw
		if NewDispatcher(spec, RegisteredCommand{}).LinkTemplate != raw {
			t.Fatal("stored template not copied")
		}
	}
}
