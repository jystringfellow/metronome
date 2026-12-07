package processenv

import (
	"slices"
	"testing"
)

func TestWithoutSlackToken(t *testing.T) {
	env := []string{
		SlackBotToken, SlackBotToken + "=example-bot-token", SlackBotToken + "_EXTRA=keep",
		SlackAppToken, SlackAppToken + "=example-app-token", SlackAppToken + "_EXTRA=keep",
		"EXAMPLE=keep",
	}
	want := []string{SlackBotToken + "_EXTRA=keep", SlackAppToken + "_EXTRA=keep", "EXAMPLE=keep"}
	if got := WithoutSlackToken(env); !slices.Equal(got, want) {
		t.Fatalf("filtered env = %q, want %q", got, want)
	}
}
