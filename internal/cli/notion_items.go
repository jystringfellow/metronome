package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/notion"
)

func (a *app) notion(ctx context.Context, args []string) error {
	if len(args) != 0 {
		switch args[0] {
		case "items":
			return a.notionItems(ctx, args[1:])
		case "publish":
			return a.notionPublish(ctx, args[1:])
		}
	}
	return usagef("give notion items or notion publish")
}

func notionFlags(fs *flag.FlagSet, database, status *string) *string {
	fs.StringVar(database, "database", "", "")
	fs.StringVar(status, "status-property", "Status", "")
	return fs.String("token-env", "", "")
}

func (a *app) notionClient(database, env string) (notion.Client, error) {
	if _, ok := notion.ID(database); !ok {
		return notion.Client{}, usagef("--database must be a dashed or 32-hex Notion id")
	}
	if !instance.ValidHTTPTokenEnv(env) {
		return notion.Client{}, usagef("--token-env requires a valid HTTP token environment name")
	}
	token := a.credentials.getenv(env)
	if strings.TrimSpace(token) == "" {
		return notion.Client{}, fmt.Errorf("Notion bearer environment variable is empty or unset")
	}
	return notion.Client{BaseURL: a.notionBase, HTTP: a.client.HTTP, Token: token, Wait: a.wait}, nil
}

func notionStatuses(value string) ([]string, error) {
	return notionNames(value, "status lists must contain nonempty comma-separated names")
}

func notionNames(value, usage string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	list := strings.Split(value, ",")
	for index := range list {
		list[index] = strings.TrimSpace(list[index])
		if list[index] == "" {
			return nil, usagef("%s", usage)
		}
	}
	return list, nil
}

func notionRedact(err error, token string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", redactSecrets(err.Error(), []string{token}))
}

type notionOutput struct {
	io.Writer
	token string
}

func (output notionOutput) Write(data []byte) (int, error) {
	_, err := io.WriteString(output.Writer, redactSecrets(string(data), []string{output.token}))
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

func (a *app) notionItems(ctx context.Context, args []string) error {
	var options notion.ItemsOptions
	fs := newFlags("notion items")
	env := notionFlags(fs, &options.Database, &options.Status)
	ready := fs.String("ready-statuses", "", "")
	done := fs.String("done-statuses", "", "")
	fs.StringVar(&options.Title, "title-property", "Name", "")
	fs.StringVar(&options.Intent, "intent-property", "", "")
	fs.StringVar(&options.After, "after-property", "", "")
	contextProperties := fs.String("context-properties", "", "")
	fs.StringVar(&options.Criteria, "criteria-property", "", "")
	fs.StringVar(&options.People, "owner-property", "", "")
	fs.StringVar(&options.Rank, "rank-property", "", "")
	fs.StringVar(&options.Labels, "labels-property", "", "")
	fs.StringVar(&options.Owner, "owner", "", "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	var err error
	options.Ready, err = notionStatuses(*ready)
	if err != nil {
		return err
	}
	if len(options.Ready) == 0 {
		return usagef("--ready-statuses is required")
	}
	options.Done, err = notionStatuses(*done)
	if err != nil {
		return err
	}
	options.Context, err = notionNames(*contextProperties, "--context-properties must contain nonempty comma-separated names")
	if err != nil {
		return err
	}
	options.Owner = strings.TrimSpace(options.Owner)
	if options.Owner == "" && options.People == "" {
		return usagef("--owner is required unless --owner-property is set")
	}
	client, err := a.notionClient(options.Database, *env)
	if err != nil {
		return err
	}
	if path := os.Getenv("METRONOME_ITEMS"); path != "" {
		var snapshot intakeSnapshot
		if err := readJSON(path, &snapshot); err != nil {
			return notionRedact(err, client.Token)
		}
		options.Local = make(map[string]flow.ItemStatus, len(snapshot.Items))
		for _, item := range snapshot.Items {
			options.Local[item.Ref] = item.Status
		}
	}
	redact := func(text string) string { return redactSecrets(text, []string{client.Token}) }
	options.Redact = redact
	var notes bytes.Buffer
	items, err := client.Items(ctx, options, &notes)
	if err != nil {
		return notionRedact(err, client.Token)
	}
	for index := range items {
		item := &items[index]
		item.Ref, item.Title, item.Intent = redact(item.Ref), redact(item.Title), redact(item.Intent)
		item.Details = github.CapDetails(redact(item.Details))
		item.Owner, item.ClaimedBy = redact(item.Owner), redact(item.ClaimedBy)
		for _, list := range [][]string{item.Criteria, item.Labels, item.After} {
			for index, text := range list {
				list[index] = redact(text)
			}
		}
	}
	if err := writeJSON(a.out, struct {
		Items []flow.BacklogItem `json:"items"`
	}{items}); err != nil {
		return notionRedact(err, client.Token)
	}
	_, err = notes.WriteTo(notionOutput{a.errOut, client.Token})
	return notionRedact(err, client.Token)
}
