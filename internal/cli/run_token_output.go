package cli

import (
	"io"
	"strings"
)

type runTokenOutput struct {
	out     io.Writer
	token   string
	pending string
}

func (w *runTokenOutput) Write(p []byte) (int, error) {
	text := strings.ReplaceAll(w.pending+string(p), w.token, "[REDACTED]")
	end := len(text)
	// Keep only a possible partial token across writes so child output can still stream.
	for n := min(len(w.token)-1, len(text)); n > 0; n-- {
		if strings.HasSuffix(text, w.token[:n]) {
			end -= n
			break
		}
	}
	w.pending = text[end:]
	if _, err := io.WriteString(w.out, text[:end]); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *runTokenOutput) flush() error {
	if w.pending == "" {
		return nil
	}
	_, err := io.WriteString(w.out, w.pending)
	w.pending = ""
	return err
}
