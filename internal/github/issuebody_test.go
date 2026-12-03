package github

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBodyDetails(t *testing.T) {
	const problem = "Intake keeps only:\n- the first paragraph\n  - not nested bullets"
	const proposal = "## Proposal\nKeep the full text.\n\n```json\n  {\"keep\": true}\n\n\nPR: acme/app#9\nMetronome: CODE\nAfter: #9\n## Acceptance criteria\n```"
	const prose = "After: the release ships, revisit this.\nMetronome: makes this easier."
	const body = problem + "\n\n" + proposal + "\n\nPR: acme/app#3\nMetronome: MET-1\nAfter: #2\n<!-- hidden -->\n\n\n" + prose + "\n\n## Acceptance criteria\n- [ ] one\n~~~\n## Not the end\n~~~\n## Notes\nkept  "
	const want = problem + "\n\n" + proposal + "\n\n" + prose + "\n\n## Notes\nkept"
	if got := bodyDetails(body); got != want {
		t.Fatalf("details:\n%s\nwant:\n%s", got, want)
	}
	prs, err := bodyPRs(body)
	if err != nil || !slices.Equal(prs, []string{"acme/app#3"}) || bodyRef(body) != "MET-1" || !slices.Equal(bodyAfter(body), []string{"#2"}) || !slices.Equal(bodyCriteria(body), []string{"one"}) {
		t.Fatalf("PRs %v (%v), ref %q, after %v, criteria %v", prs, err, bodyRef(body), bodyAfter(body), bodyCriteria(body))
	}
	if got := bodyDetails("\x1bProblem  \r\r  - text\r\n~~~\r\n After: #9  "); got != "Problem\n\n  - text\n~~~\n After: #9" {
		t.Fatalf("details with lone CR and an open fence: %q", got)
	}
}

func TestCleanDetails(t *testing.T) {
	if got := CleanDetails(" \tHello\x1b\r\nthere\r\t界\u0085\xff \n"); got != "Hello\nthere\n\t界�" {
		t.Fatalf("cleaned details: %q", got)
	}
}

func TestCapDetails(t *testing.T) {
	prefix := strings.Repeat("界", 3997)
	for _, test := range []struct{ name, input, want string }{
		{"exact", prefix + " 日本", prefix + " 日本"},
		{"over by one", prefix + " 日本語", prefix + "…"},
		{"inside a word after newline", prefix + "\n日本語", prefix + "…"},
		{"inside a word after tab", prefix + "\t日本語", prefix + "…"},
		{"cut at a word boundary", prefix + "日本 語", prefix + "日本…"},
		{"no whitespace", strings.Repeat("界", 5000), strings.Repeat("界", 3999) + "…"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := CapDetails(test.input); got != test.want || !utf8.ValidString(got) || utf8.RuneCountInString(got) > 4000 {
				t.Fatalf("capped details: %d runes, want %d; match %t, valid UTF-8 %t", utf8.RuneCountInString(got), utf8.RuneCountInString(test.want), got == test.want, utf8.ValidString(got))
			}
		})
	}
}

func TestBodyRef(t *testing.T) {
	for body, want := range map[string]string{
		"Metronome: MET-17":                             "MET-17",
		"  metronome:  MET-17  ":                        "MET-17",
		"```\nMetronome: other\n```":                    "",
		"Text Metronome: MET-17":                        "",
		"Metronome: first\nMetronome: second":           "first",
		"<!-- Metronome: hidden -->\nMetronome: MET-17": "MET-17",
	} {
		if got := bodyRef(body); got != want {
			t.Errorf("%q: %q != %q", body, got, want)
		}
	}
}

func TestBodyIntent(t *testing.T) {
	for body, want := range map[string]string{
		"": "", "# Title\nText here": "Text here",
		"<!-- template -->\r\nFirst line\r\nsecond line\r\n\r\nNext": "First line second line",
		"Metronome: MET-17\nFirst paragraph":                         "First paragraph",
		"- [ ] one\n  continuation\n\nText here":                     "Text here",
		"## Acceptance criteria\n- one\n## Why\nText here":           "Text here",
		"~~~md\nIgnore me\n~~~\nText here":                           "Text here",
	} {
		if got := bodyIntent(body); got != want {
			t.Errorf("%q: %q != %q", body, got, want)
		}
	}
	long := bodyIntent(strings.Repeat("word ", 120))
	if utf8.RuneCountInString(long) > 500 || !strings.HasSuffix(long, "word…") {
		t.Fatal(long)
	}
}

func TestBodyCriteria(t *testing.T) {
	for _, test := range []struct {
		body string
		want []string
	}{
		{"- [ ] elsewhere\n## Acceptance criteria\n- one\n  more text\n1. two\n  - [x] nested\n### Detail\n+ three\n## Other\n- not included", []string{"one more text", "two", "nested", "three"}},
		{"### Acceptance Criteria:\n1) criterion", []string{"criterion"}},
		{"- [ ] one\n* [x] two\n  wrapped\n- not a task\n```\n- [ ] hidden\n```", []string{"one", "two wrapped"}},
		{"Prose only", []string{}},
	} {
		if got := bodyCriteria(test.body); !slices.Equal(got, test.want) {
			t.Errorf("%q: %v != %v", test.body, got, test.want)
		}
	}
}

func TestBodyPreservesRefAndCriteriaAfterMarkdown(t *testing.T) {
	for _, test := range []struct {
		name, prefix, intent string
	}{
		{"inline comment opener", "Strip `<!--` from templates.", "Strip `<!--` from templates."},
		{"fenced comment opener", "```html\n<!--\n```\nKeep the template.", "Keep the template."},
		{"inline backtick span", "```go``` is the language.", "```go``` is the language."},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := test.prefix + "\n\nMetronome: MET-17\n\n## Acceptance criteria\n- Preserve the record."
			if got := bodyRef(body); got != "MET-17" {
				t.Errorf("ref = %q, want MET-17", got)
			}
			if got := bodyCriteria(body); !slices.Equal(got, []string{"Preserve the record."}) {
				t.Errorf("criteria = %v, want [Preserve the record.]", got)
			}
			if got := bodyIntent(body); got != test.intent {
				t.Errorf("intent = %q, want %q", got, test.intent)
			}
		})
	}
}
