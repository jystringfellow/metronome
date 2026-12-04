package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/slack"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func (a *app) slackLoops(cfg instance.Config, eng *flow.Engine, token, appToken string) []supervise.Loop {
	client := slack.NewWithTransport(token, a.slackTransport)
	asks := slack.NewAskSender(client)
	loops := []supervise.Loop{{Name: "slack", Kind: "slack", Every: cfg.Slack.Interval(), RetryOnSchedule: true, Redact: a.redact,
		Round: func(ctx context.Context) error {
			counts, err := client.Deliver(ctx, eng, cfg)
			askCounts := asks.Deliver(ctx, eng, cfg)
			reporter := supervise.ReporterFrom(ctx)
			reporter.SlackAskCounts(supervise.SlackAskStatus{Skipped: askCounts.Skipped, Failed: askCounts.Failed, Pending: askCounts.Pending})
			reporter.Summarize(counts.String() + " " + askCounts.String())
			return err
		},
	}}
	if appToken != "" {
		application := slack.New(appToken)
		loops = append(loops, supervise.Loop{Name: "slack-socket", Kind: "slack", Every: time.Second, Redact: a.redact,
			Round: func(ctx context.Context) error {
				reporter := supervise.ReporterFrom(ctx)
				client.RunSocket(ctx, application, eng, cfg, reporter.Ran, func(line string) {
					fmt.Fprintln(a.errOut, a.redact(line))
				})
				return ctx.Err()
			},
		})
	}
	return loops
}

func (a *app) slack(ctx context.Context, args []string) error {
	token, appToken, err := a.takeSlackTokens()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] != "check" {
		return usagef("slack check --config FILE --email ADDR")
	}
	fs := newFlags("slack check")
	path := fs.String("config", "", "")
	email := fs.String("email", "", "")
	if err := parse(fs, args[1:], 0); err != nil {
		return err
	}
	if *path == "" || *email == "" {
		return usagef("slack check requires --config and --email")
	}
	cfg, err := instance.Load(*path)
	if err != nil {
		return usagef("config %s: %v", *path, err)
	}
	if cfg.Slack == nil {
		return usagef("slack check requires a slack block")
	}
	if token == "" {
		return usagef("slack check requires METRONOME_SLACK_BOT_TOKEN")
	}
	if appToken == "" {
		return usagef("slack check requires METRONOME_SLACK_APP_TOKEN")
	}
	if err := slack.New(appToken).CheckSocket(ctx); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "Socket Mode: received hello")
	return slack.New(token).Check(ctx, *email, cfg.Slack.EmailDomains, func(line string) {
		fmt.Fprintln(a.out, line)
	})
}
