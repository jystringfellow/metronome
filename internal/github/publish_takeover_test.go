package github

import (
	"bytes"
	"strings"
	"testing"
)

func TestPublisherIgnoresTakeover(t *testing.T) {
	const label = "metronome:claimed:laptop-a"
	const endpoint = "repos/acme/app/issues/7"
	publish := func(input string) string {
		t.Helper()
		gh, check := exchanges(t, []ghExchange{
			projectCall(publishPage("Ready", "OPEN", "[]", "[]")),
			{args: []string{"label", "create", label, "--repo", "acme/app", "--force", "--color", "BFDADC", "--description", "Claimed by Metronome instance laptop-a"}},
			apiCall("-X", "POST", endpoint+"/labels", "-f", "labels[]="+label),
			apiCall("-X", "POST", endpoint+"/assignees", "-f", "assignees[]=pat"),
			statusCall("progress"),
		})
		var out, notes bytes.Buffer
		if err := gh.Publish(t.Context(), publisherOptions(t), strings.NewReader(input), &out, &notes); err != nil {
			t.Fatal(err)
		}
		check()
		if notes.Len() != 0 {
			t.Fatal(notes.String())
		}
		return out.String()
	}
	withTakeover := strings.Replace(claimedRecord, "}\n", `,"takeover":{"assignee":"sam@example.com","state":"Active"}}`+"\n", 1)
	if got, want := publish(withTakeover), publish(claimedRecord); got != want {
		t.Fatalf("takeover changed publisher output: got %q, want %q", got, want)
	}
}
