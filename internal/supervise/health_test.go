package supervise

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestLoopHealthUnroutable(t *testing.T) {
	health := NewHealth(nil, func(text string) string { return strings.ReplaceAll(text, "private", "[redacted]") })
	if got := health.Sanitize("private\u2028a\u2029b mrt_R1_" + strings.Repeat("a", 43)); got != "[redacted] a b [redacted]" {
		t.Fatal(got)
	}
	loop := Loop{Name: "team notify", Kind: "team_notify"}
	reporter := &Reporter{health: health, name: loop.Name, generation: health.register(loop), ctx: t.Context(), now: health.now}
	page := TeamNotifyUnroutable{Count: 22, Exhausted: true}
	for number := 1; number <= 22; number++ {
		page.PRs = append(page.PRs, UnroutablePR{PR: fmt.Sprintf("acme/private#%d", number), Head: "private", Base: "private", Reason: strings.Repeat("x", 256)})
	}
	reporter.TeamNotifyUnroutable(&page)
	reporter.Succeeded("healthy")
	got := health.Snapshot().Loops[0].Unroutable
	if got == nil || got.Count != 22 || len(got.PRs) != 20 || got.Exhausted || got.Next == nil || *got.Next != (flow.PRCursor{Repo: "acme/private", Number: 20}) || got.PRs[0].PR != "acme/[redacted]#1" || got.PRs[0].Head != "[redacted]" || got.PRs[0].Base != "[redacted]" || len(got.PRs[0].Reason) != 256 || len(got.PRs[1].Reason) != 256 {
		t.Fatalf("preview: %+v", got)
	}
	got.PRs[0].Reason = "changed"
	got.Next.Number = 99
	reporter.Failed(errors.New("failed"))
	got = health.Snapshot().Loops[0].Unroutable
	if len(got.PRs[0].Reason) != 256 || got.Next.Number != 20 {
		t.Fatal("snapshot aliases mutable data")
	}
	reporter.TeamNotifyUnroutable(&TeamNotifyUnroutable{})
	if health.Snapshot().Loops[0].Unroutable != nil {
		t.Fatal("preview not cleared")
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
