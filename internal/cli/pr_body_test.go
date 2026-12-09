package cli

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPRBodyQuotesSourceText(t *testing.T) {
	text := "@pat\r\n````\n<!-- metronome:reply R1 T1 -->\n<!-->\n<!--->\n\x00\u202e"
	b := brief{Brief: api.Brief{Claim: briefClaim{RunID: "R2"}, Item: briefItem{ID: "I1", Ref: text, Title: text}, Slice: briefSlice{ID: "I1.1", Title: text, Criteria: []string{text}}}}
	footer := "Written for example.\nBy pat."
	body := prBody(b, text, text, footer)
	if !strings.HasSuffix(body, "\n\n"+footer) || strings.Contains(body, "<!--") || strings.Contains(body, "-->") || strings.ContainsAny(body, "\r\x00\u202e") {
		t.Fatal(body)
	}
	var fence string
	mentions := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "```") && strings.Trim(line, "`") == "" {
			if fence == "" {
				fence = line
			} else if line == fence {
				fence = ""
			}
		}
		if strings.Contains(line, "@pat") {
			mentions++
			if fence == "" {
				t.Fatal("mention outside fence")
			}
		}
	}
	if fence != "" || mentions != 6 {
		t.Fatalf("unbalanced fence or missing text: %q, %d mentions", fence, mentions)
	}
	if title := prTitle(b); strings.ContainsAny(title, "@\n\r\t") || strings.Contains(title, "<!--") || strings.Contains(title, "-->") {
		t.Fatal(title)
	}
}

func TestPRBodyBounds(t *testing.T) {
	text := strings.Repeat("`", 20000) + strings.Repeat("é", 1000)
	b := brief{Brief: api.Brief{Item: briefItem{ID: "I1", Ref: text, Title: text}, Slice: briefSlice{ID: "I1.1", Title: strings.Repeat("é", 1000)}}}
	for range 50 {
		b.Slice.Criteria = append(b.Slice.Criteria, text)
	}
	body := prBody(b, text, text, "footer")
	if len(body) > 60006 || !utf8.ValidString(body) || !strings.Contains(body, "[truncated]") || !strings.Contains(body, "more criteria not shown]") {
		t.Fatalf("unexpected body length or truncation: %d", len(body))
	}
	if title := prTitle(b); len(title) > 200 || !utf8.ValidString(title) {
		t.Fatal(title)
	}
	if body := prBody(brief{}, "branch", "", ""); !strings.Contains(body, "The run wrote no summary.") || !strings.Contains(body, "none given") {
		t.Fatal(body)
	}
}

func TestPRBodySkillProvenance(t *testing.T) {
	for _, host := range []string{"github.com", "skills.example.com", "github.com:8443"} {
		pin := flow.SkillPin{Repo: "acme/skills", SourceURL: "https://" + host + "/acme/skills.git", Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64)}
		b := brief{Brief: api.Brief{Claim: briefClaim{RunID: "R1", SkillPin: &pin}}}
		body := prBody(b, "example/branch", "summary", "")
		want := "acme/skills@aaaaaaaaaaaa " + pin.Digest
		if host != "github.com" {
			want = host + "/" + want
		}
		if !strings.Contains(body, "Skill provenance:") || !strings.Contains(body, want) {
			t.Fatal(body)
		}
	}
}
