package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func proposalVerified(r *http.Request) bool {
	return r.Context().Value(localRequest{}) != true && flow.VerifiedAuth(r.Context()) != nil
}

func verifiedOnly(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !proposalVerified(r) {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "proposals need a verified sign-in"})
			return
		}
		handler(w, r)
	}
}

type proposalReason struct {
	Reason string `json:"reason,omitempty"`
}

func (s *server) registerProposals(mux *routeMux) {
	mux.HandleFunc("POST /v1/proposals", verifiedOnly(command(func(r *http.Request, c call, req flow.ProposalRequest) (flow.Result, error) {
		return s.eng.ProposeAction(r.Context(), c.actor, c.requestID, req)
	})))
	mux.HandleFunc("GET /v1/proposals", verifiedOnly(s.listProposals))
	mux.HandleFunc("GET /v1/proposals/{id}", verifiedOnly(s.showProposal))
	mux.HandleFunc("POST /v1/proposals/{id}/confirm", verifiedOnly(command(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return s.eng.ConfirmAction(r.Context(), c.actor, c.requestID, r.PathValue("id"))
	})))
	mux.HandleFunc("POST /v1/proposals/{id}/decline", verifiedOnly(command(func(r *http.Request, c call, req proposalReason) (flow.Result, error) {
		id := r.PathValue("id")
		if _, board := r.Context().Value(boardSessionKey{}).(boardSession); board {
			var addressee bool
			s.eng.View(func(st *flow.State) {
				proposal := st.Proposal(id)
				addressee = proposal != nil && proposal.Addressee == c.actor
			})
			if !addressee {
				return flow.Result{}, &flow.Error{Code: flow.CodeForbidden, Message: "only the addressee can decline from the board"}
			}
		}
		return s.eng.DeclineAction(r.Context(), c.actor, c.requestID, id, req.Reason)
	})))
	mux.HandleFunc("POST /v1/proposals/{id}/withdraw", verifiedOnly(command(func(r *http.Request, c call, req proposalReason) (flow.Result, error) {
		return s.eng.WithdrawAction(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Reason)
	})))
}

func proposalView(st *flow.State, p *flow.Proposal, actor string, now time.Time) flow.Proposal {
	view := *p
	view.Status, view.StaleReason = st.ProposalStatus(p, now)
	if !p.IsParty(actor) {
		view.Args, view.Note, view.Reason, view.Redacted = nil, "", "", true
	}
	return view
}

func (s *server) listProposals(w http.ResponseWriter, r *http.Request) {
	actor := r.Header.Get(HeaderActor)
	all := r.URL.Query().Get("all") == "1"
	if all && !slices.Contains(s.eng.Config().Operators, actor) {
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "only operators can list every proposal"})
		return
	}
	views := []flow.Proposal{}
	now := s.eng.Now()
	s.eng.View(func(st *flow.State) {
		var proposals []*flow.Proposal
		if all {
			proposals = st.AllProposals()
		} else {
			proposals = st.ProposalsFor(actor)
		}
		for _, proposal := range proposals {
			views = append(views, proposalView(st, proposal, actor, now))
		}
	})
	writeJSON(w, http.StatusOK, views)
}

func (s *server) showProposal(w http.ResponseWriter, r *http.Request) {
	id, actor := r.PathValue("id"), r.Header.Get(HeaderActor)
	operator := slices.Contains(s.eng.Config().Operators, actor)
	var view struct {
		flow.Proposal
		Target *proposalTarget `json:"target,omitempty"`
	}
	now := s.eng.Now()
	s.eng.View(func(st *flow.State) {
		p := st.Proposal(id)
		if p != nil && (p.IsParty(actor) || operator) {
			view.Proposal = proposalView(st, p, actor, now)
			if !view.Redacted && view.Status == "pending" {
				view.Target = &proposalTarget{Question: st.Flags[p.FlagID].Question}
				if p.Kind == flow.ProposalPlanApprove {
					item := st.Items[p.ItemID]
					view.Target.Slices = item.Proposal
					view.Target.Decisions = item.ProposalDecisions
				}
			}
		}
	})
	if view.ID == "" {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown proposal " + id})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type proposalTarget struct {
	Question  string              `json:"question"`
	Slices    []flow.SliceSpec    `json:"slices,omitempty"`
	Decisions []flow.PlanDecision `json:"decisions,omitempty"`
}

func (s *server) redactProposalEvents(r *http.Request, events []flow.Event) error {
	verified, actor := proposalVerified(r), r.Header.Get(HeaderActor)
	var err error
	s.eng.View(func(st *flow.State) {
		for index, ev := range events {
			if ev.Type == flow.EvSlackDelivery || ev.Type == flow.EvSlackAskMessage || ev.Type == flow.EvSlackDigestSent {
				events[index].ID = fmt.Sprintf("redacted-slack-%d", ev.Seq)
				events[index].Data = json.RawMessage(`{"redacted":true}`)
				continue
			}
			if ev.Type == flow.EvPersonSettingSet && (!verified || ev.Actor != actor) {
				events[index].Data = json.RawMessage(`{"redacted":true}`)
				continue
			}
			if ev.Type == flow.EvAccessRequested || ev.Type == flow.EvAccessApproved || ev.Type == flow.EvAccessDeclined || ev.Type == flow.EvAccessWithdrawn {
				var data map[string]json.RawMessage
				if err = json.Unmarshal(ev.Data, &data); err != nil {
					return
				}
				var id string
				_ = json.Unmarshal(data["access_id"], &id)
				if verified && st.CanSeeAccessText(s.eng.Config(), id, actor) {
					continue
				}
				delete(data, "message")
				delete(data, "reason")
				if events[index].Data, err = json.Marshal(data); err != nil {
					return
				}
				continue
			}
			p := st.ProposalForEvent(ev.ID)
			if p == nil && !verified && (ev.Type == flow.EvPlanApproved || ev.Type == flow.EvAmendApproved || ev.Type == flow.EvFlagResolved) {
				var data map[string]json.RawMessage
				if err = json.Unmarshal(ev.Data, &data); err != nil {
					return
				}
				if string(data["via"]) == `"slack"` {
					delete(data, "slack_team_id")
					delete(data, "slack_user_id")
					events[index].Data, err = json.Marshal(data)
					if err != nil {
						return
					}
				}
			}
			if p == nil || (verified && p.IsParty(actor)) {
				continue
			}
			events[index].Data, err = redactProposalEvent(ev, p)
			if err != nil {
				return
			}
		}
	})
	return err
}

func redactProposalEvent(ev flow.Event, p *flow.Proposal) (json.RawMessage, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		return nil, err
	}
	switch ev.Type {
	case flow.EvActionConfirmed:
		if _, exists := data["via"]; !exists {
			return ev.Data, nil
		}
	case flow.EvActionProposed, flow.EvActionClosed:
		delete(data, "args")
		delete(data, "note")
		delete(data, "reason")
	case flow.EvFlagResolved, flow.EvPlanApproved:
		delete(data, "answer")
		delete(data, "confirmed_tier")
		for key, value := range map[string]string{
			"proposal_id": p.ID, "kind": p.Kind, "addressee": p.Addressee, "item_id": p.ItemID, "flag_id": p.FlagID,
		} {
			if _, exists := data[key]; !exists {
				data[key], _ = json.Marshal(value)
			}
		}
	default:
		return ev.Data, nil
	}
	delete(data, "via")
	delete(data, "slack_team_id")
	delete(data, "slack_user_id")
	data["redacted"] = json.RawMessage("true")
	return json.Marshal(data)
}
