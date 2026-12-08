package cli

import (
	"io"
	"strings"
)

type runTokenOutput struct {
	out     io.Writer
	token   string
	tokens  []string
	redact  func(string) string
	pending string
}

func (w *runTokenOutput) Write(p []byte) (int, error) {
	text := w.pending + string(p)
	tokens := append([]string{}, w.tokens...)
	if w.token != "" {
		tokens = append(tokens, w.token)
	}
	for _, token := range tokens {
		if token != "" {
			text = strings.ReplaceAll(text, token, "[REDACTED]")
		}
	}
	end := len(text)
	for _, token := range tokens {
		for n := min(len(token)-1, len(text)); n > 0; n-- {
			if strings.HasSuffix(text, token[:n]) {
				end = min(end, len(text)-n)
				break
			}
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
		return w.redact(value)
	}
	return value
}
