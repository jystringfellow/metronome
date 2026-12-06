package supervise

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReporterGaps(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, func(text string) string {
		return strings.ReplaceAll(text, "secret", "[redacted]")
	})
	loop := Loop{Name: "team", Kind: "team_notify"}
	reporter := &Reporter{health: health, name: loop.Name, generation: health.register(loop)}
	var absent *Reporter
	absent.SetGaps(nil)
	(&Reporter{}).SetGaps(nil)
	gaps := make([]LoopGap, 101)
	for index := range gaps {
		gaps[index] = LoopGap{Kind: "repo", Target: fmt.Sprintf("acme/%03d", 100-index), Reason: "secret\nmissing", RecordedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
	}
	reporter.SetGaps(gaps)
	reporter.update(func(status *LoopStatus) { status.State = "stopped" })
	gaps[100].Reason = "changed"
	got := health.Snapshot().Loops[0].Gaps
	if len(got) != 100 || got[0].Target != "acme/000" || got[0].Reason != "[redacted] missing" {
		t.Fatalf("unexpected gaps: %+v", got)
	}
	got[0].Reason = "changed"
	if health.Snapshot().Loops[0].Gaps[0].Reason != "[redacted] missing" {
		t.Fatal("snapshot shares gap storage")
	}
	now = now.Add(24*time.Hour - time.Nanosecond)
	if len(health.Snapshot().Loops[0].Gaps) != 100 {
		t.Fatal("gaps expired early")
	}
	now = now.Add(time.Nanosecond)
	status := health.Snapshot().Loops[0]
	data, err := json.Marshal(status)
	if status.Gaps != nil || err != nil || strings.Contains(string(data), `"gaps"`) {
		t.Fatalf("expired gaps: %s, %v", data, err)
	}
}

func TestReporterGapOrderingAndRedaction(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	reporter := &Reporter{health: health, name: "team", generation: health.register(Loop{Name: "team"}), redact: func(text string) string {
		return strings.ReplaceAll(text, "private", "[redacted]")
	}}
	githubToken := "ghp_" + strings.Repeat("a", 20)
	runToken := "mrt_R1_" + strings.Repeat("a", 43)
	reporter.SetGaps([]LoopGap{
		{Kind: "repo", Target: "acme/example", Head: "b", Reason: "private " + githubToken + " " + runToken},
		{Kind: "repo", Target: "acme/example", Head: "a", Reason: "second"},
		{Kind: "repo", Target: "acme/example", Head: "a", Reason: "first"},
		{Kind: "pr", Target: "acme/example#1", ExpiresAt: now},
	})
	got := health.Snapshot().Loops[0].Gaps
	if len(got) != 3 || got[0].Reason != "first" || got[1].Reason != "second" || got[2].Head != "b" {
		t.Fatalf("unexpected order or expiry: %+v", got)
	}
	for _, secret := range []string{"private", githubToken, runToken} {
		if strings.Contains(got[2].Reason, secret) {
			t.Fatal("gap reason was not redacted")
		}
	}
	reporter.SetGaps([]LoopGap{})
	if health.Snapshot().Loops[0].Gaps != nil {
		t.Fatal("empty gaps not normalized")
	}
}

func TestReporterGapCapExcludesExpired(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	reporter := &Reporter{health: health, name: "team", generation: health.register(Loop{Name: "team"})}
	gaps := []LoopGap{{Kind: "repo", Target: "acme/000", ExpiresAt: now}}
	for index := 1; index <= 100; index++ {
		gaps = append(gaps, LoopGap{Kind: "repo", Target: fmt.Sprintf("acme/%03d", index), ExpiresAt: now.Add(time.Hour)})
	}
	reporter.SetGaps(gaps)
	got := health.Snapshot().Loops[0].Gaps
	if len(got) != 100 || got[0].Target != "acme/001" || got[99].Target != "acme/100" {
		t.Fatalf("expired gap displaced an active gap: %+v", got)
	}
}

func TestReporterMergeHoldCounts(t *testing.T) {
	health := NewHealth(nil, nil)
	loop := Loop{Name: "poll", Kind: "github_poll"}
	generation := health.register(loop)
	reporter := &Reporter{health: health, name: loop.Name, generation: generation}
	for _, step := range []struct {
		count int
		had   bool
	}{{3, false}, {1, true}, {0, true}, {0, false}} {
		if had := reporter.MergeHoldCount(step.count); had != step.had {
			t.Fatalf("previous hold visibility = %t, want %t", had, step.had)
		}
		loop := health.Snapshot().Loops[0]
		data, err := json.Marshal(loop)
		if loop.MergeHolds != step.count || err != nil || !strings.Contains(string(data), `"merge_holds":`) {
			t.Fatalf("health projection: %s, %v", data, err)
		}
	}
}

func TestReporterDiagnostic(t *testing.T) {
	reporter := &Reporter{
		health: NewHealth(nil, func(text string) string { return strings.ReplaceAll(text, "alpha beta", "[redacted]") }),
		redact: func(text string) string { return strings.ReplaceAll(text, "acme/widgets", "[redacted]") },
	}
	for _, raw := range []string{
		"x alpha\tbeta y", "x alpha\u2028beta y", "x alpha\u2029beta y", "x ghp_" + strings.Repeat("a", 20),
		"x mrt_R1_" + strings.Repeat("a", 43), "push to acme/widgets refused", "\t \u2028 ",
		strings.Repeat("界", 220) + "alpha beta" + strings.Repeat("界", 70),
	} {
		if got, ok := reporter.Diagnostic(raw, 160); got != "" || ok {
			t.Errorf("accepted %q as %q", raw, got)
		}
	}
	for _, test := range []struct{ raw, want string }{
		{"  a\tb\u2028c\u2029d\x00e\r", "a b c d e"},
		{strings.Repeat("界", 400), strings.Repeat("界", 159) + "…"},
	} {
		if got, ok := reporter.Diagnostic(test.raw, 160); !ok || got != test.want {
			t.Errorf("got %q, %t, want %q", got, ok, test.want)
		}
	}
	var absent *Reporter
	if _, ok := absent.Diagnostic("clean", 160); ok {
		t.Fatal("nil reporter accepted a diagnostic")
	}
}

func TestReporterShows(t *testing.T) {
	reporter := &Reporter{health: NewHealth(nil, nil), redact: func(text string) string {
		return strings.ReplaceAll(text, "3: open", "[redacted]")
	}}
	if reporter.Shows("run R1 failed (released, command exited 3: open config.yaml)", ": open config.yaml)") {
		t.Fatal("accepted a diagnostic redacted across its boundary")
	}
	if reporter.Shows(strings.Repeat("界", 301), "界") {
		t.Fatal("accepted a clipped message")
	}
	if !reporter.Shows(strings.Repeat("界", 300), "界") {
		t.Fatal("rejected an unclipped message")
	}
}
