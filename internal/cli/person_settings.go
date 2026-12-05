package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

func (a *app) personSettings(ctx context.Context, args []string) error {
	const usage = "settings show | settings slack off|each | settings slack digest --every 1h|4h|24h"
	printPreference := func(pref flow.SlackPreference) {
		if pref.Mode == "digest" {
			fmt.Fprintf(a.out, "Slack ask notifications: digest (every %s)\n", pref.Every)
		} else {
			fmt.Fprintln(a.out, "Slack ask notifications:", pref.Mode)
		}
	}
	switch {
	case len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h"):
		fmt.Fprintln(a.out, "Usage: metronome "+usage)
	case len(args) == 1 && args[0] == "show":
		var settings flow.PersonSettings
		if err := a.client.Get(ctx, "/v1/me/settings", &settings); err != nil {
			return err
		}
		printPreference(settings.NotifySlack)
	case len(args) >= 2 && args[0] == "slack":
		pref := flow.SlackPreference{Mode: args[1]}
		switch {
		case len(args) == 2:
		case pref.Mode == "digest" && len(args) == 3 && strings.HasPrefix(args[2], "--every="):
			pref.Every = strings.TrimPrefix(args[2], "--every=")
		case pref.Mode == "digest" && len(args) == 4 && args[2] == "--every":
			pref.Every = args[3]
		default:
			return usagef("%s", usage)
		}
		if !pref.Valid() {
			return usagef("%s", usage)
		}
		if err := a.client.Post(ctx, "/v1/me/settings/notify-slack", a.requestID, pref, nil); err != nil {
			return err
		}
		printPreference(pref)
	default:
		return usagef("%s", usage)
	}
	return nil
}
