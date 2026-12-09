package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

const (
	EvTriageAskRecorded = "triage_ask_recorded"
	EvTriageAskCleared  = "triage_ask_cleared"
)

type TriageAsk struct {
	FlagID          string   `json:"flag_id"`
	Repo            string   `json:"repo"`
	Number          int      `json:"number"`
	HeadSHA         string   `json:"head_sha"`
	HasThreads      bool     `json:"has_threads"`
	CommentIDs      []string `json:"comment_ids"`
	LatestCommentID string   `json:"latest_comment_id"`
	Closed          bool     `json:"closed"`
}

type TriageAskRequest struct {
	SliceID string `json:"slice_id"`
	TriageAsk
	ReviewHoldGen           *int   `json:"review_hold_gen,omitempty"`
	ExpectedLatestCommentID string `json:"expected_latest_comment_id,omitempty"`
	ExpectedVersion         *int   `json:"expected_version,omitempty"`
}

func (e *Engine) TriageAskNeeded(ctx context.Context, actor, requestID string, req TriageAskRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		req.Repo = d.s.CanonicalRepo(req.Repo)
		if sl == nil || !sl.MatchesPR(req.Repo, req.Number) || sl.PR.HeadSHA != req.HeadSHA || !sl.triageEligible() {
			return fail(CodeConflict, "review triage target changed")
		}
		if req.ExpectedVersion != nil && *req.ExpectedVersion != sl.Version {
			return fail(CodeConflict, "triage observation changed")
		}
		if sl.Status == SlicePROpen && (req.ReviewHoldGen == nil || *req.ReviewHoldGen != sl.ReviewHoldGen) {
			return fail(CodeConflict, "%s", ReviewHoldGenerationConflict)
		}
		ws := d.s.Workstreams[sl.Workstream]
		if ws.ReviewSettings().QuietSeconds != 0 {
			return fail(CodeConflict, "automatic review triage is enabled")
		}
		if len(req.CommentIDs) == 0 || req.LatestCommentID == "" {
			return fail(CodeInvalid, "pending review comments required")
		}
		unhandled := false
		for _, id := range req.CommentIDs {
			if id == "" {
				return fail(CodeInvalid, "comment IDs must be nonempty")
			}
			if !slices.Contains(sl.ReviewHandled, id) {
				unhandled = true
			}
		}
		if !unhandled {
			return fail(CodeConflict, "review comments already handled")
		}
		req.Closed = false
		if old := sl.TriageAsk; old != nil && !old.Closed {
			if req.FlagID != old.FlagID || req.ExpectedLatestCommentID != old.LatestCommentID {
				return fail(CodeConflict, "triage ask changed")
			}
			if old.HasThreads == req.HasThreads && old.LatestCommentID == req.LatestCommentID && slices.Equal(old.CommentIDs, req.CommentIDs) {
				return nil
			}
		} else {
			if req.FlagID != "" {
				return fail(CodeConflict, "triage ask changed")
			}
			owner := d.s.Items[sl.ItemID].Owner
			for _, candidates := range [][]string{ws.ReviewSettings().FallbackApprovers, ws.Owners, d.cfg.Operators} {
				if owner != "" {
					break
				}
				ordered := slices.Clone(candidates)
				slices.Sort(ordered)
				if len(ordered) > 0 {
					owner = ordered[0]
				}
			}
			if owner == "" {
				owner = d.actor
				d.note("%s: no triage owner configured; routing review decision to poller actor %s", sl.ID, owner)
			}
			d.closeReplyAsks(sl.ID, "review triage owns these comments")
			req.FlagID = d.raiseFlagUntil(Subject{Kind: SubjectSlice, ID: sl.ID}, AskDecide, owner, fmt.Sprintf("Review comments on %s#%d need a reasoned reply or a fix. %s Conversation-only comments may be handled by answering this ask.", req.Repo, req.Number, ReviewHoldReleaseHint(ws.ReviewSettings().Command)), time.Time{})
		}
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, "review triage pending")
		d.cancelAutoMergeHold(sl, "review triage pending")
		d.emit(EvTriageAskRecorded, req)
		return nil
	})
}

func (sl *Slice) triageEligible() bool {
	return sl.Status == SliceApproved || (sl.Status == SlicePROpen && sl.ReviewHold != nil && sl.ReviewHold.Kind == ReviewHoldThreads && sl.ReviewHold.ThreadsCurrent)
}

func (d *decider) closeTriageAsk(sl *Slice, reason string) {
	if sl.TriageAsk == nil || sl.TriageAsk.Closed {
		return
	}
	ask := sl.TriageAsk
	if d.closedFlags[ask.FlagID] {
		return
	}
	d.markClosed(ask.FlagID)
	if f := d.s.Flags[ask.FlagID]; f != nil && !f.Closed {
		d.emit(EvFlagResolved, flagResolved{FlagID: f.ID, Answer: reason, Resolution: flagClosedWithoutAnswer})
	}
	d.emit(EvTriageAskCleared, TriageAskRequest{SliceID: sl.ID, TriageAsk: *ask})
}

func (e *Engine) TriageAskCleared(ctx context.Context, actor, requestID string, req TriageAskRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		if req.ExpectedVersion != nil && *req.ExpectedVersion != sl.Version {
			return fail(CodeConflict, "triage observation changed")
		}
		ask := sl.TriageAsk
		if ask == nil || ask.Closed {
			return nil
		}
		if req.FlagID != ask.FlagID || req.Repo != ask.Repo || req.Number != ask.Number || req.HeadSHA != ask.HeadSHA || req.LatestCommentID != ask.LatestCommentID {
			return fail(CodeConflict, "triage ask changed")
		}
		d.closeTriageAsk(sl, "review triage blockers cleared")
		return nil
	})
}

func (s *State) applyTriageAsk(e Event) error {
	var req TriageAskRequest
	if err := json.Unmarshal(e.Data, &req); err != nil {
		return err
	}
	sl := s.Slices[req.SliceID]
	if sl == nil {
		return errUnknown("slice", req.SliceID)
	}
	if e.Type == EvTriageAskRecorded {
		ask := req.TriageAsk
		ask.CommentIDs = slices.Clone(ask.CommentIDs)
		sl.TriageAsk = &ask
	} else if sl.TriageAsk != nil && sl.TriageAsk.FlagID == req.FlagID {
		sl.TriageAsk.Closed = true
	}
	sl.Version++
	return nil
}
