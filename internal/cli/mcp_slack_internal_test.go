package cli

import (
	"strings"
	"testing"
)

func TestMCPRejectsReservedSlackKeysBeforeForwarding(t *testing.T) {
	t.Parallel()
	session := &mcpSession{}
	for _, key := range []string{"slack:post:proposal", "ordinary, slack-ask:flag:person:1:post", "ordinary, slack-digest:person:1"} {
		if _, err := session.lockClaim(t.Context(), key); err == nil || !strings.Contains(err.Error(), "reserved idempotency key") {
			t.Fatalf("claim key was not rejected: %v", err)
		}
		if _, _, err := session.post(t.Context(), "R1", "flag", key, nil); err == nil || !strings.Contains(err.Error(), "reserved idempotency key") {
			t.Fatalf("run key was not rejected: %v", err)
		}
	}
}
