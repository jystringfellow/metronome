package ado

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func azStderrFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "az_stderr_"+name+".txt"))
	if err != nil || len(data) == 0 {
		t.Fatal(name, err)
	}
	return data
}

func preHTTPIssues(s publishState) []mirrorIssue {
	var issues []mirrorIssue
	for _, i := range s.MetronomeHealth.Issues {
		if preHTTPCode(i.Code) || holdCode(i.Code) {
			issues = append(issues, i)
		}
	}
	return issues
}

func TestMirrorPreHTTPFailureHoldsWithoutChargingOrDiscarding(t *testing.T) {
	for _, fixture := range []string{"login_expired", "login_missing", "token_rejected", "network_unreachable", "missing binary"} {
		t.Run(fixture, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.Retry = &RetryPolicy{Create: 3, Update: 3, Retire: 3, Lookup: 3}
			bound, fenced, queued := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created"), mirrorRecord(3, 3, "slice_created")
			runMirror(t, m, o, bound)
			m.uncertain = true
			runMirror(t, m, o, fenced)
			m.uncertain = false
			retire := mirrorRecord(4, 4, "slice_created")
			s := mirrorState(t, o)
			s.initMirror(o)
			update := s.Slices[workFor(bound).key()]
			update.Title, update.Failures, update.FailedRound = "Changed", 2, issueDigest("before")
			s.Pending[update.key()] = update
			fence := s.Ambiguous[workFor(fenced).key()]
			fence.Failures, fence.FailedRound = 2, issueDigest("before")
			s.Ambiguous[fence.key()] = fence
			create := workFor(queued)
			create.Title, create.Failures, create.FailedRound, create.Since = "Slice 3", 2, issueDigest("before"), 1
			s.Pending[create.key()] = create
			retiring := workFor(retire)
			retiring.Retire, retiring.LookupOnly, retiring.Attempted, retiring.Failures, retiring.FailedRound, retiring.Since = true, true, true, 2, issueDigest("before"), 1
			s.Pending[retiring.key()] = retiring
			storeMirrorState(t, o, s)
			before := clonePublishState(mirrorState(t, o))
			posts, patches := m.posts, len(m.patches[101])

			broken := func(context.Context, ...string) ([]byte, error) {
				if fixture == "missing binary" {
					return nil, fmt.Errorf("start: %w", exec.ErrNotFound)
				}
				return nil, &exec.ExitError{Stderr: azStderrFixture(t, fixture)}
			}
			want := map[string]string{"network_unreachable": azNetwork, "missing binary": azUnavailable}[fixture]
			if want == "" {
				want = azLoginRequired
			}
			for round := 0; round < 6; round++ {
				o.RoundID = fmt.Sprint("outage-", round)
				input := ""
				if round == 3 {
					input = mirrorInput(flow.Transition{Seq: 5, ItemID: "I3", Ref: "AB#12", Transition: "claimed"})
				}
				_, notes, err := publishRound(t, AZ{Run: broken}, o, input)
				if (input == "") != (err == nil) {
					t.Fatal(round, err, notes)
				}
				s = mirrorState(t, o)
				for _, entries := range []struct{ got, want map[string]sliceWork }{{s.Pending, before.Pending}, {s.Ambiguous, before.Ambiguous}, {s.Slices, before.Slices}} {
					if len(entries.got) != len(entries.want) {
						t.Fatal("pre-HTTP failure discarded work", round, s)
					}
					for key, w := range entries.want {
						if got, ok := entries.got[key]; !ok || got.Failures != w.Failures || got.ID != w.ID || got.Retire != w.Retire || got.LookupOnly != w.LookupOnly || got.Attempted != w.Attempted {
							t.Fatal("pre-HTTP failure charged or changed work held one charged failure short of every limit", round, key, got, w)
						}
					}
				}
				issues := preHTTPIssues(s)
				if len(issues) != 1 || issues[0].Code != want || issues[0].Key != "" || hasMirrorIssue(s, fence.key(), "retry_exhausted") {
					t.Fatal("want exactly one pre-HTTP issue", round, s.MetronomeHealth.Issues)
				}
				if strings.Count(notes, want) > 1 {
					t.Fatal("issue repeated within a round", notes)
				}
			}
			if m.posts != posts || len(m.patches[101]) != patches {
				t.Fatal("outage reached the server", m.posts, m.patches)
			}

			o.RoundID = "recovered"
			s = runMirror(t, m, o)
			if len(preHTTPIssues(s)) != 0 {
				t.Fatal("pre-HTTP issue outlived recovery", s.MetronomeHealth.Issues)
			}
			if m.items[101]["fields"].(map[string]any)["System.Title"] != "Changed" || s.Slices[fence.key()].ID != 102 || s.Slices[create.key()].ID == 0 || m.posts != posts+1 {
				t.Fatal("held work did not resume", s, m.posts)
			}
		})
	}
}

func TestMirrorPreHTTPCreateFailureIsNotUncertain(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	login := azStderrFixture(t, "login_missing")
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
			return nil, &exec.ExitError{Stderr: login}
		}
		return m.run(ctx, args...)
	}}
	r := mirrorRecord(1, 1, "slice_created")
	if _, notes, err := publishRound(t, az, o, mirrorInput(r)); err != nil {
		t.Fatal(err, notes)
	}
	s := mirrorState(t, o)
	w, ok := s.Pending[workFor(r).key()]
	if !ok || len(s.Ambiguous) != 0 || uncertainCreate(w) || w.Failures != 0 || hasMirrorIssue(s, w.key(), "create_ambiguous") || len(preHTTPIssues(s)) != 1 {
		t.Fatal("a login refusal became an uncertain POST, but az refused before sending so no child can exist", s)
	}
	o.RoundID = "recovered"
	s = runMirror(t, m, o)
	if s.Slices[w.key()].ID != 101 || len(s.Pending) != 0 || len(preHTTPIssues(s)) != 0 {
		t.Fatal(s)
	}
}

func TestMirrorRetireFenceSurvivesSupersessionAndRestart(t *testing.T) {
	for _, outcome := range []string{"found", "gives up"} {
		t.Run(outcome, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.Retry = &RetryPolicy{Create: 50, Update: 50, Retire: 5, Lookup: 50, CreateMinAge: time.Hour}
			now := time.Unix(1_800_000_000, 0)
			o.Now = func() time.Time { return now }
			round := 0
			var notes strings.Builder
			publish := func(records ...flow.Transition) publishState {
				t.Helper()
				round++
				now = now.Add(time.Hour)
				o.RoundID = fmt.Sprint(round)
				_, n, err := publishRound(t, m.az(), o, mirrorInput(records...))
				notes.WriteString(n)
				if err != nil {
					t.Fatal(err, n)
				}
				return mirrorState(t, o)
			}
			g1 := mirrorRecord(1, 1, "slice_created")
			key := workFor(g1).key()
			m.uncertain, m.hidden = true, true
			publish(g1)
			m.uncertain = false
			superseded := mirrorRecord(2, 1, "slice_superseded")
			g2 := mirrorRecord(3, 1, "slice_created")
			g2.PlanGen, g2.SliceCreatedSeq = 2, 3
			g2Superseded := mirrorRecord(4, 1, "slice_superseded")
			g2Superseded.PlanGen, g2Superseded.SliceCreatedSeq = 2, 3
			g3 := mirrorRecord(5, 1, "slice_created")
			g3.PlanGen, g3.SliceCreatedSeq = 3, 5
			for _, page := range [][]flow.Transition{{superseded}, {g2}, {g2Superseded, g3}, {superseded}} {
				s := publish(page...)
				w := s.Pending[key]
				if !w.Retire || !uncertainCreate(w) || hasMirrorIssue(s, key, "retry_exhausted") || !s.MetronomeHealth.HasPending {
					t.Fatal("retirement obligation was dropped after a fresh process reloaded state from disk", round, s)
				}
			}
			s := mirrorState(t, o)
			if w := s.Pending[key]; w.Failures != 4 || s.Slices[workFor(g3).key()].ID == 0 {
				t.Fatal(w, s.Slices)
			}
			marker, retired := workFor(g1).markers(o.Instance)
			if outcome == "found" {
				m.hidden = false
				s = publish()
				tags := m.items[101]["fields"].(map[string]any)["System.Tags"]
				if len(s.Pending) != 0 || len(s.Ambiguous) != 0 || tags != retired || m.posts != 3 {
					t.Fatal("found child was not retired", s, tags, m.posts)
				}
				for _, i := range s.MetronomeHealth.Issues {
					if i.Key == key {
						t.Fatal("retired obligation left an issue", i)
					}
				}
				return
			}
			s = publish()
			if _, ok := s.Pending[key]; ok || !hasMirrorIssue(s, key, "retry_exhausted") || m.posts != 3 {
				t.Fatal("obligation did not give up at the retire limit", s, m.posts)
			}
			for _, i := range s.MetronomeHealth.Issues {
				if i.Key == key && i.Code == "retry_exhausted" && !strings.Contains(i.Summary, marker) {
					t.Fatal("give-up issue does not name the marker", i)
				}
			}
			if !strings.Contains(notes.String(), marker) {
				t.Fatal(notes.String())
			}
		})
	}
}

func TestMirrorHeldAndFencedWorkCountsTowardBudgets(t *testing.T) {
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 1000
	s := mirrorState(t, o)
	s.initMirror(o)
	for i := 1; i <= mirrorOperationCap+1; i++ {
		w := workFor(mirrorRecord(int64(i), i, "slice_created"))
		w.LookupOnly, w.Attempted, w.Since = true, true, 1
		if i%2 == 0 {
			w.Retire = true
			s.Pending[w.key()] = w
		} else {
			s.Ambiguous[w.key()] = w
		}
	}
	probe := clonePublishState(s)
	if code := probe.check(); code != "queue_full" {
		t.Fatal("fenced work escaped the operation cap", code)
	}
	storeMirrorState(t, o, s)
	login := azStderrFixture(t, "login_expired")
	_, notes, err := publishRound(t, AZ{Run: func(context.Context, ...string) ([]byte, error) {
		return nil, &exec.ExitError{Stderr: login}
	}}, o, "")
	saved := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "queue_full") || saved.Failure != "queue_full" || len(saved.Pending)+len(saved.Ambiguous) != mirrorOperationCap+1 {
		t.Fatal("held fences escaped the operation cap or were discarded", err, notes, saved.Failure)
	}
	big := mirrorState(t, o)
	big.Pending, big.Ambiguous = map[string]sliceWork{}, map[string]sliceWork{}
	for i := 1; i <= 10; i++ {
		w := workFor(mirrorRecord(int64(i), i, "slice_created"))
		w.LookupOnly, w.Attempted, w.Since, w.Title = true, true, 1, strings.Repeat("x", mirrorStateBudget/10)
		big.Ambiguous[w.key()] = w
	}
	if code := big.check(); code != "state_budget" {
		t.Fatal("fenced work escaped the state budget", code)
	}
}
