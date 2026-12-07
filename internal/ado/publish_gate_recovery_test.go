package ado

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorExhaustedOrdinaryStateIsNotReplayed(t *testing.T) {
	for _, completion := range []string{"done", "dropped"} {
		t.Run(completion, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"] = map[string]string{"claimed": "Doing"}
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			m.failChildPatch = true
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			az := m.az()
			az.now = func() time.Time { return clock }
			for round := 0; round < 5; round++ {
				input := ""
				if round == 0 {
					input = mirrorInput(mirrorRecord(2, 1, "claimed"))
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
				clock = clock.Add(6 * time.Hour)
			}
			s := mirrorState(t, o)
			bound := s.Slices[workFor(r).key()]
			if bound.ID != 101 || bound.State != "" || bound.Failures != 0 || bound.FailedRound != "" || bound.FirstFailed != 0 || len(s.Pending) != 0 || !hasMirrorIssue(s, bound.key(), "retry_exhausted") {
				t.Fatal(s)
			}
			patches := len(m.patches[101])
			m.failChildPatch = false
			// Unmapped slice transitions must not revive the exhausted State either.
			s = runMirror(t, m, o, mirrorRecord(3, 1, "merged"))
			s = runMirror(t, m, o, flow.Transition{Seq: 4, ItemID: r.ItemID, Ref: r.Ref, Transition: completion})
			if len(s.Slices)+len(s.Pending) != 0 || len(m.patches[101]) != patches || m.posts != 1 || m.items[101]["fields"].(map[string]any)["System.State"] != "New" {
				t.Fatal(s, m.patches[101])
			}
		})
	}
}

func TestMirrorCompletionPrunesScopesAfterWorkFinishes(t *testing.T) {
	for _, mode := range []string{"discard create", "pending finalize", "ambiguous finalize", "invalid retirement"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.RoundID = "completion"
			o.TypeMapping["Task"]["done"] = "Done"
			r := mirrorRecord(1, 1, "slice_created")
			s := mirrorState(t, o)
			if mode != "discard create" {
				s = runMirror(t, m, o, r)
			}
			s.initMirror(o)
			w := workFor(r)
			if mode == "discard create" {
				w.Title = "Never attempted"
			} else {
				w = s.Slices[w.key()]
				w.Title = "Updated"
			}
			if mode == "ambiguous finalize" {
				w.ID = 0
				w.Attempted = true
				w.LookupOnly = true
				delete(s.Slices, w.key())
				s.Ambiguous[w.key()] = w
			} else {
				if mode == "invalid retirement" {
					w.Retire = true
					o.TypeMapping["Task"]["dropped"] = "Invalid"
					m.invalid = true
				}
				s.Pending[w.key()] = w
			}
			for i := 1; i <= 300; i++ {
				issue := workFor(r)
				issue.SliceID = fmt.Sprintf("I3.%d", i)
				s.issue(issue, "retry_exhausted", nil)
			}
			other := workFor(r)
			other.Ref = "AB#13"
			other.ItemID = "I4"
			other.SliceID = "I4.1"
			s.issue(other, "create_failed", nil)
			scopeCount := 0
			for key, issue := range s.MetronomeHealth.Omitted {
				if strings.HasPrefix(key, "scope:") && issue.Ref == r.Ref {
					scopeCount++
				}
			}
			if scopeCount == 0 {
				t.Fatal("fixture has no aggregate scopes")
			}
			// Exercise finishItem before the next drain can reconcile its pending work.
			s.Round.Drained = true
			storeMirrorState(t, o, s)
			done := flow.Transition{Seq: 2, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"}
			s = runMirror(t, m, o, done)
			if len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth == nil {
				t.Fatal(s)
			}
			h := s.MetronomeHealth
			if h.IssuesOverflow != 1 || len(h.Omitted) != 1 {
				t.Fatal(h)
			}
			for _, issue := range h.Omitted {
				if issue.Ref != other.Ref {
					t.Fatal(issue)
				}
			}
			if _, ok := h.TrackedRefs[other.Ref]; !ok {
				t.Fatal(h)
			}
			if mode == "invalid retirement" {
				if !hasMirrorIssue(s, w.key(), "invalid_state") {
					t.Fatal("new retirement diagnostic erased", h)
				}
			} else if _, ok := h.TrackedRefs[r.Ref]; ok {
				t.Fatal("completed ref leaked", h)
			}
			if mode == "discard create" && m.posts != 0 {
				t.Fatal("discarded create was posted", m.posts)
			}
		})
	}
}

func TestMirrorCompletionIssueOverflowDoesNotBecomeNegative(t *testing.T) {
	s := publishState{}
	o := mirrorOptions(t)
	s.initMirror(o)
	w := workFor(mirrorRecord(1, 1, "slice_created"))
	s.MetronomeHealth.Omitted = map[string]omittedIssue{
		"scope:old/retry_exhausted": {Ref: w.Ref, Code: "retry_exhausted", Count: 3},
	}
	s.MetronomeHealth.IssuesOverflow = 1
	s.clearFinishedIssues(w.Ref, w.Adopted)
	if s.MetronomeHealth.IssuesOverflow != 0 || len(s.MetronomeHealth.Omitted) != 0 {
		t.Fatal(s.MetronomeHealth)
	}
}

func TestMirrorRecoveredLookupMissingClearsHold(t *testing.T) {
	for _, phrase := range []string{"Unauthorized", "Proxy Authentication Required", "Forbidden", "TooManyRequests"} {
		t.Run(phrase, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			r := mirrorRecord(1, 1, "pr_open")
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					return nil, azReason(phrase)
				}
				return m.run(ctx, args...)
			}}
			if _, _, err := publishRound(t, az, o, mirrorInput(r)); err != nil {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			w := s.Pending[workFor(r).key()]
			if !w.LookupOnly || w.Attempted {
				t.Fatal(s)
			}
			held := 0
			for _, code := range []string{"create_auth_required", "create_forbidden", "create_rate_limited"} {
				if hasMirrorIssue(s, w.key(), code) {
					held++
				}
			}
			if held != 1 {
				t.Fatal(s.MetronomeHealth)
			}
			s = runMirror(t, m, o)
			if !hasMirrorIssue(s, w.key(), "child_missing") || len(s.Pending) != 0 || m.posts != 0 {
				t.Fatal(s, m.posts)
			}
			for _, code := range []string{"create_auth_required", "create_forbidden", "create_rate_limited"} {
				if hasMirrorIssue(s, w.key(), code) {
					t.Fatal("resolved hold remains", s.MetronomeHealth)
				}
			}
		})
	}
}

func TestMirrorTerminalOutcomesClearOnlyTheirHolds(t *testing.T) {
	for _, terminal := range []string{"child_missing", "create_failed", "create_config", "marker_elsewhere", "ambiguous_marker", "retry_exhausted"} {
		t.Run(terminal, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			p := retryPublisher(t, m.az(), o, publishState{})
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			other := workFor(mirrorRecord(2, 2, "slice_created"))
			// Occupy displayed issue slots so some hold diagnostics are compacted too.
			for i := 1; i <= 20; i++ {
				issue := other
				issue.SliceID = fmt.Sprintf("I3.%d", i+10)
				p.state.issue(issue, "create_failed", nil)
			}
			for _, code := range []string{"create_auth_required", "create_forbidden", "create_rate_limited"} {
				p.state.issue(w, code, nil)
				p.state.issue(other, code, nil)
			}
			p.terminal(w, terminal)
			if err := p.commit(); err != nil {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			for _, code := range []string{"create_auth_required", "create_forbidden", "create_rate_limited"} {
				for _, issue := range s.MetronomeHealth.Issues {
					if issue.Key == w.key() && issue.Code == code {
						t.Fatal(issue)
					}
				}
				if _, ok := s.MetronomeHealth.Omitted[issueDigest(w.key())+"/"+code]; ok {
					t.Fatal(s.MetronomeHealth)
				}
				if _, ok := s.MetronomeHealth.Omitted[issueDigest(other.key())+"/"+code]; !ok {
					t.Fatal("another slice's hold cleared", s.MetronomeHealth)
				}
			}
		})
	}
}

func TestMirrorCompletionRetainsNewOmittedRetirementIssue(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.RoundID = "completion"
	r := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, r)
	s.initMirror(o)
	w := s.Slices[workFor(r).key()]
	w.Retire = true
	s.Pending[w.key()] = w
	o.TypeMapping["Task"]["dropped"] = "Invalid"
	m.invalid = true
	// Other items occupy the displayed and individual omission slots. Both the old
	// and newly rejected retirement States must share the completed item's scope.
	for _, ref := range []string{"AB#13", r.Ref} {
		for i := 1; i <= 300; i++ {
			issue := workFor(r)
			issue.Ref = ref
			issue.SliceID = fmt.Sprintf("I3.%d", i)
			s.issue(issue, "invalid_state", nil)
		}
	}
	s.Round.Drained = true
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, flow.Transition{Seq: 2, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"})
	if len(s.Slices)+len(s.Pending) != 0 || s.MetronomeHealth == nil {
		t.Fatal(s)
	}
	remaining := 0
	for key, issue := range s.MetronomeHealth.Omitted {
		if issue.Ref == r.Ref {
			if !strings.HasPrefix(key, "scope:") || issue.Code != "invalid_state" {
				t.Fatal(issue)
			}
			remaining += issue.Count
		}
	}
	if remaining != 1 || s.MetronomeHealth.IssuesOverflow != 281 {
		t.Fatal("old omitted diagnostics must clear while the new rejection survives", remaining, s.MetronomeHealth)
	}
}
