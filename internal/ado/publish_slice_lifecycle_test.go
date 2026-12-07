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
				// Cancel the pending create before draining, even within the capped round.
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
					if _, ok := s.Pending[workFor(create).key()]; ok {
						t.Fatal("dropped create remains queued", s)
					}
					o.RoundID = "drain"
					s = runMirror(t, m, o)
					if m.posts != beforePosts || hasMirrorIssue(s, workFor(create).key(), "child_missing") {
						t.Fatal("dropped create was recreated", s, m.posts)
					}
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
	}
	if m.posts != 101 || !mirrorState(t, o).completed(records[100]) {
		t.Fatal(m.posts, mirrorState(t, o))
	}
	for i := 0; i < 6; i++ {
		if _, _, err := publishRound(t, az, o, input); err != nil {
			t.Fatal(err)
		}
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
			if named {
				o.RoundID = "one"
			}
			s := mirrorState(t, o)
			s.initMirror(o)
			w := workFor(mirrorRecord(1, 1, "slice_created"))
			w.LookupOnly, w.Attempted = true, true
			w.Failures = 5
			s.Ambiguous[w.key()] = w
			storeMirrorState(t, o, s)
			s = runMirror(t, m, o)
			got := s.Ambiguous[w.key()]
			if got.Failures != 1 || !got.LookupTracking {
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
			// Same-round pages cannot spend the allowance.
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
	for _, retire := range []bool{false, true} {
		t.Run(fmt.Sprint("retire=", retire), func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			m.uncertain, m.hidden = true, true
			r := mirrorRecord(1, 1, "slice_created")
			runMirror(t, m, o, r)
			for i := 0; i < mirrorRetryLimit-1; i++ {
				o.RoundID = fmt.Sprint(i)
				if retire && i == 0 {
					runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
				} else {
					runMirror(t, m, o)
				}
			}
			m.uncertain, m.hidden = false, false
			o.RoundID = "visible"
			s := runMirror(t, m, o)
			if len(s.Pending)+len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(r).key(), "retry_exhausted") || m.posts != 1 {
				t.Fatal(s, m.posts)
			}
			if retire {
				fields := m.items[101]["fields"].(map[string]any)
				if len(s.Slices) != 0 || fields["System.State"] != "Done" || fields["System.Tags"] != "metronome:slice-retired:laptop-a:I3.1:g1" {
					t.Fatal(s, fields)
				}
			} else if s.Slices[workFor(r).key()].ID != 101 {
				t.Fatal(s)
			}
		})
	}
}

func TestADOLegacySliceDropIgnored(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		m, o := newMirrorServer(t), mirrorOptions(t)
		o.SliceType = ""
		r := mirrorRecord(1, 1, spelling)
		s := runMirror(t, m, o, r)
		if m.calls != 0 || len(s.Items) != 0 || !s.completed(r) || s.Seq != r.Seq || len(s.Completed) != 1 {
			t.Fatal(s, m.calls)
		}
	}
}

func TestMirrorOpaqueSupersessionQueueDrainsWithoutDuplicatePOST(t *testing.T) {
	for _, completion := range []string{"done", "dropped"} {
		t.Run(completion, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			o.MaxChildrenPerItem = 200
			posted := map[string]bool{}
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
					fences := mirrorState(t, o).Ambiguous
					if len(fences) != 1 {
						t.Fatal("missing durable POST fence", fences)
					}
					for key := range fences {
						if posted[key] {
							t.Fatal("duplicate POST", key)
						}
						posted[key] = true
					}
					m.posts++
					return nil, &exec.ExitError{Stderr: []byte("TF401320: Rule Error")}
				}
				return m.run(ctx, args...)
			}}
			var records []flow.Transition
			for i := 1; i <= 101; i++ {
				records = append(records, mirrorRecord(int64(2*i-1), i, "slice_created"), mirrorRecord(int64(2*i), i, "slice_superseded"))
			}
			input := mirrorInput(records...)
			o.RoundID = "initial"
			if _, _, err := publishRound(t, az, o, input); err == nil || !strings.Contains(err.Error(), "queue_full") {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			if len(s.Pending) != 100 || len(s.Ambiguous) != 0 || m.posts != 100 {
				t.Fatal(s, m.posts)
			}
			for round := 1; round < mirrorRetryLimit-1; round++ {
				o.RoundID = fmt.Sprint(round)
				for page := 0; page < 2; page++ {
					if _, _, err := publishRound(t, az, o, input); err == nil || !strings.Contains(err.Error(), "queue_full") {
						t.Fatal(round, page, err)
					}
				}
				s = mirrorState(t, o)
				for _, w := range s.Pending {
					if !w.Retire || !w.LookupOnly || w.Failures != min(round+1, mirrorRetryLimit) {
						t.Fatal("round accounting or premature expiry", round, w)
					}
				}
				if len(s.Pending) != 100 || m.posts != 100 {
					t.Fatal(s, m.posts)
				}
			}
			o.RoundID = "expired"
			if _, _, err := publishRound(t, az, o, input); err != nil {
				t.Fatal(err)
			}
			s = mirrorState(t, o)
			if m.posts != 101 || !s.completed(records[len(records)-1]) || len(s.Pending) != 1 {
				t.Fatal(s, m.posts)
			}
			for round := 0; round < 4; round++ {
				o.RoundID = fmt.Sprint("last-", round)
				if _, _, err := publishRound(t, az, o, input); err != nil {
					t.Fatal(err)
				}
			}
			s = mirrorState(t, o)
			if len(s.Pending)+len(s.Ambiguous) != 0 || s.MetronomeHealth.HasPending || s.Failure != "" || m.posts != 101 {
				t.Fatal(s, m.posts)
			}
			calls := m.calls
			o.RoundID = "idle"
			if _, _, err := publishRound(t, az, o, input); err != nil || m.calls != calls {
				t.Fatal("completed replay restarted work", err, m.calls, calls)
			}
			done := flow.Transition{Seq: 203, ItemID: "I3", Ref: "AB#12", Transition: completion}
			other := flow.Transition{Seq: 204, ItemID: "I4", Ref: "AB#13", Transition: "claimed"}
			if _, _, err := publishRound(t, az, o, mirrorInput(done, other)); err != nil || len(m.patches[13]) == 0 {
				t.Fatal("parent publishing did not recover", err, m.patches)
			}
		})
	}
}

func TestMirrorDroppedDeferredCreatesCanceledBeforeDrain(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		for _, mode := range []string{"same batch", "cap", "403", "429", "uncertain"} {
			t.Run(spelling+"/"+mode, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.RoundID = "initial"
				create := mirrorRecord(1, 2, "slice_created")
				drop := mirrorRecord(3, 2, spelling)
				if mode == "same batch" {
					s := runMirror(t, m, o, create, drop)
					if m.posts != 0 || len(s.Pending)+len(s.Slices)+len(s.Ambiguous) != 0 || hasMirrorIssue(s, workFor(create).key(), "child_missing") || !s.completed(drop) {
						t.Fatal(s, m.posts)
					}
					s = runMirror(t, m, o, create, drop)
					if m.posts != 0 {
						t.Fatal("replay created dropped child", s)
					}
					return
				}
				if mode == "uncertain" {
					m.uncertain, m.hidden = true, true
					runMirror(t, m, o, create)
				} else {
					if mode == "cap" {
						o.MaxChildrenPerItem = 1
					} else if mode == "403" {
						m.hold = 403
					} else {
						m.hold = 429
					}
					runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"), create)
				}
				posts := m.posts
				m.hold, m.uncertain = 0, false
				o.RoundID = "drop"
				s := runMirror(t, m, o, drop)
				if mode == "uncertain" {
					if w := s.Ambiguous[workFor(create).key()]; !w.LookupOnly || w.State != "Done" || !w.Attempted {
						t.Fatal(s)
					}
					m.hidden = false
					o.RoundID = "visible"
					s = runMirror(t, m, o)
					if m.posts != posts || m.items[101]["fields"].(map[string]any)["System.State"] != "Done" {
						t.Fatal(s, m.posts)
					}
				} else {
					if _, queued := s.Pending[workFor(create).key()]; queued || hasMirrorIssue(s, workFor(create).key(), "child_missing") {
						t.Fatal(s)
					}
					// A definite hold on the other slice may retry once; this one must never POST.
					want := posts
					if mode != "cap" {
						want++
					}
					o.RoundID = "idle"
					s = runMirror(t, m, o)
					if m.posts != want {
						t.Fatal(s, m.posts, want)
					}
				}
				if len(m.patches[12]) != 0 {
					t.Fatal("drop wrote parent", m.patches[12])
				}
				// Reapproval of the same slice ID is independent of its dropped generation.
				next := mirrorRecord(4, 2, "slice_created")
				next.PlanGen, next.SliceCreatedSeq = 2, 4
				o.RoundID = "gen2"
				s = runMirror(t, m, o, next)
				if s.Slices[workFor(next).key()].ID == 0 {
					t.Fatal(s)
				}
			})
		}
	}
}

func TestMirrorDropAfterRejectedCreatePreservesDiagnostic(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		for _, evidence := range []string{"stored", "omitted", "scope"} {
			t.Run(spelling+"/"+evidence, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				r := mirrorRecord(1, 1, "slice_created")
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
						m.posts++
						return nil, azReason("Bad Request")
					}
					return m.run(ctx, args...)
				}}
				if _, _, err := publishRound(t, az, o, mirrorInput(r)); err != nil {
					t.Fatal(err)
				}
				s := mirrorState(t, o)
				if !hasMirrorIssue(s, workFor(r).key(), "create_failed") {
					t.Fatal(s)
				}
				if evidence != "stored" {
					issue := s.MetronomeHealth.Issues[0]
					s.MetronomeHealth.Issues = nil
					if evidence == "scope" {
						for i := 0; i < 256; i++ {
							s.omit(mirrorIssue{Key: fmt.Sprint(i), Code: "invalid_state", Ref: "AB#13"})
						}
					}
					s.omit(issue)
					storeMirrorState(t, o, s)
				}
				drop := mirrorRecord(2, 1, spelling)
				s = runMirror(t, m, o, drop)
				if hasMirrorIssue(s, workFor(r).key(), "child_missing") || !s.rejectedCreate(workFor(r)) || m.posts != 1 || len(m.patches[12]) != 0 {
					t.Fatal(s, m.posts)
				}
				other := flow.Transition{Seq: 3, ItemID: "I4", Ref: "AB#13", Transition: "claimed"}
				runMirror(t, m, o, other)
				if len(m.patches[13]) == 0 {
					t.Fatal("parent did not publish")
				}
			})
		}
	}
}

func TestMirrorDropCancelsDirectlyRejectedCreateBeforeDrain(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		for _, hold := range []string{"401", "407", "403", "429"} {
			t.Run(spelling+"/"+hold, func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				o.RoundID = "held"
				create := mirrorRecord(1, 1, "slice_created")
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "workitems") && slices.Contains(args, "POST") {
						m.posts++
						return nil, newAZExit(1, map[string]int{"401": 401, "407": 407, "403": 403, "429": 429}[hold])
					}
					return m.run(ctx, args...)
				}}
				if _, _, err := publishRound(t, az, o, mirrorInput(create)); err != nil {
					t.Fatal(err)
				}
				s := mirrorState(t, o)
				key := workFor(create).key()
				w, queued := s.Pending[key]
				if !queued || !w.Attempted || w.ID != 0 || w.LookupOnly || w.Retire || len(s.Ambiguous) != 0 || m.posts != 1 {
					t.Fatal("fixture did not directly reject the queued create", s, m.posts)
				}
				// Sign-in/access/rate limiting recovers before this round's drain.
				o.RoundID = "drop"
				drop := mirrorRecord(2, 1, spelling)
				s = runMirror(t, m, o, create, drop)
				if !s.completed(drop) || len(s.Pending)+len(s.Ambiguous)+len(s.Slices) != 0 || hasMirrorIssue(s, key, "child_missing") || m.posts != 1 {
					t.Fatal("dropped held create was retried or misreported", s, m.posts)
				}
				o.RoundID = "replay"
				s = runMirror(t, m, o, create, drop)
				o.RoundID = "idle"
				s = runMirror(t, m, o)
				if m.posts != 1 || len(m.patches[12]) != 0 || hasMirrorIssue(s, key, "child_missing") {
					t.Fatal("replay or idle drain resurrected a dropped create", s, m.posts)
				}
			})
		}
	}
}

func TestMirrorDropRetainsBoundFinalizationEffects(t *testing.T) {
	for _, spelling := range []string{"slice_dropped", "dropped"} {
		t.Run(spelling, func(t *testing.T) {
			m, o := newMirrorServer(t), mirrorOptions(t)
			create := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, create)
			s.initMirror(o)
			key := workFor(create).key()
			w := s.Slices[key]
			w.Finalize, w.State = true, "Doing"
			delete(s.Slices, key)
			s.Pending[key] = w
			storeMirrorState(t, o, s)
			drop := mirrorRecord(2, 1, spelling)
			s = runMirror(t, m, o, create, drop)
			if !s.completed(drop) || s.Slices[key].ID != w.ID || m.items[w.ID]["fields"].(map[string]any)["System.State"] != "Done" || m.posts != 1 || len(m.patches[12]) != 0 {
				t.Fatal("bound finalization was treated as an uncreated child", s, m.items[w.ID])
			}
		})
	}
}

// Retirement must retain Development-panel relations introduced by artifact intake.
func TestMirrorRetirementPreservesArtifactRelations(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	create := mirrorRecord(1, 1, "slice_created")
	s := runMirror(t, m, o, create)
	id := s.Slices[workFor(create).key()].ID
	artifact := map[string]any{
		"rel":        "ArtifactLink",
		"url":        "vstfs:///GitHub/PullRequest/example/42",
		"attributes": map[string]any{"name": "GitHub Pull Request"},
	}
	child := m.items[id]
	child["relations"] = append([]any{artifact}, child["relations"].([]any)...)
	beforeRelations, err := json.Marshal(child["relations"])
	if err != nil {
		t.Fatal(err)
	}
	items, err := m.az().WorkItems(t.Context(), o.Org, o.Project, []int{id})
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	if items[0].Parent != 12 || items[0].LinkedPRs != 1 || len(items[0].Relations) != 2 || items[0].Relations[1].Index != 1 {
		t.Fatal("artifact parsing lost hierarchy or relation positions", items[0])
	}
	s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	if len(s.Slices)+len(s.Pending)+len(s.Ambiguous) != 0 || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
	afterRelations, err := json.Marshal(child["relations"])
	if err != nil || string(beforeRelations) != string(afterRelations) {
		t.Fatal("retirement changed relations", string(afterRelations), err)
	}
	fields := child["fields"].(map[string]any)
	if fields["System.Tags"] != "metronome:slice-retired:laptop-a:I3.1:g1" || fields["System.State"] != "Done" {
		t.Fatal(fields)
	}
	if len(m.patches[12]) != 0 {
		t.Fatal("retirement wrote to parent", m.patches[12])
	}
}
