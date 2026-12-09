package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jystringfellow/metronome/internal/flow"
)

type ReviewReader interface {
	LiveReviewEntries(context.Context, flow.ReviewScope) ([]flow.ReviewComment, error)
}

func matchesReviewPR(st *flow.State, run *flow.Run, scope flow.ReviewScope) bool {
	if run == nil || run.History.PR == nil || run.History.PR.Repo != scope.Repo || run.History.PR.Number != scope.Number {
		return false
	}
	sl := st.Slices[run.SliceID]
	return sl != nil && sl.MatchesPR(scope.Repo, scope.Number)
}

func reviewPRConflict() error {
	return &flow.Error{Code: flow.CodeConflict, Message: "the slice no longer tracks the run's PR"}
}

func (s *server) readLiveReviews(ctx context.Context, scope flow.ReviewScope, purpose string) ([]flow.ReviewComment, error) {
	if s.reviews == nil {
		return nil, &flow.Error{Code: "unavailable", Message: purpose + " requires a live GitHub read; no GitHub reader is configured"}
	}
	entries, err := s.reviews.LiveReviewEntries(ctx, scope)
	if err != nil {
		return nil, &flow.Error{Code: "unavailable", Message: purpose + " unavailable: could not read complete GitHub review activity"}
	}
	return entries, nil
}

func (s *server) fillLiveReviewPage(ctx context.Context, id string, scope flow.ReviewScope, history *BriefHistory, page int) error {
	entries, err := s.readLiveReviews(ctx, scope, fmt.Sprintf("review page %d", page))
	var matches bool
	s.eng.View(func(st *flow.State) { matches = matchesReviewPR(st, st.Runs[id], scope) })
	if !matches {
		return reviewPRConflict()
	}
	if err != nil {
		return err
	}
	pages := 2 + (len(entries)+flow.ReviewPageLimit-1)/flow.ReviewPageLimit
	if page > pages {
		return &flow.Error{Code: flow.CodeInvalid, Message: fmt.Sprintf("review page %d is unavailable; %d live review comment entries remain (review_pages: %d)", page, len(entries), pages)}
	}
	start := (page - 3) * flow.ReviewPageLimit
	history.ReviewComments = entries[start:min(start+flow.ReviewPageLimit, len(entries))]
	history.ReviewCommands = []flow.HistoryCommand{}
	history.ReviewPage, history.ReviewPages = page, pages
	history.ReviewCommentsNotice = ReviewCommentsNotice
	return nil
}

func (s *server) submit(r *http.Request, c call, req SubmitRequest) (flow.Result, error) {
	ctx, id := r.Context(), r.PathValue("id")
	if err := s.eng.CheckRunWrite(ctx, c.actor, id); err != nil {
		return flow.Result{}, err
	}
	submit := func() (flow.Result, error) {
		return s.eng.SubmitHeadWithConfirmation(ctx, c.actor, c.requestID, id, req.Branch, req.Head, req.Replies, flow.LiveReplies{}, req.RemoteTerminated)
	}
	if len(req.Replies) == 0 || s.eng.Seen(c.requestID) || flow.ValidateReplyShape(req.Replies) != nil {
		return submit()
	}
	var scope flow.ReviewScope
	var pageOne, overflow []flow.ReviewComment
	var needLive, matches bool
	s.eng.View(func(st *flow.State) {
		run := st.Runs[id]
		if run == nil || run.Closed {
			return
		}
		scope, _ = run.History.ReviewScope()
		matches = matchesReviewPR(st, run, scope)
		pageOne, overflow = run.History.ReviewComments, run.History.Overflow
		needLive = scope.Live && flow.ValidateReplyIDs(req.Replies, pageOne, overflow) != nil
	})
	if !needLive || s.eng.Seen(c.requestID) {
		return submit()
	}
	if !matches {
		return flow.Result{}, reviewPRConflict()
	}
	if err := flow.ValidateReplyNotes(req.Replies); err != nil {
		return flow.Result{}, err
	}
	entries, err := s.readLiveReviews(ctx, scope, "live review reply verification")
	if s.eng.Seen(c.requestID) {
		return submit()
	}
	if conflict := s.liveSubmitConflict(id, scope); conflict != nil {
		return flow.Result{}, conflict
	}
	if err != nil {
		return flow.Result{}, err
	}
	wanted := make(map[string]bool, len(req.Replies))
	for _, reply := range req.Replies {
		wanted[reply.Comment] = true
	}
	live := flow.LiveReplies{Repo: scope.Repo, Number: scope.Number}
	for _, entry := range entries {
		if wanted[entry.ID] {
			live.Entries = append(live.Entries, flow.ReviewComment{Kind: entry.Kind, ID: entry.ID, URL: entry.URL, Path: entry.Path, Line: entry.Line})
		}
	}
	if err := flow.ValidateReplyIDs(req.Replies, pageOne, overflow, live.Entries); err != nil {
		return flow.Result{}, err
	}
	result, err := s.eng.SubmitHeadWithConfirmation(ctx, c.actor, c.requestID, id, req.Branch, req.Head, req.Replies, live, req.RemoteTerminated)
	if flow.CodeOf(err) == flow.CodeUnauthenticated {
		if conflict := s.liveSubmitConflict(id, scope); conflict != nil {
			return flow.Result{}, conflict
		}
	}
	return result, err
}

func (s *server) liveSubmitConflict(id string, scope flow.ReviewScope) error {
	var err error
	s.eng.View(func(st *flow.State) {
		run := st.Runs[id]
		if run != nil && run.Closed {
			err = &flow.Error{Code: flow.CodeConflict, Message: fmt.Sprintf("run %s is closed (%s)", id, run.ClosedReason)}
		} else if !matchesReviewPR(st, run, scope) {
			err = &flow.Error{Code: flow.CodeConflict, Message: "the run's PR changed during the live review read"}
		}
	})
	return err
}
