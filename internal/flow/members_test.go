package flow_test

import (
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestMemberMutationAndReplay(t *testing.T) {
	const secret = "opaque-connector-fixture"
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Members = map[string][]string{"example": {"file-only", "overlap"}}
		cfg.SafeIdentity = func(actor string) bool { return !strings.Contains(actor, secret) }
	})
	h.workstream("example", flow.PartialLimits{})
	h.workstream("team", flow.PartialLimits{})
	eng := h.eng
	result := h.ok(eng.AddMember(ctx(), "pat", "member-request", "example", "overlap"))
	wantEventTypes(t, result, flow.EvMemberAdded)
	wantNote(t, result, "member is already listed in the instance file")
	if !h.ok(eng.AddMember(ctx(), "pat", "member-request", "example", "overlap")).Duplicate {
		t.Fatal("exact replay was not a duplicate")
	}
	assertRejected := func(want flow.ErrorCode, result flow.Result, err error) {
		t.Helper()
		if flow.CodeOf(err) != want || len(result.Events)+len(result.Notes) != 0 {
			t.Fatalf("expected %s without events or notes, got %+v, %v", want, result, err)
		}
	}
	before := eng.LastSeq()
	for _, change := range []func(string, string, string) (flow.Result, error){
		func(who, id, actor string) (flow.Result, error) {
			return eng.AddMember(ctx(), who, id, "example", actor)
		},
		func(who, id, actor string) (flow.Result, error) {
			return eng.RemoveMember(ctx(), who, id, "example", actor)
		},
	} {
		for _, actor := range []string{"", " example", "example ", "example\tactor", "\xff", strings.Repeat("é", 101), secret, "mrt_R1_" + strings.Repeat("x", 43), "ghp_" + strings.Repeat("x", 30)} {
			result, err := change("pat", "member-request", actor)
			assertRejected(flow.CodeInvalid, result, err)
			if actor != "" && strings.Contains(err.Error(), actor) {
				t.Fatal("validation disclosed the refused identity")
			}
		}
		for _, who := range []string{"overlap", "unrelated"} {
			result, err := change(who, "member-request", "overlap")
			assertRejected(flow.CodeForbidden, result, err)
		}
	}
	result, err := eng.RemoveMember(ctx(), "pat", "member-request", "example", "overlap")
	assertRejected(flow.CodeConflict, result, err)
	result, err = eng.AddMember(ctx(), "pat", "member-request", "example", "different")
	assertRejected(flow.CodeConflict, result, err)
	result, err = eng.RemoveMember(ctx(), "pat", "", "example", "file-only")
	assertRejected(flow.CodeConflict, result, err)
	if eng.LastSeq() != before || eng.BoardActor("overlap") {
		t.Fatal("rejected writes changed history, or membership granted board access")
	}
	wantEventTypes(t, h.ok(eng.AddMember(ctx(), "pat", "", "example", "overlap")))
	wantEventTypes(t, h.ok(eng.RemoveMember(ctx(), "pat", "", "example", "absent")))
	active := func(want bool) {
		t.Helper()
		eng.View(func(state *flow.State) {
			views := state.WorkstreamMembers(eng.Config(), "example")
			if len(views) != 2 || !views[1].File || !views[1].Runtime || views[1].Active != want {
				t.Fatalf("member collision projection: %+v", views)
			}
		})
	}
	h.ok(eng.SetRunAs(ctx(), "pat", "", "team", "overlap"))
	active(false)
	h.ok(eng.SetRunAs(ctx(), "pat", "", "team", ""))
	active(true)
	h.ok(eng.SetRunAs(ctx(), "pat", "", "team", "overlap"))
	result = h.ok(eng.RemoveMember(ctx(), "pat", "", "example", "overlap"))
	wantEventTypes(t, result, flow.EvMemberRemoved)
	wantNote(t, result, "the instance file still lists this member")
}
