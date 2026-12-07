package ado

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

const mirrorStateBudget = 240 * 1024
const mirrorOperationCap = 100
const mirrorIssueCap = 20
const mirrorRetryLimit = 5

type sliceWork struct {
	LookupTracking bool     `json:"lookup_tracking,omitempty"` // Tracks marker-lookup failures independently of the create attempt.
	Failures       int      `json:"failures,omitempty"`
	FailedRound    string   `json:"failed_round,omitempty"`
	Ref            string   `json:"ref"`
	ItemID         string   `json:"item"`
	SliceID        string   `json:"slice"`
	Gen            int      `json:"gen"`
	Created        int64    `json:"created"`
	Adopted        int64    `json:"adopted,omitempty"`
	ID             int      `json:"id,omitempty"`
	Title          string   `json:"title,omitempty"`
	State          string   `json:"state,omitempty"`
	Links          []string `json:"links,omitempty"`
	Retire         bool     `json:"retire,omitempty"`
	Attempted      bool     `json:"attempted,omitempty"`
	Finalize       bool     `json:"finalize,omitempty"`
	LookupOnly     bool     `json:"lookup_only,omitempty"`
}

func (w sliceWork) key() string { return w.Ref + "/" + w.SliceID + "/g" + strconv.Itoa(w.Gen) }
func (w sliceWork) markers(instance string) (string, string) {
	suffix := instance + ":" + w.SliceID + ":g" + strconv.Itoa(w.Gen)
	return "metronome:slice:" + suffix, "metronome:slice-retired:" + suffix
}

type mirrorIssue struct {
	CreateHold bool   `json:"create_hold,omitempty"`
	Key        string `json:"key"`
	Code       string `json:"code"`
	Summary    string `json:"summary"`
	Ref        string `json:"ref,omitempty"`
	Adopted    int64  `json:"adopted,omitempty"`
}
type omittedIssue struct {
	CreateHold bool   `json:"create_hold,omitempty"`
	Completing int    `json:"completing,omitempty"`
	Count      int    `json:"count,omitempty"`
	Ref        string `json:"ref"`
	Adopted    int64  `json:"adopted,omitempty"`
	Code       string `json:"code"`
}

func issueDigest(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:16] }

type mirrorHealth struct {
	Omitted map[string]omittedIssue `json:"omitted,omitempty"`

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
	data, _ := json.Marshal(s)
	var copy publishState
	_ = json.Unmarshal(data, &copy)
	if s.Slices != nil && copy.Slices == nil {
		copy.Slices = map[string]sliceWork{}
	}
	if s.Pending != nil && copy.Pending == nil {
		copy.Pending = map[string]sliceWork{}
	}
	if s.Ambiguous != nil && copy.Ambiguous == nil {
		copy.Ambiguous = map[string]sliceWork{}
	}
	if copy.Round != nil && copy.Round.Counts == nil {
		copy.Round.Counts = map[string]int{}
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
		if issue.Ref != "" && (!exists || issue.Adopted < seq) {
			h.TrackedRefs[issue.Ref] = issue.Adopted
		}
	}
	for _, issue := range h.Issues {
		seq, exists := h.TrackedRefs[issue.Ref]
		if issue.Ref != "" && (!exists || issue.Adopted < seq) {
			h.TrackedRefs[issue.Ref] = issue.Adopted
		}
	}
	if len(h.TrackedRefs) == 0 && len(h.Issues) == 0 && s.Failure == "" {
		// A retirement may empty tracking halfway through a multi-page round.
		// Keep its counter without requesting another idle housekeeping invocation.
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
		s.MetronomeHealth.Issues = slices.DeleteFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool { return i.Ref == ref && (departure == 0 || i.Adopted < departure) })
		for key, i := range s.MetronomeHealth.Omitted {
			if i.Ref == ref && (departure == 0 || i.Adopted < departure) {
				delete(s.MetronomeHealth.Omitted, key)
				s.MetronomeHealth.IssuesOverflow -= max(i.Count, 1)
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
			s.MetronomeHealth.IssuesOverflow -= max(i.Count, 1)
		}
	}
}

// Retired markers resolve retries but cannot erase a rejected retirement State.
func (s *publishState) clearRetiredIssues(key string) {
	if s.MetronomeHealth == nil {
		return
	}
	for _, code := range []string{"create_failed", "create_ambiguous", "child_missing", "lookup_failed", "marker_elsewhere", "ambiguous_marker", "retire_failed", "child_update_failed", "preflight_failed", "create_config", "create_forbidden", "create_rate_limited", "retry_exhausted", "create_auth_required"} {
		s.clearIssue(key, code)
	}
}

// clearCallHolds resolves read/PATCH holds. A rejected create remains visible
// until a later POST succeeds or lifecycle housekeeping removes its generation.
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

// Informational reports yield space to durable work, never the reverse.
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
	// Compact omitted identities are informational too; discard their attribution
	// before allowing it to deny admission to durable work.
	if s.MetronomeHealth != nil {
		h := s.MetronomeHealth
		for key := range h.Omitted {
			data, _ := json.Marshal(s)
			if len(data) <= mirrorStateBudget {
				break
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

// Omitted identities are compact and bounded. Older aggregate-only overflow is
// retained conservatively until the entire tracking envelope is cleaned up.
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
	entry := omittedIssue{CreateHold: i.CreateHold, Ref: i.Ref, Adopted: i.Adopted, Code: i.Code}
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
		// Beyond individual attribution, retain bounded ref/adoption/code scopes.
		// These aggregates clear on departure or whole-code resolution.
		digest = "scope:" + issueDigest(i.Ref+"/"+strconv.FormatInt(i.Adopted, 10)) + "/" + i.Code
		prior, exists = h.Omitted[digest]
		if !exists && scopes >= 20 {
			return
		}
		entry.CreateHold = entry.CreateHold || prior.CreateHold
		entry.Count = prior.Count + 1
		entry.Completing = prior.Completing
	}
	h.Omitted[digest] = entry
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget-2048 {
		if exists {
			h.Omitted[digest] = prior
		} else {
			delete(h.Omitted, digest)
		}
	}
}

// clearReservation also accounts for an issue whose compact attribution yielded
// to the byte budget. It is used only for a reservation made in this invocation.
func (s *publishState) clearReservation(w sliceWork) {
	key := w.key()
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	_, attributed := h.Omitted[issueDigest(key)+"/create_ambiguous"]
	if !attributed && !hasMirrorIssue(*s, key, "create_ambiguous") && h.IssuesOverflow > 0 {
		h.IssuesOverflow--
		scope := "scope:" + issueDigest(w.Ref+"/"+strconv.FormatInt(w.Adopted, 10)) + "/create_ambiguous"
		if i, ok := h.Omitted[scope]; ok {
			if i.Count <= 1 {
				delete(h.Omitted, scope)
			} else {
				i.Count--
				h.Omitted[scope] = i
			}
		}
	}
	s.clearIssue(key, "create_ambiguous")
}

// Completion removes old diagnostics only for generations without queued work.
func (s *publishState) clearFinishedIssues(ref string, adopted int64) {
	if s.MetronomeHealth == nil {
		return
	}
	h := s.MetronomeHealth
	h.Issues = slices.DeleteFunc(h.Issues, func(i mirrorIssue) bool {
		return i.Ref == ref && i.Adopted <= adopted && !s.activeMirrorWork(i.Key)
	})
	for digest, i := range h.Omitted {
		if i.Ref != ref || i.Adopted > adopted {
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
	bound := s.Slices[key]
	return pending || ambiguous || (bound.ID > 0 && bound.Failures >= mirrorRetryLimit && (bound.Finalize || bound.Retire))
}

// Subtract the persisted pre-completion contribution after the last active work
// leaves its scope. New retirement diagnostics remain independently visible.
func (s *publishState) clearFinishedScopes() {
	h := s.MetronomeHealth
	if h == nil {
		return
	}
	for digest, current := range h.Omitted {
		if !strings.HasPrefix(digest, "scope:") {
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
		// Repeated holds can add aggregate reports after completion was requested.
		// All are resolved once this scope has no active work left.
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

// rejectedCreate recognizes bounded diagnostic attribution, including compact overflow scopes.
func (s publishState) rejectedCreate(w sliceWork) bool {
	if s.MetronomeHealth == nil {
		return false
	}
	for _, code := range []string{"create_failed", "create_config", "retry_exhausted"} {
		if hasMirrorIssue(s, w.key(), code) {
			return true
		}
		for digest, issue := range s.MetronomeHealth.Omitted {
			if issue.Code == code && (digest == issueDigest(w.key())+"/"+code || strings.HasPrefix(digest, "scope:") && issue.Ref == w.Ref && issue.Adopted == w.Adopted) {
				return true
			}
		}
	}
	return false
}
