package flow_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestBranchUpdateOrdinalsAndSupersededOutcomes(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("laptop").SliceID
	h.toReview(id)
	head := h.slice(id).PR.HeadSHA
	_, err := h.eng.BranchUpdateRequested(ctx(), "github", "premature", id, head, "B1", 1)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
	_, err = h.eng.BranchUpdateRequested(ctx(), "github", "skip", id, head, "B1", 2)
	wantCode(t, err, flow.CodeConflict)
	for index, base := range []string{"B1", "B2", "B1"} {
		seq := index + 1
		h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "", id, head, base, seq))
		if attempt := h.slice(id).BranchUpdate; attempt.Seq != seq || attempt.BaseSHA != base {
			t.Fatal(attempt)
		}
		for _, duplicateBase := range []string{base, ""} {
			_, err := h.eng.BranchUpdateRequested(ctx(), "github", "", id, head, duplicateBase, seq+1)
			wantCode(t, err, flow.CodeConflict)
		}
	}
	before := h.slice(id)
	for _, outcome := range []flow.ReworkOutcome{
		{BaseSHA: "B1", Attempt: 1},
		{BaseSHA: "B1", Attempt: 1, Permission: true},
		{BaseSHA: "B1", Attempt: 1, TimedOut: true},
	} {
		_, err := h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeBranchUpdateFailed, "stale", outcome)
		wantCode(t, err, flow.CodeConflict)
	}
	after := h.slice(id)
	if *before.BranchUpdate != *after.BranchUpdate || after.Status != flow.SliceApproved || after.BranchUpdates != 3 {
		t.Fatal(after)
	}
}

func TestBranchUpdateRefusalKeepsEarlierSliceViewUnchanged(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	head := h.slice(id).PR.HeadSHA
	const base, detail = "B1", "GitHub refused the branch update"
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "", id, head, base, 1))
	outcome := flow.ReworkOutcome{BaseSHA: base, Attempt: 1, Permission: true}
	h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeBranchUpdateFailed, detail, outcome))
	if claimed := h.claimAndApprove(); claimed != id {
		t.Fatalf("claimed %s, want %s", claimed, id)
	}
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "", id, head, base, 2))

	var before flow.Slice
	var priorAttempt *flow.HeadAttempt
	h.eng.View(func(state *flow.State) {
		before = state.SliceView(id)
		stored := state.Slices[id]
		priorAttempt = stored.BranchUpdate
		if before.BranchUpdate == priorAttempt || !slices.Equal(before.PermissionReworkBases, []string{base}) ||
			&before.PermissionReworkBases[0] == &stored.PermissionReworkBases[0] {
			t.Fatal("slice view shares branch update state with the tracker or is missing the reworked base")
		}
	})

	outcome.Attempt = 2
	wantEventTypes(t, h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeBranchUpdateFailed, detail, outcome)), flow.EvBranchUpdateRefused)
	if before.BranchUpdate.Refused || before.BranchUpdate.Detail != "" || priorAttempt.Refused || priorAttempt.Detail != "" {
		t.Fatal("recording a refusal mutated an earlier branch update attempt")
	}
	if after := h.slice(id); after.Status != flow.SliceApproved || !after.BranchUpdate.Refused || after.BranchUpdate.Detail != detail {
		t.Fatalf("current slice does not reflect the refusal: %+v", after.BranchUpdate)
	}
}

func TestSliceViewDetachesPRState(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("laptop").SliceID
	view := func() (out flow.Slice) {
		h.eng.View(func(state *flow.State) { out = state.SliceView(id) })
		return out
	}
	if got := view(); got.PR != nil {
		t.Fatalf("unsubmitted slice has a PR: %+v", got.PR)
	}
	h.ok(h.eng.Submit(ctx(), "runner", "", h.slice(id).RunID, "metronome/"+id))
	h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10, "head"))
	before := view()
	want := *before.PR

	h.ok(h.eng.ChecksCompletedWith(ctx(), "github", "", id, "head", true, true))
	if !reflect.DeepEqual(*before.PR, want) {
		t.Fatalf("checks mutated the earlier PR snapshot: got %+v, want %+v", *before.PR, want)
	}
	after := view()
	if !after.PR.ChecksGreen || !after.PR.ChecksRecorded || after.PR.ReadySince.IsZero() {
		t.Fatalf("fresh view is missing checks: %+v", after.PR)
	}
	h.eng.View(func(state *flow.State) {
		if before.PR == state.Slices[id].PR || after.PR == state.Slices[id].PR || before.PR == after.PR {
			t.Fatal("PR snapshots share mutable tracker state")
		}
	})
	want = *after.PR
	after.PR.HeadSHA = "changed-by-reader"
	after.PR.ChecksGreen = false
	if got := view(); !reflect.DeepEqual(*got.PR, want) {
		t.Fatalf("mutating a view changed the tracker: got %+v, want %+v", *got.PR, want)
	}
}

func TestLegacyBranchUpdateAndReworkReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	head := h.slice(id).PR.HeadSHA
	appendHistoricalSettings(t, h, flow.EvBranchUpdateRequested, map[string]string{"slice_id": id, "head_sha": head})
	appendHistoricalSettings(t, h, flow.EvPRReworkRequested, map[string]string{"slice_id": id, "head_sha": head, "reason": flow.ResumeBranchUpdateFailed})
	h.reload().View(func(state *flow.State) {
		sl := state.SliceView(id)
		if sl.Status != flow.SliceQueued || sl.ReworkReason != flow.ResumeBranchUpdateFailed || sl.BranchUpdates != 0 ||
			sl.BranchUpdate == nil || sl.BranchUpdate.HeadSHA != head || sl.BranchUpdate.BaseSHA != "" || sl.BranchUpdate.Seq != 0 || len(sl.PermissionReworkBases) != 0 {
			t.Fatal(sl)
		}
	})
}

func TestBranchUpdateMatchesObservedBase(t *testing.T) {
	for _, test := range []struct {
		name    string
		attempt *flow.HeadAttempt
		matches []string
	}{
		{"no attempt", nil, nil},
		{"different head", &flow.HeadAttempt{HeadSHA: "other"}, nil},
		{"known base", &flow.HeadAttempt{HeadSHA: "head", BaseSHA: "B1"}, []string{"", "B1"}},
		{"in flight", &flow.HeadAttempt{HeadSHA: "head"}, []string{"", "B1", "B2"}},
		{"refused", &flow.HeadAttempt{HeadSHA: "head", Refused: true}, []string{""}},
		{"resolved", &flow.HeadAttempt{HeadSHA: "head", Resolved: true}, []string{""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, base := range []string{"", "B1", "B2"} {
				if got, want := test.attempt.MatchesUpdate("head", base), slices.Contains(test.matches, base); got != want {
					t.Fatalf("MatchesUpdate at %q = %t, want %t", base, got, want)
				}
			}
		})
	}
}

func TestEmptyBaseBranchUpdateResolution(t *testing.T) {
	for _, test := range []struct {
		name    string
		outcome flow.ReworkOutcome
	}{
		{"timeout", flow.ReworkOutcome{Attempt: 1, TimedOut: true}},
		{"confirmed 422", flow.ReworkOutcome{Attempt: 1}},
		{"legacy", flow.ReworkOutcome{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			head := h.slice(id).PR.HeadSHA
			h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head, "", test.outcome.Attempt))
			next := test.outcome.Attempt + 1
			_, err := h.eng.BranchUpdateRequested(ctx(), "github", "premature", id, head, "B1", next)
			wantCode(t, err, flow.CodeConflict)
			before := h.slice(id).BranchUpdate
			var prior *flow.HeadAttempt
			h.eng.View(func(state *flow.State) { prior = state.Slices[id].BranchUpdate })
			rework := func(request string) (flow.Result, error) {
				return h.eng.PRRework(ctx(), "github", request, id, head, flow.ResumeBranchUpdateFailed, test.name, test.outcome)
			}
			original := h.ok(rework("outcome"))
			want := *before
			want.Resolved = true
			if prior.Resolved || before.Resolved || *h.slice(id).BranchUpdate != want {
				t.Fatal("expected copy-on-write resolution")
			}
			h.eng = h.reload()
			if after := h.slice(id); after.Status != flow.SliceQueued || *after.BranchUpdate != want || after.BranchUpdates != test.outcome.Attempt {
				t.Fatal(after)
			}
			if claimed := h.claimAndApprove(); claimed != id {
				t.Fatalf("claimed %s, want %s", claimed, id)
			}
			if duplicate := h.ok(rework("outcome")); !duplicate.Duplicate || !reflect.DeepEqual(duplicate.Events, original.Events) {
				t.Fatal(duplicate)
			}
			_, err = rework("different-outcome")
			wantCode(t, err, flow.CodeConflict)
			_, err = h.eng.BranchUpdateRequested(ctx(), "github", "no-base", id, head, "", next)
			wantCode(t, err, flow.CodeConflict)
			h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "known-base", id, head, "B1", next))
			_, err = h.eng.BranchUpdateRequested(ctx(), "github", "repeat", id, head, "B1", next+1)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestBranchUpdateResolutionReplayBinding(t *testing.T) {
	for _, test := range []struct {
		name, reason, head, base string
		seq                      int
		resolved                 bool
	}{
		{"legacy", flow.ResumeBranchUpdateFailed, "same", "", 0, true},
		{"reason", flow.ResumeConflictsWithBase, "same", "", 0, false},
		{"head", flow.ResumeBranchUpdateFailed, "other", "", 0, false},
		{"base", flow.ResumeBranchUpdateFailed, "same", "B1", 0, false},
		{"ordinal", flow.ResumeBranchUpdateFailed, "same", "", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claimAndApprove()
			appendHistoricalSettings(t, h, flow.EvBranchUpdateRequested, map[string]string{"slice_id": id, "head_sha": "same"})
			appendHistoricalSettings(t, h, flow.EvPRReworkRequested, map[string]any{
				"slice_id": id, "head_sha": test.head, "base_sha": test.base, "reason": test.reason, "attempt": test.seq,
			})
			h.eng = h.reload()
			if attempt := h.slice(id).BranchUpdate; attempt == nil || attempt.Resolved != test.resolved {
				t.Fatalf("attempt = %+v; resolved should be %t", attempt, test.resolved)
			}
		})
	}
}

func TestEmptyBasePermissionRefusalAllowsKnownBase(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	head := h.slice(id).PR.HeadSHA
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head, "", 1))
	outcome := flow.ReworkOutcome{Attempt: 1, Permission: true}
	wantEventTypes(t, h.ok(h.eng.PRRework(ctx(), "github", "refused", id, head, flow.ResumeBranchUpdateFailed, "permission", outcome)), flow.EvBranchUpdateRefused)
	if sl := h.slice(id); sl.Status != flow.SliceApproved || !sl.BranchUpdate.Refused || sl.BranchUpdate.Resolved || len(sl.PermissionReworkBases) != 0 {
		t.Fatal(sl)
	}
	_, err := h.eng.BranchUpdateRequested(ctx(), "github", "no-base", id, head, "", 2)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "known-base", id, head, "B1", 2))
}

func queueApprovalRework(h *harness, id, request string) string {
	h.t.Helper()
	head := h.slice(id).PR.HeadSHA
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	result := h.ok(h.eng.PRRework(ctx(), "github", request, id, head, flow.ResumeChecksFailedAfterApproval, "", flow.ReworkOutcome{}))
	for _, event := range result.Events {
		if event.Type == flow.EvPRReworkRequested {
			return event.ID
		}
	}
	h.t.Fatal("missing rework event")
	return ""
}

func TestChecksRecoveredAfterApprovalRestoresTheApproval(t *testing.T) {
	for _, scenario := range []string{"queued", "dropped", "expired", "parked", "release free", "release full"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Limits.Release = 1 })
			h.backlog(2)
			tier := 1
			if strings.HasPrefix(scenario, "release") {
				tier = 2
			}
			h.approvedItemAt("I1", 1, tier)
			id := h.claimAndApprove()
			head := h.slice(id).PR.HeadSHA
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
			h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.now))
			eventID := queueApprovalRework(h, id, "after-approval")
			switch scenario {
			case "dropped", "expired", "parked":
				claim := h.claim("fixer")
				if scenario == "expired" {
					h.clock.advance(h.cfg.Lease)
					h.ok(h.eng.Tick(ctx()))
				} else {
					h.ok(h.eng.ReleaseRun(ctx(), "fixer", "", claim.RunID))
				}
				if sl := h.slice(id); sl.Status != flow.SliceStalled {
					t.Fatal(sl)
				}
				if scenario == "parked" {
					h.clock.advance(h.cfg.StallTimeout)
					h.ok(h.eng.Tick(ctx()))
					if sl := h.slice(id); sl.Status != flow.SliceQueued || !sl.Front {
						t.Fatal(sl)
					}
				}
			case "release full":
				h.approvedItemAt("I2", 1, 2)
				h.ok(h.eng.Claim(ctx(), "runner", "", "runner", "", "I2.1"))
				h.toReview("I2.1")
				h.ok(h.eng.PRApproved(ctx(), "github", "", "I2.1", "sha-I2.1", "rev"))
			}
			before := h.slice(id)
			h.eng = h.reload()
			if sl := h.slice(id); !reflect.DeepEqual(before, sl) || sl.ReworkEvent != eventID || sl.PR.ApprovedBy != "" {
				t.Fatalf("replayed rework = %+v, PR = %+v", sl, sl.PR)
			}
			restore := func() flow.Result {
				return h.ok(h.eng.ReworkFixedWith(ctx(), "github", "restore", id, "acme/app", 10, head, "", eventID))
			}
			result := restore()
			want := []string{flow.EvChecksCompleted, flow.EvReworkFixed, flow.EvPRApproved}
			if scenario == "release free" {
				want = append(want, flow.EvReleaseSlotTaken)
			} else if scenario == "release full" {
				want = append(want, flow.EvItemAwaitsRelease)
			}
			var got []string
			for _, event := range result.Events {
				got = append(got, event.Type)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			after := h.slice(id)
			if after.Status != flow.SliceApproved || after.PR.HeadSHA != head || after.PR.ApprovedSHA != head || after.PR.ApprovedBy != "rev" || !after.PR.ChecksGreen || after.Rework || after.Front || after.ReworkReason != "" || after.Resume != "" || after.FailedHead != "" || after.ReworkEvent != "" || !reflect.DeepEqual(before.ChecksRerun, after.ChecksRerun) || after.LastRunID != before.LastRunID {
				t.Fatalf("restored slice = %+v, PR = %+v", after, after.PR)
			}
			count := len(h.eng.EventsAfter(0, 0))
			if !restore().Duplicate || len(h.eng.EventsAfter(0, 0)) != count {
				t.Fatal("restore request was not idempotent")
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(after, h.slice(id)) {
				t.Fatal("restored slice did not replay")
			}
		})
	}
}

func TestChecksRecoveredAfterApprovalRefusesStaleOrIneligibleRework(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		wrongHead    bool
	}{
		{name: "running"},
		{name: "flagged"},
		{name: "repo"},
		{name: "number"},
		{name: "wrong head", wrongHead: true},
		{name: "stale head"},
		{name: "pusher"},
		{name: "stale event"},
		{name: "changes requested", reason: flow.ResumeChangesRequested},
		{name: "changes requested with wrong head", reason: flow.ResumeChangesRequested, wrongHead: true},
		{name: "conflict", reason: flow.ResumeConflictsWithBase},
		{name: "conflict with wrong head", reason: flow.ResumeConflictsWithBase, wrongHead: true},
		{name: "never approved", reason: flow.ResumeChecksFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			id := h.claim("runner").SliceID
			h.toReview(id)
			repo, number, head, by := "acme/app", 10, h.slice(id).PR.HeadSHA, ""
			eventID := "after-approval/1"
			switch test.reason {
			case flow.ResumeChangesRequested:
				h.ok(h.eng.PRChangesRequested(ctx(), "github", "", id, "rev"))
			case flow.ResumeConflictsWithBase:
				h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
			case flow.ResumeChecksFailed:
				h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
			default:
				h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
				eventID = queueApprovalRework(h, id, "after-approval")
			}
			switch test.name {
			case "running", "flagged":
				claim := h.claim("fixer")
				if test.name == "flagged" {
					h.ok(h.eng.FlagRun(ctx(), "fixer", "", claim.RunID, flow.AskAnswer, "Which fix?", ""))
				}
			case "repo":
				repo = "acme/other"
			case "number":
				number++
			case "stale head":
				h.newHead(id, "other")
			case "pusher":
				by = "sam"
			case "stale event":
				eventID += "-old"
			}
			if test.wrongHead {
				head = "other"
			}
			recordedHead := h.slice(id).PR.HeadSHA
			before := len(h.eng.EventsAfter(0, 0))
			_, err := h.eng.ReworkFixedWith(ctx(), "github", "restore", id, repo, number, head, by, eventID)
			wantCode(t, err, flow.CodeConflict)
			if len(h.eng.EventsAfter(0, 0)) != before {
				t.Fatal("refused restore appended events")
			}
			if got := h.slice(id).PR.HeadSHA; got != recordedHead {
				t.Fatalf("recorded head changed from %s to %s", recordedHead, got)
			}
		})
	}
}

func TestUnboundChecksFailedRerunStillReturnsToReview(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItemAt("I1", 1, 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	head := h.slice(id).PR.HeadSHA
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	result := h.ok(h.eng.ReworkFixedWith(ctx(), "github", "recover", id, "acme/app", 10, head, "", ""))
	if sl := h.slice(id); sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" || sl.PR.ApprovedBy != "" || len(result.Events) != 2 {
		t.Fatal(sl, result)
	}
}

func TestKeptApprovalClearsWhenRecordedPRChanges(t *testing.T) {
	for _, test := range []struct {
		name, repo, head string
		number           int
	}{
		{"repo", "acme/other", "sha-I1.1", 10},
		{"number", "acme/app", "sha-I1.1", 11},
		{"head", "acme/app", "other", 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			id := h.claimAndApprove()
			eventID := queueApprovalRework(h, id, "after-approval")
			h.ok(h.eng.PROpened(ctx(), "github", "", id, test.repo, test.number, test.head))
			h.eng = h.reload()
			if sl := h.slice(id); sl.ReworkEvent != "" || sl.PR.ApprovedBy != "" {
				t.Fatal(sl)
			}
			_, err := h.eng.ReworkFixedWith(ctx(), "github", "restore", id, test.repo, test.number, test.head, "", eventID)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestChecksRecoveredAfterApprovalRequiresBothRecordedHeads(t *testing.T) {
	for _, mismatch := range []string{flow.EvPRReworkRequested, flow.EvPRApproved} {
		t.Run(mismatch, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItemAt("I1", 1, 1)
			id := h.claimAndApprove()
			eventID := queueApprovalRework(h, id, "after-approval")
			head := h.slice(id).PR.HeadSHA
			events := h.eng.EventsAfter(0, 0)
			for index, event := range events {
				if event.Type == mismatch {
					events[index].Data = []byte(strings.Replace(string(event.Data), `"head_sha":"`+head+`"`, `"head_sha":"other"`, 1))
				}
			}
			h.store = store.NewMemory()
			if _, err := h.store.Append(ctx(), events); err != nil {
				t.Fatal(err)
			}
			h.eng = h.reload()
			_, err := h.eng.ReworkFixedWith(ctx(), "github", "restore", id, "acme/app", 10, head, "", eventID)
			wantCode(t, err, flow.CodeConflict)
			if len(h.eng.EventsAfter(0, 0)) != len(events) {
				t.Fatal("refused restore appended events")
			}
		})
	}
}

func TestMergeReworkReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claimAndApprove()
	head := h.slice(id).PR.HeadSHA
	ignore := "ignore"
	h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &ignore}))
	h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head, "", 0))
	if result := h.ok(h.eng.BranchUpdateRequested(ctx(), "github", "update", id, head, "", 0)); !result.Duplicate {
		t.Fatal(result)
	}
	_, err := h.eng.BranchUpdateRequested(ctx(), "github", "different", id, head, "", 0)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	failedAt := h.clock.Now().Add(-time.Minute)
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "rerun", id, head, failedAt))
	_, err = h.eng.ChecksRerunRequested(ctx(), "github", "different-rerun", id, head, failedAt)
	wantCode(t, err, flow.CodeConflict)
	events := h.eng.EventsAfter(0, 0)
	result := h.ok(h.eng.PRRework(ctx(), "github", "rework", id, head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvPRReworkRequested)
	transitions, _ := h.eng.Transitions("default", events[len(events)-1].Seq, 100)
	var got []string
	for _, transition := range transitions {
		if transition.SliceID == id {
			got = append(got, transition.Transition)
		}
	}
	if !reflect.DeepEqual(got, []string{"pr_open", "rework"}) {
		t.Fatal(transitions)
	}
	before := h.slice(id)
	h.eng = h.reload()
	if after := h.slice(id); !reflect.DeepEqual(before, after) || after.PR.ApprovedSHA != "" || after.BranchUpdate.HeadSHA != head || !after.ChecksRerun.FailedAt.Equal(failedAt) {
		t.Fatal(after)
	}
	claim := h.claim("runner")
	h.eng.View(func(s *flow.State) {
		history := s.Runs[claim.RunID].History
		if history.Reason != flow.ResumeConflictsWithBase || history.ReworkReason != history.Reason || history.FailedHead != head {
			t.Fatal(history)
		}
		if s.Workstreams["default"].MergeSettings().OnBehind != "ignore" {
			t.Fatal(s.Workstreams["default"])
		}
	})
	_, err = h.eng.Submit(ctx(), "runner", "", claim.RunID, "other")
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, before.Branch))
}

func TestPRReworkBeforeApproval(t *testing.T) {
	for _, status := range []flow.SliceStatus{flow.SlicePROpen, flow.SliceInReview} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			claim := h.claim("runner")
			id := claim.SliceID
			head := "sha-" + id
			if status == flow.SlicePROpen {
				h.ok(h.eng.Submit(ctx(), "runner", "", claim.RunID, "metronome/"+id))
				h.ok(h.eng.PROpened(ctx(), "github", "", id, "acme/app", 10, head))
			} else {
				h.toReview(id)
			}
			result := h.ok(h.eng.PRRework(ctx(), "github", "", id, head, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
			wantEventTypes(t, result, flow.EvPRReworkRequested)
			if sl := h.slice(id); sl.Status != flow.SliceQueued || !sl.Rework || sl.Resume != flow.ResumeConflictsWithBase || sl.ReworkReason != flow.ResumeConflictsWithBase || sl.FailedHead != head {
				t.Fatal(sl)
			}
		})
	}
}

func TestPRReworkRefusals(t *testing.T) {
	for _, test := range []struct {
		name                 string
		status               flow.SliceStatus
		head, reason, detail string
		code                 flow.ErrorCode
	}{
		{"queued", flow.SliceQueued, "sha-I1.1", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"merged", flow.SliceMerged, "sha-I1.1", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"wrong head", flow.SliceInReview, "other", flow.ResumeConflictsWithBase, "", flow.CodeConflict},
		{"unknown reason", flow.SliceInReview, "sha-I1.1", "unexpected", "", flow.CodeInvalid},
		{"multiline detail", flow.SliceInReview, "sha-I1.1", flow.ResumeConflictsWithBase, "first\nsecond", flow.CodeInvalid},
		{"long detail", flow.SliceInReview, "sha-I1.1", flow.ResumeConflictsWithBase, strings.Repeat("é", 251), flow.CodeInvalid},
		{"red without approval", flow.SliceInReview, "sha-I1.1", flow.ResumeChecksFailedAfterApproval, "", flow.CodeConflict},
		{"red with green approval", flow.SliceApproved, "sha-I1.1", flow.ResumeChecksFailedAfterApproval, "", flow.CodeConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.backlog(1)
			h.approvedItem("I1", 1)
			id := h.claim("runner").SliceID
			h.toReview(id)
			switch test.status {
			case flow.SliceQueued:
				h.ok(h.eng.PRRework(ctx(), "github", "", id, "sha-"+id, flow.ResumeBehindBase, "", flow.ReworkOutcome{}))
			case flow.SliceMerged:
				h.ok(h.eng.PRMerged(ctx(), "github", "", id, "rev"))
			case flow.SliceApproved:
				h.ok(h.eng.PRApproved(ctx(), "github", "", id, "sha-"+id, "rev"))
			}
			before := len(h.eng.EventsAfter(0, 0))
			_, err := h.eng.PRRework(ctx(), "github", "", id, test.head, test.reason, test.detail, flow.ReworkOutcome{})
			wantCode(t, err, test.code)
			if after := len(h.eng.EventsAfter(0, 0)); after != before {
				t.Fatalf("refusal recorded %d events", after-before)
			}
			if sl := h.slice(id); sl.Status != test.status {
				t.Fatal(sl)
			}
		})
	}
}

func TestChecksRerunRequiresApprovedFailure(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	head := "sha-" + id
	_, err := h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now())
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.PRApproved(ctx(), "github", "", id, head, "rev"))
	_, err = h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now())
	wantCode(t, err, flow.CodeConflict)
	if sl := h.slice(id); sl.ChecksRerun != nil {
		t.Fatal(sl)
	}
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, head, false))
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "", id, head, h.clock.Now()))
	h.newHead(id, "bbb")
	h.reapprove(id, "bbb")
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "bbb", false))
	h.ok(h.eng.ChecksRerunRequested(ctx(), "github", "", id, "bbb", h.clock.Now()))
	if sl := h.slice(id); sl.ChecksRerun.HeadSHA != "bbb" {
		t.Fatal(sl)
	}
}

func TestMergeHoldTimeoutValidation(t *testing.T) {
	defaults := flow.DefaultMergeSettings()
	if defaults.LandOlderFirst || defaults.HoldTimeout != "4h0m0s" || defaults.HoldTimeoutDuration() != 4*time.Hour || !reflect.DeepEqual((flow.MergeSettings{}).Normalized(), defaults) {
		t.Fatal(defaults)
	}
	for input, want := range map[string]string{"1s": "1s", "240m": "4h0m0s", "168h": "168h0m0s", "1.5m": "1m30s"} {
		got, err := (flow.PartialMergeSettings{HoldTimeout: &input}).Merge(defaults)
		if err != nil || got.HoldTimeout != want || got.HoldTimeoutDuration().String() != want {
			t.Fatal(input, got, err)
		}
	}
	for _, input := range []string{"", "soon", "0s", "-1s", "1500ms", "168h1s", "999999999999999h"} {
		_, err := (flow.PartialMergeSettings{LandOlderFirst: new(true), HoldTimeout: &input}).Merge(defaults)
		wantCode(t, err, flow.CodeInvalid)
	}
}

func TestSetMergeSettingsValidationAndNoOp(t *testing.T) {
	h := newHarness(t, nil)
	bad := "unexpected"
	for _, settings := range []flow.PartialMergeSettings{{OnConflict: &bad}, {OnBehind: &bad}, {OnRedAfterApproval: &bad}} {
		_, err := h.eng.SetMergeSettings(ctx(), "operator", "", "default", settings)
		wantCode(t, err, flow.CodeInvalid)
	}
	update := "update"
	result := h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &update}))
	wantEventTypes(t, result, flow.EvWorkstreamMergeSet)
	h.eng.View(func(s *flow.State) {
		ws := s.Workstreams["default"]
		if ws.SourcesForSettings()["merge.on_behind"] != flow.SettingSourceWorkstream || !reflect.DeepEqual(ws.MergeSettings(), flow.DefaultMergeSettings()) {
			t.Fatal("pin changed the effective merge settings or did not become own")
		}
	})
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &update})))
	ignore := "ignore"
	partial := flow.PartialMergeSettings{OnBehind: &ignore}
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", partial)), flow.EvWorkstreamMergeSet)
	wantEventTypes(t, h.ok(h.eng.SetMergeSettings(ctx(), "operator", "", "default", partial)))
	h.eng.View(func(s *flow.State) {
		want := flow.DefaultMergeSettings()
		want.OnBehind = ignore
		if got := s.Workstreams["default"].MergeSettings(); !reflect.DeepEqual(got, want) {
			t.Fatal(got)
		}
	})
}

func TestPRReworkRefillsReleaseSlot(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Limits.Release = 1 })
	h.backlog(2)
	h.approvedItem("I1", 1)
	h.approvedItem("I2", 1)
	first, second := h.claimAndApprove(), h.claimAndApprove()
	if firstItem, secondItem := h.item("I1"), h.item("I2"); firstItem.Status != flow.ItemReleasing || secondItem.Status != flow.ItemAwaitingRelease {
		t.Fatal(firstItem, secondItem)
	}
	result := h.ok(h.eng.PRRework(ctx(), "github", "", first, "sha-"+first, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	wantEventTypes(t, result, flow.EvApprovalWithdrawn, flow.EvReleaseSlotTaken, flow.EvPRReworkRequested)
	h.wantSlots(1, 1)
	if item := h.item("I1"); item.Status != flow.ItemExecuting || item.HoldsRelease {
		t.Fatal(item)
	}
	if item := h.item("I2"); item.Status != flow.ItemReleasing || !item.HoldsRelease || h.slice(second).HoldsReview {
		t.Fatal(item)
	}
	if sl := h.slice(first); sl.Status != flow.SliceQueued || sl.PR.ApprovedSHA != "" || !sl.HoldsReview {
		t.Fatal(sl)
	}
}

func conflictReworkHarness(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t, nil)
	h.backlog(1)
	h.approvedItem("I1", 1)
	id := h.claim("runner").SliceID
	h.toReview(id)
	h.ok(h.eng.ReviewCommandsTracked(ctx(), "github", "", id, "acme/app", 10))
	h.clock.advance(time.Minute)
	h.ok(h.eng.ReviewCommandRecorded(ctx(), "github", "", id, flow.RecordedCommand{
		Repo: "acme/app", Number: 10, HistoryCommand: flow.HistoryCommand{
			CommandID: "command", EntryID: "entry", Kind: "conversation", Author: "rev", Text: "Fix this", CreatedAt: h.clock.Now(),
		},
	}))
	h.ok(h.eng.PRRework(ctx(), "github", "", id, h.slice(id).PR.HeadSHA, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}))
	return h, id
}

func TestClearConflictReworkLifecycle(t *testing.T) {
	for _, mode := range []string{"queued", "dropped", "expired", "parked", "already recorded"} {
		t.Run(mode, func(t *testing.T) {
			h, id := conflictReworkHarness(t)
			if mode == "dropped" || mode == "expired" || mode == "parked" {
				run := h.claim("runner")
				if mode == "expired" {
					h.clock.now = run.LeaseUntil
					h.ok(h.eng.Tick(ctx()))
				} else {
					h.ok(h.eng.ReleaseRun(ctx(), "runner", "", run.RunID))
				}
				if mode == "parked" {
					h.clock.advance(h.cfg.StallTimeout)
					h.ok(h.eng.Tick(ctx()))
				}
			}
			if mode == "already recorded" {
				h.clock.advance(time.Minute)
				h.newHead(id, "fixed")
				appendHistoricalSettings(t, h, flow.EvPROpened, map[string]any{
					"slice_id": id, "repo": "acme/app", "number": 10, "head_sha": "fixed", "commands_from": h.clock.Now(),
				})
				h.eng = h.reload()
			}
			before := h.slice(id)
			clear := func() flow.Result {
				return h.ok(h.eng.ClearConflictRework(ctx(), "github", "clear-conflict", id, "acme/app", 10, before.PR.HeadSHA, "fixed", "pat"))
			}
			result := clear()
			want := []string{flow.EvPROpened, flow.EvReworkCleared}
			if mode == "already recorded" {
				want = []string{flow.EvReworkCleared}
			}
			wantEventTypes(t, result, want...)
			after := h.slice(id)
			if after.Status != flow.SlicePROpen || after.Rework || after.Front || !after.StalledAt.IsZero() ||
				after.Resume != "" || after.ReworkReason != "" || after.FailedHead != "" || after.ChangesRequestedBy != "" ||
				len(after.ReviewComments) != 0 || after.ReviewTrigger != "" || after.ReworkBy != "" ||
				after.HoldsExecute != before.HoldsExecute || !after.HoldsReview || !after.ReworkCycle ||
				!reflect.DeepEqual(after.CommandTracking, before.CommandTracking) || !reflect.DeepEqual(after.ReviewCommands, before.ReviewCommands) ||
				!after.TracksReviewCommands("acme/app", 10) || after.Version != before.Version+len(want) || after.PR.ChecksRecorded ||
				!after.PR.FirstSeenAt.Equal(before.PR.FirstSeenAt) {
				t.Fatalf("before %+v; after %+v", before, after)
			}
			if mode == "already recorded" && (!after.PR.HeadSeenAt.Equal(before.PR.HeadSeenAt) || !after.PR.CommandsFrom.Equal(before.PR.CommandsFrom)) {
				t.Fatal("already recorded head was reconstructed")
			}
			seq := h.eng.LastSeq()
			if !clear().Duplicate || h.eng.LastSeq() != seq {
				t.Fatal("duplicate clear appended events")
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(after, h.slice(id)) {
				t.Fatal("clear did not replay")
			}
			h.ok(h.eng.ChecksCompleted(ctx(), "github", "", id, "fixed", true))
			h.ok(h.eng.ReadyForReview(ctx(), "github", "", id))
			review := h.slice(id)
			if review.Status != flow.SliceInReview || review.HoldsExecute || !review.HoldsReview || review.ReworkCycle || len(review.ReviewCommands) != 1 || review.ReviewCommands[0].ForRework {
				t.Fatal(review)
			}
			h.eng = h.reload()
			if !reflect.DeepEqual(review, h.slice(id)) {
				t.Fatal("review entry did not replay")
			}
		})
	}
}

func TestClearConflictReworkRefusalsAndHeadRecovery(t *testing.T) {
	for _, mode := range []string{"repo missing", "number missing", "expected missing", "head missing", "wrong repo", "wrong number", "stale", "unchanged", "running", "flagged", "other rework", "not rework", "already moved stale", "already moved conflict head"} {
		t.Run(mode, func(t *testing.T) {
			h, id := conflictReworkHarness(t)
			repo, number, expected, head := "acme/app", 10, h.slice(id).PR.HeadSHA, "fixed"
			code := flow.CodeConflict
			switch mode {
			case "repo missing":
				repo, code = "", flow.CodeInvalid
			case "number missing":
				number, code = 0, flow.CodeInvalid
			case "expected missing":
				expected, code = "", flow.CodeInvalid
			case "head missing":
				head, code = "", flow.CodeInvalid
			case "wrong repo":
				repo = "acme/other"
			case "wrong number":
				number++
			case "stale":
				expected = "stale"
			case "unchanged":
				head = expected
			case "running", "flagged":
				run := h.claim("runner")
				if mode == "flagged" {
					h.ok(h.eng.FlagRun(ctx(), "runner", "", run.RunID, flow.AskDecide, "Proceed?", "pat"))
				}
			case "other rework":
				h.ok(h.eng.ReworkFixed(ctx(), "github", "", id, repo, number, head, "pat"))
				h.ok(h.eng.PRChangesRequested(ctx(), "github", "", id, "rev"))
				expected, head = head, "another"
			case "not rework":
				h.ok(h.eng.ClearConflictRework(ctx(), "github", "", id, repo, number, expected, head, ""))
				expected, head = head, "another"
			case "already moved stale", "already moved conflict head":
				h.newHead(id, "C")
				if mode == "already moved conflict head" {
					head, expected = expected, "C"
				}
			}
			seq := h.eng.LastSeq()
			result, err := h.eng.ClearConflictRework(ctx(), "github", "refused", id, repo, number, expected, head, "")
			wantCode(t, err, code)
			if len(result.Events) != 0 || h.eng.LastSeq() != seq {
				t.Fatal("refusal emitted events", result)
			}
			if mode == "already moved stale" {
				_, err := h.eng.ChecksCompleted(ctx(), "github", "stale-checks", id, head, true)
				wantCode(t, err, flow.CodeConflict)
				if h.eng.LastSeq() != seq {
					t.Fatal("stale checks emitted events")
				}
				wantEventTypes(t, h.ok(h.eng.ClearConflictRework(ctx(), "github", "fresh", id, repo, number, "C", "C", "")), flow.EvReworkCleared)
			}
		})
	}
}

func TestClearConflictReworkLegacyFailedHeadFallback(t *testing.T) {
	h, id := conflictReworkHarness(t)
	// Historical rework may not carry the failed head.
	appendHistoricalSettings(t, h, flow.EvPRReworkRequested, map[string]string{"slice_id": id, "reason": flow.ResumeConflictsWithBase})
	h.eng = h.reload()
	prior := h.slice(id).PR.HeadSHA
	_, err := h.eng.ClearConflictRework(ctx(), "github", "", id, "acme/app", 10, prior, prior, "")
	wantCode(t, err, flow.CodeConflict)
	wantEventTypes(t, h.ok(h.eng.ClearConflictRework(ctx(), "github", "", id, "acme/app", 10, prior, "fixed", "")), flow.EvPROpened, flow.EvReworkCleared)
}

func TestClearConflictReworkPreservesHoldAsks(t *testing.T) {
	h, id := conflictReworkHarness(t)
	h.ok(h.eng.RaiseFlag(ctx(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: id}, flow.AskDecide, "Proceed?", "pat"))
	before := h.slice(id)
	wantEventTypes(t, h.ok(h.eng.ClearConflictRework(ctx(), "github", "", id, "acme/app", 10, before.PR.HeadSHA, "fixed", "")), flow.EvPROpened, flow.EvReworkCleared)
	h.eng.View(func(state *flow.State) {
		for _, flag := range state.Flags {
			if flag.Subject.ID == id && flag.Closed {
				t.Fatal("clear closed a hold ask", flag)
			}
		}
	})
}
