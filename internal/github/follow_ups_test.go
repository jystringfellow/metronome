package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const followUpFixture = "## Open (2026-12-01): questions\n" +
	"- File the first question <!-- metronome:follow-up first -->\n" +
	"- Do not file an unmarked question\n" +
	"- Resolved: no issue needed\n" +
	"### More questions\n" +
	"* File the second question with more detail <!-- metronome:follow-up second -->\n" +
	"- Skip the existing open issue <!-- metronome:follow-up existing-open -->\n" +
	"- Skip the existing closed issue <!-- metronome:follow-up existing-closed -->\n" +
	"- Skip both copies <!-- metronome:follow-up duplicate -->\n" +
	"## Agent decision\n" +
	"- Skip this section <!-- metronome:follow-up non-open -->\n" +
	"- Second copy <!-- metronome:follow-up duplicate -->\n" +
	"```md\n- Fenced example <!-- metronome:follow-up first -->\n```\n" +
	"## Open: invalid syntax\n" +
	"- Broken marker <!-- metronome:follow-up Bad ID -->\n" +
	"- Would be filed <!-- metronome:follow-up refused -->\n"

func followUpRankPage(pageInfo, nodes string) string {
	return fmt.Sprintf(`{"data":{"repositoryOwner":{"projectV2":{"id":"project-id","field":{"__typename":"ProjectV2Field","id":"rank-id","dataType":"NUMBER"},"items":{"pageInfo":%s,"nodes":%s}}}}}`, pageInfo, nodes)
}

func TestFileFollowUps(t *testing.T) {
	const repo = "acme/app"
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const lastPage = `{"hasNextPage":false,"endCursor":null}`
	const numberType = "ProjectV2ItemFieldNumberValue"
	issuePages := `[{"number":8,"state":"open","body":"<!-- metronome:follow-up existing-open -->"},
		{"number":9,"pull_request":{},"body":"<!-- metronome:follow-up first -->"}]
		[{"number":10,"state":"closed","body":"Authored text\n<!-- metronome:follow-up existing-closed -->"}]`
	projectPages := followUpRankPage(`{"hasNextPage":true,"endCursor":"page2"}`, `[{"fieldValueByName":{"__typename":"`+numberType+`","number":3}}]`) +
		followUpRankPage(lastPage, `[{"fieldValueByName":null},{"fieldValueByName":{"__typename":"`+numberType+`","number":7.5}}]`)
	reads := []string{"repo", "ref", "source", "list", "project"}
	writes := []string{"create", "add", "rank", "create", "add", "rank"}
	for _, tt := range []struct {
		name, failAt, wantErr string
		bodyPrefix, source    string
		unranked              bool
		wantCalls             []string
		wantNotes             []string
	}{
		{name: "files marked bullets only", wantCalls: append(slices.Clone(reads), writes...)},
		{name: "unranked project starts at one", unranked: true, wantCalls: append(slices.Clone(reads), writes...)},
		{name: "existing marker after HTML fence", bodyPrefix: "```html\n<!--\n```\n\n", wantCalls: reads},
		{name: "existing marker after unclosed HTML fence", bodyPrefix: "```html\n<!--\n\n", wantCalls: reads},
		{name: "existing marker after inline code", bodyPrefix: "`<!--`\n\n", wantCalls: reads},
		{
			name:      "fully commented Open section makes no writes",
			source:    "<!--\n## Open: fully hidden\n- Hidden question <!-- metronome:follow-up hidden -->\n## Resolved\n-->\n",
			wantCalls: reads,
			wantNotes: []string{"DECISIONS.md line 3: follow-up marker hidden outside an Open section"},
		},
		{name: "list failure", failAt: "list", wantErr: "list issues", wantCalls: reads[:4]},
		{name: "malformed issue page", failAt: "list-json", wantErr: "list issues", wantCalls: reads[:4]},
		{name: "malformed project page", failAt: "project-json", wantErr: "read project", wantCalls: reads},
		{name: "create failure", failAt: "create", wantErr: "file follow-up first", wantCalls: append(slices.Clone(reads), writes[:1]...)},
		{name: "later create failure", failAt: "create-second", wantErr: "already filed: acme/app#11", wantCalls: append(slices.Clone(reads), writes[:4]...)},
		{name: "add failure", failAt: "add", wantErr: "acme/app#11 (https://example.com/acme/app/issues/11) was filed for first but adding it to project acme/3 failed", wantCalls: append(slices.Clone(reads), writes[:2]...)},
		{name: "rank failure", failAt: "rank", wantErr: "acme/app#11 (https://example.com/acme/app/issues/11) was filed for first but setting Rank failed", wantCalls: append(slices.Clone(reads), writes[:3]...)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source, pages := followUpFixture, issuePages
			wantNotes := []string{
				"DECISIONS.md line 11: follow-up marker non-open outside an Open section",
				"DECISIONS.md line 12: follow-up marker duplicate outside an Open section",
				`DECISIONS.md line 17: malformed follow-up marker; nothing filed from Open section "Open: invalid syntax" (line 16)`,
				"duplicate follow-up ID duplicate: DECISIONS.md line 9, DECISIONS.md line 12",
			}
			wantIDs := []string{"first", "second"}
			if tt.source != "" {
				source, wantNotes, wantIDs = tt.source, tt.wantNotes, nil
			}
			if tt.bodyPrefix != "" {
				source = "## Open\n- File the first question <!-- metronome:follow-up first -->\n"
				f := followUp{id: "first", text: "File the first question", heading: "Open", line: 2}
				body := tt.bodyPrefix + f.body("DECISIONS.md", "https://example.com/acme/app/blob/"+sha+"/DECISIONS.md#L2")
				data, err := json.Marshal([]Issue{{Number: 8, Body: body}})
				if err != nil {
					t.Fatal(err)
				}
				pages, wantNotes, wantIDs = string(data), nil, nil
			}
			var calls []string
			var created int
			step := func(name, response string) ([]byte, error) {
				calls = append(calls, name)
				if tt.failAt == name && (name == "list" || name == "create") ||
					tt.failAt == "create-second" && name == "create" && created == 2 {
					return nil, fmt.Errorf("gh fixture failure")
				}
				return []byte(response), nil
			}
			requireArgs := func(args []string, values ...string) {
				t.Helper()
				for _, value := range values {
					if !slices.Contains(args, value) {
						t.Errorf("missing argument %q in %q", value, args)
					}
				}
			}
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				command := strings.Join(args, " ")
				switch {
				case command == "api repos/"+repo:
					return step("repo", `{"default_branch":"release/trunk","html_url":"https://example.com/acme/app"}`)
				case command == "api repos/"+repo+"/git/ref/heads/release/trunk":
					return step("ref", `{"object":{"sha":"`+sha+`"}}`)
				case command == "api repos/"+repo+"/contents/DECISIONS.md?ref="+sha:
					return step("source", `{"type":"file","encoding":"base64","content":"`+base64.StdEncoding.EncodeToString([]byte(source))+`"}`)
				case command == "api --paginate repos/"+repo+"/issues?direction=asc&per_page=100&sort=created&state=all":
					if tt.failAt == "list-json" {
						return step("list", pages+`{}`)
					}
					return step("list", pages)
				case strings.HasPrefix(command, "api graphql --paginate ") && strings.Contains(command, "fieldValueByName"):
					requireArgs(args, "owner=acme", "number=3", "field=Rank")
					if strings.Contains(command, "nameWithOwner") || strings.Contains(command, "content {") {
						t.Errorf("rank query should not select a repository or content type: %s", command)
					}
					switch {
					case tt.failAt == "project-json":
						return step("project", followUpRankPage(`{"hasNextPage":true}`, `[]`))
					case tt.unranked:
						return step("project", followUpRankPage(lastPage, `[{"fieldValueByName":null}]`))
					default:
						return step("project", projectPages)
					}
				case strings.HasPrefix(command, "api -X POST repos/"+repo+"/issues "):
					created++
					id, intent, line := "first", "File the first question", 2
					if created == 2 {
						id, intent, line = "second", "File the second question with more detail", 6
					}
					requireArgs(args, "labels[]=metronome", "labels[]=follow-up", "assignees[]=pat", "title="+intent)
					for _, arg := range args {
						if body, ok := strings.CutPrefix(arg, "body="); ok {
							link := fmt.Sprintf("https://example.com/acme/app/blob/%s/DECISIONS.md#L%d", sha, line)
							if !strings.HasPrefix(body, intent+"\n\n") || !strings.Contains(body, link) ||
								!strings.Contains(body, `under "Open (2026-12-01): questions"`) ||
								!strings.HasSuffix(body, "<!-- metronome:follow-up "+id+" -->") {
								t.Errorf("wrong body for %s: %q", id, body)
							}
							assertFollowUpIntake(t, intent, body)
							return step("create", fmt.Sprintf(`{"number":%d,"node_id":"issue-%d","html_url":"https://example.com/acme/app/issues/%[1]d"}`, 10+created, created))
						}
					}
					t.Fatal("create did not send a body")
				case strings.HasPrefix(command, "api graphql ") && strings.Contains(command, "addProjectV2ItemById"):
					requireArgs(args, "project=project-id", fmt.Sprintf("content=issue-%d", created))
					if tt.failAt == "add" {
						return step("add", `{"errors":[{"message":"add refused"}]}`)
					}
					return step("add", fmt.Sprintf(`{"data":{"addProjectV2ItemById":{"item":{"id":"item-%d"}}}}`, created))
				case strings.HasPrefix(command, "api graphql ") && strings.Contains(command, "updateProjectV2ItemFieldValue"):
					requireArgs(args, "project=project-id", "field=rank-id", fmt.Sprintf("item=item-%d", created))
					rank := 7.5 + float64(created)
					if tt.unranked {
						rank = float64(created)
					}
					if !strings.Contains(command, fmt.Sprintf("number: %.1f}", rank)) {
						t.Errorf("expected numeric rank %.1f in %q", rank, command)
					}
					if tt.failAt == "rank" {
						return step("rank", `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"wrong-item"}}}}`)
					}
					return step("rank", fmt.Sprintf(`{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"item-%d"}}}}`, created))
				default:
					t.Fatalf("unexpected gh call %q", args)
				}
				return nil, nil
			}}

			report, err := gh.FileFollowUps(t.Context(), FollowUpOptions{
				Repo: repo, Path: "DECISIONS.md", Project: Project{Owner: "acme", Number: 3}, Assignee: "pat", RankField: "Rank",
			})
			if (tt.wantErr == "" && err != nil) || (tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr))) {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
			if !slices.Equal(calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", calls, tt.wantCalls)
			}
			if !slices.Equal(report.Notes, wantNotes) {
				t.Errorf("notes = %q, want %q", report.Notes, wantNotes)
			}
			if tt.wantErr == "" {
				var ids []string
				for _, filed := range report.Filed {
					ids = append(ids, filed.ID)
				}
				if !slices.Equal(ids, wantIDs) {
					t.Errorf("filed = %v, want %v", ids, wantIDs)
				}
			}
		})
	}
}

func assertFollowUpIntake(t *testing.T, wantIntent, body string) {
	t.Helper()
	issues := []Issue{{Number: 1, Title: "Follow-up", Body: body, Assignees: []string{"pat"}}}
	items, notes, err := IssueBacklogWithNotes("acme/app", "", issues, nil, IssueOptions{})
	if err != nil || len(notes) > 0 || len(items) != 1 {
		t.Fatalf("intake: items=%+v notes=%v error=%v", items, notes, err)
	}
	got := items[0]
	if got.Intent != wantIntent || got.Ref != "acme/app#1" || len(got.After) > 0 || len(got.PRs) > 0 {
		t.Errorf("unexpected intake item %+v, want intent %q and no marker, custom ref, dependencies or PRs", got, wantIntent)
	}
}

func TestFollowUpBodyImportsAsLiteralIntent(t *testing.T) {
	for _, text := range []string{
		"PR: Should reviewers see the reasoning?", "PR: acme/app#12", "After: EXAMPLE-1",
		"Metronome: other-ref", "# Acceptance criteria", "1. Text", "~~~code", `\PR: Literal backslash`,
		"P<!-- editorial note -->R: acme/app#12", "A<!-- editorial note -->fter: #12",
		"Metron<!-- editorial note -->ome: other-ref", "1<!-- editorial note -->. Text",
		"Normal prose <!-- editorial note --> with an inline comment",
	} {
		t.Run(text, func(t *testing.T) {
			f := followUp{id: "example", text: text, heading: "Open", line: 2}
			assertFollowUpIntake(t, text, f.body("DECISIONS.md", "https://example.com/acme/app/blob/1111111111111111111111111111111111111111/DECISIONS.md#L2"))
		})
	}
}

func TestFollowUpIntakePreservesAuthoredIssueEscapes(t *testing.T) {
	const prose = `\PR: Keep this backslash`
	assertFollowUpIntake(t, prose, prose+"\n\nAuthored explanation.\n\n<!-- metronome:follow-up example -->")
	assertFollowUpIntake(t, prose, prose+"\n\nFollow-up from [example](https://example.com).")
	assertFollowUpIntake(t, prose, prose+"\n\nFollow-up from [example](https://example.com).\n\n<!-- metronome:follow-up example -->")
}

func TestParseFollowUpsNarrowRule(t *testing.T) {
	const marker = "<!-- metronome:follow-up other -->"
	const good = "- Good <!-- metronome:follow-up ok -->\n"
	const html = "HTML comment"
	const malformed = "malformed follow-up marker"
	const setext = "setext heading"
	for _, tt := range []struct {
		name, offending string
		line            int
		reasons         []string
	}{
		{"commented-out bullet", "<!--\n- Disabled " + marker + "\n-->", 3, []string{html, malformed, html}},
		{"lone closer", "-->", 3, []string{html}},
		{"comment plus marker", "- Text <!-- note --> " + marker, 3, []string{malformed}},
		{"two markers", "- Text " + marker + "<!-- metronome:follow-up another -->", 3, []string{malformed}},
		{"trailing text", "- Text " + marker + " trailing", 3, []string{malformed}},
		{"nested bullet", "  - Nested " + marker, 3, []string{malformed}},
		{"continuation", "- First line\n  continuation " + marker, 4, []string{malformed}},
		{"paragraph", "Paragraph " + marker, 3, []string{malformed}},
		{"plus bullet", "+ Text " + marker, 3, []string{malformed}},
		{"split marker", "- Text <!-- metronome:follow-up\n  other -->", 3, []string{malformed, html}},
		{"HTML fence", "   ```html\n<!--\n   ```", 4, []string{html}},
		{"unclosed fence", "~~~html\n```\n- Fenced " + marker, 5, []string{malformed}},
		{"indented code", "    <!-- note -->", 3, []string{html}},
		{"setext equals", "Resolved\n========", 4, []string{setext}},
		{"setext dashes", "Resolved\n  --------", 4, []string{setext}},
		{"empty bullet", "- " + marker, 3, []string{malformed}},
		{"malformed ID", "- Text <!-- metronome:follow-up Bad ID -->", 3, []string{malformed}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items, notes := parseFollowUps("decisions.md", []byte("## Open\n"+good+tt.offending))
			var want []string
			for offset, reason := range tt.reasons {
				want = append(want, fmt.Sprintf(`decisions.md line %d: %s; nothing filed from Open section "Open" (line 1)`, tt.line+offset, reason))
			}
			if len(items) != 0 || !slices.Equal(notes, want) {
				t.Errorf("items = %+v, notes = %q; want no items and notes %q", items, notes, want)
			}
		})
	}

	for _, tt := range []struct {
		name, source, heading string
		line                  int
		notes                 []string
	}{
		{"single line star bullet", "## OPEN: questions\r\n*  Good <!--metronome:follow-up ok-->  \r\n  continuation\r\n", "OPEN: questions", 2, nil},
		{"indented close", "## Open\n" + good + "   ## Resolved\n- Closed " + marker, "Open", 2,
			[]string{"decisions.md line 4: follow-up marker other outside an Open section"}},
		{"indented open", "  ## Open ###\n" + good, "Open", 2, nil},
		{"four spaces is not a heading", "## Open\n    ## Resolved\n" + good, "Open", 3, nil},
		{"deeper heading stays inside Open", "## Open\n### Sub\n" + good, "Open", 3, nil},
		{"fence-like text in a comment cannot hide a later section", "<!--\n```html\n## Open: hidden\n-->\n## Open\n" + good, "Open", 6, nil},
		{"comment-like text in a fence cannot hide a later section", "```html\n<!--\n```\n## Open\n" + good, "Open", 5, nil},
		{"hidden heading cannot split a refused section", "## Open: refused\n<!--\n## Open: hidden\n- Hidden " + marker + "\n" +
			"- Still in refused section <!-- metronome:follow-up refused -->\n## Open\n" + good, "Open", 7,
			[]string{`decisions.md line 2: HTML comment; nothing filed from Open section "Open: refused" (line 1)`,
				`decisions.md line 4: malformed follow-up marker; nothing filed from Open section "Open: refused" (line 1)`}},
		{"only one section refused", "## Open: refused\n<!-- note -->\n## Open: accepted\n" + good, "Open: accepted", 4,
			[]string{`decisions.md line 2: HTML comment; nothing filed from Open section "Open: refused" (line 1)`}},
		{"marker in refused section still blocks duplicates", "## Open: refused\n<!-- note -->\n- Repeated " + marker + "\n## Open\n" + good + "- Repeated " + marker, "Open", 5,
			[]string{`decisions.md line 2: HTML comment; nothing filed from Open section "Open: refused" (line 1)`,
				"duplicate follow-up ID other: decisions.md line 3, decisions.md line 6"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items, notes := parseFollowUps("decisions.md", []byte(tt.source))
			want := []followUp{{id: "ok", text: "Good", heading: tt.heading, line: tt.line}}
			if !slices.Equal(items, want) || !slices.Equal(notes, tt.notes) {
				t.Errorf("items = %+v, notes = %q; want %+v and %q", items, notes, want, tt.notes)
			}
		})
	}
}
