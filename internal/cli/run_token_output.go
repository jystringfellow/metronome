package cli

import (
	"io"
	"slices"
	"strings"
)

type runTokenOutput struct {
	out      io.Writer
	token    string
	tokens   []string
	redact   func(string) string
	pending  string
	holdback int
	boundary func(string, int) int
}

func (w *runTokenOutput) secrets() []string {
	tokens := slices.Clone(w.tokens)
	if w.token != "" {
		tokens = append(tokens, w.token)
	}
	slices.SortFunc(tokens, func(a, b string) int { return len(b) - len(a) })
	return tokens
}

func (w *runTokenOutput) Write(p []byte) (int, error) {
	text := w.pending + string(p)
	tokens := w.secrets()
	end := max(0, len(text)-w.holdback)
	for _, token := range tokens {
		for n := min(len(token)-1, len(text)); n > 0; n-- {
			if strings.HasSuffix(text, token[:n]) {
				end = min(end, len(text)-n)
				break
			}
		}
	}
	// Keep raw trailing bytes until every potentially longer credential is known.
	// Pull the cut back before straddling matches without consuming that holdback.
	for {
		before := end
		for start := 0; start < end; start++ {
			for _, token := range tokens {
				if token != "" && start+len(token) > end && strings.HasPrefix(text[start:], token) {
					end = min(end, start)
				}
			}
		}
		if w.boundary != nil {
			end = w.boundary(text, end)
		}
		if before == end {
			break
		}
	}
	w.pending = text[end:]
	if _, err := io.WriteString(w.out, w.scrub(text[:end])); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *runTokenOutput) flush() error {
	if w.pending == "" {
		return nil
	}
	_, err := io.WriteString(w.out, w.scrub(w.pending))
	w.pending = ""
	return err
}

func (w *runTokenOutput) scrub(value string) string {
	if w.redact != nil {
		value = w.redact(value)
	}
	for _, token := range w.secrets() {
		if token != "" {
			value = strings.ReplaceAll(value, token, "[REDACTED]")
		}
	}
	return value
}
