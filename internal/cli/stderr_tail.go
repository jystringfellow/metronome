package cli

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"
)

const stderrLineLimit = 4 * 1024

var privateKeyMarker = regexp.MustCompile(`-----(BEGIN|END) [A-Z ]*PRIVATE KEY-----`)

type stderrTail struct {
	unsafe            func(string) bool
	token, candidate  string
	pending           []byte
	inBlock, disabled bool
}

func (tail *stderrTail) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 && !tail.disabled {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if len(line) > stderrLineLimit-len(tail.pending) {
			tail.disabled, tail.pending, tail.candidate = true, nil, ""
			break
		}
		tail.pending = append(tail.pending, line...)
		if complete {
			tail.line(string(tail.pending))
			tail.pending = tail.pending[:0]
		}
		data = rest
	}
	return size, nil
}

func (tail *stderrTail) line(line string) {
	drop := (tail.unsafe != nil && tail.unsafe(line)) || tail.inBlock || !utf8.ValidString(line) || (tail.token != "" && strings.Contains(line, tail.token))
	for _, marker := range privateKeyMarker.FindAllStringSubmatch(line, -1) {
		drop = true
		tail.inBlock = marker[1] == "BEGIN"
	}
	if strings.TrimSpace(line) == "" {
		return
	}
	if drop {
		tail.candidate = ""
	} else {
		tail.candidate = line
	}
}

func (tail *stderrTail) finish() string {
	if len(tail.pending) > 0 {
		tail.line(string(tail.pending))
		tail.pending = nil
	}
	if tail.inBlock || tail.disabled {
		return ""
	}
	return tail.candidate
}
