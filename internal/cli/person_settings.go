package cli

import (
	"context"
	"fmt"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (a *app) personSettings(ctx context.Context, args []string) error {
	const usage = "settings show | settings slack off|each"
	switch {
	case len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h"):
		fmt.Fprintln(a.out, "Usage: metronome "+usage)
	case len(args) == 1 && args[0] == "show":
		var settings flow.PersonSettings
		if err := a.client.Get(ctx, "/v1/me/settings", &settings); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Slack ask notifications:", settings.NotifySlack.Mode)
	case len(args) == 2 && args[0] == "slack" && (args[1] == "off" || args[1] == "each"):
		if err := a.client.Post(ctx, "/v1/me/settings/notify-slack", a.requestID, flow.SlackPreference{Mode: args[1]}, nil); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Slack ask notifications:", args[1])
	default:
		return usagef("%s", usage)
	}
	return nil
}
