package flow

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type PRObservation struct {
	Ref       string    `json:"ref"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (obs PRObservation) Terminal() bool {
	return obs.State == "MERGED" || obs.State == "CLOSED"
}

type PRObservationRequest struct {
	ItemID       string          `json:"item_id"`
	Check        int64           `json:"check"`
	Observations []PRObservation `json:"observations,omitempty"`
	Unknown      bool            `json:"unknown,omitempty"`
}

type prsObserved struct {
	ItemID   string          `json:"item_id"`
	Check    int64           `json:"check"`
	Observed []PRObservation `json:"observed,omitempty"`
	Unknown  bool            `json:"unknown,omitempty"`
}

func (it *Item) resetPRCheck() {
	it.PRCheck++
	it.PRObserved, it.PRUnknown = nil, false
}

func (it *Item) hasEarlierWork() bool {
	if !it.PRsComplete || it.Takeover == nil || it.PRUnknown || len(it.PRs) == 0 || len(it.PRObserved) != len(it.PRs) {
		return false
	}
	for _, ref := range it.PRs {
		if !slices.ContainsFunc(it.PRObserved, func(obs PRObservation) bool { return obs.Ref == ref && obs.Terminal() }) {
			return false
		}
	}
	return true
}

func (it *Item) checkPRObservation(itemID string, check int64) error {
	if it == nil {
		return errUnknown("item", itemID)
	}
	if it.Status != ItemReady || !it.PRsComplete || it.Takeover == nil {
		return fail(CodeConflict, "item %s must be ready with a complete set of taken PRs", itemID)
	}
	if check != it.PRCheck {
		return fail(CodeConflict, "item %s PR check is %d, not %d", itemID, it.PRCheck, check)
	}
	return nil
}

func (e *Engine) ObservePRs(ctx context.Context, actor, requestID string, req PRObservationRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		req.Observations = slices.Clone(req.Observations)
		for i := range req.Observations {
			req.Observations[i].Ref = d.s.canonicalLowerRef(req.Observations[i].Ref)
		}

		if d.runGrant.RunID != "" {
			return fail(CodeForbidden, "run tokens cannot observe pull requests")
		}
		it := d.s.Items[req.ItemID]
		if err := it.checkPRObservation(req.ItemID, req.Check); err != nil {
			return err
		}
		if req.Unknown {
			if !it.PRUnknown {
				d.emit(EvItemPRsObserved, prsObserved{ItemID: it.ID, Check: req.Check, Unknown: true})
			}
			return nil
		}
		if len(req.Observations) != len(it.PRs) {
			return fail(CodeInvalid, "item %s needs an observation for every PR", it.ID)
		}
		merged := make([]PRObservation, 0, len(it.PRs))
		seen := make(map[string]bool, len(it.PRs))
		for _, obs := range req.Observations {
			if seen[obs.Ref] || !slices.Contains(it.PRs, obs.Ref) || obs.UpdatedAt.IsZero() ||
				obs.State == "" || utf8.RuneCountInString(obs.State) > 20 || strings.ContainsFunc(obs.State, unicode.IsControl) {
				return fail(CodeInvalid, "item %s has an invalid PR observation for %q", it.ID, obs.Ref)
			}
			seen[obs.Ref] = true
			obs.State, obs.UpdatedAt = strings.ToUpper(obs.State), obs.UpdatedAt.UTC()
			if index := slices.IndexFunc(it.PRObserved, func(old PRObservation) bool { return old.Ref == obs.Ref }); index >= 0 {
				old := it.PRObserved[index]
				if old.UpdatedAt.After(obs.UpdatedAt) || (old.UpdatedAt.Equal(obs.UpdatedAt) && obs.Terminal()) {
					obs = old
				}
			}
			merged = append(merged, obs)
		}
		slices.SortFunc(merged, func(left, right PRObservation) int { return strings.Compare(left.Ref, right.Ref) })
		if it.PRUnknown || !slices.EqualFunc(merged, it.PRObserved, func(left, right PRObservation) bool {
			return left.Ref == right.Ref && left.State == right.State && left.UpdatedAt.Equal(right.UpdatedAt)
		}) {
			d.emit(EvItemPRsObserved, prsObserved{ItemID: it.ID, Check: req.Check, Observed: merged})
		}
		return nil
	})
}
