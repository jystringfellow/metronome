package github

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const followUpFixture = "## Open (2026-12-01): questions\n" +
	"- File the first question <!-- metronome:follow-up first -->\n" +
	"- Do not file an unmarked question\n" +
	"- Resolved: no issue needed\n" +
	"```md\n- Fenced example <!-- metronome:follow-up first -->\n```\n" +
	"### More questions\n" +
	"* File the second question\n  with more detail <!-- metronome:follow-up second -->\n" +
	"- Skip the existing open issue <!-- metronome:follow-up existing-open -->\n" +
	"- Skip the existing closed issue <!-- metronome:follow-up existing-closed -->\n" +
	"- Broken marker <!-- metronome:follow-up Bad ID -->\n" +
	"- Skip both copies <!-- metronome:follow-up duplicate -->\n" +
	"## Agent decision\n" +
	"- Skip this section <!-- metronome:follow-up non-open -->\n" +
	"- Second copy <!-- metronome:follow-up duplicate -->\n"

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
		unranked              bool
		wantCalls             []string
	}{
		{name: "files marked bullets only", wantCalls: append(slices.Clone(reads), writes...)},
		{name: "unranked project starts at one", unranked: true, wantCalls: append(slices.Clone(reads), writes...)},
		{name: "list failure", failAt: "list", wantErr: "list issues", wantCalls: reads[:4]},
		{name: "malformed issue page", failAt: "list-json", wantErr: "list issues", wantCalls: reads[:4]},
		{name: "malformed project page", failAt: "project-json", wantErr: "read project", wantCalls: reads},
		{name: "create failure", failAt: "create", wantErr: "file follow-up first", wantCalls: append(slices.Clone(reads), writes[:1]...)},
		{name: "later create failure", failAt: "create-second", wantErr: "already filed: acme/app#11", wantCalls: append(slices.Clone(reads), writes[:4]...)},
		{name: "add failure", failAt: "add", wantErr: "acme/app#11 (https://example.com/acme/app/issues/11) was filed for first but adding it to project acme/3 failed", wantCalls: append(slices.Clone(reads), writes[:2]...)},
		{name: "rank failure", failAt: "rank", wantErr: "acme/app#11 (https://example.com/acme/app/issues/11) was filed for first but setting Rank failed", wantCalls: append(slices.Clone(reads), writes[:3]...)},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
					return step("source", `{"type":"file","encoding":"base64","content":"`+base64.StdEncoding.EncodeToString([]byte(followUpFixture))+`"}`)
				case command == "api --paginate repos/"+repo+"/issues?direction=asc&per_page=100&sort=created&state=all":
					if tt.failAt == "list-json" {
						return step("list", issuePages+`{}`)
					}
					return step("list", issuePages)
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
						id, intent, line = "second", "File the second question with more detail", 9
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
			wantNotes := []string{
				"DECISIONS.md line 13: malformed follow-up marker",
				"DECISIONS.md line 16: follow-up marker non-open outside an Open section",
				"DECISIONS.md line 17: follow-up marker duplicate outside an Open section",
				"duplicate follow-up ID duplicate: DECISIONS.md line 14, DECISIONS.md line 17",
			}
			if !slices.Equal(report.Notes, wantNotes) {
				t.Errorf("notes = %q, want %q", report.Notes, wantNotes)
			}
			if tt.wantErr == "" && (len(report.Filed) != 2 || report.Filed[0].ID != "first" || report.Filed[1].ID != "second") {
				t.Errorf("filed = %+v, want first and second", report.Filed)
			}
		})
	}
}

func assertFollowUpIntake(t *testing.T, wantIntent, body string) {
	t.Helper()
	issues := []Issue{{Number: 1, Title: "Follow-up", Body: body, Assignees: []string{"pat"}}}
	items, notes, err := IssueBacklogWithNotes("acme/app", "", issues, nil, "", nil)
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
			source := "## Open\n- " + text + " <!-- metronome:follow-up example -->\n"
			followUps, notes := parseFollowUps("DECISIONS.md", []byte(source))
			if len(followUps) != 1 || len(notes) != 0 {
				t.Fatalf("parsed %+v, notes %v", followUps, notes)
			}
			assertFollowUpIntake(t, text, followUps[0].body("DECISIONS.md", "https://example.com/acme/app/blob/1111111111111111111111111111111111111111/DECISIONS.md#L2"))
		})
	}
}

func TestFollowUpIntakePreservesAuthoredIssueEscapes(t *testing.T) {
	const prose = `\PR: Keep this backslash`
	assertFollowUpIntake(t, prose, prose+"\n\nAuthored explanation.\n\n<!-- metronome:follow-up example -->")
	assertFollowUpIntake(t, prose, prose+"\n\nFollow-up from [example](https://example.com).")
	assertFollowUpIntake(t, prose, prose+"\n\nFollow-up from [example](https://example.com).\n\n<!-- metronome:follow-up example -->")
}

func TestParseFollowUpsRejectsMisplacedMarkers(t *testing.T) {
	const source = "# Notes\r\n## OPEN: questions\r\n" +
		"- No text after marker <!-- metronome:follow-up middle --> trailing\r\n" +
		"- Empty follows\r\n\r\n- <!-- metronome:follow-up empty -->\r\n" +
		"- Unmarked parent\r\n  - Nested <!-- metronome:follow-up nested -->\r\n" +
		"Paragraph <!-- metronome:follow-up paragraph -->\r\n" +
		"- More than one <!-- metronome:follow-up one --><!-- metronome:follow-up two -->\r\n" +
		"~~~~md\r\n~~~\r\n- Fenced <!-- metronome:follow-up ok -->\r\n~~~~\r\n" +
		"+ Keep this\r\n  text <!-- metronome:follow-up\r\n   ok -->\r\n"
	items, notes := parseFollowUps("decisions.md", []byte(source))
	if len(items) != 1 || items[0] != (followUp{id: "ok", text: "Keep this text", heading: "OPEN: questions", line: 15}) {
		t.Errorf("items = %+v", items)
	}
	want := []string{"line 3:", "line 6:", "line 8:", "line 9:", "line 10:", "line 10:"}
	if len(notes) != len(want) {
		t.Fatalf("notes = %q, want locations %q", notes, want)
	}
	for i, location := range want {
		if !strings.Contains(notes[i], location) || !strings.Contains(notes[i], "malformed") {
			t.Errorf("note %q did not report a malformed marker at %q", notes[i], location)
		}
	}
}
