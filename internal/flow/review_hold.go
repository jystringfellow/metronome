package flow

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

const (
	EvReviewHoldRecorded = "review_hold_recorded"
	EvReviewHoldCleared  = "review_hold_cleared"

	ReviewHoldThreads   = "threads"
	ReviewHoldPending   = "pending"
	ReviewHoldUnknown   = "unknown"
	ReviewThreadsReason = "a trusted review thread is unanswered"
	ReviewPendingReason = "review replies are pending"
)

const ReviewHoldGenerationConflict = "review hold generation changed; retry with fresh activity"

type HeldThread struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Path string `json:"path"`
	Line int    `json:"line"`
}

type ReviewHold struct {
	Repo           string       `json:"repo"`
	Number         int          `json:"number"`
	Head           string       `json:"head"`
	Kind           string       `json:"kind"`
	Reason         string       `json:"reason"`
	Threads        []HeldThread `json:"threads,omitempty"`
	ThreadsCurrent bool         `json:"threads_current"`
	Since          time.Time    `json:"since"`
	ThreadsSince   time.Time    `json:"threads_since,omitzero"`
}

type ReviewHoldTarget struct {
	SliceID string `json:"slice_id"`
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	Head    string `json:"head"`
	Gen     int    `json:"gen"`
}

type RecordReviewHoldRequest struct {
	ReviewHoldTarget
	ActivityHead string       `json:"activity_head,omitempty"`
	Kind         string       `json:"kind"`
	Reason       string       `json:"reason"`
	Threads      []HeldThread `json:"threads,omitempty"`
}

type ClearReviewHoldRequest struct {
	ReviewHoldTarget
	ObservedState string `json:"observed_state"`
	Reason        string `json:"reason"`
}

func orderedHeldThreads(threads []HeldThread) []HeldThread {
	ordered := slices.Clone(threads)
	slices.SortFunc(ordered, func(left, right HeldThread) int {
		return cmp.Or(cmp.Compare(left.ID, right.ID), cmp.Compare(left.URL, right.URL), cmp.Compare(left.Path, right.Path), cmp.Compare(left.Line, right.Line))
	})
	return ordered
}

func holdRequestID(command string, req any) string {
	data, _ := json.Marshal(req)
	return fmt.Sprintf("github:%s:%x", command, sha256.Sum256(data))
}

func (req RecordReviewHoldRequest) RequestID() string {
	if req.Kind == ReviewHoldUnknown {
		req.ActivityHead, req.Threads = "", nil
	} else {
		req.Threads = orderedHeldThreads(req.Threads)
	}
	return holdRequestID("review-hold", req)
}

func (req ClearReviewHoldRequest) RequestID() string {
	return holdRequestID("review-hold-cleared", req)
}

func (sl Slice) onReviewHoldHead(repo string, number int, head string) bool {
	return sl.Status == SlicePROpen && sl.MatchesPR(repo, number) && sl.PR.HeadSHA == head
}

func (req RecordReviewHoldRequest) Matches(hold *ReviewHold) bool {
	return hold != nil && hold.Repo == req.Repo && hold.Number == req.Number && hold.Head == req.Head &&
		hold.Kind == req.Kind && hold.Reason == req.Reason && hold.ThreadsCurrent == (req.Kind != ReviewHoldUnknown) &&
		(req.Kind == ReviewHoldUnknown || slices.Equal(hold.Threads, orderedHeldThreads(req.Threads)))
}

type reviewHoldRecorded struct {
	SliceID string `json:"slice_id"`
	ReviewHold
}

func (e *Engine) RecordReviewHold(ctx context.Context, actor, requestID string, req RecordReviewHoldRequest) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil || !sl.onReviewHoldHead(req.Repo, req.Number, req.Head) || sl.ReviewHoldGen != req.Gen {
			return fail(CodeConflict, "slice %s review hold target or generation changed", req.SliceID)
		}
		current := req.Kind != ReviewHoldUnknown
		switch req.Kind {
		case ReviewHoldThreads:
			if req.Reason != ReviewThreadsReason || len(req.Threads) == 0 {
				return fail(CodeInvalid, "unanswered thread evidence required")
			}
		case ReviewHoldPending:
			if req.Reason != ReviewPendingReason {
				return fail(CodeInvalid, "pending reply reason required")
			}
		case ReviewHoldUnknown:
			switch req.Reason {
			case "review activity unavailable", "review activity incomplete", "viewer unknown", "review activity is not for the current head", "review permission unavailable", "command capture failed", "no review source":
			default:
				return fail(CodeInvalid, "unknown review hold reason")
			}
		default:
			return fail(CodeInvalid, "unknown review hold kind")
		}
		if current && (req.ActivityHead == "" || req.ActivityHead != req.Head) {
			return fail(CodeConflict, "review activity is not for the current head")
		}
		if req.Matches(sl.ReviewHold) {
			return nil
		}
		hold := ReviewHold{Repo: req.Repo, Number: req.Number, Head: req.Head, Kind: req.Kind, Reason: req.Reason, Since: d.now, ThreadsCurrent: current}
		if previous := sl.ReviewHold; previous != nil {
			hold.Since, hold.Threads, hold.ThreadsSince = previous.Since, previous.Threads, previous.ThreadsSince
		}
		if current {
			threads := orderedHeldThreads(req.Threads)
			if len(threads) == 0 {
				hold.ThreadsSince = time.Time{}
			} else if !slices.Equal(threads, hold.Threads) {
				hold.ThreadsSince = d.now
			}
			hold.Threads = threads
		}
		d.emit(EvReviewHoldRecorded, reviewHoldRecorded{SliceID: sl.ID, ReviewHold: hold})
		return nil
	})
}

func (e *Engine) ClearReviewHold(ctx context.Context, actor, requestID string, req ClearReviewHoldRequest) (Result, error) {
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return fail(CodeNotFound, "unknown slice %s", req.SliceID)
		}
		hold := sl.ReviewHold
		if hold == nil {
			return nil
		}
		if sl.ReviewHoldGen != req.Gen || hold.Repo != req.Repo || hold.Number != req.Number || hold.Head != req.Head {
			return fail(CodeConflict, "slice %s review hold target or generation changed", req.SliceID)
		}
		if reason := ReviewHoldClearReason(req.ObservedState); reason == "" || req.Reason != reason {
			return fail(CodeInvalid, "invalid review hold clear reason for %q", req.ObservedState)
		}
		d.emit(EvReviewHoldCleared, req)
		return nil
	})
}

func ReviewHoldClearReason(state string) string {
	switch state {
	case "draft":
		return "PR is a draft"
	case "closed":
		return "PR closed"
	case "merged":
		return "PR merged"
	case "missing":
		return "PR not found"
	default:
		return ""
	}
}

func (s *State) applyReviewHold(e Event) error {
	if e.Type == EvReviewHoldCleared {
		sl, err := s.sliceFor(e.Data)
		if err != nil {
			return err
		}
		if sl.ReviewHold != nil {
			sl.ReviewHold = nil
			sl.ReviewHoldGen++
		}
		return nil
	}
	var record reviewHoldRecorded
	if err := json.Unmarshal(e.Data, &record); err != nil {
		return err
	}
	sl := s.Slices[record.SliceID]
	if sl == nil {
		return errUnknown("slice", record.SliceID)
	}
	sl.ReviewHold = &record.ReviewHold
	sl.ReviewHoldGen++
	return nil
}
