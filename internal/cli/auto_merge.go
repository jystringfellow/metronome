package cli

import (
	"context"
	"net/url"

	"github.com/jystringfellow/metronome/internal/api"
)

func (a *app) mergeVeto(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "veto" {
		return usagef("usage: merge veto [--clear] SLICE [--reason TEXT]")
	}
	var id, reason string
	clear, hasReason := false, false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--clear":
			if clear {
				return usagef("duplicate --clear")
			}
			clear = true
		case "--reason":
			if hasReason || i+1 == len(args) {
				return usagef("--reason requires text")
			}
			hasReason = true
			i++
			reason = args[i]
		default:
			if id != "" || args[i] == "" || args[i][0] == '-' {
				return usagef("merge veto needs exactly one slice")
			}
			id = args[i]
		}
	}
	if id == "" || (clear && hasReason) || (!clear && reason == "") {
		return usagef("usage: merge veto [--clear] SLICE [--reason TEXT]")
	}
	path := "/v1/slices/" + url.PathEscape(id) + "/auto-merge/veto"
	if clear {
		return a.post(ctx, path+"/clear", nil)
	}
	return a.post(ctx, path, api.AutoMergeVetoRequest{Reason: reason})
}
