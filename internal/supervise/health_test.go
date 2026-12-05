package supervise

import (
	"encoding/json"
	"strings"
	"testing"
)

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
