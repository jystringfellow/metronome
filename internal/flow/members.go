package flow

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/jystringfellow/metronome/internal/githubapp"
)

const (
	EvMemberAdded   = "workstream_member_added"
	EvMemberRemoved = "workstream_member_removed"
)

type memberChange struct {
	Workstream string `json:"workstream"`
	Actor      string `json:"actor"`
}

type memberReplayKey struct{}

type memberOperation struct {
	change memberChange
	kind   string
}

func matchMemberReplay(ctx context.Context, actor string, event Event) bool {
	op, member := ctx.Value(memberReplayKey{}).(memberOperation)
	if event.Type != EvMemberAdded && event.Type != EvMemberRemoved {
		return !member
	}
	var change memberChange
	return member && event.Type == op.kind && actor == event.Actor && json.Unmarshal(event.Data, &change) == nil && change == op.change
}

func ValidMember(actor string) bool {
	return ValidIdentity(actor) && ValidActor(actor) && !HoldsRunToken(actor) && githubapp.Redact(actor) == actor
}

type MemberView struct {
	Actor   string `json:"actor"`
	File    bool   `json:"file"`
	Runtime bool   `json:"runtime"`
	Active  bool   `json:"active"`
	Reason  string `json:"reason"`
}

func memberCollision(st *State, cfg Config, actor string) string {
	if cfg.ServiceActors[actor] {
		return "reserved service identity"
	}
	for _, ws := range st.Workstreams {
		if ws.RunAs == actor {
			return "used as a workstream run_as identity"
		}
	}
	return ""
}

func (s *State) WorkstreamMembers(cfg Config, name string) []MemberView {
	file := cfg.Members[name]
	ws := s.Workstreams[name]
	if ws == nil {
		return []MemberView{}
	}
	actors := make(map[string]MemberView, len(file)+len(ws.RuntimeMembers))
	for _, actor := range file {
		actors[actor] = MemberView{Actor: actor, File: true}
	}
	for _, actor := range ws.RuntimeMembers {
		actors[actor] = MemberView{Actor: actor, File: actors[actor].File, Runtime: true}
	}
	out := make([]MemberView, 0, len(actors))
	for _, actor := range slices.Sorted(maps.Keys(actors)) {
		if !ValidMember(actor) || (cfg.SafeIdentity != nil && !cfg.SafeIdentity(actor)) {
			continue
		}
		view := actors[actor]
		view.Reason = memberCollision(s, cfg, actor)
		view.Active = view.Reason == ""
		out = append(out, view)
	}
	return out
}

func (e *Engine) AddMember(ctx context.Context, actor, requestID, name, member string) (Result, error) {
	return e.changeMember(ctx, actor, requestID, name, member, EvMemberAdded)
}

func (e *Engine) RemoveMember(ctx context.Context, actor, requestID, name, member string) (Result, error) {
	return e.changeMember(ctx, actor, requestID, name, member, EvMemberRemoved)
}

func (e *Engine) changeMember(ctx context.Context, actor, requestID, name, member, kind string) (Result, error) {
	change := memberChange{Workstream: name, Actor: member}
	ctx = context.WithValue(ctx, memberReplayKey{}, memberOperation{change: change, kind: kind})
	return e.manageChecked(ctx, actor, requestID, name, func() error {
		if !ValidMember(member) || (e.cfg.SafeIdentity != nil && !e.cfg.SafeIdentity(member)) {
			return fail(CodeInvalid, "invalid member identity")
		}
		if kind == EvMemberAdded {
			if reason := memberCollision(e.state, e.cfg, member); reason != "" {
				return fail(CodeInvalid, "cannot add member: %s", reason)
			}
		}
		return nil
	}, func(d *decider, ws *Workstream) error {
		inFile := slices.Contains(e.cfg.Members[name], member)
		inRuntime := slices.Contains(ws.RuntimeMembers, member)
		if kind == EvMemberAdded {
			if inRuntime {
				return nil
			}
			if inFile {
				d.note("member is already listed in the instance file")
			}
		} else if !inRuntime {
			if inFile {
				return fail(CodeConflict, "member is listed only in the instance file; remove it there")
			}
			return nil
		} else if inFile {
			d.note("the instance file still lists this member")
		}
		d.emit(kind, change)
		return nil
	})
}
