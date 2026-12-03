package cli

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/notion"
)

func (a *app) notionPublish(ctx context.Context, args []string) error {
	options := notion.PublishOptions{Mapping: notion.DefaultMapping(), StateFile: os.Getenv("METRONOME_PUBLISHER_STATE")}
	fs := newFlags("notion publish")
	env := notionFlags(fs, &options.Database, &options.Status)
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
	client, err := a.notionClient(options.Database, *env)
	if err != nil {
		return err
	}
	return notionRedact(client.Publish(ctx, options, a.stdin, notionOutput{a.out, client.Token}, notionOutput{a.errOut, client.Token}), client.Token)
}
