package instance

import (
	"encoding/json"
	"fmt"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/validation"
	"strings"
	"testing"
)

func TestGitHubTokenConfig(t *testing.T) {
	for _, surface := range []string{"registered", "file"} {
		for _, tc := range []struct {
			token string
			valid bool
		}{
			{`{"permissions":{"actions":"read","contents":"read","checks":"read","deployments":"read","statuses":"read","metadata":"read"}}`, true},
			{`{"permissions":{"metadata":"read"}}`, true},
			{`{}`, false}, {`{"permissions":null}`, false}, {`{"permissions":{}}`, false},
			{`{"permissions":{"actions":"write"}}`, false},
			{`{"permissions":{"actions":"admin"}}`, false},
			{`{"permissions":{"actions":true}}`, false},
			{`{"permissions":{"actions":null}}`, false},
			{`{"permissions":{"actions":1}}`, false}, {`{"permissions":{"issues":"read"}}`, false},
			{`{"permissions":{"actions":"read","actions":"read"}}`, false},
			{`{"permissions":{"actions":"read"},"permissions":{"contents":"read"}}`, false},
			{`{"permissions":{"actions":"read"},"extra":true}`, false},
		} {
			t.Run(surface+tc.token, func(t *testing.T) {
				fields := `"commands":[{"name":"build","kind":"dispatch","command":["example"],"github_token":` + tc.token + `}]`
				if surface == "file" {
					fields = `"workstreams":[{"name":"example","dispatch":[{"name":"build","runner":"example","command":["example"],"github_token":` + tc.token + `}]}]`
				}
				cfg, err := ParseWith([]byte(`{"version":1,"actor":"example",` + fields + `}`))
				if (err == nil) != tc.valid {
					t.Fatal("parse result", err)
				}
				if !tc.valid {
					return
				}
				for _, status := range []AppStatus{AppActive, AppInactive, AppUnavailable} {
					issues := &validation.Issues{All: true}
					cfg.CheckLoopPolicy(nil, status, issues)
					if (issues.Count() == 0) != (status != AppInactive) {
						t.Fatal("App status policy", status, issues.First())
					}
				}
				if _, err := cfg.LoopPolicy(nil); err == nil {
					t.Fatal("default LoopPolicy accepted missing App")
				}
			})
		}
	}
	body := `{"version":1,"actor":"example","commands":[{"name":"feed","kind":"intake","command":["example"],"github_token":{"permissions":{"actions":"read"}}}]}`
	if _, err := ParseWith([]byte(body)); err == nil {
		t.Fatal("intake accepted github_token")
	}
	policy := &GitHubToken{Permissions: map[string]string{"actions": "read"}}
	if NewDispatcher(flow.DefaultDispatcherSpec(), RegisteredCommand{GitHubToken: policy}).GitHubToken != policy {
		t.Fatal("declaration not propagated")
	}
	for _, name := range []string{"actions", "contents", "checks", "deployments", "statuses", "metadata"} {
		if _, err := ParseWith([]byte(fmt.Sprintf(`{"version":1,"actor":"example","commands":[{"name":"build","kind":"dispatch","command":["example"],"github_token":{"permissions":{"%s":"read"}}}]}`, name))); err != nil {
			t.Fatal(err)
		}
	}
	d := DefaultDispatcher()
	d.Command = []string{"example"}
	d.GitHubToken = &GitHubToken{Permissions: map[string]string{"contents": "write"}}
	if d.Validate() == nil {
		t.Fatal("programmatic invalid declaration accepted")
	}
}

func TestProfileRejectsGitHubToken(t *testing.T) {
	if _, err := ParseProfile(strings.NewReader(`{"version":1,"runner":"example","stages":{"execute":{"command":["example"],"github_token":{"permissions":{"actions":"read"}}}}}`)); err == nil {
		t.Fatal("profile accepted github_token")
	}
}

func TestDispatcherTokenAndLoginValidation(t *testing.T) {
	for _, tc := range []struct {
		name, stage, login, permission, want string
	}{
		{"valid", "execute", "example-runner", "read", ""},
		{"cleared", "execute", "", "read", ""},
		{"invalid permission", "execute", "example-runner", "write", "github_token"},
		{"invalid login", "execute", "pat@example.com", "read", "GitHub login"},
		{"plan login", "plan", "example-runner", "read", "github_login requires stage execute"},
		{"release login", "release", "example-runner", "read", "github_login requires stage execute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := DefaultDispatcher()
			d.Runner, d.Stage, d.Command = "example", tc.stage, []string{"example"}
			d.GitHubLogin = &tc.login
			d.GitHubToken = &GitHubToken{Permissions: map[string]string{"actions": tc.permission}}
			err := d.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDispatcherTokenAndLinkTemplate(t *testing.T) {
	const template = "https://example.com/tasks/{task}?run={run}"
	for _, tc := range []struct {
		name, permission, template string
		valid                      bool
	}{
		{"valid", "read", template, true},
		{"write permission", "write", template, false},
		{"invalid template", "read", "https://{task}/", false},
		{"invalid UTF-8", "read", "https://example.com/\xff/{task}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(fmt.Sprintf(`{"runner":"example","command":["example"],"github_token":{"permissions":{"actions":%q}},"link_template":"%s","skill":"review","sandboxed":true}`, tc.permission, tc.template))
			var d Dispatcher
			err := json.Unmarshal(data, &d)
			if err == nil {
				err = d.Validate()
			}
			if (err == nil) != tc.valid {
				t.Fatalf("combined dispatcher validation: %v", err)
			}
			if tc.valid && (d.GitHubToken == nil || d.GitHubToken.Permissions["actions"] != "read" || d.LinkTemplate != template || d.Skill != "review" || !d.Sandboxed) {
				t.Fatal("combined dispatcher lost token policy, template or skill binding")
			}
		})
	}
	policy := &GitHubToken{Permissions: map[string]string{"actions": "read"}}
	spec := flow.DefaultDispatcherSpec()
	spec.LinkTemplate = template
	spec.Skill, spec.Sandboxed = "review", true
	spec.Runner = "example"
	d := NewDispatcher(spec, RegisteredCommand{Command: []string{"example"}, GitHubToken: policy})
	if d.GitHubToken != policy || d.LinkTemplate != template || d.Skill != "review" || !d.Sandboxed {
		t.Fatal("constructor lost token policy, template or skill binding")
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
}
