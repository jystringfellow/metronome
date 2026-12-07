package flow_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestArchiveCyclesRefOwnershipAndHistory(t *testing.T) {
	for _, intake := range []bool{false, true} {
		for _, sameStream := range []bool{false, true} {
			t.Run(fmt.Sprintf("intake=%t/same=%t", intake, sameStream), func(t *testing.T) {
				h := newHarness(t, nil)
				h.workstream("old", flow.PartialLimits{})
				h.workstream("new", flow.PartialLimits{})
				h.backlogIn("old", "done", "drop", "shelved")
				h.approvedItemAt("I1", 1, 2)
				h.claimIn("old")
				h.toReview("I1.1")
				h.ok(h.eng.PRApproved(ctx(), "github", "", "I1.1", "sha-I1.1", "rev"))
				h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "rev"))
				release := h.claimRelease("releaser", "I1")
				h.ok(h.eng.ReportRelease(ctx(), "releaser", "", release.RunID, released))
				h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
				releaseBefore := h.releaseHistory()
				h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "old", []flow.BacklogItem{{Ref: "done", Title: "done", Owner: "pat"}, {Ref: "drop", Title: "drop", Owner: "pat"}}))
				original := h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "archive", "old"))
				if !slices.Equal(original.DroppedItems, []string{"I2", "I3"}) {
					t.Fatal(original)
				}
				beforeItems := []flow.Item{h.item("I1"), h.item("I2"), h.item("I3")}
				var beforeSlices, beforeRuns []byte
				h.eng.View(func(s *flow.State) { beforeSlices, _ = json.Marshal(s.Slices); beforeRuns, _ = json.Marshal(s.Runs) })
				events := h.eng.EventsAfter(0, 1000)
				target := "new"
				if sameStream {
					target = "old"
					h.ok(h.eng.UnarchiveWorkstream(ctx(), "operator", "unarchive", "old"))
				}
				items := []flow.BacklogItem{{Ref: "done", Title: "Changed done", Owner: "sam"}, {Ref: "drop", Title: "Changed drop", Owner: "sam"}}
				if intake {
					h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", target, items))
				} else {
					h.ok(h.eng.SyncBacklog(ctx(), "pat", "", target, items))
				}
				if h.item("I4").Ref != "done" || h.item("I5").Ref != "drop" {
					t.Fatal("refs were not imported as new identities")
				}
				h.eng = h.reload()
				if !reflect.DeepEqual(releaseBefore, h.releaseHistory()) {
					t.Fatal("release history changed")
				}
				if got := []flow.Item{h.item("I1"), h.item("I2"), h.item("I3")}; !reflect.DeepEqual(beforeItems, got) {
					t.Fatalf("historical items changed: %+v", got)
				}
				h.eng.View(func(s *flow.State) {
					afterSlices, _ := json.Marshal(s.Slices)
					afterRuns, _ := json.Marshal(s.Runs)
					if string(beforeSlices) != string(afterSlices) || string(beforeRuns) != string(afterRuns) {
						t.Fatal("slice/run history changed")
					}
				})
				if got := h.eng.EventsAfter(0, 1000); !reflect.DeepEqual(events, got[:len(events)]) {
					t.Fatal("old events changed")
				}
				retry := h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "archive", "old"))
				if !retry.Duplicate || !slices.Equal(retry.DroppedItems, original.DroppedItems) {
					t.Fatal(retry)
				}
				if !sameStream {
					h.ok(h.eng.UnarchiveWorkstream(ctx(), "operator", "", "old"))
					h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "old"))
					before := h.eng.LastSeq()
					h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "new", items))
					if h.eng.LastSeq() != before {
						t.Fatal("rearchive deleted another stream's ref ownership")
					}
				}
			})
		}
	}
}

func TestArchiveBlockers(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		setup        func(*harness)
	}{
		{"plan", "open work", func(h *harness) { h.ok(h.eng.StartPlan(ctx(), "pat", "", "old", "I1")) }},
		{"execute", "open work", func(h *harness) { h.approvedItemAt("I1", 1, 0) }},
		{"review", "open work", func(h *harness) { h.approvedItemAt("I1", 1, 0); h.claimIn("old"); h.toReview("I1.1") }},
		{"awaiting-release", "open work", func(h *harness) {
			h.ok(h.eng.SetWorkstreamLimits(ctx(), "pat", "", "old", flow.PartialLimits{Release: intp(0)}))
			h.approvedItemAt("I1", 1, 2)
			h.claimIn("old")
			h.toReview("I1.1")
			h.ok(h.eng.PRApproved(ctx(), "github", "", "I1.1", "sha-I1.1", "rev"))
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "rev"))
		}},
		{"releasing", "open work", func(h *harness) {
			h.approvedItemAt("I1", 1, 2)
			h.claimIn("old")
			h.toReview("I1.1")
			h.ok(h.eng.PRApproved(ctx(), "github", "", "I1.1", "sha-I1.1", "rev"))
			h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "rev"))
		}},
		{"ask", "open ask", func(h *harness) { proposalFlag(h, proposalItem, flow.AskDecide, "pat") }},
		{"proposal", "pending proposal", func(h *harness) { f := proposalFlag(h, proposalItem, flow.AskDecide, "pat"); proposeAnswer(h, "", f) }},
		{"source", "stored sources", func(h *harness) {
			h.ok(h.eng.AddSource(ctx(), "pat", "", "old", flow.SourceSpec{Name: "source", Command: "source", Every: "1m"}))
		}},
		{"dispatcher", "stored dispatchers", func(h *harness) {
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner = "worker", "worker", "runner"
			h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "old", spec))
			h.ok(h.eng.PauseDispatcher(ctx(), "pat", "", "old", "worker"))
		}},
		{"declaration", "instance-file declaration", func(h *harness) { h.cfg.DeclaredWorkstreams = map[string]bool{"old": true}; h.eng = h.reload() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{} })
			h.workstream("old", flow.PartialLimits{})
			h.backlogIn("old", "ref")
			test.setup(h)
			before := h.eng.LastSeq()
			_, err := h.eng.ArchiveWorkstream(ctx(), "operator", "", "old")
			wantCode(t, err, flow.CodeConflict)
			if !strings.Contains(err.Error(), test.reason) {
				t.Fatal(err)
			}
			if test.name == "proposal" && !strings.Contains(err.Error(), "open ask") {
				t.Fatal(err)
			}
			if before != h.eng.LastSeq() {
				t.Fatal("refusal wrote events")
			}
		})
	}
	h := newHarness(t, nil)
	_, err := h.eng.ArchiveWorkstream(ctx(), "operator", "", flow.DefaultWorkstream)
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ArchiveWorkstream(ctx(), "operator", "", "missing")
	wantCode(t, err, flow.CodeNotFound)
}

func TestArchiveAuthorizationRetriesAndClosure(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Operators = append(c.Operators, "second") })
	h.workstream("old", flow.PartialLimits{})
	h.backlogIn("old", "ref")
	for _, archive := range []bool{true, false} {
		op := h.eng.ArchiveWorkstream
		if !archive {
			op = h.eng.UnarchiveWorkstream
		}
		_, err := op(ctx(), "pat", "", "old")
		wantCode(t, err, flow.CodeForbidden)
		_, err = op(flow.WithRunGrant(ctx(), flow.RunGrant{}), "operator", "", "old")
		wantCode(t, err, flow.CodeForbidden)
	}
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "key", "old"))
	_, err := h.eng.ArchiveWorkstream(ctx(), "operator", "", "old")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.ArchiveWorkstream(ctx(), "pat", "key", "old")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.ArchiveWorkstream(ctx(), "second", "key", "old")
	wantCode(t, err, flow.CodeConflict)
	_, err = h.eng.UnarchiveWorkstream(ctx(), "operator", "key", "old")
	wantCode(t, err, flow.CodeConflict)
	for name, op := range map[string]func() (flow.Result, error){
		"create": func() (flow.Result, error) {
			return h.eng.CreateWorkstream(ctx(), "pat", "", "old", flow.PartialLimits{})
		},
		"sync":   func() (flow.Result, error) { return h.eng.SyncBacklog(ctx(), "pat", "", "old", nil) },
		"intake": func() (flow.Result, error) { return h.eng.IntakeSource(ctx(), "pat", "", "old", "missing", nil) },
		"adopt": func() (flow.Result, error) {
			a := adoption()
			a.Workstream = "old"
			return h.eng.AdoptPR(ctx(), "github", "", a)
		},
		"source": func() (flow.Result, error) { return h.eng.AddSource(ctx(), "pat", "", "old", flow.SourceSpec{}) },
		"dispatcher": func() (flow.Result, error) {
			return h.eng.AddDispatcher(ctx(), "pat", "", "old", flow.DispatcherSpec{})
		},
		"owner": func() (flow.Result, error) { return h.eng.AddOwner(ctx(), "pat", "", "old", "sam") },
		"seed": func() (flow.Result, error) {
			return h.eng.SeedOwners(ctx(), "pat", map[string][]string{"old": {"sam"}})
		},
		"member": func() (flow.Result, error) { return h.eng.AddMember(ctx(), "pat", "", "old", "sam") },
		"groups": func() (flow.Result, error) {
			return h.eng.SetWorkstreamGroups(ctx(), "pat", "", "old", []string{"team"})
		},
		"settings": func() (flow.Result, error) {
			return h.eng.SetWorkstreamLimits(ctx(), "pat", "", "old", flow.PartialLimits{Ready: intp(1)})
		},
		"ask": func() (flow.Result, error) {
			return h.eng.RaiseFlag(ctx(), "pat", "", proposalItem, flow.AskDecide, "Question?", "pat")
		},
		"unassign": func() (flow.Result, error) { return h.eng.Unassign(ctx(), "pat", "", "I1") },
		"rule": func() (flow.Result, error) {
			return h.eng.AddRule(proposalAuth("pat"), "pat", "", "old", flow.RuleSpec{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := h.eng.LastSeq()
			_, err := op()
			wantCode(t, err, flow.CodeConflict)
			if before != h.eng.LastSeq() {
				t.Fatal("archived write appended events")
			}
		})
	}
	if h.eng.BoardActor("pat") {
		t.Fatal("archive still confers board eligibility")
	}
	h.ok(h.eng.UnarchiveWorkstream(ctx(), "operator", "unarchive", "old"))
	_, err = h.eng.UnarchiveWorkstream(ctx(), "operator", "", "old")
	wantCode(t, err, flow.CodeConflict)
	if !h.ok(h.eng.UnarchiveWorkstream(ctx(), "operator", "unarchive", "old")).Duplicate {
		t.Fatal("unarchive retry")
	}
	if !h.eng.BoardActor("pat") {
		t.Fatal("unarchive did not restore eligibility")
	}
	h.ok(h.eng.SyncBacklog(ctx(), "pat", "", "old", []flow.BacklogItem{{Ref: "ref", Title: "new", Owner: "pat"}}))
	if h.item("I1").Status != flow.ItemDropped || h.item("I2").Status != flow.ItemReady {
		t.Fatal("unarchive restored old item")
	}
}

func TestArchiveSQLiteReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	for i := 0; i < 3; i++ {
		db, err := store.OpenSQLite(ctx(), path)
		if err != nil {
			t.Fatal(err)
		}
		e, err := flow.NewEngine(ctx(), cfg, db, nil)
		if err != nil {
			t.Fatal(err)
		}
		switch i {
		case 0:
			if _, err = e.CreateWorkstream(ctx(), "operator", "", "example", flow.PartialLimits{}); err != nil {
				t.Fatal(err)
			}
			if _, err = e.ArchiveWorkstream(ctx(), "operator", "archive", "example"); err != nil {
				t.Fatal(err)
			}
		case 1:
			e.View(func(s *flow.State) {
				if !s.Workstreams["example"].Archived || s.Workstreams["example"].ArchivedAt.IsZero() {
					t.Fatal("archive lost")
				}
			})
			if _, err = e.UnarchiveWorkstream(ctx(), "operator", "", "example"); err != nil {
				t.Fatal(err)
			}
		case 2:
			e.View(func(s *flow.State) {
				if s.Workstreams["example"].Archived || !s.Workstreams["example"].ArchivedAt.IsZero() {
					t.Fatal("unarchive lost")
				}
			})
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArchivePublisherHandoff(t *testing.T) {
	policy, err := (instance.Config{Connectors: []instance.Connector{{Name: "issues", Kind: "github", Instance: "hosted", Repos: []string{"acme/app"}, Projects: []string{"acme/3"}}}}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *flow.Config) { c.Loops = policy })
	h.workstream("old", flow.PartialLimits{})
	h.ok(h.eng.AddSource(ctx(), "operator", "", "old", flow.SourceSpec{Name: "app", Command: "issues", Params: map[string]string{"repo": "acme/app", "project": "acme/3"}}))
	h.ok(h.eng.IntakeSource(ctx(), "operator", "", "old", "app", []flow.BacklogItem{{Ref: "ref", Title: "work", Owner: "pat"}}))
	h.backlogIn("old", "ready")
	h.approvedItemAt("I1", 1, 0)
	claim := h.claimIn("old")
	h.ok(h.eng.ReleaseRun(ctx(), "pat", "", claim.RunID))
	paired, err := h.eng.SourcePublisherBatch(ctx(), "old", "app", 1000)
	if err != nil || !slices.ContainsFunc(paired.Transitions, func(tr flow.Transition) bool { return tr.Transition == flow.TransitionClaimReleased }) {
		t.Fatal("paired claim release missing", paired, err)
	}
	h.ok(h.eng.AdvanceSourcePublisher(ctx(), "publisher", "old", "app", 0, paired.Transitions[len(paired.Transitions)-1].Seq, nil))
	h.claimIn("old")
	h.toReview("I1.1")
	h.ok(h.eng.PRApproved(ctx(), "github", "", "I1.1", "sha-I1.1", "rev"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I1.1", "rev"))
	h.ok(h.eng.RemoveSource(ctx(), "operator", "", "old", "app"))
	before, err := h.eng.PublisherBatch("old", "publisher", 1000)
	if err != nil {
		t.Fatal(err)
	}
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "old"))
	after, err := h.eng.PublisherBatch("old", "publisher", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Transitions, after.Transitions) {
		t.Fatal("archive emitted publication transitions")
	}
	released := false
	for _, tr := range after.Transitions {
		if tr.Transition == "done" {
			released = true
		}
	}
	if !released {
		t.Fatal("missing terminal completion transition")
	}
	h.ok(h.eng.AdvancePublisher(ctx(), "publisher", "old", "publisher", 0, after.Transitions[len(after.Transitions)-1].Seq, nil))
	drained, err := h.eng.PublisherBatch("old", "publisher", 1000)
	if err != nil || len(drained.Transitions) != 0 {
		t.Fatal(drained, err)
	}
	h.backlogIn("default", "ref")
	if h.item("I3").Workstream != "default" {
		t.Fatal("ref reuse failed after handoff")
	}
}

func TestArchiveAdoptionAndLabels(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("old", flow.PartialLimits{})
	h.workstream("new", flow.PartialLimits{})
	h.backlogIn("old", "ACME/APP#12")
	h.ok(h.eng.SetAdoptLabel(ctx(), "pat", "", "old", "adopt"))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "old"))
	h.ok(h.eng.SetAdoptLabel(ctx(), "pat", "", "new", "ADOPT"))
	_, err := h.eng.UnarchiveWorkstream(ctx(), "operator", "", "old")
	wantCode(t, err, flow.CodeConflict)
	a := adoption()
	a.Workstream = "new"
	h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
	if h.item("I1").Status != flow.ItemDropped || h.item("I2").Ref != "acme/app#12" {
		t.Fatal("released ref not adopted")
	}
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I2.1", a.HeadSHA, true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I2.1"))
	h.ok(h.eng.PRApproved(ctx(), "github", "", "I2.1", a.HeadSHA, "rev"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", "rev"))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "new"))
	h.ok(h.eng.UnarchiveWorkstream(ctx(), "operator", "", "old"))
	a.Workstream = "old"
	retry := h.ok(h.eng.AdoptPR(ctx(), "github", "", a))
	if len(retry.Events) != 0 {
		t.Fatal("followed PR was adopted twice")
	}
	h.eng.View(func(s *flow.State) {
		if len(s.Slices) != 1 {
			t.Fatal("historical PR identity lost")
		}
	})
}

func TestArchivedUnassignAuthorizesBeforeConflict(t *testing.T) {
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	h.backlogIn("example", "ref")
	h.ok(h.eng.Assign(ctx(), "pat", "assignment", "I1", "runner"))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "example"))
	before := h.eng.LastSeq()
	for _, requestID := range []string{"", "assignment"} {
		_, err := h.eng.Unassign(ctx(), "outsider", requestID, "I1")
		wantCode(t, err, flow.CodeForbidden)
	}
	if h.eng.LastSeq() != before {
		t.Fatal("unauthorized unassign changed the log")
	}
}
