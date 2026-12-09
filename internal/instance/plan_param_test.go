package instance

import (
	"slices"
	"testing"
)

func TestGitHubPlanParamConnector(t *testing.T) {
	profile := Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", Repos: []string{"acme/app"}}
	policy, err := (Config{Connectors: []Connector{profile}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"github", "issues", "--repo=acme/app", "--label=metronome", "--instance=team", "--assignee=pat"}
	for _, tt := range []struct {
		name   string
		params map[string]string
		want   []string
	}{
		{"absent", map[string]string{"repo": "acme/app"}, base},
		{"false", map[string]string{"repo": "acme/app", "plan": "false"}, base},
		{"true", map[string]string{"repo": "acme/app", "plan": "true"}, append(slices.Clone(base), "--plan")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := policy.ResolveSource("default", "app", "issues", tt.params)
			if err != nil || !slices.Equal(resolved.Intake.Command, tt.want) || resolved.Target != "github acme/app instance=team" {
				t.Fatal(resolved.Intake.Command, resolved.Target, err)
			}
		})
	}
	for _, value := range []string{"yes", "1", "TRUE", "True", "t", "on", " true", "true,false"} {
		if _, err := policy.ResolveSource("default", "app", "issues", map[string]string{"repo": "acme/app", "plan": value}); err == nil {
			t.Fatalf("accepted plan=%q", value)
		}
	}
	if _, err := policy.ResolveSource("default", "app", "issues", map[string]string{"repo": "acme/app", "plan": ""}); err == nil {
		t.Fatal("accepted blank plan")
	}
}

func TestPlanParamIsGitHubOnly(t *testing.T) {
	profile := Connector{Name: "boards", Kind: "ado", Instance: "team", Org: "https://dev.azure.com/example", Assignee: "team@example.com", Projects: []string{"proj"}}
	policy, err := (Config{Connectors: []Connector{profile}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"project": "proj", "query": "00000000-0000-0000-0000-000000000001"}
	if _, err := policy.ResolveSource("default", "app", "boards", params); err != nil {
		t.Fatal(err)
	}
	params["plan"] = "true"
	if _, err := policy.ResolveSource("default", "app", "boards", params); err == nil {
		t.Fatal("Azure source accepted plan")
	}
}
