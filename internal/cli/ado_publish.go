package cli

import (
	"context"
	"flag"
	"maps"
	"os"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/github"
)

func (a *app) adoPublish(ctx context.Context, args []string) error {
	fs := newFlags("ado publish")
	org := fs.String("org", "", "")
	project := fs.String("project", "", "")
	instance := fs.String("instance", "", "")
	assignee := fs.String("assignee", "", "")
	takeAssigned := fs.String("take-assigned", "", "")
	process := fs.String("process", "scrum", "")
	overrides := map[string]string{}
	fs.Func("map", "", func(value string) error {
		name, target, ok := strings.Cut(value, "=")
		if !ok || !github.KnownTransition(name) {
			return usagef("--map needs a known TRANSITION=STATE")
		}
		overrides[name] = strings.TrimSpace(target)
		return nil
	})
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	orgURL, projectName, err := adoTarget(*org, *project)
	if err != nil {
		return err
	}
	if !github.InstanceName.MatchString(*instance) {
		return usagef("--instance must be a lowercase instance name of 1 to 32 characters")
	}
	if strings.TrimSpace(*assignee) == "" || strings.ContainsFunc(*assignee, unicode.IsControl) {
		return usagef("--assignee must be nonempty and contain no control characters")
	}
	var takeAssignedSet bool
	fs.Visit(func(option *flag.Flag) { takeAssignedSet = takeAssignedSet || option.Name == "take-assigned" })
	taken, err := parseTakeAssigned(*takeAssigned, takeAssignedSet)
	if err != nil {
		return err
	}
	mapping, ok := ado.ProcessMapping(*process)
	if !ok {
		return usagef("--process must be scrum, agile, basic or cmmi")
	}
	maps.Copy(mapping, overrides)
	return a.adoPublisher.Publish(ctx, ado.PublishOptions{Org: orgURL, Project: projectName, Instance: *instance, Assignee: strings.TrimSpace(*assignee), StateFile: os.Getenv("METRONOME_PUBLISHER_STATE"), Mapping: mapping, TakeAssigned: taken}, a.stdin, a.out, a.errOut)
}
