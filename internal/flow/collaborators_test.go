package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestCollaboratorsEligibilityAndReplay(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.SafeIdentity = func(actor string) bool { return !strings.Contains(actor, "opaque-example") }
	})
	h.workstream("example", flow.PartialLimits{})
	h.workstream("team", flow.PartialLimits{})
	h.ok(h.eng.SeedCollaborators(ctx(), "instance", map[string][]string{"example": {"sam", "lee", "sam"}, "team": {}}))
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "add", "example", "pat"))
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "remove", "example", "lee"))
	h.eng = h.reload()
	check := func(want []string) {
		t.Helper()
		h.eng.View(func(st *flow.State) {
			got := st.ActiveCollaborators(h.eng.Config(), "example")
			if !reflect.DeepEqual(got, want) || !st.Workstreams["example"].CollaboratorsSeeded || !st.Workstreams["team"].CollaboratorsSeeded {
				t.Fatalf("got %v, want %v", got, want)
			}
			for _, actor := range []string{"pat", "sam", "lee"} {
				if st.IsActiveCollaborator(h.eng.Config(), "example", actor) != contains(want, actor) {
					t.Fatal("projection disagrees")
				}
			}
			if len(got) > 0 {
				got[0] = "changed"
				if st.Workstreams["example"].Collaborators[0] == "changed" {
					t.Fatal("aliased projection")
				}
			}
		})
	}
	check([]string{"pat", "sam"})
	if !h.ok(h.eng.AddCollaborator(ctx(), "pat", "add", "example", "pat")).Duplicate || !h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "remove", "example", "lee")).Duplicate {
		t.Fatal("missing replay")
	}
	h.ok(h.eng.SeedCollaborators(ctx(), "instance", map[string][]string{"example": {"lee"}}))
	check([]string{"pat", "sam"})
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "team", "sam"))
	check([]string{"pat"})
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "team", ""))
	check([]string{"pat", "sam"})
	h.ok(h.eng.SetRunAs(ctx(), "pat", "", "team", "sam"))
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "example", "sam"))
	check([]string{"pat"})
	h.cfg.ServiceActors = map[string]bool{"pat": true}
	h.eng = h.reload()
	check([]string{})
	h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "example", "pat"))
	h.cfg.ServiceActors = nil
	h.eng = h.reload()
	check([]string{})
}

func contains(values []string, value string) bool {
	for _, entry := range values {
		if entry == value {
			return true
		}
	}
	return false
}

func TestCollaboratorRefusalsAndReplayScope(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.ServiceActors = map[string]bool{"service": true}
		cfg.SafeIdentity = func(actor string) bool { return !strings.Contains(actor, "opaque-example") }
	})
	h.workstream("example", flow.PartialLimits{})
	h.workstream("team", flow.PartialLimits{})
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "add", "example", "sam"))
	h.ok(h.eng.AddMember(ctx(), "pat", "member", "example", "sam"))
	before := h.eng.LastSeq()
	reject := func(want flow.ErrorCode, result flow.Result, err error) {
		t.Helper()
		if flow.CodeOf(err) != want || len(result.Events) != 0 || h.eng.LastSeq() != before {
			t.Fatalf("got %+v, %v; want %s without writes", result, err, want)
		}
	}
	for _, target := range []string{"", " bad", "\xff", "ghp_" + strings.Repeat("x", 36), "person-opaque-example"} {
		result, err := h.eng.AddCollaborator(ctx(), "pat", "", "example", target)
		reject(flow.CodeInvalid, result, err)
		if target != "" && strings.Contains(err.Error(), target) {
			t.Fatal("target leaked")
		}
		result, err = h.eng.RemoveCollaborator(ctx(), "pat", "", "example", target)
		reject(flow.CodeInvalid, result, err)
	}
	result, err := h.eng.AddCollaborator(ctx(), "pat", "", "example", "service")
	reject(flow.CodeInvalid, result, err)
	for _, actor := range []string{"sam", "stranger"} {
		result, err = h.eng.AddCollaborator(ctx(), actor, "add", "example", "sam")
		reject(flow.CodeForbidden, result, err)
	}
	for _, attempt := range []struct{ action, ws, target, key string }{
		{"remove", "example", "sam", "add"}, {"add", "team", "sam", "add"}, {"add", "example", "lee", "add"}, {"add", "example", "sam", "member"},
	} {
		fn := h.eng.AddCollaborator
		if attempt.action == "remove" {
			fn = h.eng.RemoveCollaborator
		}
		result, err = fn(ctx(), "pat", attempt.key, attempt.ws, attempt.target)
		want := flow.CodeConflict
		if attempt.ws == "team" {
			want = flow.CodeForbidden
		}
		reject(want, result, err)
	}
	result, err = h.eng.AddMember(ctx(), "pat", "add", "example", "sam")
	reject(flow.CodeConflict, result, err)
	result, err = h.eng.SetRunAs(ctx(), "pat", "add", "example", "")
	reject(flow.CodeConflict, result, err)
	result, err = h.eng.AddCollaborator(flow.WithRunGrant(ctx(), flow.RunGrant{}), "pat", "", "example", "sam")
	reject(flow.CodeForbidden, result, err)
	h.eng = h.reload()
	result, err = h.eng.RemoveCollaborator(ctx(), "pat", "add", "example", "sam")
	reject(flow.CodeConflict, result, err)
	wantEventTypes(t, h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "example", "sam")))
	wantEventTypes(t, h.ok(h.eng.RemoveCollaborator(ctx(), "pat", "", "example", "absent")))
}

func TestCollaboratorEventSetAndSeedAtomicity(t *testing.T) {
	st := flow.NewState()
	for index, raw := range []struct{ kind, data string }{
		{flow.EvCollaboratorsSeeded, `{"workstream":"default","collaborators":["sam","lee","sam"]}`},
		{flow.EvCollaboratorAdded, `{"workstream":"default","actor":"lee"}`},
		{flow.EvCollaboratorRemoved, `{"workstream":"default","actor":"sam"}`},
	} {
		if err := st.Apply(flow.Event{Seq: int64(index + 1), Type: raw.kind, Data: json.RawMessage(raw.data)}); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(st.Workstreams["default"].Collaborators, []string{"lee"}) {
		t.Fatal(st.Workstreams["default"].Collaborators)
	}
	h := newHarness(t, nil)
	h.workstream("example", flow.PartialLimits{})
	before := h.eng.LastSeq()
	if _, err := h.eng.SeedCollaborators(ctx(), "instance", map[string][]string{"default": {"sam"}, "example": {" bad"}}); flow.CodeOf(err) != flow.CodeInvalid || h.eng.LastSeq() != before {
		t.Fatal("partial seed", err)
	}
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "example", "sam"))
	h.cfg.SafeIdentity = func(string) bool { return false }
	h.eng = h.reload()
	h.eng.View(func(st *flow.State) {
		if len(st.ActiveCollaborators(h.eng.Config(), "example")) != 0 || len(st.Workstreams["example"].Collaborators) != 1 {
			t.Fatal("unsafe projection changed storage")
		}
	})
}

func TestWorkstreamCreationPolicy(t *testing.T) {
	for _, signIn := range []bool{false, true} {
		cfg := flow.DefaultConfig()
		cfg.SignIn = signIn
		cfg.Operators = []string{"ops"}
		cfg.WorkstreamCreation = "operators"
		eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = eng.CreateWorkstream(t.Context(), "sam", "", "team", flow.PartialLimits{}); flow.CodeOf(err) != flow.CodeForbidden || !strings.Contains(err.Error(), "operator") || eng.LastSeq() != 0 {
			t.Fatal(err)
		}
		for _, test := range []struct {
			actor, name string
			startup     bool
		}{{"ops", "team", false}, {"service", "startup", true}} {
			context := t.Context()
			if test.startup {
				context = flow.WithInstanceConfig(context)
			}
			if _, err = eng.CreateWorkstream(context, test.actor, "", test.name, flow.PartialLimits{}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = eng.CreateWorkstream(flow.WithRunGrant(flow.WithInstanceConfig(t.Context()), flow.RunGrant{}), "ops", "", "run", flow.PartialLimits{}); flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatal(err)
		}
	}
	for _, policy := range []string{"", "anyone", "operators", "unknown", " anyone"} {
		cfg := flow.DefaultConfig()
		cfg.WorkstreamCreation = policy
		eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
		valid := policy == "" || policy == "anyone" || policy == "operators"
		if (err == nil) != valid {
			t.Fatal(policy, err)
		}
		if valid && policy != "operators" {
			if _, err = eng.CreateWorkstream(t.Context(), "sam", "", "team", flow.PartialLimits{}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
