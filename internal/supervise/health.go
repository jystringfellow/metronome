package supervise

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type LoopStatus struct {
	Name          string    `json:"name"`
	Kind          string    `json:"kind"`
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
	StoppedAt     time.Time `json:"stopped_at,omitzero"`
	NextRunAt     time.Time `json:"next_run_at,omitzero"`
}

type Report struct {
	Since time.Time    `json:"since"`
	Loops []LoopStatus `json:"loops"`
}

type Health struct {
	mu     sync.Mutex
	since  time.Time
	redact func(string) string
	loops  []LoopStatus
	index  map[string]int
}

func NewHealth(now func() time.Time, redact func(string) string) *Health {
	if now == nil {
		now = time.Now
	}
	return &Health{since: now().UTC(), redact: redact, index: make(map[string]int)}
}

func (h *Health) Register(loops []Loop) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, loop := range loops {
		if _, exists := h.index[loop.Name]; exists {
			continue
		}
		h.index[loop.Name] = len(h.loops)
		h.loops = append(h.loops, LoopStatus{
			Name: loop.Name, Kind: loop.Kind, Workstream: loop.Workstream, Target: loop.Target,
			Stage: loop.Stage, EverySeconds: loop.Every.Seconds(), State: "never_run",
		})
	}
}

func (h *Health) Snapshot() Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return Report{Since: h.since, Loops: append(make([]LoopStatus, 0, len(h.loops)), h.loops...)}
}

func (h *Health) sanitize(value string) string {
	if h.redact != nil {
		value = h.redact(value)
	}
	value = flow.RedactRunTokens(githubapp.Redact(value))
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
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

type reporterKey struct{}

type Reporter struct {
	health  *Health
	name    string
	ctx     context.Context
	now     func() time.Time
	mu      sync.Mutex
	summary string
	failed  bool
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
	fn(&r.health.loops[r.health.index[r.name]])
}

func (r *Reporter) Summarize(text string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary = r.health.sanitize(text)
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
	return r.health.loops[r.health.index[r.name]].State == "stopped"
}

func (r *Reporter) record(summary string, err error, state string) {
	if r == nil || r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	summary = r.health.sanitize(summary)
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
	return r.health.sanitize(err.Error())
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
		}
	})
	return stopped
}
