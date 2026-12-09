package instance

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestADOConnectorSliceTypes(t *testing.T) {
	const profile = `{"name":"boards","kind":"ado","org":"https://dev.azure.com/example","instance":"team","assignee":"team@example.com","projects":["Team"]`
	for _, test := range []struct {
		value string
		valid bool
	}{
		{`[]`, true}, {`null`, true}, {`["Product Backlog Item","Task","Feature"]`, true},
		{`[""]`, false}, {`[" Task"]`, false}, {`["Task "]`, false}, {`["a\nb"]`, false}, {`["Task","TASK"]`, false}, {`["Taſk","Task"]`, false}, {`["claimed"]`, false}, {`["aſked"]`, false}, {`["Feature:Task"]`, false}, {`["Feature=Task"]`, false}, {`["-Task"]`, false}, {`["example-secret"]`, false},
		{`["` + strings.Repeat("a", 257) + `"]`, false}, {`"Task"`, false},
	} {
		var connector Connector
		err := json.Unmarshal([]byte(profile+`,"slice_types":`+test.value+`}`), &connector)
		if err == nil {
			var policy *LoopRegistry
			policy, err = (Config{Connectors: []Connector{connector}}).LoopPolicy(func(s string) string { return strings.ReplaceAll(s, "example-secret", "[redacted]") })
			if err == nil {
				_, sourceErr := policy.ResolveSource("example", "board", "boards", map[string]string{"project": "Team", "query": "00000000-0000-0000-0000-000000000001", "slice_type": "Task"})
				if (sourceErr == nil) != strings.Contains(test.value, `"Task"`) {
					t.Fatal(test.value, sourceErr)
				}
			}
		}
		if (err == nil) != test.valid || err != nil && strings.Contains(err.Error(), "example-secret") {
			t.Fatalf("%s: %v", test.value, err)
		}
	}
	for _, kind := range []string{"github", "http", "notion"} {
		for _, value := range []string{`[]`, `null`, `["Task"]`} {
			var connector Connector
			if err := json.Unmarshal([]byte(fmt.Sprintf(`{"kind":%q,"slice_types":%s}`, kind, value)), &connector); err == nil {
				t.Fatal(kind, value)
			}
		}
		if _, err := (Config{Connectors: []Connector{{Name: "example", Kind: kind, SliceTypes: []string{}}}}).LoopPolicy(nil); err == nil {
			t.Fatal(kind)
		}
	}
	var connector Connector
	if err := json.Unmarshal([]byte(profile+`}`), &connector); err != nil {
		t.Fatal(err)
	}
	connector.SliceTypes = []string{string([]byte{0xff})}
	if _, err := (Config{Connectors: []Connector{connector}}).LoopPolicy(nil); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestADOConnectorSliceTypeSource(t *testing.T) {
	const profile = `{"name":"boards","kind":"ado","org":"https://dev.azure.com/example","instance":"team","assignee":"team@example.com","projects":["Team"],"slice_types":["Product Backlog Item","Task"]}`
	var connector Connector
	if err := json.Unmarshal([]byte(profile), &connector); err != nil {
		t.Fatal(err)
	}
	policy, err := (Config{Connectors: []Connector{connector}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	params := func(sliceType string) map[string]string {
		p := map[string]string{"project": "Team", "query": "00000000-0000-0000-0000-000000000001"}
		if sliceType != "" {
			p["slice_type"] = sliceType
		}
		return p
	}
	base, err := policy.ResolveSource("example", "board", "boards", params(""))
	if err != nil || base.SliceLifecycle || strings.Contains(strings.Join(base.Publish, " "), "--slice-type") || strings.Contains(strings.Join(base.Publish, " "), "--server-cutover") {
		t.Fatal(base, err)
	}
	for _, sliceType := range []string{"Task", "Product Backlog Item"} {
		resolved, err := policy.ResolveSource("example", "board", "boards", params(sliceType))
		if err != nil {
			t.Fatal(sliceType, err)
		}
		tail := resolved.Publish[len(resolved.Publish)-2:]
		if !resolved.SliceLifecycle || tail[0] != "--slice-type="+sliceType || tail[1] != "--server-cutover" || resolved.Target != base.Target || resolved.PublishTarget != base.PublishTarget || len(resolved.Publish) != len(base.Publish)+2 || !slices.Equal(resolved.Intake.Command, append(slices.Clone(base.Intake.Command), "--slice-type="+sliceType)) || strings.Contains(strings.Join(base.Intake.Command, " "), "--slice-type") {
			t.Fatal(sliceType, resolved, base)
		}
	}
	for _, sliceType := range []string{"task", "Feature", "Task ", "Product backlog item"} {
		if _, err := policy.ResolveSource("example", "board", "boards", params(sliceType)); err == nil {
			t.Fatal("accepted", sliceType)
		}
	}
	for _, declared := range [][]string{nil, {}} {
		connector := connector
		connector.SliceTypes = declared
		policy, err := (Config{Connectors: []Connector{connector}}).LoopPolicy(nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := policy.ResolveSource("example", "board", "boards", params("Task")); err == nil {
			t.Fatal("accepted without slice_types", declared)
		}
	}
	for _, kind := range []string{"github", "http", "notion"} {
		if _, err := (&LoopRegistry{}).connectorSource(Connector{Kind: kind, Publish: true}, map[string]string{"slice_type": "Task"}); err == nil || !strings.Contains(err.Error(), "undeclared") {
			t.Fatal(kind, err)
		}
	}
}

func TestPublisherRuntimeDBEnvReserved(t *testing.T) {
	for _, name := range []string{"METRONOME_PUBLISH_ROUND", "METRONOME_PUBLISHER_ADOPTED_AWAY", "METRONOME_PUBLISHER_CONFIG", "METRONOME_BOARD_URL"} {
		if ValidDBEnv(name) || ValidDBEnv(strings.ToLower(name)) {
			t.Fatal(name)
		}
	}
	if !ValidDBEnv("METRONOME_DB") || !ValidDBEnv("EXAMPLE_DB") {
		t.Fatal("custom DB env rejected")
	}
}
