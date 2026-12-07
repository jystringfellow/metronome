package github

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

func CleanPRText(text string) string {
	text = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return '�'
		}
		return r
	}, strings.ReplaceAll(strings.ToValidUTF8(text, "�"), "\r\n", "\n"))
	return strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(text)
}
func capCriteriaText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	end := n - len("\n[truncated]")
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "\n[truncated]"
}
func QuotePRText(text string) string {
	longest, current := 2, 0
	for _, r := range text {
		if r == '`' {
			current++
			longest = max(longest, current)
		} else {
			current = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	return fence + "\n" + text + "\n" + fence + "\n\n"
}
func CriteriaSection(criteria []string, revision int64) string {
	title := "Acceptance criteria (quoted from the backlog source):\n"
	if revision > 0 {
		title = fmt.Sprintf("Acceptance criteria (revision %d; quoted):\n", revision)
	}
	text := ""
	if len(criteria) == 0 {
		text = "none given"
	}
	for i, c := range criteria {
		next := "- " + capCriteriaText(CleanPRText(c), 1000) + "\n"
		if i >= 50 || len(text)+len(next) > 28000 {
			text += fmt.Sprintf("[%d more criteria not shown]", len(criteria)-i)
			break
		}
		text += next
	}
	return title + QuotePRText(text)
}

// RewriteCriteria rewrites only a byte-exact generated section whose old text is known.
// The surrounding generated structure and unique match keep hand edits intact.
func RewriteCriteria(body, sliceID string, old []string, oldRevision int64, current []string, revision int64) (string, bool) {
	if !strings.HasPrefix(body, "Slice "+sliceID+" of item ") {
		return body, false
	}
	_, rest, ok := strings.Cut(body, "\n\n")
	if !ok {
		return body, false
	}
	rest, ok = strings.CutPrefix(rest, "Item (quoted from the backlog source):\n")
	if !ok {
		return body, false
	}
	rest, ok = afterGeneratedQuote(rest)
	if !ok {
		return body, false
	}
	rest, ok = strings.CutPrefix(rest, "Slice (quoted from the backlog source):\n")
	if !ok {
		return body, false
	}
	rest, ok = afterGeneratedQuote(rest)
	if !ok {
		return body, false
	}
	before := CriteriaSection(old, oldRevision)
	tail, ok := strings.CutPrefix(rest, before)
	if !ok && oldRevision > 0 {
		// Recognize sections generated before owner revisions had their own title.
		legacy := strings.Replace(before, fmt.Sprintf("revision %d; quoted", oldRevision), fmt.Sprintf("revision %d; quoted from the backlog source", oldRevision), 1)
		tail, ok = strings.CutPrefix(rest, legacy)
	}
	if !ok || !strings.HasPrefix(tail, "Branch:\n") {
		return body, false
	}
	offset := len(body) - len(rest)
	return body[:offset] + CriteriaSection(current, revision) + tail, true
}

// Walk whole fenced blocks so a generated-looking header inside source text is never a section.
func afterGeneratedQuote(text string) (string, bool) {
	fence, rest, ok := strings.Cut(text, "\n")
	if !ok || len(fence) < 3 || strings.Trim(fence, "`") != "" {
		return "", false
	}
	for {
		line, tail, ok := strings.Cut(rest, "\n")
		if !ok {
			return "", false
		}
		if line == fence {
			return strings.CutPrefix(tail, "\n")
		}
		rest = tail
	}
}
