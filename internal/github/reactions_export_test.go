package github

import (
	"testing"
	"time"
)

func SetReactionRoundBudget(t testing.TB, budget time.Duration, limit int) {
	oldBudget, oldLimit := reactionRoundBudget, reactionRoundLimit
	reactionRoundBudget, reactionRoundLimit = budget, limit
	t.Cleanup(func() { reactionRoundBudget, reactionRoundLimit = oldBudget, oldLimit })
}
