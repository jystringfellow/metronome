package instance

import (
	"testing"

	"github.com/jystringfellow/metronome/internal/validation"
)

func TestCollaboratorsReserveEveryLoopActor(t *testing.T) {
	for _, name := range []string{"poll", "publisher", "manager", "notify", "team-notify", "slack"} {
		for _, explicit := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/default", true: "/explicit"}[explicit], func(t *testing.T) {
				cfg := Config{Actor: "instance", Workstreams: []Workstream{{Name: "team"}}}
				actor := ""
				if explicit {
					actor = "service"
				}
				schedule := Schedule{Actor: actor}
				switch name {
				case "poll":
					cfg.GitHubPoll = &Poll{Schedule: schedule}
				case "publisher":
					cfg.Workstreams[0].Publish = []Publisher{{Command: Command{Schedule: schedule}}}
				case "manager":
					cfg.Workstreams[0].Manager = &Manager{Command: Command{Schedule: schedule}}
				case "notify":
					cfg.Workstreams[0].Notify = &Notify{Schedule: schedule}
				case "team-notify":
					cfg.TeamNotify = &TeamNotify{Schedule: schedule}
				case "slack":
					cfg.Slack = &Slack{}
					actor = "metronome"
				}
				if actor == "" {
					actor = "instance"
				}
				if !cfg.ServiceActors()[actor] {
					t.Fatalf("%s was not reserved", name)
				}
				cfg.Workstreams[0].Collaborators = []string{actor}
				issues := &validation.Issues{All: true}
				cfg.CheckCollaborators(issues)
				if issues.First() == nil {
					t.Fatal("reserved collaborator accepted")
				}
			})
		}
	}
}
