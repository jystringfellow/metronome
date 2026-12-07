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
	noDefault := fs.Bool("no-default-map", false, "")
	overrides := map[string]string{}
	byType := map[string]map[string]string{}
	emptyTypes := map[string]bool{}
	fs.Func("map", "", func(value string) error {
		key, target, ok := strings.Cut(value, "=")
		if !ok {
			return usagef("--map needs TRANSITION=STATE, TYPE:TRANSITION=STATE or TYPE:=")
		}
		itemType, name, typed := strings.Cut(key, ":")
		if !typed {
			if !github.KnownTransition(key) {
				return usagef("--map needs a known transition")
			}
			overrides[key] = strings.TrimSpace(target)
			return nil
		}
		if !ado.ValidStateMapType(itemType) || (name == "" && target != "") || (name != "" && !github.KnownTransition(name)) {
			return usagef("--map needs TYPE:TRANSITION=STATE or TYPE:= with a valid type and known transition")
		}
		for previous := range byType {
			if strings.EqualFold(previous, itemType) {
				itemType = previous
				break
			}
		}
		if byType[itemType] == nil {
			byType[itemType] = map[string]string{}
		}
		if name == "" {
			if len(byType[itemType]) != 0 {
				return usagef("--map TYPE:= cannot be combined with transitions for the same type")
			}
			emptyTypes[itemType] = true
		} else {
			if emptyTypes[itemType] {
				return usagef("--map TYPE:= cannot be combined with transitions for the same type")
			}
			byType[itemType][name] = strings.TrimSpace(target)
		}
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
	if *noDefault {
		mapping = map[string]string{}
	}
	maps.Copy(mapping, overrides)
	return a.adoPublisher.Publish(ctx, ado.PublishOptions{Org: orgURL, Project: projectName, Instance: *instance, Assignee: strings.TrimSpace(*assignee), StateFile: os.Getenv("METRONOME_PUBLISHER_STATE"), Mapping: mapping, TypeMapping: byType, TakeAssigned: taken}, a.stdin, a.out, a.errOut)
}
