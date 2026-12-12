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

// A poll round issues at most reactionsPerRound reactions and spends at most reactionRoundBudget
// on them; subjects past either bound stay deferred in the ledger and are retried in a later round.
const (
	reactionsPerRound   = 30
	reactionRoundBudget = 20 * time.Second
)

type reactionLedger struct {
	mu       sync.Mutex
	done     map[string]bool
	deferred []deferredReaction
	reported map[string]bool
}

type deferredReaction struct{ repo, subjectID string }

func (l *reactionLedger) isDone(subjectID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.done[subjectID]
}

func (l *reactionLedger) finish(subjectID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done == nil {
		l.done = map[string]bool{}
	}
	l.done[subjectID] = true
}

func (l *reactionLedger) deferReaction(repo, subjectID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range l.deferred {
		if d.subjectID == subjectID {
			return
		}
	}
	l.deferred = append(l.deferred, deferredReaction{repo, subjectID})
}

func (l *reactionLedger) takeDeferred() []deferredReaction {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.deferred
	l.deferred = nil
	return taken
}

type reactionBudget struct {
	sent     int
	deadline time.Time
}

func (b *reactionBudget) start(ctx context.Context, window time.Duration) (context.Context, context.CancelFunc, bool) {
	now := time.Now()
	if b.deadline.IsZero() {
		b.deadline = now.Add(window)
	}
	if b.sent >= reactionsPerRound || !now.Before(b.deadline) {
		return nil, nil, false
	}
	b.sent++
	deadline := now.Add(reactionTimeout)
	if b.deadline.Before(deadline) {
		deadline = b.deadline
	}
	reactCtx, cancel := context.WithDeadline(ctx, deadline)
	return reactCtx, cancel, true
}

func (b *reactionBudget) expired() bool {
	return !b.deadline.IsZero() && !time.Now().Before(b.deadline)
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
	for _, id := range reactionSubjects(activity, entries, commandIDs) {
		p.react(ctx, reactor, snap.Repo, id, res)
	}
}

func (p Poller) retryDeferredReactions(ctx context.Context, res *PollResult) {
	reactor, ok := p.Reviews.(CommentReactor)
	if !ok || p.ReviewCache == nil {
		return
	}
	for _, d := range p.ReviewCache.reactions.takeDeferred() {
		p.react(ctx, reactor, d.repo, d.subjectID, res)
	}
}

func (p Poller) react(ctx context.Context, reactor CommentReactor, repo, id string, res *PollResult) {
	ledger := &p.ReviewCache.reactions
	if ledger.isDone(id) {
		return
	}
	window := p.reactionBudget
	if window <= 0 {
		window = reactionRoundBudget
	}
	reactCtx, cancel, ok := res.reactions.start(ctx, window)
	if !ok {
		ledger.deferReaction(repo, id)
		return
	}
	err := reactor.ReactToComment(reactCtx, repo, id)
	cancel()
	if err != nil && (ctx.Err() != nil || res.reactions.expired()) {
		ledger.deferReaction(repo, id)
		return
	}
	ledger.finish(id)
	if err == nil {
		return
	}
	detail := mergeDetail(err.Error())
	if ledger.firstReport(repo + "\x00" + detail) {
		res.Notes = append(res.Notes, fmt.Sprintf("%s: could not add the eyes reaction to picked-up feedback (not retried): %s", repo, strings.TrimSpace(detail)))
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
