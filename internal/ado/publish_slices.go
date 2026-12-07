package ado

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type slicePublisher struct {
	az            AZ
	ctx           context.Context
	o             PublishOptions
	state         publishState
	durable       publishState
	types         workItemTypes
	out, notes    io.Writer
	hold          bool
	counts        map[string]int
	failed        map[string]bool
	preflightDone bool
	preflightCode string
}

func lifecycle(t string) bool {
	return t == flow.TransitionSliceCreated || t == flow.TransitionSliceUpdated || t == flow.TransitionSliceSuperseded
}
func (o PublishOptions) mirrored(r flow.Transition) bool {
	cutover := o.SliceSince
	if o.ServerCutover {
		cutover = r.SliceCutover
	}
	return r.SliceID != "" && r.SliceCreatedSeq > cutover
}
func workFor(r flow.Transition) sliceWork {
	return sliceWork{Ref: r.Ref, ItemID: r.ItemID, SliceID: r.SliceID, Gen: r.PlanGen, Created: r.SliceCreatedSeq, Adopted: r.AdoptedSeq}
}

func (az AZ) publishSlices(ctx context.Context, o PublishOptions, state publishState, input io.Reader, out, notes io.Writer) error {
	if o.StateFile == "" {
		return fmt.Errorf("--slice-type requires METRONOME_PUBLISHER_STATE")
	}
	if !ValidSliceType(o.SliceType) || o.ServerCutover == o.SliceSinceSet || o.SliceSince < 0 || o.MaxChildrenPerItem < 0 {
		return fmt.Errorf("--slice-type requires exactly one of --server-cutover and --slice-since and a positive cap")
	}
	if o.MaxChildrenPerItem == 0 {
		o.MaxChildrenPerItem = 10
	}
	if err := ValidateBoardURL(o.BoardURL); err != nil {
		return err
	}
	var records []flow.Transition
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var r flow.Transition
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			return fmt.Errorf("transition: %w", err)
		}
		if r.Seq <= 0 || r.ItemID == "" || r.Ref == "" || r.Transition == "" {
			return fmt.Errorf("transition needs seq, item_id, ref and transition")
		}
		if r.SliceID != "" || lifecycle(r.Transition) {
			if !validSliceID(r.SliceID) {
				return fmt.Errorf("invalid SliceID")
			}
			if r.PlanGen <= 0 || r.SliceCreatedSeq <= 0 {
				return fmt.Errorf("slice metadata requires --slice-lifecycle")
			}
			if o.ServerCutover && r.SliceCutover <= 0 {
				return fmt.Errorf("--server-cutover requires positive slice cutover from --slice-lifecycle")
			}
		}
		if github.KnownTransition(r.Transition) || lifecycle(r.Transition) {
			records = append(records, r)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	config := o.Config
	if !o.ConfigSet && config == "" {
		config = o.SliceType
	}
	if state.SliceType != o.SliceType || state.Config != config {
		// An empty tracking envelope can still carry this round's completed creates.
		var round *sliceRound
		if state.SliceType == "" && state.Config == "" && state.MetronomeHealth == nil && len(state.Slices)+len(state.Pending)+len(state.Ambiguous) == 0 && state.Round != nil && state.Round.ID == o.RoundID {
			round = state.Round
		}
		state.resetMirror()
		state.Round = round
	}
	// An unnamed round lasts for this invocation, including internal checkpoints.
	if o.RoundID == "" {
		state.Round = nil
	}
	state.initMirror(o)
	// Diagnostics may use the emergency headroom; remove them before admitting a drain.
	state.Failure = ""
	state.clearIssue("", "queue_full")
	state.clearIssue("", "state_budget")
	for ref, seq := range o.AdoptedAway {
		state.prune(ref, seq)
	}
	// Cancel before any drain, including work deferred on a previous page or round.
	canceled := map[string]bool{}
	for _, r := range records {
		if r.Transition == flow.TransitionSliceSuperseded || github.SliceDropTransition(r) {
			key := workFor(r).key()
			if github.SliceDropTransition(r) {
				_, bound := state.Slices[key]
				_, ambiguous := state.Ambiguous[key]
				pending := state.Pending[key]
				if !bound && !ambiguous && pending.ID == 0 && !pending.LookupOnly && !pending.Retire {
					for _, created := range records {
						if created.Transition == flow.TransitionSliceCreated && workFor(created).key() == key {
							canceled[key] = true
							break
						}
					}
				}
			}
			if w, ok := state.Pending[key]; ok {
				if !w.Retire && !w.LookupOnly && w.ID == 0 {
					delete(state.Pending, key)
					state.clearIssue(key, "")
					canceled[key] = true
				}
			}
		}
	}
	p := &slicePublisher{az: az, ctx: ctx, o: o, state: state, durable: clonePublishState(state), types: workItemTypes{}, out: out, notes: notes, counts: map[string]int{}, failed: map[string]bool{}}
	// Commit local cleanup before reads, then initialize the working envelope as needed.
	if err := p.commit(); err != nil {
		return err
	}
	p.state.initMirror(o)
	if o.RoundID != "" {
		p.counts = p.state.Round.Counts
		p.hold = p.state.Round.Hold
	}
	keys := make([]string, 0, len(p.state.Pending)+len(p.state.Ambiguous))
	for key := range p.state.Pending {
		keys = append(keys, key)
	}
	for key := range p.state.Ambiguous {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		work := func(k string) sliceWork {
			if w, ok := p.state.Pending[k]; ok {
				return w
			}
			return p.state.Ambiguous[k]
		}
		x, y := work(a), work(b)
		if x.Created < y.Created {
			return -1
		}
		if x.Created > y.Created {
			return 1
		}
		if validSliceID(x.SliceID) && validSliceID(y.SliceID) {
			xa, ya := strings.Split(x.SliceID[1:], "."), strings.Split(y.SliceID[1:], ".")
			for i := range xa {
				if len(xa[i]) != len(ya[i]) {
					return len(xa[i]) - len(ya[i])
				}
				if c := strings.Compare(xa[i], ya[i]); c != 0 {
					return c
				}
			}
		}
		return strings.Compare(a, b)
	})
	if o.RoundID != "" && p.state.Round.Drained {
		keys = nil
	}
	for _, key := range keys {
		w, ok := p.state.Pending[key]
		if !ok {
			w = p.state.Ambiguous[key]
			w.LookupOnly = true
		}
		if err := p.apply(w); err != nil {
			return err
		}
		if err := p.commit(); err != nil {
			return err
		}
	}
	p.state.initMirror(o)
	if o.RoundID != "" {
		p.state.Round.Drained = true
		if len(keys) > 0 || len(records) == 0 {
			if err := p.commit(); err != nil {
				return err
			}
		}
	}
	var ids []int
	seen := map[int]bool{}
	for _, r := range records {
		if !p.state.completed(r) && o.AdoptedAway[r.Ref] <= r.AdoptedSeq && !(github.SliceDropTransition(r) && !o.mirrored(r)) {
			id := workItemID(r.Ref)
			if id > 0 && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	parents, err := az.WorkItems(ctx, o.Org, o.Project, ids)
	if err != nil {
		return err
	}
	byID := map[int]WorkItem{}
	for _, item := range parents {
		byID[item.ID] = item
	}
	for _, r := range records {
		if p.state.completed(r) {
			continue
		}
		p.state.initMirror(o)
		w := workFor(r)
		if departure := o.AdoptedAway[r.Ref]; departure > r.AdoptedSeq {
			p.state.complete(r)
			if err := p.commit(); err != nil {
				return err
			}
			continue
		}
		if github.SliceDropTransition(r) && !o.mirrored(r) {
			p.state.complete(r)
			if err := p.commit(); err != nil {
				return err
			}
			continue
		}
		item := byID[workItemID(r.Ref)]
		if item.ID == 0 || !strings.EqualFold(item.Project, o.Project) {
			if workItemID(r.Ref) == 0 {
				fmt.Fprintf(notes, "%s: not an Azure Boards work item from ado items; skipped\n", r.Ref)
			} else {
				fmt.Fprintf(notes, "%s: not in the selected project; skipped\n", r.Ref)
			}
			p.state.complete(r)
			if err := p.commit(); err != nil {
				return err
			}
			continue
		}
		// Finalize children before acknowledging completion or releasing the parent.
		// Each child checkpoints independently, so large items need no bulk queue.
		itemCompletion := releasing(r.Transition) && r.SliceID == ""
		if itemCompletion {
			if err := p.finishItem(r); err != nil {
				return err
			}
		}
		// Reserve bookkeeping before a parent or child external write.
		candidate := clonePublishState(p.state)
		post := o.mirrored(r)
		parentEffect := !github.SliceDropTransition(r) && (!post || r.SliceID == "" || r.Transition == "claimed" || r.Transition == "adopted" || r.Transition == flow.TransitionClaimReleased)
		if itemCompletion {
			candidate.prune(r.Ref, 0)
		} else if !lifecycle(r.Transition) && parentEffect && !releasing(r.Transition) {
			parentEntry := candidate.Items[r.Ref]
			if r.AdoptedSeq > 0 && r.AdoptedSeq != parentEntry.AdoptedSeq {
				parentEntry = publishedItem{AdoptedSeq: r.AdoptedSeq}
			}
			takeover := !parentEntry.Taken && parentEntry.Assigned == "" && r.Takeover != nil && includesFold(o.TakeAssigned, r.Takeover.Assignee)
			reserveString := func(old, next string) string {
				// Admission uses serialized bytes, including JSON escapes.
				oldJSON, _ := json.Marshal(old)
				nextJSON, _ := json.Marshal(next)
				if len(oldJSON) > len(nextJSON) {
					return old
				}
				return next
			}
			parentEntry.State = reserveString(parentEntry.State, o.targetState(item.Type, r.Transition))
			parentEntry.Baseline = reserveString(parentEntry.Baseline, "metronome")
			parentEntry.Assigned = reserveString(parentEntry.Assigned, o.Assignee)
			if takeover {
				parentEntry.Taken = true
				if r.AdoptedSeq == 0 {
					parentEntry.State = reserveString(parentEntry.State, r.Takeover.State)
				}
			}
			if r.PR != nil && !post {
				parentEntry.Linked = append(parentEntry.Linked, github.FormatPRRef(r.PR.Repo, r.PR.Number))
			}
			candidate.Items[r.Ref] = parentEntry
		}
		if post && parentEffect && !lifecycle(r.Transition) && !releasing(r.Transition) {
			// Ownership is checkpointed with the previous sequence before child work.
			if code := candidate.check(); code != "" {
				return p.saturated(code)
			}
		}
		candidate.complete(r)
		if code := candidate.check(); code != "" {
			return p.saturated(code)
		}
		p.state.complete(r)
		if !lifecycle(r.Transition) {
			parentRecord := r
			if post {
				parentRecord.PR = nil
			}
			// An unknown child cannot cause a parent fallback write. Ownership events still belong to the parent.
			if parentEffect {
				updated, entry, err := az.publishRecord(ctx, o, p.types, item, p.state.Items[r.Ref], parentRecord, out, notes)
				if err != nil {
					p.state = p.durable
					return err
				}
				byID[item.ID] = updated
				if releasing(r.Transition) {
					delete(p.state.Items, r.Ref)
				} else {
					p.state.Items[r.Ref] = entry
				}
				if post {
					// Save ownership baselines without acknowledging unrepresented child work.
					seq, completed := p.state.Seq, p.state.Completed
					p.state.Seq, p.state.Completed = p.durable.Seq, slices.Clone(p.durable.Completed)
					if err := p.commit(); err != nil {
						return err
					}
					p.state.Seq, p.state.Completed = seq, completed
					p.state.initMirror(o)
				}
			}
		}
		if itemCompletion {
			// A terminal item has no further mirror work. This also removes unseen
			// POST fences and failed final updates rather than polling them on idle rounds.
			p.state.prune(r.Ref, 0)
		} else if post {
			key := w.key()
			_, pending := p.state.Pending[key]
			_, bound := p.state.Slices[key]
			_, ambiguous := p.state.Ambiguous[key]
			if r.Transition == flow.TransitionSliceCreated && r.Superseded { /* lifecycle history already retired */
			} else if r.Transition == flow.TransitionSliceSuperseded {
				if err := p.supersede(w); err != nil {
					return err
				}
			} else if (r.Superseded || canceled[key]) && !pending && !bound && !ambiguous {
				// Historical execution records for an uncreated generation have no child effects.
			} else {
				if pending, ok := p.state.Pending[key]; ok {
					w = pending
				} else if bound, ok := p.state.Slices[key]; ok {
					w = bound
				} else if ambiguous, ok := p.state.Ambiguous[key]; ok {
					w = ambiguous
					w.LookupOnly = true
				}
				w = p.coalesce(w, r)
				if w.ID > 0 {
					if err := p.update(w); err != nil {
						return err
					}
				} else if _, ok := p.state.Pending[key]; ok {
					p.state.Pending[key] = w
				} else if _, ok := p.state.Ambiguous[key]; ok {
					p.state.Ambiguous[key] = w
				} else if r.Transition == flow.TransitionSliceCreated {
					if err := p.apply(w); err != nil {
						return err
					}
				} else if p.state.Round.RateLimited {
					w.LookupOnly = true
					if err := p.deferWork(w); err != nil {
						return err
					}
				} else {
					child, retired, code, err := az.findSlice(ctx, o, w)
					if p.roundHold(w, err) {
						w.LookupOnly = true
						if err := p.deferWork(w); err != nil {
							return err
						}
					} else if err != nil || code != "" {
						if code == "" {
							code = "lookup_failed"
						}
						if code == "marker_elsewhere" || code == "ambiguous_marker" {
							p.terminal(w, code)
						}
						if code != "marker_elsewhere" && code != "ambiguous_marker" {
							w.LookupOnly = true
							if err := p.failedWork(w, code); err != nil {
								return err
							}
						}
					} else if retired {
						p.state.clearRetiredIssues(key)
					} else if child.ID > 0 {
						w.ID = child.ID
						if err := p.update(w); err != nil {
							return err
						}
					} else if !github.SliceDropTransition(r) || !p.state.rejectedCreate(w) {
						p.state.issue(w, "child_missing", notes)
					}
				}
			}
			if r.Transition == "merged" {
				p.state.clearIssue(w.key(), "create_failed")
			}
		}
		if err := p.commit(); err != nil {
			return err
		}
	}
	p.state.clearIssue("", "queue_full")
	p.state.clearIssue("", "state_budget")
	p.state.Failure = ""
	return p.commit()
}

func (p *slicePublisher) coalesce(w sliceWork, r flow.Transition) sliceWork {
	before := w
	if w.Finalize && !w.Retire {
		w.Finalize = false
		w.Title, w.State, w.Links = "", "", nil
	}
	w.Links = slices.Clone(w.Links)
	if r.Transition == flow.TransitionSliceCreated || r.Transition == flow.TransitionSliceUpdated {
		w.Title = childTitle(r.SliceTitle)
	}
	transition := r.Transition
	if github.SliceDropTransition(r) {
		transition = "slice_dropped"
	}
	if target := p.o.childTargetState(p.o.SliceType, transition); target != "" {
		w.State = target
	}
	if !github.SliceDropTransition(r) && r.PR != nil && r.PR.Number > 0 {
		pr := github.FormatPRRef(r.PR.Repo, r.PR.Number)
		if repo, num, err := github.ParsePRRef(pr); err == nil {
			link := fmt.Sprintf("https://github.com/%s/pull/%d", repo, num)
			if !includesFold(w.Links, link) {
				w.Links = append(w.Links, link)
			}
		}
	}
	if !samePayload(before, w) && !uncertainCreate(w) {
		w = p.resetFailures(w)
	}
	return w
}
func (p *slicePublisher) commit() error {
	if code := p.state.check(); code != "" {
		return p.saturated(code)
	}
	if err := savePublishState(p.o.StateFile, p.state); err != nil {
		return err
	}
	p.durable = clonePublishState(p.state)
	return nil
}
func (p *slicePublisher) saturated(code string) error {
	s := clonePublishState(p.durable)
	s.initMirror(p.o)
	s.clearIssue("", "queue_full")
	s.clearIssue("", "state_budget")
	fmt.Fprintf(p.notes, "slice publisher: %s\n", code)
	s.Failure = code
	s.Round.Drained = false
	if !slices.ContainsFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return i.Code == code }) && len(s.Pending)+len(s.Ambiguous) < mirrorOperationCap {
		h := s.MetronomeHealth
		for len(h.Issues) >= mirrorIssueCap || len(s.Pending)+len(s.Ambiguous)+len(h.Issues) >= mirrorOperationCap {
			h.Issues = h.Issues[:len(h.Issues)-1]
			h.IssuesOverflow++
		}
		h.Issues = append(h.Issues, mirrorIssue{Code: code, Summary: code})
	}
	// The failure field keeps the diagnostic durable even when all 100 slots hold work.
	// Diagnostic headroom is deliberately outside the active 240 KiB budget.
	s.health()
	if err := savePublishState(p.o.StateFile, s); err != nil {
		return err
	}
	return fmt.Errorf("%s: publisher progress saved; cursor must stay unchanged", code)
}
func (p *slicePublisher) deferWork(w sliceWork) error {
	p.state.initMirror(p.o)
	if w.LookupOnly && w.Attempted && !w.Retire && w.ID == 0 {
		p.state.Ambiguous[w.key()] = w
		delete(p.state.Pending, w.key())
	} else {
		p.state.Pending[w.key()] = w
		if w.LookupOnly {
			delete(p.state.Ambiguous, w.key())
		}
	}
	return p.commit()
}
func (p *slicePublisher) apply(w sliceWork) error {
	p.state.initMirror(p.o)
	key := w.key()
	if w.ID == 0 && w.LookupOnly && w.Attempted && !w.LookupTracking {
		// Entries without lookup tracking start a conservative reconciliation allowance.
		w = p.resetFailures(w)
		w.LookupTracking = true
	}
	// A saturated page may drain again in the same round. Preserve its lookup allowance.
	if uncertainCreate(w) && (p.failed[key] || p.o.RoundID != "" && w.FailedRound == issueDigest(p.o.RoundID)) {
		return p.deferWork(w)
	}
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	if w.ID > 0 {
		items, err := p.az.childItems(p.ctx, p.o, w.ID)
		if err != nil {
			if missingChild(err) {
				p.terminal(w, "child_missing")
				return nil
			}
			if p.roundHold(w, err) {
				return p.deferWork(w)
			}
			code := "child_update_failed"
			if w.Retire {
				code = "retire_failed"
			}
			return p.failedWork(w, code)
		}
		if w.Retire {
			return p.retire(w, items[0])
		}
		return p.updateItem(w, items[0])
	}
	if !w.LookupOnly && !w.Retire && (p.hold || p.counts[w.Ref] >= p.o.MaxChildrenPerItem) {
		return p.deferWork(w)
	}
	child, retired, code, err := p.az.findSlice(p.ctx, p.o, w)
	if err != nil {
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		return p.failedWork(w, "lookup_failed")
	}
	if code != "" {
		if w.ID == 0 && w.LookupOnly && w.Attempted && !w.Finalize {
			return p.failedWork(w, code)
		}
		p.terminal(w, code)
		return nil
	}

	p.state.clearCallHolds(key)
	p.state.clearIssue(key, "lookup_failed")
	p.state.clearIssue(key, "ambiguous_marker")
	p.state.clearIssue(key, "marker_elsewhere")
	if retired {
		delete(p.state.Pending, key)
		delete(p.state.Ambiguous, key)
		delete(p.state.Slices, key)
		p.state.clearRetiredIssues(key)
		return nil
	}
	if child.ID > 0 {
		w = p.resetFailures(w)
		w.ID = child.ID
		delete(p.state.Ambiguous, key)
		p.state.clearIssue(key, "create_ambiguous")
		p.state.clearIssue(key, "create_failed")
		if w.Retire {
			return p.retire(w, child)
		}
		return p.updateItem(w, child)
	}
	if w.LookupOnly && !w.Attempted {
		delete(p.state.Pending, key)
		delete(p.state.Ambiguous, key)
		if w.Retire {
			p.state.clearIssue(key, "")
		} else {
			p.state.issue(w, "child_missing", p.notes)
		}
		return nil
	}
	if w.LookupOnly || w.Retire {
		return p.failedWork(w, "create_ambiguous")
	}
	if p.hold || p.counts[w.Ref] >= p.o.MaxChildrenPerItem {
		return p.deferWork(w)
	}
	if strings.TrimSpace(w.Title) == "" {
		p.terminal(w, "create_failed")
		return nil
	}
	if code := p.createPreflight(); code != "" {
		if code == "create_auth_required" || code == "create_forbidden" || code == "create_rate_limited" {
			p.holdRound()
			p.state.issue(w, code, p.notes)
			return p.deferWork(w)
		}
		if code == "preflight_failed" {
			return p.failedWork(w, code)
		}
		p.terminal(w, code)
		return nil
	}
	// Persist a lookup-only fence before POST. Both success and uncertainty must fit.
	candidate := clonePublishState(p.state)
	delete(candidate.Pending, key)
	reserved := p.resetFailures(w)
	reserved.LookupTracking = true
	reserved.Attempted, reserved.LookupOnly = true, true
	candidate.Ambiguous[key] = reserved
	candidate.issue(w, "create_ambiguous", nil)
	if p.o.RoundID != "" {
		candidate.Round.Counts[w.Ref]++
	}
	if code := candidate.check(); code != "" {
		return p.saturated(code)
	}
	success := clonePublishState(candidate)
	delete(success.Ambiguous, key)
	success.clearReservation(w)

	bound := sliceBinding(w)
	bound.ID = int(^uint(0) >> 1)
	success.Slices[key] = bound
	// A following child update must also fit as durable retry work.
	retry := p.withFailure(resetRetry(w))
	retry.ID = bound.ID
	success.Pending[key] = retry
	if code := success.check(); code != "" {
		return p.saturated(code)
	}
	// A definite rejection must fit as eligible held work, including round flags.
	held := clonePublishState(candidate)
	delete(held.Ambiguous, key)
	held.clearReservation(w)
	heldWork := w
	heldWork.Attempted = true
	held.Pending[key] = heldWork
	held.Round.Hold, held.Round.RateLimited = true, true
	held.createHoldIssue(w, "create_rate_limited", nil)
	if code := held.check(); code != "" {
		return p.saturated(code)
	}
	p.state = candidate
	if err := p.commit(); err != nil {
		return err
	}

	p.counts[w.Ref]++
	if p.o.RoundID != "" {
		p.counts = p.state.Round.Counts
	}
	active, _ := w.markers(p.o.Instance)
	ops := []patchOp{{"add", "/fields/System.Title", w.Title}, {"add", "/fields/System.Tags", active}, {"add", "/relations/-", map[string]string{"rel": "System.LinkTypes.Hierarchy-Reverse", "url": parentURL(p.o, w.Ref)}}}
	if p.o.BoardURL != "" {
		ops = append(ops, patchOp{"add", "/relations/-", map[string]string{"rel": "Hyperlink", "url": strings.TrimRight(p.o.BoardURL, "/") + "/items/" + url.PathEscape(w.ItemID)}})
	}
	child, err = p.az.CreateWorkItem(p.ctx, p.o.Org, p.o.Project, p.o.SliceType, ops)
	if err == nil && (child.Parent != workItemID(w.Ref) || !includesFold(child.Tags, active)) {
		err = errors.New("inconsistent child creation identity")
	}
	if err != nil {
		var exit *azExitError
		if errors.As(err, &exit) && exit.StatusCode >= 400 && exit.StatusCode < 500 && exit.StatusCode != 408 {
			delete(p.state.Ambiguous, key)

			p.state.clearReservation(w)
			w.Attempted = true
			code := "create_failed"
			if exit.StatusCode == 401 || exit.StatusCode == 407 {
				code = "create_auth_required"
			} else if exit.StatusCode == 403 {
				code = "create_forbidden"
			} else if exit.StatusCode == 429 {
				code = "create_rate_limited"
			}
			if code != "create_failed" {
				p.holdRound()
			}
			if code == "create_failed" {
				p.terminal(w, code)
				return nil
			}
			p.state.createHoldIssue(w, code, p.notes)
			return p.deferWork(w)
		}
		p.state.issue(reserved, "create_ambiguous", p.notes)
		return p.deferWork(reserved)
	}
	w.ID = child.ID
	w = p.resetFailures(w)
	w.Attempted, w.LookupOnly = false, false

	delete(p.state.Ambiguous, key)
	delete(p.state.Pending, key)
	p.state.clearReservation(w)
	p.state.clearIssue(key, "")
	p.state.clearIssue("", "create_forbidden")
	p.state.clearIssue("", "create_rate_limited")
	p.state.clearIssue("", "create_auth_required")
	// Retain the binding before a follow-up State/PR patch can fail.
	p.state.Slices[key] = sliceBinding(w)
	p.state.Pending[key] = w
	if err := p.commit(); err != nil {
		return err
	}
	return p.updateItem(w, child)
}
func (p *slicePublisher) update(w sliceWork) error {
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	items, err := p.az.childItems(p.ctx, p.o, w.ID)
	if err != nil {
		if missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		return p.failedWork(w, "child_update_failed")
	}
	return p.updateItem(w, items[0])
}
func (p *slicePublisher) updateItem(w sliceWork, item WorkItem) error {
	if !strings.EqualFold(item.Project, p.o.Project) || !strings.EqualFold(item.Type, p.o.SliceType) || item.Parent != workItemID(w.Ref) {
		p.terminal(w, "marker_elsewhere")
		return nil
	}
	var ops []patchOp
	if w.Title != "" && item.Title != w.Title {
		ops = append(ops, patchOp{"add", "/fields/System.Title", w.Title})
	}
	stateIndex := -1
	if w.State != "" && !strings.EqualFold(w.State, item.State) {
		stateIndex = len(ops)
		ops = append(ops, patchOp{"add", "/fields/System.State", w.State})
	}
	for _, link := range w.Links {
		if !includesFold(item.Links, link) {
			ops = append(ops, patchOp{"add", "/relations/-", map[string]string{"rel": "Hyperlink", "url": link}})
		}
	}
	if len(ops) > 0 {
		if p.state.Round.RateLimited {
			return p.deferWork(w)
		}
		// Reserve the complete binding and retry payload before any PATCH.
		candidate := clonePublishState(p.state)
		candidate.initMirror(p.o)
		delete(candidate.Ambiguous, w.key())
		candidate.Pending[w.key()] = p.withFailure(w)
		if w.Finalize {
			delete(candidate.Slices, w.key())
		} else {
			candidate.Slices[w.key()] = sliceBinding(w)
		}
		if code := candidate.check(); code != "" {
			return p.saturated(code)
		}
	}
	if len(ops) > 0 {
		_, err := p.az.patch(p.ctx, p.o, item, ops, "")
		if err != nil && missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		var exit *azExitError
		if err != nil && errors.As(err, &exit) && stateIndex >= 0 && p.invalidState(w, item, w.State, len(ops) == 1) {
			p.state.issue(w, "invalid_state", p.notes)
			ops = slices.Delete(ops, stateIndex, stateIndex+1)
			err = nil
			if len(ops) > 0 {
				_, err = p.az.patch(p.ctx, p.o, item, ops, "")
			}
			w.State = ""
		} else if err == nil && stateIndex >= 0 {
			p.state.clearIssue(w.key(), "invalid_state")
		}
		if p.state.Round.RateLimited {
			return p.deferWork(w)
		}
		if err != nil {
			if missingChild(err) {
				p.terminal(w, "child_missing")
				return nil
			}
			if p.roundHold(w, err) {
				return p.deferWork(w)
			}
			return p.failedWork(w, "child_update_failed")
		}
	}
	p.state.initMirror(p.o)
	delete(p.state.Pending, w.key())
	delete(p.state.Ambiguous, w.key())
	p.state.clearIssue(w.key(), "marker_elsewhere")
	p.state.clearIssue(w.key(), "ambiguous_marker")
	p.state.clearIssue(w.key(), "create_failed")
	p.state.clearIssue(w.key(), "create_config")
	p.state.clearIssue(w.key(), "preflight_failed")
	p.state.clearIssue(w.key(), "child_update_failed")
	p.state.clearIssue(w.key(), "child_missing")
	p.state.clearIssue(w.key(), "create_ambiguous")
	p.state.clearIssue(w.key(), "retry_exhausted")
	p.state.clearCallHolds(w.key())
	if w.Finalize {
		delete(p.state.Slices, w.key())
		p.state.clearIssue(w.key(), "")
	} else {
		p.state.Slices[w.key()] = sliceBinding(w)
	}
	return nil
}
func sliceBinding(w sliceWork) sliceWork {
	w.Title, w.State = "", ""
	w.Links = nil
	w.Attempted, w.LookupOnly, w.LookupTracking = false, false, false
	w = resetRetry(w)
	return w
}
func (p *slicePublisher) supersede(w sliceWork) error {
	key := w.key()
	p.state.clearIssue(key, "create_failed")
	if pending, ok := p.state.Pending[key]; ok {
		if pending.ID == 0 && !pending.LookupOnly && !pending.Retire {
			delete(p.state.Pending, key)
			p.state.clearIssue(key, "")
			return nil
		}
		w = pending
	} else if ambiguous, ok := p.state.Ambiguous[key]; ok {
		w = ambiguous
		w.LookupOnly = true
	} else if bound, ok := p.state.Slices[key]; ok {
		w = bound
	} else {
		p.state.clearIssue(key, "child_missing")
		return nil
	}
	if !w.Retire && !uncertainCreate(w) {
		w = p.resetFailures(w)
	}
	w.Retire = true
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	if w.ID > 0 {
		items, err := p.az.childItems(p.ctx, p.o, w.ID)
		if err != nil {
			if missingChild(err) {
				p.terminal(w, "child_missing")
				return nil
			}
			if p.roundHold(w, err) {
				return p.deferWork(w)
			}
			return p.failedWork(w, "retire_failed")
		}
		return p.retire(w, items[0])
	}
	return p.apply(w)
}
func (p *slicePublisher) retire(w sliceWork, item WorkItem) error {
	if !strings.EqualFold(item.Project, p.o.Project) || !strings.EqualFold(item.Type, p.o.SliceType) || item.Parent != workItemID(w.Ref) {
		p.terminal(w, "marker_elsewhere")
		return nil
	}
	active, retired := w.markers(p.o.Instance)
	tags := slices.DeleteFunc(slices.Clone(item.Tags), func(tag string) bool { return strings.EqualFold(tag, active) })
	if !includesFold(tags, retired) {
		tags = append(tags, retired)
	}
	ops := []patchOp{{"add", "/fields/System.Tags", strings.Join(tags, "; ")}}
	target := p.o.childTargetState(p.o.SliceType, "dropped")
	if target != "" && !strings.EqualFold(item.State, target) {
		ops = append(ops, patchOp{"add", "/fields/System.State", target})
	}
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	candidate := clonePublishState(p.state)
	candidate.initMirror(p.o)
	candidate.Pending[w.key()] = p.withFailure(w)
	delete(candidate.Ambiguous, w.key())
	if code := candidate.check(); code != "" {
		return p.saturated(code)
	}
	_, err := p.az.patch(p.ctx, p.o, item, ops, "")
	if err != nil && missingChild(err) {
		p.terminal(w, "child_missing")
		return nil
	}
	if p.roundHold(w, err) {
		return p.deferWork(w)
	}
	var exit *azExitError
	invalidRetirementState := false
	if err != nil && errors.As(err, &exit) && len(ops) > 1 && p.invalidState(w, item, target, false) {
		invalidRetirementState = true
		p.state.issue(w, "invalid_state", p.notes)
		_, err = p.az.patch(p.ctx, p.o, item, ops[:1], "")
	}
	if p.state.Round.RateLimited {
		return p.deferWork(w)
	}
	if err != nil {
		if missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		return p.failedWork(w, "retire_failed")
	}
	delete(p.state.Slices, w.key())
	delete(p.state.Pending, w.key())
	delete(p.state.Ambiguous, w.key())
	if invalidRetirementState {
		p.state.clearRetiredIssues(w.key())
	} else {
		p.state.clearIssue(w.key(), "")
	}
	return nil
}

func hasMirrorIssue(s publishState, key, code string) bool {
	return s.MetronomeHealth != nil && slices.ContainsFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return i.Key == key && i.Code == code })
}

// terminal acknowledges an isolated failure and retains unresolved fences within their allowance.
func (p *slicePublisher) terminal(w sliceWork, code string) {
	delete(p.state.Pending, w.key())
	delete(p.state.Ambiguous, w.key())
	if code == "retry_exhausted" && w.ID > 0 {
		bound := sliceBinding(w)
		if w.Finalize || w.Retire {
			// Keep terminal intent to avoid resetting identical finalization on replay.
			bound.Failures, bound.FailedRound = w.Failures, w.FailedRound
			bound.State = w.State
		}
		p.state.Slices[w.key()] = bound
	} else {
		delete(p.state.Slices, w.key())
	}
	for _, retryCode := range []string{"lookup_failed", "child_update_failed", "retire_failed", "create_ambiguous", "preflight_failed"} {
		p.state.clearIssue(w.key(), retryCode)
	}
	p.state.clearCallHolds(w.key())
	if w.ID == 0 && w.LookupOnly && w.Attempted && !w.Finalize && code != "retry_exhausted" {
		if w.Retire {
			p.state.Pending[w.key()] = w
		} else {
			p.state.Ambiguous[w.key()] = w
		}
		p.state.issue(w, "create_ambiguous", nil)
	}
	p.state.issue(w, code, p.notes)
}

func (p *slicePublisher) finishItem(r flow.Transition) error {
	// Unknown children have no terminal PATCH target. Discard their local work,
	// including uncertain retirement fences; completion never retries a create.
	for _, entries := range []map[string]sliceWork{p.state.Pending, p.state.Ambiguous} {
		for key, w := range entries {
			if w.Ref == r.Ref && w.ID == 0 {
				p.state.clearIssue(key, "")
				delete(entries, key)
			}
		}
	}
	p.state.clearFinishedIssues(r.Ref, r.AdoptedSeq)
	// Persist the pre-completion contribution so deferred drains can prune it too.
	if h := p.state.MetronomeHealth; h != nil {
		for key, issue := range h.Omitted {
			if strings.HasPrefix(key, "scope:") && issue.Ref == r.Ref && issue.Adopted <= r.AdoptedSeq && issue.Completing == 0 {
				issue.Completing = max(issue.Count, 1)
				h.Omitted[key] = issue
			}
		}
	}
	work := map[string]sliceWork{}
	for key, w := range p.state.Slices {
		if w.Ref == r.Ref {
			work[key] = w
		}
	}
	for key, w := range p.state.Pending {
		if w.Ref == r.Ref && (w.ID > 0 || w.LookupOnly || w.Retire) {
			work[key] = w
		}
	}
	parentEntry, parentTracked := p.state.Items[r.Ref]
	// PR bookkeeping can be discarded, but release still needs ownership baselines.
	parentEntry.Linked = nil
	if parentTracked {
		p.state.Items[r.Ref] = parentEntry
	}
	keys := make([]string, 0, len(work))
	for key, w := range work {
		before := w
		if !w.Retire {
			if target := p.o.childTargetState(p.o.SliceType, r.Transition); target != "" {
				w.State = target
			}
		}
		if !w.LookupOnly && !w.Retire && w.Title == "" && w.State == "" && len(w.Links) == 0 {
			delete(p.state.Slices, key)
			delete(p.state.Pending, key)
			p.state.clearIssue(key, "")
			continue
		}
		w.Finalize = true
		if !samePayload(before, w) && !uncertainCreate(w) {
			w = p.resetFailures(w)
		}
		if p.exhausted(w) {
			continue
		}
		work[key] = w
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		w := work[key]
		// Exchange a binding for one durable retry reservation, never a bulk burst.
		candidate := clonePublishState(p.state)
		candidate.initMirror(p.o)
		delete(candidate.Slices, key)
		candidate.Pending[key] = w
		delete(candidate.Ambiguous, key)
		if code := candidate.check(); code != "" {
			return p.saturated(code)
		}
		p.state = candidate
		if err := p.commit(); err != nil {
			return err
		}
		if err := p.apply(w); err != nil {
			return err
		}
		if err := p.commit(); err != nil {
			return err
		}
		if _, pending := p.state.Pending[key]; pending && p.state.Round.RateLimited {
			// A known child's terminal effects must survive a round hold. Keep the
			// item unacknowledged and its parent owned until a later round retries.
			return fmt.Errorf("child completion held: publisher progress saved; cursor must stay unchanged")
		}
	}
	p.state.clearFinishedScopes()
	// Preserve ownership baselines until the parent release succeeds. The terminal
	// record then prunes remaining retry work and diagnostics in the same checkpoint.
	delete(p.state.Items, r.Ref)
	if parentTracked {
		p.state.Items[r.Ref] = parentEntry
	}
	return p.commit()
}

// withFailure reserves the serialized retry metadata before external effects.
func (p *slicePublisher) withFailure(w sliceWork) sliceWork {
	round := ""
	if p.o.RoundID != "" {
		round = issueDigest(p.o.RoundID)
	}
	if w.Failures == 0 || (!p.failed[w.key()] && (round == "" || w.FailedRound != round)) {
		w.Failures = min(w.Failures+1, mirrorRetryLimit)
		w.FailedRound = round
	}
	return w
}

func (p *slicePublisher) failedWork(w sliceWork, code string) error {
	// Coalesced records can carry a binding older than the queued failure.
	// Reconciliation from ID 0 to a child ID starts a fresh PATCH retry window;
	// do not restore the failures from its lookup-only work.
	for _, entries := range []map[string]sliceWork{p.state.Pending, p.state.Ambiguous} {
		if prior, ok := entries[w.key()]; ok && prior.ID == w.ID && samePayload(prior, w) && prior.Failures > w.Failures {
			if !(w.LookupTracking && !prior.LookupTracking) {
				w.Failures, w.FailedRound = prior.Failures, prior.FailedRound
			}
		}
	}
	w = p.withFailure(w)
	if p.failed == nil {
		p.failed = map[string]bool{}
	}
	p.failed[w.key()] = true
	if p.exhausted(w) {
		p.terminal(w, "retry_exhausted")
		for i := range p.state.MetronomeHealth.Issues {
			issue := &p.state.MetronomeHealth.Issues[i]
			if issue.Key == w.key() && issue.Code == "retry_exhausted" {
				issue.Summary = "slice " + w.SliceID + ": retry_exhausted (" + code + ")"
			}
		}
		fmt.Fprintf(p.notes, "%s: slice %s: retry_exhausted (%s)\n", w.Ref, w.SliceID, code)
		return p.commit()
	}
	p.state.issue(w, code, p.notes)
	return p.deferWork(w)
}

func resetRetry(w sliceWork) sliceWork {
	w.Failures, w.FailedRound = 0, ""
	return w
}
func (p *slicePublisher) resetFailures(w sliceWork) sliceWork {
	delete(p.failed, w.key())
	return resetRetry(w)
}
func uncertainCreate(w sliceWork) bool {
	return w.ID == 0 && w.LookupOnly && w.Attempted
}
func samePayload(a, b sliceWork) bool {
	return a.Title == b.Title && a.State == b.State && slices.Equal(a.Links, b.Links) && a.Retire == b.Retire && a.Finalize == b.Finalize
}
func (p *slicePublisher) exhausted(w sliceWork) bool {
	return w.Failures >= mirrorRetryLimit
}
func (p *slicePublisher) holdRound() {
	p.hold = true
	p.state.Round.Hold, p.state.Round.RateLimited = true, true
}
func (p *slicePublisher) roundHold(w sliceWork, err error) bool {
	if code := roundHoldCode(err); code != "" {
		p.holdRound()
		p.state.issue(w, code, p.notes)
		return true
	}
	return false
}

// Observe subsidiary metadata/revision-read holds before any fallback PATCH.
func (p *slicePublisher) invalidState(w sliceWork, item WorkItem, target string, stateOnly bool) bool {
	invalid, err := p.az.checkInvalidState(p.ctx, p.o, p.types, item, target, stateOnly)
	p.roundHold(w, err)
	return invalid
}
