package flow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	SlackAskPost    = "post"
	SlackAskMove    = "move"
	SlackAskClose   = "close"
	SlackAskDisable = "disable"
)

type SlackAskSpan struct {
	FlagID   string `json:"flag_id"`
	Person   string `json:"person"`
	OwnedSeq int64  `json:"owned_seq"`
}

type SlackAskCoordinates struct {
	Team    string `json:"team_id"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

var slackAskSlackID = regexp.MustCompile(`^[A-Z0-9]+$`)
var slackAskTimestamp = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

type SlackAskMessage struct {
	SlackAskSpan
	Op            string  `json:"op"`
	Recipient     string  `json:"recipient_id,omitempty"`
	Action        string  `json:"action,omitempty"`
	PlanRevision  int64   `json:"plan_revision,omitempty"`
	AmendRevision int64   `json:"amend_revision,omitempty"`
	Tier          *int    `json:"tier,omitempty"`
	PostedRef     *string `json:"posted_ref,omitempty"`
	PostedTitle   *string `json:"posted_title,omitempty"`
	SlackAskCoordinates
}

func (m SlackAskMessage) RequestID() string {
	return fmt.Sprintf("slack-ask:%s:%s:%d:%s", m.FlagID, m.Person, m.OwnedSeq, m.Op)
}

func ReservedSlackRequestID(value string) bool {
	for key := range strings.SplitSeq(value, ",") {
		key = strings.TrimSpace(key)
		if strings.HasPrefix(key, "slack:") || strings.HasPrefix(key, "slack-ask:") || strings.HasPrefix(key, "slack-digest:") {
			return true
		}
	}
	return false
}

type slackAskOwner struct {
	postedRef, postedTitle      *string
	fallbackRef, fallbackTitle  *string
	person                      string
	seq                         int64
	post                        SlackAskCoordinates
	recipient, action           string
	planRevision, amendRevision int64
	tier                        *int
	disabled                    bool
	edited                      bool
}

type SlackAsk struct {
	Action                      string
	PlanRevision, AmendRevision int64
	Tier, SliceCount            int
	Affected                    []int
	Decisions                   []PlanDecision
	SlackAskSpan
	ItemID, Ref, Title, SliceID, Question string
	Ask                                   AskType
	Signoff, Off, Digest                  bool
	Op, NextOwner, Resolution, Resolver   string
	Post                                  SlackAskCoordinates
}

func (a SlackAsk) Equal(b SlackAsk) bool { return reflect.DeepEqual(a, b) }

func (s *State) slackAskOwner(span SlackAskSpan) (int, bool) {
	owners := s.slackAskOwners[span.FlagID]
	index, ok := slices.BinarySearchFunc(owners, span.OwnedSeq, func(owner slackAskOwner, seq int64) int {
		return cmp.Compare(owner.seq, seq)
	})
	return index, ok && owners[index].person == span.Person
}

func (s *State) slackAskTerminal(f *Flag, index int) string {
	if index+1 < len(s.slackAskOwners[f.ID]) {
		return SlackAskMove
	}
	if f.Closed {
		return SlackAskClose
	}
	return ""
}

func (s *State) slackAsk(f *Flag, index int, now time.Time) (SlackAsk, bool) {
	owners := s.slackAskOwners[f.ID]
	owner := owners[index]
	view := SlackAsk{SlackAskSpan: SlackAskSpan{FlagID: f.ID, Person: owner.person, OwnedSeq: owner.seq}, Post: owner.post}
	switch view.Op = s.slackAskTerminal(f, index); view.Op {
	case SlackAskMove, SlackAskClose:
		if owner.post == (SlackAskCoordinates{}) || owner.edited {
			return SlackAsk{}, false
		}
		view.Ask, view.Question = f.Ask, f.Question
		item := s.Items[f.itemID]
		if item == nil {
			_, item = s.waitSubject(f.Subject)
		}
		if item != nil {
			view.ItemID, view.Ref, view.Title = item.ID, item.Ref, item.Title
		}
		if f.Subject.Kind == SubjectSlice {
			view.SliceID = f.Subject.ID
		}
		owner.applyHeader(&view)
		view.PlanRevision, view.AmendRevision = owner.planRevision, owner.amendRevision
		if view.Op == SlackAskMove {
			view.NextOwner = owners[index+1].person
		} else if f.Outcome == "timed_out" {
			view.Resolution = "Timed out"
		} else {
			view.Resolver = f.AnsweredBy
			switch f.resolution {
			case flagAnswered:
				view.Resolution = "Answered"
			case flagClosedWithoutAnswer:
				view.Resolution = "Closed without answer"
				if f.Ask == AskReview || f.Ask == AskMerge {
					switch f.Answer {
					case "PR merged":
						view.Resolution, view.Resolver = "Closed: PR merged", ""
					case "PR closed", "PR closed without merging":
						view.Resolution, view.Resolver = "Closed: PR closed", ""
					case "PR approved", "PR changes requested", "review rework requested":
						if f.Ask == AskReview {
							view.Resolution, view.Resolver = "Closed: review submitted", ""
						}
					}
				}
			default:
				view.Resolution = "Resolved"
			}
		}
	default:
		if f.answerTimedOut(now) || !(f.Ask.Valid() || f.Ask == AskAutoMergeHold || f.Ask == AskMerge || f.Ask == AskReview) {
			return SlackAsk{}, false
		}
		_, item := s.waitSubject(f.Subject)
		if item == nil {
			return SlackAsk{}, false
		}
		view.Op, view.Ask, view.Question = SlackAskPost, f.Ask, f.Question
		view.ItemID, view.Ref, view.Title = item.ID, item.Ref, item.Title
		if f.Subject.Kind == SubjectSlice {
			view.SliceID = f.Subject.ID
		}
		view.Signoff = item.ReleaseSignoff == f.ID
		mode := s.PersonSettings(owner.person).NotifySlack.Mode
		view.Off, view.Digest = mode == "off", mode == "digest"
	}
	return view, true
}

func (e *Engine) SlackAsks() []SlackAsk {
	var asks []SlackAsk
	e.View(func(s *State) {
		if e.uncertainSlackReceipt != nil {
			return
		}
		now := e.clock()
		for _, flag := range s.Flags {
			for index := range s.slackAskOwners[flag.ID] {
				if view, ok := s.slackAsk(flag, index, now); ok && !view.Digest {
					e.slackAskAction(&view, flag, now)
					e.slackAskDisable(&view, &s.slackAskOwners[flag.ID][index])
					asks = append(asks, view)
				}
			}
		}
	})
	return asks
}

func (e *Engine) SlackAsk(span SlackAskSpan) (SlackAsk, bool) {
	var view SlackAsk
	var ok bool
	e.View(func(s *State) {
		if e.uncertainSlackReceipt != nil {
			return
		}
		if flag := s.Flags[span.FlagID]; flag != nil {
			if index, found := s.slackAskOwner(span); found {
				now := e.clock()
				view, ok = s.slackAsk(flag, index, now)
				ok = ok && !view.Digest
				if ok {
					e.slackAskAction(&view, flag, now)
					e.slackAskDisable(&view, &s.slackAskOwners[flag.ID][index])
				}
			}
		}
	})
	return view, ok
}

func (s *State) validateSlackAskMessage(m SlackAskMessage) (*slackAskOwner, error) {
	flag := s.Flags[m.FlagID]
	for _, field := range []*string{m.PostedRef, m.PostedTitle} {
		if field != nil && (m.Op != SlackAskPost || !utf8.ValidString(*field) || utf8.RuneCountInString(*field) > 160 || strings.IndexFunc(*field, func(char rune) bool { return unicode.IsControl(char) || unicode.Is(unicode.Cf, char) }) >= 0) {
			return nil, fail(CodeConflict, "invalid Slack ask posted context")
		}
	}
	if m.Tier != nil && (*m.Tier < 0 || *m.Tier >= 3) {
		return nil, fail(CodeConflict, "invalid Slack ask tier receipt")
	}
	revision := (m.PlanRevision > 0 && m.AmendRevision == 0) || (m.AmendRevision > 0 && m.PlanRevision == 0)
	noRevision := m.PlanRevision == 0 && m.AmendRevision == 0
	buttonless := m.Action == "" && m.Recipient == "" && m.Tier == nil
	standard := buttonless && noRevision
	approvalLayout := buttonless && revision
	answer := m.Action == "answer" && slackAskSlackID.MatchString(m.Recipient) && m.Tier == nil && noRevision
	approval := m.Action == "approve" && slackAskSlackID.MatchString(m.Recipient) && revision
	if !standard && (m.Op != SlackAskPost || !(approvalLayout || answer || approval)) {
		return nil, fail(CodeConflict, "invalid Slack ask action receipt")
	}
	if flag != nil && m.Person != "" && m.OwnedSeq > 0 && m.OwnedSeq <= s.lastSeq &&
		slackAskSlackID.MatchString(m.Team) && slackAskSlackID.MatchString(m.Channel) && slackAskTimestamp.MatchString(m.TS) {
		if index, ok := s.slackAskOwner(m.SlackAskSpan); ok {
			owner := &s.slackAskOwners[m.FlagID][index]
			if m.Op == SlackAskPost && owner.post == (SlackAskCoordinates{}) ||
				m.Op == SlackAskDisable && (owner.action == "approve" || owner.action == "answer") && !owner.disabled && owner.post == m.SlackAskCoordinates ||
				(m.Op == SlackAskMove || m.Op == SlackAskClose) && !owner.edited &&
					owner.post == m.SlackAskCoordinates && m.Op == s.slackAskTerminal(flag, index) {
				return owner, nil
			}
		}
	}
	return nil, fail(CodeConflict, "Slack ask receipt does not match its ownership span")
}

func (s *State) applySlackAskMessage(event Event) error {
	m, err := decodeSlackReceipt[SlackAskMessage](event.Data)
	if err != nil {
		return err
	}
	if event.Actor != "metronome" || event.Auth != nil || event.ID != eventID(m.RequestID(), 0) ||
		m.OwnedSeq >= event.Seq {
		return fail(CodeConflict, "invalid Slack ask receipt")
	}
	owner, err := s.validateSlackAskMessage(m)
	if err != nil {
		return err
	}
	if m.Op == SlackAskPost {
		owner.post = m.SlackAskCoordinates
		owner.postedRef, owner.postedTitle = cloneSlackText(m.PostedRef), cloneSlackText(m.PostedTitle)
		flag := s.Flags[m.FlagID]
		item := s.Items[flag.itemID]
		if item == nil {
			_, item = s.waitSubject(flag.Subject)
		}
		if item != nil {
			owner.fallbackRef, owner.fallbackTitle = cloneSlackText(&item.Ref), cloneSlackText(&item.Title)
		}
		owner.tier = cloneSlackTier(m.Tier)
		owner.recipient, owner.action, owner.planRevision, owner.amendRevision = m.Recipient, m.Action, m.PlanRevision, m.AmendRevision
	} else if m.Op == SlackAskDisable {
		owner.disabled = true
	} else {
		owner.edited = true
	}
	return nil
}

func (e *Engine) RecordSlackAskMessage(ctx context.Context, m SlackAskMessage) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.recordSlackReceipt(ctx, m.RequestID(), EvSlackAskMessage, m, func() error {
		_, err := e.state.validateSlackAskMessage(m)
		return err
	})
}

// These predicates mirror the invalidations performed by tick, without housekeeping writes.
func (s *State) tickWouldParkItem(it *Item, now time.Time, cfg Config) bool {
	if it.Status != ItemPlanning || s.tickRemoteHoldPending(it, now, cfg) {
		return false
	}
	for _, r := range s.Runs {
		if !r.Closed && r.Stage == "plan" && r.ItemID == it.ID && !now.Before(r.LeaseUntil.Add(cfg.StallTimeout)) {
			return true
		}
	}
	if it.PlanRunID == "" && !it.PlanStalledAt.IsZero() && !now.Before(it.PlanStalledAt.Add(cfg.StallTimeout)) && len(it.Proposal) == 0 && len(s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})) == 0 {
		return true
	}
	for _, f := range s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}) {
		if f.answerTimedOut(now) {
			return true
		}
	}
	return false
}

func (s *State) tickWouldParkAmend(it *Item, now time.Time, cfg Config) bool {
	if it.Status != ItemExecuting || it.Amend == nil || s.tickRemoteHoldPending(it, now, cfg) {
		return false
	}
	asks := s.amendAsks(it)
	if len(asks) == 0 {
		for _, r := range s.Runs {
			if !r.Closed && r.Stage == "plan" && r.ItemID == it.ID && !now.Before(r.LeaseUntil.Add(cfg.StallTimeout)) {
				return true
			}
		}
		if it.PlanRunID == "" && it.Amend.Phase == "queued" && !it.PlanStalledAt.IsZero() && !now.Before(it.PlanStalledAt.Add(cfg.StallTimeout)) {
			return true
		}
	}
	if !it.AmendPending() {
		for _, f := range s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID}) {
			if f.answerTimedOut(now) {
				return true
			}
		}
	}
	return false
}

func (s *State) tickWouldCloseFlag(f *Flag, now time.Time, cfg Config) bool {
	if f.Closed || f.DroppedPR != nil || f.UnconfirmedRemote != nil {
		return false
	}
	if f.answerTimedOut(now) {
		return true
	}
	if f.Subject.Kind == SubjectItem {
		it := s.Items[f.Subject.ID]
		if it == nil {
			return false
		}
		return s.tickWouldParkItem(it, now, cfg) || (s.tickWouldParkAmend(it, now, cfg) && (it.AutoApproval == nil || it.AutoApproval.NoticeID != f.ID))
	}
	sl := s.Slices[f.Subject.ID]
	if sl == nil {
		return false
	}
	if ask := sl.TriageAsk; ask != nil && !ask.Closed && ask.FlagID == f.ID && ((sl.Status != SliceApproved && sl.Status != SlicePROpen) || !sl.MatchesPR(ask.Repo, ask.Number) || sl.PR.HeadSHA != ask.HeadSHA) {
		return true
	}
	if f.Ask == AskReply && (sl.Status != SlicePROpen || sl.ReviewHold == nil || s.Workstreams[sl.Workstream].ReviewSettings().HoldAskAfterSeconds == 0) {
		return true
	}
	if f.Ask != AskReview && f.Ask != AskReply && f.Ask != AskMerge {
		return false
	}
	if sl.Status == SliceStalled && !now.Before(sl.StalledAt.Add(cfg.StallTimeout)) {
		return true
	}
	for _, r := range s.Runs {
		if !r.Closed && r.Stage != "plan" && r.Stage != "release" && r.SliceID == sl.ID && !now.Before(r.LeaseUntil.Add(cfg.StallTimeout)) {
			return true
		}
	}
	if sl.Status == SliceFlagged {
		for _, ask := range s.openFlagsFor(f.Subject) {
			if ask.answerTimedOut(now) {
				return true
			}
		}
	}
	return false
}

func (e *Engine) slackAskAction(view *SlackAsk, f *Flag, now time.Time) {
	if view.Op == SlackAskPost && e.canAnswerSlackFlag(f, view.SlackAskSpan, now) {
		view.Action = "answer"
		return
	}
	if view.Op != SlackAskPost || f.Closed || f.Ask != AskApprove || f.Subject.Kind != SubjectItem || (!e.cfg.SignIn && !e.boardActorLocked(view.Person)) || e.state.tickWouldCloseFlag(f, now, e.cfg) {
		return
	}
	it := e.state.Items[f.Subject.ID]
	tier, known := e.state.slackFlagTier(f)
	if it == nil || !canApprovePlan(e.state, e.cfg, it, view.Person) || !known || tier >= 3 {
		return
	}
	if it.AmendPending() {
		if it.Status != ItemExecuting || it.Amend.Flag != f.ID || it.AmendApprovalRefusal(view.Person) != nil || e.state.tickWouldParkAmend(it, now, e.cfg) {
			return
		}
		d := e.newDecider(now, view.Person, "")
		if d.validateAmend(it, it.Amend.Patch) != nil {
			return
		}
		view.AmendRevision, view.SliceCount = it.Amend.Revision, len(it.Amend.Patch)
		view.Affected = slices.Clone(it.Amend.Affected)
	} else {
		if it.Status != ItemPlanning || len(it.Proposal) == 0 || it.ProposalFlag != f.ID || e.state.planApprovalRefusal(it, view.Person) != nil || e.state.tickWouldParkItem(it, now, e.cfg) {
			return
		}
		view.PlanRevision, view.SliceCount = it.ProposalRevision, len(it.Proposal)
		for _, decision := range it.ProposalDecisions {
			decision.Options = slices.Clone(decision.Options)
			decision.Affects = slices.Clone(decision.Affects)
			view.Decisions = append(view.Decisions, decision)
		}
	}
	view.Action, view.Tier = "approve", tier
}

// SlackAskReceipt returns historical delivery evidence, including after a close or move.
func (e *Engine) SlackAskReceipt(flagID string, ownedSeq int64) (SlackAskMessage, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.slackAskReceiptLocked(flagID, ownedSeq)
}
func (e *Engine) slackAskReceiptLocked(flagID string, ownedSeq int64) (SlackAskMessage, bool) {
	for _, owner := range e.state.slackAskOwners[flagID] {
		if owner.seq == ownedSeq && owner.post != (SlackAskCoordinates{}) {
			return SlackAskMessage{SlackAskSpan: SlackAskSpan{FlagID: flagID, Person: owner.person, OwnedSeq: ownedSeq}, Op: SlackAskPost, SlackAskCoordinates: owner.post, Recipient: owner.recipient, Action: owner.action, PlanRevision: owner.planRevision, AmendRevision: owner.amendRevision, Tier: cloneSlackTier(owner.tier), PostedRef: cloneSlackText(owner.postedRef), PostedTitle: cloneSlackText(owner.postedTitle)}, true
		}
	}
	return SlackAskMessage{}, false
}

var ErrSlackCommitUncertain = errors.New("Slack approval commit outcome is uncertain")

func (e *Engine) ApproveSlackPlan(ctx context.Context, actor, flagID string, ownedSeq int64, principal SlackDecision) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if AuthFrom(ctx) != nil {
		return Result{}, fail(CodeForbidden, "invalid Slack approval identity")
	}
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return Result{}, fail(CodeForbidden, "run tokens cannot approve")
	}
	f := e.state.Flags[flagID]
	if f != nil && e.cfg.SignIn && !canApprovePlan(e.state, e.cfg, e.state.Items[f.Subject.ID], actor) {
		return Result{}, fail(CodeForbidden, "approval requires an item owner with an active workstream role or distinct named approver")
	}
	requestID := fmt.Sprintf("slack-ask:approve:%s:%d", flagID, ownedSeq)
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	receipt, ok := e.slackAskReceiptLocked(flagID, ownedSeq)
	if !ok || receipt.Person != actor || receipt.Action != "approve" || receipt.Recipient != principal.User || receipt.Team != principal.Team || receipt.Channel != principal.Channel || receipt.TS != principal.TS {
		return Result{}, fail(CodeForbidden, "invalid Slack approval receipt")
	}

	audit := SlackDecisionAudit{Via: "slack", SlackTeam: principal.Team, SlackUser: principal.User}
	if f == nil {
		return Result{}, fail(CodeConflict, "unknown approval ask")
	}
	if start, exists := e.requestStart(requestID); exists {
		var prior []Event
		for index := start; index < len(e.events) && e.events[index].ID == eventID(requestID, index-start); index++ {
			ev := e.events[index]
			prior = append(prior, ev)
			var p struct {
				ItemID   string `json:"item_id"`
				Revision int64  `json:"revision"`
				*SlackDecisionAudit
			}
			if json.Unmarshal(ev.Data, &p) == nil && ev.Auth == nil && ev.Actor == actor && p.ItemID == f.Subject.ID && p.SlackDecisionAudit != nil && *p.SlackDecisionAudit == audit && ((ev.Type == EvPlanApproved && receipt.PlanRevision > 0 && p.Revision == receipt.PlanRevision) || (ev.Type == EvAmendApproved && receipt.AmendRevision > 0 && p.Revision == receipt.AmendRevision)) {
				return Result{Events: prior, Duplicate: true}, nil
			}
		}
		return Result{}, fail(CodeConflict, "different Slack approval replay")
	}
	now := e.clock()
	view, valid := e.state.slackAsk(f, len(e.state.slackAskOwners[flagID])-1, now)
	if !valid || view.SlackAskSpan != receipt.SlackAskSpan {
		return Result{}, fail(CodeConflict, "stale Slack approval")
	}
	e.slackAskAction(&view, f, now)
	owner := e.state.slackAskOwners[flagID][len(e.state.slackAskOwners[flagID])-1]
	if view.Action != "approve" || view.PlanRevision != receipt.PlanRevision ||
		view.AmendRevision != receipt.AmendRevision || receipt.Tier == nil || view.Tier != *receipt.Tier || owner.disabled {
		return Result{}, fail(CodeConflict, "approval requires the board")
	}
	it := e.state.Items[f.Subject.ID]
	d := e.newDecider(now, actor, requestID)
	if receipt.AmendRevision > 0 {
		if err := d.approveAmend(it, &receipt.AmendRevision, nil, nil); err != nil {
			return Result{}, err
		}
	} else {
		rev, err := proposalPrecondition(it, &receipt.PlanRevision)
		if err != nil {
			return Result{}, err
		}
		d.approvePlan(it, it.PredictedTier, rev, nil, nil)
	}
	// Annotate only the direct approval; proposal confirmation effects remain unchanged.
	for index, ev := range d.events {
		if ev.Type == EvPlanApproved {
			var p planApproved
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				return Result{}, err
			}
			p.SlackDecisionAudit = &audit
			data, err := json.Marshal(p)
			if err != nil {
				return Result{}, err
			}
			d.events[index].Data = data
		}
		if ev.Type == EvAmendApproved {
			var p amendConfirmation
			if err := json.Unmarshal(ev.Data, &p); err != nil {
				return Result{}, err
			}
			p.SlackDecisionAudit = &audit
			data, err := json.Marshal(p)
			if err != nil {
				return Result{}, err
			}
			d.events[index].Data = data
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result, err := e.commit(context.WithoutCancel(ctx), d)
	if err != nil {
		if e.uncertainSlackApprovals == nil {
			e.uncertainSlackApprovals = make(map[string]bool)
		}
		e.uncertainSlackApprovals[requestID] = true
		if _, guarded := e.store.(*slackApprovalFence); !guarded {
			e.store = &slackApprovalFence{Store: e.store}
		}
		return Result{}, fmt.Errorf("%w: %w", ErrSlackCommitUncertain, err)
	}
	return result, nil
}

// A receipt's tier is immutable evidence, never an alias of the caller's value.
func cloneSlackTier(tier *int) *int {
	if tier == nil {
		return nil
	}
	value := *tier
	return &value
}

// Disable an existing button permanently when its disclosed scope changes.
// Terminal edits take precedence and retain their independent receipt.
func (e *Engine) slackAskDisable(view *SlackAsk, owner *slackAskOwner) {
	if view.Op != SlackAskPost {
		return
	}
	if owner.disabled {
		view.Action = ""
		return
	}
	if owner.action == "answer" && view.Action != "answer" {
		view.Op, view.Action = SlackAskDisable, ""
		owner.applyHeader(view)
	}
	if owner.action == "approve" && (view.Action != "approve" || owner.tier == nil || view.Tier != *owner.tier || view.PlanRevision != owner.planRevision || view.AmendRevision != owner.amendRevision) {
		view.Op, view.Action = SlackAskDisable, ""
		view.PlanRevision, view.AmendRevision = owner.planRevision, owner.amendRevision
		view.Decisions, view.Affected = nil, nil
		view.Tier, view.SliceCount = 0, 0
		owner.applyHeader(view)
	}
}

func cloneSlackText(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (owner slackAskOwner) applyHeader(view *SlackAsk) {
	if owner.postedRef != nil {
		view.Ref = *owner.postedRef
	} else if owner.fallbackRef != nil {
		view.Ref = *owner.fallbackRef
	}
	if owner.postedTitle != nil {
		view.Title = *owner.postedTitle
	} else if owner.fallbackTitle != nil {
		view.Title = *owner.fallbackTitle
	}
}

func (s *State) tickRemoteHoldPending(it *Item, now time.Time, cfg Config) bool {
	d := &decider{s: s, now: now, cfg: cfg}
	subject := Subject{Kind: SubjectItem, ID: it.ID}
	if d.remoteHoldPending(subject) {
		return true
	}
	for _, run := range s.Runs {
		if run.Closed || run.Stage != "plan" || run.ItemID != it.ID {
			continue
		}
		if !now.Before(run.LeaseUntil) && d.needsRemoteHold(run, runClosed{RunID: run.ID, Reason: CloseLeaseExpired}) {
			return true
		}
		if it.Status == ItemExecuting && it.Amend != nil && !it.AmendPending() {
			for _, flag := range s.openFlagsFor(subject) {
				if flag.answerTimedOut(now) && d.needsRemoteHold(run, runClosed{RunID: run.ID, Reason: CloseSuperseded}) {
					return true
				}
			}
		}
	}
	return false
}
