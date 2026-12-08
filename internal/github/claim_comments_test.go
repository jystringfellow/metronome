package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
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

func TestCommentClaimsIndependentHistories(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       []CommentClaim
	}{
		{"one author holds multiple instances", `[{"id":1,"body":"/metronome claim a","user":{"login":"pat"}},{"id":2,"body":"/metronome claim b","user":{"login":"pat"}},{"id":3,"body":"/metronome unclaim a","user":{"login":"other"}}]`, []CommentClaim{{"a", "pat"}, {"b", "pat"}}},
		{"release only its instance", `[{"id":1,"body":"/metronome claim a","user":{"login":"pat"}},{"id":2,"body":"/metronome claim b","user":{"login":"pat"}},{"id":3,"body":"/metronome unclaim a","user":{"login":"PAT"}}]`, []CommentClaim{{"b", "pat"}}},
		{"edits do not reorder commands", `[{"id":2,"body":"/metronome unclaim a","user":{"login":"pat"},"created_at":"2026-12-02T00:00:00Z"},{"id":1,"body":"/metronome claim a","user":{"login":"pat"},"created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-03T00:00:00Z"}]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCommentClaims([]byte(tc.data))
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatal(got, err)
			}
		})
	}
}

func TestCommentClaimsPaginatedRequest(t *testing.T) {
	comments := make([]map[string]any, 100)
	for i := range comments {
		comments[i] = map[string]any{"id": i + 1, "body": "prose"}
	}
	comments[0] = map[string]any{"id": 1, "body": "/metronome claim a", "user": map[string]string{"login": "pat"}}
	first, err := json.Marshal(comments)
	if err != nil {
		t.Fatal(err)
	}
	laterFailure := errors.New("second page unavailable")
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint("later failure=", failure), func(t *testing.T) {
			calls := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				if !slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}) {
					t.Fatal(args)
				}
				// gh owns pagination and can return partial stdout with a later-page error.
				if failure {
					return first, laterFailure
				}
				return append(slices.Clone(first), []byte(`[{"id":101,"body":"/metronome unclaim a","user":{"login":"pat"}},{"id":102,"body":"/metronome claim b","user":{"login":"other"}}]`)...), nil
			}}
			claims, err := gh.CommentClaims(t.Context(), "acme/app", 7)
			if calls != 1 {
				t.Fatal(calls)
			}
			if failure {
				if err == nil || !strings.Contains(err.Error(), laterFailure.Error()) || len(claims) != 0 {
					t.Fatal("partial snapshot accepted", claims, err)
				}
			} else if err != nil || !slices.Equal(claims, []CommentClaim{{"b", "other"}}) {
				t.Fatal(claims, err)
			}
		})
	}
}

func TestCommentClaimSummaryBounds(t *testing.T) {
	for _, count := range []int{0, 1, 5, 6, 1000} {
		for _, author := range []string{"pat", strings.Repeat("界", 1000)} {
			issue := Issue{Number: 1, Title: "Example"}
			for i := 0; i < count; i++ {
				issue.CommentClaims = append(issue.CommentClaims, CommentClaim{Instance: "a", Author: fmt.Sprintf("%04d%s", i, author)})
			}
			// Duplicates and our own author do not contribute to the omitted count.
			if count > 0 {
				issue.CommentClaims = append(issue.CommentClaims, issue.CommentClaims[0])
			}
			issue.CommentClaims = append(issue.CommentClaims, CommentClaim{Instance: "a", Author: "own"})
			items, _, err := IssueBacklogWithNotes("acme/app", "owner", []Issue{issue}, nil, IssueOptions{Instance: "a", ClaimLogin: "own"})
			if err != nil {
				t.Fatal(err)
			}
			got := items[0].ClaimedBy
			if len(got) > 512 || !utf8.ValidString(got) || (got != "") != (count > 0) {
				t.Fatal(count, len(got), got)
			}
			if count > 5 && !strings.HasSuffix(got, fmt.Sprintf(",+%d more", count-5)) {
				t.Fatal(got)
			}
			if author == "pat" && count == 5 && got != "a@0000pat,a@0001pat,a@0002pat,a@0003pat,a@0004pat" {
				t.Fatal(got)
			}
		}
	}
	// Label-only output keeps the existing full format even beyond the comment budget.
	issue := Issue{Number: 1, Title: "Example"}
	for i := 0; i < 100; i++ {
		issue.Labels = append(issue.Labels, fmt.Sprintf("metronome:claimed:instance-%03d", i))
	}
	items, _, err := IssueBacklogWithNotes("acme/app", "owner", []Issue{issue}, nil, IssueOptions{})
	if err != nil || len(items[0].ClaimedBy) <= 512 || strings.Contains(items[0].ClaimedBy, " more") {
		t.Fatal(items, err)
	}
}
