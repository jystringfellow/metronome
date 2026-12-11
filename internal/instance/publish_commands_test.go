package instance

import (
	"strings"
	"testing"
)

func TestRegisteredPublishCommands(t *testing.T) {
	for _, tc := range []struct {
		command, want string
	}{
		{`{"name":"chat","kind":"publish","command":["cat"]}`, ""},
		{`{"name":"chat","kind":"publish","command":["cat"],"github_owner":"acme","github_permissions":"write"}`, ""},
		{`{"name":"chat","kind":"publish","command":["cat"],"github_owner":"bad owner"}`, "invalid github_owner"},
		{`{"name":"chat","kind":"publish","command":[]}`, "command must have a nonempty executable"},
		{`{"name":"chat","kind":"publish","command":["cat"],"cancel":["true"]}`, "cancel requires dispatch"},
		{`{"name":"chat","kind":"publish","command":["cat"],"github_token":{"permissions":{"contents":"read"}}}`, "github_token"},
		{`{"name":"chat","kind":"dispatch","command":["cat"],"github_owner":"acme"}`, "github_owner requires intake or publish"},
		{`{"name":"chat","kind":"notify","command":["cat"]}`, "kind must be intake, dispatch or publish"},
	} {
		_, err := Parse(strings.NewReader(`{"version":1,"commands":[` + tc.command + `]}`))
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.command, err, tc.want)
		}
	}
}

func TestLoopRegistryPublishCommands(t *testing.T) {
	registry, err := (Config{
		Commands: []RegisteredCommand{
			{Name: "chat", Kind: "publish", Command: []string{"cat"}},
			{Name: "pinned", Kind: "publish", Command: []string{"cat"}, GitHubOwner: "Acme"},
			{Name: "backlog", Kind: "intake", Command: []string{"cat"}},
		},
		Workstreams: []Workstream{{Name: "default", Publish: []Publisher{{Name: "board", Command: Command{Schedule: Schedule{Every: "1m"}, Command: []string{"cat"}}}}}},
	}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Resolve("default", "chat", "publish", "chat", nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, command, want string }{
		{"board", "chat", "a configured loop named board runs in workstream default"},
		{"chat", "backlog", "command backlog is not registered for publish"},
		{"chat", "missing", "command missing is not registered"},
	} {
		if err := registry.ValidateLoop("default", tc.name, "publish", tc.command, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s/%s: %v, want %q", tc.name, tc.command, err, tc.want)
		}
	}
	for _, tc := range []struct{ command, owner, want string }{
		{"chat", "example", "command chat does not set github_owner"}, {"pinned", "acme", ""}, {"pinned", "ACME", ""},
		{"pinned", "other", "command pinned pins github_owner Acme"}, {"chat", "-bad", "invalid github_owner"},
	} {
		err := registry.ValidatePublisherOwner(tc.command, tc.owner)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s/%s: %v, want %q", tc.command, tc.owner, err, tc.want)
		}
	}
}
