package api

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type ReviewReadPart struct {
	Part       string    `json:"part"`
	Complete   bool      `json:"complete"`
	Read       int       `json:"read,omitempty"`
	Total      int       `json:"total,omitempty"`
	Threads    int       `json:"threads,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

type ReviewReadRequest struct {
	SliceID    string           `json:"slice_id"`
	Repo       string           `json:"repo"`
	Number     int              `json:"number"`
	HeadSHA    string           `json:"head_sha"`
	HeadSeenAt time.Time        `json:"head_seen_at"`
	Parts      []ReviewReadPart `json:"parts"`
}

type BoardReviewRead struct {
	Repo    string           `json:"repo"`
	Number  int              `json:"number"`
	HeadSHA string           `json:"head_sha"`
	Parts   []ReviewReadPart `json:"parts"`
}

var reviewReadParts = []string{"snapshot.reviews", "activity.review_threads", "activity.thread_comments", "activity.comments", "activity.reviews"}

func (req ReviewReadRequest) validate() error {
	invalid := func(message string) error { return &flow.Error{Code: flow.CodeInvalid, Message: message} }
	if strings.TrimSpace(req.SliceID) == "" || strings.TrimSpace(req.Repo) == "" || strings.TrimSpace(req.HeadSHA) == "" || req.Number <= 0 || req.HeadSeenAt.IsZero() {
		return invalid("review-read requires slice_id, repo, number, head_sha and head_seen_at")
	}
	if len(req.Parts) == 0 || len(req.Parts) > len(reviewReadParts) {
		return invalid("review-read requires one to five parts")
	}
	seen := make(map[string]bool, len(req.Parts))
	for _, part := range req.Parts {
		if !slices.Contains(reviewReadParts, part.Part) || seen[part.Part] || part.ObservedAt.IsZero() {
			return invalid("review-read parts require a unique known name and observed_at")
		}
		seen[part.Part] = true
		if part.Complete {
			if part.Read != 0 || part.Total != 0 || part.Threads != 0 || part.Reason != "" {
				return invalid("complete review-read parts cannot include counts or a reason")
			}
			continue
		}
		if part.Read < 0 || part.Total < -1 || part.Threads < 0 || (part.Threads != 0 && part.Part != "activity.thread_comments") ||
			strings.TrimSpace(part.Reason) == "" || utf8.RuneCountInString(part.Reason) > 300 || githubapp.Redact(part.Reason) != part.Reason || flow.HoldsRunToken(part.Reason) {
			return invalid("incomplete review-read part has invalid counts or reason")
		}
	}
	return nil
}

type reviewReadGen struct {
	repo, headSHA string
	number        int
	headSeenAt    time.Time
}

func (gen reviewReadGen) matches(pr *flow.PR) bool {
	return pr != nil && gen.equal(reviewReadGen{repo: pr.Repo, number: pr.Number, headSHA: pr.HeadSHA, headSeenAt: pr.HeadSeenAt})
}

func (gen reviewReadGen) equal(other reviewReadGen) bool {
	return gen.repo == other.repo && gen.number == other.number && gen.headSHA == other.headSHA && gen.headSeenAt.Equal(other.headSeenAt)
}

type reviewReadEntry struct {
	gen   reviewReadGen
	parts map[string]ReviewReadPart
}

type reviewReadStore struct {
	mu       sync.Mutex
	entries  map[string]reviewReadEntry
	revision uint64
}

func (store *reviewReadStore) version() uint64 {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.revision
}

func incompleteParts(entry reviewReadEntry) []ReviewReadPart {
	var parts []ReviewReadPart
	for _, name := range reviewReadParts {
		if part, ok := entry.parts[name]; ok && !part.Complete {
			parts = append(parts, part)
		}
	}
	return parts
}

func newReviewReadStore() *reviewReadStore {
	return &reviewReadStore{entries: make(map[string]reviewReadEntry)}
}

func (store *reviewReadStore) apply(req ReviewReadRequest, gen reviewReadGen) {
	store.mu.Lock()
	defer store.mu.Unlock()
	entry := store.entries[req.SliceID]
	var before []ReviewReadPart
	if entry.gen.equal(gen) {
		before = incompleteParts(entry)
	}
	if !entry.gen.equal(gen) {
		entry = reviewReadEntry{gen: gen, parts: make(map[string]ReviewReadPart)}
		store.entries[req.SliceID] = entry
	}
	for _, part := range req.Parts {
		if !entry.parts[part.Part].ObservedAt.After(part.ObservedAt) {
			entry.parts[part.Part] = part
		}
	}
	if !slices.Equal(before, incompleteParts(entry)) {
		store.revision++
	}
}

func (store *reviewReadStore) view(sl *flow.Slice, item *flow.Item) (BoardReviewRead, bool) {
	if sl.Status == flow.SliceMerged || sl.Status == flow.SliceDropped || item.Status == flow.ItemDone || item.Status == flow.ItemDropped {
		return BoardReviewRead{}, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.entries[sl.ID]
	if !ok || !entry.gen.matches(sl.PR) {
		return BoardReviewRead{}, false
	}
	view := BoardReviewRead{Repo: entry.gen.repo, Number: entry.gen.number, HeadSHA: entry.gen.headSHA}
	for _, name := range reviewReadParts {
		if part, ok := entry.parts[name]; ok && !part.Complete {
			view.Parts = append(view.Parts, part)
		}
	}
	return view, len(view.Parts) > 0
}

func (s *server) reviewRead(r *http.Request, c call, req ReviewReadRequest) (flow.Result, error) {
	if err := s.eng.CheckGitHubWrite(r.Context(), c.actor); err != nil {
		return flow.Result{}, err
	}
	if err := req.validate(); err != nil {
		return flow.Result{}, err
	}
	gen := reviewReadGen{repo: req.Repo, number: req.Number, headSHA: req.HeadSHA, headSeenAt: req.HeadSeenAt}
	var err error
	s.eng.View(func(st *flow.State) {
		gen.repo = st.CanonicalRepo(req.Repo)
		sl := st.Slices[req.SliceID]
		switch {
		case sl == nil:
			err = &flow.Error{Code: flow.CodeNotFound, Message: "unknown slice " + req.SliceID}
		case !gen.matches(sl.PR) || sl.Status == flow.SliceMerged || sl.Status == flow.SliceDropped || st.Items[sl.ItemID].Status == flow.ItemDone || st.Items[sl.ItemID].Status == flow.ItemDropped:
			err = &flow.Error{Code: flow.CodeConflict, Message: "review-read generation does not match the slice's current PR"}
		default:
			s.reviewReads.apply(req, gen)
		}
	})
	return flow.Result{}, err
}
