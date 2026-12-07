package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func routeAttempts(f *teamNotifyFixture) []teamRouteAttempt {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "route-attempts"))
	if err != nil {
		f.t.Fatal(err)
	}
	var attempts []teamRouteAttempt
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var attempt teamRouteAttempt
		if err := json.Unmarshal([]byte(line), &attempt); err != nil {
			f.t.Fatal(err)
		}
		attempts = append(attempts, attempt)
	}
	return attempts
}

func assertRecoveredTeamThread(f *teamNotifyFixture, pr, team string) {
	f.t.Helper()
	stages := []string{"ready", "checks_green"}
	page, err := f.engine.TeamNotifyCandidates([]flow.TeamRoute{{Repo: strings.Split(pr, "#")[0], Team: team, Since: f.cfg.Teams[0].Since, Stages: stages}}, nil, nil, nil, 100, flow.TeamStagesPolicy{Stages: stages})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, candidate := range page.Candidates {
		if candidate.PR == pr {
			if candidate.Thread != "example-thread" {
				f.t.Fatalf("pending recovery lost thread: %+v", candidate)
			}
			return
		}
	}
	f.t.Fatal("missing recovered PR projection")
}

func TestTeamNotifyOrdinaryCarrySurvivesRepoDrain(t *testing.T) {
	f := newTeamNotifyFixture(t, 1)
	f.configureRoute()
	f.cfg.Teams = nil
	for i := 1; i <= 2; i++ {
		f.add("acme/a", i, false, github.ChecksNone)
	}
	for i := 1; i <= 3; i++ {
		f.add("acme/b", i, false, github.ChecksNone)
	}
	f.routeReport("ok", routeOutcome("repo", "acme/a", "retry", "later"), f.routeEntry("acme/b", time.Time{}))
	f.mode("fail")
	loop := f.loop()
	f.round(loop, teamDeliveryErrors.command, "acme/b#1")
	f.mode("ok")
	f.routeReport("ok", f.routeEntry("acme/a", time.Time{}), f.routeEntry("acme/b", time.Time{}))
	for i := 1; i <= 2; i++ {
		f.round(loop, nil, fmt.Sprintf("acme/a#%d", i))
	}
	f.routeReport("ok", f.routeEntry("acme/b", time.Time{}))
	f.mode("fail")
	for range maxTeamCarryRounds {
		f.round(loop, teamDeliveryErrors.command, "acme/b#1")
		request := f.requests[len(f.requests)-1]
		if request.After == nil || *request.After != (flow.PRCursor{Repo: "acme/b", Number: 1}) || !slices.Equal(request.Carry, []string{"acme/b#1"}) {
			t.Fatalf("drain spent or discarded ordinary carry: %+v", request)
		}
	}
	f.mode("ok")
	f.round(loop, nil, "acme/b#2")
	if len(f.requests[len(f.requests)-1].Carry) != 0 {
		t.Fatal("ordinary carry never expired")
	}
}

func TestTeamNotifyRepoDrainCursorSurvivesFullCarryPage(t *testing.T) {
	f := newTeamNotifyFixture(t, 1)
	f.configureRoute()
	f.cfg.Teams = nil
	for i := 1; i <= 4; i++ {
		f.add("acme/app", i, false, github.ChecksNone)
	}
	f.routeReport("ok", routeOutcome("repo", "acme/app", "retry", "later"))
	loop := f.loop()
	f.round(loop, nil)
	f.routeReport("ok", f.routeEntry("acme/app", time.Time{}))
	f.round(loop, nil, "acme/app#1")
	deliveryOutcomes(f, 1, map[string]map[string]any{"acme/app#2": outcome("retry", "later")})
	f.round(loop, nil, "acme/app#2")
	f.round(loop, nil, "acme/app#2") // Carry fills the page; Next is nil.
	deliveryOutcomes(f, 1, nil)
	f.round(loop, nil, "acme/app#2")
	request := f.requests[len(f.requests)-1]
	if request.After == nil || *request.After != (flow.PRCursor{Repo: "acme/app", Number: 2}) {
		t.Fatalf("carry reset drain cursor: %+v", request)
	}
	f.round(loop, nil, "acme/app#3")
	request = f.requests[len(f.requests)-1]
	if request.After == nil || request.After.Number != 2 {
		t.Fatalf("drain restarted after carry: %+v", request)
	}
	f.round(loop, nil, "acme/app#4")
}

func TestTeamNotifyRepoRetryOmissionRetiresUnmappedRepo(t *testing.T) {
	f := newTeamNotifyFixture(t, 1)
	f.configureRoute()
	f.cfg.Teams = nil
	f.flowConfig.Limits.Review = 210
	f.restart()
	f.add("acme/a", 1, false, github.ChecksNone)
	for i := 0; i < 199; i++ {
		f.add(fmt.Sprintf("acme/m%03d", i), 1, false, github.ChecksNone)
	}
	f.add("acme/z", 1, false, github.ChecksNone)
	f.routeReport("ok", routeOutcome("repo", "acme/a", "retry", "later"))
	loop := f.loop()
	f.round(loop, nil)
	f.routeReport("ok")
	f.round(loop, nil)
	f.checkRouteAttempt("acme/a", "acme/z")
	f.round(loop, nil)
	// The fresh scan has wrapped to the first page. Consume it again, then the
	// next z-only lookup must no longer include the resolved retry outside it.
	f.round(loop, nil)
	f.checkRouteAttempt("acme/z")
}

func TestTeamNotifyPathRepoRetryOmissionResetsAttempts(t *testing.T) {
	f := newPathFixture(t, 1)
	f.add("acme/app", 1, github.ChecksNone)
	retry := routeOutcome("repo", "acme/app", "retry", "last reason")
	f.report(retry)
	loop := f.loop()
	f.round(loop, nil)
	f.report("")
	f.mode("fail")
	f.round(loop, teamDeliveryErrors.command, "acme/app#1|example|ready")
	f.report(retry)
	f.mode("ok")
	for range maxTeamCarryRounds - 1 {
		f.round(loop, nil)
	}
	h := runTeamHealth(f.teamNotifyFixture, loop)
	if len(h.Snapshot().Loops[0].Gaps) != 0 {
		t.Fatal("omitted repo retained its old retry count")
	}
	h = runTeamHealth(f.teamNotifyFixture, loop)
	assertTeamGap(t, h, teamRepoGap, "acme/app", "last reason")
}

func TestTeamNotifyPathRouteRetrySurvivesReadSkip(t *testing.T) {
	f := newPathFixture(t, 2)
	for i := 1; i <= 4; i++ {
		f.add("acme/app", i, github.ChecksNone)
	}
	f.report("", routeOutcome("pr", "acme/app#1", "retry", "later"))
	loop := f.loop()
	f.round(loop, nil, "acme/app#2|example|ready")
	f.report("")
	f.source.fails["acme/app#1"] = true
	f.round(loop, nil, "acme/app#3|example|ready")
	delete(f.source.fails, "acme/app#1")
	f.round(loop, nil, "acme/app#1|example|ready", "acme/app#4|example|ready")
	request := f.requests[len(f.requests)-1]
	if request.After == nil || request.After.Number != 3 || !slices.Equal(request.Carry, []string{"acme/app#1"}) {
		t.Fatalf("transient read dropped route retry: %+v", request)
	}
}

func TestTeamNotifyRecoveredRevisitDoesNotDisableOrdinaryExpiry(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprint(scoped), func(t *testing.T) {
			f := newTeamNotifyFixture(t, 2)
			f.configureRoute()
			f.routeReport("ok")
			f.destinations = nil
			if scoped {
				f.cfg.TeamNotify.Workstreams = []string{"default"}
			}
			for i := 1; i <= 5; i++ {
				f.add("acme/app", i, false, github.ChecksNone)
			}
			deliveryOutcomes(f, 2, map[string]map[string]any{"acme/app#2": outcome("retry", "later")})
			loop := f.loop()
			f.failRecord = true
			f.round(loop, errTeamNotifyRecord, "acme/app#1", "acme/app#2")
			deliveryOutcomes(f, 2, nil)
			f.round(loop, nil, "acme/app#2", "acme/app#3")
			f.cfg.TeamNotify.Batch = new(1) // The closure reads BatchSize each round.
			f.mode("fail")
			f.round(loop, teamDeliveryErrors.command, "acme/app#4")
			for range maxTeamCarryRounds {
				f.round(loop, teamDeliveryErrors.command, "acme/app#4")
				if slices.Contains(f.repoRequests[len(f.repoRequests)-1].Carry, "acme/app#1") {
					t.Fatal("recovered revisit remained queued")
				}
			}
			f.mode("v2")
			f.round(loop, nil, "acme/app#5")
			if len(f.requests[len(f.requests)-1].Carry) != 0 {
				t.Fatal("revisit disabled ordinary carry expiry")
			}
		})
	}
}

func TestTeamNotifyInvalidDeliveryOutcomesAtomic(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, pathMode := range []bool{false, true} {
			for _, failure := range []string{"reason", "missing", "unknown", "oversized", "malformed"} {
				t.Run(fmt.Sprintf("v%d/path%t/%s", version, pathMode, failure), func(t *testing.T) {
					var f *teamNotifyFixture
					if pathMode {
						p := newPathFixture(t, 2)
						for i := 1; i <= 3; i++ {
							p.add("acme/app", i, github.ChecksNone)
						}
						p.report("")
						f = p.teamNotifyFixture
					} else {
						f = newTeamNotifyFixture(t, 2)
						for i := 1; i <= 3; i++ {
							f.add("acme/app", i, false, github.ChecksNone)
						}
					}
					f.destinations = nil
					f.cfg.TeamNotify.ReportVersion = version
					key := func(pr string) string {
						if f.cfg.TeamStaged() {
							pr += "|example|ready|"
						}
						return flow.TeamNoticeID(pr)
					}
					first := routeOutcome("id", key("acme/app#1"), "gap", "must not apply")
					second, _ := json.Marshal(key("acme/app#2"))
					if version == 2 {
						second = []byte(fmt.Sprintf(`{"id":%q}`, key("acme/app#2")))
					}
					body := `{"delivered":[` + first + `,` + string(second) + `]}`
					switch failure {
					case "reason":
						body = `{"delivered":[` + first + `,` + routeOutcome("id", key("acme/app#2"), "retry", "") + `]}`
					case "missing":
						body = `{"delivered":[` + first + `]}`
					case "unknown":
						unknown := `"unissued"`
						if version == 2 {
							unknown = `{"id":"unissued"}`
						}
						body = `{"delivered":[` + first + `,` + unknown + `]}`
					case "oversized":
						body += strings.Repeat(" ", maxNotifyReport)
					case "malformed":
						body = body[:len(body)-1]
					}
					if err := os.WriteFile(filepath.Join(f.dir, "delivery-output"), []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
					f.mode("report")
					loop := f.loop()
					h := runTeamHealth(f, loop)
					status := h.Snapshot().Loops[0]
					if status.LastError != teamDeliveryErrors.report.Error() || len(status.Gaps) != 0 || f.recordCalls != 0 {
						t.Fatalf("invalid delivery applied partial outcomes: %+v records=%d", status, f.recordCalls)
					}
					for _, pr := range []string{"acme/app#1", "acme/app#2"} {
						if !f.registered(pr).NoticedAt.IsZero() {
							t.Fatal("invalid report recorded receipt")
						}
					}
					deliveryOutcomes(f, version, nil)
					f.round(loop, nil, "acme/app#1", "acme/app#2")
					request := f.requests[len(f.requests)-1]
					if request.After == nil || *request.After != (flow.PRCursor{Repo: "acme/app", Number: 2}) || !slices.Equal(request.Carry, []string{"acme/app#1", "acme/app#2"}) {
						t.Fatalf("invalid report lost failure carry: %+v", request)
					}
				})
			}
		}
	}
}

func TestTeamNotifyInvalidRouteOutcomesAtomic(t *testing.T) {
	for _, pathMode := range []bool{false, true} {
		t.Run(fmt.Sprint(pathMode), func(t *testing.T) {
			var f *teamNotifyFixture
			var add func(string)
			var set func(string)
			identity, kind, gapKey, retryKey := "repo", teamRepoGap, "acme/gap", "acme/c"
			expectedCursor := flow.PRCursor{Repo: "acme/b", Number: 1}
			expectedCarry := []string{"acme/b#1"}
			if pathMode {
				p := newPathFixture(t, 4)
				f = p.teamNotifyFixture
				add = func(repo string) { p.add(repo, 1, github.ChecksNone) }
				set = func(entry string) { p.report("", entry) }
				identity, kind, gapKey, retryKey = "pr", teamPRGap, "acme/gap#1", "acme/c#1"
				expectedCursor.Repo = "acme/gap"
				expectedCarry = append(expectedCarry, "acme/c#1")
			} else {
				f = newTeamNotifyFixture(t, 2)
				f.configureRoute()
				add = func(repo string) { f.add(repo, 1, false, github.ChecksNone) }
				set = func(entry string) { f.routeReport("ok", entry) }
			}
			f.cfg.Teams[0].Repos = []string{"acme/a", "acme/b", "acme/c", "acme/gap", "acme/z"}
			f.cfg.TeamNotify.ReportVersion = 2
			f.destinations = nil
			add("acme/gap")
			set(routeOutcome(identity, gapKey, "gap", "expires"))
			loop := f.loop()
			h := runTeamHealth(f, loop)
			assertTeamGap(t, h, kind, gapKey, "expires")
			f.now = f.now.Add(time.Hour)
			for _, repo := range []string{"acme/a", "acme/b", "acme/c", "acme/z"} {
				add(repo)
			}
			set(routeOutcome(identity, retryKey, "retry", "initial"))
			deliveryOutcomes(f, 2, map[string]map[string]any{"acme/b#1": outcome("retry", "temporary")})
			f.failRecord = true
			f.round(loop, errTeamNotifyRecord, "acme/a#1", "acme/b#1")
			before, err := f.storage.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(teamGapTTL - time.Hour)
			// Path-mode pending recovery intentionally consumes its own round. Repo
			// recovery precedes routing in the same round, even if that route is invalid.
			if pathMode {
				h = runTeamHealth(f, loop)
				if f.recordCalls != 2 || len(h.Snapshot().Loops[0].Gaps) != 0 {
					t.Fatal("pending recovery did not prune clock-expired gaps")
				}
			}
			freshKey := "acme/z"
			if pathMode {
				freshKey += "#1"
			}
			report := func(entries string) string {
				if pathMode {
					return `{"routes":[],"pr_routes":[` + entries + `]}`
				}
				return `{"routes":[` + entries + `]}`
			}
			invalidReason := func(key string) string { return routeOutcome(identity, key, "retry", "") }
			failures := []struct{ name, mode, body string }{
				{"malformed", "ok", "{"},
				{"oversized", "oversized", ""},
				{"unknown-repo", "ok", `{"routes":[` + routeOutcome("repo", "acme/unknown", "gap", "must not apply") + `]}`},
				{"unknown-pr", "ok", `{"routes":[],"pr_routes":[` + routeOutcome("pr", "acme/z#999", "gap", "must not apply") + `]}`},
				{"invalid-fresh", "ok", report(routeOutcome(identity, retryKey, "gap", "must not apply") + "," + invalidReason(freshKey))},
				{"invalid-retry", "ok", report(routeOutcome(identity, freshKey, "gap", "must not apply") + "," + invalidReason(retryKey))},
			}
			candidateCalls := len(f.requests)
			for _, failure := range failures {
				f.routeReport(failure.mode)
				if failure.mode == "ok" {
					if err := os.WriteFile(filepath.Join(f.dir, "route-output"), []byte(failure.body), 0600); err != nil {
						t.Fatal(err)
					}
				}
				calls := len(routeAttempts(f))
				h = runTeamHealth(f, loop)
				status := h.Snapshot().Loops[0]
				if status.LastError != teamRouteErrors.report.Error() || len(status.Gaps) != 0 || f.recordCalls != 2 {
					t.Fatalf("%s: invalid report applied outcomes or lost recovery/expiry: %+v records=%d", failure.name, status, f.recordCalls)
				}
				attempts := routeAttempts(f)
				if len(attempts) != calls+1 {
					t.Fatal("fresh and retry inputs were not validated in one call")
				}
				asked := attempts[len(attempts)-1].Repos
				if !slices.Contains(asked, "acme/c") || !slices.Contains(asked, "acme/z") {
					t.Fatalf("did not combine retry and fresh repos: %v", asked)
				}
				if pathMode {
					request := f.requests[len(f.requests)-1]
					if request.After == nil || *request.After != expectedCursor || !slices.Equal(request.Carry, expectedCarry) {
						t.Fatalf("%s: failed report moved carry/cursor: %+v", failure.name, request)
					}
				} else if len(f.requests) != candidateCalls {
					t.Fatal("invalid repo route report read candidates")
				}
				events, err := f.storage.Load(t.Context())
				if err != nil || len(events) != len(before)+1 {
					t.Fatalf("%s: changed events beyond recovered receipt: %d -> %d (%v)", failure.name, len(before), len(events), err)
				}
				if f.registered("acme/a#1").NoticedAt.IsZero() {
					t.Fatal("pending receipt lost")
				}
				for _, pr := range []string{"acme/b#1", "acme/c#1", "acme/gap#1", "acme/z#1"} {
					if !f.registered(pr).NoticedAt.IsZero() {
						t.Fatal("invalid report delivered a new receipt")
					}
				}
				assertRecoveredTeamThread(f, "acme/a#1", "example")
			}
			set(routeOutcome(identity, retryKey, "retry", "last"))
			want := []string{"acme/b#1", "acme/gap#1"}
			if pathMode {
				want = []string{"acme/b#1", "acme/z#1"}
			}
			f.round(loop, nil, want...)
			request := f.requests[len(f.requests)-1]
			restoredCarry := expectedCarry
			if !pathMode {
				restoredCarry = mergeTeamCarry(restoredCarry, []string{"acme/a#1"})
			}
			if request.After == nil || *request.After != expectedCursor || !slices.Equal(request.Carry, restoredCarry) {
				t.Fatalf("invalid rounds changed recovered cursor/carry: %+v", request)
			}
			// Actual eligibility resumes for the expired gap. Neither retry counter was
			// spent/reset by any invalid report: the fourth valid retry promotes both.
			want = []string{"acme/b#1", "acme/z#1"}
			if pathMode {
				want = []string{"acme/b#1", "acme/gap#1"}
			}
			f.round(loop, nil, want...)
			h = runTeamHealth(f, loop)
			status := h.Snapshot().Loops[0]
			if len(status.Gaps) != 2 || !slices.ContainsFunc(status.Gaps, func(g supervise.LoopGap) bool { return g.Kind == kind && g.Target == retryKey && g.Reason == "last" }) {
				t.Fatalf("invalid reports changed retries: %+v", status)
			}
		})
	}
}
