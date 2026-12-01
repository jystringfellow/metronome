package flow

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

type runAsSet struct {
	Workstream string `json:"workstream"`
	RunAs      string `json:"run_as"`
}

// ValidIdentity reports whether the string meets the identity format, which allows an empty string.
func ValidIdentity(s string) bool {
	return len(s) <= 256 && utf8.ValidString(s) && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

func (e *Engine) SetRunAs(ctx context.Context, actor, requestID, workstream, identity string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		if !ValidIdentity(identity) {
			return fail(CodeInvalid, "run identity must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if ws.RunAs != identity {
			d.emit(EvWorkstreamRunAsSet, runAsSet{workstream, identity})
		}
		return nil
	})
}
