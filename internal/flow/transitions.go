package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"time"
)

const TransitionClaimReleased = "claim_released"
const TransitionSliceCreated = "slice_created"
const TransitionSliceUpdated = "slice_updated"
const TransitionSliceSuperseded = "slice_superseded"
const TransitionSliceDropped = "slice_dropped"

type Transition struct {
	DroppedSlices   []string         `json:"dropped_slices,omitempty"`
	Seq             int64            `json:"seq"`
	At              time.Time        `json:"at"`
	Workstream      string           `json:"workstream"`
	ItemID          string           `json:"item_id"`
	Ref             string           `json:"ref"`
	SliceID         string           `json:"slice_id,omitempty"`
	Transition      string           `json:"transition"`
	From            string           `json:"from,omitempty"`
	PR              *TransitionPR    `json:"pr,omitempty"`
	Actor           string           `json:"actor"`
	Runner          string           `json:"runner,omitempty"`
	Branch          string           `json:"branch,omitempty"`
	Ask             *TransitionAsk   `json:"ask,omitempty"`
	Takeover        *Takeover        `json:"takeover,omitempty"`
	AdoptedSeq      int64            `json:"adopted_seq,omitempty"`
	PlanGen         int              `json:"plan_gen,omitempty"`
	SliceCreatedSeq int64            `json:"slice_created_seq,omitempty"`
	SliceTitle      string           `json:"slice_title,omitempty"`
	SliceAfter      []string         `json:"slice_after,omitempty"`
	SliceAfterSeq   map[string]int64 `json:"slice_after_seq,omitempty"`
	SliceCutover    int64            `json:"slice_cutover,omitempty"`
	Superseded      bool             `json:"superseded,omitempty"`
	SliceSourceRef  string           `json:"slice_source_ref,omitempty"`
	takeoverSeq     int64
	releaseClaim    bool
}

type TransitionPR struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Head   string `json:"head"`
}

type TransitionAsk struct {
	ID       string  `json:"id"`
	Type     AskType `json:"type"`
	Question string  `json:"question"`
	Owner    string  `json:"owner"`
	Answer   string  `json:"answer,omitempty"`
}

func (s *State) ApplyTransitions(e Event) ([]Transition, error) {
	// Repository renames and archival changes have no lifecycle transitions.
	if e.Type == EvRepoRenamed || e.Type == EvWorkstreamArchived || e.Type == EvWorkstreamUnarchived {
		return nil, s.Apply(e)
	}
	var p struct {
		ItemID  string  `json:"item_id"`
		SliceID string  `json:"slice_id"`
		RunID   string  `json:"run_id"`
		FlagID  string  `json:"flag_id"`
		Signoff string  `json:"signoff"`
		Outcome string  `json:"outcome"`
		Reason  string  `json:"reason"`
		Subject Subject `json:"subject"`
	}
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return nil, err
	}
	if p.SliceID == "" && s.Runs[p.RunID] != nil {
		p.SliceID = s.Runs[p.RunID].SliceID
		if s.Runs[p.RunID].ItemID != "" {
			p.ItemID = s.Runs[p.RunID].ItemID
		}
	}
	if f := s.Flags[p.FlagID]; f != nil {
		p.Subject = f.Subject
	}
	if p.Subject.Kind == SubjectSlice {
		p.SliceID = p.Subject.ID
	}
	if p.Subject.Kind == SubjectItem {
		p.ItemID = p.Subject.ID
	}
	if p.ItemID == "" && s.Slices[p.SliceID] != nil {
		p.ItemID = s.Slices[p.SliceID].ItemID
	}
	it := s.Items[p.ItemID]
	var before ItemStatus
	old := map[string]Slice{}
	var oldOrder []string
	if it != nil {
		before = it.Status
		oldOrder = slices.Clone(it.Slices)
		for _, id := range it.Slices {
			prior := *s.Slices[id]
			prior.After = slices.Clone(prior.After)
			old[id] = prior
		}
	}
	if err := s.Apply(e); err != nil {
		return nil, err
	}
	if e.Type == EvPRAdopted {
		it = s.Items[p.ItemID]
	}
	if it == nil {
		return nil, nil
	}
	base := Transition{Seq: e.Seq, At: e.At, Workstream: it.Workstream, ItemID: it.ID, Ref: it.Ref, Actor: e.Actor}
	if it.Takeover != nil {
		takeover := *it.Takeover
		base.Takeover = &takeover
		base.takeoverSeq = it.takeoverSeq
	}
	if e.Type == EvPRAdopted {
		sl := s.Slices[p.SliceID]
		adopted := base
		adopted.Transition, adopted.SliceID, adopted.Branch = "adopted", sl.ID, sl.Branch
		adopted.PlanGen, adopted.SliceCreatedSeq = sl.planGen, sl.createdSeq
		adopted.PR = &TransitionPR{Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA}
		created := s.sliceLifecycleTransition(base, sl, TransitionSliceCreated)
		base.From, base.Transition = string(before), string(ItemExecuting)
		return []Transition{created, adopted, base}, nil
	}
	withSlice := func(t Transition, id string) Transition {
		t.SliceID = id
		if sl := s.Slices[id]; sl != nil {
			t.PlanGen, t.SliceCreatedSeq = sl.planGen, sl.createdSeq
			if sl.PR != nil {
				t.PR = &TransitionPR{Repo: sl.PR.Repo, Number: sl.PR.Number, Head: sl.PR.HeadSHA}
			}
		}
		return t
	}
	var out []Transition
	switch e.Type {
	case EvPlanApproved, EvAmendApproved:
		for _, id := range it.Slices {
			if _, exists := old[id]; !exists {
				out = append(out, s.sliceLifecycleTransition(base, s.Slices[id], TransitionSliceCreated))
			}
		}
		if e.Type == EvAmendApproved {
			for _, id := range it.Slices {
				prior, exists := old[id]
				sl := s.Slices[id]
				if exists && (prior.Title != sl.Title || !slices.Equal(prior.After, sl.After)) {
					out = append(out, s.sliceLifecycleTransition(base, sl, TransitionSliceUpdated))
				}
			}
		}
	case EvPlanSentBack:
		for _, id := range oldOrder {
			prior := old[id]
			t := base
			t.Transition, t.SliceID = TransitionSliceSuperseded, id
			t.PlanGen, t.SliceCreatedSeq = prior.planGen, prior.createdSeq
			out = append(out, t)
		}
	}
	release := base
	switch e.Type {
	case EvReleaseClaimed:
		release.Transition, release.Runner = EvReleaseClaimed, s.Runs[p.RunID].RunnerID
	case EvReleaseReported:
		release.Transition, release.Runner = EvReleaseReported, s.Runs[p.RunID].RunnerID
		if p.Outcome == "failed" {
			release.Transition = "release_failed"
		}
	case EvReleaseDone:
		if p.Signoff != "" {
			release.Transition = "release_signed_off"
		}
	}
	if release.Transition != "" {
		out = append(out, release)
	}
	if run := s.Runs[p.RunID]; run != nil && run.Stage == "plan" {
		t := base
		switch e.Type {
		case EvPlanClaimed:
			t.Transition, t.Runner = "plan_claimed", run.RunnerID
		case EvPlanProposed:
			t.Transition, t.Runner = "plan_proposed", run.RunnerID
		case EvRunClosed:
			switch run.ClosedReason {
			case CloseLeaseExpired, CloseReleased:
				t.Transition = "plan_stalled"
			case CloseSuperseded:
				t.Transition = "plan_superseded"
			case CloseFlagged:
				t.Transition = "plan_flagged"
			}
		}
		if t.Transition != "" {
			out = append(out, t)
		}
	}
	for _, id := range it.Slices {
		prior, exists := old[id]
		sl := s.Slices[id]
		if !exists || (prior.Status == sl.Status && prior.Rework == sl.Rework) {
			continue
		}
		t := withSlice(base, id)
		t.From = string(prior.Status)
		switch sl.Status {
		case SliceRunning:
			t.Transition = "claimed"
			if r := s.Runs[sl.RunID]; r != nil {
				t.Runner = r.RunnerID
			}
		case SliceSubmitted:
			t.Transition, t.Branch = "submitted", sl.Branch
		case SliceDropped:
			t.Transition = TransitionSliceDropped
		case SliceQueued:
			if sl.Rework && !prior.Rework {
				t.Transition = "rework"
			} else {
				t.Transition = "parked"
			}
		case SliceStalled:
			if sl.Rework && !prior.Rework {
				t.Transition = "rework"
			} else {
				t.Transition = "stalled"
				t.releaseClaim = e.Type == EvRunClosed && p.Reason == CloseReleased && it.SourceTarget != "" && s.lastClaimForItem(it, id)
			}
		default:
			t.Transition = string(sl.Status)
		}
		out = append(out, t)
	}
	if before != it.Status && it.Status != ItemShelved && before != ItemShelved {
		t := base
		t.From, t.Transition = string(before), string(it.Status)
		if it.Status == ItemDone || it.Status == ItemDropped {
			t.DroppedSlices = s.droppedSlices(it, "")
		}
		out = append(out, t)
	}
	if f := s.Flags[p.FlagID]; f != nil {
		t := withSlice(base, p.SliceID)
		switch e.Type {
		case EvFlagRaised:
			t.Transition = "asked"
		case EvFlagResolved:
			t.Transition = "answered"
		case EvFlagTimedOut:
			t.Transition = "ask_timed_out"
		}
		if t.Transition != "" {
			t.Ask = &TransitionAsk{ID: f.ID, Type: f.Ask, Question: f.Question, Owner: f.Owner, Answer: f.Answer}
			out = append(out, t)
			if e.Type == EvFlagRaised && f.Ask == AskReview {
				t.Transition = TransitionHumanReviewNeeded
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func (s *State) sliceLifecycleTransition(t Transition, sl *Slice, kind string) Transition {
	t.Transition, t.SliceID = kind, sl.ID
	t.PlanGen, t.SliceCreatedSeq = sl.planGen, sl.createdSeq
	t.SliceTitle, t.SliceAfter = sl.Title, slices.Clone(sl.After)
	if kind == TransitionSliceCreated {
		t.SliceSourceRef = sl.SourceRef
	}
	if len(sl.After) > 0 {
		t.SliceAfterSeq = make(map[string]int64, len(sl.After))
		for _, id := range sl.After {
			t.SliceAfterSeq[id] = s.Slices[id].createdSeq
		}
	}
	return t
}

const EvPublisherAdvanced = "publisher_advanced"
const MaxPublisherState = 256 * 1024

type PublisherCursor struct {
	Seq   int64           `json:"seq"`
	State json.RawMessage `json:"state,omitempty"`
}

type publisherAdvanced struct {
	Workstream    string `json:"workstream"`
	Publisher     string `json:"publisher"`
	PublishTarget string `json:"source_target,omitempty"`
	PublisherCursor
}

func publisherKey(ws, name, target string) string {
	if target != "" {
		return ws + "/" + name + "@" + target
	}
	return ws + "/" + name
}

func (e *Engine) Publisher(workstream, name string) (int64, json.RawMessage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.state.Publishers[workstream+"/"+name]
	return p.Seq, bytes.Clone(p.State)
}

func (e *Engine) Transitions(workstream string, after int64, limit int) ([]Transition, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.transitionsAfter(workstream, after, limit, nil, false)
}

func (e *Engine) transitionsAfter(workstream string, after int64, limit int, filter func(Transition) bool, lifecycle bool) ([]Transition, bool) {
	out := []Transition{}
	start := sort.Search(len(e.transitions), func(index int) bool { return e.transitions[index].Seq > after })
	for _, t := range e.transitions[start:] {
		t.Ref = e.state.canonicalRef(t.Ref)
		if t.PR != nil {
			pr := *t.PR
			pr.Repo = e.state.CanonicalRepo(pr.Repo)
			t.PR = &pr
		}
		if t.Workstream != workstream || (filter != nil && !filter(t)) {
			continue
		}
		if !lifecycle {
			switch t.Transition {
			case TransitionSliceCreated, TransitionSliceUpdated, TransitionSliceSuperseded:
				continue
			}
			t.PlanGen, t.SliceCreatedSeq = 0, 0
			t.SliceTitle, t.SliceAfter, t.SliceAfterSeq = "", nil, nil
			t.SliceCutover, t.Superseded = 0, false
		} else {
			t.SliceAfter = slices.Clone(t.SliceAfter)
			t.SliceAfterSeq = maps.Clone(t.SliceAfterSeq)
		}
		if limit > 0 && len(out) >= limit && t.Seq != out[len(out)-1].Seq {
			return out, true
		}
		t.DroppedSlices = slices.Clone(t.DroppedSlices)
		out = append(out, t)
	}
	return out, false
}

type PublishBatch struct {
	Workstream  string           `json:"workstream"`
	Publisher   string           `json:"publisher"`
	Cursor      int64            `json:"cursor"`
	State       json.RawMessage  `json:"state,omitempty"`
	Transitions []Transition     `json:"transitions"`
	More        bool             `json:"more"`
	AdoptedAway map[string]int64 `json:"adopted_away,omitempty"`
}

type BatchOptions struct{ SliceLifecycle bool }

func (e *Engine) PublisherBatch(workstream, name string, limit int) (PublishBatch, error) {
	return e.PublisherBatchWithOptions(workstream, name, limit, BatchOptions{})
}

func (e *Engine) PublisherBatchWithOptions(workstream, name string, limit int, options BatchOptions) (PublishBatch, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state.Workstreams[workstream] == nil {
		return PublishBatch{}, errUnknown("workstream", workstream)
	}
	if !workstreamName.MatchString(name) {
		return PublishBatch{}, fail(CodeInvalid, "invalid publisher name")
	}
	return e.publisherBatch(workstream, name, "", "", limit, options, 0), nil
}

func (e *Engine) SourcePublisherBatch(ctx context.Context, workstream, name string, limit int) (PublishBatch, error) {
	return e.SourcePublisherBatchWithOptions(ctx, workstream, name, limit, BatchOptions{})
}

func (e *Engine) SourcePublisherBatchWithOptions(ctx context.Context, workstream, name string, limit int, options BatchOptions) (PublishBatch, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	source, err := e.state.pairedSource(ctx, workstream, name)
	if err != nil {
		return PublishBatch{}, err
	}
	return e.publisherBatch(workstream, name, source.Target, source.PublishTarget, limit, options, source.SliceMirrorSince), nil
}

func (s *State) lastClaimForItem(it *Item, releasedSlice string) bool {
	for _, id := range it.Slices {
		sl := s.Slices[id]
		if id != releasedSlice && (sl.HoldsExecute || sl.HoldsReview) && !(sl.Status == SliceStalled && sl.Resume == ResumeDropped) {
			return false
		}
	}
	return true
}

func (e *Engine) publisherBatch(workstream, name, target, publishTarget string, limit int, options BatchOptions, cutover int64) PublishBatch {
	p := e.state.Publishers[publisherKey(workstream, name, publishTarget)]
	var filter func(Transition) bool
	if target != "" {
		filter = func(t Transition) bool {
			it := e.state.Items[t.ItemID]
			return it != nil && it.Source == name && it.SourceTarget == target && t.Seq > it.sourceAdoptedSeq
		}
	}
	transitions, more := e.transitionsAfter(workstream, p.Seq, limit, filter, options.SliceLifecycle)
	if options.SliceLifecycle {
		for index := range transitions {
			t := &transitions[index]
			it := e.state.Items[t.ItemID]
			if t.SliceID != "" {
				t.Superseded = e.state.Slices[t.SliceID] == nil || (it != nil && t.PlanGen < it.planGen)
			}
			if cutover > 0 && it != nil {
				t.SliceCutover = max(cutover, it.sourceAdoptedSeq)
			}
		}
	}
	batch := PublishBatch{Workstream: workstream, Publisher: name, Cursor: p.Seq, State: bytes.Clone(p.State), Transitions: transitions, More: more}
	if target != "" {
		for index := range batch.Transitions {
			transition := &batch.Transitions[index]
			transition.AdoptedSeq = e.state.Items[transition.ItemID].sourceAdoptedSeq
			if transition.AdoptedSeq > 0 && transition.takeoverSeq <= transition.AdoptedSeq {
				transition.Takeover = nil
			}
			if transition.releaseClaim {
				transition.Transition = TransitionClaimReleased
				transition.PR = nil
			}
		}
		for ref, seq := range e.state.adoptedFrom[sourceProvenance{workstream, name, target}] {
			if seq > p.Seq {
				if batch.AdoptedAway == nil {
					batch.AdoptedAway = map[string]int64{}
				}
				batch.AdoptedAway[ref] = seq
			}
		}
	}
	return batch
}

func (s *State) pairedSource(ctx context.Context, ws, name string) (*StoredSource, error) {
	var source *StoredSource
	if workstream := s.Workstreams[ws]; workstream != nil {
		source = workstream.Sources[name]
	}
	if rev, ok := ctx.Value(loopRevisionKey{}).(loopRevision); ok &&
		(rev.name != name || rev.workstream != ws || source == nil || rev.seq != source.Revision) {
		return nil, fail(CodeConflict, "source definition was replaced")
	}
	if source == nil || !source.Paired || source.Target == "" || source.PublishTarget == "" {
		return nil, errUnknown("paired source", name)
	}
	return source, nil
}

func (e *Engine) AdvanceSourcePublisher(ctx context.Context, actor, workstream, name string, after, seq int64, state json.RawMessage) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		source, err := d.s.pairedSource(ctx, workstream, name)
		if err != nil {
			return err
		}
		return d.advancePublisher(workstream, name, source.PublishTarget, after, seq, state)
	})
}

func (e *Engine) AdvancePublisher(ctx context.Context, actor, workstream, name string, after, seq int64, state json.RawMessage) (Result, error) {
	ctx = e.requirePermission(ctx, "manage", Subject{}, workstream)
	return e.execute(ctx, actor, "", func(d *decider) error {
		if d.s.Workstreams[workstream] == nil {
			return errUnknown("workstream", workstream)
		}
		if !workstreamName.MatchString(name) {
			return fail(CodeInvalid, "invalid publisher name")
		}
		if err := d.s.checkPublisherRevision(ctx, workstream, name); err != nil {
			return err
		}
		return d.advancePublisher(workstream, name, "", after, seq, state)
	})
}

func (d *decider) advancePublisher(workstream, name, target string, after, seq int64, state json.RawMessage) error {
	p := d.s.Publishers[publisherKey(workstream, name, target)]
	if p.Seq != after {
		return fail(CodeConflict, "publisher cursor changed")
	}
	if seq < after || seq > d.s.lastSeq {
		return fail(CodeInvalid, "invalid publisher sequence")
	}
	if state != nil {
		var compact bytes.Buffer
		if len(state) > MaxPublisherState || json.Compact(&compact, state) != nil {
			return fail(CodeInvalid, "invalid publisher state")
		}
		state = compact.Bytes()
	}
	if seq == after && (state == nil || bytes.Equal(state, p.State)) {
		return nil
	}
	d.emit(EvPublisherAdvanced, publisherAdvanced{Workstream: workstream, Publisher: name, PublishTarget: target, PublisherCursor: PublisherCursor{Seq: seq, State: state}})
	return nil
}
