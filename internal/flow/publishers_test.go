package flow_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func publisherHarness(t *testing.T) *harness {
	t.Helper()
	registry, err := (instance.Config{
		Commands: []instance.RegisteredCommand{
			{Name: "chat", Kind: "publish", Command: []string{"true"}, Params: []instance.Parameter{{Name: "channel", Pattern: ".*"}}},
			{Name: "pinned", Kind: "publish", Command: []string{"true"}, GitHubOwner: "acme"},
			{Name: "backlog", Kind: "intake", Command: []string{"true"}},
			{Name: "worker", Kind: "dispatch", Command: []string{"true"}},
		},
		Workstreams: []instance.Workstream{{Name: "default",
			Publish:  []instance.Publisher{{Name: "board", Command: instance.Command{Schedule: instance.Schedule{Every: "1m"}, Command: []string{"true"}}}},
			Dispatch: []instance.Dispatcher{{Name: "deploy"}},
		}},
	}).LoopPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = registry })
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"owner"}}))
	return h
}

func chatPublisher(name string) flow.PublisherSpec {
	spec := flow.DefaultPublisherSpec()
	spec.Name, spec.Command = name, "chat"
	return spec
}

func storedPublisher(h *harness, name string) *flow.StoredPublisher {
	h.t.Helper()
	var found *flow.StoredPublisher
	h.eng.View(func(st *flow.State) {
		if p := st.Workstreams["default"].Publishers[name]; p != nil {
			copy := *p
			found = &copy
		}
	})
	return found
}

func refused(h *harness, code flow.ErrorCode, text string, call func() (flow.Result, error)) {
	h.t.Helper()
	before := h.eng.LastSeq()
	_, err := call()
	if flow.CodeOf(err) != code || !strings.Contains(err.Error(), text) {
		h.t.Fatalf("got %v, want %s containing %q", err, code, text)
	}
	if h.eng.LastSeq() != before {
		h.t.Fatal("refused publisher change wrote events")
	}
}

func TestStoredPublisherNamesOnlyRegisteredPublishCommands(t *testing.T) {
	h := publisherHarness(t)
	for command, want := range map[string]string{
		"missing": "command missing is not registered",
		"backlog": "command backlog is not registered for publish",
		"worker":  "command worker is not registered for publish",
		"sh -c x": "invalid loop or registered command name",
	} {
		spec := chatPublisher("chat")
		spec.Command = command
		refused(h, flow.CodeInvalid, want, func() (flow.Result, error) { return h.eng.AddPublisher(ctx(), "owner", "", "default", spec) })
	}
	dispatch := flow.DefaultDispatcherSpec()
	dispatch.Name, dispatch.Command, dispatch.Runner = "build", "chat", "runner"
	refused(h, flow.CodeInvalid, "command chat is not registered for dispatch", func() (flow.Result, error) {
		return h.eng.AddDispatcher(ctx(), "owner", "", "default", dispatch)
	})
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat")))
	missing := "missing"
	refused(h, flow.CodeInvalid, "command missing is not registered", func() (flow.Result, error) {
		return h.eng.SetPublisher(ctx(), "owner", "", "default", "chat", flow.PublisherPatch{SourcePatch: flow.SourcePatch{Command: &missing}})
	})
	if p := storedPublisher(h, "chat"); p == nil || p.Command != "chat" {
		t.Fatalf("refused set changed the publisher: %+v", p)
	}
	for _, batch := range []int{0, 1001} {
		spec := chatPublisher("other")
		spec.Batch = batch
		refused(h, flow.CodeInvalid, "batch must be 1 to 1000", func() (flow.Result, error) { return h.eng.AddPublisher(ctx(), "owner", "", "default", spec) })
	}
}

func TestStoredPublisherAuthority(t *testing.T) {
	h := publisherHarness(t)
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat")))
	h.ok(h.eng.AddCollaborator(ctx(), "owner", "", "default", "sam"))
	batch := 5
	calls := map[string]func(context.Context, string) (flow.Result, error){
		"add": func(c context.Context, actor string) (flow.Result, error) {
			return h.eng.AddPublisher(c, actor, "", "default", chatPublisher("other"))
		},
		"set": func(c context.Context, actor string) (flow.Result, error) {
			return h.eng.SetPublisher(c, actor, "", "default", "chat", flow.PublisherPatch{Batch: &batch})
		},
		"pause": func(c context.Context, actor string) (flow.Result, error) {
			return h.eng.PausePublisher(c, actor, "", "default", "chat")
		},
		"resume": func(c context.Context, actor string) (flow.Result, error) {
			return h.eng.ResumePublisher(c, actor, "", "default", "chat")
		},
		"remove": func(c context.Context, actor string) (flow.Result, error) {
			return h.eng.RemovePublisher(c, actor, "", "default", "chat")
		},
	}
	runToken := flow.WithRunGrant(ctx(), flow.RunGrant{RunID: "R1", Actor: "owner"})
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			for _, actor := range []string{"sam", "stranger"} {
				refused(h, flow.CodeForbidden, "owner or operator", func() (flow.Result, error) { return call(ctx(), actor) })
			}
			refused(h, flow.CodeForbidden, "a run token cannot manage workstream loops", func() (flow.Result, error) { return call(runToken, "owner") })
		})
	}
	for _, actor := range []string{"owner", "operator"} {
		for _, name := range []string{"add", "set", "pause", "resume", "remove"} {
			h.ok(calls[name](ctx(), actor))
		}
		h.ok(h.eng.AddPublisher(ctx(), actor, "", "default", chatPublisher("chat")))
		h.ok(h.eng.RemovePublisher(ctx(), actor, "", "default", "other"))
	}
}

func TestStoredPublisherNameCollisions(t *testing.T) {
	h := publisherHarness(t)
	for _, name := range []string{"board", "deploy"} {
		refused(h, flow.CodeInvalid, "a configured loop named "+name+" runs in workstream default", func() (flow.Result, error) {
			return h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher(name))
		})
	}
	h.ok(h.eng.AddSource(ctx(), "owner", "", "default", flow.SourceSpec{Name: "intake", Command: "backlog"}))
	refused(h, flow.CodeConflict, "a stored loop with this name already exists", func() (flow.Result, error) {
		return h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("intake"))
	})
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat")))
	refused(h, flow.CodeConflict, "a stored loop with this name already exists", func() (flow.Result, error) {
		return h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat"))
	})
	refused(h, flow.CodeConflict, "a stored loop with this name already exists", func() (flow.Result, error) {
		return h.eng.AddSource(ctx(), "owner", "", "default", flow.SourceSpec{Name: "chat", Command: "backlog"})
	})
	dispatch := flow.DefaultDispatcherSpec()
	dispatch.Name, dispatch.Command, dispatch.Runner = "chat", "worker", "runner"
	refused(h, flow.CodeConflict, "a stored loop with this name already exists", func() (flow.Result, error) {
		return h.eng.AddDispatcher(ctx(), "owner", "", "default", dispatch)
	})
	for _, call := range []func() (flow.Result, error){
		func() (flow.Result, error) { return h.eng.PausePublisher(ctx(), "owner", "", "default", "board") },
		func() (flow.Result, error) { return h.eng.ResumePublisher(ctx(), "owner", "", "default", "board") },
		func() (flow.Result, error) { return h.eng.RemovePublisher(ctx(), "owner", "", "default", "board") },
		func() (flow.Result, error) {
			return h.eng.SetPublisher(ctx(), "owner", "", "default", "board", flow.PublisherPatch{})
		},
	} {
		refused(h, flow.CodeNotFound, "unknown publisher", call)
	}
	h.backlog(1)
	h.ok(h.eng.StartPlan(ctx(), "owner", "", "default", "I1"))
	batch, err := h.eng.PublisherBatch("default", "board", 100)
	if err != nil || batch.Cursor != 0 || len(batch.Transitions) == 0 {
		t.Fatalf("file publisher batch: %+v, %v", batch, err)
	}
	last := batch.Transitions[len(batch.Transitions)-1].Seq
	h.ok(h.eng.AdvancePublisher(ctx(), "operator", "default", "board", 0, last, nil))
	if seq, _ := h.eng.Publisher("default", "board"); seq != last {
		t.Fatalf("file publisher cursor = %d, want %d", seq, last)
	}
}

func TestStoredPublisherKeepsPositionAndNewOnesStartAtBeginning(t *testing.T) {
	h := publisherHarness(t)
	h.backlog(2)
	h.ok(h.eng.StartPlan(ctx(), "owner", "", "default", "I1"))
	added := h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat")))
	revision := added.Events[0].Seq
	if seq, state := h.eng.Publisher("default", "chat"); seq != 0 || state != nil {
		t.Fatalf("new stored publisher did not start at the beginning: %d %s", seq, state)
	}
	batch, err := h.eng.PublisherBatch("default", "chat", 100)
	if err != nil || batch.Cursor != 0 || len(batch.Transitions) == 0 {
		t.Fatalf("stored publisher batch: %+v, %v", batch, err)
	}
	position := batch.Transitions[len(batch.Transitions)-1].Seq
	loop := flow.WithLoopRevision(ctx(), "default", "chat", revision)
	h.ok(h.eng.AdvancePublisher(loop, "operator", "default", "chat", 0, position, json.RawMessage(`{"posted":1}`)))
	kept := func(when string) {
		t.Helper()
		seq, state := h.eng.Publisher("default", "chat")
		if seq != position || string(state) != `{"posted":1}` {
			t.Fatalf("%s: publisher state = %d %s, want %d", when, seq, state, position)
		}
	}
	h.ok(h.eng.PausePublisher(ctx(), "owner", "", "default", "chat"))
	kept("paused")
	if p := storedPublisher(h, "chat"); p == nil || !p.Paused || p.Revision != revision {
		t.Fatalf("paused publisher: %+v", p)
	}
	h.ok(h.eng.StartPlan(ctx(), "owner", "", "default", "I2"))
	refused(h, flow.CodeConflict, "publisher definition is no longer current", func() (flow.Result, error) {
		return h.eng.AdvancePublisher(loop, "operator", "default", "chat", position, h.eng.LastSeq(), nil)
	})
	wantEventTypes(t, h.ok(h.eng.PausePublisher(ctx(), "owner", "", "default", "chat")))
	h.ok(h.eng.ResumePublisher(ctx(), "owner", "", "default", "chat"))
	kept("resumed")
	every, batchSize := "1m", 10
	set := h.ok(h.eng.SetPublisher(ctx(), "owner", "", "default", "chat", flow.PublisherPatch{SourcePatch: flow.SourcePatch{Every: &every}, Batch: &batchSize}))
	wantEventTypes(t, set, flow.EvPublisherSet)
	kept("changed")
	wantEventTypes(t, h.ok(h.eng.SetPublisher(ctx(), "owner", "", "default", "chat", flow.PublisherPatch{Batch: &batchSize})))
	if p := storedPublisher(h, "chat"); p == nil || p.Paused || p.Every != "1m" || p.Batch != 10 || p.Revision != set.Events[0].Seq {
		t.Fatalf("changed publisher: %+v", p)
	}
	refused(h, flow.CodeConflict, "publisher definition is no longer current", func() (flow.Result, error) {
		return h.eng.AdvancePublisher(loop, "operator", "default", "chat", position, h.eng.LastSeq(), nil)
	})
	current := flow.WithLoopRevision(ctx(), "default", "chat", set.Events[0].Seq)
	h.ok(h.eng.AdvancePublisher(current, "operator", "default", "chat", position, position, json.RawMessage(`{"posted":2}`)))
	h.eng = h.reload()
	if seq, state := h.eng.Publisher("default", "chat"); seq != position || string(state) != `{"posted":2}` {
		t.Fatalf("replayed publisher state = %d %s", seq, state)
	}
	if p := storedPublisher(h, "chat"); p == nil || p.Every != "1m" || p.Batch != 10 {
		t.Fatalf("replayed publisher: %+v", p)
	}
	h.ok(h.eng.RemovePublisher(ctx(), "owner", "", "default", "chat"))
	if storedPublisher(h, "chat") != nil {
		t.Fatal("publisher not removed")
	}
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", chatPublisher("chat")))
	if seq, state := h.eng.Publisher("default", "chat"); seq != 0 || state != nil {
		t.Fatalf("re-added publisher kept the old position: %d %s", seq, state)
	}
	h.eng = h.reload()
	if seq, _ := h.eng.Publisher("default", "chat"); seq != 0 {
		t.Fatalf("replayed re-added publisher position = %d", seq)
	}
}

func TestStoredPublisherGitHubOwnerAndCredentials(t *testing.T) {
	h := publisherHarness(t)
	spec := chatPublisher("chat")
	spec.GitHubOwner = "example"
	refused(h, flow.CodeInvalid, "command chat does not set github_owner", func() (flow.Result, error) {
		return h.eng.AddPublisher(ctx(), "owner", "", "default", spec)
	})
	spec.GitHubOwner = ""
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", spec))
	owner := "example"
	refused(h, flow.CodeInvalid, "command chat does not set github_owner", func() (flow.Result, error) {
		return h.eng.SetPublisher(ctx(), "owner", "", "default", "chat", flow.PublisherPatch{GitHubOwner: &owner})
	})
	pinned := chatPublisher("pinned")
	pinned.Command = "pinned"
	for owner, want := range map[string]string{"other": "command pinned pins github_owner acme", "bad owner": "invalid github_owner"} {
		pinned.GitHubOwner = owner
		refused(h, flow.CodeInvalid, want, func() (flow.Result, error) { return h.eng.AddPublisher(ctx(), "owner", "", "default", pinned) })
	}
	for _, owner := range []string{"", "acme", "ACME"} {
		pinned.GitHubOwner = owner
		h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", pinned))
		h.ok(h.eng.RemovePublisher(ctx(), "owner", "", "default", "pinned"))
	}
	pinned.GitHubOwner = "acme"
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "default", pinned))
	if p := storedPublisher(h, "pinned"); p == nil || p.GitHubOwner != "acme" {
		t.Fatalf("stored owner: %+v", p)
	}
	secret := "ghp_" + strings.Repeat("a", 36)
	leaky := chatPublisher("leaky")
	leaky.Params = map[string]string{"channel": secret}
	before := h.eng.LastSeq()
	_, err := h.eng.AddPublisher(ctx(), "owner", "", "default", leaky)
	if flow.CodeOf(err) != flow.CodeInvalid || strings.Contains(err.Error(), secret) || h.eng.LastSeq() != before {
		t.Fatalf("credential-shaped parameter: %v", err)
	}
	for _, event := range h.eng.EventsAfter(0, 0) {
		if bytes.Contains(event.Data, []byte(secret)) {
			t.Fatal("credential reached the event log")
		}
	}
}

func TestStoredPublisherBlocksArchive(t *testing.T) {
	h := publisherHarness(t)
	h.ok(h.eng.CreateWorkstream(ctx(), "operator", "", "team", flow.PartialLimits{}))
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "team", "owner"))
	h.ok(h.eng.AddPublisher(ctx(), "owner", "", "team", chatPublisher("chat")))
	_, err := h.eng.ArchiveWorkstream(ctx(), "operator", "", "team")
	if flow.CodeOf(err) != flow.CodeConflict || !strings.Contains(err.Error(), "stored publishers") {
		t.Fatalf("archive with a stored publisher: %v", err)
	}
	h.ok(h.eng.RemovePublisher(ctx(), "owner", "", "team", "chat"))
	h.ok(h.eng.ArchiveWorkstream(ctx(), "operator", "", "team"))
}

func TestPreStoredPublisherLogReplaysUnchanged(t *testing.T) {
	file, err := os.Open("testdata/pre_stored_publisher.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	state := flow.NewState()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event flow.Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(event.Type, "workstream_publisher_") {
			t.Fatalf("fixture holds a new event type: %s", event.Type)
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(struct {
		State      *flow.State                     `json:"state"`
		Publishers map[string]flow.PublisherCursor `json:"publisher_cursors"`
	}{state, state.Publishers}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/pre_stored_publisher.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(got, '\n'), want) {
		t.Fatalf("old log replayed to a different state:\n%s", got)
	}
	if ws := state.Workstreams["default"]; ws == nil || len(ws.Publishers) != 0 || state.Publishers["default/board"].Seq == 0 {
		t.Fatalf("old log gained stored publishers or lost the file publisher cursor: %+v", ws)
	}
}
