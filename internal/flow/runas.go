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

func (e *Engine) SetRunAs(ctx context.Context, actor, requestID, workstream, identity string) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		ws := d.s.Workstreams[workstream]
		if ws == nil {
			return errUnknown("workstream", workstream)
		}
		if len(identity) > 256 || !utf8.ValidString(identity) || strings.TrimSpace(identity) != identity || strings.ContainsFunc(identity, unicode.IsControl) {
			return fail(CodeInvalid, "run identity must be UTF-8, at most 256 bytes, without controls or surrounding whitespace")
		}
		if ws.RunAs != identity {
			d.emit(EvWorkstreamRunAsSet, runAsSet{workstream, identity})
		}
		return nil
	})
}
