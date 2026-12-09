package flow

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/githubapp"
)

const (
	EvAccessRequested = "workstream_access_requested"
	EvAccessApproved  = "workstream_access_approved"
	EvAccessDeclined  = "workstream_access_declined"
	EvAccessWithdrawn = "workstream_access_withdrawn"
)

const (
	AccessPending   = "pending"
	AccessApproved  = "approved"
	AccessDeclined  = "declined"
	AccessWithdrawn = "withdrawn"

	AccessTextLimit         = 500
	AccessOpenPerPerson     = 3
	AccessOpenPerWorkstream = 20
	AccessDeclineCooldown   = 24 * time.Hour
)

// AccessRequest is a person's ask for collaborator access, addressed to the workstream's owners.
type AccessRequest struct {
	ID          string     `json:"id"`
	Workstream  string     `json:"workstream"`
	Requester   string     `json:"requester"`
	Message     string     `json:"message,omitempty"`
	Addressees  []string   `json:"addressees"`
	Status      string     `json:"status"`
	RequestedAt time.Time  `json:"requested_at"`
	DecidedBy   string     `json:"decided_by,omitempty"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

type accessRequested struct {
	AccessID   string   `json:"access_id"`
	Workstream string   `json:"workstream"`
	Requester  string   `json:"requester"`
	Message    string   `json:"message,omitempty"`
	Addressees []string `json:"addressees"`
}

type accessClosed struct {
	AccessID   string `json:"access_id"`
	Workstream string `json:"workstream"`
	Requester  string `json:"requester"`
	Reason     string `json:"reason,omitempty"`
}

func accessEvent(eventType string) bool {
	switch eventType {
	case EvAccessRequested, EvAccessApproved, EvAccessDeclined, EvAccessWithdrawn:
		return true
	}
	return false
}

func (s *State) applyAccess(e Event) error {
	if s.accessRequests == nil {
		s.accessRequests = map[string]*AccessRequest{}
	}
	if e.Type == EvAccessRequested {
		var p accessRequested
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		if s.Workstreams[p.Workstream] == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if p.AccessID == "" || s.accessRequests[p.AccessID] != nil {
			return fail(CodeConflict, "invalid or repeated access request %s", p.AccessID)
		}
		s.accessRequests[p.AccessID] = &AccessRequest{ID: p.AccessID, Workstream: p.Workstream, Requester: p.Requester, Message: p.Message,
			Addressees: slices.Clone(p.Addressees), Status: AccessPending, RequestedAt: e.At}
		return nil
	}
	var p accessClosed
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return err
	}
	request := s.accessRequests[p.AccessID]
	if request == nil {
		return errUnknown("access request", p.AccessID)
	}
	if request.Status != AccessPending {
		return fail(CodeConflict, "access request %s is %s", request.ID, request.Status)
	}
	switch e.Type {
	case EvAccessApproved:
		request.Status = AccessApproved
	case EvAccessDeclined:
		request.Status = AccessDeclined
	default:
		request.Status = AccessWithdrawn
	}
	at := e.At
	request.DecidedBy, request.DecidedAt, request.Reason = e.Actor, &at, p.Reason
	return nil
}

func accessNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "A"))
	return n
}

func (s *State) sortedAccessRequests(keep func(*AccessRequest) bool) []AccessRequest {
	out := []AccessRequest{}
	for _, request := range s.accessRequests {
		if keep(request) {
			copy := *request
			copy.Addressees = slices.Clone(request.Addressees)
			out = append(out, copy)
		}
	}
	slices.SortFunc(out, func(left, right AccessRequest) int { return cmp.Compare(accessNumber(left.ID), accessNumber(right.ID)) })
	return out
}

func canManageWorkstream(cfg Config, ws *Workstream, actor string) bool {
	return actor != "" && (cfg.isOperator(actor) || (ws != nil && slices.Contains(ws.Owners, actor)))
}

// CanDecideAccess reports whether actor may approve or decline access requests on the workstream.
func (s *State) CanDecideAccess(cfg Config, workstream, actor string) bool {
	return canManageWorkstream(cfg, s.Workstreams[workstream], actor)
}

// AccessRequestsFor lists every request on the workstream for its owners and operators, and only
// the viewer's own requests for anyone else.
func (s *State) AccessRequestsFor(cfg Config, workstream, viewer string) []AccessRequest {
	decide := s.CanDecideAccess(cfg, workstream, viewer)
	return s.sortedAccessRequests(func(request *AccessRequest) bool {
		return request.Workstream == workstream && (decide || (viewer != "" && request.Requester == viewer))
	})
}

// AccessSummary returns everyone with a recorded request on the workstream and how many are pending.
func (s *State) AccessSummary(workstream string) ([]string, int) {
	requesters, pending := []string{}, 0
	for _, request := range s.accessRequests {
		if request.Workstream == workstream {
			requesters = append(requesters, request.Requester)
			if request.Status == AccessPending {
				pending++
			}
		}
	}
	slices.Sort(requesters)
	return slices.Compact(requesters), pending
}

func (s *State) AccessRequest(id string) *AccessRequest {
	request := s.accessRequests[id]
	if request == nil {
		return nil
	}
	copy := *request
	copy.Addressees = slices.Clone(request.Addressees)
	return &copy
}

// CanSeeAccessText reports whether viewer may read the free text recorded on an access event.
func (s *State) CanSeeAccessText(cfg Config, id, viewer string) bool {
	request := s.accessRequests[id]
	return request != nil && viewer != "" && (request.Requester == viewer || s.CanDecideAccess(cfg, request.Workstream, viewer))
}

func validAccessText(field, text string) error {
	if len(text) > AccessTextLimit || !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return fail(CodeInvalid, "access request %s must be text of at most %d bytes", field, AccessTextLimit)
	}
	if HoldsRunToken(text) || githubapp.Redact(text) != text {
		return fail(CodeInvalid, "access request %s must not contain a credential", field)
	}
	return nil
}

func accessRetry(eventType, workstream, accessID string) func([]Event, string) bool {
	return func(prior []Event, actor string) bool {
		if len(prior) == 0 || prior[0].Type != eventType || prior[0].Actor != actor {
			return false
		}
		var data struct {
			AccessID   string `json:"access_id"`
			Workstream string `json:"workstream"`
		}
		return json.Unmarshal(prior[0].Data, &data) == nil && data.Workstream == workstream && (accessID == "" || data.AccessID == accessID)
	}
}

func refuseRunToken(ctx context.Context, what string) error {
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped || (AuthFrom(ctx) != nil && AuthFrom(ctx).RunToken != "") {
		return fail(CodeForbidden, "a run token cannot %s", what)
	}
	return nil
}

func (e *Engine) accessCommand(ctx context.Context, actor, requestID, workstream string, check commandCheck, fn func(*decider, *Workstream) error) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executeScoped(ctx, actor, requestID, workstream, false, proposalOp{}, &check, func(d *decider) error {
		return fn(d, d.s.Workstreams[workstream])
	})
}

// RequestAccess files a collaborator-access request for actor, who must hold no role on the workstream.
func (e *Engine) RequestAccess(ctx context.Context, actor, requestID, workstream, message string) (Result, error) {
	if err := refuseRunToken(ctx, "request workstream access"); err != nil {
		return Result{}, err
	}
	if e.cfg.SignIn && !isLocalLoop(ctx) && VerifiedAuth(ctx) == nil {
		return Result{}, fail(CodeUnauthenticated, "requesting workstream access requires a signed-in person")
	}
	message = strings.TrimSpace(message)
	check := commandCheck{
		matchRetry: accessRetry(EvAccessRequested, workstream, ""),
		precheck: func(st *State, actor string) error {
			ws := st.Workstreams[workstream]
			if ws == nil {
				return errUnknown("workstream", workstream)
			}
			if err := archivedConflict(ws); err != nil {
				return err
			}
			if !ValidMember(actor) || (e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(actor)) {
				return fail(CodeInvalid, "invalid requester identity")
			}
			if reason := memberCollision(st, e.cfg, actor); reason != "" {
				return fail(CodeInvalid, "cannot request access: %s", reason)
			}
			if canContribute(st, e.cfg, ws, actor) {
				return fail(CodeConflict, "%s already has a role on workstream %s", actor, workstream)
			}
			return validAccessText("message", message)
		},
	}
	return e.accessCommand(ctx, actor, requestID, workstream, check, func(d *decider, ws *Workstream) error {
		perPerson, perWorkstream := 0, 0
		var declined *AccessRequest
		for _, request := range d.s.accessRequests {
			if request.Requester == d.actor && request.Workstream == workstream {
				if request.Status == AccessPending {
					d.note("an access request to %s is already pending (%s)", workstream, request.ID)
					return nil
				}
				if request.Status == AccessDeclined && (declined == nil || request.DecidedAt.After(*declined.DecidedAt)) {
					declined = request
				}
			}
			if request.Status == AccessPending {
				if request.Requester == d.actor {
					perPerson++
				}
				if request.Workstream == workstream {
					perWorkstream++
				}
			}
		}
		if declined != nil {
			if until := declined.DecidedAt.Add(AccessDeclineCooldown); d.now.Before(until) {
				return fail(CodeConflict, "access request %s was declined; ask again after %s", declined.ID, until.UTC().Format(time.RFC3339))
			}
		}
		if perPerson >= AccessOpenPerPerson {
			return fail(CodeConflict, "%s already has %d open access requests; withdraw one or wait for a decision", d.actor, AccessOpenPerPerson)
		}
		if perWorkstream >= AccessOpenPerWorkstream {
			return fail(CodeConflict, "workstream %s already has %d open access requests; try again later", workstream, AccessOpenPerWorkstream)
		}
		addressees := slices.Clone(ws.Owners)
		slices.Sort(addressees)
		d.emit(EvAccessRequested, accessRequested{AccessID: fmt.Sprintf("A%d", len(d.s.accessRequests)+1), Workstream: workstream,
			Requester: d.actor, Message: message, Addressees: slices.Compact(addressees)})
		return nil
	})
}

func (e *Engine) ApproveAccess(ctx context.Context, actor, requestID, workstream, accessID, reason string) (Result, error) {
	return e.decideAccess(ctx, actor, requestID, workstream, accessID, reason, EvAccessApproved)
}

func (e *Engine) DeclineAccess(ctx context.Context, actor, requestID, workstream, accessID, reason string) (Result, error) {
	return e.decideAccess(ctx, actor, requestID, workstream, accessID, reason, EvAccessDeclined)
}

func (e *Engine) decideAccess(ctx context.Context, actor, requestID, workstream, accessID, reason, kind string) (Result, error) {
	if err := refuseRunToken(ctx, "decide an access request"); err != nil {
		return Result{}, err
	}
	reason = strings.TrimSpace(reason)
	check := commandCheck{
		matchRetry: accessRetry(kind, workstream, accessID),
		precheck: func(st *State, actor string) error {
			ws := st.Workstreams[workstream]
			if ws == nil {
				return errUnknown("workstream", workstream)
			}
			request := st.accessRequests[accessID]
			if request == nil || request.Workstream != workstream {
				return errUnknown("access request", accessID)
			}
			if request.Requester == actor {
				return fail(CodeForbidden, "a requester cannot decide their own access request")
			}
			if !canManageWorkstream(e.cfg, ws, actor) {
				return fail(CodeForbidden, "deciding an access request requires a workstream owner or operator")
			}
			if err := archivedConflict(ws); err != nil {
				return err
			}
			return validAccessText("reason", reason)
		},
	}
	return e.accessCommand(ctx, actor, requestID, workstream, check, func(d *decider, ws *Workstream) error {
		request := d.s.accessRequests[accessID]
		if request.Status != AccessPending {
			return fail(CodeConflict, "access request %s is %s", accessID, request.Status)
		}
		closed := accessClosed{AccessID: accessID, Workstream: workstream, Requester: request.Requester, Reason: reason}
		if kind == EvAccessDeclined {
			d.emit(kind, closed)
			return nil
		}
		if err := e.checkCollaboratorChange(request.Requester, EvCollaboratorAdded); err != nil {
			return err
		}
		d.emit(kind, closed)
		if !e.emitCollaboratorChange(d, ws, request.Requester, EvCollaboratorAdded) {
			d.note("%s is already a collaborator of %s", request.Requester, workstream)
		}
		return nil
	})
}

// WithdrawAccess lets the requester close their own pending request.
func (e *Engine) WithdrawAccess(ctx context.Context, actor, requestID, workstream, accessID string) (Result, error) {
	if err := refuseRunToken(ctx, "withdraw an access request"); err != nil {
		return Result{}, err
	}
	check := commandCheck{
		matchRetry: accessRetry(EvAccessWithdrawn, workstream, accessID),
		precheck: func(st *State, actor string) error {
			request := st.accessRequests[accessID]
			if st.Workstreams[workstream] == nil || request == nil || request.Workstream != workstream {
				return errUnknown("access request", accessID)
			}
			if request.Requester != actor {
				return fail(CodeForbidden, "only the requester can withdraw an access request")
			}
			return nil
		},
	}
	return e.accessCommand(ctx, actor, requestID, workstream, check, func(d *decider, _ *Workstream) error {
		request := d.s.accessRequests[accessID]
		if request.Status != AccessPending {
			return fail(CodeConflict, "access request %s is %s", accessID, request.Status)
		}
		d.emit(EvAccessWithdrawn, accessClosed{AccessID: accessID, Workstream: workstream, Requester: request.Requester})
		return nil
	})
}
