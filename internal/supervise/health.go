package supervise

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type LoopStatus struct {
	Skill         string    `json:"skill,omitempty"`
	Sandboxed     bool      `json:"sandboxed"`
	Name          string    `json:"name"`
	Kind          string    `json:"kind"`
	Origin        string    `json:"origin"`
	Revision      int64     `json:"revision,omitempty"`
	Workstream    string    `json:"workstream,omitempty"`
	Target        string    `json:"target,omitempty"`
	Stage         string    `json:"stage,omitempty"`
	EverySeconds  float64   `json:"every_seconds"`
	State         string    `json:"state"`
	Running       bool      `json:"running"`
	LastRunAt     time.Time `json:"last_run_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	LastErrorAt   time.Time `json:"last_error_at,omitzero"`
	FailingSince  time.Time `json:"failing_since,omitzero"`
	Failures      int       `json:"failures"`
	LastError     string    `json:"last_error,omitempty"`
	Summary       string    `json:"summary,omitempty"`
	Notes         []string  `json:"notes,omitempty"`
	StoppedAt     time.Time `json:"stopped_at,omitzero"`
	NextRunAt     time.Time `json:"next_run_at,omitzero"`

	SlackAsks  *SlackAskStatus       `json:"slack_asks,omitempty"`
	MergeHolds int                   `json:"merge_holds"`
	Gaps       []LoopGap             `json:"gaps,omitempty"`
	Unroutable *TeamNotifyUnroutable `json:"unroutable,omitempty"`
}

// LoopGap describes a temporarily suppressed unit of loop work.
type LoopGap struct {
	Kind       string    `json:"kind"`
	Target     string    `json:"target"`
	Reason     string    `json:"reason"`
	Head       string    `json:"head,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type UnroutablePR = flow.UnroutablePR
type TeamNotifyUnroutable = flow.TeamUnroutablePage

type SlackAskStatus struct {
	Skipped map[string]int `json:"skipped"`
	Failed  int            `json:"failed"`
	Pending int            `json:"pending"`
}

type Report struct {
	Since time.Time    `json:"since"`
	Loops []LoopStatus `json:"loops"`
}

type Health struct {
	mu            sync.Mutex
	since         time.Time
	now           func() time.Time
	redact        func(string) string
	loops         []LoopStatus
	index         map[string]int
	generations   map[string]uint64
	next          uint64
	version       uint64
	nextGapExpiry time.Time
}

func NewHealth(now func() time.Time, redact func(string) string) *Health {
	if now == nil {
		now = time.Now
	}
	return &Health{since: now().UTC(), now: now, redact: redact, index: make(map[string]int), generations: make(map[string]uint64)}
}

func (h *Health) Register(loops []Loop) {
	for _, loop := range loops {
		h.register(loop)
	}
}

func (h *Health) register(loop Loop) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id := h.generations[loop.Name]; id != 0 {
		return id
	}
	h.next++
	h.version++
	h.generations[loop.Name] = h.next
	h.index[loop.Name] = len(h.loops)
	h.loops = append(h.loops, LoopStatus{
		Name: loop.Name, Kind: loop.Kind, Origin: loop.Origin, Revision: loop.Revision, Workstream: loop.Workstream, Target: loop.Target,
		Skill: loop.Skill, Sandboxed: loop.Sandboxed, Stage: loop.Stage, EverySeconds: loop.Every.Seconds(), State: "never_run",
	})
	return h.next
}

func (h *Health) Unregister(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	i, ok := h.index[name]
	if !ok {
		return
	}
	delete(h.index, name)
	delete(h.generations, name)
	copy(h.loops[i:], h.loops[i+1:])
	h.loops[len(h.loops)-1] = LoopStatus{}
	h.loops = h.loops[:len(h.loops)-1]
	h.version++
	h.refreshGapExpiry()
	for j := i; j < len(h.loops); j++ {
		h.index[h.loops[j].Name] = j
	}
}

func (h *Health) Disable(loop Loop, reason string) {
	h.Unregister(loop.Name)
	generation := h.register(loop)
	r := Reporter{health: h, name: loop.Name, generation: generation}
	r.update(func(s *LoopStatus) {
		now := h.now().UTC()
		s.State, s.StoppedAt, s.LastErrorAt, s.LastError = "stopped", now, now, h.sanitize(reason)
	})
}

func (h *Health) UpdateEvery(name string, every time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if index, ok := h.index[name]; ok && h.loops[index].EverySeconds != every.Seconds() {
		h.loops[index].EverySeconds = every.Seconds()
		h.version++
	}
}

func (h *Health) IsStopped(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	index, ok := h.index[name]
	return ok && h.loops[index].State == "stopped"
}

func (h *Health) Snapshot() Report {
	_, report := h.SnapshotWithVersion()
	return report
}

func (h *Health) refreshGapExpiry() {
	h.nextGapExpiry = time.Time{}
	for _, loop := range h.loops {
		for _, gap := range loop.Gaps {
			if !gap.ExpiresAt.IsZero() && (h.nextGapExpiry.IsZero() || gap.ExpiresAt.Before(h.nextGapExpiry)) {
				h.nextGapExpiry = gap.ExpiresAt
			}
		}
	}
}

func (h *Health) pruneGaps() {
	now := h.now().UTC()
	if h.nextGapExpiry.IsZero() || now.Before(h.nextGapExpiry) {
		return
	}
	removed := false
	for index := range h.loops {
		loop := &h.loops[index]
		before := len(loop.Gaps)
		loop.Gaps = slices.DeleteFunc(loop.Gaps, func(gap LoopGap) bool {
			return !gap.ExpiresAt.IsZero() && !now.Before(gap.ExpiresAt)
		})
		removed = removed || len(loop.Gaps) != before
		if len(loop.Gaps) == 0 {
			loop.Gaps = nil
		}
	}
	if removed {
		h.version++
	}
	h.refreshGapExpiry()
}

func (h *Health) Version() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneGaps()
	return h.version
}

func (h *Health) SnapshotWithVersion() (uint64, Report) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneGaps()
	loops := append(make([]LoopStatus, 0, len(h.loops)), h.loops...)
	for index := range loops {
		loops[index].Gaps = slices.Clone(loops[index].Gaps)
		loops[index].Notes = slices.Clone(loops[index].Notes)
		if len(loops[index].Gaps) == 0 {
			loops[index].Gaps = nil
		}
		if status := loops[index].Unroutable; status != nil {
			copy := *status
			copy.PRs = slices.Clone(status.PRs)
			if status.Next != nil {
				copy.Next = new(*status.Next)
			}
			loops[index].Unroutable = &copy
		}
		if status := loops[index].SlackAsks; status != nil {
			copy := *status
			copy.Skipped = maps.Clone(status.Skipped)
			loops[index].SlackAsks = &copy
		}
	}
	return h.version, Report{Since: h.since, Loops: loops}
}

func (h *Health) Sanitize(value string) string { return h.sanitize(value) }

func (h *Health) sanitize(value string) string {
	if h != nil && h.redact != nil {
		value = h.redact(value)
	}
	value = flow.RedactRunTokens(githubapp.Redact(value))
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, value))
	runes := []rune(value)
	if len(runes) > 300 {
		return string(runes[:300]) + "…"
	}
	return value
}

func (r *Reporter) TeamNotifyUnroutable(page *TeamNotifyUnroutable) {
	if r == nil || r.health == nil {
		return
	}
	if page == nil || page.Count == 0 {
		r.update(func(loop *LoopStatus) { loop.Unroutable = nil })
		return
	}
	copy := *page
	copy.PRs = slices.Clone(page.PRs[:min(len(page.PRs), flow.TeamNotifyUnroutablePreviewLimit)])
	if len(page.PRs) > len(copy.PRs) {
		last := copy.PRs[len(copy.PRs)-1].PR
		repo, number, _ := strings.Cut(last, "#")
		value, _ := strconv.Atoi(number)
		copy.Next, copy.Exhausted = &flow.PRCursor{Repo: repo, Number: value}, false
	} else if page.Next != nil {
		copy.Next = new(*page.Next)
	}
	for index := range copy.PRs {
		row := &copy.PRs[index]
		row.PR, row.Head, row.Base, row.Reason = r.sanitize(row.PR), r.sanitize(row.Head), r.sanitize(row.Base), r.sanitize(row.Reason)
	}
	r.update(func(loop *LoopStatus) { loop.Unroutable = &copy })
}

type reporterKey struct{}

type Reporter struct {
	health     *Health
	name       string
	generation uint64
	redact     func(string) string
	ctx        context.Context
	now        func() time.Time
	mu         sync.Mutex
	summary    string
	notes      []string
	notesSet   bool
	failed     bool
}

func ReporterFrom(ctx context.Context) *Reporter {
	if ctx == nil {
		return nil
	}
	reporter, _ := ctx.Value(reporterKey{}).(*Reporter)
	return reporter
}

func (r *Reporter) update(fn func(*LoopStatus)) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	if i, ok := r.health.index[r.name]; ok && r.health.generations[r.name] == r.generation {
		r.health.pruneGaps()
		before := r.health.loops[i]
		fn(&r.health.loops[i])
		if !reflect.DeepEqual(before, r.health.loops[i]) {
			r.health.version++
			r.health.refreshGapExpiry()
		}
	}
}

func (r *Reporter) sanitize(text string) string {
	if r.redact != nil {
		text = r.redact(text)
	}
	return r.health.sanitize(text)
}

func (r *Reporter) Diagnostic(raw string, budget int) (string, bool) {
	if r == nil || r.health == nil || budget < 2 || !utf8.ValidString(raw) {
		return "", false
	}
	normalized := strings.TrimSpace(strings.Map(func(char rune) rune {
		if unicode.IsControl(char) || char == '\u2028' || char == '\u2029' {
			return ' '
		}
		return char
	}, raw))
	if normalized == "" {
		return "", false
	}
	for _, redact := range []func(string) string{r.redact, r.health.redact, githubapp.Redact, flow.RedactRunTokens} {
		if redact != nil && (redact(raw) != raw || redact(normalized) != normalized) {
			return "", false
		}
	}
	if runes := []rune(normalized); len(runes) > budget {
		return string(runes[:budget-1]) + "…", true
	}
	return normalized, true
}

func (r *Reporter) Shows(message, fragment string) bool {
	if r == nil || r.health == nil {
		return false
	}
	sanitized := r.sanitize(message)
	return utf8.RuneCountInString(sanitized) <= 300 && strings.Contains(sanitized, fragment)
}

func (r *Reporter) Summarize(text string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notes) > 0 {
		text = strings.TrimSuffix(summaryNotes(r.notes)+"; "+text, "; ")
	}
	r.summary = r.sanitize(text)
}

// summaryNoteBudget keeps the summary's notes prefix short enough that the round's own summary survives the 300-rune cap.
const summaryNoteBudget = 150

func summaryNotes(notes []string) string {
	suffix := ""
	if len(notes) > 1 {
		suffix = fmt.Sprintf(" (+%d more in notes)", len(notes)-1)
	}
	first := []rune(notes[0])
	if room := summaryNoteBudget - utf8.RuneCountInString(suffix); len(first) > room {
		first = append(first[:room-1], '…')
	}
	return string(first) + suffix
}

func (r *Reporter) SetNotes(notes []string) {
	if r == nil || r.health == nil {
		return
	}
	var sanitized []string
	for _, note := range notes {
		if note = r.sanitize(note); note != "" {
			sanitized = append(sanitized, note)
		}
	}
	r.mu.Lock()
	r.notes = sanitized
	r.notesSet = true
	r.mu.Unlock()
	r.update(func(s *LoopStatus) { s.Notes = slices.Clone(sanitized) })
}

func (r *Reporter) SlackAskCounts(status SlackAskStatus) {
	if r == nil || r.health == nil {
		return
	}
	status.Skipped = maps.Clone(status.Skipped)
	r.update(func(loop *LoopStatus) { loop.SlackAsks = &status })
}

// SetGaps publishes a bounded, sanitized snapshot of active gaps.
func (r *Reporter) SetGaps(gaps []LoopGap) {
	if r == nil || r.health == nil {
		return
	}
	gaps = slices.Clone(gaps)
	now := r.health.now().UTC()
	gaps = slices.DeleteFunc(gaps, func(gap LoopGap) bool {
		return !gap.ExpiresAt.IsZero() && !now.Before(gap.ExpiresAt)
	})
	for index := range gaps {
		gaps[index].Reason = r.sanitize(gaps[index].Reason)
	}
	slices.SortFunc(gaps, func(left, right LoopGap) int {
		if order := strings.Compare(left.Kind, right.Kind); order != 0 {
			return order
		}
		if order := strings.Compare(left.Target, right.Target); order != 0 {
			return order
		}
		if order := strings.Compare(left.Head, right.Head); order != 0 {
			return order
		}
		if order := left.RecordedAt.Compare(right.RecordedAt); order != 0 {
			return order
		}
		if order := left.ExpiresAt.Compare(right.ExpiresAt); order != 0 {
			return order
		}
		return strings.Compare(left.Reason, right.Reason)
	})
	if len(gaps) > 100 {
		gaps = slices.Clone(gaps[:100])
	}
	if len(gaps) == 0 {
		gaps = nil
	}
	r.update(func(loop *LoopStatus) { loop.Gaps = gaps })
}

func (r *Reporter) MergeHoldCount(count int) bool {
	if r == nil || r.health == nil {
		return false
	}
	var hadHolds bool
	r.update(func(loop *LoopStatus) {
		hadHolds = loop.MergeHolds > 0
		loop.MergeHolds = count
	})
	return hadHolds
}

func (r *Reporter) Succeeded(summary string) {
	r.record(summary, nil, "healthy")
}

func (r *Reporter) Failed(err error) {
	r.record("", err, "failing")
}

func (r *Reporter) Ran(summary string) {
	r.record(summary, nil, "")
}

func (r *Reporter) Stopped(err error) {
	r.record("", err, "stopped")
}

func (r *Reporter) isStopped() bool {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	i, ok := r.health.index[r.name]
	return ok && r.health.generations[r.name] == r.generation && r.health.loops[i].State == "stopped"
}

func (r *Reporter) record(summary string, err error, state string) {
	if r == nil || r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	summary = r.sanitize(summary)
	message := r.errorText(err)
	r.update(func(s *LoopStatus) {
		if s.State == "stopped" {
			return
		}
		applyOutcome(s, now, summary, message, state)
		r.failed = state == "failing"
	})
}

func (r *Reporter) errorText(err error) string {
	if err == nil {
		return ""
	}
	return r.sanitize(err.Error())
}

func applyOutcome(s *LoopStatus, now time.Time, summary, failure, state string) {
	s.LastRunAt = now
	switch state {
	case "":
		s.Summary = summary
		return
	case "healthy":
		if summary == "" {
			summary = "ok"
		}
		s.LastSuccessAt, s.Summary = now, summary
		s.Failures, s.FailingSince = 0, time.Time{}
	case "failing":
		s.LastErrorAt, s.LastError = now, failure
		s.Failures++
		if s.FailingSince.IsZero() {
			s.FailingSince = now
		}
	case "stopped":
		s.StoppedAt, s.LastErrorAt, s.LastError = now, now, failure
		s.Running = false
		s.NextRunAt = time.Time{}
	}
	s.State = state
}

func (r *Reporter) finish(now time.Time, delay time.Duration, err error) (stopped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	message := r.errorText(err)
	r.update(func(s *LoopStatus) {
		s.Running = false
		if !r.notesSet {
			s.Notes = nil
		}
		stopped = s.State == "stopped"
		if r.ctx.Err() != nil || stopped {
			return
		}
		s.NextRunAt = now.Add(delay).UTC()
		switch {
		case err == nil:
			applyOutcome(s, now.UTC(), r.summary, "", "healthy")
		case !r.failed || s.LastError != message:
			applyOutcome(s, now.UTC(), "", message, "failing")
			if s.Kind == "github_poll" && r.summary != "" {
				s.Summary = r.summary
			}
		}
	})
	return stopped
}
