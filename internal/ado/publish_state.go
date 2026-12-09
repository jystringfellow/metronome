package ado

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

const mirrorStateBudget = 240 * 1024
const mirrorOperationCap = 100
const mirrorIssueCap = 20
const mirrorUnresolvedRounds = 20

type sliceWork struct {
	Failures    int    `json:"failures,omitempty"`
	FailedRound string `json:"failed_round,omitempty"`
	// Since is the Unix time of an uncertain POST, or of a never-POSTed create's first charged failure.
	Since        int64    `json:"since,omitempty"`
	Ref          string   `json:"ref"`
	ItemID       string   `json:"item"`
	SliceID      string   `json:"slice"`
	Gen          int      `json:"gen"`
	Created      int64    `json:"created"`
	Adopted      int64    `json:"adopted,omitempty"`
	ID           int      `json:"id,omitempty"`
	Title        string   `json:"title,omitempty"`
	State        string   `json:"state,omitempty"`
	Links        []string `json:"links,omitempty"`
	Retire       bool     `json:"retire,omitempty"`
	Attempted    bool     `json:"attempted,omitempty"`
	Finalize     bool     `json:"finalize,omitempty"`
	LookupOnly   bool     `json:"lookup_only,omitempty"`
	Predecessors []int    `json:"predecessors,omitempty"`
	After        []string `json:"after,omitempty"`
	SyncLinks    bool     `json:"sync_links,omitempty"`
	Source       int      `json:"source,omitempty"`
}

func (w sliceWork) key() string { return w.Ref + "/" + w.SliceID + "/g" + strconv.Itoa(w.Gen) }
func (w sliceWork) markers(instance string) (string, string) {
	suffix := instance + ":" + w.SliceID + ":g" + strconv.Itoa(w.Gen)
	return "metronome:slice:" + suffix, "metronome:slice-retired:" + suffix
}

type mirrorIssue struct {
	Rounds     int    `json:"rounds,omitempty"`
	AgeRound   string `json:"age_round,omitempty"`
	CreateHold bool   `json:"create_hold,omitempty"`
	Key        string `json:"key"`
	Code       string `json:"code"`
	Summary    string `json:"summary"`
	Ref        string `json:"ref,omitempty"`
	Adopted    int64  `json:"adopted,omitempty"`
}
type omittedIssue struct {
	Rounds     int    `json:"rounds,omitempty"`
	AgeRound   string `json:"age_round,omitempty"`
	CreateHold bool   `json:"create_hold,omitempty"`
	Completing int    `json:"completing,omitempty"`
	Count      int    `json:"count,omitempty"`
	Ref        string `json:"ref"`
	Adopted    int64  `json:"adopted,omitempty"`
	Code       string `json:"code"`
}

func issueDigest(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:16] }

type mirrorHealth struct {
	UnresolvedOverflow         int                     `json:"unresolved_overflow,omitempty"`
	UnresolvedOverflowRounds   int                     `json:"unresolved_overflow_rounds,omitempty"`
	UnresolvedOverflowAgeRound string                  `json:"unresolved_overflow_age_round,omitempty"`
	Omitted                    map[string]omittedIssue `json:"omitted,omitempty"`

	HasPending     bool             `json:"has_pending,omitempty"`
	Config         string           `json:"config,omitempty"`
	TrackedRefs    map[string]int64 `json:"tracked_refs,omitempty"`
	Issues         []mirrorIssue    `json:"issues,omitempty"`
	IssuesOverflow int              `json:"issues_overflow,omitempty"`
}
type sliceRound struct {
	RateLimited bool           `json:"rate_limited,omitempty"`
	ID          string         `json:"id"`
	Drained     bool           `json:"drained,omitempty"`
	Hold        bool           `json:"hold,omitempty"`
	Counts      map[string]int `json:"counts,omitempty"`
}

func (s *publishState) resetMirror() {
	s.mirrorFieldsPresent = false
	s.SliceType, s.Config, s.Failure = "", "", ""
	s.Slices, s.Pending, s.Ambiguous = nil, nil, nil
	s.Round, s.MetronomeHealth = nil, nil
}
func clonePublishState(s publishState) publishState {
	copy := s
	copy.mirrorFieldsPresent = false
	copy.Completed = append([]string(nil), s.Completed...)
	copy.Items = maps.Clone(s.Items)
	for key, item := range copy.Items {
		item.Linked = append([]string(nil), item.Linked...)
		copy.Items[key] = item
	}
	copy.Slices, copy.Pending, copy.Ambiguous = maps.Clone(s.Slices), maps.Clone(s.Pending), maps.Clone(s.Ambiguous)
	for _, entries := range []map[string]sliceWork{copy.Slices, copy.Pending, copy.Ambiguous} {
		for key, work := range entries {
			work.Links = append([]string(nil), work.Links...)
			work.Predecessors = append([]int(nil), work.Predecessors...)
			work.After = append([]string(nil), work.After...)
			entries[key] = work
		}
	}
	if s.Round != nil {
		round := *s.Round
		round.Counts = maps.Clone(s.Round.Counts)
		if round.Counts == nil {
			round.Counts = map[string]int{}
		}
		copy.Round = &round
	}
	if s.MetronomeHealth != nil {
		health := *s.MetronomeHealth
		health.Omitted = maps.Clone(s.MetronomeHealth.Omitted)
		if len(health.Omitted) == 0 {
			health.Omitted = nil
		}
		health.TrackedRefs = maps.Clone(s.MetronomeHealth.TrackedRefs)
		if len(health.TrackedRefs) == 0 {
			health.TrackedRefs = nil
		}
		health.Issues = append([]mirrorIssue(nil), s.MetronomeHealth.Issues...)
		copy.MetronomeHealth = &health
	}
	return copy
}
func (s *publishState) initMirror(o PublishOptions) {
	s.SliceType = o.SliceType
	s.Config = o.Config
	if !o.ConfigSet && o.Config == "" {
		s.Config = o.SliceType
	}
	if s.Slices == nil {
		s.Slices = map[string]sliceWork{}
	}
	if s.Pending == nil {
		s.Pending = map[string]sliceWork{}
	}
	if s.Ambiguous == nil {
		s.Ambiguous = map[string]sliceWork{}
	}
	if s.MetronomeHealth == nil {
		s.MetronomeHealth = &mirrorHealth{}
	}
	if s.Round == nil || s.Round.ID != o.RoundID {
		s.Round = &sliceRound{ID: o.RoundID, Counts: map[string]int{}}
	}
	if s.Round.Counts == nil {
		s.Round.Counts = map[string]int{}
	}
}
func (s *publishState) health() {
	if s.MetronomeHealth == nil {
		return
	}
	s.clearFinishedScopes()
	h := s.MetronomeHealth
	h.Config = s.Config
	h.HasPending = len(s.Pending)+len(s.Ambiguous) > 0
	h.TrackedRefs = map[string]int64{}
	for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
		for _, w := range entries {
			seq, exists := h.TrackedRefs[w.Ref]
			if !exists || w.Adopted < seq {
				h.TrackedRefs[w.Ref] = w.Adopted
			}
		}
	}
	for _, issue := range h.Omitted {
		seq, exists := h.TrackedRefs[issue.Ref]
		if issue.Code != "completion_unresolved" && issue.Ref != "" && (!exists || issue.Adopted < seq) {
			h.TrackedRefs[issue.Ref] = issue.Adopted
		}
	}
	for _, issue := range h.Issues {
		seq, exists := h.TrackedRefs[issue.Ref]
		if issue.Code != "completion_unresolved" && issue.Ref != "" && (!exists || issue.Adopted < seq) {
			h.TrackedRefs[issue.Ref] = issue.Adopted
		}
	}
	if len(h.TrackedRefs) == 0 && len(h.Issues) == 0 && h.IssuesOverflow == 0 && s.Failure == "" {
		round := s.Round
		s.resetMirror()
		if round != nil && round.ID != "" && (len(round.Counts) > 0 || round.Drained || round.Hold) {
			s.Round = round
		}
	}
}
func (s *publishState) prune(ref string, departure int64) {
	for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
		for key, w := range entries {
			if w.Ref == ref && (departure == 0 || w.Adopted < departure) {
				delete(entries, key)
			}
		}
	}
	if s.MetronomeHealth != nil {
		s.MetronomeHealth.Issues = slices.DeleteFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool {
			return i.Ref == ref && ((departure == 0 && i.Code != "completion_unresolved") || departure > 0 && i.Adopted < departure)
		})
		for key, i := range s.MetronomeHealth.Omitted {
			if i.Ref == ref && ((departure == 0 && i.Code != "completion_unresolved") || departure > 0 && i.Adopted < departure) {
				delete(s.MetronomeHealth.Omitted, key)
				s.MetronomeHealth.IssuesOverflow = max(0, s.MetronomeHealth.IssuesOverflow-max(i.Count, 1))
			}
		}
	}
	if entry, ok := s.Items[ref]; ok && (departure == 0 || entry.AdoptedSeq < departure) {
		delete(s.Items, ref)
	}
	if s.Round != nil {
		retained := false
		for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
			for _, w := range entries {
				if w.Ref == ref {
					retained = true
					break
				}
			}
		}
		if !retained && s.Round.ID == "" {
			delete(s.Round.Counts, ref)
		}
	}
}
func (s *publishState) clearIssue(key, code string) {
	if s.MetronomeHealth == nil {
		return
	}
	s.MetronomeHealth.Issues = slices.DeleteFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return (key == "" || i.Key == key) && (code == "" || i.Code == code) })
	for digest, i := range s.MetronomeHealth.Omitted {
		if (key == "" || strings.HasPrefix(digest, issueDigest(key)+"/")) && (code == "" || i.Code == code) {
			delete(s.MetronomeHealth.Omitted, digest)
			s.MetronomeHealth.IssuesOverflow = max(0, s.MetronomeHealth.IssuesOverflow-max(i.Count, 1))
		}
	}
}

func (s *publishState) clearRetiredIssues(key string) {
	if s.MetronomeHealth == nil {
		return
	}
	for _, code := range []string{"create_failed", "create_ambiguous", "child_missing", "lookup_failed", "marker_elsewhere", "ambiguous_marker", "retire_failed", "child_update_failed", "preflight_failed", "create_config", "create_forbidden", "create_rate_limited", "retry_exhausted", "create_auth_required", "link_failed"} {
		s.clearIssue(key, code)
	}
}

func (s *publishState) clearCallHolds(key string) {
	if s.MetronomeHealth == nil {
		return
	}
	h := s.MetronomeHealth
	h.Issues = slices.DeleteFunc(h.Issues, func(i mirrorIssue) bool {
		return i.Key == key && !i.CreateHold && holdCode(i.Code)
	})
	for digest, i := range h.Omitted {
		if strings.HasPrefix(digest, issueDigest(key)+"/") && !i.CreateHold && holdCode(i.Code) {
			delete(h.Omitted, digest)
			h.IssuesOverflow = max(0, h.IssuesOverflow-max(i.Count, 1))
		}
	}
}

func holdCode(code string) bool {
	return code == "create_auth_required" || code == "create_forbidden" || code == "create_rate_limited"
}

// preHTTPIssue keeps one issue per pre-HTTP failure kind, not one per slice.
func (s *publishState) preHTTPIssue(code string, notes io.Writer) {
	if s.MetronomeHealth == nil {
		s.MetronomeHealth = &mirrorHealth{}
	}
	h := s.MetronomeHealth
	if slices.ContainsFunc(h.Issues, func(i mirrorIssue) bool { return i.Key == "" && i.Code == code }) || h.Omitted[issueDigest("")+"/"+code].Code != "" {
		return
	}
	if notes != nil {
		fmt.Fprintf(notes, "slice publisher: %s\n", code)
	}
	i := mirrorIssue{Code: code, Summary: code}
	if len(h.Issues) >= mirrorIssueCap || len(s.Pending)+len(s.Ambiguous)+len(h.Issues) >= mirrorOperationCap {
		s.omit(i)
		return
	}
	h.Issues = append(h.Issues, i)
}

func (s *publishState) clearPreHTTPIssues() {
	for _, code := range []string{azLoginRequired, azNetwork, azUnavailable} {
		s.clearIssue("", code)
	}
}

func (s *publishState) issue(w sliceWork, code string, notes io.Writer) {
	s.reportIssue(w, code, notes, false)
}

func (s *publishState) createHoldIssue(w sliceWork, code string, notes io.Writer) {
	s.reportIssue(w, code, notes, true)
}

func (s *publishState) reportIssue(w sliceWork, code string, notes io.Writer, createHold bool) {
	if notes != nil {
		fmt.Fprintf(notes, "%s: slice %s: %s\n", w.Ref, w.SliceID, code)
	}
	if s.MetronomeHealth == nil {
		s.MetronomeHealth = &mirrorHealth{}
	}
	for index := range s.MetronomeHealth.Issues {
		issue := &s.MetronomeHealth.Issues[index]
		if issue.Key == w.key() && issue.Code == code {
			issue.CreateHold = issue.CreateHold || createHold
			return
		}
	}
	h := s.MetronomeHealth
	if digest := issueDigest(w.key()) + "/" + code; h.Omitted[digest].Code != "" {
		issue := h.Omitted[digest]
		issue.CreateHold = issue.CreateHold || createHold
		h.Omitted[digest] = issue
		return
	}
	i := mirrorIssue{CreateHold: createHold, Key: w.key(), Code: code, Summary: "slice " + w.SliceID + ": " + code, Ref: w.Ref, Adopted: w.Adopted}
	if code == "completion_unresolved" {
		i.AgeRound = s.unresolvedRound()
	}
	if len(h.Issues) >= mirrorIssueCap || len(s.Pending)+len(s.Ambiguous)+len(h.Issues) >= mirrorOperationCap {
		s.omit(i)
		return
	}
	h.Issues = append(h.Issues, i)
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget-2048 {
		h.Issues = h.Issues[:len(h.Issues)-1]
		s.omit(i)
	}
}
func (s *publishState) complete(r flow.Transition) {
	if r.Seq > s.Seq {
		s.Seq, s.Completed = r.Seq, nil
	}
	s.Completed = append(s.Completed, transitionKey(r))
}

func (s *publishState) check() string {
	s.health()
	if s.MetronomeHealth != nil {
		h := s.MetronomeHealth
		for len(h.Issues) > 0 {
			data, _ := json.Marshal(s)
			if len(s.Pending)+len(s.Ambiguous)+len(h.Issues) <= mirrorOperationCap && len(data) <= mirrorStateBudget {
				break
			}
			i := h.Issues[len(h.Issues)-1]
			h.Issues = h.Issues[:len(h.Issues)-1]
			s.omit(i)
		}
	}
	if s.MetronomeHealth != nil {
		h := s.MetronomeHealth
		for key := range h.Omitted {
			data, _ := json.Marshal(s)
			if len(data) <= mirrorStateBudget {
				break
			}
			if i := h.Omitted[key]; i.Code == "completion_unresolved" {
				s.loseUnresolved(max(i.Count, 1))
			}
			delete(h.Omitted, key)
			s.health()
		}
	}
	s.health()
	if len(s.Pending)+len(s.Ambiguous) > mirrorOperationCap {
		return "queue_full"
	}
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget {
		return "state_budget"
	}
	return ""
}

func (s *publishState) omit(i mirrorIssue) {
	h := s.MetronomeHealth
	digest := issueDigest(i.Key) + "/" + i.Code
	if _, ok := h.Omitted[digest]; ok {
		return
	}
	h.IssuesOverflow++
	if h.Omitted == nil {
		h.Omitted = map[string]omittedIssue{}
	}
	entry := omittedIssue{Rounds: i.Rounds, AgeRound: i.AgeRound, CreateHold: i.CreateHold, Ref: i.Ref, Adopted: i.Adopted, Code: i.Code}
	identities, scopes := 0, 0
	for key := range h.Omitted {
		if strings.HasPrefix(key, "scope:") {
			scopes++
		} else {
			identities++
		}
	}
	prior, exists := h.Omitted[digest]
	if identities >= 256 {
		digest = "scope:" + issueDigest(i.Ref+"/"+strconv.FormatInt(i.Adopted, 10)) + "/" + i.Code
		prior, exists = h.Omitted[digest]
		if !exists && scopes >= 20 {
			if i.Code == "completion_unresolved" {
				s.loseUnresolved(1)
			}
			return
		}
		entry.CreateHold = entry.CreateHold || prior.CreateHold
		entry.Count = prior.Count + 1
		entry.Completing = prior.Completing
		if i.Code == "completion_unresolved" {
			entry.Rounds, entry.AgeRound = 0, s.unresolvedRound()
		}
	}
	h.Omitted[digest] = entry
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget-2048 {
		if i.Code == "completion_unresolved" {
			s.loseUnresolved(1)
		}
		if exists {
			h.Omitted[digest] = prior
		} else {
			delete(h.Omitted, digest)
		}
	}
}

func (s *publishState) clearReservation(w sliceWork) {
	key := w.key()
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	_, attributed := h.Omitted[issueDigest(key)+"/create_ambiguous"]
	if !attributed && !hasMirrorIssue(*s, key, "create_ambiguous") {
		scope := "scope:" + issueDigest(w.Ref+"/"+strconv.FormatInt(w.Adopted, 10)) + "/create_ambiguous"
		if i, ok := h.Omitted[scope]; ok {
			h.IssuesOverflow = max(0, h.IssuesOverflow-1)
			if i.Count <= 1 {
				delete(h.Omitted, scope)
			} else {
				i.Count--
				h.Omitted[scope] = i
			}
		} else {
			attributedCount := h.UnresolvedOverflow
			for _, i := range h.Omitted {
				attributedCount += max(i.Count, 1)
			}
			if h.IssuesOverflow > attributedCount {
				h.IssuesOverflow--
			}
		}
	}
	s.clearIssue(key, "create_ambiguous")
}

func (s *publishState) clearFinishedIssues(ref string, adopted int64) {
	if s.MetronomeHealth == nil {
		return
	}
	h := s.MetronomeHealth
	h.Issues = slices.DeleteFunc(h.Issues, func(i mirrorIssue) bool {
		return i.Code != "completion_unresolved" && i.Ref == ref && i.Adopted <= adopted && !s.activeMirrorWork(i.Key)
	})
	for digest, i := range h.Omitted {
		if i.Code == "completion_unresolved" || i.Ref != ref || i.Adopted > adopted {
			continue
		}
		retained := false
		for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
			for key, w := range entries {
				if s.activeMirrorWork(key) && w.Ref == ref && w.Adopted == i.Adopted && (strings.HasPrefix(digest, "scope:") || strings.HasPrefix(digest, issueDigest(key)+"/")) {
					retained = true
				}
			}
		}
		if !retained {
			delete(h.Omitted, digest)
			h.IssuesOverflow = max(0, h.IssuesOverflow-max(i.Count, 1))
		}
	}
}

func (s *publishState) activeMirrorWork(key string) bool {
	_, pending := s.Pending[key]
	_, ambiguous := s.Ambiguous[key]
	return pending || ambiguous
}

func (s *publishState) clearFinishedScopes() {
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	for digest, current := range h.Omitted {
		if current.Code == "completion_unresolved" || !strings.HasPrefix(digest, "scope:") {
			continue
		}
		hold := current.Code == "create_auth_required" || current.Code == "create_forbidden" || current.Code == "create_rate_limited"
		if current.Completing == 0 && (!hold || current.CreateHold) {
			continue
		}
		active := false
		for _, entries := range []map[string]sliceWork{s.Slices, s.Pending, s.Ambiguous} {
			for key, w := range entries {
				if w.Ref == current.Ref && w.Adopted == current.Adopted && s.activeMirrorWork(key) {
					active = true
				}
			}
		}
		if active {
			continue
		}
		removed := min(current.Completing, max(current.Count, 1))
		if hold {
			removed = max(current.Count, 1)
		}
		current.Completing = 0
		if current.Count <= removed {
			delete(h.Omitted, digest)
		} else {
			current.Count -= removed
			h.Omitted[digest] = current
		}
		h.IssuesOverflow = max(0, h.IssuesOverflow-removed)
	}
}

func (s publishState) rejectedCreate(w sliceWork) bool {
	if s.MetronomeHealth == nil {
		return false
	}
	for _, code := range []string{"create_failed", "create_config", "retry_exhausted"} {
		if hasMirrorIssue(s, w.key(), code) {
			return true
		}
		for digest, issue := range s.MetronomeHealth.Omitted {
			if issue.Code == code && (digest == issueDigest(w.key())+"/"+code) {
				return true
			}
		}
	}
	return false
}

func (s *publishState) unresolvedRound() string {
	if s.Round != nil && s.Round.ID != "" {
		return issueDigest(s.Round.ID)
	}
	return ""
}
func (s *publishState) loseUnresolved(count int) {
	h := s.MetronomeHealth
	h.UnresolvedOverflow += count
	h.UnresolvedOverflowRounds, h.UnresolvedOverflowAgeRound = 0, s.unresolvedRound()
}
func (s *publishState) ageUnresolved(roundID string) {
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	marker := ""
	if roundID != "" {
		marker = issueDigest(roundID)
	}
	age := func(rounds *int, previous *string) bool {
		if marker != "" && *previous == marker {
			return false
		}
		*rounds++
		*previous = marker
		return *rounds >= mirrorUnresolvedRounds
	}
	kept := h.Issues[:0]
	for _, i := range h.Issues {
		if i.Code != "completion_unresolved" || !age(&i.Rounds, &i.AgeRound) {
			kept = append(kept, i)
		}
	}
	h.Issues = kept
	for key, i := range h.Omitted {
		if i.Code != "completion_unresolved" {
			continue
		}
		if age(&i.Rounds, &i.AgeRound) {
			delete(h.Omitted, key)
			h.IssuesOverflow = max(0, h.IssuesOverflow-max(i.Count, 1))
		} else {
			h.Omitted[key] = i
		}
	}
	if h.UnresolvedOverflow > 0 && age(&h.UnresolvedOverflowRounds, &h.UnresolvedOverflowAgeRound) {
		h.IssuesOverflow = max(0, h.IssuesOverflow-h.UnresolvedOverflow)
		h.UnresolvedOverflow, h.UnresolvedOverflowRounds, h.UnresolvedOverflowAgeRound = 0, 0, ""
	}
}

func (s *publishState) completeExhausted(ref string, adopted int64) {
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	for n := range h.Issues {
		i := &h.Issues[n]
		if i.Ref == ref && i.Adopted <= adopted && i.Code == "retry_exhausted" {
			i.Code = "completion_unresolved"
			i.Summary = strings.ReplaceAll(i.Summary, "retry_exhausted", "completion_unresolved")
			i.Rounds, i.AgeRound = 0, s.unresolvedRound()
		}
	}
	for key, i := range h.Omitted {
		if i.Ref != ref || i.Adopted > adopted || i.Code != "retry_exhausted" {
			continue
		}
		delete(h.Omitted, key)
		next := strings.TrimSuffix(key, "/retry_exhausted") + "/completion_unresolved"
		i.Code, i.Completing = "completion_unresolved", 0
		i.Rounds, i.AgeRound = 0, s.unresolvedRound()
		if prior, ok := h.Omitted[next]; ok {
			i.Count = max(i.Count, 1) + max(prior.Count, 1)
		}
		h.Omitted[next] = i
	}
}

func (s *publishState) unresolved(w sliceWork, reason string, notes io.Writer) {
	s.clearIssue(w.key(), "")
	s.issue(w, "completion_unresolved", notes)
	for n := range s.MetronomeHealth.Issues {
		i := &s.MetronomeHealth.Issues[n]
		if i.Key == w.key() && i.Code == "completion_unresolved" {
			i.Summary = "slice " + w.SliceID + ": " + reason + " completion_unresolved"
			i.Rounds, i.AgeRound = 0, s.unresolvedRound()
		}
	}
}
