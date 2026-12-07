package ado

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorSliceDropsNeverAffectParent(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		for _, mode := range []string{"pre-cutover", "bound", "pending", "missing", "disabled", "unmapped", "explicit"} {
			t.Run(spelling+"/"+mode, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				if mode == "pending" {
					o.MaxChildrenPerItem = 1
				}
				create := mirrorRecord(1, 1, "slice_created")
				if mode != "pre-cutover" && mode != "missing" {
					if mode == "pending" {
						runMirror(t, m, o, mirrorRecord(1, 2, "slice_created"), create)
					} else {
						runMirror(t, m, o, create)
					}
				}
				if mode == "disabled" {
					o.TypeMapping["Task"]["slice_dropped"] = ""
				}
				if mode == "unmapped" {
					delete(o.TypeMapping["Task"], "dropped")
				}
				if mode == "explicit" {
					o.TypeMapping["Task"]["slice_dropped"] = "Doing"
				}
				if mode == "pre-cutover" {
					o.SliceSince = 1
				}
				s := mirrorState(t, o)
				s.Items[create.Ref] = publishedItem{Baseline: "source", State: "Active", Assigned: "agent", Taken: true}
				storeMirrorState(t, o, s)
				beforeItems := clonePublishState(s).Items
				parent, _ := json.Marshal(m.items[12])
				beforeCalls, beforePosts := m.calls, m.posts
				drop := mirrorRecord(2, 1, spelling)
				drop.PR = &flow.TransitionPR{Repo: "acme/app", Number: 7}
				drop.Takeover = &flow.Takeover{Assignee: "pat@example.com", State: "Active"}
				// Retain the round so a pending create stays deferred while its drop coalesces.
				if mode == "pending" {
					o.RoundID = "drop"
					s.initMirror(o)
					s.Round.Counts[create.Ref] = 1
					s.Round.Drained = true
					storeMirrorState(t, o, s)
				}
				s = runMirror(t, m, o, drop)
				afterParent, _ := json.Marshal(m.items[12])
				if string(parent) != string(afterParent) || !reflect.DeepEqual(beforeItems, s.Items) || len(m.patches[12]) != 0 || m.posts != beforePosts {
					t.Fatal("slice drop mutated parent or created a child", s, m.patches[12])
				}
				if mode == "pre-cutover" && m.calls != beforeCalls {
					t.Fatal("ignored drop made az calls")
				}
				if mode == "missing" && !hasMirrorIssue(s, workFor(create).key(), "child_missing") {
					t.Fatal(s)
				}
				if mode == "pending" {
					w := s.Pending[workFor(create).key()]
					if w.State != "Done" || len(w.Links) != 0 {
						t.Fatal(w)
					}
					o.RoundID = "drain"
					s = runMirror(t, m, o)
				}
				if bound, ok := s.Slices[workFor(create).key()]; ok {
					fields := m.items[bound.ID]["fields"].(map[string]any)
					want := "Done"
					if mode == "disabled" || mode == "unmapped" {
						want = "New"
					}
					if mode == "explicit" {
						want = "Doing"
					}
					if fields["System.State"] != want || strings.Contains(fields["System.Tags"].(string), "slice-retired:") {
						t.Fatal(fields)
					}
					for _, patch := range m.patches[bound.ID] {
						for _, op := range patch {
							if op.Path == "/relations/-" {
								t.Fatal("drop attached PR", patch)
							}
						}
					}
				}
			})
		}
	}
}

func TestMirrorOpaqueQueueSaturationDrainsWithoutDuplicatePOST(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.MaxChildrenPerItem = 200
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return clock }
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
			m.posts++
			// The lookup fence must be durable before the uncertain external effect.
			if len(mirrorState(t, o).Ambiguous) == 0 {
				t.Fatal("POST without reservation")
			}
			return nil, &exec.ExitError{Stderr: []byte("TF401320: Rule Error")}
		}
		return m.run(ctx, args...)
	}}
	var records []flow.Transition
	for i := 1; i <= 101; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	input := mirrorInput(records...)
	for round := 0; round < 6; round++ {
		_, _, err := publishRound(t, az, o, input)
		if round < 5 && (err == nil || !strings.Contains(err.Error(), "queue_full")) {
			t.Fatal(round, err)
		}
		if round == 5 && err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(6 * time.Hour)
	}
	if m.posts != 101 || !mirrorState(t, o).completed(records[100]) {
		t.Fatal(m.posts, mirrorState(t, o))
	}
	for i := 0; i < 6; i++ {
		if _, _, err := publishRound(t, az, o, input); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(6 * time.Hour)
	}
	s := mirrorState(t, o)
	if m.posts != 101 || len(s.Pending)+len(s.Ambiguous) != 0 || s.Failure != "" {
		t.Fatal(m.posts, s)
	}
	// Terminal evidence must not obstruct subsequent parent completion and unrelated claims.
	done := flow.Transition{Seq: 102, ItemID: "I3", Ref: "AB#12", Transition: "done"}
	other := flow.Transition{Seq: 103, ItemID: "I4", Ref: "AB#13", Transition: "claimed"}
	if _, _, err := publishRound(t, az, o, mirrorInput(done, other)); err != nil {
		t.Fatal(err)
	}
	if len(m.patches[13]) == 0 {
		t.Fatal("other parent did not publish")
	}
}

func TestMirrorLookupAllowanceLegacyAndRoundBoundaries(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprint(named), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			o.now = func() time.Time { return clock }
			if named {
				o.RoundID = "one"
			}
			s := mirrorState(t, o)
			s.initMirror(o)
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			w.LookupOnly, w.Attempted = true, true
			w.Failures, w.FirstFailed = 5, clock.Add(-48*time.Hour).Unix()
			s.Ambiguous[w.key()] = w
			storeMirrorState(t, o, s)
			s = runMirror(t, m, o)
			got := s.Ambiguous[w.key()]
			if got.Failures != 1 || got.FirstFailed != clock.Unix() || !got.LookupTracking {
				t.Fatal(got)
			}
			s = runMirror(t, m, o)
			want := 2
			if named {
				want = 1
			}
			if s.Ambiguous[w.key()].Failures != want {
				t.Fatal(s)
			}
			// Age alone is insufficient, and same-round pages cannot spend the allowance.
			clock = clock.Add(24 * time.Hour)
			if named {
				s = runMirror(t, m, o)
				if s.Ambiguous[w.key()].Failures != 1 {
					t.Fatal(s)
				}
			}
			for i := want; i < 5; i++ {
				if named {
					o.RoundID = fmt.Sprint(i)
				}
				s = runMirror(t, m, o)
			}
			if len(s.Ambiguous) != 0 || !hasMirrorIssue(s, w.key(), "retry_exhausted") || m.posts != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorResumedFinalizationRetainsBinding(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	o.TypeMapping["Task"]["done"] = "Done"
	create := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, create)
	s.initMirror(o)
	w := s.Slices[workFor(create).key()]
	w.Finalize = true
	w.State = "Done"
	w.Failures = 5
	w.FirstFailed = time.Now().Add(-48 * time.Hour).Unix()
	s.Slices[w.key()] = w
	s.issue(w, "retry_exhausted", nil)
	storeMirrorState(t, o, s)
	update := mirrorRecord(2, 1, "slice_updated")
	update.SliceTitle = "Resumed"
	s = runMirror(t, m, o, update)
	if s.Slices[w.key()].ID != 101 || s.Slices[w.key()].Finalize || len(s.Pending) != 0 {
		t.Fatal(s)
	}
	s = runMirror(t, m, o, flow.Transition{Seq: 3, ItemID: create.ItemID, Ref: create.Ref, Transition: "done"})
	if len(s.Slices) != 0 || m.posts != 1 || m.items[101]["fields"].(map[string]any)["System.State"] != "Done" {
		t.Fatal(s)
	}
}

func TestMirrorMarkerVisibleBeforeExhaustion(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return clock }
	m.uncertain, m.hidden = true, true
	r := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, r)
	for i := 0; i < 4; i++ {
		clock = clock.Add(6 * time.Hour)
		runMirror(t, m, o)
	}
	clock = clock.Add(6 * time.Hour)
	m.uncertain, m.hidden = false, false
	s := runMirror(t, m, o)
	if s.Slices[workFor(r).key()].ID != 101 || len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
}

func TestADOLegacySliceDropIgnored(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		m, o := newMirrorServer(t), mirrorOptions(t)
		o.SliceType = ""
		r := mirrorRecord(1, 1, spelling)
		s := runMirror(t, m, o, r)
		if m.calls != 0 || len(s.Items) != 0 {
			t.Fatal(s, m.calls)
		}
	}
}
