package cli

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type dropSliceInput struct {
	SliceID string `json:"slice_id"`
	Reason  string `json:"reason,omitempty"`
}

type dropSlicePin struct {
	SliceID  string
	Status   flow.SliceStatus
	RunID    string
	Branch   string
	PRRepo   string
	PRNumber int
	Asks     []askWork
}

func prepareDropSlice(ctx context.Context, client api.Client, _ string, input dropSliceInput) (confirmation[dropSlicePin], error) {
	if strings.TrimSpace(input.SliceID) == "" {
		return confirmation[dropSlicePin]{}, fmt.Errorf("slice_id is required")
	}
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return confirmation[dropSlicePin]{}, err
	}
	sl := inboxSlice(board, input.SliceID)
	if sl == nil {
		return confirmation[dropSlicePin]{}, fmt.Errorf("unknown slice %s", input.SliceID)
	}
	if sl.Status == flow.SliceMerged || sl.Status == flow.SliceDropped || sl.AmendHold {
		return confirmation[dropSlicePin]{}, &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("slice %s is %s (amend hold: %t); cannot drop; resolve any active amend first", sl.ID, sl.Status, sl.AmendHold)}
	}
	item := boardItem(board, sl.ItemID)
	if item == nil {
		return confirmation[dropSlicePin]{}, fmt.Errorf("unknown item %s", sl.ItemID)
	}
	pin := dropSlicePin{SliceID: sl.ID, Status: sl.Status, RunID: sl.RunID, Branch: sl.Branch}
	if sl.PR != nil {
		pin.PRRepo, pin.PRNumber = sl.PR.Repo, sl.PR.Number
	}
	var message strings.Builder
	fmt.Fprintf(&message, "Drop slice %s: %q?\nItem: %s: %q\nStatus: %s\n", sl.ID, sl.Title, item.ID, item.Title, sl.Status)
	if pin.RunID == "" {
		message.WriteString("No open execution run.")
	} else {
		fmt.Fprintf(&message, "Execution run to close: %s", pin.RunID)
	}
	if note := flow.RetainedPRWarning(sl.ID, sl.PR); note != "" {
		fmt.Fprintf(&message, "\n%s", note)
	}
	if sl.Status == flow.SliceSubmitted && sl.PR == nil {
		if note := flow.SubmittedWithoutPRWarning(sl.ID, sl.Branch); note != "" {
			fmt.Fprintf(&message, "\n%s", note)
		}
	}
	for _, flag := range board.Flags {
		if flag.Closed || flag.Subject != (flow.Subject{Kind: flow.SubjectSlice, ID: sl.ID}) {
			continue
		}
		pin.Asks = append(pin.Asks, askWork{ID: flag.ID, Type: flag.Ask, Owner: flag.Owner, Subject: flag.Subject, Question: flag.Question})
		fmt.Fprintf(&message, "\nAsk to close: %s (%s, owner %s): %q", flag.ID, flag.Ask, flag.Owner, flag.Question)
	}
	return confirmation[dropSlicePin]{pin: pin, message: message.String(), edit: "reason", value: input.Reason}, nil
}

func commitDropSlice(ctx context.Context, client api.Client, _ string, pin dropSlicePin, reason, nonce string) (any, error) {
	var result flow.Result
	if err := client.Post(ctx, "/v1/slices/"+url.PathEscape(pin.SliceID)+"/drop", "mcp-confirm:"+nonce, api.SliceDropRequest{
		Reason: reason, SliceDropPreconditions: flow.SliceDropPreconditions{ExpectedStatus: &pin.Status, ExpectedRun: &pin.RunID},
	}, &result); err != nil {
		return nil, err
	}
	output := mcpCommitResult(result)
	if len(result.Notes) > 0 {
		output["notes"] = result.Notes
	}
	return output, nil
}
