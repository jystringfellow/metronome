package ado

import (
	"context"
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

func azReason(reason string) error {
	return newAZExit(1, map[string]int{"Bad Request": 400, "Unauthorized": 401, "Forbidden": 403, "Not Found": 404, "Proxy Authentication Required": 407, "Conflict": 409, "Precondition Failed": 412, "TooManyRequests": 429}[reason])
}

func TestAZExplicitHTTPStatus(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 407, 409, 412, 429} {
		for _, resource := range []string{"wiql", "workitemsbatch", "workitems", "workitemtypes", "workitemtypefields"} {
			for _, method := range []string{"GET", "POST", "PATCH"} {
				az := AZ{Run: func(context.Context, ...string) ([]byte, error) {
					return []byte("stdout-sentinel"), &azExitError{message: "secret-sentinel", ExitCode: 1, StatusCode: status}
				}}
				_, err := az.invoke(t.Context(), "https://example.com", "acme", resource, nil, nil, method, "", nil)
				var exit *azExitError
				if !errors.As(err, &exit) || exit.StatusCode != status || strings.Contains(err.Error(), "sentinel") {
					t.Fatal(resource, method, status, err)
				}
			}
		}
	}
}

func TestMirrorRawProcessCreateFailureKeepsLookupFence(t *testing.T) {
	for _, diagnostic := range []string{"opaque failure", "exit status 1"} {
		t.Run(diagnostic, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			m.hidden = true
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				data, err := m.run(ctx, args...)
				if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
					if len(mirrorState(t, o).Ambiguous) != 1 {
						t.Fatal("create has no durable fence")
					}
					return data, &exec.ExitError{Stderr: []byte(diagnostic + " secret-sentinel")}
				}
				return data, err
			}}
			r := mirrorRecord(1, 1, "slice_created")
			for _, input := range []string{mirrorInput(r), ""} {
				_, notes, err := publishRound(t, az, o, input)
				if err != nil || strings.Contains(notes, "secret-sentinel") {
					t.Fatal(err, notes)
				}
				s := mirrorState(t, o)
				if m.posts != 1 || len(s.Ambiguous) != 1 || len(s.Pending) != 0 || !hasMirrorIssue(s, workFor(r).key(), "create_ambiguous") {
					t.Fatal("raw process error authorized a retry", m.posts, s)
				}
			}
			m.hidden = false
			if _, notes, err := publishRound(t, az, o, ""); err != nil {
				t.Fatal(err, notes)
			}
			s := mirrorState(t, o)
			if m.posts != 1 || s.Slices[workFor(r).key()].ID != 101 || len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(r).key(), "create_ambiguous") {
				t.Fatal("marker reconciliation did not bind", m.posts, s)
			}
		})
	}
}

func TestMirrorDefiniteRejectionsNeverQueue(t *testing.T) {
	for _, mode := range []string{"create", "type", "read", "patch"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			if mode == "read" || mode == "patch" {
				runMirror(t, m, o, r)
				r = mirrorRecord(2, 1, "slice_updated")
				r.SliceTitle = "Changed"
			}
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if mode == "type" && slices.Contains(args, "workitemtypes") {
					return nil, azReason("Not Found")
				}
				if slices.Contains(args, "workitems") {
					if mode == "create" && slices.Contains(args, "POST") {
						m.posts++
						return nil, azReason("Bad Request")
					}
					if mode == "read" && slices.Contains(args, "GET") {
						return nil, azReason("Not Found")
					}
					if mode == "patch" && slices.Contains(args, "PATCH") {
						return nil, azReason("Not Found")
					}
				}
				return m.run(ctx, args...)
			}}
			for i := 0; i < 8; i++ {
				input := ""
				if i == 0 {
					input = mirrorInput(r)
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
			}
			s := mirrorState(t, o)
			if len(s.Pending)+len(s.Ambiguous) != 0 || s.Failure != "" {
				t.Fatal(s)
			}
			code := "child_missing"
			if mode == "create" {
				code = "create_failed"
			}
			if mode == "type" {
				code = "create_config"
			}
			if !hasMirrorIssue(s, workFor(r).key(), code) {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorPerTypeRetryLimits(t *testing.T) {
	policy := RetryPolicy{Create: 3, Update: 4, Retire: 5, Lookup: 6}
	exhaustAt := map[string]int{"opaque create": 4, "absent marker": 4, "preflight": 3, "create lookup": 3, "lookup": 6, "read": 4, "update": 4, "retire": 5}
	for _, mode := range []string{"opaque create", "absent marker", "preflight", "create lookup", "lookup", "read", "update", "retire", "done", "dropped"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.Retry = &policy
			o.TypeMapping["Task"]["done"] = "Done"
			r := mirrorRecord(1, 1, "slice_created")
			bound := slices.Contains([]string{"read", "update", "retire", "done", "dropped"}, mode)
			if bound {
				runMirror(t, m, o, r)
			}
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if (mode == "lookup" || mode == "create lookup") && slices.Contains(args, "wiql") {
					return nil, errors.New("VS123456 opaque lookup rejection")
				}
				if mode == "preflight" && slices.Contains(args, "workitemtypes") {
					return []byte(`{`), nil
				}
				if slices.Contains(args, "workitems") {
					if mode == "opaque create" && slices.Contains(args, "POST") {
						m.posts++
						return nil, azReason("TF123456 rule rejection")
					}
					if mode == "read" && slices.Contains(args, "GET") {
						return nil, errors.New("opaque read rejection")
					}
					if bound && mode != "read" && slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") {
						if mode == "done" || mode == "dropped" {
							return nil, azReason("Bad Request")
						}
						return nil, &exec.ExitError{}
					}
				}
				return m.run(ctx, args...)
			}}
			if mode == "absent marker" {
				m.uncertain = true
				m.hidden = true
			}
			event := r
			if mode == "lookup" {
				event = mirrorRecord(1, 1, "claimed")
			}
			if bound {
				event = mirrorRecord(2, 1, "slice_updated")
				event.SliceTitle = "Changed"
			}
			if mode == "retire" {
				event.Transition = "slice_superseded"
			}
			if mode == "done" || mode == "dropped" {
				event = flow.Transition{Seq: 2, ItemID: r.ItemID, Ref: r.Ref, Transition: mode}
			}
			key := workFor(r).key()
			var allNotes string
			for round := 1; round <= 8; round++ {
				input := ""
				if round == 1 {
					input = mirrorInput(event)
				}
				calls := m.calls
				_, notes, err := publishRound(t, az, o, input)
				allNotes += notes
				if err != nil {
					t.Fatal(round, err, notes)
				}
				s := mirrorState(t, o)
				if mode == "done" || mode == "dropped" {
					assertMirrorItemPruned(t, s, r.Ref)
					if round > 1 && m.calls != calls {
						t.Fatal("terminal item kept retrying", round, calls, m.calls)
					}
					continue
				}
				exhausted := hasMirrorIssue(s, key, "retry_exhausted")
				if round < exhaustAt[mode] && (len(s.Pending)+len(s.Ambiguous) != 1 || exhausted) {
					t.Fatal("gave up before its limit", round, s)
				}
				if round >= exhaustAt[mode] && (len(s.Pending)+len(s.Ambiguous) != 0 || !exhausted || s.MetronomeHealth.HasPending) {
					t.Fatal("did not give up at its limit; an uncertain POST gives up one round later because the POST charges no lookup failure", round, s)
				}
				if exhausted && (mode == "read" || mode == "update") && s.Slices[key].ID != 101 {
					t.Fatal("exhausted update dropped its binding", s.Slices)
				}
			}
			if mode == "done" || mode == "dropped" {
				if !strings.Contains(allNotes, "completion_unresolved") {
					t.Fatal(allNotes)
				}
				return
			}
			marker, _ := workFor(r).markers(o.Instance)
			if m.posts > 1 || !strings.Contains(allNotes, "retry_exhausted") || !strings.Contains(allNotes, marker) || strings.Contains(allNotes, "queue_full") {
				t.Fatal(m.posts, allNotes)
			}
			for _, issue := range mirrorState(t, o).MetronomeHealth.Issues {
				if issue.Code == "retry_exhausted" && !strings.Contains(issue.Summary, marker) {
					t.Fatal("give-up issue does not name the marker", issue)
				}
			}
		})
	}
}

func TestMirrorCreateAgeFloor(t *testing.T) {
	for _, mode := range []string{"uncertain POST", "never posted", "retire fence"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			now := time.Unix(1_800_000_000, 0)
			o.Now = func() time.Time { return now }
			o.Retry = &RetryPolicy{Create: 2, Update: 2, Retire: 2, Lookup: 2, CreateMinAge: 24 * time.Hour}
			r := mirrorRecord(1, 1, "slice_created")
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if mode == "never posted" && slices.Contains(args, "workitemtypes") {
					return nil, errors.New("metadata unavailable")
				}
				return m.run(ctx, args...)
			}}
			if mode != "never posted" {
				m.uncertain, m.hidden = true, true
			}
			key := workFor(r).key()
			round := 0
			publish := func(records ...flow.Transition) publishState {
				t.Helper()
				round++
				o.RoundID = fmt.Sprint(round)
				if _, notes, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
					t.Fatal(err, notes)
				}
				return mirrorState(t, o)
			}
			publish(r)
			m.uncertain = false
			if mode == "retire fence" {
				publish(mirrorRecord(2, 1, "slice_superseded"))
			}
			for i := 0; i < 6; i++ {
				now = now.Add(time.Hour)
				s := publish()
				w, ok := s.Pending[key]
				if !ok {
					w, ok = s.Ambiguous[key]
				}
				if !ok || hasMirrorIssue(s, key, "retry_exhausted") {
					t.Fatal("create abandoned before the age floor", i, s)
				}
				if w.Failures != 2 && i > 1 {
					t.Fatal("limit was not reached", w)
				}
			}
			now = now.Add(24 * time.Hour)
			s := publish()
			if len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, key, "retry_exhausted") {
				t.Fatal("create outlived both the limit and the age floor", s)
			}
			if m.posts > 1 {
				t.Fatal("give-up authorized another POST", m.posts)
			}
		})
	}
}

func TestMirrorFailureCountsOncePerRound(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprint(named), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			m.failChildPatch = true
			if named {
				o.RoundID = "one"
			}
			a, b := mirrorRecord(2, 1, "slice_updated"), mirrorRecord(3, 1, "slice_updated")
			a.SliceTitle = "A"
			b.SliceTitle = "B"
			s := runMirror(t, m, o, a, b)
			if s.Pending[workFor(r).key()].Failures != 1 {
				t.Fatal(s.Pending)
			}
			if named {
				for i := 0; i < 8; i++ {
					s = runMirror(t, m, o)
				}
				if s.Pending[workFor(r).key()].Failures != 1 {
					t.Fatal(s.Pending)
				}
				o.RoundID = "two"
			}
			s = runMirror(t, m, o)
			if s.Pending[workFor(r).key()].Failures != 2 {
				t.Fatal(s.Pending)
			}
			m.failChildPatch = false
			if named {
				o.RoundID = "three"
			}
			s = runMirror(t, m, o)
			if len(s.Pending) != 0 || s.Slices[workFor(r).key()].Failures != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorCredentialsHoldAndRecover(t *testing.T) {
	for _, status := range []int{401, 403, 407, 429} {
		for _, metadata := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/metadata=%v", status, metadata), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				held := true
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if held && ((metadata && slices.Contains(args, "workitemtypes")) || (!metadata && slices.Contains(args, "POST") && slices.Contains(args, "workitems"))) {
						phrase := map[int]string{401: "Unauthorized", 403: "Forbidden", 407: "Proxy Authentication Required", 429: "TooManyRequests"}[status]
						return nil, azReason(phrase)
					}
					return m.run(ctx, args...)
				}}
				for i := 1; i <= 7; i++ {
					o.RoundID = fmt.Sprint(i)
					input := ""
					if i == 1 {
						input = mirrorInput(mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created"))
					}
					if _, _, err := publishRound(t, az, o, input); err != nil {
						t.Fatal(err)
					}
					s := mirrorState(t, o)
					if len(s.Pending) != 2 || len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(mirrorRecord(1, 1, "")).key(), "create_config") {
						t.Fatal(s)
					}
					for _, w := range s.Pending {
						if w.Failures != 0 {
							t.Fatal(w)
						}
					}
				}
				held = false
				if _, _, err := publishRound(t, az, o, mirrorInput(mirrorRecord(3, 3, "slice_created"))); err != nil {
					t.Fatal(err)
				}
				if m.posts != 0 {
					t.Fatal(m.posts)
				}
				o.RoundID = "recovered"
				if _, _, err := publishRound(t, az, o, ""); err != nil {
					t.Fatal(err)
				}
				s := mirrorState(t, o)
				if m.posts != 3 || len(s.Pending)+len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(mirrorRecord(1, 1, "")).key(), "create_auth_required") {
					t.Fatal(m.posts, s)
				}
			})
		}
	}
}

func TestMirrorCompletionRecordsInvisiblePOST(t *testing.T) {
	for _, retire := range []bool{false, true} {
		for _, completion := range []string{"done", "dropped"} {
			t.Run(fmt.Sprintf("%s/retire=%v", completion, retire), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Done"
				m.uncertain, m.hidden = true, true
				r := mirrorRecord(1, 1, "slice_created")
				runMirror(t, m, o, r)
				if retire {
					runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
				}
				s := runMirror(t, m, o, flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: completion})
				assertMirrorItemPruned(t, s, r.Ref)
				if !hasMirrorIssue(s, workFor(r).key(), "completion_unresolved") {
					t.Fatal(s)
				}
				calls := m.calls
				runMirror(t, m, o)
				if m.calls != calls {
					t.Fatal("terminal item still polls", calls, m.calls)
				}
				m.hidden, m.uncertain = false, false
				next := mirrorRecord(4, 1, "slice_created")
				next.PlanGen = 2
				s = runMirror(t, m, o, next)
				if m.posts != 2 || len(s.Pending)+len(s.Ambiguous) != 0 || len(s.Slices) != 1 {
					t.Fatal(m.posts, s)
				}
				fields := m.items[101]["fields"].(map[string]any)
				if fields["System.State"] != "New" || fields["System.Tags"] != "metronome:slice:laptop-a:I3.1:g1" {
					t.Fatal(fields)
				}
			})
		}
	}
}

func TestMirrorTerminalCleanupHonorsRateLimitAcrossPages(t *testing.T) {
	for _, reason := range []string{"Unauthorized", "Forbidden", "Proxy Authentication Required", "TooManyRequests"} {
		for _, transition := range []string{"done", "dropped"} {
			for _, carried := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/carried=%v", reason, transition, carried), func(t *testing.T) {
					m, o := newMirrorServer(t), mirrorOptions(t)
					o.TypeMapping["Task"][transition] = "Done"
					created := mirrorRecord(1, 1, "slice_created")
					runMirror(t, m, o, created, mirrorRecord(2, 2, "slice_created"), mirrorRecord(3, 1, "claimed"))
					o.RoundID = "held"
					patches := 0
					az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
						if slices.Contains(args, "workitems") && slices.Contains(args, "PATCH") && (slices.Contains(args, "id=101") || slices.Contains(args, "id=102")) {
							patches++
							if patches > 1 || carried {
								return nil, azReason(reason)
							}
						}
						return m.run(ctx, args...)
					}}
					if carried {
						update := mirrorRecord(4, 1, "slice_updated")
						update.SliceTitle = "Held title"
						if _, _, err := publishRound(t, az, o, mirrorInput(update)); err != nil {
							t.Fatal(err)
						}
					}
					done := flow.Transition{Seq: 5, ItemID: created.ItemID, Ref: created.Ref, Transition: transition}
					if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil {
						t.Fatal("held completion acknowledged")
					}
					s := mirrorState(t, o)
					if s.completed(done) || s.Seq >= done.Seq || len(s.Pending) != 1 || !s.Round.RateLimited || s.MetronomeHealth == nil || !s.MetronomeHealth.HasPending || len(s.MetronomeHealth.Issues) == 0 {
						t.Fatal("held progress or diagnostic lost", s)
					}
					if _, ok := s.Items[done.Ref]; !ok {
						t.Fatal("parent released before children completed", s)
					}
					before := patches
					if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil || patches != before {
						t.Fatal("same-round completion ignored hold", err, patches, before)
					}
					o.RoundID = "recovered"
					s = runMirror(t, m, o, done)
					assertMirrorItemPruned(t, s, done.Ref)
					if !s.completed(done) || m.posts != 2 {
						t.Fatal("completion lost or create repeated", s, m.posts)
					}
					for _, id := range []int{101, 102} {
						if fields := m.items[id]["fields"].(map[string]any); fields["System.State"] != "Done" {
							t.Fatal("held child never completed", id, fields)
						}
					}
					calls := m.calls
					runMirror(t, m, o, done)
					if m.calls != calls {
						t.Fatal("acknowledged completion replayed")
					}
				})
			}
		}
	}
}

func TestMirrorExhaustedIssuesCannotFillQueue(t *testing.T) {
	t.Run("uncertain POST", func(t *testing.T) {
		m, o := newMirrorServer(t), mirrorOptions(t)
		o.MaxChildrenPerItem = 1000
		az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
				m.posts++
				return nil, &exec.ExitError{Stderr: []byte("TF401320: Rule Error. secret-sentinel")}
			}
			return m.run(ctx, args...)
		}}
		for batch := 0; batch < 6; batch++ {
			var records []flow.Transition
			for i := 1; i <= 20; i++ {
				n := batch*20 + i
				records = append(records, mirrorRecord(int64(n), n, "slice_created"))
			}
			for round := 0; round <= DefaultRetryPolicy.Create; round++ {
				input := ""
				if round == 0 {
					input = mirrorInput(records...)
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(batch, round, err)
				}
			}
		}
		s := mirrorState(t, o)
		wantPosts := 120
		if m.posts != wantPosts || len(s.Pending)+len(s.Ambiguous) != 0 || len(s.MetronomeHealth.Issues) > mirrorIssueCap || s.MetronomeHealth.IssuesOverflow < 100 || s.Failure != "" {
			t.Fatal(m.posts, s)
		}
	})
}
func TestMirrorCompletionSaturationRecoversWithoutLosingBindings(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.MaxChildrenPerItem = 200
	o.TypeMapping["Task"]["done"] = "Done"
	var records []flow.Transition
	for i := 1; i <= 110; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	runMirror(t, m, o, records...)
	unavailable := true
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if unavailable && slices.Contains(args, "PATCH") && !slices.Contains(args, "id=12") {
			return nil, errors.New("transient")
		}
		return m.run(ctx, args...)
	}}
	done := flow.Transition{Seq: 111, ItemID: "I3", Ref: "AB#12", Transition: "done"}
	for round := 0; round < 2; round++ {
		_, _, err := publishRound(t, az, o, mirrorInput(done))
		if err == nil || !strings.Contains(err.Error(), "completion held") {
			t.Fatal(err)
		}
	}
	s := mirrorState(t, o)
	if len(s.Pending) != 1 || len(s.Slices) != 109 || s.completed(done) {
		t.Fatal(s)
	}
	unavailable = false
	s = runMirror(t, m, o, done)
	if len(s.Pending)+len(s.Ambiguous)+len(s.Slices) != 0 || s.Failure != "" || !s.completed(done) || m.posts != 110 {
		t.Fatal(s, m.posts)
	}
	for id, item := range m.items {
		if id >= 100 && item["fields"].(map[string]any)["System.State"] != "Done" {
			t.Fatal(id, item)
		}
	}
}

func TestMirrorRecoveryThenFailureInSameInvocation(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	patches := 0
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitems") && slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") {
			patches++
			if patches != 2 {
				return nil, errors.New("temporary patch outage")
			}
		}
		return m.run(ctx, args...)
	}}
	var records []flow.Transition
	for i := 2; i <= 4; i++ {
		r := mirrorRecord(int64(i), 1, "slice_updated")
		r.SliceTitle = fmt.Sprint(i)
		records = append(records, r)
	}
	if _, _, err := publishRound(t, az, o, mirrorInput(records...)); err != nil {
		t.Fatal(err)
	}
	s := mirrorState(t, o)
	w := s.Pending[workFor(r).key()]
	if patches != 3 || w.Failures != 1 || w.Title != "4" {
		t.Fatal(patches, w)
	}
	s = runMirror(t, m, o)
	if len(s.Pending) != 0 || s.Slices[w.key()].Failures != 0 {
		t.Fatal(s)
	}
}

func TestMirrorCompletionReconcilesLookupRetirementBeforeTransientHold(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.TypeMapping["Task"]["done"] = "Done"
	s := runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created"), mirrorRecord(3, 3, "slice_created"))
	s.initMirror(o)
	retirement := workFor(mirrorRecord(4, 9, "slice_superseded"))
	retirement.LookupOnly, retirement.Retire, retirement.Attempted = true, true, true
	s.Pending[retirement.key()] = retirement
	for i := 1; i <= 98; i++ {
		w := workFor(mirrorRecord(4, i, "slice_created"))
		w.Ref = "AB#13"
		s.Pending[w.key()] = w
	}
	storeMirrorState(t, o, s)
	m.failChildPatch = true
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "PATCH") {
			return nil, errors.New("transient")
		}
		return m.run(ctx, args...)
	}}
	p := slicePublisher{az: az, ctx: t.Context(), o: o, state: s, durable: clonePublishState(s), types: workItemTypes{}, notes: io.Discard, out: io.Discard}
	err := p.finishItem(flow.Transition{Seq: 5, ItemID: "I3", Ref: "AB#12", Transition: "done"})
	saved := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "completion held") {
		t.Fatal(err)
	}
	if !hasMirrorIssue(saved, retirement.key(), "completion_unresolved") {
		t.Fatal(saved)
	}
	if _, ok := saved.Pending[retirement.key()]; ok {
		t.Fatal("terminal item's unbound retirement retained", retirement)
	}
	if len(saved.Pending) != 99 || len(saved.Slices) != 2 || saved.Seq != 3 {
		t.Fatal("expected durable child progress and unacknowledged completion", len(saved.Pending), len(saved.Slices), saved.Seq)
	}
}

func TestMirrorSuccessfulCreateResetsFailureAllowance(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.Retry = nil
	unavailable := true
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if unavailable && slices.Contains(args, "workitemtypes") {
			return nil, errors.New("metadata unavailable")
		}
		return m.run(ctx, args...)
	}}
	r := mirrorRecord(1, 1, "slice_created")
	for round := 1; round <= 5; round++ {
		o.RoundID = fmt.Sprint(round)
		input := ""
		if round == 1 {
			input = mirrorInput(r, mirrorRecord(2, 1, "claimed"))
		}
		if _, _, err := publishRound(t, az, o, input); err != nil {
			t.Fatal(err)
		}
	}
	s := mirrorState(t, o)
	if s.Pending[workFor(r).key()].Failures != 4 {
		t.Fatal("the first round's claimed record changes the payload and must restart the failure count", s.Pending)
	}
	unavailable = false
	m.failChildPatch = true
	o.RoundID = "created"
	if _, _, err := publishRound(t, az, o, ""); err != nil {
		t.Fatal(err)
	}
	s = mirrorState(t, o)
	w := s.Pending[workFor(r).key()]
	if len(s.Slices) != 1 || w.ID == 0 || w.Failures != 1 || w.Attempted || w.LookupOnly || hasMirrorIssue(s, w.key(), "retry_exhausted") {
		t.Fatal("new child inherited create-stage failures", s)
	}
	m.failChildPatch = false
	o.RoundID = "updated"
	s = runMirror(t, m, o)
	if len(s.Pending) != 0 || len(s.Slices) != 1 || m.posts != 1 || m.items[w.ID]["fields"].(map[string]any)["System.State"] != "Doing" {
		t.Fatal(s, m.posts)
	}
}

func TestMirrorChildReadRateLimitHoldsWithoutFailures(t *testing.T) {
	for _, mode := range []string{"finalize", "drain"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Done"
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			s := runMirror(t, m, o, a, b)
			if mode == "drain" {
				s.initMirror(o)
				for key, w := range s.Slices {
					w.State = "Doing"
					s.Pending[key] = w
				}
				storeMirrorState(t, o, s)
			}
			gets, patches := 0, 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitems") && (slices.Contains(args, "id=101") || slices.Contains(args, "id=102")) {
					if slices.Contains(args, "GET") {
						gets++
						return nil, azReason("TooManyRequests")
					}
					if slices.Contains(args, "PATCH") {
						patches++
					}
				}
				return m.run(ctx, args...)
			}}
			if mode == "finalize" {
				done := flow.Transition{Seq: 3, ItemID: "I3", Ref: a.Ref, Transition: "done"}
				for round := 1; round <= 7; round++ {
					o.RoundID = fmt.Sprint(round)
					if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil {
						t.Fatal("held completion acknowledged")
					}
					s = mirrorState(t, o)
					if gets != round || patches != 0 || s.completed(done) || !s.MetronomeHealth.HasPending {
						t.Fatal("held finalization lost", gets, patches, s)
					}
					for _, w := range s.Pending {
						if w.Failures != 0 {
							t.Fatal("hold consumed failure allowance", w)
						}
					}
					if _, _, err := publishRound(t, az, o, mirrorInput(done)); err == nil || gets != round {
						t.Fatal("held round issued another child GET", gets, err)
					}
				}
				o.RoundID = "recovered"
				s = runMirror(t, m, o, done)
				assertMirrorItemPruned(t, s, a.Ref)
				for _, id := range []int{101, 102} {
					if fields := m.items[id]["fields"].(map[string]any); fields["System.State"] != "Done" {
						t.Fatal("held child not finalized", id, fields)
					}
				}
				if m.posts != 2 || !s.completed(done) {
					t.Fatal(m.posts, s)
				}
				return
			}
			for round := 1; round <= 7; round++ {
				o.RoundID = fmt.Sprint(round)
				if _, _, err := publishRound(t, az, o, ""); err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
				if gets != round || patches != 0 || !s.Round.RateLimited || len(s.Pending) != 2 {
					t.Fatal(round, gets, patches, s)
				}
				for _, w := range s.Pending {
					if w.Failures != 0 {
						t.Fatal(w)
					}
				}
				if _, _, err := publishRound(t, az, o, ""); err != nil {
					t.Fatal(err)
				}
				if gets != round {
					t.Fatal("held round issued another child GET", gets)
				}
			}
			o.RoundID = "recovered"
			s = runMirror(t, m, o)
			if len(s.Pending) != 0 || m.posts != 2 {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorMarkerLookupRateLimitHoldsWithoutFailures(t *testing.T) {
	for _, mode := range []string{"create", "transition", "retire"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			if mode == "transition" {
				a.Transition, b.Transition = "pr_open", "pr_open"
			}
			if mode == "retire" {
				s := mirrorState(t, o)
				s.initMirror(o)
				for _, r := range []flow.Transition{a, b} {
					w := workFor(r)
					w.LookupOnly, w.Retire, w.Attempted = true, true, true
					s.Pending[w.key()] = w
				}
				storeMirrorState(t, o, s)
			}
			queries := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					queries++
					return nil, azReason("TooManyRequests")
				}
				return m.run(ctx, args...)
			}}
			for round := 1; round <= 7; round++ {
				o.RoundID = fmt.Sprint(round)
				input := ""
				if round == 1 && mode != "retire" {
					input = mirrorInput(a, b)
				}
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
				s := mirrorState(t, o)
				if queries != round || !s.Round.RateLimited || len(s.Pending) != 2 || len(s.Ambiguous) != 0 {
					t.Fatal(round, queries, s)
				}
				for _, w := range s.Pending {
					if w.Failures != 0 {
						t.Fatal(w)
					}
					if mode == "transition" && !w.LookupOnly {
						t.Fatal("transition became eligible for POST", w)
					}
				}
			}
			if m.posts != 0 {
				t.Fatal(m.posts)
			}
		})
	}
}

func TestMirrorReconciliationClearsResolvedHealth(t *testing.T) {
	for _, mode := range []string{"complete without patch", "update", "retired marker"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			r := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, r)
			if mode == "retired marker" {
				s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
			}
			s.initMirror(o)
			for _, code := range []string{"retry_exhausted", "create_auth_required", "invalid_state"} {
				s.issue(workFor(r), code, nil)
			}
			storeMirrorState(t, o, s)
			switch mode {
			case "complete without patch":
				s = runMirror(t, m, o, flow.Transition{Seq: 3, ItemID: r.ItemID, Ref: r.Ref, Transition: "done"})
				if s.MetronomeHealth != nil || len(s.Slices)+len(s.Pending) != 0 || len(m.patches[101]) != 0 {
					t.Fatal(s, m.patches[101])
				}
			case "update":
				title := mirrorRecord(3, 1, "slice_updated")
				title.SliceTitle = "Reconciled"
				s = runMirror(t, m, o, title)
				if hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || hasMirrorIssue(s, workFor(r).key(), "create_auth_required") || !hasMirrorIssue(s, workFor(r).key(), "invalid_state") {
					t.Fatal(s)
				}
			case "retired marker":
				s = runMirror(t, m, o, mirrorRecord(3, 1, "pr_open"))
				if hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || hasMirrorIssue(s, workFor(r).key(), "create_auth_required") || !hasMirrorIssue(s, workFor(r).key(), "invalid_state") {
					t.Fatal(s)
				}
			}
		})
	}
}

func TestMirrorUnnamedRoundReadHoldLastsOneInvocation(t *testing.T) {
	for _, mode := range []string{"child GET", "marker lookup"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			input := mirrorInput(a, b)
			if mode == "child GET" {
				runMirror(t, m, o, a, b)
				input = mirrorInput(mirrorRecord(3, 1, "slice_updated"), mirrorRecord(4, 2, "slice_updated"))
			}
			reads := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if (mode == "marker lookup" && slices.Contains(args, "wiql")) || (mode == "child GET" && slices.Contains(args, "workitems") && slices.Contains(args, "GET")) {
					reads++
					return nil, azReason("TooManyRequests")
				}
				return m.run(ctx, args...)
			}}
			for invocation := 1; invocation <= 2; invocation++ {
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
				input = ""
				s := mirrorState(t, o)
				if reads != invocation || !s.Round.RateLimited || len(s.Pending) != 2 {
					t.Fatal("hold must last exactly one invocation", invocation, reads, s)
				}
				for _, w := range s.Pending {
					if w.Failures != 0 {
						t.Fatal(w)
					}
				}
			}
			s := runMirror(t, m, o)
			if len(s.Pending) != 0 || m.posts != 2 {
				t.Fatal(s, m.posts)
			}
		})
	}
}
