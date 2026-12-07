package instance

import (
	"github.com/jystringfellow/metronome/internal/validation"
	"strings"
	"testing"
)

func TestCollaboratorsConfig(t *testing.T) {
	for _, test := range []struct {
		body  string
		valid bool
	}{
		{`{"name":"team"}`, true}, {`{"name":"team","collaborators":null}`, true}, {`{"name":"team","collaborators":[]}`, true},
		{`{"name":"team","collaborators":["sam","lee"]}`, true},
		{`{"name":"team","collaborators":["sam","sam"]}`, false},
		{`{"name":"team","collaborators":[" bad "]}`, false},
		{`{"name":"team","collaborators":["instance"]}`, false},
		{`{"name":"team","collaborators":["sam"],"run_as":"sam"}`, false},
		{`{"name":"team","collaborators":["sam"]},{"name":"other","run_as":"sam"}`, false},
		{`{"name":"team","collaborators":["ghp_` + strings.Repeat("x", 36) + `"]}`, false},
	} {
		_, err := ParseWith([]byte(`{"version":1,"actor":"instance","workstreams":[` + test.body + `]}`))
		if (err == nil) != test.valid {
			t.Fatalf("valid %v: %v", test.valid, err)
		}
	}
	for _, body := range []string{`true`, `[false]`, `["sam",3]`, `"sam"`, `["` + "\xff" + `"]`} {
		data := []byte(`{"workstreams":[{"name":"team","COLLABORATORS":` + body + `}]}`)
		_, err := Decode(data)
		if err == nil {
			t.Fatal("accepted malformed collaborators")
		}
		path, msg := DecodeIssue(data, err)
		if path != "workstreams.0.collaborators" || strings.Contains(msg, body) {
			t.Fatal(path, msg)
		}
	}
}

func TestWorkstreamCreationConfig(t *testing.T) {
	for _, value := range []string{"", "anyone", "operators", "unknown", " anyone"} {
		cfg := Config{Version: 1, Actor: "instance", WorkstreamCreation: value}
		issues := &validation.Issues{}
		cfg.Check(nil, issues)
		valid := value == "" || value == "anyone" || value == "operators"
		if (issues.First() == nil) != valid {
			t.Fatal(value, issues.First())
		}
	}
}

func TestCollaboratorsServiceActorConfig(t *testing.T) {
	cfg := Config{Version: 1, Actor: "instance", Commands: []RegisteredCommand{{Actor: "registered"}}, Connectors: []Connector{{Actor: "connector"}}, Workstreams: []Workstream{{Name: "team", Dispatch: []Dispatcher{{Schedule: Schedule{Actor: "dispatcher"}}}}}}
	for _, actor := range []string{"instance", "registered", "connector", "dispatcher"} {
		cfg.Workstreams[0].Collaborators = []string{actor}
		issues := &validation.Issues{}
		cfg.CheckCollaborators(issues)
		if issues.First() == nil || strings.Contains(issues.First().Error(), `"`+actor+`"`) {
			t.Fatal("unsafe or missing collision", issues.First())
		}
	}
}
