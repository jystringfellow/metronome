package flow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

type RegisteredPR struct {
	Repo        string
	Number      int
	FirstSeenAt time.Time
	EndedAt     time.Time
	EndState    string
	NoticedAt   time.Time
	Workstream  string
	ItemID      string
	SliceID     string
	SliceTitle  string
}

func prKey(repo string, number int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(number)
}

func TeamNoticeID(key string) string {
	return fmt.Sprintf("t-%x", sha256.Sum256([]byte(key)))
}

func (s *State) RegisteredPR(key string) (RegisteredPR, bool) {
	pr, ok := s.prRegistry[key]
	return pr, ok
}

func (s *State) registerPR(slice *Slice, at time.Time) {
	key := prKey(slice.PR.Repo, slice.PR.Number)
	pr, exists := s.prRegistry[key]
	if !exists {
		pr = RegisteredPR{Repo: strings.ToLower(slice.PR.Repo), Number: slice.PR.Number, FirstSeenAt: at}
	}
	pr.Workstream, pr.ItemID, pr.SliceID, pr.SliceTitle = slice.Workstream, slice.ItemID, slice.ID, slice.Title
	s.prRegistry[key] = pr
}

func (s *State) endRegisteredPR(key, state string, at time.Time) {
	if pr, ok := s.prRegistry[key]; ok && pr.EndedAt.IsZero() {
		pr.EndedAt, pr.EndState = at, state
		s.prRegistry[key] = pr
	}
}

type TeamRoute struct {
	Repo  string    `json:"repo"`
	Since time.Time `json:"since"`
}

type PRCursor struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func comparePRCursor(left, right PRCursor) int {
	if order := cmp.Compare(left.Repo, right.Repo); order != 0 {
		return order
	}
	return cmp.Compare(left.Number, right.Number)
}

type TeamCandidate struct {
	ID          string    `json:"id"`
	PR          string    `json:"pr"`
	Repo        string    `json:"repo"`
	Number      int       `json:"number"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	Workstream  string    `json:"workstream"`
	ItemID      string    `json:"item_id"`
	Ref         string    `json:"ref"`
	ItemTitle   string    `json:"item_title"`
	SliceID     string    `json:"slice_id"`
	SliceTitle  string    `json:"slice_title"`
}

type TeamCandidates struct {
	Candidates []TeamCandidate `json:"candidates"`
	Next       *PRCursor       `json:"next,omitempty"`
	Exhausted  bool            `json:"exhausted"`
}

func validTeamPRKey(key string) bool {
	if key != strings.ToLower(key) || !prPattern.MatchString(key) {
		return false
	}
	repo, number, _ := strings.Cut(key, "#")
	_, err := strconv.Atoi(number)
	return err == nil && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func validTeamRepo(repo string) bool {
	return validTeamPRKey(repo + "#1")
}

type TeamRepos struct {
	Repos     []string `json:"repos"`
	Next      *string  `json:"next,omitempty"`
	Exhausted bool     `json:"exhausted"`
	Carry     []string `json:"carry,omitempty"`
}

func teamScope(workstreams []string) (map[string]bool, error) {
	if len(workstreams) == 0 {
		return nil, nil
	}
	scope := make(map[string]bool, len(workstreams))
	for _, name := range workstreams {
		if !ValidWorkstreamName(name) || scope[name] {
			return nil, fail(CodeInvalid, "invalid or duplicate team workstream")
		}
		scope[name] = true
	}
	return scope, nil
}

func (pr RegisteredPR) pendingTeamNotice(scope map[string]bool) bool {
	return pr.EndedAt.IsZero() && pr.NoticedAt.IsZero() && (scope == nil || scope[pr.Workstream])
}

func (e *Engine) TeamNotifyRepos(since time.Time, after string, carry, workstreams []string, limit int) (TeamRepos, error) {
	if since.IsZero() || (after != "" && !validTeamRepo(after)) || len(carry) > 100 || limit < 1 || limit > 200 {
		return TeamRepos{}, fail(CodeInvalid, "repos requires a since timestamp, a valid optional repo cursor, at most 100 carry keys and a limit of 1 to 200")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamRepos{}, err
	}
	var result TeamRepos
	e.View(func(s *State) { result = s.teamNotifyRepos(since, after, carry, scope, limit) })
	return result, nil
}

func (s *State) teamNotifyRepos(since time.Time, after string, carry []string, scope map[string]bool, limit int) TeamRepos {
	seen := map[string]bool{}
	result := TeamRepos{Repos: []string{}, Exhausted: true}
	for _, pr := range s.prRegistry {
		if pr.Repo > after && !seen[pr.Repo] && pr.pendingTeamNotice(scope) && !pr.FirstSeenAt.Before(since) {
			seen[pr.Repo] = true
			result.Repos = append(result.Repos, pr.Repo)
		}
	}
	slices.Sort(result.Repos)
	if len(result.Repos) > limit {
		result.Repos = result.Repos[:limit]
		result.Next = &result.Repos[limit-1]
		result.Exhausted = false
	}
	seenCarry := make(map[string]bool, len(carry))
	for _, key := range carry {
		if pr, ok := s.prRegistry[key]; ok && !seenCarry[key] && pr.pendingTeamNotice(scope) {
			seenCarry[key] = true
			result.Carry = append(result.Carry, key)
		}
	}
	return result
}

func (e *Engine) TeamNotifyCandidates(routes []TeamRoute, after *PRCursor, carry, workstreams []string, limit int) (TeamCandidates, error) {
	if len(routes) < 1 || len(routes) > 1000 || len(carry) > 100 || limit < 1 || limit > 100 {
		return TeamCandidates{}, fail(CodeInvalid, "candidates requires 1 to 1000 routes, at most 100 carry keys and a limit of 1 to 100")
	}
	if after != nil && (!validTeamRepo(after.Repo) || after.Number < 1) {
		return TeamCandidates{}, fail(CodeInvalid, "invalid PR cursor")
	}
	scope, err := teamScope(workstreams)
	if err != nil {
		return TeamCandidates{}, err
	}
	routed := make(map[string]time.Time, len(routes))
	for _, route := range routes {
		if !validTeamRepo(route.Repo) || route.Since.IsZero() || !routed[route.Repo].IsZero() {
			return TeamCandidates{}, fail(CodeInvalid, "invalid or duplicate team route")
		}
		routed[route.Repo] = route.Since
	}
	var result TeamCandidates
	e.View(func(s *State) { result = s.teamNotifyCandidates(routed, after, carry, scope, limit) })
	return result, nil
}

func (s *State) teamNotifyCandidates(routes map[string]time.Time, after *PRCursor, carry []string, scope map[string]bool, limit int) TeamCandidates {
	result := TeamCandidates{Candidates: []TeamCandidate{}}
	eligible := func(pr RegisteredPR) bool {
		since, routed := routes[pr.Repo]
		return routed && pr.pendingTeamNotice(scope) && !pr.FirstSeenAt.Before(since)
	}
	seen := make(map[string]bool, len(carry))
	const envelope = len(`{"candidates":[],"exhausted":false}`) + 1
	used := envelope
	cursorBytes := 0
	add := func(key string, pr RegisteredPR, fresh bool) bool {
		candidate := TeamCandidate{ID: TeamNoticeID(key), PR: key, Repo: pr.Repo, Number: pr.Number,
			FirstSeenAt: pr.FirstSeenAt, Workstream: pr.Workstream, ItemID: pr.ItemID, SliceID: pr.SliceID, SliceTitle: pr.SliceTitle}
		if item := s.Items[pr.ItemID]; item != nil {
			candidate.Ref, candidate.ItemTitle = item.Ref, item.Title
		}
		data, err := json.Marshal(candidate)
		next := PRCursor{Repo: pr.Repo, Number: pr.Number}
		nextBytes := cursorBytes
		if fresh {
			encoded, _ := json.Marshal(next)
			nextBytes = len(`,"next":`) + len(encoded)
		}
		oversized := err != nil || envelope+len(data)+1+nextBytes > NotifyRecordBudget
		if oversized {
			if fresh && envelope+nextBytes <= NotifyRecordBudget {
				if used+nextBytes > NotifyRecordBudget {
					return false
				}
				result.Next, cursorBytes = &next, nextBytes
			}
			return true
		}
		if len(result.Candidates) == limit || used+len(data)+1+nextBytes > NotifyRecordBudget {
			return false
		}
		if fresh {
			result.Next, cursorBytes = &next, nextBytes
		}
		used += len(data) + 1
		result.Candidates = append(result.Candidates, candidate)
		seen[key] = true
		return true
	}
	for _, key := range carry {
		if pr, ok := s.prRegistry[key]; ok && !seen[key] && eligible(pr) && !add(key, pr, false) {
			return result
		}
	}
	var fresh []PRCursor
	for key, pr := range s.prRegistry {
		position := PRCursor{Repo: pr.Repo, Number: pr.Number}
		if !seen[key] && eligible(pr) && (after == nil || comparePRCursor(position, *after) > 0) {
			fresh = append(fresh, position)
		}
	}
	slices.SortFunc(fresh, comparePRCursor)
	for _, position := range fresh {
		key := prKey(position.Repo, position.Number)
		if !add(key, s.prRegistry[key], true) {
			return result
		}
	}
	result.Exhausted = true
	return result
}

type prEnded struct {
	PR    string `json:"pr"`
	State string `json:"state"`
}

type TeamNotice struct {
	PR   string `json:"pr"`
	Team string `json:"team"`
}

type prNoticesRecorded struct {
	Notices []TeamNotice `json:"notices"`
}

func validPREnd(state string) bool {
	return state == "closed" || state == "merged"
}

func (e *Engine) RecordPREnded(ctx context.Context, actor, key, state string) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		if !validTeamPRKey(key) || !validPREnd(state) {
			return fail(CodeInvalid, "invalid PR identity or end state")
		}
		pr, ok := d.s.prRegistry[key]
		if !ok {
			return fail(CodeNotFound, "unknown PR identity")
		}
		if pr.EndedAt.IsZero() {
			d.emit(EvPREnded, prEnded{PR: key, State: state})
		}
		return nil
	})
}

func (e *Engine) RecordTeamNotices(ctx context.Context, actor string, notices []TeamNotice) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		if len(notices) < 1 || len(notices) > 100 {
			return fail(CodeInvalid, "record requires 1 to 100 PR notices")
		}
		event := prNoticesRecorded{}
		seen := make(map[string]bool, len(notices))
		for _, notice := range notices {
			pr, ok := d.s.prRegistry[notice.PR]
			if !ok || !validTeamPRKey(notice.PR) || !ValidWorkstreamName(notice.Team) {
				return fail(CodeInvalid, "invalid PR notice identity or team")
			}
			if !seen[notice.PR] && pr.NoticedAt.IsZero() && pr.EndedAt.IsZero() {
				seen[notice.PR] = true
				event.Notices = append(event.Notices, notice)
			}
		}
		if len(event.Notices) > 0 {
			d.emit(EvPRNoticesRecorded, event)
		}
		return nil
	})
}

func decodeTeamEvent(data json.RawMessage, payload any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected one team event payload")
	}
	return nil
}

func (s *State) applyPREnded(event Event) error {
	var payload prEnded
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	if _, ok := s.prRegistry[payload.PR]; !ok || !validPREnd(payload.State) {
		return fmt.Errorf("invalid pr_ended payload")
	}
	s.endRegisteredPR(payload.PR, payload.State, event.At)
	return nil
}

func (s *State) applyPRNoticesRecorded(event Event) error {
	var payload prNoticesRecorded
	if err := decodeTeamEvent(event.Data, &payload); err != nil {
		return err
	}
	if len(payload.Notices) < 1 || len(payload.Notices) > 100 {
		return fmt.Errorf("invalid pr_notices_recorded payload")
	}
	for _, notice := range payload.Notices {
		if _, ok := s.prRegistry[notice.PR]; !ok || !ValidWorkstreamName(notice.Team) {
			return fmt.Errorf("invalid pr_notices_recorded entry")
		}
	}
	for _, notice := range payload.Notices {
		pr := s.prRegistry[notice.PR]
		if pr.NoticedAt.IsZero() {
			pr.NoticedAt = event.At
			s.prRegistry[notice.PR] = pr
		}
	}
	return nil
}
