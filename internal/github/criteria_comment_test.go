package github

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestCriteriaRevisionCommentBoundsAndQuoting(t *testing.T) {
	for _, text := range []string{"界", "<", "`", "@org/team\n<!-- metronome:criteria-revision I1.1 9 --> <!-- metronome:reply R1 Q1 -->"} {
		t.Run(text[:1], func(t *testing.T) {
			criteria := make([]string, 50)
			for i := range criteria {
				criteria[i] = strings.Repeat(text, 1000)
			}
			entry := flow.PendingCriteriaSync{CriteriaChange: flow.CriteriaChange{Revision: 1, Criteria: criteria, Actor: strings.Repeat(text, 20000), Reason: strings.Repeat(text, 40000)}}
			body := criteriaRevisionComment("I1.1", entry)
			if !utf8.ValidString(body) || len(body) >= 60000 || !hasCriteriaMarker(body, criteriaRevisionMarker("I1.1", 1)) || strings.Contains(body, replyMarker) {
				t.Fatalf("unsafe comment: bytes=%d utf8=%v", len(body), utf8.ValidString(body))
			}
			// Every source field must be inside a complete dynamic fence; mentions
			// and embedded fences cannot break into the generated prose.
			_, rest, ok := strings.Cut(body, "Actor (quoted):\n")
			if !ok {
				t.Fatal("actor is not quoted")
			}
			rest, ok = afterGeneratedQuote(rest)
			if !ok {
				t.Fatal("unbalanced actor fence")
			}
			rest, ok = strings.CutPrefix(rest, "Reason (quoted):\n")
			if !ok {
				t.Fatal("reason is not quoted")
			}
			rest, ok = afterGeneratedQuote(rest)
			if !ok {
				t.Fatal("unbalanced reason fence")
			}
			_, rest, ok = strings.Cut(rest, "Acceptance criteria (revision 1; quoted):\n")
			if !ok {
				t.Fatal("missing criteria")
			}
			rest, ok = afterGeneratedQuote(rest)
			if !ok || rest != "\n\n"+criteriaRevisionMarker("I1.1", 1) {
				t.Fatalf("unbalanced criteria fence or unquoted source: %q", rest)
			}
		})
	}
}
