package cli

import (
	"context"
	"encoding/json"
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
	sliceType := fs.String("slice-type", "", "")
	maxChildren := fs.Int("max-children-per-item", 10, "")
	retry := ado.DefaultRetryPolicy
	fs.IntVar(&retry.Create, "create-retry-limit", retry.Create, "")
	fs.IntVar(&retry.Update, "update-retry-limit", retry.Update, "")
	fs.IntVar(&retry.Retire, "retire-retry-limit", retry.Retire, "")
	fs.IntVar(&retry.Lookup, "lookup-retry-limit", retry.Lookup, "")
	fs.DurationVar(&retry.CreateMinAge, "create-min-age", retry.CreateMinAge, "")
	board := fs.String("board-url", os.Getenv("METRONOME_BOARD_URL"), "")
	since := fs.Int64("slice-since", 0, "")
	server := fs.Bool("server-cutover", false, "")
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
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	retrySet := visited["create-retry-limit"] || visited["update-retry-limit"] || visited["retire-retry-limit"] || visited["lookup-retry-limit"] || visited["create-min-age"]
	if *sliceType == "" {
		if visited["slice-since"] || visited["server-cutover"] || visited["max-children-per-item"] || retrySet {
			return usagef("cutover, cap and retry flags require --slice-type")
		}
	} else if !retry.Valid() {
		return usagef("retry limits must be positive and --create-min-age must not be negative")
	} else if !ado.ValidSliceType(*sliceType) || *maxChildren <= 0 || *since < 0 || *server == visited["slice-since"] || (visited["server-cutover"] && visited["slice-since"]) {
		return usagef("--slice-type requires a valid type, positive --max-children-per-item and exactly one of --server-cutover and --slice-since")
	}
	if *sliceType != "" || visited["board-url"] {
		if err := ado.ValidateBoardURL(*board); err != nil {
			return usagef("--board-url: %s", err)
		}
	}
	if *sliceType != "" && os.Getenv("METRONOME_PUBLISHER_STATE") == "" {
		return usagef("--slice-type requires METRONOME_PUBLISHER_STATE")
	}
	departed := map[string]int64{}
	if path := os.Getenv("METRONOME_PUBLISHER_ADOPTED_AWAY"); path != "" && *sliceType != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &departed); err != nil {
			return err
		}
		for ref, seq := range departed {
			if strings.TrimSpace(ref) == "" || seq <= 0 {
				return usagef("invalid adopted-away metadata")
			}
		}
	}
	config, configSet := os.LookupEnv("METRONOME_PUBLISHER_CONFIG")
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
	return a.adoPublisher.Publish(ctx, ado.PublishOptions{Org: orgURL, Project: projectName, Instance: *instance, Assignee: strings.TrimSpace(*assignee), StateFile: os.Getenv("METRONOME_PUBLISHER_STATE"), Mapping: mapping, TypeMapping: byType, TakeAssigned: taken, SliceType: *sliceType, MaxChildrenPerItem: *maxChildren, BoardURL: *board, SliceSince: *since, SliceSinceSet: visited["slice-since"], ServerCutover: *server, AdoptedAway: departed, RoundID: os.Getenv("METRONOME_PUBLISH_ROUND"), Config: config, ConfigSet: configSet, Retry: &retry}, a.stdin, a.out, a.errOut)
}
