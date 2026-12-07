package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestAZHoldClassificationEveryResource(t *testing.T) {
	for _, resource := range []string{"wiql", "workitemsbatch", "workitems", "workitemtypes", "workitemtypefields"} {
		for _, method := range []string{"GET", "POST", "PATCH"} {
			for phrase, status := range map[string]int{"Unauthorized": 401, "Proxy Authentication Required": 407, "Forbidden": 403, "TooManyRequests": 429} {
				for _, diagnostic := range []string{"status code '" + phrase + "'", fmt.Sprintf("HTTP %d", status), fmt.Sprintf("Operation returned a %d status code.", status)} {
					args := []string{"--resource", resource, "--http-method", method}
					if got := classifyAZInvocationStatus([]byte(diagnostic+" secret-sentinel"), args); got != status {
						t.Fatal(resource, method, diagnostic, got)
					}
					if got := classifyAZInvocationStatus([]byte(diagnostic+" HTTP 400"), args); got != 0 {
						t.Fatal("conflicting diagnostics", resource, method, got)
					}
				}
			}
		}
	}
	for _, diagnostic := range []string{"Unauthorized", "401 records", "HTTP 4010", "TF401232", "Proxy Authentication Required"} {
		if got := classifyAZStatus([]byte(diagnostic)); got != 0 {
			t.Fatal(diagnostic, got)
		}
	}
}

func retryPublisher(t *testing.T, az AZ, o PublishOptions, s publishState) *slicePublisher {
	t.Helper()
	s.initMirror(o)
	return &slicePublisher{az: az, ctx: t.Context(), o: o, state: s, durable: clonePublishState(s), types: workItemTypes{}, out: io.Discard, notes: io.Discard, counts: map[string]int{}, failed: map[string]bool{}}
}

func TestMirrorHoldsEveryChildCall(t *testing.T) {
	for _, phrase := range []string{"Unauthorized", "Proxy Authentication Required", "Forbidden", "TooManyRequests", "The requested resource requires user authentication: https://example.com/", "Operation returned a 403 status code.", "Please run 'az login' to setup account.", "Before you can run Azure DevOps commands, you need to run the login command(az login if using AAD/MSA identity else az devops login if using PAT token) to setup account."} {
		for _, mode := range []string{"wiql", "marker batch", "GET", "PATCH", "type", "fields", "invalid metadata", "revision", "fallback", "retire PATCH"} {
			t.Run(phrase+"/"+mode, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				r := mirrorRecord(1, 1, "slice_created")
				s := runMirror(t, m, o, r)
				s.initMirror(o)
				w := s.Slices[workFor(r).key()]
				w.Title, w.State = "Changed", "Doing"
				if slices.Contains([]string{"wiql", "marker batch", "type", "fields"}, mode) {
					w.ID = 0
				}
				if mode == "type" || mode == "fields" {
					w.SliceID = "I3.2"
				}
				if mode == "revision" {
					w.Title = ""
				}
				if mode == "fallback" {
					w.State = "Invalid"
				}
				if mode == "retire PATCH" {
					w.Retire = true
				}
				held, patches, childCalls := false, 0, 0
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if held {
						t.Fatal("call after hold", args)
					}
					childCalls++
					if slices.Contains(args, "workitems") && slices.Contains(args, "PATCH") {
						patches++
					}
					fail := (mode == "wiql" && slices.Contains(args, "wiql")) ||
						(mode == "marker batch" && slices.Contains(args, "workitemsbatch")) ||
						(mode == "GET" && slices.Contains(args, "workitems") && slices.Contains(args, "GET")) ||
						((mode == "PATCH" || mode == "retire PATCH") && slices.Contains(args, "PATCH")) ||
						((mode == "type" || mode == "invalid metadata") && slices.Contains(args, "workitemtypes")) ||
						(mode == "fields" && slices.Contains(args, "workitemtypefields")) ||
						(mode == "revision" && slices.Contains(args, "workitemsbatch")) ||
						(mode == "fallback" && patches == 2)
					if fail {
						held = true
						if strings.HasPrefix(phrase, "The requested") || strings.HasPrefix(phrase, "Operation returned a ") || strings.HasPrefix(phrase, "Please run") || strings.HasPrefix(phrase, "Before you can") {
							return nil, &exec.ExitError{Stderr: []byte(phrase + " secret-sentinel")}
						}
						return nil, azReason(phrase)
					}
					if (mode == "invalid metadata" || mode == "revision" || mode == "fallback") && slices.Contains(args, "PATCH") {
						return nil, azReason("Bad Request")
					}
					if mode == "revision" && slices.Contains(args, "workitemtypes") {
						return []byte(`{"states":[{"name":"New"},{"name":"Doing"}],"transitions":{"New":[{"to":"New"}]}}`), nil
					}
					return m.run(ctx, args...)
				}}
				p := retryPublisher(t, az, o, s)
				if err := p.apply(w); err != nil {
					t.Fatal(err)
				}
				if !held || !p.state.Round.RateLimited {
					t.Fatal(mode, p.state)
				}
				saved := mirrorState(t, o)
				queued, ok := saved.Pending[w.key()]
				if !ok || queued.Failures != 0 || queued.FirstFailed != 0 {
					t.Fatal(saved)
				}
				calls := childCalls
				if err := p.apply(w); err != nil {
					t.Fatal(err)
				}
				if childCalls != calls {
					t.Fatal("hold ignored")
				}
				// A fresh invocation retries the same work, without creating a duplicate.
				if _, _, err := publishRound(t, m.az(), o, ""); err != nil {
					t.Fatal(err)
				}
				if m.posts > 2 || len(mirrorState(t, o).Pending) != 0 {
					t.Fatal(m.posts, mirrorState(t, o))
				}
			})
		}
	}
}

func TestMirrorAllCallsUnauthorizedOutageRecoversLosslessly(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.TypeMapping["Task"]["done"] = "Done"
	var records []flow.Transition
	for i := 1; i <= 4; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	s := runMirror(t, m, o, records...)
	s.initMirror(o)
	for i := 1; i <= 4; i++ {
		w := s.Slices[workFor(records[i-1]).key()]
		switch i {
		case 1:
			w.Title = "Updated"
		case 2:
			w.Retire = true
		case 3:
			w.Finalize = true
			w.State = "Done"
		case 4:
			w.ID = 0
			w.LookupOnly = true
			w.LookupTracking = true
			w.Attempted = true
			w.Failures = 1
			w.FirstFailed = 1700000000
			s.Ambiguous[w.key()] = w
			continue
		}
		s.Pending[w.key()] = w
	}
	create := workFor(mirrorRecord(5, 5, "slice_created"))
	create.Title = "New child"
	s.Pending[create.key()] = create
	storeMirrorState(t, o, s)
	before := clonePublishState(s)
	calls := 0
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return clock }
	az := AZ{Run: func(context.Context, ...string) ([]byte, error) { calls++; return nil, azReason("Unauthorized") }}
	for round := 1; round <= 8; round++ {
		clock = clock.Add(24 * time.Hour)
		o.RoundID = fmt.Sprint(round)
		if _, _, err := publishRound(t, az, o, ""); err != nil {
			t.Fatal(err)
		}
		s = mirrorState(t, o)
		if len(s.Pending) != 4 || len(s.Ambiguous) != 1 || calls != round {
			t.Fatal(calls, s)
		}
		for _, entries := range []map[string]sliceWork{s.Pending, s.Ambiguous} {
			for key, w := range entries {
				prior := before.Pending[key]
				if w.LookupOnly {
					prior = before.Ambiguous[key]
				}
				if w.Failures != prior.Failures || w.FirstFailed != prior.FirstFailed || hasMirrorIssue(s, key, "retry_exhausted") {
					t.Fatal(w, prior)
				}
			}
		}
	}
	// A parent batch failure cannot acknowledge new input, even after the drain was held.
	event := mirrorRecord(6, 6, "slice_created")
	if _, _, err := publishRound(t, az, o, mirrorInput(event)); err == nil {
		t.Fatal("parent read should fail")
	}
	if mirrorState(t, o).completed(event) {
		t.Fatal("acknowledged unread parent")
	}
	o.RoundID = "recovered"
	s = runMirror(t, m, o, event)
	if len(s.Pending)+len(s.Ambiguous) != 0 || m.posts != 6 || len(s.Slices) != 4 {
		t.Fatal(m.posts, s)
	}
	if got := m.items[101]["fields"].(map[string]any)["System.Title"]; got != "Updated" {
		t.Fatal(got)
	}
	if got := m.items[103]["fields"].(map[string]any)["System.State"]; got != "Done" {
		t.Fatal(got)
	}
	if got := m.items[102]["fields"].(map[string]any)["System.Tags"].(string); !strings.Contains(got, "slice-retired:") {
		t.Fatal(got)
	}
}

func TestMirrorRetryRequiresRoundsAndElapsedTime(t *testing.T) {
	for _, mode := range []string{"legacy", "minutes", "elapsed only", "backward", "both"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			o.now = func() time.Time { return clock }
			az := AZ{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("outage") }}
			p := retryPublisher(t, az, o, publishState{})
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			w.Title = "Queued"
			if mode == "legacy" {
				w.Failures = mirrorRetryLimit
			}
			if err := p.failedWork(w, "lookup_failed"); err != nil {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			w = s.Pending[w.key()]
			if w.FirstFailed != clock.Unix() {
				t.Fatal("first failure not persisted", w)
			}
			rounds := 2
			switch mode {
			case "minutes":
				rounds = 20
				clock = clock.Add(time.Minute)
			case "backward":
				rounds = 6
				clock = clock.Add(-48 * time.Hour)
			case "both":
				rounds = 6
				clock = clock.Add(24 * time.Hour)
			case "elapsed only":
				clock = clock.Add(48 * time.Hour)
			case "legacy":
				clock = clock.Add(time.Minute)
			}
			// Each reload is a new unnamed invocation.
			for i := 1; i < rounds; i++ {
				p = retryPublisher(t, az, o, mirrorState(t, o))
				if err := p.apply(w); err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
				if next, ok := s.Pending[w.key()]; ok {
					w = next
				}
			}
			if mode == "both" {
				if !hasMirrorIssue(s, w.key(), "retry_exhausted") || len(s.Pending) != 0 {
					t.Fatal(s)
				}
			} else {
				if len(s.Pending) != 1 || hasMirrorIssue(s, w.key(), "retry_exhausted") {
					t.Fatal(s)
				}
				s = runMirror(t, m, o)
				if len(s.Pending) != 0 || m.posts != 1 {
					t.Fatal(s, m.posts)
				}
			}
		})
	}
}

func TestMirrorExhaustedBindingStillFinalizes(t *testing.T) {
	for _, completion := range []string{"done", "dropped"} {
		t.Run(completion, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"][completion] = "Done"
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			m.failChildPatch = true
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			az := m.az()
			o.now = func() time.Time { return clock }
			update := mirrorRecord(2, 1, "slice_updated")
			update.SliceTitle = "Changed"
			for i := 0; i < 5; i++ {
				input := ""
				if i == 0 {
					input = mirrorInput(update)
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
				clock = clock.Add(6 * time.Hour)
			}
			s := mirrorState(t, o)
			if len(s.Pending) != 0 || s.Slices[workFor(r).key()].ID != 101 || !hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") {
				t.Fatal(s)
			}
			m.failChildPatch = false
			s = runMirror(t, m, o, flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: completion})
			if len(s.Slices)+len(s.Pending) != 0 || m.posts != 1 || m.items[101]["fields"].(map[string]any)["System.State"] != "Done" {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorUncertainPOSTStartsFreshLookupAllowance(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	unavailable := true
	lookups := 0
	o.now = func() time.Time { return clock }
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "wiql") {
			lookups++
		}
		if unavailable && slices.Contains(args, "workitemtypes") {
			return nil, errors.New("preflight outage")
		}
		return m.run(ctx, args...)
	}}
	r := mirrorRecord(1, 1, "slice_created")
	for i := 0; i < 4; i++ {
		input := ""
		if i == 0 {
			input = mirrorInput(r)
		}
		if _, _, err := publishRound(t, az, o, input); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(8 * time.Hour)
	}
	unavailable = false
	m.uncertain = true
	m.hidden = true
	if _, _, err := publishRound(t, az, o, ""); err != nil {
		t.Fatal(err)
	}
	s := mirrorState(t, o)
	w := s.Ambiguous[workFor(r).key()]
	if w.Failures != 0 || w.FirstFailed != 0 || !w.LookupTracking || !w.LookupOnly || m.posts != 1 {
		t.Fatal(w, m.posts)
	}
	before := lookups
	clock = clock.Add(time.Minute)
	if _, _, err := publishRound(t, az, o, ""); err != nil {
		t.Fatal(err)
	}
	s = mirrorState(t, o)
	if lookups <= before || len(s.Ambiguous) != 1 || m.posts != 1 {
		t.Fatal(lookups, s, m.posts)
	}
	m.hidden = false
	m.uncertain = false
	s = runMirror(t, m, o)
	if len(s.Ambiguous) != 0 || s.Slices[w.key()].ID != 101 || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
}

func TestMirrorCoalescingResetsOnlyChangedPayload(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	p := retryPublisher(t, m.az(), o, publishState{})
	r := mirrorRecord(1, 1, "slice_created")
	w := workFor(r)
	w.Title = r.SliceTitle
	w.Failures = 4
	w.FirstFailed = 1700000000
	w.FailedRound = "old"
	w.Attempted = true
	w.LookupOnly = true
	same := p.coalesce(w, r)
	if same.Failures != 4 || same.FirstFailed != w.FirstFailed {
		t.Fatal(same)
	}
	for _, mode := range []string{"title", "state", "PR"} {
		changed := r
		switch mode {
		case "title":
			changed.Transition = "slice_updated"
			changed.SliceTitle = "Changed"
		case "state":
			changed.Transition = "claimed"
		case "PR":
			changed.Transition = flow.EvPRAdopted
			changed.PR = &flow.TransitionPR{Repo: "acme/app", Number: 1}
		}
		next := p.coalesce(w, changed)
		if next.Failures != 0 || next.FirstFailed != 0 || next.FailedRound != "" || !next.Attempted || !next.LookupOnly {
			t.Fatal(mode, next)
		}
		// A stale queued copy cannot restore the previous history.
		p.state.Pending[w.key()] = w
		if err := p.failedWork(next, "lookup_failed"); err != nil {
			t.Fatal(err)
		}
		if got := p.state.Ambiguous[w.key()].Failures; got != 1 {
			t.Fatal(mode, got)
		}
	}
}

func TestMirrorCompletionPrunesTerminalAndOmittedIssues(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	a := workFor(mirrorRecord(1, 1, "slice_created"))
	b := a
	b.Ref = "AB#13"
	b.SliceID = "I4.1"
	b.ItemID = "I4"
	for i := 1; i <= 300; i++ {
		w := a
		w.SliceID = fmt.Sprintf("I3.%d", i)
		s.issue(w, "retry_exhausted", nil)
	}
	s.issue(b, "create_failed", nil)
	storeMirrorState(t, o, s)
	done := flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
	s = runMirror(t, m, o, done)
	if s.MetronomeHealth == nil || s.MetronomeHealth.IssuesOverflow != 1 || len(s.MetronomeHealth.Omitted) != 1 {
		t.Fatal(s)
	}
	data, _ := json.Marshal(s.MetronomeHealth)
	if strings.Contains(string(data), a.Ref) || !strings.Contains(string(data), b.Ref) {
		t.Fatal(string(data))
	}
}

func TestMirrorParentPATCHHoldDoesNotAcknowledgeInput(t *testing.T) {
	for _, phrase := range []string{"Unauthorized", "Proxy Authentication Required", "Forbidden", "TooManyRequests"} {
		t.Run(phrase, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			created := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, created)
			o.Mapping["claimed"] = "Invalid"
			calls := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "PATCH") && slices.Contains(args, "id=12") {
					calls++
					return nil, azReason(phrase)
				}
				if calls > 0 {
					t.Fatal("provider call after parent PATCH hold", args)
				}
				return m.run(ctx, args...)
			}}
			claimed := mirrorRecord(2, 1, "claimed")
			if _, _, err := publishRound(t, az, o, mirrorInput(claimed)); err == nil {
				t.Fatal("parent error acknowledged")
			}
			s := mirrorState(t, o)
			if calls != 1 || s.completed(claimed) || s.Slices[workFor(created).key()].ID != 101 {
				t.Fatal(calls, s)
			}
			o.Mapping["claimed"] = "Doing"
			s = runMirror(t, m, o, claimed)
			if !s.completed(claimed) || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorExhaustedTerminalIntentRetainsBinding(t *testing.T) {
	for _, intent := range []string{"retire", "finalize"} {
		t.Run(intent, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Done"
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			m.failChildPatch = true
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			az := m.az()
			o.now = func() time.Time { return clock }
			event := mirrorRecord(2, 1, "slice_superseded")
			if intent == "finalize" {
				event = flow.Transition{Seq: 2, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"}
			}
			for i := 0; i < 5; i++ {
				input := ""
				if i == 0 {
					input = mirrorInput(event)
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
				clock = clock.Add(6 * time.Hour)
			}
			s := mirrorState(t, o)
			bound := s.Slices[workFor(r).key()]
			if bound.ID != 101 || len(s.Pending) != 0 || !hasMirrorIssue(s, bound.key(), "retry_exhausted") {
				t.Fatal(s)
			}
			m.failChildPatch = false
			if intent == "retire" {
				s = runMirror(t, m, o, flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"})
				tags := m.items[101]["fields"].(map[string]any)["System.Tags"].(string)
				if !strings.Contains(tags, "slice-retired:") || len(s.Slices) != 0 {
					t.Fatal(s, tags)
				}
			} else {
				// Identical completion must preserve the exhausted allowance and diagnostic.
				event.Seq = 3
				patches := len(m.patches[101])
				if _, _, err := publishRound(t, az, o, mirrorInput(event)); err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
				if len(m.patches[101]) != patches || s.Slices[bound.key()].FirstFailed != bound.FirstFailed || !hasMirrorIssue(s, bound.key(), "retry_exhausted") {
					t.Fatal(s)
				}
				// A different terminal target is new intent and may reconcile the known child.
				o.TypeMapping["Task"]["dropped"] = "Doing"
				event.Seq = 4
				event.Transition = "dropped"
				s = runMirror(t, m, o, event)
				if len(s.Slices) != 0 || m.items[101]["fields"].(map[string]any)["System.State"] != "Doing" {
					t.Fatal(s)
				}
			}
			if m.posts != 1 {
				t.Fatal(m.posts)
			}
		})
	}
}

func TestAZLoginRequiredClassificationEveryResource(t *testing.T) {
	for _, diagnostic := range []string{
		"Please run 'az login' to setup account.",
		"Please run \"az devops login\" to setup account.",
		"Please run `az login` to set up account.",
		"Before you can run Azure DevOps commands, you need to run the login command(az login if using AAD/MSA identity else az devops login if using PAT token) to setup account.",
	} {
		for _, resource := range []string{"wiql", "workitemsbatch", "workitems", "workitemtypes", "workitemtypefields"} {
			for _, method := range []string{"GET", "POST", "PATCH"} {
				args := []string{"--resource", resource, "--http-method", method}
				if got := classifyAZInvocationStatus([]byte(diagnostic), args); got != 401 {
					t.Fatal(resource, method, diagnostic, got)
				}
				if got := classifyAZInvocationStatus([]byte(diagnostic+" HTTP 403"), args); got != 0 {
					t.Fatal("contradictory diagnostic classified", resource, method, got)
				}
			}
		}
	}
	for _, diagnostic := range []string{"login failed", "run the login command", "Please run migrations before az login", "Please run 'az login-helper' to setup account", "Before you can run commands, you need to run the login command(az login)", "TF401320: Rule Error"} {
		if got := classifyAZStatus([]byte(diagnostic)); got != 0 {
			t.Fatal(diagnostic, got)
		}
	}
}

func TestMirrorLoginHoldAcrossPagesAndRecovery(t *testing.T) {
	for _, mode := range []string{"create", "PATCH"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			o.now = func() time.Time { return clock }
			r := mirrorRecord(1, 1, "slice_created")
			var s publishState
			if mode == "PATCH" {
				s = runMirror(t, m, o, r)
			} else {
				s = mirrorState(t, o)
			}
			s.initMirror(o)
			w := workFor(r)
			if mode == "PATCH" {
				w = s.Slices[w.key()]
			}
			w.Title, w.State = "Queued", "Doing"
			w.Failures, w.FirstFailed = 2, clock.Add(-48*time.Hour).Unix()
			s.Pending[w.key()] = w
			storeMirrorState(t, o, s)
			childCalls, held := 0, false
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitemsbatch") {
					return m.run(ctx, args...)
				}
				if held {
					t.Fatal("child call after login hold", args)
				}
				childCalls++
				if slices.Contains(args, "workitems") && slices.Contains(args, map[string]string{"create": "POST", "PATCH": "PATCH"}[mode]) {
					held = true
					return nil, &exec.ExitError{Stderr: []byte("Please run 'az login' to setup account. secret-sentinel")}
				}
				return m.run(ctx, args...)
			}}
			o.RoundID = "held"
			if _, notes, err := publishRound(t, az, o, ""); err != nil || strings.Contains(notes, "secret-sentinel") {
				t.Fatal(err, notes)
			}
			calls := childCalls
			initial := mirrorState(t, o).Pending[w.key()]
			if initial.Failures != w.Failures || initial.FirstFailed != w.FirstFailed {
				t.Fatal("hold spent failure allowance", initial, w)
			}
			update := mirrorRecord(2, 1, "slice_updated")
			update.SliceTitle = "Changed during hold"
			if _, notes, err := publishRound(t, az, o, mirrorInput(update)); err != nil || strings.Contains(notes, "secret-sentinel") || childCalls != calls {
				t.Fatal(err, notes, childCalls, calls)
			}
			s = mirrorState(t, o)
			queued := s.Pending[w.key()]
			// A changed payload resets the allowance; a held round never spends it.
			if !held || len(s.Ambiguous) != 0 || queued.Failures != 0 || queued.FirstFailed != 0 || queued.Title != update.SliceTitle || !hasMirrorIssue(s, w.key(), "create_auth_required") {
				t.Fatal(s)
			}
			o.RoundID = "recovered"
			s = runMirror(t, m, o)
			if len(s.Pending)+len(s.Ambiguous) != 0 || m.posts != 1 || hasMirrorIssue(s, w.key(), "create_auth_required") || m.items[101]["fields"].(map[string]any)["System.Title"] != update.SliceTitle {
				t.Fatal(s, m.posts)
			}
		})
	}
}
