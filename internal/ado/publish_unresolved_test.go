package ado

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorUnresolvedActiveRoundExpiry(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprint(named), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			if named {
				o.RoundID = "creation"
			}
			s := mirrorState(t, o)
			s.initMirror(o)
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			s.unresolved(w, "AB#123456789 HTTP 400", nil)
			s.MetronomeHealth.Omitted = map[string]omittedIssue{
				"identity/completion_unresolved":  {Ref: w.Ref, Code: "completion_unresolved", AgeRound: s.unresolvedRound()},
				"scope:old/completion_unresolved": {Ref: w.Ref, Code: "completion_unresolved", Count: 7, AgeRound: s.unresolvedRound()},
			}
			s.MetronomeHealth.IssuesOverflow = 11
			s.loseUnresolved(2)
			storeMirrorState(t, o, s)
			if named {
				s = runMirror(t, m, o)
				if s.MetronomeHealth.Issues[0].Rounds != 0 {
					t.Fatal(s)
				}
			}
			for i := 1; i <= mirrorUnresolvedRounds; i++ {
				if named {
					o.RoundID = fmt.Sprint(i)
				}
				s = runMirror(t, m, o)
				if i < mirrorUnresolvedRounds {
					if s.MetronomeHealth.Issues[0].Rounds != i || s.MetronomeHealth.HasPending || len(s.MetronomeHealth.TrackedRefs) != 0 {
						t.Fatal(i, s)
					}
					if named {
						s = runMirror(t, m, o)
						if s.MetronomeHealth.Issues[0].Rounds != i {
							t.Fatal(i, s)
						}
					}
				}
			}
			h := s.MetronomeHealth
			if h == nil || len(h.Issues)+len(h.Omitted)+h.UnresolvedOverflow != 0 || h.IssuesOverflow != 1 || m.calls != 0 {
				t.Fatal(s, m.calls)
			}
			h.IssuesOverflow = 0
			s.health()
			if s.MetronomeHealth != nil || s.SliceType != "" {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorExhaustedConversionAndMergedAge(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.RoundID = "completion"
	s := mirrorState(t, o)
	s.initMirror(o)
	w := workFor(mirrorRecord(1, 1, "slice_created"))
	s.issue(w, "retry_exhausted", nil)
	scope := "scope:old/"
	s.MetronomeHealth.Omitted = map[string]omittedIssue{
		issueDigest(w.key()) + "/retry_exhausted": {Ref: w.Ref, Code: "retry_exhausted"},
		scope + "retry_exhausted":                 {Ref: w.Ref, Code: "retry_exhausted", Count: 4},
		scope + "completion_unresolved":           {Ref: w.Ref, Code: "completion_unresolved", Count: 2, Rounds: 18},
	}
	s.MetronomeHealth.IssuesOverflow = 10
	storeMirrorState(t, o, s)
	done := flow.Transition{Seq: 2, ItemID: w.ItemID, Ref: w.Ref, Transition: "done"}
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "wiql") || slices.Contains(args, "id=101") {
			t.Fatal("expired fence retried", args)
		}
		return m.run(ctx, args...)
	}}
	if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
		t.Fatal(err)
	}
	s = mirrorState(t, o)
	h := s.MetronomeHealth
	if h.IssuesOverflow != 10 || h.Omitted[scope+"completion_unresolved"].Count != 6 || h.Omitted[scope+"completion_unresolved"].Rounds != 0 || h.Omitted[scope+"completion_unresolved"].Completing != 0 || !hasMirrorIssue(s, w.key(), "completion_unresolved") {
		t.Fatal(h)
	}
	calls := m.calls
	s = runMirror(t, m, o)
	if m.calls != calls || s.MetronomeHealth.IssuesOverflow != 10 {
		t.Fatal(s, m.calls)
	}
}

func TestMirrorUnresolvedOverflowAttribution(t *testing.T) {
	for _, mode := range []string{"scope cap", "omit budget", "check scope eviction"} {
		t.Run(mode, func(t *testing.T) {
			o := mirrorOptions(t)
			s := mirrorState(t, o)
			s.initMirror(o)
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			h := s.MetronomeHealth
			if mode == "scope cap" {
				h.Omitted = map[string]omittedIssue{}
				for i := 0; i < 256; i++ {
					h.Omitted[fmt.Sprint(i)] = omittedIssue{Code: "create_failed"}
				}
				for i := 0; i < 20; i++ {
					h.Omitted[fmt.Sprint("scope:", i)] = omittedIssue{Code: "create_failed"}
				}
				h.IssuesOverflow = 276
				s.omit(mirrorIssue{Key: w.key(), Ref: w.Ref, Code: "completion_unresolved"})
				if h.UnresolvedOverflow != 1 || h.IssuesOverflow != 277 || len(h.Omitted) != 276 {
					t.Fatal(h)
				}
			} else if mode == "omit budget" {
				w.Title = strings.Repeat("x", mirrorStateBudget-1500)
				s.Pending[w.key()] = w
				s.omit(mirrorIssue{Key: w.key(), Ref: w.Ref, Code: "completion_unresolved"})
				if h.UnresolvedOverflow != 1 || h.IssuesOverflow != 1 || len(h.Omitted) != 0 {
					t.Fatal(h)
				}
			} else {
				w.Title = strings.Repeat("x", mirrorStateBudget)
				s.Pending[w.key()] = w
				h.Omitted = map[string]omittedIssue{"scope:large/completion_unresolved": {Code: "completion_unresolved", Count: 9}}
				h.IssuesOverflow = 9
				s.check()
				if h.UnresolvedOverflow != 9 || h.IssuesOverflow != 9 || len(h.Omitted) != 0 {
					t.Fatal(h)
				}
			}
			for i := 0; i < 20; i++ {
				s.ageUnresolved("")
			}
			if h.UnresolvedOverflow != 0 || h.IssuesOverflow != len(h.Omitted) {
				t.Fatal(h)
			}
		})
	}
}

func TestMirrorClearReservationPreservesUnrelatedOverflow(t *testing.T) {
	for _, residual := range []int{0, 1} {
		s := publishState{}
		s.initMirror(mirrorOptions(t))
		w := workFor(mirrorRecord(1, 1, "slice_created"))
		h := s.MetronomeHealth
		h.Omitted = map[string]omittedIssue{"other/create_failed": {Code: "create_failed", Count: 3}}
		h.IssuesOverflow, h.UnresolvedOverflow = 5+residual, 2
		s.clearReservation(w)
		if h.IssuesOverflow != 5 || h.UnresolvedOverflow != 2 {
			t.Fatal(h)
		}
		h.Omitted["scope:"+issueDigest(w.Ref+"/0")+"/create_ambiguous"] = omittedIssue{Code: "create_ambiguous", Count: 2}
		h.IssuesOverflow += 2
		s.clearReservation(w)
		if h.IssuesOverflow != 6 || h.UnresolvedOverflow != 2 {
			t.Fatal(h)
		}
	}
}

func TestMirrorDeferredCompletionLookup(t *testing.T) {
	for _, mode := range []string{"found", "retired", "missing", "400", "401", "403", "407", "429", "408", "500", "raw", "marker_elsewhere"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Closed"
			a := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
			s.initMirror(o)
			w := s.Slices[workFor(a).key()]
			delete(s.Slices, w.key())
			w.ID, w.LookupOnly = 0, true
			s.Pending[w.key()] = w
			o.RoundID = "completion"
			s.Round = &sliceRound{ID: o.RoundID, Drained: true}
			if mode == "retired" {
				_, retired := w.markers(o.Instance)
				m.items[101]["fields"].(map[string]any)["System.Tags"] = retired
			}
			if mode == "marker_elsewhere" {
				m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
			}
			m.hidden = mode == "missing"
			storeMirrorState(t, o, s)
			lookups := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					lookups++
					if mode != "found" && mode != "retired" && mode != "missing" && mode != "marker_elsewhere" {
						return nil, revisionFailure(mode)
					}
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 3, Ref: w.Ref, ItemID: w.ItemID, Transition: "done"}
			_, _, err := publishRound(t, az, o, mirrorInput(done))
			s = mirrorState(t, o)
			held := slices.Contains([]string{"401", "403", "407", "429", "408", "500", "raw"}, mode)
			if (err != nil) != held || s.completed(done) == held || lookups != 1 || m.posts != 1 {
				t.Fatal(err, s, lookups, m.posts)
			}
			unresolved := mode == "missing" || mode == "400" || mode == "marker_elsewhere"
			if hasMirrorIssue(s, w.key(), "completion_unresolved") != unresolved {
				t.Fatal(s)
			}
			if mode == "found" && m.items[101]["fields"].(map[string]any)["System.State"] != "Closed" {
				t.Fatal(m.items[101])
			}
			if !held {
				calls := m.calls
				runMirror(t, m, o)
				if calls != m.calls {
					t.Fatal("completion retried")
				}
			}
		})
	}
}

func TestMirrorPATCHConflictFreshRevision(t *testing.T) {
	for _, status := range []int{409, 412} {
		for _, retire := range []bool{false, true} {
			for _, mode := range []string{"success", "satisfied", "repeat", "404", "401", "403", "407", "429", "408", "400", "500", "raw", "identity"} {
				t.Run(fmt.Sprintf("%d/retire=%v/%s", status, retire, mode), func(t *testing.T) {
					m, o := newMirrorServer(t), mirrorOptions(t)
					o.TypeMapping["Task"]["done"] = "Closed"
					a := mirrorRecord(1, 1, "slice_created")
					s := runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
					s.initMirror(o)
					w := s.Slices[workFor(a).key()]
					w.Retire = retire
					if !retire {
						w.Title = "Final title"
						w.Links = []string{"https://example.com/final-pr"}
					}
					s.Pending[w.key()] = w
					storeMirrorState(t, o, s)
					patches, reads := 0, 0
					az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
						if slices.Contains(args, "workitemtypes") {
							t.Fatal("conflict ran invalid-State metadata")
						}
						if slices.Contains(args, "id=101") && slices.Contains(args, "PATCH") {
							patches++
							if patches == 1 {
								m.items[101]["rev"] = 99
								f := m.items[101]["fields"].(map[string]any)
								f["System.Tags"] = f["System.Tags"].(string) + "; unrelated"
								if !retire {
									f["System.Title"] = w.Title
									m.items[101]["relations"] = append(m.items[101]["relations"].([]any), map[string]any{"rel": "Hyperlink", "url": w.Links[0]})
								}
								if mode == "satisfied" {
									if retire {
										_, tag := w.markers(o.Instance)
										f["System.Tags"] = tag + "; unrelated"
										f["System.State"] = "Done"
									} else {
										f["System.State"] = "Closed"
									}
								}
								return nil, newAZExit(1, status)
							}
							if mode == "repeat" {
								return nil, newAZExit(1, status)
							}
							data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
							if err != nil {
								t.Fatal(err)
							}
							var ops []patchOp
							if err := json.Unmarshal(data, &ops); err != nil {
								t.Fatal(err)
							}
							for _, op := range ops {
								if !retire && (op.Path == "/relations/-" || op.Path == "/fields/System.Title") {
									t.Fatal("did not recompute fresh effects", ops)
								}
							}
							if ops[0].Path != "/rev" || ops[0].Value != float64(99) {
								t.Fatal("stale revision", ops)
							}
						}
						if patches > 0 && slices.Contains(args, "id=101") && slices.Contains(args, "GET") {
							reads++
							switch mode {
							case "404", "401", "403", "407", "429", "408", "400", "500", "raw":
								return nil, revisionFailure(mode)
							case "identity":
								m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
							}
						}
						return m.run(ctx, args...)
					}}
					done := flow.Transition{Seq: 3, Ref: w.Ref, ItemID: w.ItemID, Transition: "done"}
					_, notes, err := publishRound(t, az, o, mirrorInput(done))
					s = mirrorState(t, o)
					held := slices.Contains([]string{"repeat", "401", "403", "407", "429", "408", "500", "raw"}, mode)
					if (err != nil) != held || s.completed(done) == held || reads != 1 {
						t.Fatal(err, s, patches, reads)
					}
					if mode == "success" && patches != 2 || mode == "satisfied" && patches != 1 || mode == "repeat" && patches != 2 {
						t.Fatal(patches)
					}
					if mode == "identity" || mode == "400" {
						if !hasMirrorIssue(s, w.key(), "completion_unresolved") || !strings.Contains(notes, "completion_unresolved") {
							t.Fatal(s, notes)
						}
					}
					if held {
						f := m.items[12]["fields"].(map[string]any)
						if f["System.AssignedTo"] == nil || f["System.Tags"] == "" {
							t.Fatal("parent released", f)
						}
						s = runMirror(t, m, o, done)
						if !s.completed(done) {
							t.Fatal(s)
						}
					}
					if mode == "success" && !strings.Contains(m.items[101]["fields"].(map[string]any)["System.Tags"].(string), "unrelated") {
						t.Fatal("fresh tags lost")
					}
				})
			}
		}
	}
}

func TestMirrorUnresolvedMergeAndSaturation(t *testing.T) {
	o := mirrorOptions(t)
	o.RoundID = "merge"
	s := mirrorState(t, o)
	s.initMirror(o)
	w := workFor(mirrorRecord(1, 1, "slice_created"))
	h := s.MetronomeHealth
	h.Omitted = map[string]omittedIssue{}
	for i := 0; i < 256; i++ {
		h.Omitted[fmt.Sprint(i)] = omittedIssue{Code: "create_failed"}
	}
	scope := "scope:" + issueDigest(w.Ref+"/0") + "/completion_unresolved"
	h.Omitted[scope] = omittedIssue{Code: "completion_unresolved", Count: 4, Rounds: 19}
	h.IssuesOverflow = 260
	s.omit(mirrorIssue{Key: w.key(), Ref: w.Ref, Code: "completion_unresolved"})
	if h.Omitted[scope].Count != 5 || h.Omitted[scope].Rounds != 0 || h.IssuesOverflow != 261 {
		t.Fatal(h)
	}
	s.ageUnresolved(o.RoundID)
	if h.Omitted[scope].Rounds != 0 {
		t.Fatal(h)
	}
	s.loseUnresolved(3)
	h.IssuesOverflow += 3
	h.UnresolvedOverflowRounds = 19
	s.loseUnresolved(1)
	h.IssuesOverflow++
	s.ageUnresolved(o.RoundID)
	if h.UnresolvedOverflow != 4 || h.UnresolvedOverflowRounds != 0 {
		t.Fatal(h)
	}

	s = mirrorState(t, o)
	s.initMirror(o)
	for i := 0; i < 20; i++ {
		w.SliceID = fmt.Sprintf("I3.%d", i+1)
		s.issue(w, "completion_unresolved", nil)
	}
	p := slicePublisher{o: o, state: s, durable: clonePublishState(s), notes: os.Stderr}
	if err := p.saturated("state_budget"); err == nil {
		t.Fatal("expected saturation")
	}
	s = mirrorState(t, o)
	if s.MetronomeHealth.UnresolvedOverflow != 1 || s.MetronomeHealth.IssuesOverflow != 1 {
		t.Fatal(s)
	}
	for i := 0; i < 20; i++ {
		s.ageUnresolved(fmt.Sprint(i))
	}
	if len(s.MetronomeHealth.Issues) != 1 || s.MetronomeHealth.IssuesOverflow != 0 {
		t.Fatal(s)
	}
}

func TestMirrorConflictAfterInvalidStateKeepsStateStripped(t *testing.T) {
	for _, retire := range []bool{false, true} {
		t.Run(fmt.Sprint(retire), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			a := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, a)
			s.initMirror(o)
			w := s.Slices[workFor(a).key()]
			w.Retire, w.Title = retire, "Updated"
			s.Pending[w.key()] = w
			storeMirrorState(t, o, s)
			o.TypeMapping["Task"]["done"] = "Invalid"
			o.TypeMapping["Task"]["dropped"] = "Invalid"
			m.invalid = true
			patches := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "id=101") && slices.Contains(args, "PATCH") {
					patches++
					if patches == 2 {
						m.items[101]["rev"] = 42
						return nil, newAZExit(1, 412)
					}
					if patches == 3 {
						data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
						if err != nil {
							t.Fatal(err)
						}
						if strings.Contains(string(data), "System.State") {
							t.Fatal("State reintroduced", string(data))
						}
					}
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
			if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
				t.Fatal(err)
			}
			s = mirrorState(t, o)
			if patches != 3 || !s.completed(done) || m.items[101]["fields"].(map[string]any)["System.State"] != "New" {
				t.Fatal(patches, s, m.items[101])
			}
		})
	}
}

func TestMirrorBoundCompletionIdentityEvidence(t *testing.T) {
	for _, retire := range []bool{false, true} {
		m, o := newMirrorServer(t), mirrorOptions(t)
		o.TypeMapping["Task"]["done"] = "Closed"
		a := mirrorRecord(1, 1, "slice_created")
		s := runMirror(t, m, o, a)
		s.initMirror(o)
		w := s.Slices[workFor(a).key()]
		w.Retire = retire
		s.Pending[w.key()] = w
		storeMirrorState(t, o, s)
		m.items[101]["fields"].(map[string]any)["System.WorkItemType"] = "Other"
		done := flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
		s = runMirror(t, m, o, done)
		if !hasMirrorIssue(s, w.key(), "completion_unresolved") {
			t.Fatal(s)
		}
		summary := s.MetronomeHealth.Issues[0].Summary
		if !strings.Contains(summary, "slice I3.1: AB#101 marker_elsewhere completion_unresolved") || strings.Contains(summary, "HTTP") {
			t.Fatal(summary)
		}
		calls := m.calls
		s = runMirror(t, m, o)
		if calls != m.calls || !hasMirrorIssue(s, w.key(), "completion_unresolved") {
			t.Fatal(s)
		}
	}
}

func TestMirrorPreflightConflictsRemainConfig(t *testing.T) {
	for _, status := range []int{409, 412} {
		if preflightFailureCode(newAZExit(1, status)) != "create_config" || !rejectedMetadata(newAZExit(1, status)) {
			t.Fatal(status)
		}
	}
}

func TestMirrorLegacyCompletionExpiryAndClamps(t *testing.T) {
	for _, method := range []string{"prune", "clear", "expire"} {
		var s publishState
		if err := json.Unmarshal([]byte(`{"slice_type":"Task","config":"Task","metronome_health":{"issues":[{"key":"legacy","ref":"AB#12","code":"completion_unresolved","summary":"slice I3.1: completion_unresolved"}],"issues_overflow":1,"omitted":{"scope:old/completion_unresolved":{"ref":"AB#12","code":"completion_unresolved","count":9}}}}`), &s); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 19; i++ {
			s.ageUnresolved(fmt.Sprint(i))
		}
		if len(s.MetronomeHealth.Issues) != 1 || s.MetronomeHealth.Issues[0].Rounds != 19 {
			t.Fatal(s)
		}
		switch method {
		case "prune":
			s.prune("AB#12", 1)
		case "clear":
			s.clearIssue("", "")
		case "expire":
			s.ageUnresolved("last")
		}
		s.health()
		if s.MetronomeHealth != nil {
			t.Fatal(method, s)
		}
	}
}

func TestMirrorHoldCreatesDeferredCompletionLookup(t *testing.T) {
	for _, mode := range []string{"403", "429", "raw"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			event := mirrorRecord(1, 1, "slice_updated")
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					return nil, revisionFailure(mode)
				}
				return m.run(ctx, args...)
			}}
			if _, _, err := publishRound(t, az, o, mirrorInput(event)); err != nil {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			w, ok := s.Pending[workFor(event).key()]
			if !ok || !w.LookupOnly || w.Attempted || w.ID != 0 || w.Retire {
				t.Fatal(s)
			}
			done := flow.Transition{Seq: 2, Ref: event.Ref, ItemID: event.ItemID, Transition: "done"}
			lookups := 0
			az = AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					lookups++
				}
				return m.run(ctx, args...)
			}}
			if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
				t.Fatal(err)
			}
			s = mirrorState(t, o)
			if lookups != 1 || !s.completed(done) || !hasMirrorIssue(s, w.key(), "completion_unresolved") || m.posts != 0 {
				t.Fatal(s, lookups, m.posts)
			}
		})
	}
}

func TestMirrorStateOnlyRetirementVerifiesFreshItem(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			a := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, a)
			s.initMirror(o)
			w := s.Slices[workFor(a).key()]
			w.Retire = true
			s.Pending[w.key()] = w
			_, retired := w.markers(o.Instance)
			m.items[101]["fields"].(map[string]any)["System.Tags"] = retired
			storeMirrorState(t, o, s)
			patches, freshReads := 0, 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitemtypes") {
					return []byte(`{"states":[{"name":"New"},{"name":"Doing"},{"name":"Done"}],"transitions":{"New":[],"Doing":[{"to":"Done"}]}}`), nil
				}
				if slices.Contains(args, "id=101") && slices.Contains(args, "PATCH") {
					patches++
					data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
					if err != nil {
						t.Fatal(err)
					}
					var ops []patchOp
					if err := json.Unmarshal(data, &ops); err != nil {
						t.Fatal(err)
					}
					if len(ops) != 2 || ops[0].Path != "/rev" || ops[1].Path != "/fields/System.State" || ops[1].Value != "Done" {
						t.Fatal("expected state-only retirement", string(data))
					}
					if changed {
						m.items[101]["rev"] = m.items[101]["rev"].(int) + 1
						m.items[101]["fields"].(map[string]any)["System.State"] = "Doing"
					}
					return nil, newAZExit(1, 400)
				}
				if patches > 0 && slices.Contains(args, "workitemsbatch") {
					freshReads++
					data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
					if err != nil {
						t.Fatal(err)
					}
					var body struct{ IDs []int }
					if err := json.Unmarshal(data, &body); err != nil || !slices.Equal(body.IDs, []int{101}) {
						t.Fatal("expected fresh child verification", string(data), err)
					}
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
			_, notes, err := publishRound(t, az, o, mirrorInput(done))
			s = mirrorState(t, o)
			if err != nil || patches != 1 || freshReads != 1 || !s.completed(done) || len(s.Pending)+len(s.Slices) != 0 {
				t.Fatal(err, patches, freshReads, s, notes)
			}
			if hasMirrorIssue(s, w.key(), "completion_unresolved") != changed || strings.Contains(notes, "invalid_state") == changed {
				t.Fatal("stale rejection treated as a confirmed invalid State", s, notes)
			}
			if changed && (m.items[101]["fields"].(map[string]any)["System.State"] != "Doing" || !slices.ContainsFunc(s.MetronomeHealth.Issues, func(issue mirrorIssue) bool {
				return issue.Key == w.key() && issue.Code == "completion_unresolved" && strings.Contains(issue.Summary, "AB#101 HTTP 400")
			})) {
				t.Fatal(s.MetronomeHealth, m.items[101])
			}
		})
	}
}
