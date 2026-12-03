package github

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
)

var (
	bodyComment  = regexp.MustCompile(`(?s)<!--.*?-->`)
	bodyHeading  = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	bodyList     = regexp.MustCompile(`^(?:[-*+]|[0-9]+[.)])\s+(.*)$`)
	bodyCheckbox = regexp.MustCompile(`^\[[ xX]\]\s+(.*)$`)
)

type bodyLine struct {
	raw, trimmed        string
	inFence, opensFence bool
}

func scanBody(text string) []bodyLine {
	var lines []bodyLine
	fence := ""
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		entry := bodyLine{raw: raw, trimmed: line, inFence: fence != ""}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			marker := line[:1]
			length := len(line) - len(strings.TrimLeft(line, marker))
			if fence == "" {
				if marker != "`" || !strings.Contains(line[length:], "`") {
					fence = line[:length]
					entry.inFence, entry.opensFence = true, true
				}
			} else {
				if strings.HasPrefix(line, fence) && strings.TrimSpace(line[length:]) == "" {
					fence = ""
				}
			}
		}
		lines = append(lines, entry)
	}
	return lines
}

func bodyLines(body string) []string {
	var lines []string
	for _, line := range scanBody(bodyComment.ReplaceAllString(strings.ReplaceAll(body, "\r\n", "\n"), "")) {
		if line.opensFence {
			lines = append(lines, "")
		} else if !line.inFence {
			lines = append(lines, line.trimmed)
		}
	}
	return lines
}

func refLine(line string) string {
	key, value, ok := strings.Cut(line, ":")
	fields := strings.Fields(value)
	if ok && strings.EqualFold(key, "Metronome") && len(fields) == 1 {
		return fields[0]
	}
	return ""
}

func bodyRef(body string) string {
	for _, line := range bodyLines(body) {
		if ref := refLine(line); ref != "" {
			return ref
		}
	}
	return ""
}

func isPRLine(line string) bool {
	key, _, ok := strings.Cut(line, ":")
	return ok && strings.EqualFold(key, "PR")
}

func afterLine(line string) string {
	key, value, ok := strings.Cut(line, ":")
	fields := strings.Fields(value)
	if ok && strings.EqualFold(key, "After") && len(fields) == 1 {
		return fields[0]
	}
	return ""
}

func bodyAfter(body string) []string {
	var refs []string
	for _, line := range bodyLines(body) {
		if ref := afterLine(line); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

func bodyPRs(body string) ([]string, error) {
	var refs []string
	for _, line := range bodyLines(body) {
		if !isPRLine(line) {
			continue
		}
		_, value, _ := strings.Cut(line, ":")
		repo, number, err := ParsePRRef(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("invalid PR: line %q: %w", line, err)
		}
		refs = append(refs, FormatPRRef(repo, number))
	}
	return flow.NormalisePRs(refs)
}

func acceptanceSection(lines []string) (int, int) {
	for index, line := range lines {
		heading := bodyHeading.FindStringSubmatch(line)
		if heading == nil || !strings.EqualFold(strings.TrimSpace(strings.TrimSuffix(heading[2], ":")), "Acceptance criteria") {
			continue
		}
		for end := index + 1; end < len(lines); end++ {
			next := bodyHeading.FindStringSubmatch(lines[end])
			if next != nil && len(next[1]) <= len(heading[1]) {
				return index, end
			}
		}
		return index, len(lines)
	}
	return -1, -1
}

func bodyIntent(body string) string {
	lines := bodyLines(body)
	start, end := acceptanceSection(lines)
	var paragraph []string
	list := false
	for index, line := range lines {
		if line == "" || bodyHeading.MatchString(line) || refLine(line) != "" || isPRLine(line) || afterLine(line) != "" || (index >= start && index < end) || bodyList.MatchString(line) {
			if len(paragraph) > 0 {
				break
			}
			list = bodyList.MatchString(line)
			continue
		}
		if !list {
			paragraph = append(paragraph, line)
		}
	}
	intent := strings.Join(strings.Fields(strings.Join(paragraph, " ")), " ")
	return CapIntent(intent)
}

func CapIntent(intent string) string {
	runes := []rune(intent)
	if len(runes) > 500 {
		intent = string(runes[:499])
		if last := strings.LastIndex(intent, " "); last > 0 && runes[499] != ' ' {
			intent = intent[:last]
		}
		intent = strings.TrimSpace(intent) + "…"
	}
	return intent
}

func detailLineEndings(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

func CleanDetails(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, detailLineEndings(text)))
}

func CapDetails(text string) string {
	text = CleanDetails(text)
	runes := []rune(text)
	if len(runes) <= 4000 {
		return text
	}
	const breaks = " \t\n"
	cut := string(runes[:3999])
	if !strings.ContainsRune(breaks, runes[3998]) && !strings.ContainsRune(breaks, runes[3999]) {
		if last := strings.LastIndexAny(cut, breaks); last >= 0 {
			cut = cut[:last]
		}
	}
	return strings.TrimRight(cut, breaks) + "…"
}

func bodyDetails(body string) string {
	scanned := scanBody(bodyComment.ReplaceAllString(detailLineEndings(body), ""))
	outside := make([]string, len(scanned))
	for index, line := range scanned {
		if !line.inFence {
			outside[index] = line.trimmed
		}
	}
	start, end := acceptanceSection(outside)
	var lines []string
	blank := false
	for index, line := range scanned {
		if index >= start && index < end {
			continue
		}
		if !line.inFence && (refLine(line.trimmed) != "" || isPRLine(line.trimmed) || afterLine(line.trimmed) != "") {
			continue
		}
		outsideBlank := !line.inFence && line.trimmed == ""
		if !blank || !outsideBlank {
			lines = append(lines, strings.TrimRightFunc(line.raw, unicode.IsSpace))
		}
		blank = outsideBlank
	}
	return CapDetails(strings.Join(lines, "\n"))
}

func bodyCriteria(body string) []string {
	lines := bodyLines(body)
	start, end := acceptanceSection(lines)
	if start >= 0 {
		lines = lines[start+1 : end]
	}
	criteria := []string{}
	continuing := false
	for _, line := range lines {
		match := bodyList.FindStringSubmatch(line)
		if match != nil {
			checkbox := bodyCheckbox.FindStringSubmatch(match[1])
			continuing = start >= 0 || checkbox != nil
			if continuing {
				text := match[1]
				if checkbox != nil {
					text = checkbox[1]
				}
				criteria = append(criteria, strings.Join(strings.Fields(text), " "))
			}
		} else if line == "" || bodyHeading.MatchString(line) || refLine(line) != "" || isPRLine(line) || afterLine(line) != "" {
			continuing = false
		} else if continuing {
			criteria[len(criteria)-1] += " " + strings.Join(strings.Fields(line), " ")
		}
	}
	return criteria
}
