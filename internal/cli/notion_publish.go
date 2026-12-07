package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/notion"
)

const notionPublishUsage = `  notion publish --database ID --token-env NAME [--no-default-map] [--map TRANSITION=STATUS] [--links-property NAME] [--skip-page ID]
                         read transitions and update Notion status and PR links
                         --skip-page ID: one-off retry after a halt; do not leave in scheduled commands`

func (a *app) notionPublish(ctx context.Context, args []string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(a.out, notionPublishUsage)
		return nil
	}
	options := notion.PublishOptions{Mapping: map[string]string{}, StateFile: os.Getenv("METRONOME_PUBLISHER_STATE")}
	fs := newFlags("notion publish")
	env := notionFlags(fs, &options.Database, &options.Status)
	noDefault := fs.Bool("no-default-map", false, "")
	fs.StringVar(&options.Links, "links-property", "", "")
	fs.Func("map", "", func(value string) error {
		name, target, ok := strings.Cut(value, "=")
		if !ok || !github.KnownTransition(name) {
			return usagef("--map needs a known TRANSITION=STATUS")
		}
		options.Mapping[name] = strings.TrimSpace(target)
		return nil
	})
	fs.Func("skip-page", "", func(value string) error {
		id, ok := notion.RefID(value)
		if !ok {
			return usagef("--skip-page must be a dashed or 32-hex Notion id")
		}
		if !slices.Contains(options.Skip, id) {
			options.Skip = append(options.Skip, id)
		}
		return nil
	})
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	if file := os.Getenv("METRONOME_PUBLISHER_ADOPTED_AWAY"); file != "" {
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &options.AdoptedAway) != nil {
			return fmt.Errorf("invalid Notion publisher adoption departures")
		}
	}
	if !*noDefault {
		mapping := notion.DefaultMapping()
		maps.Copy(mapping, options.Mapping)
		options.Mapping = mapping
	}
	client, err := a.notionClient(options.Database, *env)
	if err != nil {
		return err
	}
	return notionRedact(client.Publish(ctx, options, a.stdin, notionOutput{a.out, client.Token}, notionOutput{a.errOut, client.Token}), client.Token)
}
