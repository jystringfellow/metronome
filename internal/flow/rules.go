package flow

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxLiveRules       = 500
	maxRuleMatches     = 100
	maxRemovedPerOwner = 20
	maxRemovedPerWS    = 200
)

var errRuleReplay = fail(CodeForbidden, "request ID belongs to a rule command")

var ruleTriggers = map[string][]string{
	EvItemDone:           {EvItemDone, EvReleaseDone},
	EvPRReadyForReview:   {EvPRReadyForReview, EvReworkFixed},
	EvPRChangesRequested: {EvPRChangesRequested},
	EvFlagRaised:         {EvFlagRaised},
}

type RuleSpec struct {
	Trigger      string `json:"trigger,omitempty"`
	ApproverOnly bool   `json:"approver_only,omitempty"`
	CopiedFrom   string `json:"copied_from,omitempty"`
}

type Rule struct {
	ID           string    `json:"id"`
	Workstream   string    `json:"workstream"`
	Owner        string    `json:"owner"`
	Trigger      string    `json:"trigger"`
	ApproverOnly bool      `json:"approver_only"`
	CopiedFrom   string    `json:"copied_from,omitempty"`
	AddedSeq     int64     `json:"added_seq"`
	AddedAt      time.Time `json:"added_at"`
	RemovedSeq   int64     `json:"removed_seq,omitempty"`
	Dropped      int       `json:"dropped"`
	Pending      int       `json:"pending"`
	keys         []string
}

type ruleIndex struct{ ws, eventType string }

type ruleRef struct {
	Workstream string `json:"workstream"`
	RuleID     string `json:"rule_id"`
}

type ruleAdded struct {
	ruleRef
	Owner        string `json:"owner"`
	Trigger      string `json:"trigger"`
	ApproverOnly bool   `json:"approver_only"`
	CopiedFrom   string `json:"copied_from,omitempty"`
}

type RulePair struct {
	ID      string    `json:"id"`
	Match   string    `json:"match"`
	Kind    string    `json:"kind"`
	Person  string    `json:"person"`
	Since   time.Time `json:"since"`
	ItemID  string    `json:"item_id"`
	Ref     string    `json:"ref,omitempty"`
	SliceID string    `json:"slice_id,omitempty"`
	FlagID  string    `json:"flag_id,omitempty"`
	Trigger string    `json:"trigger"`
	Event   string    `json:"event"`
}

type RuleMatch struct {
	RulePair
	Rule, Workstream string
	Seq              int64
}

type RuleMatchRecord struct {
	Match  string `json:"match"`
	Person string `json:"person"`
}

type ruleMatchesNotified struct {
	Matches []RuleMatchRecord `json:"matches"`
}

type RuleRecordResult struct {
	Events   []Event `json:"events"`
	Recorded int     `json:"recorded"`
	Skipped  int     `json:"skipped"`
}

func RulePairID(match, person string) string {
	return fmt.Sprintf("r-%x", sha256.Sum256([]byte(notifyPairKey(match, person))))
}

func (s *State) matchRules(event Event) {
	var payload struct {
		ItemID  string  `json:"item_id"`
		SliceID string  `json:"slice_id"`
		FlagID  string  `json:"flag_id"`
		Subject Subject `json:"subject"`
	}
	if len(s.liveRules) == 0 {
		return
	}
	switch event.Type {
	case EvItemDone, EvReleaseDone, EvPRReadyForReview, EvReworkFixed, EvPRChangesRequested, EvFlagRaised:
		if json.Unmarshal(event.Data, &payload) != nil {
			return
		}
	default:
		return
	}
	subject := payload.Subject
	if event.Type != EvFlagRaised {
		if payload.SliceID != "" {
			subject = Subject{Kind: SubjectSlice, ID: payload.SliceID}
		} else {
			subject = Subject{Kind: SubjectItem, ID: payload.ItemID}
		}
	}
	ws, item := s.waitSubject(subject)
	if item == nil {
		return
	}
	var sliceID string
	var approvers []string
	if subject.Kind == SubjectSlice {
		sliceID = subject.ID
		approvers = s.Slices[sliceID].Approvers
	}
	for _, id := range s.liveRules[ruleIndex{ws, event.Type}] {
		rule := s.rules[id]
		if event.Seq <= rule.AddedSeq || (rule.ApproverOnly && !isRuleApprover(rule.Owner, item, approvers)) {
			continue
		}
		match := fmt.Sprintf("rule:%s@%d", id, event.Seq)
		key := notifyPairKey(match, rule.Owner)
		if len(rule.keys) == maxRuleMatches {
			delete(s.rulePending, rule.keys[0])
			rule.keys = rule.keys[1:]
			rule.Dropped++
		}
		pair := RulePair{ID: RulePairID(match, rule.Owner), Match: match, Kind: "rule", Person: rule.Owner,
			Since: event.At, ItemID: item.ID, Ref: item.Ref, SliceID: sliceID, FlagID: payload.FlagID,
			Trigger: rule.Trigger, Event: event.Type}
		s.rulePending[key] = RuleMatch{RulePair: pair, Rule: id, Workstream: ws, Seq: event.Seq}
		rule.keys = append(rule.keys, key)
		rule.Pending = len(rule.keys)
	}
}

func isRuleApprover(person string, item *Item, approvers []string) bool {
	for _, approver := range approvers {
		if approver == person && approver != "" {
			return true
		}
	}
	if slices.ContainsFunc(approvers, func(approver string) bool { return approver != "" }) {
		return false
	}
	if item.Approver != "" {
		return person == item.Approver
	}
	return person == item.Owner
}

func decodeRuleEvent(event Event, payload any) error {
	decoder := json.NewDecoder(bytes.NewReader(event.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("invalid %s payload", event.Type)
	}
	return nil
}

func (s *State) applyRuleEvent(event Event) error {
	switch event.Type {
	case EvRuleAdded:
		var payload ruleAdded
		if err := decodeRuleEvent(event, &payload); err != nil {
			return err
		}
		if payload.RuleID != fmt.Sprintf("N%d", s.nextRule+1) || ruleTriggers[payload.Trigger] == nil ||
			s.Workstreams[payload.Workstream] == nil || payload.Owner == "" || !ValidIdentity(payload.Owner) {
			return fmt.Errorf("invalid %s payload", event.Type)
		}
		s.nextRule++
		s.rules[payload.RuleID] = &Rule{ID: payload.RuleID, Workstream: payload.Workstream, Owner: payload.Owner,
			Trigger: payload.Trigger, ApproverOnly: payload.ApproverOnly, CopiedFrom: payload.CopiedFrom,
			AddedSeq: event.Seq, AddedAt: event.At}
		for _, kind := range ruleTriggers[payload.Trigger] {
			index := ruleIndex{payload.Workstream, kind}
			s.liveRules[index] = append(s.liveRules[index], payload.RuleID)
		}
	case EvRuleRemoved:
		var payload ruleRef
		if err := decodeRuleEvent(event, &payload); err != nil {
			return err
		}
		rule := s.rules[payload.RuleID]
		if rule == nil || rule.Workstream != payload.Workstream || rule.RemovedSeq != 0 {
			return fmt.Errorf("invalid %s payload", event.Type)
		}
		for _, kind := range ruleTriggers[rule.Trigger] {
			index := ruleIndex{rule.Workstream, kind}
			ids := slices.DeleteFunc(s.liveRules[index], func(id string) bool { return id == rule.ID })
			if len(ids) == 0 {
				delete(s.liveRules, index)
			} else {
				s.liveRules[index] = ids
			}
		}
		for _, key := range rule.keys {
			delete(s.rulePending, key)
			s.ruleReleased[key] = rule.ID
		}
		rule.RemovedSeq, rule.Pending = event.Seq, 0
		s.pruneRemovedRules(rule.Workstream)
	case EvRuleMatchesNotified:
		var payload ruleMatchesNotified
		if err := decodeRuleEvent(event, &payload); err != nil {
			return err
		}
		if len(payload.Matches) == 0 {
			return fmt.Errorf("invalid %s payload", event.Type)
		}
		for _, pair := range payload.Matches {
			key := notifyPairKey(pair.Match, pair.Person)
			ruleID := s.ruleReleased[key]
			if match, ok := s.rulePending[key]; ok {
				ruleID = match.Rule
				delete(s.rulePending, key)
				s.rules[ruleID].Pending--
			}
			if rule := s.rules[ruleID]; rule != nil {
				rule.keys = slices.DeleteFunc(rule.keys, func(queued string) bool { return queued == key })
			}
			delete(s.ruleReleased, key)
		}
	}
	return nil
}

func (s *State) pruneRemovedRules(ws string) {
	var removed []*Rule
	for _, rule := range s.rules {
		if rule.Workstream == ws && rule.RemovedSeq != 0 {
			removed = append(removed, rule)
		}
	}
	slices.SortFunc(removed, func(left, right *Rule) int {
		return cmp.Or(cmp.Compare(right.RemovedSeq, left.RemovedSeq), cmp.Compare(left.ID, right.ID))
	})
	owners := map[string]int{}
	retained := 0
	for _, rule := range removed {
		owners[rule.Owner]++
		if retained < maxRemovedPerWS && owners[rule.Owner] <= maxRemovedPerOwner {
			retained++
			continue
		}
		for _, key := range rule.keys {
			delete(s.ruleReleased, key)
		}
		delete(s.rules, rule.ID)
	}
}

func (e *Engine) ruleCommand(ctx context.Context, actor, requestID, ws, kind, target string, decide func(*decider) error) (Result, error) {
	if VerifiedAuth(ctx) == nil || actor == "" || !ValidIdentity(actor) {
		return Result{}, fail(CodeForbidden, "rules need a verified sign-in")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if start, ok := e.requestStart(requestID); ok {
		first := e.events[start]
		if first.Type != kind || first.Actor != actor || !sameClaimIdentity(first.Auth, AuthFrom(ctx)) {
			return Result{}, errRuleReplay
		}
		var payload ruleAdded
		if err := json.Unmarshal(first.Data, &payload); err != nil {
			return Result{}, err
		}
		priorTarget := payload.CopiedFrom
		if kind == EvRuleRemoved {
			priorTarget = payload.RuleID
		}
		if payload.Workstream != ws || priorTarget != target {
			return Result{}, errRuleReplay
		}
		var prior []Event
		for pos := start; pos < len(e.events) && e.events[pos].ID == eventID(requestID, pos-start); pos++ {
			if !ruleCommandEvent(e.events[pos]) {
				return Result{}, errRuleReplay
			}
			prior = append(prior, e.events[pos])
		}
		return Result{Events: prior, Duplicate: true}, nil
	}
	if e.state.Workstreams[ws] == nil {
		return Result{}, errUnknown("workstream", ws)
	}
	d := e.newDecider(e.clock(), actor, requestID)
	if err := decide(d); err != nil {
		return Result{}, err
	}
	return e.commit(ctx, d)
}

func (e *Engine) AddRule(ctx context.Context, actor, requestID, ws string, spec RuleSpec) (Result, error) {
	return e.ruleCommand(ctx, actor, requestID, ws, EvRuleAdded, spec.CopiedFrom, func(d *decider) error {
		if spec.CopiedFrom != "" {
			if spec.Trigger != "" || spec.ApproverOnly {
				return fail(CodeInvalid, "copied_from cannot be combined with a trigger or approver_only")
			}
			from := d.s.rules[spec.CopiedFrom]
			if from == nil || from.RemovedSeq != 0 || from.Workstream != ws {
				return errUnknown("live rule", spec.CopiedFrom)
			}
			spec.Trigger, spec.ApproverOnly = from.Trigger, from.ApproverOnly
		}
		if ruleTriggers[spec.Trigger] == nil {
			return fail(CodeInvalid, "unknown rule trigger")
		}
		count := 0
		for _, rule := range d.s.rules {
			if rule.RemovedSeq == 0 && rule.Workstream == ws {
				count++
				if rule.Owner == actor && rule.Trigger == spec.Trigger && rule.ApproverOnly == spec.ApproverOnly {
					return fail(CodeConflict, "rule already exists")
				}
			}
		}
		if count >= maxLiveRules {
			return fail(CodeConflict, "workstream has 500 live rules")
		}
		d.emit(EvRuleAdded, ruleAdded{ruleRef: ruleRef{Workstream: ws, RuleID: fmt.Sprintf("N%d", d.s.nextRule+1)},
			Owner: actor, Trigger: spec.Trigger, ApproverOnly: spec.ApproverOnly, CopiedFrom: spec.CopiedFrom})
		return nil
	})
}

func (e *Engine) RemoveRule(ctx context.Context, actor, requestID, ws, ruleID string) (Result, error) {
	return e.ruleCommand(ctx, actor, requestID, ws, EvRuleRemoved, ruleID, func(d *decider) error {
		rule := d.s.rules[ruleID]
		if rule == nil || rule.Workstream != ws {
			return errUnknown("rule", ruleID)
		}
		if rule.Owner != actor {
			return fail(CodeForbidden, "only the rule owner can remove it")
		}
		if rule.RemovedSeq == 0 {
			d.emit(EvRuleRemoved, ruleRef{Workstream: ws, RuleID: ruleID})
		}
		return nil
	})
}

func (e *Engine) Rules(ws, owner string, all bool) ([]Rule, error) {
	var rules []Rule
	e.View(func(s *State) {
		if s.Workstreams[ws] == nil {
			return
		}
		rules = []Rule{}
		for _, rule := range s.rules {
			if rule.Workstream == ws && rule.RemovedSeq == 0 && (all || rule.Owner == owner) {
				view := *rule
				view.keys = nil
				rules = append(rules, view)
			}
		}
	})
	if rules == nil {
		return nil, errUnknown("workstream", ws)
	}
	slices.SortFunc(rules, func(left, right Rule) int { return cmp.Compare(left.AddedSeq, right.AddedSeq) })
	return rules, nil
}

func (e *Engine) RuleBatch(ws string, carry []string, limit int) ([]RulePair, error) {
	if limit < 1 || limit > 1000 || len(carry) > 1000 {
		return nil, fail(CodeInvalid, "batch limit must be 1 to 1000 with at most 1000 carry ids")
	}
	var matches []RuleMatch
	e.View(func(s *State) {
		if s.Workstreams[ws] != nil {
			matches = []RuleMatch{}
			for trigger := range ruleTriggers {
				for _, id := range s.liveRules[ruleIndex{ws, trigger}] {
					for _, key := range s.rules[id].keys {
						matches = append(matches, s.rulePending[key])
					}
				}
			}
		}
	})
	if matches == nil {
		return nil, errUnknown("workstream", ws)
	}
	priority := make(map[string]int, len(carry))
	for pos, id := range carry {
		if _, exists := priority[id]; !exists {
			priority[id] = pos - len(carry)
		}
	}
	slices.SortFunc(matches, func(left, right RuleMatch) int {
		return cmp.Or(cmp.Compare(priority[left.ID], priority[right.ID]), cmp.Compare(left.Seq, right.Seq),
			cmp.Compare(left.Match, right.Match), cmp.Compare(left.Person, right.Person))
	})
	batch := make([]RulePair, 0, min(limit, len(matches)))
	const budget = NotifyRecordBudget - len(`{"matches":[]}`)
	used := 0
	for _, match := range matches {
		if match.Person == "" || !ValidIdentity(match.Person) {
			continue
		}
		data, _ := json.Marshal(RuleMatchRecord{Match: match.Match, Person: match.Person})
		if len(data) > budget {
			continue
		}
		cost := len(data)
		if len(batch) != 0 {
			cost++
		}
		if len(batch) == limit || used+cost > budget {
			break
		}
		batch = append(batch, match.RulePair)
		used += cost
	}
	return batch, nil
}

func validRuleMatch(match string) bool {
	rest, prefix := strings.CutPrefix(match, "rule:N")
	id, seq, separator := strings.Cut(rest, "@")
	positive := func(text string) bool {
		value, err := strconv.ParseInt(text, 10, 64)
		return err == nil && value > 0 && strconv.FormatInt(value, 10) == text
	}
	return prefix && separator && positive(id) && positive(seq)
}

func (e *Engine) RecordRuleMatchesNotified(ctx context.Context, actor, ws string, pairs []RuleMatchRecord) (RuleRecordResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return RuleRecordResult{}, err
	}
	if e.state.Workstreams[ws] == nil {
		return RuleRecordResult{}, errUnknown("workstream", ws)
	}
	if len(pairs) < 1 || len(pairs) > 1000 {
		return RuleRecordResult{}, fail(CodeInvalid, "record requires 1 to 1000 rule matches")
	}
	d := e.newDecider(e.clock(), actor, "")
	var result RuleRecordResult
	var event ruleMatchesNotified
	seen := make(map[string]bool, len(pairs))
	for _, pair := range pairs {
		if !validRuleMatch(pair.Match) || pair.Person == "" || !ValidIdentity(pair.Person) {
			return RuleRecordResult{}, fail(CodeInvalid, "invalid rule match or person")
		}
		key := notifyPairKey(pair.Match, pair.Person)
		if seen[key] {
			continue
		}
		seen[key] = true
		pending := d.s.rulePending[key]
		released := d.s.rules[d.s.ruleReleased[key]]
		if pending.Workstream != ws && (released == nil || released.Workstream != ws) {
			result.Skipped++
			continue
		}
		event.Matches = append(event.Matches, pair)
	}
	result.Recorded = len(event.Matches)
	if result.Recorded != 0 {
		d.emit(EvRuleMatchesNotified, event)
	}
	res, err := e.commit(ctx, d)
	if err != nil {
		return RuleRecordResult{}, err
	}
	result.Events = res.Events
	return result, nil
}
