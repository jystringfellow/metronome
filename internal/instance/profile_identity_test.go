package instance_test

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/instance"
)

func TestProfileGitHubLogin(t *testing.T) {
	profile, err := instance.ParseProfile(strings.NewReader(`{"version":1,"runner":"agent","stages":{"execute":{"command":["true"],"github_login":"Pat[bot]"}}}`))
	if err != nil || len(profile.Dispatchers()) != 1 || profile.Dispatchers()[0].GitHubLogin == nil || *profile.Dispatchers()[0].GitHubLogin != "Pat[bot]" {
		t.Fatal(profile, err)
	}
	for _, login := range []string{"pat@example.com", "pat_name", "[bot]"} {
		_, err := instance.ParseProfile(strings.NewReader(`{"version":1,"runner":"agent","stages":{"execute":{"command":["true"],"github_login":"` + login + `"}}}`))
		if err == nil || !strings.Contains(err.Error(), "github_login") {
			t.Fatal(login, err)
		}
	}
}
