package github

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestClaimCommand(t *testing.T) {
	for _, tc := range []struct {
		body, instance string
		held, ok       bool
	}{
		{"\n \n/MeTrOnOmE ClAiM a\nprose", "a", true, true},
		{"/metronome UNCLAIM a", "a", false, true},
		{"prose\n/metronome claim a", "", false, false},
		{"> /metronome claim a", "", false, false},
		{"/metronome claim A", "", false, false},
		{"/metronome claim a extra", "", false, false},
		{"/metronome claim ../a", "", false, false},
		{"/metronome claim " + strings.Repeat("a", 33), "", false, false},
	} {
		instance, held, ok := claimCommand(tc.body)
		if instance != tc.instance || held != tc.held || ok != tc.ok {
			t.Errorf("%q: %s %v %v", tc.body, instance, held, ok)
		}
	}
}

func TestCommentClaimsPagesAndAuthors(t *testing.T) {
	var comments []map[string]any
	add := func(id int, author, command string) {
		comments = append(comments, map[string]any{"id": id, "user": map[string]string{"login": author}, "body": command})
	}
	add(1, "Pat", "/metronome claim a")
	add(2, "other", "/metronome unclaim a")
	add(3, "pat", "/metronome unclaim a")
	add(4, "PAT", "/metronome claim a")
	add(5, "other", "/metronome claim b")
	for id := 6; id <= 100; id++ {
		add(id, "pat", "prose")
	}
	first, _ := json.Marshal(comments)
	data := append(first, []byte(`[{"id":101,"user":{"login":"other"},"body":"/metronome unclaim b"}]`)...)
	claims, err := parseCommentClaims(data)
	if err != nil || len(claims) != 1 || claims[0] != (CommentClaim{Instance: "a", Author: "PAT"}) {
		t.Fatal(claims, err)
	}
	for _, suffix := range []string{`null`, `[`, `[{"body":"/metronome claim a"}]`} {
		if _, err := parseCommentClaims(append(first, []byte(suffix)...)); err == nil {
			t.Fatal("accepted incomplete comments", suffix)
		}
	}
	if _, err := parseCommentClaims(nil); err == nil {
		t.Fatal("accepted missing snapshot")
	}
}

func TestCommentClaimBacklog(t *testing.T) {
	issue := Issue{Number: 1, Title: "Example", Assignees: []string{"pat"}, Labels: []string{"metronome:claimed:b"}, CommentClaims: []CommentClaim{{"b", "other"}, {"a", "PAT"}, {"a", "Other"}}}
	items, _, err := IssueBacklogWithNotes("acme/app", "owner", []Issue{issue}, nil, IssueOptions{Instance: "a", ClaimLogin: "pat", Assignee: "pat"})
	if err != nil || len(items) != 1 || items[0].ClaimedBy != "a@Other,b" || items[0].Owner != "pat" {
		t.Fatal(items, err)
	}
}

func TestIssueCommentCount(t *testing.T) {
	issues, err := ParseIssues([]byte(`[{"number":1,"comments":3},{"number":2,"comments":0},{"number":3}]`))
	if err != nil || fmt.Sprint(issues[0].Comments, issues[1].Comments, issues[2].Comments) != "3 0 0" {
		t.Fatal(issues, err)
	}
}
