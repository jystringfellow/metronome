package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func routeOutcome(identity, key, kind, reason string) string {
	data, _ := json.Marshal(map[string]any{identity: key, kind: map[string]string{"reason": reason}})
	return string(data)
}
func deliveryOutcomes(f *teamNotifyFixture, version int, entries map[string]map[string]any) {
	f.t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		f.t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f.dir, "delivery-outcomes"), data, 0600); err != nil {
		f.t.Fatal(err)
	}
	f.cfg.TeamNotify.ReportVersion = version
	f.mode(fmt.Sprintf("outcomes-v%d", version))
}
func outcome(kind, reason string) map[string]any {
	return map[string]any{kind: map[string]string{"reason": reason}}
}

// Run through the real supervisor to inspect the same sanitized surface used by
// GET /v1/board, with no wall-clock sleeps or subsequent rounds required.
func runTeamHealth(f *teamNotifyFixture, loop supervise.Loop) *supervise.Health {
	f.t.Helper()
	health := supervise.NewHealth(func() time.Time { return f.now }, nil)
	supervise.Run(f.t.Context(), []supervise.Loop{loop}, supervise.Options{
		Health: health, Now: func() time.Time { return f.now }, Out: &f.out, Err: &f.out,
		Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
	})
	return health
}
func assertTeamGap(t *testing.T, h *supervise.Health, kind, target, reason string) {
	t.Helper()
	status := h.Snapshot().Loops[0]
	if len(status.Gaps) != 1 || status.Gaps[0].Kind != kind || status.Gaps[0].Target != target || status.Gaps[0].Reason != reason || !strings.Contains(status.Summary, reason) || len([]rune(status.Summary)) > 301 {
		t.Fatalf("gap status: %+v", status)
	}
	data, _ := json.Marshal(status)
	if hasPrivatePathRouteData(string(data)) {
		t.Fatalf("private health: %s", data)
	}
}

func TestTeamNotifyRouteGapOutcomes(t *testing.T) {
	t.Run("repo", func(t *testing.T) {
		f := newTeamNotifyFixture(t, 5)
		f.configureRoute()
		f.add("acme/app", 1, false, github.ChecksNone)
		f.add("acme/other", 1, false, github.ChecksNone)
		f.routeReport("ok", routeOutcome("repo", "acme/app", "gap", "owner unavailable"))
		// The other repo uses its file route; the explicit gap never falls back.
		f.cfg.Teams[0].Repos = append(f.cfg.Teams[0].Repos, "acme/other")
		f.destinations = nil
		loop := f.loop()
		health := runTeamHealth(f, loop)
		if f.registered("acme/other#1").NoticedAt.IsZero() || !f.registered("acme/app#1").NoticedAt.IsZero() {
			t.Fatal("gap affected another repo or used fallback")
		}
		assertTeamGap(t, health, teamRepoGap, "acme/app", "owner unavailable")
		f.routeReport("ok")
		f.source.prs["acme/app#1"].HeadSHA = testTeamNextHead
		f.round(loop, nil)
		f.now = f.now.Add(teamGapTTL)
		f.round(loop, nil, "acme/app#1")
		if len(health.Snapshot().Loops[0].Gaps) != 0 {
			t.Fatal("stopped snapshot retained expired gap")
		}
	})
	t.Run("path", func(t *testing.T) {
		f := newPathFixture(t, 5)
		f.add("acme/app", 1, github.ChecksNone)
		f.add("acme/app", 2, github.ChecksNone)
		f.report("", routeOutcome("pr", "acme/app#1", "gap", "owner unavailable"))
		f.destinations = nil
		loop := f.loop()
		health := runTeamHealth(f.teamNotifyFixture, loop)
		if f.registered("acme/app#2").NoticedAt.IsZero() || !f.registered("acme/app#1").NoticedAt.IsZero() {
			t.Fatal("gap affected other PR")
		}
		assertTeamGap(t, health, teamPRGap, "acme/app#1", "owner unavailable")
		if routed := f.registered("acme/app#1"); routed.NoticedAt != (time.Time{}) {
			t.Fatal(routed)
		}
		events, err := f.storage.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if string(event.Type) == "pr_routed" && strings.Contains(string(event.Data), `"pr":"acme/app#1"`) {
				t.Fatal("gapped PR got marker")
			}
		}
		f.report("")
		f.round(loop, nil)
		f.now = f.now.Add(teamGapTTL)
		f.round(loop, nil, "acme/app#1|example|ready")
	})
}

func TestTeamNotifyPathStoredRepoGap(t *testing.T) {
	f := newPathFixture(t, 5)
	pr := f.add("acme/app", 1, github.ChecksNone)
	f.add("acme/app", 2, github.ChecksNone)
	f.report(routeOutcome("repo", "acme/app", "gap", "missing default"))
	f.destinations = nil
	loop := f.loop()
	f.round(loop, nil)
	f.report("")
	pr.HeadSHA = testTeamNextHead
	f.round(loop, nil) // A new head cannot clear a repo gap or enable file fallback.
	f.report("", pathEntry("acme/app#1", pathTeam("override")))
	f.round(loop, nil, "acme/app#1|override|ready")
	f.report("")
	f.now = f.now.Add(teamGapTTL)
	f.round(loop, nil, "acme/app#2|example|ready")
}

func TestTeamNotifyPathRouteRetry(t *testing.T) {
	f := newPathFixture(t, 1)
	for i := 1; i <= 3; i++ {
		f.add("acme/app", i, github.ChecksNone)
	}
	retry := routeOutcome("pr", "acme/app#1", "retry", "try again")
	f.report("", retry)
	f.destinations = nil
	loop := f.loop()
	f.round(loop, nil)
	f.report("")
	f.round(loop, nil, "acme/app#1|example|ready")
	// Carry resolution does not consume the fresh cursor; the rest still drain.
	f.round(loop, nil, "acme/app#2|example|ready")
	f.round(loop, nil, "acme/app#3|example|ready")
}

func TestTeamNotifyRouteRetryExhaustion(t *testing.T) {
	for _, pathMode := range []bool{false, true} {
		t.Run(fmt.Sprint(pathMode), func(t *testing.T) {
			var f *teamNotifyFixture
			var set func(string)
			var target, kind string
			if pathMode {
				p := newPathFixture(t, 1)
				p.add("acme/app", 1, github.ChecksNone)
				f = p.teamNotifyFixture
				target, kind = "acme/app#1", teamPRGap
				set = func(reason string) { p.report("", routeOutcome("pr", target, "retry", reason)) }
			} else {
				f = newTeamNotifyFixture(t, 1)
				f.configureRoute()
				f.add("acme/app", 1, false, github.ChecksNone)
				target, kind = "acme/app", teamRepoGap
				set = func(reason string) { f.routeReport("ok", routeOutcome("repo", target, "retry", reason)) }
			}
			f.destinations = nil
			loop := f.loop()
			for i := 0; i < maxTeamCarryRounds; i++ {
				set(fmt.Sprintf("attempt %d", i))
				f.round(loop, nil)
			}
			set("last reason")
			h := runTeamHealth(f, loop)
			assertTeamGap(t, h, kind, target, "last reason")
			if f.recordCalls != 0 {
				t.Fatal("retry delivered")
			}
		})
	}
}

func TestTeamNotifyDeliveryGapAndRetry(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, pathMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/path%t", version, pathMode), func(t *testing.T) {
				var f *teamNotifyFixture
				var loop supervise.Loop
				if pathMode {
					p := newPathFixture(t, 5)
					for i := 1; i <= 3; i++ {
						p.add("acme/app", i, github.ChecksNone)
					}
					p.report("")
					f = p.teamNotifyFixture
				} else {
					f = newTeamNotifyFixture(t, 5)
					for i := 1; i <= 3; i++ {
						f.add("acme/app", i, false, github.ChecksNone)
					}
				}
				deliveryOutcomes(f, version, map[string]map[string]any{"acme/app#1": outcome("gap", "not available"), "acme/app#2": outcome("retry", "later")})
				f.destinations = nil
				loop = f.loop()
				h := runTeamHealth(f, loop)
				id := flow.TeamNoticeID("acme/app#1")
				if f.cfg.TeamStaged() {
					id = flow.TeamNoticeID("acme/app#1|example|ready|")
				}
				assertTeamGap(t, h, teamDeliveryGap, id, "not available")
				if f.registered("acme/app#3").NoticedAt.IsZero() || !f.registered("acme/app#2").NoticedAt.IsZero() {
					t.Fatal("mixed delivery receipts")
				}
				before := f.recordCalls
				deliveryOutcomes(f, version, map[string]map[string]any{"acme/app#2": outcome("retry", "last retry")})
				for range maxTeamCarryRounds - 1 {
					f.round(loop, nil, "acme/app#2")
				}
				h = runTeamHealth(f, loop)
				if len(h.Snapshot().Loops[0].Gaps) != 2 || f.recordCalls != before {
					t.Fatalf("retry exhaustion or empty record: %+v calls=%d", h.Snapshot(), f.recordCalls)
				}
				f.round(loop, nil)
				deliveryOutcomes(f, version, nil)
				f.now = f.now.Add(teamGapTTL)
				f.round(loop, nil, "acme/app#1", "acme/app#2")
			})
		}
	}
}

func TestTeamNotifyMixedReceiptRecovery(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, mode := range []string{"file", "route", "paths"} {
			pathMode := mode == "paths"
			t.Run(fmt.Sprintf("v%d/%s", version, mode), func(t *testing.T) {
				var f *teamNotifyFixture
				if pathMode {
					p := newPathFixture(t, 5)
					p.add("acme/app", 1, github.ChecksNone)
					p.add("acme/app", 2, github.ChecksNone)
					p.report("")
					f = p.teamNotifyFixture
				} else {
					f = newTeamNotifyFixture(t, 5)
					f.cfg.TeamNotify.Stages = []string{"ready"}
					f.add("acme/app", 1, false, github.ChecksNone)
					f.add("acme/app", 2, false, github.ChecksNone)
				}
				if mode == "route" {
					f.configureRoute()
					f.routeReport("ok")
				}
				f.destinations = nil
				deliveryOutcomes(f, version, map[string]map[string]any{"acme/app#2": outcome("retry", "temporary")})
				loop := f.loop()
				f.failRecord = true
				f.round(loop, errTeamNotifyRecord, "acme/app#1", "acme/app#2")
				if !f.registered("acme/app#1").NoticedAt.IsZero() {
					t.Fatal("failed write committed")
				}
				if pathMode {
					f.round(loop, nil)
					f.round(loop, nil, "acme/app#2")
				} else {
					f.round(loop, nil, "acme/app#2")
				}
				if f.registered("acme/app#1").NoticedAt.IsZero() || !f.registered("acme/app#2").NoticedAt.IsZero() {
					t.Fatal("recovery wrote wrong receipt")
				}
				if version == 2 {
					assertRecoveredTeamThread(f, "acme/app#1", "example")
				}

				// Neither /record failure nor pending-only recovery can reset or spend an
				// explicit retry: after two further attempts the fourth outcome promotes it.
				f.round(loop, nil, "acme/app#2")
				if mode == "route" {
					request := f.repoRequests[len(f.repoRequests)-1]
					if slices.Contains(request.Carry, "acme/app#1") {
						t.Fatal("recovered receipt remained in revisit")
					}
				}
				h := runTeamHealth(f, loop)
				assertTeamGap(t, h, teamDeliveryGap, flow.TeamNoticeID("acme/app#2|example|ready|"), "temporary")
				if f.recordCalls != 2 {
					t.Fatalf("recovered delivery reissued or retry recorded: %d", f.recordCalls)
				}
				f.round(loop, nil)
			})
		}
	}
}

func TestTeamNotifyGapNewHeadAndStage(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, pathMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/path%t", version, pathMode), func(t *testing.T) {
				var f *teamNotifyFixture
				var pr *github.PullRequest
				if pathMode {
					p := newPathFixture(t, 5)
					pr = p.add("acme/app", 1, github.ChecksNone)
					p.report("")
					f = p.teamNotifyFixture
				} else {
					f = newTeamNotifyFixture(t, 5)
					pr = f.add("acme/app", 1, false, github.ChecksNone)
				}
				deliveryOutcomes(f, version, map[string]map[string]any{"acme/app#1": outcome("gap", "temporary")})
				f.destinations = nil
				loop := f.loop()
				f.round(loop, nil, "acme/app#1")
				deliveryOutcomes(f, version, nil)
				f.now = f.now.Add(teamGapTTL - time.Nanosecond)
				f.round(loop, nil)
				pr.HeadSHA = testTeamNextHead
				f.round(loop, nil, "acme/app#1")
			})
		}
	}
	t.Run("different stage", func(t *testing.T) {
		f := newTeamNotifyFixture(t, 5)
		pr := f.add("acme/app", 1, false, github.ChecksNone)
		f.cfg.TeamNotify.Stages = []string{"ready", "checks_green"}
		deliveryOutcomes(f, 1, map[string]map[string]any{"acme/app#1": outcome("gap", "ready unavailable")})
		f.destinations = nil
		loop := f.loop()
		f.round(loop, nil, "acme/app#1")
		deliveryOutcomes(f, 1, nil)
		pr.HeadChecks = github.ChecksSuccess
		notice := f.round(loop, nil, "acme/app#1")[0]
		if notice.Stage != "checks_green" {
			t.Fatal(notice)
		}
	})
}

func TestTeamOutcomeCarryCap(t *testing.T) {
	state := newTeamOutcomes()
	now := time.Now()
	for i := 0; i < 205; i++ {
		state.retry(now, teamDeliveryGap, fmt.Sprint(i), fmt.Sprintf("acme/app#%d", i+1), testTeamHead, "later")
	}
	carry := boundedTeamCarry(mergeTeamCarry(state.deliveryCarry(), []string{"acme/app#1"}))
	if len(carry) != 100 || len(state.deliveryCarry()) != 205 || !slices.IsSortedFunc(carry, compareTeamPRs) {
		t.Fatal("carry cap lost retained state")
	}
	state.prune(now.Add(teamGapTTL))
	if len(state.deliveryCarry()) != 0 {
		t.Fatal("carry retention")
	}
}

func TestTeamNotifyRepoRetryDrainOutsideFreshPage(t *testing.T) {
	f := newTeamNotifyFixture(t, 1)
	f.configureRoute()
	f.cfg.Teams = nil
	f.flowConfig.Limits.Review = 210
	f.restart()
	for i := 1; i <= 3; i++ {
		f.add("acme/a", i, false, github.ChecksNone)
	}
	for i := 0; i < 199; i++ {
		f.add(fmt.Sprintf("acme/m%03d", i), 1, false, github.ChecksNone)
	}
	f.add("acme/z", 1, false, github.ChecksNone)
	f.routeReport("ok", routeOutcome("repo", "acme/a", "retry", "temporary"))
	loop := f.loop()
	f.round(loop, nil)
	if len(f.requests) != 0 {
		t.Fatal("all retry page used fallback")
	}
	// Resolve a repo no longer in the fresh page. Its three PRs must drain with
	// their own cursor, without consuming the z page or forgetting the retry.
	f.routeReport("ok", f.routeEntry("acme/a", time.Time{}), f.routeEntry("acme/z", time.Time{}))
	for i := 1; i <= 3; i++ {
		f.round(loop, nil, fmt.Sprintf("acme/a#%d", i))
		if f.repoRequests[len(f.repoRequests)-1].After != "acme/m198" {
			t.Fatal("fresh page failed to advance on retry or advanced during drain")
		}
		f.checkRouteAttempt("acme/a", "acme/z")
	}
	f.routeReport("ok", f.routeEntry("acme/z", time.Time{}))
	f.round(loop, nil, "acme/z#1")
	if f.requests[len(f.requests)-1].After == nil || f.requests[len(f.requests)-1].After.Repo != "acme/m198" {
		t.Fatal("retry moved fresh cursor")
	}
}

func TestTeamNotifyRepoMixedRouteRetry(t *testing.T) {
	f := newTeamNotifyFixture(t, 5)
	f.configureRoute()
	f.cfg.Teams = nil
	f.add("acme/app", 1, false, github.ChecksNone)
	f.add("acme/other", 1, false, github.ChecksNone)
	f.routeReport("ok", routeOutcome("repo", "acme/app", "retry", "later"), f.routeEntry("acme/other", time.Time{}))
	loop := f.loop()
	f.round(loop, nil, "acme/other#1")
	f.routeReport("ok", f.routeEntry("acme/app", time.Time{}))
	f.round(loop, nil, "acme/app#1")
	if f.recordCalls != 2 {
		t.Fatal("successful repo was reissued")
	}
}

func TestTeamNotifyDeferredDeliveryRetry(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f := newTeamNotifyFixture(t, 1)
			f.configureRoute()
			f.cfg.Teams = nil
			f.add("acme/app", 1, false, github.ChecksNone)
			f.add("acme/other", 1, false, github.ChecksNone)
			f.add("acme/other", 2, false, github.ChecksNone)
			deliveryOutcomes(f, version, map[string]map[string]any{"acme/app#1": outcome("retry", "last delivery reason")})
			f.routeReport("ok", f.routeEntry("acme/app", time.Time{}), f.routeEntry("acme/other", time.Time{}))
			loop := f.loop()
			f.round(loop, nil, "acme/app#1")
			f.routeReport("ok", f.routeEntry("acme/other", time.Time{}))
			f.round(loop, nil, "acme/other#1")
			if request := f.requests[len(f.requests)-1]; request.After == nil || request.After.Repo != "acme/app" || request.After.Number != 1 || len(request.Carry) != 0 {
				t.Fatalf("lost behind-cursor setup: %+v", request)
			}
			f.routeReport("ok")
			f.round(loop, nil) // An all-excluded round must preserve the retry and count.
			f.routeReport("ok", f.routeEntry("acme/app", time.Time{}))
			for range maxTeamCarryRounds - 1 {
				f.round(loop, nil, "acme/app#1")
				if request := f.requests[len(f.requests)-1]; !slices.Equal(request.Carry, []string{"acme/app#1"}) || len(request.Carry) > 100 {
					t.Fatalf("lost deferred carry: %+v", request)
				}
			}
			h := runTeamHealth(f, loop)
			id := flow.TeamNoticeID("acme/app#1")
			if version == 2 {
				id = flow.TeamNoticeID("acme/app#1|routed|ready|")
			}
			assertTeamGap(t, h, teamDeliveryGap, id, "last delivery reason")
			if f.recordCalls != 1 {
				t.Fatal("excluded rounds spent retry attempts or wrote receipts")
			}
		})
	}
}

func TestTeamNotifyRouteGapNewHead(t *testing.T) {
	f := newPathFixture(t, 5)
	pr := f.add("acme/app", 1, github.ChecksNone)
	f.report("", routeOutcome("pr", "acme/app#1", "gap", "missing owner"))
	loop := f.loop()
	f.round(loop, nil)
	f.report("")
	f.now = f.now.Add(teamGapTTL - time.Nanosecond)
	f.round(loop, nil)
	if len(f.files) != 1 {
		t.Fatal("active PR gap performed files read")
	}
	pr.HeadSHA = testTeamNextHead
	f.round(loop, nil, "acme/app#1|example|ready")
}

func TestTeamNotifyPathMixedRouteRetry(t *testing.T) {
	f := newPathFixture(t, 2)
	for i := 1; i <= 3; i++ {
		f.add("acme/app", i, github.ChecksNone)
	}
	f.report("", routeOutcome("pr", "acme/app#1", "retry", "later"))
	loop := f.loop()
	f.round(loop, nil, "acme/app#2|example|ready")
	f.report("")
	attempt := f.round(loop, nil, "acme/app#1|example|ready", "acme/app#3|example|ready")
	if len(attempt.PRs) != 2 || attempt.PRs[0].PR != "acme/app#1" || attempt.PRs[1].PR != "acme/app#3" {
		t.Fatalf("retried successful entry or lost carry: %+v", attempt)
	}
}

func TestTeamNotifyMergedDeferredCarryCap(t *testing.T) {
	f := newTeamNotifyFixture(t, 100)
	f.configureRoute()
	f.cfg.Teams = nil
	f.flowConfig.Limits.Review = 210
	f.restart()
	var first, second []string
	entries := map[string]map[string]any{}
	for i := 1; i <= 100; i++ {
		for _, repo := range []string{"acme/app", "acme/other"} {
			f.add(repo, i, false, github.ChecksNone)
			key := fmt.Sprintf("%s#%d", repo, i)
			entries[key] = outcome("retry", "temporary")
			if repo == "acme/app" {
				first = append(first, key)
			} else {
				second = append(second, key)
			}
		}
	}
	f.add("acme/z", 1, false, github.ChecksNone)
	deliveryOutcomes(f, 2, entries)
	f.routeReport("ok", f.routeEntry("acme/app", time.Time{}), f.routeEntry("acme/other", time.Time{}), f.routeEntry("acme/z", time.Time{}))
	loop := f.loop()
	f.round(loop, nil, first...)
	f.routeReport("ok", f.routeEntry("acme/other", time.Time{}), f.routeEntry("acme/z", time.Time{}))
	f.round(loop, nil, second...)
	// The merged set now contains 200 deferred keys. Both query endpoints must
	// stay bounded, without dropping the retry counters outside the request.
	for range maxTeamCarryRounds - 1 {
		f.round(loop, nil, second...)
		request := f.requests[len(f.requests)-1]
		if request.After == nil || request.After.Repo != "acme/other" || request.After.Number != 100 || !slices.Equal(request.Carry, second) {
			t.Fatalf("routed retries behind cursor starved: %+v", request)
		}
	}
	h := runTeamHealth(f, loop)
	if gaps := h.Snapshot().Loops[0].Gaps; len(gaps) != 100 || !strings.Contains(gaps[0].Reason, "temporary") {
		t.Fatalf("lost deferred counters: %d gaps", len(gaps))
	}
	for _, request := range f.repoRequests {
		if len(request.Carry) > 100 {
			t.Fatal("oversized repos carry")
		}
	}
	for _, request := range f.requests {
		if len(request.Carry) > 100 {
			t.Fatal("oversized candidates carry")
		}
	}
	f.routeReport("ok", f.routeEntry("acme/app", time.Time{}))
	f.round(loop, nil, first...) // Still eligible after the other 100 retries drain.
}

func TestTeamOutcomeLiveReadExpiry(t *testing.T) {
	now := time.Now().UTC()
	candidate := flow.TeamCandidate{PR: "acme/app#1", Repo: "acme/app", Number: 1}
	for _, kind := range []string{teamPRGap, teamDeliveryGap} {
		state := newTeamOutcomes()
		state.gap(now, kind, "entry", candidate.PR, testTeamHead, "reason")
		for _, pr := range []*github.PullRequest{
			nil,
			{Snapshot: github.Snapshot{Repo: "acme/app", Number: 1, State: github.PROpen}},
			{Snapshot: github.Snapshot{Repo: "acme/other", Number: 1, State: github.PROpen, HeadSHA: testTeamNextHead}},
			{Snapshot: github.Snapshot{Repo: "acme/app", Number: 2, State: github.PROpen, HeadSHA: testTeamNextHead}},
			{Snapshot: github.Snapshot{Repo: "acme/app", Number: 1, State: github.PROpen, HeadSHA: testTeamHead, BaseSHA: testTeamNextHead}},
			{Snapshot: github.Snapshot{Repo: "acme/app", Number: 1, HeadSHA: testTeamNextHead}},
		} {
			state.live(candidate, pr)
			if !state.blocked(kind, "entry") {
				t.Fatal("invalid read or base change cleared gap")
			}
		}
		state.live(candidate, &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 1, State: github.PROpen, HeadSHA: testTeamNextHead}})
		if state.blocked(kind, "entry") {
			t.Fatal("valid live head did not clear gap")
		}
	}
}

func TestTeamNotifyPathDeliveryGapSkipsRouting(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f := newPathFixture(t, 5)
			f.add("acme/app", 1, github.ChecksNone)
			f.report("")
			deliveryOutcomes(f.teamNotifyFixture, version, map[string]map[string]any{"acme/app#1": outcome("gap", "unavailable")})
			loop := f.loop()
			f.round(loop, nil, "acme/app#1|example|ready")
			f.routeReport("fail")
			f.round(loop, nil) // The active notice gap needs only the live head read.
			if len(f.files) != 1 || len(f.source.reads) != 3 {
				t.Fatalf("gap rerouted: files=%v reads=%v", f.files, f.source.reads)
			}
			f.report("")
			deliveryOutcomes(f.teamNotifyFixture, version, nil)
			f.now = f.now.Add(teamGapTTL)
			f.round(loop, nil, "acme/app#1|example|ready")
		})
	}
}

func TestTeamNotifyPathsDurableAndTemporaryOutcomes(t *testing.T) {
	f := newPathFixture(t, 5)
	for number := 1; number <= 4; number++ {
		f.add("acme/app", number, github.ChecksNone)
	}
	f.report("",
		routeOutcome("pr", "acme/app#1", "unroutable", "No owning team"),
		routeOutcome("pr", "acme/app#2", "gap", "Ownership needs review"),
		routeOutcome("pr", "acme/app#3", "retry", "Lookup unavailable"),
		pathEntry("acme/app#4", pathTeam("example")))
	f.destinations = nil
	loop := f.loop()
	health := runTeamHealth(f.teamNotifyFixture, loop)
	status := health.Snapshot().Loops[0]
	if status.Unroutable == nil || status.Unroutable.Count != 1 || status.Unroutable.PRs[0].PR != "acme/app#1" || status.Unroutable.PRs[0].Reason != "No owning team" || !strings.Contains(status.Summary, "1 unroutable") {
		t.Fatalf("durable preview missing: %+v", status)
	}
	assertTeamGap(t, health, teamPRGap, "acme/app#2", "Ownership needs review")
	markers := f.markers()
	if len(markers) != 2 || markers[0].PR != "acme/app#1" || markers[0].Unroutable == nil || len(markers[0].Teams) != 0 || markers[1].PR != "acme/app#4" || markers[1].Unroutable != nil {
		t.Fatalf("temporary outcomes persisted or durable outcome lost: %+v", markers)
	}
	for number := 1; number <= 4; number++ {
		if got := !f.registered(fmt.Sprintf("acme/app#%d", number)).NoticedAt.IsZero(); got != (number == 4) {
			t.Fatalf("unexpected receipt for PR %d", number)
		}
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "route-attempt"))
	var attempt teamRouteAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil || len(attempt.PRs) != 4 {
		t.Fatalf("route input: %s, %v", data, err)
	}
	for _, pr := range attempt.PRs {
		if pr.BaseRef != "main" || pr.Workstream != "default" || pr.Item == "" || pr.Ref == "" || pr.Owner == "" || pr.SourceOwner == "" {
			t.Fatalf("missing upstream metadata: %+v", pr)
		}
	}
	// Resolving the retry tells only that PR; the gap and durable marker survive.
	f.report("")
	f.round(loop, nil, "acme/app#3|example|ready")
	if len(f.markers()) != 3 {
		t.Fatal("retry did not resolve independently")
	}
}

func TestTeamNotifyPathsMixedOutcomeKindsFailClosed(t *testing.T) {
	for _, kind := range []string{"gap", "retry"} {
		t.Run(kind, func(t *testing.T) {
			f := newPathFixture(t, 5)
			for number := 1; number <= 3; number++ {
				f.add("acme/app", number, github.ChecksNone)
			}
			f.report("", routeOutcome("pr", "acme/app#1", "gap", "Temporary gap"),
				`{"pr":"acme/app#2","unroutable":{"reason":"No owning team"},"`+kind+`":{"reason":"Unavailable"}}`,
				pathEntry("acme/app#3", pathTeam("example")))
			f.destinations = nil
			loop := f.loop()
			f.round(loop, teamRouteErrors.report)
			if len(f.markers()) != 0 || f.recordCalls != 0 {
				t.Fatal("invalid report applied partial outcomes")
			}
			f.report("")
			health := runTeamHealth(f.teamNotifyFixture, loop)
			if len(health.Snapshot().Loops[0].Gaps) != 0 || len(f.markers()) != 3 {
				t.Fatal("invalid report retained a gap or advanced discovery")
			}
			for number := 1; number <= 3; number++ {
				if f.registered(fmt.Sprintf("acme/app#%d", number)).NoticedAt.IsZero() {
					t.Fatalf("invalid report suppressed PR %d", number)
				}
			}
		})
	}
}

func TestTeamNotifyPathsOutcomeRequiresConfirmedBaseRef(t *testing.T) {
	f := newPathFixture(t, 5)
	pr := f.add("acme/app", 1, github.ChecksNone)
	f.add("acme/app", 2, github.ChecksNone)
	f.onRead = func(key string) error {
		if key == "acme/app#1" {
			confirmed := *pr
			confirmed.BaseRef = "other"
			f.source.prs[key] = &confirmed
		}
		return nil
	}
	f.report("", routeOutcome("pr", "acme/app#1", "gap", "Needs review"),
		routeOutcome("pr", "acme/app#2", "unroutable", "No owning team"))
	f.destinations = nil
	loop := f.loop()
	lookup := f.round(loop, teamRouteErrors.report)
	if len(lookup.PRs) != 1 || lookup.PRs[0].PR != "acme/app#2" || len(f.markers()) != 0 || f.recordCalls != 0 {
		t.Fatalf("unconfirmed PR outcome applied: %+v", lookup)
	}
	f.onRead = nil
	f.report("")
	health := runTeamHealth(f.teamNotifyFixture, loop)
	status := health.Snapshot().Loops[0]
	if len(status.Gaps) != 0 || status.Unroutable != nil || len(f.markers()) != 2 {
		t.Fatalf("invalid report mutated outcomes or cursor: %+v", status)
	}
}

// The live head is internal context, not a dependency on adapter payload fields.
func TestTeamDeliveryGapHeadIndependentOfWireMetadata(t *testing.T) {
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	candidate := flow.TeamCandidate{PR: "acme/app#1", Repo: "acme/app", Number: 1}
	pr := &github.PullRequest{Snapshot: github.Snapshot{Repo: candidate.Repo, Number: candidate.Number, State: github.PROpen, HeadSHA: testTeamHead}}
	for _, version := range []int{1, 2} {
		for _, kind := range []string{"gap", "retry"} {
			for _, expiry := range []string{"head", "ttl"} {
				t.Run(fmt.Sprintf("v%d/%s/%s", version, kind, expiry), func(t *testing.T) {
					notice := teamNoticeMetadata(candidate, pr, instance.Team{Name: "example"}, now)
					notice.ID = flow.TeamNoticeID(candidate.PR)
					notice.HeadSHA = "" // Legacy gap tracking must work with no wire head.
					batch := teamNoticeBatch{Notices: []teamNoticeInput{notice}}
					data, err := json.Marshal(batch)
					if err != nil || strings.Contains(string(data), testTeamHead) {
						t.Fatal("internal head leaked into the command payload")
					}
					report, ok := parseTeamDeliveryReport([]byte(`{"delivered":[`+routeOutcome("id", notice.ID, kind, "later")+`]}`), map[string]bool{notice.ID: true}, version)
					if !ok {
						t.Fatal("invalid fixture report")
					}
					state := newTeamOutcomes()
					attempts := 1
					if kind == "retry" {
						attempts += maxTeamCarryRounds
					}
					for range attempts {
						state.delivery(report, batch, now)
					}
					key := teamGapKey{teamDeliveryGap, notice.ID}
					if state.gaps[key].Head != testTeamHead {
						t.Fatal("gap lost its live head")
					}
					state.prune(now.Add(teamGapTTL - time.Nanosecond))
					if !state.blocked(teamDeliveryGap, notice.ID) {
						t.Fatal("gap expired early")
					}
					if expiry == "head" {
						next := *pr
						next.HeadSHA = testTeamNextHead
						state.live(candidate, &next)
					} else {
						state.prune(now.Add(teamGapTTL))
					}
					if state.blocked(teamDeliveryGap, notice.ID) {
						t.Fatal("notice remained suppressed")
					}
				})
			}
		}
	}
}
