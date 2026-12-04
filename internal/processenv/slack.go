package processenv

import (
	"slices"
	"strings"
)

const SlackBotToken = "METRONOME_SLACK_BOT_TOKEN"

func WithoutSlackToken(env []string) []string {
	return slices.DeleteFunc(env, func(entry string) bool {
		return entry == SlackBotToken || strings.HasPrefix(entry, SlackBotToken+"=")
	})
}
