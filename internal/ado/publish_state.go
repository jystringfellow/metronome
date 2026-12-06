package ado

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/jystringfellow/metronome/internal/flow"
)

const mirrorStateBudget = 240 * 1024
const mirrorOperationCap = 100
const mirrorIssueCap = 20

type sliceWork struct {
	Ref        string   `json:"ref"`
	ItemID     string   `json:"item"`
	SliceID    string   `json:"slice"`
	Gen        int      `json:"gen"`
	Created    int64    `json:"created"`
	Adopted    int64    `json:"adopted,omitempty"`
	ID         int      `json:"id,omitempty"`
	Title      string   `json:"title,omitempty"`
	State      string   `json:"state,omitempty"`
	Links      []string `json:"links,omitempty"`
	Retire     bool     `json:"retire,omitempty"`
	Attempted  bool     `json:"attempted,omitempty"`
	LookupOnly bool     `json:"lookup_only,omitempty"`
}

func (w sliceWork) key() string { return w.Ref + "/" + w.SliceID + "/g" + strconv.Itoa(w.Gen) }
func (w sliceWork) markers(instance string) (string, string) {
	suffix := instance + ":" + w.SliceID + ":g" + strconv.Itoa(w.Gen)
	return "metronome:slice:" + suffix, "metronome:slice-retired:" + suffix
}

type mirrorIssue struct {
	Key     string `json:"key"`
	Code    string `json:"code"`
	Summary string `json:"summary"`
	Ref     string `json:"ref,omitempty"`
	Adopted int64  `json:"adopted,omitempty"`
}
type mirrorHealth struct {
	HasPending     bool             `json:"has_pending,omitempty"`
	Config         string           `json:"config,omitempty"`
	TrackedRefs    map[string]int64 `json:"tracked_refs,omitempty"`
	Issues         []mirrorIssue    `json:"issues,omitempty"`
	IssuesOverflow int              `json:"issues_overflow,omitempty"`
}
type sliceRound struct {
	ID     string         `json:"id"`
	Counts map[string]int `json:"counts,omitempty"`
}

func (s *publishState) resetMirror() {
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
	if s.Round == nil || o.RoundID == "" || s.Round.ID != o.RoundID {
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
		if round != nil && round.ID != "" && len(round.Counts) > 0 {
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
}

// Retired markers resolve retries but cannot erase a rejected retirement State.
func (s *publishState) clearRetiredIssues(key string) {
	if s.MetronomeHealth == nil {
		return
	}
	s.MetronomeHealth.Issues = slices.DeleteFunc(s.MetronomeHealth.Issues, func(i mirrorIssue) bool {
		return i.Key == key && i.Code != "invalid_state"
	})
}
func (s *publishState) issue(w sliceWork, code string, notes io.Writer) {
	if notes != nil {
		fmt.Fprintf(notes, "%s: slice %s: %s\n", w.Ref, w.SliceID, code)
	}
	if s.MetronomeHealth == nil {
		s.MetronomeHealth = &mirrorHealth{}
	}
	for _, issue := range s.MetronomeHealth.Issues {
		if issue.Key == w.key() && issue.Code == code {
			return
		}
	}
	h := s.MetronomeHealth
	i := mirrorIssue{Key: w.key(), Code: code, Summary: "slice " + w.SliceID + ": " + code, Ref: w.Ref, Adopted: w.Adopted}
	if len(h.Issues) >= mirrorIssueCap || len(s.Pending)+len(s.Ambiguous)+len(h.Issues) >= mirrorOperationCap {
		h.IssuesOverflow++
		return
	}
	h.Issues = append(h.Issues, i)
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget-2048 {
		h.Issues = h.Issues[:len(h.Issues)-1]
		h.IssuesOverflow++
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
			h.Issues = h.Issues[:len(h.Issues)-1]
			h.IssuesOverflow++
		}
	}
	if len(s.Pending)+len(s.Ambiguous) > mirrorOperationCap {
		return "queue_full"
	}
	data, _ := json.Marshal(s)
	if len(data) > mirrorStateBudget {
		return "state_budget"
	}
	return ""
}
