package flow

import (
	"context"
	"fmt"
	"slices"
	"time"
)

type PRRouted struct {
	PR    string   `json:"pr"`
	Head  string   `json:"head"`
	Base  string   `json:"base"`
	Teams []string `json:"teams"`
}

func (marker *PRRouted) Matches(head, base string) bool {
	return marker != nil && marker.Head == head && marker.Base == base
}

func (marker PRRouted) valid() bool {
	if !validTeamPRKey(marker.PR) || !ValidTeamNoticeHead(marker.Head) || !ValidTeamNoticeHead(marker.Base) || marker.Teams == nil || len(marker.Teams) > 10 {
		return false
	}
	seen := map[string]bool{}
	for _, team := range marker.Teams {
		if !ValidWorkstreamName(team) || seen[team] {
			return false
		}
		seen[team] = true
	}
	return true
}

type PRRouteObservation struct {
	PR      string    `json:"pr"`
	Head    string    `json:"head"`
	Base    string    `json:"base"`
	State   string    `json:"state"`
	Draft   bool      `json:"draft,omitempty"`
	ReachAt time.Time `json:"reach_at,omitzero"`
	Routed  *PRRouted `json:"pr_routed,omitempty"`
}

func (obs PRRouteObservation) end() prEnded {
	return prEnded{PR: obs.PR, Head: obs.Head, Base: obs.Base, State: obs.State, Draft: obs.Draft, ReachAt: obs.ReachAt, Staged: true}
}

func (e *Engine) ObservePRRoutes(ctx context.Context, actor string, observations []PRRouteObservation) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		if len(observations) < 1 || len(observations) > 100 {
			return fail(CodeInvalid, "record requires 1 to 100 PR route observations")
		}
		seen := map[string]bool{}
		for _, obs := range observations {
			pr, ok := d.s.prRegistry[obs.PR]
			if !ok || seen[obs.PR] || !validTeamPRKey(obs.PR) || !ValidTeamNoticeHead(obs.Head) || !ValidTeamNoticeHead(obs.Base) ||
				obs.State == "open" && (obs.Draft || !obs.ReachAt.IsZero()) || obs.State != "open" && !obs.end().valid() ||
				pr.withStagedEnd().EndState == TeamStageMerged && obs.State != TeamStageMerged ||
				obs.Routed != nil && (!obs.Routed.valid() || obs.Routed.PR != obs.PR || !obs.Routed.Matches(obs.Head, obs.Base)) {
				return fail(CodeInvalid, "invalid PR route observation")
			}
			if obs.Routed == nil && !pr.routed.Matches(obs.Head, obs.Base) {
				return fail(CodeInvalid, "PR route observation requires a matching marker")
			}
			seen[obs.PR] = true
		}
		for _, obs := range observations {
			pr := d.s.prRegistry[obs.PR]
			if obs.State == "open" {
				if pr.EndState == TeamStageClosed {
					d.emit(EvPRReopened, prReopened{PR: obs.PR})
				}
			} else if end := obs.end(); end.changes(pr) {
				d.emit(EvPREnded, end)
			}
			if obs.Routed != nil {
				marker := *obs.Routed
				marker.Teams = slices.Clone(marker.Teams)
				slices.Sort(marker.Teams)
				if !pr.routed.Matches(marker.Head, marker.Base) || !slices.Equal(pr.routed.Teams, marker.Teams) {
					d.emit(EvPRRouted, marker)
				}
			}
		}
		return nil
	})
}

func (s *State) applyPRRouted(event Event) error {
	var marker PRRouted
	if err := decodeTeamEvent(event.Data, &marker); err != nil {
		return err
	}
	pr, ok := s.prRegistry[marker.PR]
	if !ok || !marker.valid() {
		return fmt.Errorf("invalid pr_routed payload")
	}
	slices.Sort(marker.Teams)
	pr.routed = &marker
	s.prRegistry[marker.PR] = pr
	return nil
}
