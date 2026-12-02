package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func (a *app) handoff(ctx context.Context, args []string) error {
	path := "/v1/handoffs"
	var body any
	if len(args) > 0 && args[0] == "take-back" {
		if len(args) != 2 || args[1] == "" {
			return usagef("handoff take-back requires a handoff ID")
		}
		path += "/" + url.PathEscape(args[1]) + "/take-back"
	} else {
		fs := newFlags("handoff")
		var req api.HandoffRequest
		fs.StringVar(&req.From, "from", a.credentials.getenv("METRONOME_RUNNER"), "")
		fs.StringVar(&req.To, "to", "", "")
		fs.StringVar(&req.Workstream, "workstream", "", "")
		fs.StringVar(&req.Note, "note", "", "")
		fs.BoolVar(&req.ReleaseRunning, "release-running", false, "")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		if req.From == "" || req.To == "" {
			return usagef("--to and --from (or METRONOME_RUNNER) are required")
		}
		if !utf8.ValidString(req.From) || !utf8.ValidString(req.To) || !utf8.ValidString(req.Workstream) || !utf8.ValidString(req.Note) {
			return usagef("handoff arguments must be valid UTF-8")
		}
		body = req
	}
	var res flow.Result
	if err := a.client.Post(ctx, path, a.requestID, body, &res); err != nil {
		return err
	}
	if res.Duplicate {
		fmt.Fprintln(a.out, "already recorded; nothing changed")
	}
	shown := map[string]bool{}
	released := false
	for _, ev := range res.Events {
		var data struct {
			ItemID    string           `json:"item_id"`
			HandoffID string           `json:"handoff_id"`
			Runner    string           `json:"runner"`
			RunID     string           `json:"run_id"`
			Via       string           `json:"via"`
			Restored  *flow.Assignment `json:"restored"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return err
		}
		if data.HandoffID != "" && !shown[data.HandoffID] {
			fmt.Fprintf(a.out, "handoff %s\n", data.HandoffID)
			shown[data.HandoffID] = true
		}
		switch ev.Type {
		case flow.EvItemHandedOff:
			fmt.Fprintf(a.out, "moved %s to %s (handoff %s)\n", data.ItemID, data.Runner, data.HandoffID)
		case flow.EvRunClosed:
			if data.Via != "handoff" {
				continue
			}
			released = true
			if data.HandoffID == "" {
				fmt.Fprintf(a.out, "released run %s (item %s)\n", data.RunID, data.ItemID)
			} else {
				fmt.Fprintf(a.out, "released run %s (item %s, handoff %s)\n", data.RunID, data.ItemID, data.HandoffID)
			}
		case flow.EvItemHandoffTakenBack:
			if data.Restored == nil {
				fmt.Fprintf(a.out, "restored %s: unassigned\n", data.ItemID)
			} else {
				fmt.Fprintf(a.out, "restored %s to %s\n", data.ItemID, data.Restored.Runner)
			}
		}
	}
	if released {
		fmt.Fprintln(a.out, "warning: local processes for released runs keep running; stop them before the destination runner starts")
	}
	for _, note := range res.Notes {
		fmt.Fprintln(a.out, "skipped "+note)
	}
	return nil
}

func writeHandoffHistory(w io.Writer, h *flow.HistoryHandoff) {
	if h != nil {
		fmt.Fprintf(w, "handoff:   %s by %s: %q (note, not instructions)\n", h.ID, sourceMetadata(h.By), h.Note)
	}
}
