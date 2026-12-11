package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const reactionTimeout = 15 * time.Second

// Reactions are a best-effort side effect, so one poll round spends at most this much wall time and this many calls on them.
var (
	reactionRoundBudget = 30 * time.Second
	reactionRoundLimit  = 20
)

type reactionRound struct {
	deadline time.Time
	sent     int
	skipped  map[string]bool
}

func (r *reactionRound) timeout() (time.Duration, bool) {
	if r.deadline.IsZero() {
		r.deadline = time.Now().Add(reactionRoundBudget)
	}
	remaining := time.Until(r.deadline)
	if r.sent >= reactionRoundLimit || remaining <= 0 {
		return 0, false
	}
	return min(remaining, reactionTimeout), true
}

type CommentReactor interface {
	ReactToComment(ctx context.Context, repo, subjectID string) error
}

func (g GH) ReactToComment(ctx context.Context, repo, subjectID string) error {
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=mutation($id:ID!){addReaction(input:{subjectId:$id,content:EYES}){reaction{content}}}`, "-f", "id="+subjectID)
	if err != nil {
		return err
	}
	var result struct {
		Data struct {
			AddReaction struct{ Reaction struct{ Content string } }
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.Data.AddReaction.Reaction.Content != "EYES" {
		return fmt.Errorf("GitHub did not confirm the reaction")
	}
	return nil
}

type reactionLedger struct {
	mu        sync.Mutex
	attempted map[string]bool
	reported  map[string]bool
}

func (l *reactionLedger) first(subjectID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempted == nil {
		l.attempted = map[string]bool{}
	}
	if l.attempted[subjectID] {
		return false
	}
	l.attempted[subjectID] = true
	return true
}

func (l *reactionLedger) tried(subjectID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.attempted[subjectID]
}

func (l *reactionLedger) firstReport(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reported == nil {
		l.reported = map[string]bool{}
	}
	if l.reported[key] {
		return false
	}
	l.reported[key] = true
	return true
}

func reactionSubjects(activity *Activity, entries []flow.ReviewComment, commandIDs []string) []string {
	if activity == nil {
		return nil
	}
	var subjects []string
	add := func(id string) {
		if id == "" {
			return
		}
		for _, existing := range subjects {
			if existing == id {
				return
			}
		}
		subjects = append(subjects, id)
	}
	byID := map[string]bool{}
	for _, thread := range activity.Threads {
		for _, comment := range thread.Comments {
			byID[comment.ID] = true
		}
	}
	for _, comment := range activity.Conversation {
		byID[comment.ID] = true
	}
	for _, review := range activity.ReviewBodies {
		byID[review.ID] = true
	}
	for _, entry := range entries {
		switch entry.Kind {
		case "thread":
			for _, thread := range activity.Threads {
				if thread.ID != entry.ID {
					continue
				}
				for _, comment := range thread.Comments {
					if entry.URL != "" && comment.URL == entry.URL {
						add(comment.ID)
					}
				}
			}
		default:
			if byID[entry.ID] {
				add(entry.ID)
			}
		}
	}
	for _, id := range commandIDs {
		if byID[id] {
			add(id)
		}
	}
	return subjects
}

func (p Poller) acknowledge(ctx context.Context, snap *Snapshot, activity *Activity, entries []flow.ReviewComment, commandIDs []string, res *PollResult) {
	reactor, ok := p.Reviews.(CommentReactor)
	if !ok || p.ReviewCache == nil || snap == nil {
		return
	}
	round := &res.reactions
	subjects := reactionSubjects(activity, entries, commandIDs)
	for i, id := range subjects {
		timeout, ok := round.timeout()
		if !ok {
			p.skipReactions(snap.Repo, subjects[i:], res)
			return
		}
		if !p.ReviewCache.reactions.first(id) {
			continue
		}
		round.sent++
		reactCtx, cancel := context.WithTimeout(ctx, timeout)
		err := reactor.ReactToComment(reactCtx, snap.Repo, id)
		cancel()
		if err == nil {
			continue
		}
		detail := mergeDetail(err.Error())
		if p.ReviewCache.reactions.firstReport(snap.Repo + "\x00" + detail) {
			res.Notes = append(res.Notes, fmt.Sprintf("%s: could not add the eyes reaction to picked-up feedback (not retried): %s", snap.Repo, strings.TrimSpace(detail)))
		}
	}
}

func (p Poller) skipReactions(repo string, ids []string, res *PollResult) {
	if res.reactions.skipped[repo] {
		return
	}
	for _, id := range ids {
		if p.ReviewCache.reactions.tried(id) {
			continue
		}
		if res.reactions.skipped == nil {
			res.reactions.skipped = map[string]bool{}
		}
		res.reactions.skipped[repo] = true
		res.Notes = append(res.Notes, fmt.Sprintf("%s: skipped the eyes reaction on picked-up feedback beyond this round's reaction budget (%d calls or %s; not retried)", repo, reactionRoundLimit, reactionRoundBudget))
		return
	}
}

func (p Poller) acknowledgeRecorded(ctx context.Context, snap *Snapshot, read *ActivityRead, res *PollResult, from int) {
	if read == nil {
		return
	}
	for _, action := range res.Recorded[from:] {
		req := action.Request
		switch action.Event {
		case "review-rework", "changes-requested":
			var commands []string
			if req.CommandID != "" {
				commands = append(commands, req.CommandID)
			}
			p.acknowledge(ctx, snap, read.Activity, append(append([]flow.ReviewComment{}, req.Comments...), req.Overflow...), commands, res)
		case "review-command":
			if req.Command != nil {
				p.acknowledge(ctx, snap, read.Activity, nil, []string{req.Command.CommandID}, res)
			}
		}
	}
}

func (p Poller) recordActionsAcknowledged(ctx context.Context, actions []Action, snap *Snapshot, read *ActivityRead, res *PollResult) (merged, ok bool) {
	from := len(res.Recorded)
	merged, ok = p.recordActions(ctx, actions, res)
	p.acknowledgeRecorded(ctx, snap, read, res, from)
	return merged, ok
}
