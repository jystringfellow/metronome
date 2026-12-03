package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

type cliRuleAuthenticator struct{}

func (cliRuleAuthenticator) Authenticate(_ context.Context, token string) (oidc.Identity, error) {
	actor := map[string]string{"example-token": "pat", "copy-token": "sam"}[token]
	if actor == "" {
		return oidc.Identity{}, fmt.Errorf("unexpected token")
	}
	return oidc.Identity{Actor: actor, Issuer: "https://example.com", Subject: token}, nil
}

func TestRuleCLI(t *testing.T) {
	t.Setenv("METRONOME_ACTOR", "")
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService(api.AuthOptions{Authenticator: cliRuleAuthenticator{}})
	service.Ready(eng, storage)
	server := httptest.NewServer(service)
	defer server.Close()
	for _, example := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "--trigger", "item_done", "--approver-only"}, "N1 added\n"},
		{[]string{"list"}, "N1\titem_done\ttrue\t0\t0\tfalse\t0\n"},
		{[]string{"share", "N1"}, "N1 shared\n"},
		{[]string{"list", "--shared"}, "N1\titem_done\ttrue\tpat\t0\n"},
		{[]string{"copy", "N1"}, "N2 copied from N1\n"},
		{[]string{"list", "--shared"}, "N1\titem_done\ttrue\tpat\t1\n"},
		{[]string{"unshare", "N1"}, "N1 unshared\n"},
		{[]string{"list", "--shared"}, ""},
		{[]string{"remove", "N1"}, "N1 removed\n"},
		{[]string{"list"}, ""},
	} {
		args := append([]string{"--server", server.URL, "--request-id", "example-" + example.args[0], "rule"}, example.args...)
		args = append(args, "--workstream", "default")
		var output bytes.Buffer
		status := RunWithDeps(t.Context(), args, &output, &output, Deps{HTTP: server.Client(), ConfigDir: t.TempDir(), Getenv: func(key string) string {
			if key == "METRONOME_TOKEN" {
				if example.args[0] == "copy" {
					return "copy-token"
				}
				return "example-token"
			}
			return ""
		}})
		if status != 0 || output.String() != example.want {
			t.Fatalf("%v: exit %d, got %q, want %q", args, status, output.String(), example.want)
		}
	}
}
