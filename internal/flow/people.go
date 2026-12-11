package flow

import (
	"cmp"
	"context"
	"slices"
	"strings"
)

const (
	PeopleSuggestionLimit = 10
	maxPeopleQuery        = 254
)

// Known people are role holders and event actors, which workstream reads and the event feed already show.
func (e *Engine) PeopleSuggestions(ctx context.Context, viewer, workstream, query string) ([]string, error) {
	if _, scoped := RunGrantFrom(ctx); scoped {
		return nil, fail(CodeForbidden, "a run token cannot read people suggestions")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ws := e.state.Workstreams[workstream]
	if ws == nil {
		return nil, errUnknown("workstream", workstream)
	}
	if !e.canManage(ws, viewer) {
		return nil, fail(CodeForbidden, "people suggestions require an owner or operator")
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if len(query) > maxPeopleQuery {
		return nil, fail(CodeInvalid, "people query is too long")
	}
	known := map[string]bool{}
	for _, other := range e.state.Workstreams {
		for _, actor := range other.Owners {
			known[actor] = true
		}
		for _, actor := range other.Collaborators {
			known[actor] = true
		}
		for _, actor := range other.RuntimeMembers {
			known[actor] = true
		}
	}
	for _, actors := range e.cfg.Members {
		for _, actor := range actors {
			known[actor] = true
		}
	}
	for _, ev := range e.events {
		if ev.Actor != "" {
			known[ev.Actor] = true
		}
	}
	type match struct {
		actor  string
		prefix bool
	}
	var matches []match
	for actor := range known {
		lower := strings.ToLower(actor)
		if !strings.Contains(lower, query) || slices.Contains(ws.Owners, actor) || slices.Contains(ws.Collaborators, actor) {
			continue
		}
		if !ValidMember(actor) || (e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(actor)) || memberCollision(e.state, e.cfg, actor) != "" {
			continue
		}
		matches = append(matches, match{actor: actor, prefix: strings.HasPrefix(lower, query)})
	}
	slices.SortFunc(matches, func(a, b match) int {
		if a.prefix != b.prefix {
			if a.prefix {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.actor, b.actor)
	})
	out := make([]string, 0, min(len(matches), PeopleSuggestionLimit))
	for _, m := range matches[:min(len(matches), PeopleSuggestionLimit)] {
		out = append(out, m.actor)
	}
	return out, nil
}
