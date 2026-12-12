package github

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type budgetReactor struct {
	ReviewSource
	mu        sync.Mutex
	hang      bool
	calls     map[string]int
	successes map[string]int
}

func (r *budgetReactor) ReactToComment(ctx context.Context, _, id string) error {
	r.mu.Lock()
	hang := r.hang
	if r.calls == nil {
		r.calls, r.successes = map[string]int{}, map[string]int{}
	}
	r.calls[id]++
	r.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	r.mu.Lock()
	r.successes[id]++
	r.mu.Unlock()
	return nil
}

func (r *budgetReactor) totalCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		n += c
	}
	return n
}

func pickups(n int) (*Activity, []string) {
	activity := &Activity{}
	var ids []string
	for i := range n {
		id := fmt.Sprintf("C%d", i)
		activity.Conversation = append(activity.Conversation, Comment{ID: id})
		ids = append(ids, id)
	}
	return activity, ids
}

func TestAcknowledgeHangingReactorStaysWithinRoundBudget(t *testing.T) {
	reactor := &budgetReactor{hang: true}
	p := Poller{Reviews: reactor, ReviewCache: &ReviewCache{}, reactionBudget: 200 * time.Millisecond}
	activity, ids := pickups(200)
	res := p.newPollResult()
	start := time.Now()
	p.acknowledge(t.Context(), &Snapshot{Repo: "acme/app"}, activity, nil, ids, &res)
	// The bound is the round budget plus scheduling slack, far below 200 * reactionTimeout.
	if elapsed := time.Since(start); elapsed > p.reactionBudget+2*time.Second {
		t.Fatalf("round took %s with a hanging reaction endpoint", elapsed)
	}
	if calls := reactor.totalCalls(); calls < 1 || calls > reactionsPerRound {
		t.Fatalf("reaction calls = %d, want 1..%d", calls, reactionsPerRound)
	}
	if deferred := len(p.ReviewCache.reactions.deferred); deferred != len(ids) {
		t.Fatalf("deferred = %d, want %d", deferred, len(ids))
	}
	if strings.Contains(strings.Join(res.Notes, "\n"), "eyes reaction") {
		t.Fatal("budget deferral reported as a failure", res.Notes)
	}
}

func TestAcknowledgeDeferredReactionsRetryInLaterRoundsExactlyOnce(t *testing.T) {
	reactor := &budgetReactor{hang: true}
	p := Poller{Reviews: reactor, ReviewCache: &ReviewCache{}, reactionBudget: 100 * time.Millisecond}
	activity, ids := pickups(200)
	snap := &Snapshot{Repo: "acme/app"}

	res := p.newPollResult()
	p.acknowledge(t.Context(), snap, activity, nil, ids, &res)
	p.retryDeferredReactions(t.Context(), &res)
	if len(reactor.successes) != 0 || len(p.ReviewCache.reactions.deferred) != len(ids) {
		t.Fatal("hanging round reacted or lost subjects", reactor.successes, len(p.ReviewCache.reactions.deferred))
	}

	reactor.mu.Lock()
	reactor.hang = false
	reactor.mu.Unlock()
	rounds := 0
	for len(p.ReviewCache.reactions.deferred) > 0 {
		rounds++
		if rounds > len(ids) {
			t.Fatal("deferred reactions never drained")
		}
		before := len(reactor.successes)
		res := p.newPollResult()
		p.retryDeferredReactions(t.Context(), &res)
		if got := len(reactor.successes) - before; got > reactionsPerRound {
			t.Fatalf("round %d reacted %d times, cap %d", rounds, got, reactionsPerRound)
		}
	}
	if want := (len(ids) + reactionsPerRound - 1) / reactionsPerRound; rounds != want {
		t.Fatalf("drained in %d rounds, want %d", rounds, want)
	}

	res = p.newPollResult()
	p.acknowledge(t.Context(), snap, activity, nil, ids, &res)
	p.retryDeferredReactions(t.Context(), &res)
	for _, id := range ids {
		if reactor.successes[id] != 1 {
			t.Fatalf("%s reacted %d times, want 1", id, reactor.successes[id])
		}
	}
}
