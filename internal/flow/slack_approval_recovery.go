package flow

import (
	"context"
	"fmt"
	"slices"
)

// Installed and removed only under the engine lock. Load remains available to
// reconcile the pending Slack batch; no writer may append behind it. Keeping
// this guard local leaves ordinary commit semantics unchanged.
type slackApprovalFence struct{ Store }

func (s *slackApprovalFence) Append(context.Context, []Event) ([]Event, error) {
	return nil, ErrSlackCommitUncertain
}

// Reconcile under e.mu before any write. This only recovers durable history;
// authorizing a new action still belongs to the command that follows it.
func (e *Engine) reconcileSlackApprovals(ctx context.Context) error {
	if len(e.uncertainSlackApprovals) == 0 {
		return nil
	}
	for requestID := range e.uncertainSlackApprovals {
		stored, err := e.store.Load(ctx)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSlackCommitUncertain, err)
		}
		known := len(e.events)
		if len(stored) < known || !slices.EqualFunc(stored[:known], e.events, sameStoredEvent) {
			return fmt.Errorf("%w: event history changed", ErrSlackCommitUncertain)
		}
		if len(stored) > known {
			offset := 0
			if start, exists := e.requestStart(requestID); exists {
				offset = known - start
			}
			for index, ev := range stored[known:] {
				if ev.ID != eventID(requestID, offset+index) {
					return fmt.Errorf("%w: unexpected event tail", ErrSlackCommitUncertain)
				}
			}
			if err := e.projectAppend(stored[known:]); err != nil {
				return fmt.Errorf("%w: %w", ErrSlackCommitUncertain, err)
			}
		}
		delete(e.uncertainSlackApprovals, requestID)
	}
	if guard, ok := e.store.(*slackApprovalFence); ok {
		e.store = guard.Store
	}
	return nil
}
