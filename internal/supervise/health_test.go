package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestHealthUpdateEvery(t *testing.T) {
	health := NewHealth(nil, nil)
	loop := Loop{Name: "dispatch", Every: time.Minute, Revision: 42, Skill: "review", Sandboxed: true}
	health.Register([]Loop{loop})
	version := health.Version()
	health.UpdateEvery(loop.Name, time.Second)
	status := health.Snapshot().Loops[0]
	if status.EverySeconds != 1 || status.Revision != 42 || status.Skill != "review" || !status.Sandboxed || health.Version() != version+1 {
		t.Fatalf("unexpected updated status: %+v", status)
	}
	health.UpdateEvery(loop.Name, time.Second)
	health.UpdateEvery("missing", time.Second)
	if health.Version() != version+1 || health.IsStopped(loop.Name) || health.IsStopped("missing") {
		t.Fatal("unexpected health change or stopped state")
	}
	health.Disable(loop, "test")
	if !health.IsStopped(loop.Name) {
		t.Fatal("disabled loop is not stopped")
	}
}

func TestHealthVersion(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	loop := Loop{Name: "poll"}
	reporter := &Reporter{health: health, name: loop.Name, generation: health.register(loop)}
	version := health.Version()
	health.register(loop)
	health.Unregister("unknown")
	reporter.MergeHoldCount(0)
	if health.Version() != version {
		t.Fatal("no-op changed version")
	}
	reporter.MergeHoldCount(1)
	if health.Version() != version+1 {
		t.Fatal("effective update did not change version")
	}
	reporter.SetGaps([]LoopGap{{Target: "first", ExpiresAt: now.Add(time.Second)}, {Target: "second", ExpiresAt: now.Add(2 * time.Second)}})
	version = health.Version()
	for remaining := 1; remaining >= 0; remaining-- {
		now = now.Add(time.Second)
		version++
		got, report := health.SnapshotWithVersion()
		if got != version || len(report.Loops[0].Gaps) != remaining || health.Version() != version {
			t.Fatalf("expiry: %d %+v", got, report)
		}
	}
	health.Unregister(loop.Name)
	if health.Version() != version+1 {
		t.Fatal("unregister did not change version")
	}
}

func TestHealthVersionAdvancesOnNoWorkRun(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	loop := Loop{Name: "poll"}
	reporter := &Reporter{health: health, name: loop.Name, generation: health.register(loop), ctx: t.Context(), now: health.now}
	reporter.Succeeded("no new work")
	version, before := health.SnapshotWithVersion()
	now = now.Add(time.Second)
	reporter.Succeeded("no new work")
	got, after := health.SnapshotWithVersion()
	if got != version+1 || !after.Loops[0].LastRunAt.Equal(now) || !after.Loops[0].LastSuccessAt.Equal(now) {
		t.Fatalf("no-work run: version %d -> %d, report %+v", version, got, after)
	}
	if after.Loops[0].Summary != before.Loops[0].Summary || after.Loops[0].State != before.Loops[0].State {
		t.Fatalf("no-work run changed status: before %+v, after %+v", before, after)
	}
	if health.Version() != got {
		t.Fatal("unchanged read advanced health version")
	}
}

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

func TestSnapshotGapAndUnroutableIsolation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	reporter := &Reporter{health: health, name: "team", generation: health.register(Loop{Name: "team"})}
	reporter.SetGaps([]LoopGap{{Kind: "pr_route", Target: "acme/app#1", Reason: "temporary\u2028gap\u2029reason", RecordedAt: now, ExpiresAt: now.Add(24 * time.Hour)}})
	reporter.TeamNotifyUnroutable(&TeamNotifyUnroutable{
		Count: 2, PRs: []UnroutablePR{{PR: "acme/app#2", Reason: "No owning team"}},
		Next: &flow.PRCursor{Repo: "acme/app", Number: 2},
	})
	reporter.SlackAskCounts(SlackAskStatus{Skipped: map[string]int{"example": 1}})
	reporter.update(func(status *LoopStatus) { status.State = "stopped" })
	got := health.Snapshot().Loops[0]
	if got.Gaps[0].Reason != "temporary gap reason" {
		t.Fatalf("unsanitized gap: %+v", got.Gaps)
	}
	got.Gaps[0].Reason = "changed"
	got.Unroutable.PRs[0].Reason = "changed"
	got.Unroutable.Next.Number = 99
	got.SlackAsks.Skipped["example"] = 99
	got = health.Snapshot().Loops[0]
	if got.Gaps[0].Reason != "temporary gap reason" || got.Unroutable.PRs[0].Reason != "No owning team" || got.Unroutable.Next.Number != 2 || got.SlackAsks.Skipped["example"] != 1 {
		t.Fatalf("snapshot aliases mutable data: %+v", got)
	}
	now = now.Add(24 * time.Hour)
	got = health.Snapshot().Loops[0]
	data, err := json.Marshal(got)
	if err != nil || got.State != "stopped" || got.Gaps != nil || strings.Contains(string(data), `"gaps"`) || got.Unroutable.Count != 2 || got.Unroutable.PRs[0].Reason != "No owning team" {
		t.Fatalf("expiry affected durable preview: %s, %v", data, err)
	}
}

func TestHealthGapVersionsAndSnapshotIsolation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	health := NewHealth(func() time.Time { return now }, nil)
	first := &Reporter{health: health, name: "first", generation: health.register(Loop{Name: "first"})}
	second := &Reporter{health: health, name: "second", generation: health.register(Loop{Name: "second"})}
	first.SetGaps([]LoopGap{{Target: "earliest", ExpiresAt: now.Add(time.Second)}})
	gaps := []LoopGap{{Target: "permanent"}, {Target: "later", ExpiresAt: now.Add(2 * time.Second)}}
	second.SetGaps(gaps)
	version := health.Version()
	second.SetGaps(gaps)
	if health.Version() != version {
		t.Fatal("identical gap report invalidated")
	}
	_, snapshot := health.SnapshotWithVersion()
	snapshot.Loops[1].Gaps[0].Target = "mutated snapshot"
	if health.Snapshot().Loops[1].Gaps[0].Target == "mutated snapshot" {
		t.Fatal("snapshot aliases gaps")
	}
	health.Unregister("first")
	version++
	now = now.Add(time.Second)
	if health.Version() != version {
		t.Fatal("removed loop's gap deadline invalidated")
	}
	first.SetGaps(gaps)
	if health.Version() != version {
		t.Fatal("stale reporter invalidated")
	}
	now = now.Add(time.Second)
	if health.Version() != version+1 {
		t.Fatal("Version did not prune at the exact deadline")
	}
	version, snapshot = health.SnapshotWithVersion()
	if len(snapshot.Loops[0].Gaps) != 1 || snapshot.Loops[0].Gaps[0].Target != "permanent" {
		t.Fatal("non-expiring gap lost", snapshot)
	}
	now = now.Add(time.Hour)
	if health.Version() != version {
		t.Fatal("repeated reads invalidated permanent gap")
	}
}

func TestReporterNotes(t *testing.T) {
	health := NewHealth(nil, func(text string) string { return strings.ReplaceAll(text, "secret", "[redacted]") })
	loop := Loop{Name: "publish", Kind: "publish"}
	reporter := &Reporter{health: health, name: loop.Name, generation: health.register(loop)}
	var absent *Reporter
	absent.SetNotes([]string{"ignored"})
	reporter.SetNotes([]string{"owner acme: secret\nnote", ""})
	reporter.Summarize("published 1 transition")
	if reporter.summary != "owner acme: [redacted] note; published 1 transition" {
		t.Fatalf("summary = %q", reporter.summary)
	}
	got := health.Snapshot().Loops[0].Notes
	if !reflect.DeepEqual(got, []string{"owner acme: [redacted] note"}) {
		t.Fatalf("notes = %q", got)
	}
	got[0] = "changed"
	if health.Snapshot().Loops[0].Notes[0] == "changed" {
		t.Fatal("snapshot shares note storage")
	}
	reporter.SetNotes(nil)
	if health.Snapshot().Loops[0].Notes != nil {
		t.Fatal("notes not cleared")
	}
}

func TestReporterNotesSummaryKeepsRoundSummary(t *testing.T) {
	health := NewHealth(nil, nil)
	reporter := &Reporter{health: health, name: "publish", generation: health.register(Loop{Name: "publish"})}
	var notes []string
	for i := range 8 {
		notes = append(notes, fmt.Sprintf("owner initech: the GitHub App is not installed (install it in the org to publish for initech/repo-%d)", i))
	}
	reporter.SetNotes(notes)
	summary := strings.Repeat("published 7 transitions ", 6)
	reporter.Summarize(summary)
	if !strings.HasSuffix(reporter.summary, strings.TrimSpace(summary)) || !strings.HasPrefix(reporter.summary, notes[0]+" (+7 more in notes); ") {
		t.Fatalf("summary = %q", reporter.summary)
	}
	reporter.SetNotes([]string{strings.Repeat("x", 290)})
	reporter.Summarize("published 1 transition")
	if !strings.HasSuffix(reporter.summary, "…; published 1 transition") || utf8.RuneCountInString(reporter.summary) != summaryNoteBudget+len("; published 1 transition") {
		t.Fatalf("summary = %q", reporter.summary)
	}
}

func TestRoundWithoutNotesClearsPreviousNotes(t *testing.T) {
	health := NewHealth(nil, nil)
	var round int
	var statuses []LoopStatus
	Run(t.Context(), []Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
		round++
		switch round {
		case 1:
			ReporterFrom(ctx).SetNotes([]string{"owner initech: not installed"})
			ReporterFrom(ctx).Summarize("published 1 transition")
		case 2:
			ReporterFrom(ctx).Summarize("published 0 transitions")
		case 3:
			ReporterFrom(ctx).SetNotes([]string{"owner initech: not installed"})
		case 4:
			return errors.New("board unavailable")
		}
		return nil
	}}}, Options{Health: health, Wait: func(context.Context, time.Duration) error {
		statuses = append(statuses, health.Snapshot().Loops[0])
		if round == 4 {
			return errors.New("done")
		}
		return nil
	}})
	if got := statuses[0]; !reflect.DeepEqual(got.Notes, []string{"owner initech: not installed"}) || got.Summary != "owner initech: not installed; published 1 transition" {
		t.Fatalf("round 1 = %+v", got)
	}
	if got := statuses[1]; got.Notes != nil || got.Summary != "published 0 transitions" {
		t.Fatalf("round 2 = %+v", got)
	}
	if got := statuses[2]; !reflect.DeepEqual(got.Notes, []string{"owner initech: not installed"}) {
		t.Fatalf("round 3 = %+v", got)
	}
	if got := statuses[3]; got.Notes != nil || got.State != "failing" {
		t.Fatalf("round 4 = %+v", got)
	}
}
