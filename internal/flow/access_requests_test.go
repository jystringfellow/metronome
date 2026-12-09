package flow_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func accessHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.SignIn = true })
	h.workstream("example", flow.PartialLimits{})
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "example", "pat"))
	return h
}

func (h *harness) accessRequests(viewer string) []flow.AccessRequest {
	var out []flow.AccessRequest
	h.eng.View(func(st *flow.State) { out = st.AccessRequestsFor(h.eng.Config(), "example", viewer) })
	return out
}

func (h *harness) request(actor, requestID, message string) (flow.Result, error) {
	return h.eng.RequestAccess(flow.WithAuth(ctx(), "https://issuer.example.com", actor+"-sub"), actor, requestID, "example", message)
}

func (h *harness) refuse(code flow.ErrorCode, call func() (flow.Result, error)) error {
	h.t.Helper()
	before := h.eng.LastSeq()
	result, err := call()
	if flow.CodeOf(err) != code || len(result.Events) != 0 || h.eng.LastSeq() != before {
		h.t.Fatalf("got %+v, %v; want %s without writes", result, err, code)
	}
	return err
}

func TestAccessRequestFileApproveAndReplay(t *testing.T) {
	h := accessHarness(t)
	result := h.ok(h.request("reader", "ask", "I would like to help with reviews."))
	wantEventTypes(t, result, flow.EvAccessRequested)
	if !h.ok(h.request("reader", "ask", "I would like to help with reviews.")).Duplicate {
		t.Fatal("exact retry was not a duplicate")
	}
	again := h.ok(h.request("reader", "again", "Asking twice."))
	wantEventTypes(t, again)
	if len(again.Notes) != 1 || !strings.Contains(again.Notes[0], "already pending") {
		t.Fatalf("second request notes = %v", again.Notes)
	}
	requests := h.accessRequests("pat")
	if len(requests) != 1 {
		t.Fatalf("owner sees %d requests, want one ask", len(requests))
	}
	request := requests[0]
	if request.ID != "A1" || request.Requester != "reader" || request.Status != flow.AccessPending || request.Message != "I would like to help with reviews." ||
		!reflect.DeepEqual(request.Addressees, []string{"pat"}) {
		t.Fatalf("request = %+v", request)
	}
	h.eng.View(func(st *flow.State) {
		if !st.CanDecideAccess(h.eng.Config(), "example", "pat") || !st.CanDecideAccess(h.eng.Config(), "example", "operator") || st.CanDecideAccess(h.eng.Config(), "example", "reader") {
			t.Fatal("owners and operators must be the deciders")
		}
	})
	if mine := h.accessRequests("reader"); len(mine) != 1 || mine[0].Status != flow.AccessPending {
		t.Fatalf("requester sees %+v", mine)
	}
	if other := h.accessRequests("stranger"); len(other) != 0 {
		t.Fatalf("stranger sees %+v", other)
	}
	if operator := h.accessRequests("operator"); len(operator) != 1 {
		t.Fatalf("operator sees %+v", operator)
	}

	approved := h.ok(h.eng.ApproveAccess(ctx(), "pat", "approve", "example", "A1", ""))
	wantEventTypes(t, approved, flow.EvAccessApproved, flow.EvCollaboratorAdded)
	if !h.ok(h.eng.ApproveAccess(ctx(), "pat", "approve", "example", "A1", "")).Duplicate {
		t.Fatal("approval retry was not a duplicate")
	}
	h.eng.View(func(st *flow.State) {
		if !st.IsActiveCollaborator(h.eng.Config(), "example", "reader") {
			t.Fatal("approval did not add the collaborator")
		}
	})
	if mine := h.accessRequests("reader"); mine[0].Status != flow.AccessApproved || mine[0].DecidedBy != "pat" {
		t.Fatalf("requester sees %+v", mine)
	}
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "operator", "", "example", "A1", "") })
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.eng.DeclineAccess(ctx(), "operator", "", "example", "A1", "") })
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.request("reader", "", "Again") })

	h.ok(h.request("kim", "kim-ask", ""))
	declined := h.ok(h.eng.DeclineAccess(ctx(), "operator", "decline", "example", "A2", "Not this quarter."))
	wantEventTypes(t, declined, flow.EvAccessDeclined)
	h.ok(h.request("lee", "lee-ask", ""))
	wantEventTypes(t, h.ok(h.eng.WithdrawAccess(ctx(), "lee", "withdraw", "example", "A3")), flow.EvAccessWithdrawn)
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.eng.WithdrawAccess(ctx(), "lee", "", "example", "A3") })
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.eng.WithdrawAccess(ctx(), "kim", "", "example", "A2") })

	want := h.accessRequests("operator")
	if got := []string{want[0].Status, want[1].Status, want[2].Status}; !reflect.DeepEqual(got, []string{flow.AccessApproved, flow.AccessDeclined, flow.AccessWithdrawn}) ||
		want[1].Reason != "Not this quarter." || want[1].DecidedBy != "operator" {
		t.Fatalf("statuses = %v (%+v)", got, want)
	}
	h.eng = h.reload()
	if got := h.accessRequests("operator"); !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed %+v, want %+v", got, want)
	}
	h.eng.View(func(st *flow.State) {
		if !reflect.DeepEqual(st.ActiveCollaborators(h.eng.Config(), "example"), []string{"reader"}) {
			t.Fatal("replay lost the approved collaborator")
		}
	})
}

func TestAccessRequestRefusesBadRequests(t *testing.T) {
	h := accessHarness(t)
	h.refuse(flow.CodeUnauthenticated, func() (flow.Result, error) { return h.eng.RequestAccess(ctx(), "reader", "", "example", "") })
	h.refuse(flow.CodeInvalid, func() (flow.Result, error) {
		return h.request("reader", "", strings.Repeat("x", flow.AccessTextLimit+1))
	})
	h.refuse(flow.CodeInvalid, func() (flow.Result, error) {
		return h.request("reader", "", "my token is ghp_"+strings.Repeat("x", 36))
	})
	h.refuse(flow.CodeInvalid, func() (flow.Result, error) { return h.request("reader", "", "bell \a") })
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.request("pat", "", "") })
	h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.request("operator", "", "") })
	h.refuse(flow.CodeNotFound, func() (flow.Result, error) {
		return h.eng.RequestAccess(flow.WithAuth(ctx(), "https://issuer.example.com", "reader-sub"), "reader", "", "absent", "")
	})
	h.ok(h.request("reader", "", strings.Repeat("x", flow.AccessTextLimit)))
	h.refuse(flow.CodeInvalid, func() (flow.Result, error) {
		return h.eng.DeclineAccess(ctx(), "pat", "", "example", "A1", "ghp_"+strings.Repeat("y", 36))
	})
	h.refuse(flow.CodeNotFound, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "pat", "", "example", "A9", "") })
	h.refuse(flow.CodeNotFound, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "pat", "", "default", "A1", "") })
}

func TestAccessRequesterCannotDecideOwnRequest(t *testing.T) {
	h := accessHarness(t)
	h.ok(h.request("reader", "", ""))
	h.ok(h.eng.AddOwner(ctx(), "operator", "", "example", "reader"))
	if err := h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "reader", "", "example", "A1", "") }); !strings.Contains(err.Error(), "own access request") {
		t.Fatal(err)
	}
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.DeclineAccess(ctx(), "reader", "", "example", "A1", "") })
}

func TestAccessCollaboratorCannotDecide(t *testing.T) {
	h := accessHarness(t)
	h.ok(h.eng.AddCollaborator(ctx(), "pat", "", "example", "sam"))
	h.ok(h.request("reader", "", ""))
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "sam", "", "example", "A1", "") })
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.DeclineAccess(ctx(), "sam", "", "example", "A1", "") })
}

func TestAccessPersonWithoutRoleCannotDecide(t *testing.T) {
	h := accessHarness(t)
	h.ok(h.request("reader", "", ""))
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.ApproveAccess(ctx(), "stranger", "", "example", "A1", "") })
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.DeclineAccess(ctx(), "stranger", "", "example", "A1", "") })
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.WithdrawAccess(ctx(), "stranger", "", "example", "A1") })
}

func TestAccessRunTokenCannotFileOrDecide(t *testing.T) {
	h := accessHarness(t)
	run := flow.WithRunGrant(flow.WithAuth(ctx(), "https://issuer.example.com", "reader-sub"), flow.RunGrant{})
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) { return h.eng.RequestAccess(run, "reader", "", "example", "") })
	h.ok(h.request("reader", "", ""))
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) {
		return h.eng.ApproveAccess(flow.WithRunGrant(ctx(), flow.RunGrant{}), "pat", "", "example", "A1", "")
	})
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) {
		return h.eng.DeclineAccess(flow.WithRunGrant(ctx(), flow.RunGrant{}), "pat", "", "example", "A1", "")
	})
	h.refuse(flow.CodeForbidden, func() (flow.Result, error) {
		return h.eng.WithdrawAccess(flow.WithRunGrant(ctx(), flow.RunGrant{}), "reader", "", "example", "A1")
	})
}

func TestAccessRequestLimits(t *testing.T) {
	t.Run("per person", func(t *testing.T) {
		h := accessHarness(t)
		for i := 1; i <= flow.AccessOpenPerPerson+1; i++ {
			name := fmt.Sprintf("team-%d", i)
			h.workstream(name, flow.PartialLimits{})
			if i <= flow.AccessOpenPerPerson {
				h.ok(h.eng.RequestAccess(flow.WithAuth(ctx(), "https://issuer.example.com", "reader-sub"), "reader", "", name, ""))
			}
		}
		last := fmt.Sprintf("team-%d", flow.AccessOpenPerPerson+1)
		auth := flow.WithAuth(ctx(), "https://issuer.example.com", "reader-sub")
		h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.eng.RequestAccess(auth, "reader", "", last, "") })
		h.ok(h.eng.WithdrawAccess(ctx(), "reader", "", "team-1", "A1"))
		wantEventTypes(t, h.ok(h.eng.RequestAccess(auth, "reader", "", last, "")), flow.EvAccessRequested)
	})
	t.Run("per workstream", func(t *testing.T) {
		h := accessHarness(t)
		for i := 1; i <= flow.AccessOpenPerWorkstream; i++ {
			h.ok(h.request(fmt.Sprintf("person-%d", i), "", ""))
		}
		h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.request("one-too-many", "", "") })
		h.ok(h.eng.DeclineAccess(ctx(), "pat", "", "example", "A1", ""))
		wantEventTypes(t, h.ok(h.request("one-too-many", "", "")), flow.EvAccessRequested)
	})
	t.Run("cooldown after decline", func(t *testing.T) {
		h := accessHarness(t)
		h.ok(h.request("reader", "", ""))
		h.ok(h.eng.DeclineAccess(ctx(), "pat", "", "example", "A1", "Not yet."))
		h.clock.advance(flow.AccessDeclineCooldown - time.Minute)
		h.refuse(flow.CodeConflict, func() (flow.Result, error) { return h.request("reader", "", "") })
		h.clock.advance(time.Minute)
		wantEventTypes(t, h.ok(h.request("reader", "", "")), flow.EvAccessRequested)
		h.ok(h.eng.WithdrawAccess(ctx(), "reader", "", "example", "A2"))
		wantEventTypes(t, h.ok(h.request("reader", "", "")), flow.EvAccessRequested)
	})
}
