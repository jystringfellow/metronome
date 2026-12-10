package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

type contractStore interface {
	flow.Store
	store.BoardSessionStore
	Ping(context.Context) error
}

type storeFactory func(*testing.T) (contractStore, func() contractStore)

func TestContract(t *testing.T) {
	factories := map[string]storeFactory{
		"memory": func(t *testing.T) (contractStore, func() contractStore) {
			return store.NewMemory(), nil
		},
		"sqlite": func(t *testing.T) (contractStore, func() contractStore) {
			path := filepath.Join(t.TempDir(), "metronome.db")
			var current *store.SQLite
			open := func() contractStore {
				if current != nil {
					current.Close()
				}
				var err error
				current, err = store.OpenSQLite(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				return current
			}
			t.Cleanup(func() {
				if current != nil {
					current.Close()
				}
			})
			return open(), open
		},
		"postgres": func(t *testing.T) (contractStore, func() contractStore) {
			url := pgtest.URL(t)
			var current *store.Postgres
			open := func() contractStore {
				if current != nil {
					current.Close()
				}
				var err error
				current, err = store.OpenPostgres(t.Context(), url)
				if err != nil {
					t.Fatal(err)
				}
				return current
			}
			t.Cleanup(func() {
				if current != nil {
					current.Close()
				}
			})
			return open(), open
		},
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			t.Run("board-sessions", func(t *testing.T) { contractBoardSessions(t, factory) })
			t.Run("append", func(t *testing.T) { contractAppend(t, factory) })
			t.Run("replay", func(t *testing.T) { contractReplay(t, factory) })
			t.Run("repo-rename-replay", func(t *testing.T) { contractRepoRenameReplay(t, factory) })
			t.Run("collaborator-replay", func(t *testing.T) { contractCollaboratorReplay(t, factory) })
			t.Run("remote-submit-replay", func(t *testing.T) { contractRemoteSubmitReplay(t, factory) })
			t.Run("loop-replay", func(t *testing.T) { contractLoopReplay(t, factory) })
			t.Run("criteria-replay", func(t *testing.T) { contractCriteriaReplay(t, factory) })
			t.Run("rule-replay", func(t *testing.T) { contractRuleReplay(t, factory) })
		})
	}
}

func contractRuleReplay(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	auth := flow.WithAuth(ctx, "https://example.com", "person-subject")
	copier := flow.WithAuth(ctx, "https://example.com", "copier-subject")
	storage, reopen := factory(t)
	open := func() *flow.Engine {
		t.Helper()
		eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	eng := open()
	must(eng.CreateWorkstream(ctx, "pat", "", "team", flow.PartialLimits{}))
	must(eng.SyncBacklog(ctx, "pat", "", "team", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	added := must(eng.AddRule(auth, "pat", "add", "team", flow.RuleSpec{Trigger: flow.EvFlagRaised})).Events[0]
	must(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Example question", "pat"))
	must(eng.ShareRule(auth, "pat", "share", "team", "N1"))
	must(eng.CopyRule(copier, "sam", "copy", "team", "N1"))
	must(eng.ShareRule(copier, "sam", "share-copy", "team", "N2"))
	must(eng.TickRequest(auth, "tick"))
	if reopen != nil {
		storage = reopen()
	}
	eng = open()
	if _, err := eng.UnshareRule(auth, "pat", "tick", "team", "N1"); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatalf("tick key not fenced after replay: %v", err)
	}
	shared, err := eng.Rules("team", "sam", true)
	want := flow.RuleProvenance{RuleID: "N1", Owner: "pat", Seq: added.Seq}
	if err != nil || len(shared) != 2 || shared[0].ID != "N1" || !shared[0].Shared || shared[0].CopyCount != 1 ||
		shared[1].ID != "N2" || !shared[1].Shared || shared[1].CopiedFrom == nil || *shared[1].CopiedFrom != want {
		t.Fatal(shared, err)
	}
	batch, err := eng.RuleBatch("team", nil, 100)
	if err != nil || len(batch) != 1 || batch[0].Person != "pat" || batch[0].FlagID == "" {
		t.Fatal(batch, err)
	}
	must(eng.UnshareRule(auth, "pat", "unshare", "team", "N1"))
	must(eng.RemoveRule(auth, "pat", "remove", "team", "N1"))
	if reopen != nil {
		storage = reopen()
	}
	replayed := open()
	remaining, err := replayed.Rules("team", "sam", true)
	if err != nil || !reflect.DeepEqual(remaining, shared[1:]) {
		t.Fatal(remaining, err)
	}
	eng.View(func(left *flow.State) {
		replayed.View(func(right *flow.State) {
			if !reflect.DeepEqual(left, right) {
				t.Fatal("replayed rule state differs")
			}
		})
	})
	result, err := replayed.RecordRuleMatchesNotified(ctx, "instance", "team", []flow.RuleMatchRecord{{Match: batch[0].Match, Person: "pat"}})
	if err != nil || result.Recorded != 1 || result.Skipped != 0 {
		t.Fatal(result, err)
	}
}

type loopPolicy struct{}

func (loopPolicy) ResolveSkill(name string, _ bool) (flow.SkillPin, error) {
	return flow.SkillPin{Name: name, Repo: "acme/skills", Commit: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("b", 64)}, nil
}

func (loopPolicy) ValidateLoop(_, _, _, _ string, _ map[string]string) error { return nil }

func (loopPolicy) SourceTarget(_, _, command string, params map[string]string) (string, string, error) {
	if command == "rename-pair" {
		target := "github " + params["repo"] + " instance=hosted"
		return target, target + " project=acme/3", nil
	}
	if command == "pair" {
		target := "github acme/" + params["project"] + " instance=hosted"
		return target, target + " project=acme/3", nil
	}
	return "", "", nil
}

func contractLoopReplay(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	s, reopen := factory(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	legacy := []flow.Event{
		{ID: "legacy-create", Type: flow.EvWorkstreamCreated, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","limits":{"ready":10,"plan":3,"execute":5,"review":8,"release":2}}`)},
		{ID: "legacy-item", Type: flow.EvItemAdded, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","item_id":"I1","ref":"LEGACY-1","title":"Legacy","owner":"legacy","rank":1}`)},
		{ID: "legacy-publisher", Type: flow.EvPublisherAdvanced, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","publisher":"paired","seq":2,"state":{"legacy":true}}`)},
		{ID: "legacy-source", Type: flow.EvSourceSet, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","name":"alpha","command":"backlog","params":{"project":"team"},"every":"5m"}`)},
		{ID: "legacy-paired-source", Type: flow.EvSourceSet, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","name":"legacy-pair","command":"pair","every":"5m","target":"github acme/legacy instance=hosted project=acme/3","paired":true}`)},
		{ID: "legacy-paired-cursor", Type: flow.EvPublisherAdvanced, At: now, Actor: "legacy", Data: json.RawMessage(`{"workstream":"team","publisher":"legacy-pair","source_target":"github acme/legacy instance=hosted project=acme/3","seq":5,"state":{"paired":true}}`)},
	}
	if _, err := s.Append(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	cfg := flow.DefaultConfig()
	cfg.Loops = loopPolicy{}
	cfg.Skills = loopPolicy{}
	open := func() *flow.Engine {
		t.Helper()
		e, err := flow.NewEngine(ctx, cfg, s, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	e.View(func(st *flow.State) {
		if st.Items["I1"].Source != "" || len(st.Workstreams["team"].Owners) != 0 || st.Workstreams["team"].OwnersSeeded {
			t.Fatal("legacy log acquired source or owner information")
		}
	})
	check := func(res flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	check(e.CreateWorkstream(ctx, "creator", "", "example", flow.PartialLimits{}))
	check(e.SeedOwners(ctx, "operator", map[string][]string{"team": {"legacy"}, "default": {"owner"}}))
	check(e.AddOwner(ctx, "owner", "", "default", "alternate"))
	check(e.RemoveOwner(ctx, "alternate", "", "default", "owner"))
	src := flow.SourceSpec{Name: "alpha", Command: "backlog", Params: map[string]string{"project": "team"}}
	check(e.IntakeSource(ctx, "legacy", "", "team", "alpha", []flow.BacklogItem{{Ref: "STORED-1", Title: "Stored", Owner: "legacy"}}))
	every := "1m"
	sourceRevision := check(e.SetSource(ctx, "legacy", "", "team", "alpha", flow.SourcePatch{Every: &every})).Events[0].Seq
	src.Name = "removed-source"
	check(e.AddSource(ctx, "legacy", "", "team", src))
	check(e.RemoveSource(ctx, "legacy", "", "team", src.Name))
	dispatch := flow.DefaultDispatcherSpec()
	dispatch.Name, dispatch.Command, dispatch.Runner = "beta", "worker", "example"
	check(e.AddDispatcher(ctx, "legacy", "", "team", dispatch))
	runner := "replacement"
	dispatchRevision := check(e.SetDispatcher(ctx, "legacy", "", "team", "beta", flow.DispatcherPatch{Runner: &runner})).Events[0].Seq
	dispatch.Name = "removed-dispatch"
	check(e.AddDispatcher(ctx, "legacy", "", "team", dispatch))
	check(e.RemoveDispatcher(ctx, "legacy", "", "team", dispatch.Name))
	pair := flow.SourceSpec{Name: "paired", Command: "pair", Params: map[string]string{"project": "app"}}
	check(e.AddSource(ctx, "legacy", "", "team", pair))
	intake := func(ref string) int64 {
		return check(e.IntakeSource(ctx, "legacy", "", "team", pair.Name, []flow.BacklogItem{{Ref: ref, Title: ref, Owner: "legacy"}})).Events[0].Seq
	}
	oldSeq := intake("APP-1")
	check(e.AdvanceSourcePublisher(ctx, "legacy", "team", pair.Name, 0, oldSeq, json.RawMessage(`{"old":true}`)))
	pair.Params = map[string]string{"project": "lib"}
	check(e.SetSource(ctx, "legacy", "", "team", pair.Name, flow.SourcePatch{Params: &pair.Params}))
	newSeq := intake("LIB-1")
	check(e.AdvanceSourcePublisher(ctx, "legacy", "team", pair.Name, 0, newSeq, json.RawMessage(`{"new":true}`)))
	check(e.RemoveSource(ctx, "legacy", "", "team", pair.Name))
	pair.Params = map[string]string{"project": "example"}
	pairRevision := check(e.AddSource(ctx, "legacy", "", "team", pair)).Events[0].Seq
	intake("EXAMPLE-1")
	check(e.StartPlan(ctx, "legacy", "", "team", "I5"))
	check(e.ProposePlan(ctx, "planner", "", "I5", []flow.SliceSpec{{Title: "Example", Repo: "acme/example"}}, ""))
	check(e.ApprovePlan(ctx, "legacy", "", "I5", nil))
	claim, ok := flow.ClaimFrom(check(e.Claim(ctx, "legacy", "", "team", "team", "I5.1")))
	if !ok {
		t.Fatal("claim did not emit a run")
	}
	dropSeq := check(e.ReleaseRun(ctx, "legacy", "", claim.RunID)).Events[0].Seq
	tune := check(e.SetDispatcher(ctx, "legacy", "tune", "team", "beta", flow.DispatcherPatch{Concurrency: new(2)}))
	if tune.Events[0].Type != flow.EvDispatcherTuned {
		t.Fatal(tune)
	}
	remote := dispatch
	remote.Name, remote.Remote = "drain", true
	added := check(e.AddDispatcher(ctx, "legacy", "", "team", remote))
	ref := flow.DispatcherRef{Workstream: "team", Name: "drain", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx, ref)
	held, _ := flow.ClaimFrom(check(e.Claim(hosted, "legacy", "", "team", "team", "I5.1")))
	check(e.RecordRemoteTask(hosted, "legacy", "", held.RunID, "T1", []string{"status"}))
	check(e.SetDispatcher(ctx, "legacy", "pending", "team", "drain", flow.DispatcherPatch{Runner: new("replacement"), Skill: new("review")}))
	check(e.SetDispatcher(ctx, "legacy", "template", "team", "drain", flow.DispatcherPatch{LinkTemplate: new("https://example.com/{task}")}))
	if reopen != nil {
		s = reopen()
		e = open()
	}
	e.View(func(st *flow.State) {
		d := st.Workstreams["team"].Dispatchers["drain"]
		if d.Pending == nil || d.Pending.Spec.Runner != "replacement" || d.Pending.SkillPin.Name != "review" || d.SkillPin.Name != "" || d.Pending.Spec.LinkTemplate != "https://example.com/{task}" || d.LinkTemplate != d.Pending.Spec.LinkTemplate || d.Revision != ref.Revision || st.Runs[held.RunID].Closed {
			t.Fatalf("pending metadata did not replay: %+v", d)
		}
	})
	dropSeq = check(e.ReleaseRun(hosted, "legacy", "", held.RunID)).Events[0].Seq
	e.View(func(st *flow.State) {
		if d := st.Workstreams["team"].Dispatchers["drain"]; d.Pending != nil || d.SkillPin.Name != "review" || d.LinkTemplate != "https://example.com/{task}" {
			t.Fatal("pending did not promote with its template")
		}
		found := false
		for _, flag := range st.Flags {
			if flag.UnconfirmedRemote != nil && flag.UnconfirmedRemote.RunID == held.RunID {
				found = true
			}
		}
		if !found {
			t.Fatal("missing durable remote verification")
		}
	})
	check(e.RemoveDispatcher(ctx, "legacy", "", "team", "drain"))
	before, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reopen != nil {
		s = reopen()
	}
	after, err := s.Load(ctx)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("loop events changed after reopen: %v", err)
	}
	replayed := open()
	e.View(func(want *flow.State) {
		replayed.View(func(got *flow.State) {
			if !reflect.DeepEqual(got.Workstreams, want.Workstreams) || !reflect.DeepEqual(got.Items, want.Items) || !reflect.DeepEqual(got.Publishers, want.Publishers) ||
				!reflect.DeepEqual(got.Runs, want.Runs) || !reflect.DeepEqual(got.Flags, want.Flags) || !reflect.DeepEqual(got.Slices, want.Slices) {
				t.Fatal("loop state changed on replay")
			}
			ws := got.Workstreams["team"]
			if !reflect.DeepEqual(got.Workstreams["default"].Owners, []string{"alternate"}) ||
				!reflect.DeepEqual(got.Workstreams["example"].Owners, []string{"creator"}) ||
				len(ws.Sources) != 3 || ws.Sources["alpha"].Revision != sourceRevision || ws.Sources["alpha"].Paired ||
				len(ws.Dispatchers) != 1 || ws.Dispatchers["beta"].Revision != dispatchRevision ||
				got.Items["I2"].Source != "alpha" || got.Items["I1"].Source != "" {
				t.Fatalf("unexpected replay: %+v", ws)
			}
			const oldTarget = "github acme/app instance=hosted"
			const newTarget = "github acme/lib instance=hosted"
			const project = " project=acme/3"
			if src := ws.Sources["legacy-pair"]; src.Target != "github acme/legacy instance=hosted" || src.PublishTarget != src.Target+project {
				t.Fatalf("legacy paired identity did not split on replay: %+v", src)
			}
			const currentTarget = "github acme/example instance=hosted"
			if src := ws.Sources["paired"]; !src.Paired || src.Target != currentTarget || src.PublishTarget != currentTarget+project || src.Revision != pairRevision || got.Items["I5"].SourceTarget != currentTarget {
				t.Fatalf("unexpected paired source: %+v", src)
			}
			for id, target := range map[string]string{"I3": oldTarget, "I4": newTarget} {
				item := got.Items[id]
				if item.Source != "paired" || item.SourceTarget != target || item.Status != flow.ItemShelved {
					t.Fatalf("unexpected shelved provenance: %+v", item)
				}
			}
			for key, expected := range map[string]flow.PublisherCursor{
				"team/paired":                        {Seq: 2, State: json.RawMessage(`{"legacy":true}`)},
				"team/paired@" + oldTarget + project: {Seq: oldSeq, State: json.RawMessage(`{"old":true}`)},
				"team/paired@" + newTarget + project: {Seq: newSeq, State: json.RawMessage(`{"new":true}`)},
			} {
				cursor := got.Publishers[key]
				if cursor.Seq != expected.Seq || !reflect.DeepEqual(cursor.State, expected.State) {
					t.Fatalf("cursor %s: %+v", key, cursor)
				}
			}
		})
	})
	legacyBatch, err := replayed.SourcePublisherBatch(ctx, "team", "legacy-pair", 100)
	if err != nil || legacyBatch.Cursor != 5 || string(legacyBatch.State) != `{"paired":true}` {
		t.Fatalf("legacy paired cursor did not survive reopen: %+v, %v", legacyBatch, err)
	}
	batch, err := replayed.SourcePublisherBatch(ctx, "team", pair.Name, 100)
	if err != nil || batch.Cursor != 0 || batch.State != nil {
		t.Fatalf("recreated pair inherited another target's state: %+v, %v", batch, err)
	}
	for _, transition := range batch.Transitions {
		if transition.Ref != "EXAMPLE-1" {
			t.Fatalf("recreated pair replayed another target's transition: %+v", transition)
		}
	}
	foundRelease := false
	for _, transition := range batch.Transitions {
		if transition.Seq == dropSeq && transition.Transition == flow.TransitionClaimReleased {
			foundRelease = true
		}
	}
	if !foundRelease {
		t.Fatalf("missing scoped claim release after reopen: %+v", batch)
	}
	if result := check(replayed.SeedOwners(ctx, "operator", map[string][]string{"default": {"owner"}, "team": {"changed"}})); len(result.Events) != 0 {
		t.Fatal("seed reapplied after restart")
	}
}

func contractAppend(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	s, reopen := factory(t)
	at := time.Date(2026, 11, 26, 9, 0, 0, 123, time.FixedZone("example", 3600))
	input := []flow.Event{
		{ID: "a/0", Type: "example", At: at, Actor: "pat", Data: json.RawMessage(`{"text": "é\u0000", "value": 1}`)},
		{ID: "a/1", Type: "example", At: at, Actor: "pat", Data: json.RawMessage(`{"item_id":"I1"}`), Auth: &flow.EventAuth{Issuer: "https://issuer.example", Subject: "pat-id", RunToken: "0123456789abcdef"}},
	}
	out, err := s.Append(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Seq != 1 || out[1].Seq != 2 || out[0].At.Location() != time.UTC || !out[0].At.Equal(at) {
		t.Fatalf("append = %+v", out)
	}
	next := flow.Event{ID: "b/0", Type: "example", At: at, Data: json.RawMessage(`{}`)}
	for _, batch := range [][]flow.Event{{next, input[0]}, {next, next}} {
		if _, err := s.Append(ctx, batch); !errors.Is(err, store.ErrDuplicateID) {
			t.Fatalf("duplicate append error = %v", err)
		}
	}
	if empty, err := s.Append(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty append = %v, %v", empty, err)
	}
	last, err := s.Append(ctx, []flow.Event{next})
	if err != nil || len(last) != 1 || last[0].Seq != 3 {
		t.Fatalf("next append = %v, %v", last, err)
	}
	out = append(out, last...)
	if reopen != nil {
		s = reopen()
	}
	loaded, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, out) || string(loaded[0].Data) != string(input[0].Data) || loaded[0].Type != input[0].Type || loaded[0].Actor != input[0].Actor {
		t.Fatalf("loaded = %+v, want %+v", loaded, out)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func contractReplay(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	s, reopen := factory(t)
	clock := func() time.Time { return time.Date(2026, 11, 26, 9, 0, 0, 123, time.UTC) }
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), s, clock)
	if err != nil {
		t.Fatal(err)
	}
	check := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	check(eng.CreateWorkstream(ctx, "pat", "create", "example", flow.PartialLimits{}))
	groupsRes := check(eng.SetWorkstreamGroups(ctx, "pat", "groups", "example", []string{"Platform", "pat"}))
	items := []flow.BacklogItem{{Ref: "ACME-1", Title: "example", Owner: "pat"}}
	first := check(eng.SyncBacklog(ctx, "pat", "sync", "example", items))
	check(eng.StartPlan(ctx, "pat", "start", "example", "I1"))
	check(eng.ProposePlan(ctx, "planner", "propose", "I1", []flow.SliceSpec{{Title: "export", Repo: "acme/app"}}, ""))
	check(eng.ApprovePlan(ctx, "pat", "approve", "I1", nil))
	check(eng.Claim(ctx, "pat", "claim", "runner", "example", ""))
	check(eng.RaiseFlag(ctx, "pat", "ask", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	if reopen != nil {
		s = reopen()
	}
	replayed, err := flow.NewEngine(ctx, flow.DefaultConfig(), s, clock)
	if err != nil {
		t.Fatal(err)
	}
	eng.View(func(state *flow.State) {
		replayed.View(func(other *flow.State) {
			if !reflect.DeepEqual(state, other) {
				t.Error("replayed state differs")
			}
		})
	})
	if !reflect.DeepEqual(eng.EventsAfter(0, 0), replayed.EventsAfter(0, 0)) {
		t.Fatal("replayed events differ")
	}
	replayed.View(func(other *flow.State) {
		if !reflect.DeepEqual(other.Workstreams["example"].Groups, []string{"pat", "platform"}) {
			t.Fatalf("replayed workstream groups = %v", other.Workstreams["example"].Groups)
		}
	})
	dupGroups := check(replayed.SetWorkstreamGroups(ctx, "pat", "groups", "example", []string{"Platform", "pat"}))
	if !dupGroups.Duplicate || !reflect.DeepEqual(groupsRes.Events, dupGroups.Events) {
		t.Fatalf("groups idempotency after replay: %+v", dupGroups)
	}
	duplicate := check(replayed.SyncBacklog(ctx, "pat", "sync", "example", items))
	if !duplicate.Duplicate || !reflect.DeepEqual(first.Events, duplicate.Events) || eng.LastSeq() != replayed.LastSeq() {
		t.Fatalf("idempotency after replay: %+v", duplicate)
	}
}

func contractCriteriaReplay(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	storage, reopen := factory(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	open := func() *flow.Engine {
		cfg := flow.DefaultConfig()
		cfg.Forks = map[string]string{"acme/app": "example/app"}
		cfg.CriteriaSyncActor = "github"
		e, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	eng := open()
	must := func(r flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Compare public projections as well as stored state, including derived ask drift.
	snapshot := func() []byte {
		t.Helper()
		var out []byte
		eng.View(func(s *flow.State) {
			items := map[string]flow.Item{}
			slices := map[string]flow.Slice{}
			flags := map[string]flow.Flag{}
			for id := range s.Items {
				items[id] = s.ItemView(id)
			}
			for id := range s.Slices {
				slices[id] = s.SliceView(id)
			}
			for id, flag := range s.Flags {
				flags[id] = s.FlagView(flag)
			}
			var err error
			out, err = json.Marshal(struct {
				State  *flow.State
				Items  map[string]flow.Item
				Slices map[string]flow.Slice
				Flags  map[string]flow.Flag
			}{s, items, slices, flags})
			if err != nil {
				t.Fatal(err)
			}
		})
		return out
	}
	checkpoint := func() {
		t.Helper()
		before := snapshot()
		if reopen != nil {
			storage = reopen()
		}
		eng = open()
		if after := snapshot(); string(before) != string(after) {
			t.Fatalf("criteria replay differs:\nbefore %s\nafter %s", before, after)
		}
	}

	revise := func(id string, revision int64, text string) {
		t.Helper()
		kind := flow.SubjectSlice
		if id == "I1" {
			kind = flow.SubjectItem
		}
		must(eng.ReviseCriteria(ctx, "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: kind, ID: id}, Revision: &revision, Criteria: []string{text}, Reason: "correct"}))
	}
	tier := 2
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "acme#1", Title: "Example", Owner: "pat", PredictedTier: &tier}}))
	must(eng.StartPlan(ctx, "planner", "", "", "I1"))
	specs := []flow.SliceSpec{{Title: "Slice", Repo: "acme/app", Criteria: []string{"initial"}}}
	must(eng.ProposePlan(ctx, "planner", "", "I1", specs, ""))
	must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	revise("I1.1", 0, "before withdrawal")
	initialRevision := int64(0)
	itemEdit := flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, Revision: &initialRevision, Criteria: []string{"release criterion"}, Reason: "correct"}
	itemResult := must(eng.ReviseCriteria(ctx, "pat", "criteria-item-edit", itemEdit))
	checkpoint()
	if retry := must(eng.ReviseCriteria(ctx, "pat", "criteria-item-edit", itemEdit)); !retry.Duplicate || !reflect.DeepEqual(retry.Events, itemResult.Events) {
		t.Fatal("revision retry changed after replay", retry)
	}
	changedEdit := itemEdit
	changedEdit.Reason = "different reason"
	if _, err := eng.ReviseCriteria(ctx, "pat", "criteria-item-edit", changedEdit); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal("changed retry did not conflict after replay", err)
	}
	must(eng.SendBackPlan(ctx, "pat", "", "I1", "replace baseline"))
	source := []flow.BacklogItem{{Ref: "acme#1", Title: "Updated example", Owner: "pat", Criteria: []string{"source disagrees"}, PredictedTier: &tier}}
	refresh := must(eng.IntakeBacklog(ctx, "pat", "", "default", source))
	if len(refresh.Events) != 1 || len(refresh.Notes) == 0 {
		t.Fatal("expected source refresh with divergence notice", refresh)
	}
	eng.View(func(s *flow.State) {
		it := s.ItemView("I1")
		if it.Status != flow.ItemPlanning || it.PlanConfirmedTier || it.SendBackReasonStale || it.CriteriaRevision != 1 || it.CriteriaRevisedBy != "pat" || it.CriteriaRevisedReason != "correct" || len(it.CriteriaHistory) != 1 || !reflect.DeepEqual(it.Criteria, []string{"release criterion"}) {
			t.Fatal("source refresh lost owner revision or changed confirmation", it)
		}
	})
	checkpoint()
	source[0].Intent = "Updated intent"
	must(eng.IntakeBacklog(ctx, "pat", "", "default", source))
	eng.View(func(s *flow.State) {
		if it := s.ItemView("I1"); !it.SendBackReasonStale || it.SendBackReason != "replace baseline" || it.PlanConfirmedTier {
			t.Fatal(it)
		}
	})
	checkpoint()
	must(eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", specs, []flow.PlanDecision{{Question: "Format?", Assumed: "text", Affects: []int{1}}}, ""))
	must(eng.ApprovePlan(ctx, "pat", "", "I1", nil))
	var revision int64
	eng.View(func(s *flow.State) { revision = s.Items["I1"].DecisionRevision })
	must(eng.DecidePlan(ctx, "pat", "", "I1", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
	claim := must(eng.ClaimPlan(ctx, "planner", "", "planner", "", "I1"))
	c, _ := flow.PlanClaimFrom(claim)
	patch := []flow.SliceSpec{{Replaces: 1, Title: "JSON", Repo: "acme/app", Criteria: []string{"amended"}}}
	must(eng.ProposePlanForRun(ctx, "planner", "", c.RunID, "I1", patch))
	checkpoint()
	eng.View(func(s *flow.State) { revision = s.Items["I1"].Amend.Revision })
	must(eng.ApprovePlanAtRevision(ctx, "pat", "", "I1", nil, &revision))
	checkpoint()
	must(eng.Claim(ctx, "runner", "", "runner", "", "I1.1"))
	eng.View(func(s *flow.State) {
		if s.SliceView("I1.1").PushRepo != "example/app" || s.Runs["R2"].CriteriaRevision != 3 {
			t.Fatal("fork claim lost criteria snapshot", s.SliceView("I1.1"), s.Runs["R2"])
		}
	})
	revise("I1.1", 3, "in flight")
	heartbeat := must(eng.Heartbeat(ctx, "runner", "", "R2", "progress"))
	if heartbeat.CriteriaRevision == nil || *heartbeat.CriteriaRevision != 4 {
		t.Fatal(heartbeat)
	}
	checkpoint()
	if drift := must(eng.Heartbeat(ctx, "runner", "", "R2", "after restart")); drift.CriteriaRevision == nil || *drift.CriteriaRevision != 4 || len(drift.Notes) != 1 {
		t.Fatal("replay lost claim-time criteria drift", drift)
	}
	stale := int64(3)
	if _, err := eng.ReviseCriteria(ctx, "pat", "", flow.ReviseCriteriaRequest{Target: flow.Subject{Kind: flow.SubjectSlice, ID: "I1.1"}, Revision: &stale, Criteria: []string{"stale"}, Reason: "correct"}); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal("stale revision did not conflict after replay", err)
	}
	submit := must(eng.Submit(ctx, "runner", "", "R2", "example"))
	if submit.CriteriaRevision == nil {
		t.Fatal(submit)
	}
	must(eng.PROpened(ctx, "github", "", "I1.1", "acme/app", 7, "abc"))
	checkpoint()
	must(eng.CriteriaPRSynced(ctx, "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 4, CommentID: "Q0", BodySynced: true}))
	must(eng.ChecksCompleted(ctx, "github", "", "I1.1", "abc", true))
	must(eng.ReadyForReview(ctx, "github", "", "I1.1"))
	must(eng.PRApproved(ctx, "github", "", "I1.1", "abc", "reviewer"))
	must(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 7, "abc", "", true, ""))
	revise("I1.1", 4, "review revision")
	revise("I1.1", 5, "newest revision")
	checkpoint()
	eng.View(func(s *flow.State) {
		sl := s.SliceView("I1.1")
		if sl.MergeAsk == nil || !sl.MergeAsk.CriteriaOutOfDate || len(sl.PendingCriteriaSync) != 2 {
			t.Fatal(sl)
		}
	})
	ack := flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 5, CommentID: "Q1"}
	ackResult := must(eng.CriteriaPRSynced(ctx, "github", "criteria-ack", ack))
	checkpoint()
	if retry := must(eng.CriteriaPRSynced(ctx, "github", "criteria-ack", ack)); !retry.Duplicate || !reflect.DeepEqual(retry.Events, ackResult.Events) {
		t.Fatal("sync retry changed after replay", retry)
	}
	changedAck := ack
	changedAck.BodySynced = true
	if _, err := eng.CriteriaPRSynced(ctx, "github", "criteria-ack", changedAck); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatal("changed sync acknowledgement did not conflict after replay", err)
	}
	must(eng.CriteriaPRSynced(ctx, "github", "", flow.CriteriaPRSyncedRequest{SliceID: "I1.1", Repo: "acme/app", Number: 7, Revision: 6, CommentID: "Q2", BodySynced: true}))
	checkpoint()
	must(eng.PRMerged(ctx, "github", "", "I1.1", "reviewer"))
	must(eng.ClaimRelease(ctx, "release", "", flow.ReleaseClaimRequest{Runner: "release", Item: "I1"}))
	must(eng.ReportRelease(ctx, "release", "", "R3", flow.ReleaseReport{Outcome: "released", Summary: "checked", Evidence: "https://example.com/release"}))
	checkpoint()
	eng.View(func(s *flow.State) {
		it := s.ItemView("I1")
		flag := s.FlagView(s.Flags[it.ReleaseSignoff])
		if it.CriteriaRevision != 1 || flag.CriteriaRevision != 1 {
			t.Fatal(it, flag)
		}
	})

	// Owner edits preceding an amend proposal must remain visible to its approver,
	// including after reopening each backend.
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "acme#2", Title: "Example amend", Owner: "pat", PredictedTier: &tier}}))
	must(eng.StartPlan(ctx, "planner", "", "", "I2"))
	must(eng.ProposePlanWithDecisions(ctx, "planner", "", "I2", specs, []flow.PlanDecision{{Question: "Format?", Assumed: "text", Affects: []int{1}}}, ""))
	must(eng.ApprovePlan(ctx, "pat", "", "I2", nil))
	revise("I2.1", 0, "owner criterion")
	eng.View(func(s *flow.State) { revision = s.Items["I2"].DecisionRevision })
	must(eng.DecidePlan(ctx, "pat", "", "I2", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
	amendClaim := must(eng.ClaimPlan(ctx, "planner", "", "planner", "", "I2"))
	amendRun, _ := flow.PlanClaimFrom(amendClaim)
	must(eng.ProposePlanForRun(ctx, "planner", "", amendRun.RunID, "I2", patch))
	checkpoint()
	eng.View(func(s *flow.State) {
		found := false
		for _, f := range s.Flags {
			if !f.Closed && f.Subject.ID == "I2" && f.Ask == flow.AskApprove {
				found = true
				for _, text := range []string{"Warning:", "I2.1 criteria revision 1", "pat", "owner criterion", "amended"} {
					if !strings.Contains(f.Question, text) {
						t.Fatalf("replayed amend warning missing %q: %s", text, f.Question)
					}
				}
			}
		}
		if !found {
			t.Fatal("missing replayed amend approval ask")
		}
	})
}

func contractCollaboratorReplay(t *testing.T, factory storeFactory) {
	storage, reopen := factory(t)
	cfg := flow.DefaultConfig()
	open := func() *flow.Engine {
		t.Helper()
		eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	eng := open()
	must(eng.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
	must(eng.SeedCollaborators(t.Context(), "instance", map[string][]string{"team": {"sam", "lee", "sam"}}))
	must(eng.AddCollaborator(t.Context(), "pat", "add", "team", "pat"))
	must(eng.RemoveCollaborator(t.Context(), "pat", "remove", "team", "lee"))
	if reopen != nil {
		storage = reopen()
	}
	eng = open()
	eng.View(func(st *flow.State) {
		if !st.Workstreams["team"].CollaboratorsSeeded || !reflect.DeepEqual(st.Workstreams["team"].Collaborators, []string{"pat", "sam"}) || !reflect.DeepEqual(st.ActiveCollaborators(cfg, "team"), []string{"pat", "sam"}) {
			t.Fatal("collaborators lost on reopen")
		}
	})
	before := eng.LastSeq()
	must(eng.SeedCollaborators(t.Context(), "instance", map[string][]string{"team": {"lee"}}))
	if !must(eng.AddCollaborator(t.Context(), "pat", "add", "team", "pat")).Duplicate || !must(eng.RemoveCollaborator(t.Context(), "pat", "remove", "team", "lee")).Duplicate || eng.LastSeq() != before {
		t.Fatal("seed or retry appended events")
	}
	cfg.ServiceActors = map[string]bool{"sam": true}
	eng = open()
	eng.View(func(st *flow.State) {
		if !reflect.DeepEqual(st.ActiveCollaborators(cfg, "team"), []string{"pat"}) {
			t.Fatal("restart collision not projected")
		}
	})
	must(eng.RemoveCollaborator(t.Context(), "pat", "collided", "team", "sam"))
	if reopen != nil {
		storage = reopen()
	}
	eng = open()
	eng.View(func(st *flow.State) {
		if !reflect.DeepEqual(st.Workstreams["team"].Collaborators, []string{"pat"}) {
			t.Fatal("removal lost")
		}
	})
}

func contractRepoRenameReplay(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	storage, reopen := factory(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	cfg.Loops = loopPolicy{}
	open := func() *flow.Engine {
		t.Helper()
		eng, err := flow.NewEngine(ctx, cfg, storage, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	must := func(r flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	eng := open()
	must(eng.AddSource(ctx, "operator", "", "default", flow.SourceSpec{Name: "issues", Command: "rename-pair", Every: "1m", Params: map[string]string{"repo": "old/app"}}))
	must(eng.IntakeSource(ctx, "pat", "", "default", "issues", []flow.BacklogItem{
		{Ref: "old/app#1", Title: "Export", Owner: "pat"},
		{Ref: "old/app#2", Title: "Guide", Owner: "pat", After: []string{"old/app#1"}},
	}))
	adoption := flow.Adoption{Repo: "old/app", HeadRepo: "old/app", Number: 7, Branch: "feature", HeadSHA: "abc", Author: "pat", Title: "Existing PR"}
	must(eng.AdoptPR(ctx, "github", "", adoption))
	must(eng.ChecksCompleted(ctx, "github", "", "I3.1", "abc", true))
	var gen int
	eng.View(func(s *flow.State) { gen = s.Slices["I3.1"].ReviewHoldGen })
	must(eng.RecordReviewHold(ctx, "github", "", flow.RecordReviewHoldRequest{ReviewHoldTarget: flow.ReviewHoldTarget{SliceID: "I3.1", Repo: "old/app", Number: 7, Head: "abc", Gen: gen}, Kind: flow.ReviewHoldUnknown, Reason: "review activity incomplete"}))
	dropped := adoption
	dropped.Number, dropped.Branch = 8, "dropped"
	must(eng.AdoptPR(ctx, "github", "", dropped))
	must(eng.DropSlice(ctx, "pat", "", "I4.1", "Refile"))
	observation := flow.DroppedPRObservation{SliceID: "I4.1", Repo: "old/app", Number: 8}
	originalObservation := must(eng.DroppedPRMerged(ctx, "operator", flow.DroppedPRMergedID(observation), observation))
	must(eng.RenameRepo(ctx, "operator", "rename", "old/app", "Middle/App"))
	must(eng.RenameRepo(ctx, "operator", "chain", "middle/app", "Acme/NewApp"))
	checkpoint := func() {
		t.Helper()
		var before *flow.State
		eng.View(func(s *flow.State) { before = s })
		events := eng.EventsAfter(0, 10000)
		if reopen != nil {
			storage = reopen()
		}
		eng = open()
		eng.View(func(after *flow.State) {
			if !reflect.DeepEqual(before, after) {
				t.Fatal("full State changed across replay")
			}
			for _, repo := range []string{"old/app", "MIDDLE/APP", "acme/newapp", "ACME/NewAPP"} {
				if after.CanonicalRepo(repo) != "Acme/NewApp" {
					t.Fatalf("alias %s lost after replay", repo)
				}
			}
		})
		retry := must(eng.DroppedPRMerged(ctx, "operator", flow.DroppedPRMergedID(observation), observation))
		if !retry.Duplicate || !reflect.DeepEqual(retry.Events, originalObservation.Events) {
			t.Fatal("dropped observation retry changed after restart", retry)
		}
		seq := eng.LastSeq()
		for _, repo := range []string{"Acme/NewApp", "ACME/NEWAPP"} {
			alias := observation
			alias.Repo = repo
			if result := must(eng.DroppedPRMerged(ctx, "operator", flow.DroppedPRMergedID(alias), alias)); !result.Duplicate || eng.LastSeq() != seq {
				t.Fatal("canonical retry appended events", result)
			}
		}
		eng.View(func(s *flow.State) {
			sl := s.Slices["I4.1"]
			if sl.DroppedPRMerged == nil || sl.DroppedPRMerged.Repo != "Acme/NewApp" || sl.PR.Repo != "Acme/NewApp" {
				t.Fatal("dropped PR identity changed across restart", sl)
			}
		})
		if !reflect.DeepEqual(events, eng.EventsAfter(0, 10000)) {
			t.Fatal("event history changed across replay")
		}
		if !must(eng.RenameRepo(ctx, "operator", "rename", "old/app", "Middle/App")).Duplicate {
			t.Fatal("rename retry lost after restart")
		}
	}
	checkpoint()
	for i, repo := range []string{"old/app", "ACME/NEWAPP"} {
		params := map[string]string{"repo": repo}
		name := []string{"alias", "destination"}[i]
		must(eng.AddSource(ctx, "operator", "", "default", flow.SourceSpec{Name: name, Command: "rename-pair", Params: params}))
		must(eng.SetSource(ctx, "operator", "", "default", "issues", flow.SourcePatch{Params: &params}))
		eng.View(func(s *flow.State) {
			for _, source := range []string{name, "issues"} {
				src := s.Workstreams["default"].Sources[source]
				if src.Params["repo"] != "Acme/NewApp" || !strings.HasPrefix(src.Target, "github acme/newapp ") {
					t.Fatal("post-restart source write lost canonical identity", src)
				}
			}
		})
		must(eng.IntakeSource(ctx, "pat", "", "default", "issues", []flow.BacklogItem{{Ref: repo + "#1", Title: "Export", Owner: "pat"}, {Ref: repo + "#2", Title: "Guide", Owner: "pat", After: []string{repo + "#1"}}}))
		must(eng.PROpened(ctx, "github", "", "I3.1", repo, 7, "abc"))
		must(eng.ChecksCompleted(ctx, "github", "", "I3.1", "abc", true))
		adoption.Repo, adoption.HeadRepo = repo, repo
		if res := must(eng.AdoptPR(ctx, "github", "", adoption)); len(res.Events) != 0 {
			t.Fatal("duplicate adoption wrote events")
		}
		eng.View(func(s *flow.State) {
			if len(s.Items) != 4 || s.Items["I1"].Ref != "Acme/NewApp#1" {
				t.Fatal("post-restart intake duplicated identity")
			}
			sl := s.Slices["I3.1"]
			if sl.PR.Repo != "Acme/NewApp" || sl.ReviewHold == nil || sl.ReviewHold.Repo != "Acme/NewApp" || !sl.PR.ChecksGreen {
				t.Fatal("post-restart poll lost PR evidence")
			}
			deps := s.ItemDependenciesOf("I2")
			if len(deps) != 1 || deps[0].ItemID != "I1" {
				t.Fatal("dependency resolution changed", deps)
			}
		})
	}
	checkpoint()
}

func contractBoardSessions(t *testing.T, factory storeFactory) {
	ctx := t.Context()
	s, reopen := factory(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 123, time.UTC)
	eventRows, err := s.Append(ctx, []flow.Event{{ID: "session-independent", Type: flow.EvWorkstreamCreated, At: now, Actor: "pat", Data: json.RawMessage(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	session := func(i int, actor string, expires time.Time) store.BoardSession {
		var hash [sha256.Size]byte
		hash[30], hash[31] = byte(i>>8), byte(i)
		return store.BoardSession{KeyHash: hash, Actor: actor, Expires: expires, Envelope: []byte{0, 1, 255}, Generation: 99}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(row store.BoardSession, found bool) store.BoardSession {
		t.Helper()
		got, ok, err := s.GetBoardSession(ctx, row.KeyHash)
		must(err)
		if ok != found {
			t.Fatalf("session %x found=%v, want %v", row.KeyHash, ok, found)
		}
		return got
	}
	install := func(row store.BoardSession, replacements ...[sha256.Size]byte) {
		t.Helper()
		must(s.InstallBoardSession(ctx, row, replacements, now))
	}
	stale := func(row store.BoardSession) {
		t.Helper()
		applied, err := s.UpdateBoardSession(ctx, row, 1)
		must(err)
		if applied {
			t.Fatal("stale update resurrected or overwrote row")
		}
	}
	base := session(1, "pat", now.Add(time.Hour).In(time.FixedZone("example", 3600)))
	get(base, false)
	must(s.ClearBoardSessions(ctx))
	install(base)
	got := get(base, true)
	if got.Generation != 1 || got.Actor != base.Actor || !got.Expires.Equal(base.Expires) || got.Expires.Location() != time.UTC || !reflect.DeepEqual(got.Envelope, base.Envelope) {
		t.Fatal("session round trip differs")
	}
	base.Envelope[0] = 8
	got.Envelope[1] = 9
	if g := get(base, true); g.Envelope[0] != 0 || g.Envelope[1] != 1 {
		t.Fatal("envelope aliases store")
	}
	updated := base
	updated.Envelope = []byte{3, 2, 1}
	updated.Actor = "sam"
	updated.Expires = now.Add(2 * time.Hour)
	applied, err := s.UpdateBoardSession(ctx, updated, 1)
	must(err)
	if !applied {
		t.Fatal("update did not apply")
	}
	stale(base)
	if g := get(base, true); g.Generation != 2 || g.Actor != base.Actor || !reflect.DeepEqual(g.Envelope, updated.Envelope) || !g.Expires.Equal(updated.Expires) {
		t.Fatal("update lost")
	}
	if reopen != nil {
		s = reopen()
	}
	if g := get(base, true); g.Generation != 2 || g.Actor != base.Actor || !g.Expires.Equal(updated.Expires) || !reflect.DeepEqual(g.Envelope, updated.Envelope) {
		t.Fatal("reopen lost session")
	}
	for _, expected := range []int64{0, -1, math.MaxInt64} {
		if applied, err := s.UpdateBoardSession(ctx, base, expected); err != nil || applied {
			t.Fatal("mismatched generation applied or failed", err)
		}
	}
	must(s.DeleteBoardSession(ctx, base.KeyHash))
	must(s.DeleteBoardSession(ctx, base.KeyHash))
	stale(base)
	get(base, false)
	install(base)
	replacement := session(2, "pat", now.Add(time.Hour))
	install(replacement, base.KeyHash, base.KeyHash, session(999, "", now).KeyHash)
	stale(base)
	get(base, false)
	get(replacement, true)
	expired := session(3, "sam", now.Add(time.Nanosecond))
	install(expired)
	if err := s.InstallBoardSession(ctx, replacement, [][sha256.Size]byte{expired.KeyHash}, now.Add(time.Second)); err == nil {
		t.Fatal("retained hash collision accepted")
	}
	get(expired, true)
	if err := s.InstallBoardSession(ctx, session(4, "pat", now), [][sha256.Size]byte{replacement.KeyHash}, now); err == nil {
		t.Fatal("expired install accepted")
	}
	get(replacement, true)
	must(s.DeleteExpiredBoardSessions(ctx, expired.Expires))
	get(expired, false)
	stale(expired)
	get(replacement, true)
	must(s.ClearBoardSessions(ctx))
	stale(replacement)
	get(replacement, false)
	must(s.ClearBoardSessions(ctx))
	contender := session(5, "pat", now.Add(time.Hour))
	install(contender)
	start := make(chan struct{})
	results := make(chan bool, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Go(func() { <-start; ok, err := s.UpdateBoardSession(ctx, contender, 1); results <- ok; errs <- err })
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	winners := 0
	for ok := range results {
		if ok {
			winners++
		}
	}
	for err := range errs {
		must(err)
	}
	if winners != 1 {
		t.Fatalf("CAS winners=%d", winners)
	}
	must(s.ClearBoardSessions(ctx))
	for i := 16; i >= 1; i-- {
		install(session(i, "pat", now.Add(time.Hour)))
	}
	install(session(17, "pat", now.Add(2*time.Hour)))
	stale(session(1, "pat", now))
	get(session(1, "pat", now), false)
	for i := 2; i <= 17; i++ {
		get(session(i, "pat", now), true)
	}
	install(session(18, "pat", now.Add(time.Hour)), session(17, "pat", now).KeyHash)
	get(session(2, "pat", now), true)
	stale(session(17, "pat", now))
	early := session(19, "pat", now.Add(time.Minute))
	install(early)
	get(session(2, "pat", now), false)
	install(session(20, "pat", now.Add(time.Hour)))
	get(early, false)
	stale(early)
	must(s.ClearBoardSessions(ctx))
	exp := session(21, "pat", now.Add(time.Second))
	install(exp)
	must(s.InstallBoardSession(ctx, session(22, "pat", now.Add(time.Hour)), nil, exp.Expires))
	get(exp, false)
	stale(exp)
	must(s.ClearBoardSessions(ctx))
	for i := 1024; i >= 1; i-- {
		install(session(i, fmt.Sprintf("actor-%d", i), now.Add(time.Hour)))
	}
	install(session(1025, "extra", now.Add(time.Hour)))
	get(session(1, "", now), false)
	stale(session(1, "", now))
	for i := 2; i <= 1025; i++ {
		get(session(i, "", now), true)
	}
	install(session(1028, "replacement", now.Add(time.Hour)), session(1025, "", now).KeyHash)
	get(session(2, "", now), true)
	stale(session(1025, "", now))
	install(session(1026, "early", now.Add(time.Minute)))
	get(session(2, "", now), false)
	install(session(1027, "extra", now.Add(time.Hour)))
	get(session(1026, "", now), false)
	stale(session(1026, "", now))
	must(s.ClearBoardSessions(ctx))
	get(session(1027, "", now), false)
	listed := []store.BoardSession{session(31, "pat", now.Add(2*time.Hour)), session(32, "sam", now.Add(time.Hour)), session(33, "sam", now.Add(time.Hour))}
	short := session(34, "pat", now.Add(time.Second))
	for _, row := range append(listed, short) {
		install(row)
	}
	slices.SortFunc(listed, func(a, b store.BoardSession) int {
		if c := a.Expires.Compare(b.Expires); c != 0 {
			return c
		}
		return bytes.Compare(a.KeyHash[:], b.KeyHash[:])
	})
	rows, err := s.ListBoardSessions(ctx, short.Expires)
	must(err)
	if len(rows) != len(listed) {
		t.Fatalf("listed %d sessions, want %d", len(rows), len(listed))
	}
	for i, row := range rows {
		want := listed[i]
		if row.KeyHash != want.KeyHash || row.Actor != want.Actor || !row.Expires.Equal(want.Expires) || row.Generation != 1 || len(row.Envelope) != 0 {
			t.Fatalf("listed session %d: %+v, want %+v without envelope", i, row, want)
		}
	}
	must(s.ClearBoardSessions(ctx))
	if rows, err := s.ListBoardSessions(ctx, now); err != nil || len(rows) != 0 {
		t.Fatal("cleared sessions still listed", rows, err)
	}
	if events, err := s.Load(ctx); err != nil || !reflect.DeepEqual(events, eventRows) {
		t.Fatal("sessions changed event log", err)
	}
}

func contractRemoteSubmitReplay(t *testing.T, factory storeFactory) {
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprint(confirmed), func(t *testing.T) {
			ctx := t.Context()
			storage, reopen := factory(t)
			cfg := flow.DefaultConfig()
			cfg.Loops = loopPolicy{}
			cfg.Operators = []string{"owner"}
			open := func() *flow.Engine {
				t.Helper()
				e, err := flow.NewEngine(ctx, cfg, storage, nil)
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := open()
			must := func(r flow.Result, err error) flow.Result {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			must(e.SyncBacklog(ctx, "owner", "", "default", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Example", Owner: "owner", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}}}))
			must(e.StartPlan(ctx, "owner", "", "default", "I1"))
			must(e.ApprovePlan(ctx, "owner", "", "I1", new(1)))
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := must(e.AddDispatcher(ctx, "owner", "", "default", spec))
			hosted := flow.WithDispatcher(ctx, flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq})
			claim, _ := flow.ClaimFrom(must(e.Claim(hosted, "owner", "", "runner", "default", "I1.1")))
			must(e.RecordRemoteTask(hosted, "owner", "", claim.RunID, "T1", []string{"status"}))
			must(e.SetDispatcher(ctx, "owner", "", "default", "build", flow.DispatcherPatch{Runner: new("next")}))
			head := strings.Repeat("ab", 20)
			result := must(e.SubmitHeadWithConfirmation(hosted, "owner", "submit", claim.RunID, "example/complete", head, nil, flow.LiveReplies{}, confirmed))
			if len(result.Events) != 1 && confirmed {
				t.Fatal("confirmed submission raised a hold")
			}
			if reopen != nil {
				storage = reopen()
			}
			e = open()
			e.View(func(s *flow.State) {
				if s.Slices["I1.1"].SubmittedHead != head {
					t.Fatal("head lost on replay")
				}
				held := false
				for _, flag := range s.Flags {
					held = held || (flag.UnconfirmedRemote != nil && flag.UnconfirmedRemote.RunID == claim.RunID && !flag.Closed)
				}
				if held == confirmed {
					t.Fatalf("replayed hold=%v, confirmed=%v", held, confirmed)
				}
				if d := s.Workstreams["default"].Dispatchers["build"]; d.Pending != nil || d.Runner != "next" {
					t.Fatal("pending did not promote")
				}
			})
			seq := e.LastSeq()
			replay := must(e.SubmitHeadWithConfirmation(hosted, "owner", "submit", claim.RunID, "example/complete", head, nil, flow.LiveReplies{}, confirmed))
			if !replay.Duplicate || e.LastSeq() != seq {
				t.Fatal("replayed submission emitted new events")
			}
			for _, ev := range replay.Events {
				if ev.Type != flow.EvRunClosed {
					continue
				}
				var close struct {
					Head             string `json:"head_sha"`
					RemoteTerminated bool   `json:"remote_terminated"`
				}
				if err := json.Unmarshal(ev.Data, &close); err != nil || close.Head != head || close.RemoteTerminated != confirmed {
					t.Fatalf("closure lost evidence: %s, %v", ev.Data, err)
				}
			}
		})
	}
}
