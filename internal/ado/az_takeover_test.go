package ado

import (
	"slices"
	"testing"
)

func TestParseHyperlinkComments(t *testing.T) {
	items, err := ParseWorkItems([]byte(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"Active"},"relations":[{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12","attributes":{"comment":"Metronome slice I3.1"}},{"rel":"ArtifactLink","url":"vstfs:///GitHub/PullRequest/12","attributes":{"name":"GitHub Pull Request"}}]}]}`))
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Links, []string{prURL}) || !slices.Equal(items[0].Hyperlinks, []Hyperlink{{URL: prURL, Comment: "Metronome slice I3.1"}}) || items[0].LinkedPRs != 1 {
		t.Fatal(items, err)
	}
}
