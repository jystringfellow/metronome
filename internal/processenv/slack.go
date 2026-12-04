package processenv

import (
	"slices"
	"strings"
)

const SlackBotToken = "METRONOME_SLACK_BOT_TOKEN"
const SlackAppToken = "METRONOME_SLACK_APP_TOKEN"

func WithoutSlackToken(env []string) []string {
	return slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == SlackBotToken || name == SlackAppToken
	})
}
