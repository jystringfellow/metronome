package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/github"
)

// State transport must not turn a partial outcome report into full delivery,
// including when only the successful receipts need pending recovery.
func TestTeamNotifyStateWithOutcomes(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, mode := range []string{"legacy", "staged", "paths"} {
			for _, scenario := range []string{"mixed", "refused", "record failure", "all gap", "all retry", "invalid report", "command failure"} {
				if version == 1 && mode == "legacy" && scenario == "record failure" {
					continue // Legacy receipts are reissued by ID rather than held pending.
				}
				t.Run(fmt.Sprintf("v%d/%s/%s", version, mode, scenario), func(t *testing.T) {
					var f *teamNotifyFixture
					if mode == "paths" {
						p := newPathFixture(t, 5)
						for i := 1; i <= 3; i++ {
							p.add("acme/app", i, github.ChecksNone)
						}
						p.report("")
						f = p.teamNotifyFixture
					} else {
						f = newTeamNotifyFixture(t, 5)
						if mode == "staged" {
							f.cfg.TeamNotify.Stages = []string{"ready"}
						}
						for i := 1; i <= 3; i++ {
							f.add("acme/app", i, false, github.ChecksNone)
						}
					}
					entries := map[string]map[string]any{"acme/app#1": outcome("gap", "needs review"), "acme/app#2": outcome("retry", "try later")}
					if scenario == "all gap" || scenario == "all retry" {
						kind := strings.TrimPrefix(scenario, "all ")
						for i := 1; i <= 3; i++ {
							entries[fmt.Sprintf("acme/app#%d", i)] = outcome(kind, "try later")
						}
					}
					deliveryOutcomes(f, version, entries)
					f.destinations = nil
					state := "adapter-private-state"
					if scenario == "refused" {
						state = "\x00"
					}
					if err := os.WriteFile(filepath.Join(f.dir, "state-output"), []byte(state), 0600); err != nil {
						t.Fatal(err)
					}
					switch scenario {
					case "record failure":
						f.failRecord = true
					case "invalid report":
						f.mode("report")
						if err := os.WriteFile(filepath.Join(f.dir, "delivery-output"), []byte(`{"delivered":[]}`), 0600); err != nil {
							t.Fatal(err)
						}
					case "command failure":
						f.mode("fail")
					}
					loop := f.loop()
					health := runTeamHealth(f, loop)
					status := health.Snapshot().Loops[0]
					wantState := ""
					if scenario == "mixed" {
						wantState = state
					}
					if f.engine.TeamNoticeState() != wantState {
						t.Fatal("unexpected state commit")
					}
					if strings.Contains(f.out.String(), "adapter-private-state") || strings.Contains(status.LastError, "adapter-private-state") {
						t.Fatal("state leaked")
					}
					if scenario == "invalid report" || scenario == "command failure" {
						if len(status.Gaps) != 0 || f.recordCalls != 0 {
							t.Fatal("invalid invocation applied partial outcomes")
						}
						if status.LastError == "" {
							t.Fatal("invalid invocation succeeded")
						}
						deliveryOutcomes(f, version, nil)
						f.round(loop, nil, "acme/app#1", "acme/app#2", "acme/app#3")
						return
					}
					if scenario == "all gap" || scenario == "all retry" {
						if f.recordCalls != 0 {
							t.Fatal("zero delivered committed state or receipts")
						}
						if scenario == "all retry" {
							deliveryOutcomes(f, version, nil)
							f.round(loop, nil, "acme/app#1", "acme/app#2", "acme/app#3")
						}
						return
					}
					if len(status.Gaps) != 1 || status.Gaps[0].Reason != "needs review" {
						t.Fatalf("lost gap: %+v", status)
					}
					if !f.registered("acme/app#1").NoticedAt.IsZero() || !f.registered("acme/app#2").NoticedAt.IsZero() {
						t.Fatal("recorded undelivered notice")
					}
					if scenario == "refused" && status.LastError != errTeamNoticeState.Error() {
						t.Fatalf("refusal: %+v", status)
					}
					if scenario == "record failure" {
						if status.LastError != errTeamNotifyRecord.Error() || !f.registered("acme/app#3").NoticedAt.IsZero() {
							t.Fatal("record failure lost")
						}
						before := len(f.wire)
						// Path recovery returns after receipts; repo recovery can immediately
						// issue the retry. Neither request may replay the proposed state.
						if mode == "paths" {
							f.round(loop, nil)
						} else {
							if err := os.Remove(filepath.Join(f.dir, "state-output")); err != nil {
								t.Fatal(err)
							}
							f.round(loop, nil, "acme/app#2")
						}
						for _, entry := range f.wire[before:] {
							if strings.HasPrefix(entry, "/record ") && strings.Contains(entry, `"state":`) {
								t.Fatal("recovery replayed state")
							}
						}
						if f.engine.TeamNoticeState() != "" {
							t.Fatal("recovery persisted failed state")
						}
					}
					if f.registered("acme/app#3").NoticedAt.IsZero() {
						t.Fatal("successful receipt lost")
					}
					if version == 2 {
						assertRecoveredTeamThread(f, "acme/app#3", "example")
					}
					if err := os.Remove(filepath.Join(f.dir, "state-output")); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					// The retry counter survives receipt recovery and refused state. Only
					// reissuing this notice spends attempts; the successful notice stays told.
					rounds := maxTeamCarryRounds
					if scenario == "record failure" && mode != "paths" {
						rounds--
					}
					for range rounds {
						f.round(loop, nil, "acme/app#2")
					}
					f.round(loop, nil)
					deliveryOutcomes(f, version, nil)
					f.now = f.now.Add(teamGapTTL)
					f.round(loop, nil, "acme/app#1", "acme/app#2")
				})
			}
		}
	}
}
