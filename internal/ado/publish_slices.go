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
	"time"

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
	rejectedLinks map[string]bool
	unlinkPaused  map[planScope]bool
	upcoming      map[string]bool
}

type planScope struct {
	ref string
	gen int
}

const dependencyReverse = "System.LinkTypes.Dependency-Reverse"

// placeholderChild is the child ID a create reservation uses before ADO returns the real one.
const placeholderChild = int(^uint(0) >> 1)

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

func (o PublishOptions) predecessors(r flow.Transition) []string {
	cutover := o.SliceSince
	if o.ServerCutover {
		cutover = r.SliceCutover
	}
	var after []string
	for _, id := range r.SliceAfter {
		if !validSliceID(id) || id == r.SliceID || slices.Contains(after, id) || r.SliceAfterSeq[id] <= cutover {
			continue
		}
		after = append(after, id)
	}
	return after
}
func workFor(r flow.Transition) sliceWork {
	return sliceWork{Ref: r.Ref, ItemID: r.ItemID, SliceID: r.SliceID, Gen: r.PlanGen, Created: r.SliceCreatedSeq, Adopted: r.AdoptedSeq, Source: workItemID(r.SliceSourceRef)}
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
	if !o.retry().Valid() {
		return fmt.Errorf("retry limits must be positive and the create minimum age must not be negative")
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
		var round *sliceRound
		if state.SliceType == "" && state.Config == "" && state.MetronomeHealth == nil && len(state.Slices)+len(state.Pending)+len(state.Ambiguous) == 0 && state.Round != nil && state.Round.ID == o.RoundID {
			round = state.Round
		}
		state.resetMirror()
		state.Round = round
	}
	if o.RoundID == "" {
		state.Round = nil
	}
	state.initMirror(o)
	state.Failure = ""
	state.clearIssue("", "queue_full")
	state.clearIssue("", "state_budget")
	for ref, seq := range o.AdoptedAway {
		state.prune(ref, seq)
	}
	state.ageUnresolved(o.RoundID)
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
	p := &slicePublisher{az: az, ctx: ctx, o: o, state: state, durable: clonePublishState(state), types: workItemTypes{}, out: out, notes: notes, counts: map[string]int{}, failed: map[string]bool{}, rejectedLinks: map[string]bool{}, unlinkPaused: map[planScope]bool{}}
	run := az.Run
	if run == nil {
		run = runAZ
	}
	p.az.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		data, err := run(ctx, args...)
		if err == nil {
			p.state.clearPreHTTPIssues()
		}
		return data, err
	}
	az = p.az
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
	p.upcoming = map[string]bool{}
	for _, r := range records {
		if r.Transition == flow.TransitionSliceCreated && !r.Superseded && !p.state.completed(r) && o.mirrored(r) && o.AdoptedAway[r.Ref] <= r.AdoptedSeq {
			p.upcoming[workFor(r).key()] = true
		}
	}
	completing := map[string]bool{}
	for _, r := range records {
		if releasing(r.Transition) && r.SliceID == "" && !p.state.completed(r) && o.AdoptedAway[r.Ref] <= r.AdoptedSeq && workItemID(r.Ref) > 0 {
			completing[r.Ref] = true
		}
	}
	for _, key := range keys {
		w, ok := p.state.Pending[key]
		if p.state.Round.RateLimited {
			break
		}
		if !ok || !w.SyncLinks || w.Finalize || w.Retire || completing[w.Ref] {
			continue
		}
		if err := p.unlink(w); err != nil {
			return err
		}
	}
	for _, key := range keys {
		w, ok := p.state.Pending[key]
		if !ok {
			if w, ok = p.state.Ambiguous[key]; !ok {
				continue
			}
			w.LookupOnly = true
		}
		if completing[w.Ref] {
			continue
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
		return p.parentFailure(err)
	}
	byID := map[int]WorkItem{}
	for _, item := range parents {
		byID[item.ID] = item
	}
	unlinked := map[int64]bool{}
	for _, r := range records {
		if p.state.completed(r) {
			continue
		}
		p.state.initMirror(o)
		if r.Transition == flow.TransitionSliceUpdated && !unlinked[r.Seq] {
			unlinked[r.Seq] = true
			if err := p.unlinkGroup(records, r.Seq, completing); err != nil {
				return err
			}
		}
		w := workFor(r)
		if r.Transition == flow.TransitionSliceCreated {
			delete(p.upcoming, w.key())
		}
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
		itemCompletion := releasing(r.Transition) && r.SliceID == ""
		if itemCompletion {
			if err := p.finishItem(r); err != nil {
				return err
			}
		}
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
			if parentEffect {
				updated, entry, err := az.publishRecord(ctx, o, p.types, item, p.state.Items[r.Ref], parentRecord, out, notes)
				if err != nil {
					p.state = p.durable
					return p.parentFailure(err)
				}
				byID[item.ID] = updated
				if releasing(r.Transition) {
					delete(p.state.Items, r.Ref)
				} else {
					p.state.Items[r.Ref] = entry
				}
				if post {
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
			p.state.prune(r.Ref, 0)
		} else if post {
			key := w.key()
			_, pending := p.state.Pending[key]
			_, bound := p.state.Slices[key]
			_, ambiguous := p.state.Ambiguous[key]
			if r.Transition == flow.TransitionSliceCreated && r.Superseded {
			} else if r.Transition == flow.TransitionSliceSuperseded {
				if err := p.supersede(w); err != nil {
					return err
				}
			} else if (r.Superseded || canceled[key]) && !pending && !bound && !ambiguous {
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
				p.state.clearIssue(w.key(), "link_failed")
			}
		}
		if err := p.commit(); err != nil {
			return err
		}
	}
	if err := p.linkReady(completing); err != nil {
		return err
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
		w.After, w.SyncLinks = nil, false
	}
	w.Links = slices.Clone(w.Links)
	if r.Transition == flow.TransitionSliceCreated || r.Transition == flow.TransitionSliceUpdated {
		w.Title = childTitle(r.SliceTitle)
		w.After, w.SyncLinks = p.o.predecessors(r), true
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
			if h.Issues[len(h.Issues)-1].Code == "completion_unresolved" {
				s.loseUnresolved(1)
			}
			h.Issues = h.Issues[:len(h.Issues)-1]
			h.IssuesOverflow++
		}
		h.Issues = append(h.Issues, mirrorIssue{Code: code, Summary: code})
	}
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
			if rejectedMetadata(err) {
				p.rejected(w, code, err, "read")
				return nil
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
	if w.Source > 0 && !w.Retire && !w.Finalize && !w.LookupOnly {
		return p.bindSource(w)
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
		if preHTTPCode(code) {
			p.holdRound()
			p.state.preHTTPIssue(code, p.notes)
			return p.deferWork(w)
		}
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
	candidate := clonePublishState(p.state)
	delete(candidate.Pending, key)
	reserved := p.resetFailures(w)
	reserved.Attempted, reserved.LookupOnly = true, true
	reserved.Since = p.o.now().Unix()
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
	bound.ID = placeholderChild
	success.bind(bound)
	retry := p.withFailure(resetRetry(w))
	retry.ID = bound.ID
	success.Pending[key] = retry
	if code := success.check(); code != "" {
		return p.saturated(code)
	}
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
		if errors.As(err, &exit) && (exit.Kind == azLoginRequired || exit.Kind == azUnavailable) {
			// az refused before sending, or ADO rejected the credential: no child can exist.
			delete(p.state.Ambiguous, key)
			p.state.clearReservation(w)
			w.Attempted = true
			p.holdRound()
			p.state.preHTTPIssue(exit.Kind, p.notes)
			return p.deferWork(w)
		}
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
		if errors.As(err, &exit) && exit.Kind == azNetwork {
			p.holdRound()
			p.state.preHTTPIssue(azNetwork, p.notes)
		}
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
	p.state.bind(w)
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
		if rejectedMetadata(err) {
			p.terminal(w, "child_update_failed")
			return nil
		}
		return p.failedWork(w, "child_update_failed")
	}
	return p.updateItem(w, items[0])
}
func (p *slicePublisher) updateItem(w sliceWork, item WorkItem) error {
	return p.updateItemAttempt(w, item, true)
}
func (p *slicePublisher) updateItemAttempt(w sliceWork, item WorkItem, retry bool) error {
	if !strings.EqualFold(item.Project, p.o.Project) || !strings.EqualFold(item.Type, p.o.SliceType) || item.Parent != workItemID(w.Ref) {
		p.rejected(w, "marker_elsewhere", nil, "identity")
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
		candidate := clonePublishState(p.state)
		candidate.initMirror(p.o)
		delete(candidate.Ambiguous, w.key())
		candidate.Pending[w.key()] = p.withFailure(w)
		if w.Finalize {
			delete(candidate.Slices, w.key())
		} else {
			candidate.bind(w)
		}
		if code := candidate.check(); code != "" {
			return p.saturated(code)
		}
	}
	if len(ops) > 0 {
		updated, err := p.az.patch(p.ctx, p.o, item, ops, "")
		if err != nil && missingChild(err) {
			p.terminal(w, "child_missing")
			return nil
		}
		if p.roundHold(w, err) {
			return p.deferWork(w)
		}
		var exit *azExitError
		if err != nil && !conflictStatus(err) && errors.As(err, &exit) && exit.StatusCode < 500 && exit.StatusCode != 408 && stateIndex >= 0 && p.invalidState(w, item, w.State, len(ops) == 1) {
			p.state.issue(w, "invalid_state", p.notes)
			ops = slices.Delete(ops, stateIndex, stateIndex+1)
			err = nil
			if len(ops) > 0 && !p.state.Round.RateLimited {
				updated, err = p.az.patch(p.ctx, p.o, item, ops, "")
			} else {
				updated = item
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
			if conflictStatus(err) {
				return p.retryConflict(w, retry, false)
			}
			if rejectedMetadata(err) {
				p.rejected(w, "child_update_failed", err, "update")
				return nil
			}
			return p.failedWork(w, "child_update_failed")
		}
		item = updated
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
		return nil
	}
	p.state.bind(w)
	if w.SyncLinks && !w.Retire {
		return p.syncLinks(w, item)
	}
	return nil
}
func sliceBinding(w sliceWork) sliceWork {
	w.Title, w.State = "", ""
	w.Links = nil
	w.After, w.SyncLinks = nil, false
	w.Attempted, w.LookupOnly = false, false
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
		p.state.clearIssue(key, "link_failed")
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
			if rejectedMetadata(err) {
				p.terminal(w, "retire_failed")
				return nil
			}
			return p.failedWork(w, "retire_failed")
		}
		return p.retire(w, items[0])
	}
	return p.apply(w)
}
func (p *slicePublisher) retire(w sliceWork, item WorkItem) error {
	return p.retireAttempt(w, item, true, false)
}
func (p *slicePublisher) retireAttempt(w sliceWork, item WorkItem, retry, stripped bool) error {
	if !strings.EqualFold(item.Project, p.o.Project) || !strings.EqualFold(item.Type, p.o.SliceType) || item.Parent != workItemID(w.Ref) {
		p.rejected(w, "marker_elsewhere", nil, "identity")
		return nil
	}
	active, retired := w.markers(p.o.Instance)
	tags := slices.DeleteFunc(slices.Clone(item.Tags), func(tag string) bool { return strings.EqualFold(tag, active) })
	if !includesFold(tags, retired) {
		tags = append(tags, retired)
	}
	var ops []patchOp
	if !slices.Equal(tags, item.Tags) {
		ops = append(ops, patchOp{"add", "/fields/System.Tags", strings.Join(tags, "; ")})
	}
	stateIndex := -1
	target := p.o.childTargetState(p.o.SliceType, "dropped")
	if !stripped && target != "" && !strings.EqualFold(item.State, target) {
		stateIndex = len(ops)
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
	var err error
	if len(ops) > 0 {
		_, err = p.az.patch(p.ctx, p.o, item, ops, "")
	}
	if err != nil && missingChild(err) {
		p.terminal(w, "child_missing")
		return nil
	}
	if p.roundHold(w, err) {
		return p.deferWork(w)
	}
	var exit *azExitError
	invalidRetirementState := stripped
	if err != nil && !conflictStatus(err) && errors.As(err, &exit) && exit.StatusCode < 500 && exit.StatusCode != 408 && stateIndex >= 0 && p.invalidState(w, item, target, len(ops) == 1) {
		invalidRetirementState = true
		p.state.issue(w, "invalid_state", p.notes)
		ops = slices.Delete(ops, stateIndex, stateIndex+1)
		err = nil
		if len(ops) > 0 && !p.state.Round.RateLimited {
			_, err = p.az.patch(p.ctx, p.o, item, ops, "")
		}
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
		if conflictStatus(err) {
			return p.retryConflict(w, retry, invalidRetirementState)
		}
		if rejectedMetadata(err) {
			p.rejected(w, "retire_failed", err, "retire")
			return nil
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

func (p *slicePublisher) terminal(w sliceWork, code string) {
	delete(p.state.Pending, w.key())
	delete(p.state.Ambiguous, w.key())
	if (code == "child_update_failed" || code == "retry_exhausted") && w.ID > 0 && !w.Finalize && !w.Retire {
		p.state.bind(w)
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
	unknown := map[string]sliceWork{}
	for _, entries := range []map[string]sliceWork{p.state.Pending, p.state.Ambiguous} {
		for key, w := range entries {
			if w.Ref == r.Ref && w.ID == 0 {
				unknown[key] = w
			}
		}
	}
	unknownKeys := make([]string, 0, len(unknown))
	for key := range unknown {
		unknownKeys = append(unknownKeys, key)
	}
	slices.Sort(unknownKeys)
	var unresolved []sliceWork
	for _, key := range unknownKeys {
		w := unknown[key]
		if uncertainCreate(w) || w.LookupOnly {
			if p.state.Round.RateLimited {
				return fmt.Errorf("child completion held: cursor must stay unchanged")
			}
			child, retired, code, err := p.az.findSlice(p.ctx, p.o, w)
			hold := p.roundHold(w, err)
			if hold || err != nil && !rejectedMetadata(err) {
				if !hold {
					p.state.issue(w, "lookup_failed", p.notes)
				}
				if e := p.commit(); e != nil {
					return e
				}
				return fmt.Errorf("child completion held: cursor must stay unchanged")
			}
			if err == nil && code == "" && child.ID > 0 && !retired {
				w.ID = child.ID
				w.LookupOnly, w.Attempted = false, false
				w = p.resetFailures(w)
				p.state.Slices[key] = w
			} else if !retired || err != nil || code != "" {
				unresolved = append(unresolved, w)
				continue
			}
		}
		delete(p.state.Pending, key)
		delete(p.state.Ambiguous, key)
	}
	for _, w := range unresolved {
		delete(p.state.Pending, w.key())
		delete(p.state.Ambiguous, w.key())
	}
	p.state.completeExhausted(r.Ref, r.AdoptedSeq)
	p.state.clearFinishedIssues(r.Ref, r.AdoptedSeq)
	for _, w := range unresolved {
		p.state.clearIssue(w.key(), "")
		p.state.issue(w, "completion_unresolved", p.notes)
	}
	if h := p.state.MetronomeHealth; h != nil {
		for key, issue := range h.Omitted {
			if strings.HasPrefix(key, "scope:") && issue.Ref == r.Ref && issue.Adopted <= r.AdoptedSeq && issue.Completing == 0 && issue.Code != "completion_unresolved" {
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
	parentEntry.Linked = nil
	if parentTracked {
		p.state.Items[r.Ref] = parentEntry
	}
	keys := make([]string, 0, len(work))
	for key, w := range work {
		before := w
		if !w.Retire && !(r.Transition == "done" && slices.Contains(r.DroppedSlices, w.SliceID)) {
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
		work[key] = w
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		w := work[key]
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
		if _, pending := p.state.Pending[key]; pending {
			return fmt.Errorf("child completion held: publisher progress saved; cursor must stay unchanged")
		}
	}
	p.state.clearFinishedScopes()
	delete(p.state.Items, r.Ref)
	if parentTracked {
		p.state.Items[r.Ref] = parentEntry
	}
	return p.commit()
}

func (p *slicePublisher) withFailure(w sliceWork) sliceWork {
	round := ""
	if p.o.RoundID != "" {
		round = issueDigest(p.o.RoundID)
	}
	if w.Failures == 0 || (!p.failed[w.key()] && (round == "" || w.FailedRound != round)) {
		w.Failures = min(w.Failures+1, p.retryLimit(w))
		w.FailedRound = round
	}
	if w.Since == 0 && ageFloored(w) {
		w.Since = p.o.now().Unix()
	}
	return w
}

func (p *slicePublisher) failedWork(w sliceWork, code string) error {
	for _, entries := range []map[string]sliceWork{p.state.Pending, p.state.Ambiguous} {
		if prior, ok := entries[w.key()]; ok && prior.ID == w.ID && samePayload(prior, w) && prior.Failures > w.Failures {
			w.Failures, w.FailedRound = prior.Failures, prior.FailedRound
		}
	}
	w = p.withFailure(w)
	if p.failed == nil {
		p.failed = map[string]bool{}
	}
	p.failed[w.key()] = true
	if p.exhausted(w) {
		marker, _ := w.markers(p.o.Instance)
		reason := "retry_exhausted (" + code + ") " + marker
		if w.Finalize {
			delete(p.state.Pending, w.key())
			delete(p.state.Ambiguous, w.key())
			delete(p.state.Slices, w.key())
			p.state.unresolved(w, reason, p.notes)
			return p.commit()
		}
		p.terminal(w, "retry_exhausted")
		for i := range p.state.MetronomeHealth.Issues {
			issue := &p.state.MetronomeHealth.Issues[i]
			if issue.Key == w.key() && issue.Code == "retry_exhausted" {
				issue.Summary = "slice " + w.SliceID + ": " + reason
			}
		}
		fmt.Fprintf(p.notes, "%s: slice %s: %s\n", w.Ref, w.SliceID, reason)
		return p.commit()
	}
	p.state.issue(w, code, p.notes)
	return p.deferWork(w)
}

func resetRetry(w sliceWork) sliceWork {
	w.Failures, w.FailedRound, w.Since = 0, "", 0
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
	return a.Title == b.Title && a.State == b.State && slices.Equal(a.Links, b.Links) && a.Retire == b.Retire && a.Finalize == b.Finalize &&
		slices.Equal(a.After, b.After) && a.SyncLinks == b.SyncLinks
}
func retryType(w sliceWork) string {
	switch {
	case w.Retire:
		return "retire"
	case w.ID > 0:
		return "update"
	case w.LookupOnly && !w.Attempted:
		return "lookup"
	}
	return "create"
}

func (p *slicePublisher) retryLimit(w sliceWork) int {
	policy := p.o.retry()
	return map[string]int{"create": policy.Create, "update": policy.Update, "retire": policy.Retire, "lookup": policy.Lookup}[retryType(w)]
}

func (p *slicePublisher) exhausted(w sliceWork) bool {
	if w.Failures < p.retryLimit(w) {
		return false
	}
	if ageFloored(w) {
		return p.o.now().Sub(time.Unix(w.Since, 0)) >= p.o.retry().CreateMinAge
	}
	return true
}

func ageFloored(w sliceWork) bool { return retryType(w) == "create" || uncertainCreate(w) }
func (p *slicePublisher) holdRound() {
	p.hold = true
	p.state.Round.Hold, p.state.Round.RateLimited = true, true
}
func (p *slicePublisher) roundHold(w sliceWork, err error) bool {
	code := roundHoldCode(err)
	if code == "" {
		return false
	}
	p.holdRound()
	if preHTTPCode(code) {
		p.state.preHTTPIssue(code, p.notes)
	} else {
		p.state.issue(w, code, p.notes)
	}
	return true
}

func (p *slicePublisher) parentFailure(err error) error {
	if code := roundHoldCode(err); preHTTPCode(code) {
		p.state.initMirror(p.o)
		p.state.preHTTPIssue(code, p.notes)
		if e := p.commit(); e != nil {
			return e
		}
	}
	return err
}

func (p *slicePublisher) invalidState(w sliceWork, item WorkItem, target string, stateOnly bool) bool {
	invalid, err := p.az.checkInvalidState(p.ctx, p.o, p.types, item, target, stateOnly)
	p.roundHold(w, err)
	return invalid
}

func (p *slicePublisher) retryConflict(w sliceWork, retry, stripped bool) error {
	code := "child_update_failed"
	if w.Retire {
		code = "retire_failed"
	}
	if !retry {
		return p.failedWork(w, code)
	}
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
		if rejectedMetadata(err) {
			p.rejected(w, code, err, "read")
			return nil
		}
		return p.failedWork(w, code)
	}
	if w.Retire {
		return p.retireAttempt(w, items[0], false, stripped)
	}
	return p.updateItemAttempt(w, items[0], false)
}
func (p *slicePublisher) rejected(w sliceWork, code string, err error, op string) {
	if !w.Finalize {
		p.terminal(w, code)
		return
	}
	reason := fmt.Sprintf("AB#%d marker_elsewhere", w.ID)
	if err != nil {
		var exit *azExitError
		if !errors.As(err, &exit) {
			return
		}
		reason = fmt.Sprintf("AB#%d HTTP %d", w.ID, exit.StatusCode)
	}
	delete(p.state.Pending, w.key())
	delete(p.state.Ambiguous, w.key())
	delete(p.state.Slices, w.key())
	p.state.unresolved(w, reason, p.notes)
	if err != nil {
		for n := range p.state.MetronomeHealth.Issues {
			i := &p.state.MetronomeHealth.Issues[n]
			if i.Key == w.key() && i.Code == "completion_unresolved" {
				i.Summary += " (" + op + ")"
			}
		}
	}
}
