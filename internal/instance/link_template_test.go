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

func TestDispatcherLinkTemplateInvalidUTF8Config(t *testing.T) {
	for _, value := range []string{"https://example.com/private-marker/\xff/{task}", "https://example.com/{task}?value=private-marker\xc3"} {
		body := []byte(`{"version":1,"actor":"example","workstreams":[{"name":"team"},{"name":"default","dispatch":[{"name":"first","runner":"runner","command":["true"]},{"name":"build","runner":"runner","command":["true"],"link_template":"` + value + `"}]}]}`)
		_, err := ParseWith(body)
		if err == nil {
			t.Fatal("accepted invalid UTF-8 link template")
		}
		path, message := DecodeIssue(body, err)
		if path != "workstreams.1.dispatch.1.link_template" || !strings.Contains(message, "UTF-8") || strings.Contains(err.Error()+message, "private-marker") {
			t.Fatalf("unsafe or imprecise diagnostic: %s: %s (%v)", path, message, err)
		}
	}
	body := []byte(`{"version":1,"actor":"example","workstreams":[{"name":"default","dispatch":[{"name":"build","runner":"runner","command":["true"],"link_template":"https://example.com/�/{task}"}]}]}`)
	if _, err := ParseWith(body); err != nil {
		t.Fatalf("valid UTF-8 replacement character rejected: %v", err)
	}
}
