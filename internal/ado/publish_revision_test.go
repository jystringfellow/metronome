package ado

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorCompletionKeepsDroppedState(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.TypeMapping["Task"]["dropped"] = "Removed"
	o.TypeMapping["Task"]["done"] = "Closed"
	a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
	runMirror(t, m, o, a, b, mirrorRecord(3, 1, "claimed"))
	runMirror(t, m, o, mirrorRecord(4, 1, "slice_dropped"))
	s := runMirror(t, m, o, flow.Transition{Seq: 5, ItemID: a.ItemID, Ref: a.Ref, Transition: "done", DroppedSlices: []string{a.SliceID}})
	assertMirrorItemPruned(t, s, a.Ref)
	if m.items[101]["fields"].(map[string]any)["System.State"] != "Removed" || m.items[102]["fields"].(map[string]any)["System.State"] != "Closed" {
		t.Fatal(m.items)
	}
	for _, ops := range m.patches[101] {
		for _, op := range ops {
			if op.Path == "/fields/System.State" && op.Value == "Closed" {
				t.Fatal(ops)
			}
		}
	}
	f := m.items[12]["fields"].(map[string]any)
	if f["System.Tags"] != "" || f["System.AssignedTo"] != nil {
		t.Fatal(f)
	}
}

func TestMirrorCompletionTransientUpdateRecovers(t *testing.T) {
	for _, mode := range []string{"transient", "500", "raw", "400", "403", "429"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Closed"
			a := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, a, mirrorRecord(2, 2, "slice_created"), mirrorRecord(3, 1, "claimed"))
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "id=102") && slices.Contains(args, "PATCH") {
					switch mode {
					case "transient":
						return nil, errors.New("outage")
					case "raw":
						return nil, &exec.ExitError{}
					default:
						return nil, &exec.ExitError{Stderr: []byte("HTTP " + mode + " sentinel")}
					}
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 4, ItemID: a.ItemID, Ref: a.Ref, Transition: "done"}
			_, notes, err := publishRound(t, az, o, mirrorInput(done))
			s := mirrorState(t, o)
			if strings.Contains(notes, "sentinel") {
				t.Fatal(notes)
			}
			if mode == "400" {
				if err != nil || !s.completed(done) {
					t.Fatal(err, s)
				}
				return
			}
			if err == nil || s.completed(done) || len(s.Pending) != 1 || s.Pending[workFor(mirrorRecord(2, 2, "slice_created")).key()].State != "Closed" {
				t.Fatal(err, s)
			}
			f := m.items[12]["fields"].(map[string]any)
			if f["System.Tags"] == "" || f["System.AssignedTo"] == nil {
				t.Fatal("parent released", f)
			}
			patches := len(m.patches[101])
			s = runMirror(t, m, o, done)
			if !s.completed(done) || len(s.Pending) != 0 || len(m.patches[101]) != patches || m.items[102]["fields"].(map[string]any)["System.State"] != "Closed" || m.posts != 2 {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorCompletionReconcilesUncertainPOST(t *testing.T) {
	for _, retire := range []bool{false, true} {
		for _, visible := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/%v", retire, visible), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Closed"
				m.uncertain, m.hidden = true, true
				a := mirrorRecord(1, 1, "slice_created")
				s := runMirror(t, m, o, a)
				s.initMirror(o)
				w := s.Ambiguous[workFor(a).key()]
				w.Failures = DefaultRetryPolicy.Create
				w.Retire = retire
				s.Ambiguous[w.key()] = w
				o.RoundID = "same"
				s.Round = &sliceRound{ID: o.RoundID, Drained: true}
				storeMirrorState(t, o, s)
				m.hidden = !visible
				lookups := 0
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "wiql") {
						lookups++
					}
					return m.run(ctx, args...)
				}}
				done := flow.Transition{Seq: 2, ItemID: a.ItemID, Ref: a.Ref, Transition: "done"}
				if _, _, err := publishRound(t, az, o, mirrorInput(done)); err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
				if lookups != 1 || m.posts != 1 || len(s.Pending)+len(s.Ambiguous)+len(s.Slices) != 0 {
					t.Fatal(lookups, m.posts, s)
				}
				if visible {
					target := "Closed"
					if retire {
						target = "Done"
					}
					f := m.items[101]["fields"].(map[string]any)
					if f["System.State"] != target || hasMirrorIssue(s, w.key(), "completion_unresolved") {
						t.Fatal(f, s)
					}
					if retire && !strings.Contains(f["System.Tags"].(string), "slice-retired:") {
						t.Fatal(f)
					}
				} else {
					if !hasMirrorIssue(s, w.key(), "completion_unresolved") {
						t.Fatal(s)
					}
					s = runMirror(t, m, o)
					if !hasMirrorIssue(s, w.key(), "completion_unresolved") {
						t.Fatal(s)
					}
					o.AdoptedAway = map[string]int64{a.Ref: 1}
					s = runMirror(t, m, o)
					if hasMirrorIssue(s, w.key(), "completion_unresolved") {
						t.Fatal(s)
					}
				}
			})
		}
	}
}

func TestMirrorRejectedCreateNeedsExactGeneration(t *testing.T) {
	s := publishState{}
	s.initMirror(PublishOptions{SliceType: "Task"})
	a := workFor(mirrorRecord(1, 1, "slice_created"))
	for i := 1; i <= 300; i++ {
		w := a
		w.SliceID = fmt.Sprintf("I3.%d", i)
		s.issue(w, "create_failed", nil)
	}
	for _, w := range []sliceWork{workFor(mirrorRecord(1, 301, "slice_created")), {Ref: a.Ref, SliceID: a.SliceID, Gen: 2}} {
		if s.rejectedCreate(w) {
			t.Fatal(w)
		}
	}
	if !s.rejectedCreate(a) {
		t.Fatal("exact rejection lost")
	}
}

func TestAZBoundedHTTPClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	for _, status := range []int{400, 401, 403, 404, 407, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := fmt.Sprintf("#!/bin/sh\nprintf 'HTTP %d secret-sentinel' >&2\nprintf 'stdout-sentinel'\nexit 7\n", status)
			if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := (AZ{}).invoke(t.Context(), "https://example.com", "acme", "wiql", nil, nil, "POST", "", nil)
			var exit *azExitError
			if !errors.As(err, &exit) || exit.StatusCode != status || strings.Contains(err.Error(), "sentinel") {
				t.Fatal(err)
			}
		})
	}
	for _, text := range []string{"exit status 403", "TF123429 forbidden", "please login", "HTTP 403 then HTTP 429", strings.Repeat("x", maxAZStderr) + " HTTP 403"} {
		if got := classifyAZStatus([]byte(text)[:min(len(text), maxAZStderr)]); got != 0 {
			t.Fatal(text, got)
		}
	}
	var b azStderr
	_, _ = b.Write([]byte(strings.Repeat("x", 2*maxAZStderr)))
	if len(b.data) != maxAZStderr {
		t.Fatal(len(b.data))
	}
}

func TestMirrorProcessHTTPHolds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	for _, status := range []int{401, 403, 429} {
		for _, parent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/parent=%v", status, parent), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				dir := t.TempDir()
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				if err := os.WriteFile(filepath.Join(dir, "az"), []byte(fmt.Sprintf("#!/bin/sh\nprintf 'HTTP %d secret-sentinel' >&2\nexit 1\n", status)), 0700); err != nil {
					t.Fatal(err)
				}
				calls := 0
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if calls > 0 {
						t.Fatal("call after hold", args)
					}
					if slices.Contains(args, "workitems") && (slices.Contains(args, "POST") || parent && slices.Contains(args, "PATCH")) {
						calls++
						return runAZ(ctx, args...)
					}
					return m.run(ctx, args...)
				}}
				var input string
				if parent {
					o.SliceType = ""
					o.Mapping["claimed"] = "Invalid"
					input = mirrorInput(mirrorRecord(1, 1, "claimed"))
				} else {
					input = mirrorInput(mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created"))
				}
				_, notes, err := publishRound(t, az, o, input)
				if parent {
					if err == nil {
						t.Fatal("parent hold acknowledged")
					}
				} else {
					s := mirrorState(t, o)
					if err != nil || len(s.Pending) != 2 || len(s.Ambiguous) != 0 {
						t.Fatal(err, s)
					}
				}
				if calls != 1 || strings.Contains(notes, "sentinel") {
					t.Fatal(calls, notes)
				}
			})
		}
	}
}

func TestMirrorUnclassifiedQueueSaturationRecovers(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.Retry = nil
	o.MaxChildrenPerItem = 200
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitemtypes") {
			return nil, &exec.ExitError{}
		}
		return m.run(ctx, args...)
	}}
	var records []flow.Transition
	for i := 1; i <= 105; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	input := mirrorInput(records...)
	for round := 0; round < 7; round++ {
		_, _, err := publishRound(t, az, o, input)
		s := mirrorState(t, o)
		if err == nil || s.Failure != "queue_full" || len(s.Pending) != 100 || m.posts != 0 || s.completed(records[100]) {
			t.Fatal(round, err, s, m.posts)
		}
	}
	s := runMirror(t, m, o, records...)
	if len(s.Pending) != 0 || len(s.Slices) != 105 || m.posts != 105 || !s.completed(records[104]) {
		t.Fatal(s, m.posts)
	}
	runMirror(t, m, o, records...)
	if m.posts != 105 {
		t.Fatal(m.posts)
	}
}

func TestMirrorCompletionReconcilesLookupOnlyRetirement(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	a := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, a)
	s.initMirror(o)
	w := s.Slices[workFor(a).key()]
	delete(s.Slices, w.key())
	w.ID = 0
	w.Retire = true
	w.LookupOnly = true
	s.Pending[w.key()] = w
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"})
	if m.posts != 1 || len(s.Pending)+len(s.Slices) != 0 || !strings.Contains(m.items[101]["fields"].(map[string]any)["System.Tags"].(string), "slice-retired:") {
		t.Fatal(s, m.items)
	}
}

func revisionFailure(mode string) error {
	switch mode {
	case "transient":
		return errors.New("temporary outage")
	case "raw":
		return &exec.ExitError{}
	default:
		return &exec.ExitError{Stderr: []byte("HTTP " + mode)}
	}
}

func TestMirrorChildRejectionsAndCompletionReads(t *testing.T) {
	for _, final := range []bool{false, true} {
		for _, retire := range []bool{false, true} {
			for _, method := range []string{"GET", "PATCH"} {
				for _, mode := range []string{"400", "404", "409", "412", "401", "403", "407", "408", "429", "transient", "500", "raw"} {
					t.Run(fmt.Sprintf("final=%v/retire=%v/%s/%s", final, retire, method, mode), func(t *testing.T) {
						m, o := newMirrorServer(t), mirrorOptions(t)
						o.TypeMapping["Task"]["done"] = "Closed"
						a := mirrorRecord(1, 1, "slice_created")
						s := runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
						if final && retire {
							s.initMirror(o)
							w := s.Slices[workFor(a).key()]
							w.Retire = true
							s.Pending[w.key()] = w
							storeMirrorState(t, o, s)
						}
						event := mirrorRecord(3, 1, "slice_updated")
						event.SliceTitle = "Revised title"
						if retire {
							event.Transition = "slice_superseded"
						}
						if final {
							event = flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
						}
						calls := 0
						az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
							if slices.Contains(args, "id=101") && slices.Contains(args, method) {
								calls++
								return nil, revisionFailure(mode)
							}
							return m.run(ctx, args...)
						}}
						_, _, err := publishRound(t, az, o, mirrorInput(event))
						s = mirrorState(t, o)
						definite := mode == "400" || mode == "404" || method == "GET" && (mode == "409" || mode == "412")
						if definite {
							code := "child_update_failed"
							if retire {
								code = "retire_failed"
							}
							if mode == "404" {
								code = "child_missing"
							}
							if final && mode != "404" {
								code = "completion_unresolved"
							}
							if err != nil || len(s.Pending)+len(s.Ambiguous) != 0 || !s.completed(event) || (!final || mode != "404") && !hasMirrorIssue(s, workFor(a).key(), code) {
								t.Fatal(err, s)
							}
							if final && mode != "404" {
								issue := s.MetronomeHealth.Issues[0]
								if !strings.Contains(issue.Summary, "slice I3.1: AB#101 HTTP "+mode) {
									t.Fatal(issue)
								}
							}
							before := calls
							if _, _, err := publishRound(t, az, o, ""); err != nil || calls != before {
								t.Fatal("rejected work retried", err, calls, before)
							}
							if final && mode != "404" {
								s = mirrorState(t, o)
								if !hasMirrorIssue(s, workFor(a).key(), "completion_unresolved") {
									t.Fatal("completion evidence lost after clean round", s)
								}
								issue := s.MetronomeHealth.Issues[0]
								if !strings.Contains(issue.Summary, "slice I3.1: AB#101 HTTP "+mode) {
									t.Fatal(issue)
								}
							}
							return
						}
						if (err != nil) != final || len(s.Pending) != 1 || final && s.completed(event) {
							t.Fatal(err, s)
						}
						if final {
							f := m.items[12]["fields"].(map[string]any)
							if f["System.Tags"] == "" || f["System.AssignedTo"] == nil {
								t.Fatal("parent released", f)
							}
						}
						s = runMirror(t, m, o, event)
						if len(s.Pending) != 0 || !s.completed(event) || m.posts != 1 {
							t.Fatal(s, m.posts)
						}
					})
				}
			}
		}
	}
}

func TestMirrorCompletionLookupOutageRecovers(t *testing.T) {
	for _, retire := range []bool{false, true} {
		for _, mode := range []string{"transient", "500", "raw", "incomplete"} {
			t.Run(fmt.Sprintf("retire=%v/%s", retire, mode), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Closed"
				m.uncertain, m.hidden = true, true
				a := mirrorRecord(1, 1, "slice_created")
				s := runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
				w := s.Ambiguous[workFor(a).key()]
				w.Retire = retire
				s.Ambiguous[w.key()] = w
				storeMirrorState(t, o, s)
				m.hidden = false
				lookupStarted := false
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "wiql") {
						lookupStarted = true
					}
					if lookupStarted && mode == "incomplete" && slices.Contains(args, "workitemsbatch") && slices.Contains(args, "POST") {
						return []byte(`{"count":0,"value":[]}`), nil
					}
					if mode != "incomplete" && slices.Contains(args, "wiql") {
						return nil, revisionFailure(mode)
					}
					return m.run(ctx, args...)
				}}
				done := flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
				_, _, err := publishRound(t, az, o, mirrorInput(done))
				s = mirrorState(t, o)
				if err == nil || s.completed(done) || len(s.Ambiguous)+len(s.Pending) != 1 || hasMirrorIssue(s, w.key(), "completion_unresolved") || !hasMirrorIssue(s, w.key(), "lookup_failed") {
					t.Fatal(err, s)
				}
				f := m.items[12]["fields"].(map[string]any)
				if f["System.Tags"] == "" || f["System.AssignedTo"] == nil {
					t.Fatal("parent released", f)
				}
				s = runMirror(t, m, o, done)
				f = m.items[101]["fields"].(map[string]any)
				target := "Closed"
				if retire {
					target = "Done"
				}
				if !s.completed(done) || len(s.Pending)+len(s.Ambiguous) != 0 || f["System.State"] != target || m.posts != 1 || retire && !strings.Contains(f["System.Tags"].(string), "slice-retired:") {
					t.Fatal(s, f, m.posts)
				}
			})
		}
	}
}

func TestMirrorCompletionUnresolvedUsesFreedIssueSlots(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	m.uncertain, m.hidden = true, true
	a := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, a)
	w := s.Ambiguous[workFor(a).key()]
	s.clearIssue(w.key(), "")
	for i := 1; i <= mirrorIssueCap+5; i++ {
		prior := w
		prior.SliceID = fmt.Sprintf("I2.%d", i)
		s.issue(prior, "create_failed", nil)
	}
	s.issue(w, "create_ambiguous", nil)
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o, flow.Transition{Seq: 2, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"})
	if !hasMirrorIssue(s, w.key(), "completion_unresolved") || len(s.MetronomeHealth.Issues) != 1 || s.MetronomeHealth.IssuesOverflow != 0 {
		t.Fatal(s)
	}
}

func TestMirrorDepartedCompletionDoesNotSuppressReadoptedDrain(t *testing.T) {
	for _, transition := range []string{"done", "dropped"} {
		t.Run(transition, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.MaxChildrenPerItem = 1
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			a.AdoptedSeq, b.AdoptedSeq = 20, 20
			s := runMirror(t, m, o, a, b)
			if len(s.Pending) != 1 || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
			o.RoundID = "readopted"
			o.AdoptedAway = map[string]int64{a.Ref: 10}
			s = runMirror(t, m, o, flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, AdoptedSeq: 0, Transition: transition})
			if len(s.Pending) != 0 || len(s.Slices) != 2 || m.posts != 2 || s.Round == nil || !s.Round.Drained {
				t.Fatal(s, m.posts)
			}
		})
	}
}

func TestMirrorRejectedUpdateKeepsBindingForLifecycle(t *testing.T) {
	for _, status := range []string{"400", "409", "412"} {
		for _, method := range []string{"GET", "PATCH"} {
			if method == "PATCH" && status != "400" {
				continue
			}
			for _, next := range []string{"slice_superseded", "done", "dropped"} {
				t.Run(status+"/"+method+"/"+next, func(t *testing.T) {
					m, o := newMirrorServer(t), mirrorOptions(t)
					o.TypeMapping["Task"]["done"] = "Closed"
					o.TypeMapping["Task"]["dropped"] = "Removed"
					a := mirrorRecord(1, 1, "slice_created")
					s := runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
					s.initMirror(o)
					w := s.Slices[workFor(a).key()]
					w.Title, w.State = "Rejected title", "Done"
					w.Links = []string{"https://example.com/rejected-pr"}
					s.Pending[w.key()] = w
					storeMirrorState(t, o, s)
					az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
						if slices.Contains(args, "id=101") && slices.Contains(args, method) {
							return nil, revisionFailure(status)
						}
						return m.run(ctx, args...)
					}}
					if _, _, err := publishRound(t, az, o, ""); err != nil {
						t.Fatal(err)
					}
					s = mirrorState(t, o)
					bound := s.Slices[w.key()]
					if bound.ID != 101 || bound.Title != "" || bound.State != "" || len(bound.Links) != 0 || len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, w.key(), "child_update_failed") {
						t.Fatal(s)
					}
					calls := m.calls
					runMirror(t, m, o)
					if m.calls != calls {
						t.Fatal("isolated update retried during idle round")
					}
					event := mirrorRecord(3, 1, next)
					if next != "slice_superseded" {
						event = flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, Transition: next}
					}
					patches := len(m.patches[101])
					s = runMirror(t, m, o, event)
					f := m.items[101]["fields"].(map[string]any)
					target := "Removed"
					if next == "done" {
						target = "Closed"
					}
					if f["System.State"] != target || f["System.Title"] != a.SliceTitle || len(m.items[101]["relations"].([]any)) != 1 || m.posts != 1 || len(s.Slices)+len(s.Pending) != 0 {
						t.Fatal(s, m.items[101])
					}
					if next == "slice_superseded" && !strings.Contains(f["System.Tags"].(string), "slice-retired:") {
						t.Fatal(f)
					}
					for _, ops := range m.patches[101][patches:] {
						for _, op := range ops {
							if op.Path == "/fields/System.Title" || op.Path == "/relations/-" || op.Path == "/fields/System.State" && op.Value == "Done" {
								t.Fatal("replayed rejected payload", ops)
							}
						}
					}
				})
			}
		}
	}
}

func TestMirrorCompletionUnclassifiedInvalidState(t *testing.T) {
	for _, retire := range []bool{false, true} {
		for _, fallbackFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("retire=%v/fallbackFails=%v", retire, fallbackFails), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Invalid"
				if retire {
					o.TypeMapping["Task"]["dropped"] = "Invalid"
				}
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
				m.invalid = true
				patches := 0
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "id=101") && slices.Contains(args, "PATCH") {
						patches++
						if patches == 1 {
							return nil, &exec.ExitError{Stderr: []byte("TF401320: Rule Error")}
						}
						if fallbackFails {
							return nil, &exec.ExitError{}
						}
					}
					return m.run(ctx, args...)
				}}
				done := flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
				_, notes, err := publishRound(t, az, o, mirrorInput(done))
				s = mirrorState(t, o)
				if patches != 2 || !strings.Contains(notes, "invalid_state") {
					t.Fatal(patches, notes, err)
				}
				if fallbackFails {
					f := m.items[12]["fields"].(map[string]any)
					if err == nil || s.completed(done) || len(s.Pending) != 1 || f["System.AssignedTo"] == nil || f["System.Tags"] == "" {
						t.Fatal(err, s, f)
					}
					s = runMirror(t, m, o, done)
				} else if err != nil {
					t.Fatal(err)
				}
				f, parent := m.items[101]["fields"].(map[string]any), m.items[12]["fields"].(map[string]any)
				if !s.completed(done) || len(s.Pending)+len(s.Slices) != 0 || f["System.State"] != "Doing" || parent["System.State"] != "Done" || parent["System.AssignedTo"] != nil || parent["System.Tags"] != "" {
					t.Fatal(s, f, parent)
				}
				if retire {
					if !strings.Contains(f["System.Tags"].(string), "slice-retired:") {
						t.Fatal(f)
					}
				} else if f["System.Title"] != "Final title" || len(m.items[101]["relations"].([]any)) != 2 {
					t.Fatal(m.items[101])
				}
			})
		}
	}
}

func TestMirrorInvalidStateDoesNotMaskHTTPHold(t *testing.T) {
	for _, mode := range []string{"401", "403", "429", "408", "500"} {
		t.Run(mode, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.TypeMapping["Task"]["done"] = "Invalid"
			a := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, a, mirrorRecord(2, 1, "claimed"))
			patches := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "id=101") && slices.Contains(args, "PATCH") {
					patches++
					return nil, revisionFailure(mode)
				}
				return m.run(ctx, args...)
			}}
			done := flow.Transition{Seq: 3, Ref: a.Ref, ItemID: a.ItemID, Transition: "done"}
			_, notes, err := publishRound(t, az, o, mirrorInput(done))
			s := mirrorState(t, o)
			parent := m.items[12]["fields"].(map[string]any)
			if err == nil || s.completed(done) || patches != 1 || len(s.Pending) != 1 || strings.Contains(notes, "invalid_state") || parent["System.AssignedTo"] == nil || parent["System.Tags"] == "" {
				t.Fatal(err, s, patches, notes, parent)
			}
		})
	}
}

func TestMirrorDefiniteCreateRejectionIsNotExhaustion(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	posts := 0
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "POST") && slices.Contains(args, "workitems") {
			posts++
			return nil, &exec.ExitError{Stderr: []byte("ERROR: Bad Request HTTP 400 secret-sentinel")}
		}
		return m.run(ctx, args...)
	}}
	r := mirrorRecord(1, 1, "slice_created")
	r.SliceTitle = strings.Repeat("😀", 300)
	_, notes, err := publishRound(t, az, o, mirrorInput(r))
	if err != nil {
		t.Fatal(err, notes)
	}
	for seq := int64(2); seq <= 8; seq++ {
		if _, notes, err = publishRound(t, az, o, mirrorInput(mirrorRecord(seq, 1, "claimed"))); err != nil {
			t.Fatal(err, notes)
		}
	}
	if strings.Contains(notes, "secret-sentinel") {
		t.Fatal(notes)
	}
	s := mirrorState(t, o)
	codes := []string{}
	for _, issue := range s.MetronomeHealth.Issues {
		codes = append(codes, issue.Code)
	}
	if !slices.Contains(codes, "create_failed") || slices.Contains(codes, "retry_exhausted") || len(s.Pending) != 0 || posts != 1 {
		t.Fatal(codes, s.Pending, posts)
	}
}
