package flow_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

// failedRelease takes I1 through a merge and a failed release run, and returns the failure ask and the merged slice.
func (h *harness) failedRelease(evidence string) (flagID, mergedSlice string) {
	h.t.Helper()
	h.backlog(1)
	h.approvedItem("I1", 1)
	mergedSlice = h.claimAndApprove()
	h.ok(h.eng.PRMerged(ctx(), "github", "", mergedSlice, ""))
	run := h.claimRelease("runner", "")
	report := releaseFailed
	report.Evidence = evidence
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, report))
	return h.item("I1").ReleaseFailure, mergedSlice
}

func TestFixForwardAddsSliceAndReturnsToRelease(t *testing.T) {
	h := newHarness(t, nil)
	flag, merged := h.failedRelease("deploy log line 12")
	res := h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "the migration is missing"))
	if releaseEventCount(res, flow.EvReleaseFixForward) != 1 {
		t.Fatal(res.Events)
	}
	it := h.item("I1")
	if it.Status != flow.ItemExecuting || it.HoldsRelease || len(it.Slices) != 2 || it.ReleaseFailure != "" {
		t.Fatal(it)
	}
	added := h.slice(it.Slices[1])
	for _, want := range []string{"Health check failed", "deploy log line 12", "the migration is missing", "pat"} {
		if !strings.Contains(added.Notes, want) {
			t.Fatalf("slice notes miss %q: %s", want, added.Notes)
		}
	}
	if added.Repo != h.slice(merged).Repo || added.Status != flow.SliceQueued {
		t.Fatal(added)
	}
	// The failure answer stays in the release history, with the earlier attempt.
	attempts := h.releaseHistory().Attempts
	if len(attempts) != 1 || attempts[0].FailureResolution == nil || attempts[0].FailureResolution.ID != flag ||
		!strings.Contains(attempts[0].FailureResolution.Answer, "the migration is missing") || attempts[0].Evidence != "deploy log line 12" {
		t.Fatal(attempts)
	}
	// The new slice goes through execute, review and merge, then the item holds Release again.
	second := h.claimAndApprove()
	if second != added.ID {
		t.Fatal(second, added.ID)
	}
	h.ok(h.eng.PRMerged(ctx(), "github", "", second, ""))
	it = h.item("I1")
	if it.Status != flow.ItemReleasing || !it.HoldsRelease {
		t.Fatal(it)
	}
	run := h.claimRelease("runner", "")
	h.ok(h.eng.ReportRelease(ctx(), "runner", "", run.RunID, released))
	if got := len(h.releaseHistory().Attempts); got != 2 {
		t.Fatal(got)
	}
}

func TestFixForwardRequestIDAddsNoSecondSlice(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("")
	h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "fix it"))
	res := h.ok(h.eng.FixForward(ctx(), "pat", "ff-1", "I1", "fix it"))
	if !res.Duplicate || len(h.item("I1").Slices) != 2 {
		t.Fatal(res, h.item("I1").Slices)
	}
	_, err := h.eng.FixForward(ctx(), "pat", "ff-2", "I1", "fix it again")
	wantCode(t, err, flow.CodeConflict)
	if len(h.item("I1").Slices) != 2 {
		t.Fatal(h.item("I1").Slices)
	}
}

func TestFixForwardAuthority(t *testing.T) {
	h := newHarness(t, nil)
	flag, _ := h.failedRelease("")
	_, err := h.eng.FixForward(ctx(), "stranger", "", "I1", "fix it")
	wantCode(t, err, flow.CodeForbidden)
	_, err = h.eng.FixForward(ctx(), "pat", "", "I1", "  ")
	wantCode(t, err, flow.CodeInvalid)
	_, err = h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, "nonsense", "x")
	wantCode(t, err, flow.CodeInvalid)
	if h.item("I1").Status != flow.ItemReleasing {
		t.Fatal(h.item("I1"))
	}
	// The named approver may choose too.
	if approver := h.item("I1").Approver; approver != "" {
		h.ok(h.eng.FixForward(ctx(), approver, "", "I1", "approver chose this"))
	}
}

func TestReleaseFailureChoices(t *testing.T) {
	t.Run("run again behaves like a plain answer", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceRunAgain, "try again"))
		it := h.item("I1")
		if it.Status != flow.ItemReleasing || !it.HoldsRelease || len(it.Slices) != 1 || it.ReleaseFailure != "" {
			t.Fatal(it)
		}
		if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || a.Answer != "try again" {
			t.Fatal(a)
		}
		h.claimRelease("runner", "")
	})
	t.Run("fix forward", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceFixForward, "patch it"))
		if it := h.item("I1"); it.Status != flow.ItemExecuting || len(it.Slices) != 2 {
			t.Fatal(it)
		}
	})
	t.Run("release done", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceReleaseDone, "deployed by hand"))
		h.wantDone("I1")
		if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || !strings.Contains(a.Answer, "deployed by hand") {
			t.Fatal(a)
		}
	})
	t.Run("drop", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceDrop, "not needed"))
		if it := h.item("I1"); it.Status != flow.ItemDropped || it.HoldsRelease {
			t.Fatal(it)
		}
	})
	t.Run("the ask names the choices", func(t *testing.T) {
		h := newHarness(t, nil)
		flag, _ := h.failedRelease("")
		h.eng.View(func(s *flow.State) {
			for _, choice := range flow.ReleaseChoices {
				if !strings.Contains(s.Flags[flag].Question, choice) {
					t.Fatal(choice, s.Flags[flag].Question)
				}
			}
		})
	})
}

func TestFixForwardReleasesSlotToWaitingItem(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("")
	h.ok(h.eng.FixForward(ctx(), "pat", "", "I1", "fix it"))
	if used := stageUsage(h, "default").Release; used != 0 {
		t.Fatal("slot still held", used)
	}
}

func stageUsage(h *harness, ws string) (u flow.StageUsage) {
	h.eng.View(func(s *flow.State) { u = s.StageUsage(ws) })
	return u
}

func TestFixForwardReplayIsStable(t *testing.T) {
	h := newHarness(t, nil)
	h.failedRelease("evidence")
	h.ok(h.eng.FixForward(ctx(), "pat", "ff", "I1", "fix it"))
	before, _ := json.Marshal([]flow.Item{h.item("I1")})
	h.eng = h.reload()
	after, _ := json.Marshal([]flow.Item{h.item("I1")})
	if !reflect.DeepEqual(before, after) {
		t.Fatal(string(before), string(after))
	}
}

// preFixForwardLog is a literal event log written by the engine before fix forward existed: item I1 merged its one
// slice and its release run reported a failure. The failed report carries no evidence field and the failure ask is
// the one-line question. See testdata/pre_fix_forward_release_failed.jsonl.
func (h *harness) loadPreFixForwardLog() {
	h.t.Helper()
	raw, err := os.ReadFile("testdata/pre_fix_forward_release_failed.jsonl")
	if err != nil {
		h.t.Fatal(err)
	}
	var events []flow.Event
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event flow.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			h.t.Fatal(err)
		}
		if event.Type == flow.EvReleaseFixForward || (event.Type == flow.EvReleaseReported && strings.Contains(string(event.Data), "evidence")) {
			h.t.Fatalf("fixture is not a pre-change log: %s", event.Type)
		}
		events = append(events, event)
	}
	h.store = store.NewMemory()
	if _, err := h.store.Append(ctx(), events); err != nil {
		h.t.Fatal(err)
	}
	h.eng = h.reload()
}

// A log written before fix forward replays to the documented state and still accepts every old answer.
func TestPreFixForwardLogReplaysUnchanged(t *testing.T) {
	const flag = "F2"
	load := func(t *testing.T) *harness {
		h := newHarness(t, nil)
		h.loadPreFixForwardLog()
		it := h.item("I1")
		if it.Status != flow.ItemReleasing || !it.HoldsRelease || it.ReleaseFailure != flag || len(it.Slices) != 1 || it.FixForwards != 0 ||
			it.LastRelease == nil || it.LastRelease.Outcome != "failed" || it.LastRelease.Reason != "Health check failed" || it.LastRelease.Evidence != "" {
			t.Fatalf("replayed state: %+v", it)
		}
		h.eng.View(func(s *flow.State) {
			f := s.Flags[flag]
			if f == nil || f.Closed || f.Ask != flow.AskDecide || f.Question != "Release of I1 failed: Health check failed" {
				t.Fatalf("failure ask: %+v", f)
			}
		})
		if attempts := h.releaseHistory().Attempts; len(attempts) != 1 || attempts[0].Outcome != "failed" || attempts[0].FailureResolution != nil || attempts[0].Evidence != "" {
			t.Fatalf("history: %+v", attempts)
		}
		return h
	}
	runAgain := func(t *testing.T, h *harness) {
		it := h.item("I1")
		if it.Status != flow.ItemReleasing || !it.HoldsRelease || it.ReleaseFailure != "" || len(it.Slices) != 1 {
			t.Fatalf("after run again: %+v", it)
		}
		if a := h.releaseHistory().Attempts[0]; a.FailureResolution == nil || a.FailureResolution.Answer != "try again" || a.Evidence != "" {
			t.Fatalf("history: %+v", a)
		}
		h.claimRelease("runner", "")
	}
	t.Run("plain answer, as before", func(t *testing.T) {
		h := load(t)
		h.ok(h.eng.ResolveFlag(ctx(), "pat", "", flag, "try again"))
		runAgain(t, h)
	})
	t.Run("board answer by owner, as before", func(t *testing.T) {
		h := load(t)
		h.ok(h.eng.ResolveFlagAsOwner(ctx(), "pat", "", flag, "try again", "pat"))
		runAgain(t, h)
	})
	t.Run("run-again choice", func(t *testing.T) {
		h := load(t)
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceRunAgain, "try again"))
		runAgain(t, h)
	})
	t.Run("release done, as before", func(t *testing.T) {
		h := load(t)
		h.ok(h.eng.ReleaseDone(ctx(), "pat", "", "I1"))
		h.wantDone("I1")
	})
	t.Run("new choices work on an old ask", func(t *testing.T) {
		h := load(t)
		h.ok(h.eng.ResolveReleaseFailure(ctx(), "pat", "", flag, flow.ReleaseChoiceFixForward, "patch it"))
		if it := h.item("I1"); it.Status != flow.ItemExecuting || len(it.Slices) != 2 || !strings.Contains(h.slice(it.Slices[1]).Notes, "Health check failed") {
			t.Fatalf("%+v", it)
		}
	})
	t.Run("the replayed log stays stable across a reload", func(t *testing.T) {
		h := load(t)
		before, _ := json.Marshal([]flow.Item{h.item("I1")})
		h.eng = h.reload()
		after, _ := json.Marshal([]flow.Item{h.item("I1")})
		if !reflect.DeepEqual(before, after) {
			t.Fatal(string(before), string(after))
		}
	})
}

// slackFailureAsk takes I1 to a failed release and records the Slack message of its failure ask.
func slackFailureAsk(t *testing.T) (*harness, flow.SlackAskMessage) {
	t.Helper()
	h := newHarness(t, func(cfg *flow.Config) { cfg.Operators = []string{"operator", "pat", "sam"} })
	flag, _ := h.failedRelease("deploy log line 12")
	for _, view := range h.eng.SlackAsks() {
		if view.FlagID == flag {
			m := flow.SlackAskMessage{SlackAskSpan: view.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: askPrincipal.User, SlackAskCoordinates: flow.SlackAskCoordinates{Team: askPrincipal.Team, Channel: askPrincipal.Channel, TS: askPrincipal.TS}}
			h.ok(h.eng.RecordSlackAskMessage(ctx(), m))
			if !h.eng.IsReleaseFailureAsk(flag) {
				t.Fatal("the failure ask is not recognised")
			}
			return h, m
		}
	}
	t.Fatal("the failed-release ask is not offered in Slack")
	return nil, flow.SlackAskMessage{}
}

func TestSlackReleaseFailureChoices(t *testing.T) {
	t.Run("fix forward", func(t *testing.T) {
		h, m := slackFailureAsk(t)
		res := h.ok(h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceFixForward, "the migration is missing", askPrincipal))
		if releaseEventCount(res, flow.EvReleaseFixForward) != 1 {
			t.Fatal(res.Events)
		}
		it := h.item("I1")
		if it.Status != flow.ItemExecuting || it.HoldsRelease || len(it.Slices) != 2 || it.ReleaseFailure != "" {
			t.Fatal(it)
		}
		if notes := h.slice(it.Slices[1]).Notes; !strings.Contains(notes, "the migration is missing") || !strings.Contains(notes, "deploy log line 12") {
			t.Fatal(notes)
		}
		a := h.releaseHistory().Attempts[0].FailureResolution
		if a == nil || a.ID != m.FlagID || a.Answer != "fix-forward: the migration is missing" {
			t.Fatal(a)
		}
		var audited bool
		for _, ev := range res.Events {
			if ev.Type == flow.EvFlagResolved {
				var data map[string]any
				json.Unmarshal(ev.Data, &data)
				audited = data["via"] == "slack" && data["slack_team_id"] == askPrincipal.Team && data["slack_user_id"] == askPrincipal.User
			}
		}
		if !audited {
			t.Fatal("the Slack decision audit is missing", res.Events)
		}
		// The same click again is a replay; a different text under it is refused.
		before := h.eng.LastSeq()
		for _, engine := range []*flow.Engine{h.eng, h.reload()} {
			replay := h.ok(engine.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceFixForward, "the migration is missing", askPrincipal))
			if !replay.Duplicate || engine.LastSeq() != before || len(h.item("I1").Slices) != 2 {
				t.Fatal("replay appended")
			}
			if _, err := engine.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceDrop, "the migration is missing", askPrincipal); err == nil || engine.LastSeq() != before {
				t.Fatal("a different choice was accepted as a replay")
			}
		}
	})
	t.Run("run again, with and without the choice", func(t *testing.T) {
		for _, choice := range []string{"", flow.ReleaseChoiceRunAgain} {
			h, m := slackFailureAsk(t)
			h.ok(h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, choice, "try again", askPrincipal))
			it := h.item("I1")
			if it.Status != flow.ItemReleasing || !it.HoldsRelease || len(it.Slices) != 1 || it.ReleaseFailure != "" {
				t.Fatal(it)
			}
			if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || a.Answer != "try again" {
				t.Fatal(a)
			}
			h.claimRelease("runner", "")
		}
	})
	t.Run("release done", func(t *testing.T) {
		h, m := slackFailureAsk(t)
		h.ok(h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceReleaseDone, "deployed by hand", askPrincipal))
		h.wantDone("I1")
		if a := h.releaseHistory().Attempts[0].FailureResolution; a == nil || a.Answer != "release-done: deployed by hand" {
			t.Fatal(a)
		}
	})
	t.Run("drop", func(t *testing.T) {
		h, m := slackFailureAsk(t)
		h.ok(h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceDrop, "not needed", askPrincipal))
		if it := h.item("I1"); it.Status != flow.ItemDropped || it.HoldsRelease {
			t.Fatal(it)
		}
	})
	t.Run("refusals change nothing", func(t *testing.T) {
		h, m := slackFailureAsk(t)
		before := h.eng.LastSeq()
		for _, c := range []struct{ choice, text string }{{"nonsense", "x"}, {flow.ReleaseChoiceFixForward, "\u2003"}, {flow.ReleaseChoiceDrop, strings.Repeat("x", 2001)}} {
			if _, err := h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, c.choice, c.text, askPrincipal); err == nil || h.eng.LastSeq() != before {
				t.Fatal("accepted", c)
			}
		}
	})
	t.Run("a choice on any other ask is refused", func(t *testing.T) {
		h, m := slackAnswerHarness(t, flow.AskDecide, false)
		before := h.eng.LastSeq()
		if h.eng.IsReleaseFailureAsk(m.FlagID) {
			t.Fatal("plain ask taken for a failed release")
		}
		for _, choice := range []string{flow.ReleaseChoiceFixForward, flow.ReleaseChoiceReleaseDone, flow.ReleaseChoiceDrop} {
			if _, err := h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, choice, "x", askPrincipal); err == nil || h.eng.LastSeq() != before {
				t.Fatal("accepted", choice)
			}
		}
		h.ok(h.eng.AnswerSlackAskChoice(ctx(), m.Person, m.FlagID, m.OwnedSeq, flow.ReleaseChoiceRunAgain, "plain", askPrincipal))
	})
}
