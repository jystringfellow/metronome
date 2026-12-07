package ado

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMirrorPermanentCreateFailuresNeverQueue(t *testing.T) {
	for _, status := range []int{400, 404} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.MaxChildrenPerItem = 1000
			m.hold = status
			var records []flow.Transition
			for i := 1; i <= 330; i++ {
				records = append(records, mirrorRecord(int64(i), i, "slice_created"))
			}
			s := runMirror(t, m, o, records...)
			if len(s.Pending)+len(s.Ambiguous) != 0 || s.Seq != 330 || m.posts != 330 || s.Failure != "" {
				t.Fatal(s, m.posts)
			}
			if len(s.MetronomeHealth.Issues) != 20 || s.MetronomeHealth.IssuesOverflow != 310 || s.MetronomeHealth.HasPending {
				t.Fatal(s.MetronomeHealth)
			}
			before := m.calls
			for i := 0; i < 3; i++ {
				o.RoundID = fmt.Sprint(i)
				s = runMirror(t, m, o)
			}
			if m.calls != before || !hasMirrorIssue(s, workFor(records[0]).key(), "create_failed") {
				t.Fatal(s, m.calls, before)
			}
			// Parent ownership still progresses despite permanent child failures.
			runMirror(t, m, o, mirrorRecord(331, 1, "claimed"))
			if m.items[12]["fields"].(map[string]any)["System.AssignedTo"] == nil {
				t.Fatal(m.items[12])
			}
		})
	}
}

func TestMirrorCreateMetadataPreflight(t *testing.T) {
	for _, mode := range []string{"valid", "system", "unknown", "required", "default", "malformed", "unavailable", "blank"} {
		t.Run(mode, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			reads := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitemtypes") && mode == "unknown" {
					return nil, newAZExit(1, 404)
				}
				if slices.Contains(args, "workitemtypefields") {
					reads++
					if !slices.Contains(args, "type=Task") || !slices.Contains(args, "$expand=all") || !slices.Contains(args, "project=acme") {
						t.Fatal(args)
					}
					switch mode {
					case "system":
						return []byte(`{"value":[{"referenceName":"System.NewServerField","alwaysRequired":true}]}`), nil
					case "required":
						return []byte(`{"value":[{"referenceName":"Custom.Required","alwaysRequired":true}]}`), nil
					case "default":
						return []byte(`{"value":[{"referenceName":"System.CreatedBy","alwaysRequired":true},{"referenceName":"Custom.Required","alwaysRequired":true,"defaultValue":"ready"}]}`), nil
					case "malformed":
						return []byte(`{"value":null}`), nil
					case "unavailable":
						return nil, errors.New("unavailable")
					}
				}
				return m.run(ctx, args...)
			}}
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			if mode == "blank" {
				a.SliceTitle = " "
				b.SliceTitle = ""
			}
			_, notes, err := publishRound(t, az, o, mirrorInput(a, b))
			if err != nil {
				t.Fatal(err)
			}
			s := mirrorState(t, o)
			switch mode {
			case "valid", "system", "default":
				if m.posts != 2 || reads != 1 || len(s.Slices) != 2 {
					t.Fatal(s, m.posts, reads)
				}
			case "unknown", "required", "blank":
				code := "create_config"
				if mode == "blank" {
					code = "create_failed"
				}
				if m.posts != 0 || len(s.Pending)+len(s.Ambiguous) != 0 || !strings.Contains(notes, code) {
					t.Fatal(s, notes, m.posts)
				}
			default:
				if m.posts != 0 || len(s.Pending) != 2 || !strings.Contains(notes, "preflight_failed") {
					t.Fatal(s, notes)
				}
			}
		})
	}
}

func TestMirrorHoldAndDrainOncePerRound(t *testing.T) {
	for _, status := range []int{403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			o.RoundID = "one"
			m.hold = status
			queries := 0
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "wiql") {
					queries++
				}
				return m.run(ctx, args...)
			}}
			a, b := mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 2, "slice_created")
			if _, _, err := publishRound(t, az, o, mirrorInput(a, b)); err != nil {
				t.Fatal(err)
			}
			if queries != 1 || m.posts != 1 {
				t.Fatal(queries, m.posts)
			}
			m.hold = 0
			c := mirrorRecord(3, 3, "slice_created")
			if _, _, err := publishRound(t, az, o, mirrorInput(c)); err != nil {
				t.Fatal(err)
			}
			if queries != 1 || m.posts != 1 || len(mirrorState(t, o).Pending) != 3 {
				t.Fatal(queries, m.posts)
			}
			o.RoundID = "two"
			if _, _, err := publishRound(t, az, o, ""); err != nil {
				t.Fatal(err)
			}
			if m.posts != 4 || len(mirrorState(t, o).Pending) != 0 {
				t.Fatal(m.posts)
			}
			before := m.calls
			runMirror(t, m, o)
			if m.calls != before {
				t.Fatal("drain repeated", before, m.calls)
			}
		})
	}
}

func TestMirrorDeletedBoundChildIsTerminal(t *testing.T) {
	for _, event := range []string{"slice_updated", "slice_superseded", "drain"} {
		t.Run(event, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			a := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, a)
			w := s.Slices[workFor(a).key()]
			delete(m.items, w.ID)
			if event == "drain" {
				w.Title = "Changed"
				s.initMirror(o)
				s.Pending[w.key()] = w
				storeMirrorState(t, o, s)
				s = runMirror(t, m, o)
			} else {
				s = runMirror(t, m, o, mirrorRecord(2, 1, event))
			}
			if len(s.Pending)+len(s.Ambiguous)+len(s.Slices) != 0 || !hasMirrorIssue(s, w.key(), "child_missing") {
				t.Fatal(s)
			}
			calls := m.calls
			runMirror(t, m, o)
			if m.calls != calls {
				t.Fatal("idle retry")
			}
		})
	}
}

func TestMirrorCompletionFinishesCoalescedChildEffects(t *testing.T) {
	for _, terminal := range []string{"done", "dropped"} {
		for _, failFinal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", terminal, failFinal), func(t *testing.T) {
				m := newMirrorServer(t)
				o := mirrorOptions(t)
				o.TypeMapping["Task"]["done"] = "Done"
				a := mirrorRecord(1, 1, "slice_created")
				s := runMirror(t, m, o, a)
				id := s.Slices[workFor(a).key()].ID
				m.failChildPatch = true
				title := mirrorRecord(2, 1, "slice_updated")
				title.SliceTitle = "Final title"
				pr := mirrorRecord(3, 1, "pr_open")
				pr.PR = &flow.TransitionPR{Repo: "acme/app", Number: 42}
				real := m.az()
				az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
					if slices.Contains(args, "workitems") && slices.Contains(args, "PATCH") && slices.Contains(args, "id=101") {
						file := args[slices.Index(args, "--in-file")+1]
						data, _ := os.ReadFile(file)
						if strings.Contains(string(data), `"Done"`) {
							if failFinal {
								return nil, newAZExit(1, 400)
							}
							m.failChildPatch = false
						}
					}
					return real.Run(ctx, args...)
				}}
				finish := flow.Transition{Seq: 4, ItemID: a.ItemID, Ref: a.Ref, Transition: terminal}
				if _, _, err := publishRound(t, az, o, mirrorInput(title, pr, finish)); err != nil {
					t.Fatal(err)
				}
				s = mirrorState(t, o)
				assertMirrorItemPruned(t, s, a.Ref)
				if failFinal {
					calls := m.calls
					m.failChildPatch = false
					runMirror(t, m, o)
					fields := m.items[id]["fields"].(map[string]any)
					if m.calls != calls || fields["System.State"] != "New" || fields["System.Title"] != a.SliceTitle || len(m.items[id]["relations"].([]any)) != 1 {
						t.Fatal("failed final effects retried after terminal cleanup", s, m.items[id])
					}
					return
				}
				fields := m.items[id]["fields"].(map[string]any)
				if fields["System.State"] != "Done" || fields["System.Title"] != "Final title" || len(m.items[id]["relations"].([]any)) != 2 || len(s.Slices)+len(s.Pending) != 0 {
					t.Fatal(s, m.items[id])
				}
				if fields["System.Tags"] != "metronome:slice:laptop-a:I3.1:g1" {
					t.Fatal(fields)
				}
			})
		}
	}
}

func TestMirrorExactMarkersUnicodeBoardAndIntake(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.BoardURL = "https://example.com/board/"
	a := mirrorRecord(1, 1, "slice_created")
	a.SliceTitle = strings.Repeat("😀", 256)
	s := runMirror(t, m, o, a)
	id := s.Slices[workFor(a).key()].ID
	fields := m.items[id]["fields"].(map[string]any)
	if fields["System.Tags"] != "metronome:slice:laptop-a:I3.1:g1" || fields["System.Title"] != strings.Repeat("😀", 127) || !utf8.ValidString(fields["System.Title"].(string)) {
		t.Fatal(fields)
	}
	data, _ := json.Marshal(m.items[id])
	var raw rawWorkItem
	_ = json.Unmarshal(data, &raw)
	child, err := raw.workItem()
	if err != nil {
		t.Fatal(err)
	}
	if child.Parent != 12 || !slices.Contains(child.Links, "https://example.com/board/items/I3") {
		t.Fatal(child)
	}
	activeBacklog, err := Backlog([]WorkItem{child}, "pat", []string{"New"}, "", "")
	if err != nil || len(activeBacklog.Items) != 0 || !slices.Equal(activeBacklog.Ignored, []string{fmt.Sprintf("AB#%d", id)}) {
		t.Fatal(activeBacklog, err)
	}
	other := mirrorOptions(t)
	other.Instance = "laptop-b"
	runMirror(t, m, other, a)
	if m.posts != 2 || m.items[102]["fields"].(map[string]any)["System.Tags"] != "metronome:slice:laptop-b:I3.1:g1" {
		t.Fatal(m.items)
	}
	runMirror(t, m, o, mirrorRecord(2, 1, "slice_superseded"))
	fields = m.items[id]["fields"].(map[string]any)
	if fields["System.State"] != "Done" || fields["System.Tags"] != "metronome:slice-retired:laptop-a:I3.1:g1" {
		t.Fatal(fields)
	}
	var children []WorkItem
	for _, id := range []int{101, 102} {
		data, _ := json.Marshal(m.items[id])
		_ = json.Unmarshal(data, &raw)
		child, err = raw.workItem()
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
	}
	backlog, err := Backlog(children, "pat", []string{"New", "Done"}, "", "")
	if err != nil || len(backlog.Items) != 0 || len(backlog.Ignored) != 2 {
		t.Fatal(backlog, err)
	}
}

func TestMirrorOverflowCleanupWithOtherRefRetained(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	other := mirrorRecord(1, 1, "slice_created")
	other.Ref = "AB#13"
	runMirror(t, m, o, other)
	var records []flow.Transition
	for i := 1; i <= 330; i++ {
		records = append(records, mirrorRecord(int64(i+1), i, "pr_open"))
	}
	s := runMirror(t, m, o, records...)
	if s.MetronomeHealth.IssuesOverflow != 310 {
		t.Fatal(s.MetronomeHealth)
	}
	// A repaired explicit transition removes its omitted diagnostic.
	create := mirrorRecord(332, 45, "slice_created")
	s = runMirror(t, m, o, create)
	if s.MetronomeHealth.IssuesOverflow != 309 {
		t.Fatal(s.MetronomeHealth)
	}
	before := m.calls
	o.AdoptedAway = map[string]int64{"AB#12": 100}
	s = runMirror(t, m, o)
	if m.calls != before || s.MetronomeHealth.IssuesOverflow != 0 || len(s.Slices) != 1 {
		t.Fatal(s, m.calls, before)
	}
}

func TestMirrorPendingNaturalOrderAndSequence(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	for _, n := range []int{10, 2, 20} {
		w := workFor(mirrorRecord(1, n, "slice_created"))
		w.Created = 10
		w.Title = fmt.Sprint(n)
		if n == 20 {
			w.Created = 1
		}
		s.Pending[w.key()] = w
	}
	storeMirrorState(t, o, s)
	runMirror(t, m, o)
	for i, title := range []string{"20", "2", "10"} {
		if m.items[101+i]["fields"].(map[string]any)["System.Title"] != title {
			t.Fatal(m.items)
		}
	}
}
func TestMirrorChildrenWithoutTypedMapHaveNoState(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	o.TypeMapping = nil
	s := runMirror(t, m, o, mirrorRecord(1, 1, "slice_created"), mirrorRecord(2, 1, "claimed"))
	id := s.Slices[workFor(mirrorRecord(1, 1, "slice_created")).key()].ID
	if m.items[id]["fields"].(map[string]any)["System.State"] != "New" || m.items[12]["fields"].(map[string]any)["System.State"] != "Committed" {
		t.Fatal(m.items)
	}
	for _, ops := range m.patches[id] {
		for _, op := range ops {
			if op.Path == "/fields/System.State" {
				t.Fatal(ops)
			}
		}
	}
}

func TestMirrorIncompleteChildReadsStayRetryable(t *testing.T) {
	for _, response := range []string{"malformed", "incomplete", "partial identity", "forbidden", "canceled"} {
		t.Run(response, func(t *testing.T) {
			m := newMirrorServer(t)
			o := mirrorOptions(t)
			a := mirrorRecord(1, 1, "slice_created")
			s := runMirror(t, m, o, a)
			az := AZ{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if slices.Contains(args, "workitems") && slices.Contains(args, "GET") {
					switch response {
					case "malformed":
						return []byte("{"), nil
					case "incomplete":
						return []byte(`{"id":101,"fields":{}}`), nil
					case "partial identity":
						return []byte(`{"id":101,"rev":1,"fields":{"System.State":"New"}}`), nil
					case "forbidden":
						return nil, newAZExit(1, 403)
					default:
						return nil, context.Canceled
					}
				}
				return m.run(ctx, args...)
			}}
			_, _, err := publishRound(t, az, o, mirrorInput(mirrorRecord(2, 1, "slice_updated")))
			if err != nil {
				t.Fatal(err)
			}
			s = mirrorState(t, o)
			if len(s.Pending) != 1 || len(s.Slices) != 1 || hasMirrorIssue(s, workFor(a).key(), "child_missing") {
				t.Fatal(s)
			}
			s = runMirror(t, m, o)
			if len(s.Pending) != 0 || hasMirrorIssue(s, workFor(a).key(), "child_update_failed") {
				t.Fatal(s)
			}
		})
	}
}

func TestMirrorRepairedDuplicateBindsOnExplicitTransition(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	a := mirrorRecord(1, 1, "slice_created")
	runMirror(t, m, o, a)
	data, _ := json.Marshal(m.items[101])
	var duplicate map[string]any
	_ = json.Unmarshal(data, &duplicate)
	duplicate["id"] = 102
	m.items[102] = duplicate
	if err := os.WriteFile(o.StateFile, []byte(`{"items":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := runMirror(t, m, o, a)
	if !hasMirrorIssue(s, workFor(a).key(), "ambiguous_marker") || len(s.Pending) != 0 {
		t.Fatal(s)
	}
	delete(m.items, 102)
	s = runMirror(t, m, o, mirrorRecord(2, 1, "slice_updated"))
	if len(s.Slices) != 1 || hasMirrorIssue(s, workFor(a).key(), "ambiguous_marker") || m.posts != 1 {
		t.Fatal(s, m.posts)
	}
}
func TestMirrorCreateHoldPersistsOnTerminalCreateRejection(t *testing.T) {
	m := newMirrorServer(t)
	o := mirrorOptions(t)
	a := mirrorRecord(1, 1, "slice_created")
	m.hold = 403
	held := runMirror(t, m, o, a)
	if !hasMirrorIssue(held, workFor(a).key(), "create_forbidden") {
		t.Fatal(held)
	}
	m.hold = 400
	s := runMirror(t, m, o)
	if len(s.Pending)+len(s.Ambiguous) != 0 || !hasMirrorIssue(s, workFor(a).key(), "create_failed") || !hasMirrorIssue(s, workFor(a).key(), "create_forbidden") {
		t.Fatal(s)
	}
	before := m.calls
	runMirror(t, m, o)
	if m.calls != before {
		t.Fatal("terminal rejection retried")
	}
}

func TestMirrorTitleUTF16Boundaries(t *testing.T) {
	for _, pattern := range []string{"a", "界", "😀", "a界😀"} {
		for _, length := range []int{0, 127, 128, 254, 255, 256, 300} {
			t.Run(fmt.Sprintf("%s/%d", pattern, length), func(t *testing.T) {
				runes := []rune(strings.Repeat(pattern, 300))[:length]
				title := string(runes)
				want := runeTitleExpectation(title)
				if got := childTitle(title); got != want || !utf8.ValidString(got) {
					t.Fatalf("childTitle: got %q, want %q", got, want)
				}
				if length == 0 {
					return // Blank titles are rejected separately by create preflight.
				}
				for _, deferred := range []bool{false, true} {
					m := newMirrorServer(t)
					o := mirrorOptions(t)
					create := mirrorRecord(1, 1, "slice_created")
					create.SliceTitle = title
					if deferred {
						m.hold = 429
					}
					s := runMirror(t, m, o, create)
					if !deferred {
						id := s.Slices[workFor(create).key()].ID
						if got := m.items[id]["fields"].(map[string]any)["System.Title"]; got != want {
							t.Fatalf("created title: got %q, want %q", got, want)
						}
					}
					update := mirrorRecord(2, 1, "slice_updated")
					update.SliceTitle = "😀" + title
					wantUpdate := runeTitleExpectation(update.SliceTitle)
					s = runMirror(t, m, o, update)
					if deferred {
						if got := s.Pending[workFor(create).key()].Title; got != wantUpdate {
							t.Fatalf("pending title: got %q, want %q", got, wantUpdate)
						}
						m.hold = 0
						s = runMirror(t, m, o)
					}
					id := s.Slices[workFor(create).key()].ID
					got := m.items[id]["fields"].(map[string]any)["System.Title"].(string)
					wantPosts := 1
					if deferred {
						wantPosts = 3 // Two rejected attempts, then the successful create.
					}
					if got != wantUpdate || !utf8.ValidString(got) || m.posts != wantPosts {
						t.Fatalf("updated title: got %q, want %q; posts=%d", got, wantUpdate, m.posts)
					}
				}
			})
		}
	}
}

func runeTitleExpectation(title string) string {
	units := utf16.Encode([]rune(title))
	if len(units) > 255 {
		units = units[:255]
		if units[len(units)-1] >= 0xd800 && units[len(units)-1] <= 0xdbff {
			units = units[:254]
		}
	}
	return string(utf16.Decode(units))
}
