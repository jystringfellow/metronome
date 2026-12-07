package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorCompletionStreamsLargeItems(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(fmt.Sprint(mapped), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.MaxChildrenPerItem = 200
			if mapped {
				o.TypeMapping["Task"]["done"] = "Done"
			} else {
				o.TypeMapping = nil
			}
			var records []flow.Transition
			for i := 1; i <= 110; i++ {
				records = append(records, mirrorRecord(int64(i), i, "slice_created"))
			}
			runMirror(t, m, o, records...)
			runMirror(t, m, o, mirrorRecord(111, 1, "claimed"))
			reads := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "GET") && slices.Contains(args, "workitems") {
					reads++
					checkpoint := mirrorState(t, o)
					if checkpoint.Seq != 111 || len(checkpoint.Pending) > 1 {
						t.Fatal("completion was acknowledged or bulk queued", checkpoint)
					}
					for key, w := range checkpoint.Pending {
						if w.Finalize {
							if _, bound := checkpoint.Slices[key]; bound {
								t.Fatal("finalization kept duplicate binding")
							}
						}
					}
				}
				return m.run(ctx, args...)
			}}
			_, _, err := publishRound(t, az, o, mirrorInput(flow.Transition{Seq: 112, ItemID: "I3", Ref: "AB#12", Transition: "done"}))
			s := mirrorState(t, o)
			if err != nil || len(s.Pending)+len(s.Slices) != 0 || s.Seq != 112 {
				t.Fatal(err, s)
			}
			if !mapped && reads != 0 {
				t.Fatal("idle child GETs", reads)
			}
			if mapped && reads != 110 {
				t.Fatal(reads)
			}
			if m.items[12]["fields"].(map[string]any)["System.AssignedTo"] != nil {
				t.Fatal("parent assignment retained", m.items[12])
			}
			if mapped {
				for id, item := range m.items {
					if id >= 100 && item["fields"].(map[string]any)["System.State"] != "Done" {
						t.Fatal(item)
					}
				}
			}
		})
	}
}

func TestMirrorCompletionPreservesPendingRetirement(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.TypeMapping["Task"]["dropped"] = "Removed"
	o.TypeMapping["Task"]["done"] = "Done"
	a := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, a)
	failed := false
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") && !failed {
			failed = true
			return nil, errors.New("transient retirement failure")
		}
		return m.run(ctx, args...)
	}}
	done := flow.Transition{Seq: 3, ItemID: "I3", Ref: "AB#12", Transition: "done"}
	_, _, err := publishRound(t, az, o, mirrorInput(mirrorRecord(2, 1, "slice_superseded"), done))
	s := mirrorState(t, o)
	fields := m.items[101]["fields"].(map[string]any)
	if err != nil || len(s.Pending)+len(s.Slices) != 0 || fields["System.State"] != "Removed" || fields["System.Tags"] != "metronome:slice-retired:laptop-a:I3.1:g1" {
		t.Fatal(err, s, fields)
	}
}

func TestMirrorChildPatch404PrecedesInvalidState(t *testing.T) {
	for _, event := range []string{"claimed", "slice_superseded"} {
		t.Run(event, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			a := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, a)
			o.TypeMapping["Task"][event] = "Invalid"
			o.TypeMapping["Task"]["dropped"] = "Invalid"
			patches, metadata := 0, 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitemtypes") {
					metadata++
				}
				if slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") {
					patches++
					return nil, newAZExit(1, 404)
				}
				return m.run(ctx, args...)
			}}
			_, _, err := publishRound(t, az, o, mirrorInput(mirrorRecord(2, 1, event)))
			s := mirrorState(t, o)
			key := workFor(a).key()
			if err != nil || patches != 1 || metadata != 0 || len(s.Pending)+len(s.Slices) != 0 || !hasMirrorIssue(s, key, "child_missing") || hasMirrorIssue(s, key, "invalid_state") {
				t.Fatal(err, s, patches, metadata)
			}
		})
	}
}

func TestMirrorCompletionCanFreeSpaceBeforeDrainCheckpoint(t *testing.T) {
	for _, event := range []string{"done", "dropped"} {
		t.Run(event, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.RoundID = "bounded-round"
			o.TypeMapping = nil
			s := runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"))
			s.initMirror(o)
			s.Round.Drained = false
			s.Items["AB#12"] = publishedItem{Linked: []string{"padding"}}
			s.health()
			data, _ := json.Marshal(s)
			entry := s.Items["AB#12"]
			entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-2)
			s.Items["AB#12"] = entry
			data, _ = json.Marshal(s)
			if len(data) != mirrorStateBudget-2 {
				t.Fatal(len(data))
			}
			storeMirrorState(t, o, s)
			s = runMirror(t, m, o, flow.Transition{Seq: 2, ItemID: "I3", Ref: "AB#12", Transition: event})
			if s.Seq != 2 || len(s.Slices)+len(s.Pending)+len(s.Items) != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorOmittedScopeSurvivesByteBoundary(t *testing.T) {
	o := mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	for i := 1; i <= 258; i++ {
		w := workFor(mirrorRecord(int64(i), i, "pr_open"))
		s.omit(mirrorIssue{Key: w.key(), Ref: w.Ref, Code: "child_missing"})
	}
	h := s.MetronomeHealth
	scope := "scope:" + issueDigest("AB#12/0") + "/child_missing"
	prior, ok := h.Omitted[scope]
	if !ok || prior.Count != 2 {
		t.Fatal(h.Omitted)
	}
	// Increment 9 -> 10 costs one serialized byte, crossing the attribution ceiling.
	prior.Count = 9
	h.Omitted[scope] = prior
	h.IssuesOverflow = 265
	s.Items["AB#13"] = publishedItem{Linked: []string{"padding"}}
	data, _ := json.Marshal(s)
	entry := s.Items["AB#13"]
	entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-2048-len(data)+len("padding"))
	s.Items["AB#13"] = entry
	w := workFor(mirrorRecord(259, 259, "pr_open"))
	s.omit(mirrorIssue{Key: w.key(), Ref: w.Ref, Code: "child_missing"})
	if h.Omitted[scope] != prior {
		t.Fatal("scope attribution discarded", h.Omitted[scope], prior)
	}
	if h.IssuesOverflow != 266 {
		t.Fatal(h.IssuesOverflow)
	}
	s.prune("AB#12", 1)
	// Only the new un-attributed issue remains after all prior scopes are pruned.
	if h.IssuesOverflow != 1 {
		t.Fatal(h.IssuesOverflow)
	}
}

func TestMirrorCompletionSaturationKeepsUncompletedProgress(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.MaxChildrenPerItem = 200
	o.TypeMapping["Task"]["done"] = "Done"
	var records []flow.Transition
	for i := 1; i <= 110; i++ {
		records = append(records, mirrorRecord(int64(i), i, "slice_created"))
	}
	runMirror(t, m, o, records...)
	runMirror(t, m, o, mirrorRecord(111, 1, "claimed"))
	unavailable := true
	az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if unavailable && slices.Contains(args, "PATCH") && !slices.Contains(args, "id=12") {
			return nil, errors.New("transient")
		}
		return m.run(ctx, args...)
	}}
	done := flow.Transition{Seq: 112, ItemID: "I3", Ref: "AB#12", Transition: "done"}
	_, _, err := publishRound(t, az, o, mirrorInput(done))
	s := mirrorState(t, o)
	if err == nil || !strings.Contains(err.Error(), "completion held") || s.Seq != 111 || s.completed(done) || len(s.Pending) != 1 || len(s.Slices) != 109 {
		t.Fatal(err, s.Seq, len(s.Pending), len(s.Slices))
	}
	if m.items[12]["fields"].(map[string]any)["System.AssignedTo"] == nil {
		t.Fatal("parent released before retry admission")
	}
	unavailable = false
	s = runMirror(t, m, o, done)
	if s.Seq != 112 || len(s.Pending)+len(s.Slices) != 0 || m.posts != 110 || m.items[12]["fields"].(map[string]any)["System.AssignedTo"] != nil {
		t.Fatal(s, m.posts)
	}
}

func TestMirrorFinalizeReservationFitsWithoutBinding(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	a := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, a)
	s.initMirror(o)
	w := s.Slices[workFor(a).key()]
	delete(s.Slices, w.key())
	w.Finalize = true
	w.State = "Done"
	s.Pending[w.key()] = w
	m.items[w.ID]["fields"].(map[string]any)["System.State"] = "Done"
	s.Items["AB#13"] = publishedItem{Linked: []string{"padding"}}
	s.health()
	data, _ := json.Marshal(s)
	entry := s.Items["AB#13"]
	entry.Linked[0] = strings.Repeat("x", mirrorStateBudget-len(data)+len("padding")-2)
	s.Items["AB#13"] = entry
	storeMirrorState(t, o, s)
	s = runMirror(t, m, o)
	if len(s.Pending)+len(s.Slices) != 0 || s.Failure != "" {
		t.Fatal(s)
	}
}
