package cli

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const maxPRSummary = 8192

func capPRText(text string, limit int, marker string) string {
	if len(text) <= limit {
		return text
	}
	end := limit - len(marker)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + marker
}

func cleanPRText(text string) string {
	return strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(cleanSourceText(strings.ToValidUTF8(text, "�")))
}

func quotePRText(text string) string {
	longest, current := 2, 0
	for _, char := range text {
		if char == '`' {
			current++
			longest = max(longest, current)
		} else {
			current = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	return fence + "\n" + text + "\n" + fence + "\n\n"
}

func prTitle(b brief) string {
	title := strings.TrimSpace(sourceMetadata(cleanPRText(b.Slice.Title)))
	if title == "" {
		return b.Slice.ID
	}
	return capPRText(b.Slice.ID+": "+strings.ReplaceAll(title, "@", "＠"), 200, "…")
}

func prBody(b brief, branch, summary, footer string) string {
	quote := func(text string, limit int) string {
		return quotePRText(capPRText(cleanPRText(text), limit, "\n[truncated]"))
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Slice %s of item %s, delivered by run %s.\n\n", b.Slice.ID, b.Item.ID, b.Claim.RunID)
	body.WriteString("Item (quoted from the backlog source):\n")
	body.WriteString(quotePRText(capPRText(cleanPRText(b.Item.Ref), 500, "\n[truncated]") + "\n" + capPRText(cleanPRText(b.Item.Title), 500, "\n[truncated]")))
	body.WriteString("Slice (quoted from the backlog source):\n")
	body.WriteString(quote(b.Slice.Title, 500))
	body.WriteString("Acceptance criteria (quoted from the backlog source):\n")
	tail := "Branch:\n" + quote(branch, 256) + "Summary (written by the runner, quoted):\n"
	if strings.TrimSpace(summary) == "" {
		tail += "The run wrote no summary.\n\n"
	} else {
		tail += quote(summary, maxPRSummary)
	}
	criteria := ""
	if len(b.Slice.Criteria) == 0 {
		criteria = "none given"
	}
	for index, criterion := range b.Slice.Criteria {
		next := criteria + "- " + capPRText(cleanPRText(criterion), 1000, "\n[truncated]") + "\n"
		if index >= 50 || body.Len()+len(quotePRText(next))+len(tail)+100 > 60000 {
			criteria += fmt.Sprintf("[%d more criteria not shown]", len(b.Slice.Criteria)-index)
			break
		}
		criteria = next
	}
	body.WriteString(quotePRText(criteria))
	body.WriteString(tail)
	return body.String() + footer
}
