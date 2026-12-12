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
)

// Keep GitHub as the boundary fake: admission, delivery and receipts use the real
// poller, API, engine and durable event store.
func (f *teamNotifyFixture) inReviewPoller(pr *github.PullRequest) (*github.Poller, *teamReviewSource) {
	f.t.Helper()
	reviews := &teamReviewSource{activity: github.Activity{Viewer: "viewer", HeadSHA: pr.HeadSHA, Visibility: "PUBLIC"}}
	f.app.reviews = reviews
	client := *f.app.client
	client.Actor = "github"
	return &github.Poller{Client: &client, Adopt: f.source, Reviews: reviews, Now: f.app.now}, reviews
}

func pollInReview(t *testing.T, poll *github.Poller) github.PollResult {
	t.Helper()
	result, err := poll.Once(t.Context())
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("poll: %+v (%v)", result, err)
	}
	return result
}

func (f *teamNotifyFixture) admitInReview(pr *github.PullRequest) {
	f.t.Helper()
	poll, _ := f.inReviewPoller(pr)
	pollInReview(f.t, poll)
	var sl flow.Slice
	id := f.registered(github.FormatPRRef(pr.Repo, pr.Number)).SliceID
	f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
	if sl.Status != flow.SliceInReview {
		f.t.Fatalf("not admitted: %+v", sl)
	}
}

// Read the durable receipts as well as adapter output: retries and replay must
// retain the original key even when per_head changes on restart.
func (f *teamNotifyFixture) assertInReviewReceipts(want ...flow.TeamStageAck) {
	f.t.Helper()
	events, err := f.storage.Load(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	var got []flow.TeamStageAck
	for _, event := range events {
		if event.Type != flow.EvPRStageNoticesRecorded {
			continue
		}
		var payload struct {
			Notices []flow.TeamStageNotice `json:"notices"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			f.t.Fatal(err)
		}
		for _, notice := range payload.Notices {
			if notice.Stage == flow.TeamStageInReview {
				if notice.PR != "acme/app#1" || notice.Team != "example" {
					f.t.Fatalf("unexpected receipt destination: %+v", notice)
				}
				got = append(got, notice.TeamStageAck)
			}
		}
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("durable in_review receipts=%+v, want %+v", got, want)
	}
}

func TestTeamNotifyInReviewFirstAdmission(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed_before_hold=%v", failed), func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			pr := f.add("acme/app", 1, false, github.ChecksPending)
			poll, reviews := f.inReviewPoller(pr)
			loop := f.loop()
			id := f.registered("acme/app#1").SliceID
			blocked := func(want flow.SliceStatus) {
				t.Helper()
				var sl flow.Slice
				f.engine.View(func(s *flow.State) {
					sl = s.SliceView(id)
					settings := s.Workstreams["default"].ReviewSettings()
					if len(settings.RequiredAIReviewers) != 0 || settings.ReadyRequires != flow.ReadyRequiresChecks {
						t.Fatalf("unexpected review policy: %+v", settings)
					}
				})
				if sl.Status != want {
					t.Fatalf("slice status=%s, want %s", sl.Status, want)
				}
				beforeActivity, beforeBoard := reviews.reads, f.boardReads
				f.round(loop, nil)
				if reviews.reads != beforeActivity || f.boardReads != beforeBoard {
					t.Fatal("blocked notifier read activity or board")
				}
				f.assertInReviewReceipts()
			}
			pollInReview(t, poll)
			blocked(flow.SlicePROpen)
			if failed {
				pr.HeadChecks = github.ChecksFailure
				pollInReview(t, poll)
				blocked(flow.SliceStalled)
				pr.HeadChecks = github.ChecksSuccess
				pollInReview(t, poll)
				blocked(flow.SliceInReview) // Unheld rerun recovery never creates admission.
				return
			}
			reviews.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{ID: "feedback", Body: "Please add coverage", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: f.now}}}}
			pr.HeadChecks = github.ChecksSuccess
			pollInReview(t, poll)
			blocked(flow.SlicePROpen)
			reviews.activity.Threads[0].Resolved = true
			result := pollInReview(t, poll)
			if !slices.ContainsFunc(result.Recorded, func(a github.Action) bool { return a.Event == "ready-for-review" }) {
				t.Fatalf("no recorded admission: %+v", result)
			}
			events, err := f.storage.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			admissions := 0
			for _, event := range events {
				if event.Type == flow.EvPRReadyForReview {
					var payload struct {
						AfterHold bool `json:"after_hold"`
					}
					if err := json.Unmarshal(event.Data, &payload); err != nil || !payload.AfterHold {
						t.Fatalf("unfenced admission: %s (%v)", event.Data, err)
					}
					admissions++
				}
			}
			if admissions != 1 {
				t.Fatalf("admissions=%d, want 1", admissions)
			}
			beforeActivity, beforeBoard := reviews.reads, f.boardReads
			f.stage(loop, "acme/app#1", "in_review")
			f.round(loop, nil)
			if reviews.reads != beforeActivity || f.boardReads != beforeBoard {
				t.Fatal("notifier read activity or board")
			}
			f.assertInReviewReceipts(flow.TeamStageAck{Stage: "in_review", Head: pr.HeadSHA})
		})
	}
}

func TestTeamNotifyInReviewHoldAndImmediateRework(t *testing.T) {
	for _, next := range []string{"clear", "command", "command red", "command new head"} {
		t.Run(next, func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			pr := f.add("acme/app", 1, false, github.ChecksSuccess)
			poll, reviews := f.inReviewPoller(pr)
			reviews.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{ID: "feedback", Body: "Please add coverage", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: f.now}}}}
			pollInReview(t, poll)
			loop := f.loop()
			blockedActivity, blockedBoard := reviews.reads, f.boardReads
			f.round(loop, nil)
			if reviews.reads != blockedActivity || f.boardReads != blockedBoard {
				t.Fatal("blocked notifier read activity or board")
			}
			reviews.activity.Threads[0].Resolved = true
			if next != "clear" {
				reviews.activity.Conversation = []github.Comment{{ID: "fix", Body: "/metronome fix\nAdd coverage", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: f.now.Add(time.Second)}}
				f.now = f.now.Add(time.Minute)
			}
			result := pollInReview(t, poll)
			if !slices.ContainsFunc(result.Recorded, func(a github.Action) bool { return a.Event == "ready-for-review" }) {
				t.Fatal(result)
			}
			if next != "clear" && !slices.ContainsFunc(result.Recorded, func(a github.Action) bool { return a.Event == "review-rework" }) {
				t.Fatal(result)
			}
			events, err := f.storage.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(events, func(e flow.Event) bool {
				return e.Type == flow.EvPRReadyForReview && string(e.Data) != "" && json.Valid(e.Data) && func() bool {
					var p struct {
						AfterHold bool `json:"after_hold"`
					}
					_ = json.Unmarshal(e.Data, &p)
					return p.AfterHold
				}()
			}) {
				t.Fatal("missing fenced event")
			}
			beforeActivity, beforeBoard := reviews.reads, f.boardReads
			switch next {
			case "command red":
				pr.HeadChecks = github.ChecksFailure
			case "command new head":
				pr.HeadSHA = testTeamNextHead
			}
			if next == "command red" || next == "command new head" {
				f.round(loop, nil)
			} else {
				f.stage(loop, "acme/app#1", "in_review")
				f.round(loop, nil)
			}
			if reviews.reads != beforeActivity || f.boardReads != beforeBoard {
				t.Fatal("notifier read activity or board")
			}
		})
	}
}

func TestTeamNotifyInReviewUnheldEntries(t *testing.T) {
	for _, mode := range []string{"operator", "merge catchup", "failed before hold same head", "external rework head", "direct push"} {
		t.Run(mode, func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			pr := f.add("acme/app", 1, false, github.ChecksSuccess)
			id := f.registered("acme/app#1").SliceID
			check := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "operator":
				check(f.engine.ChecksCompleted(t.Context(), "github", "", id, pr.HeadSHA, true))
				check(f.engine.ReadyForReview(t.Context(), "operator", "", id))
			case "merge catchup":
				check(f.engine.PRMerged(t.Context(), "github", "", id, "reviewer"))
			case "failed before hold same head", "external rework head":
				pr.HeadChecks = github.ChecksFailure
				poll, reviews := f.inReviewPoller(pr)
				pollInReview(t, poll)
				f.round(f.loop(), nil)
				pr.HeadChecks = github.ChecksSuccess
				if mode == "external rework head" {
					pr.HeadSHA = testTeamNextHead
					pr.HeadAuthor = "pat"
					reviews.activity.HeadSHA = pr.HeadSHA
				}
				pollInReview(t, poll)
			case "direct push":
				f.admitInReview(pr)
				pr.HeadSHA = testTeamNextHead
				poll, _ := f.inReviewPoller(pr)
				pollInReview(t, poll)
			}
			f.round(f.loop(), nil)
		})
	}
}

func TestTeamNotifyInReviewSameHeadApprovalAndRerun(t *testing.T) {
	for _, mode := range []string{"approved", "approved priority", "closed", "merged", "draft", "new head", "rerun missed", "rerun told"} {
		t.Run(mode, func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			pr := f.add("acme/app", 1, false, github.ChecksSuccess)
			f.admitInReview(pr)
			id := f.registered("acme/app#1").SliceID
			check := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			loop := f.loop()
			switch mode {
			case "rerun told", "rerun missed":
				if mode == "rerun told" {
					f.stage(loop, "acme/app#1", "in_review")
				}
				check(f.engine.ChecksCompleted(t.Context(), "github", "", id, pr.HeadSHA, false))
				pr.HeadChecks = github.ChecksFailure
				f.round(loop, nil)
				check(f.engine.ReworkFixed(t.Context(), "github", "", id, pr.Repo, pr.Number, pr.HeadSHA, ""))
				pr.HeadChecks = github.ChecksSuccess
			case "approved", "approved priority":
				check(f.engine.PRApproved(t.Context(), "github", "", id, pr.HeadSHA, "reviewer"))
				if mode == "approved priority" {
					f.cfg.TeamNotify.Stages = []string{"in_review", "approved"}
					loop = f.loop()
				}
			case "closed":
				pr.State = github.PRClosed
			case "merged":
				pr.State = github.PRMerged
			case "draft":
				pr.Draft = true
			case "new head":
				pr.HeadSHA = testTeamNextHead
			}
			switch mode {
			case "approved priority":
				f.stage(loop, "acme/app#1", "approved")
			case "approved", "rerun missed":
				f.stage(loop, "acme/app#1", "in_review")
			default:
				f.round(loop, nil)
			}
			f.round(loop, nil)
		})
	}
}

// This source can sit behind either GitHub reader interface. Mutating before
// returning an error proves fallback uses the original full-rollup snapshot.
type inReviewChecks struct {
	github.Source
	*teamPRReads
	calls  int
	result github.Checks
	err    error
}

func (s *inReviewChecks) RequiredChecks(_ context.Context, pr *github.Snapshot) error {
	s.calls++
	pr.HeadChecks = s.result
	return s.err
}

func TestTeamNotifyInReviewRequiredChecks(t *testing.T) {
	for _, location := range []string{"source", "pull requests"} {
		for _, outcome := range []string{"required green optional red", "required red", "read error", "no reader"} {
			t.Run(location+"/"+outcome, func(t *testing.T) {
				f := newTeamNotifyFixture(t, 5)
				pr := f.add("acme/app", 1, false, github.ChecksSuccess)
				f.admitInReview(pr)
				pr.HeadChecks = github.ChecksFailure
				checks := &inReviewChecks{teamPRReads: f.source, result: github.ChecksSuccess}
				if outcome == "required red" {
					checks.result = github.ChecksFailure
				}
				if outcome == "read error" {
					checks.err = errors.New("unavailable")
				}
				if outcome != "no reader" {
					if location == "source" {
						f.app.prs = checks
					} else {
						f.app.pullRequests = checks
					}
				}
				beforeBoard := f.boardReads
				candidate := flow.TeamCandidate{Current: true, InReviewSHA: pr.HeadSHA, InReviewAt: f.now, FirstSeenAt: f.now}
				reader := newTeamReviewReader(t.Context(), f.app)
				// Exercise both nil-evidence entry points and then snapshot sharing.
				observed := reader.requiredChecks(t.Context(), pr.Snapshot, nil)
				want := outcome == "required green optional red"
				if (observed.HeadChecks == github.ChecksSuccess) != want {
					t.Fatal(observed)
				}
				if got := reader.selectStage(t.Context(), candidate, pr.Snapshot, []string{"in_review", "review_ready"}, false, time.Time{}); (got == "in_review") != want {
					t.Fatalf("stage=%q", got)
				}
				reader = reader.forSnapshot()
				before := checks.calls
				for range 2 {
					reader.selectStage(t.Context(), candidate, pr.Snapshot, []string{"in_review"}, false, time.Time{})
				}
				if outcome != "no reader" && checks.calls != before+1 {
					t.Fatalf("cache reads=%d", checks.calls-before)
				}
				reader = reader.forSnapshot()
				reader.requiredChecks(t.Context(), pr.Snapshot, nil)
				if outcome != "no reader" && checks.calls != before+2 {
					t.Fatal("snapshot cache did not refresh")
				}
				if pr.HeadChecks != github.ChecksFailure || f.boardReads != beforeBoard {
					t.Fatal("mutated full rollup or evaluated review_ready on red rollup")
				}
				f.cfg.TeamNotify.Stages = []string{"in_review"}
				if want {
					f.stage(f.loop(), "acme/app#1", "in_review")
				} else {
					f.round(f.loop(), nil)
				}
			})
		}
	}
}

func TestTeamNotifyInReviewRestartReceipts(t *testing.T) {
	for _, original := range []bool{false, true} {
		for _, changed := range []bool{false, true} {
			for _, crash := range []bool{false, true} {
				t.Run(fmt.Sprintf("per_head=%v/changed=%v/crash=%v", original, changed, crash), func(t *testing.T) {
					f := newTeamNotifyFixture(t, 5)
					f.cfg.TeamNotify.Stages = []string{"in_review"}
					f.cfg.TeamNotify.PerHead = original
					pr := f.add("acme/app", 1, false, github.ChecksSuccess)
					f.admitInReview(pr)
					f.mode("deduplicate")
					f.failRecord = crash
					var first teamNoticeInput
					if crash {
						first = f.round(f.loop(), errTeamNotifyRecord, "acme/app#1")[0]
					} else {
						first = f.stage(f.loop(), "acme/app#1", "in_review")
					}
					f.restart()
					if crash {
						again := f.stage(f.loop(), "acme/app#1", "in_review")
						if again.ID != first.ID {
							t.Fatalf("unstable retry ID: %s != %s", again.ID, first.ID)
						}
					}
					if changed {
						f.cfg.TeamNotify.PerHead = !original
					}
					f.restart()
					f.round(f.loop(), nil)
					keyHead := ""
					if original {
						keyHead = testTeamHead
					}
					wantReceipts := []flow.TeamStageAck{{Stage: "in_review", Head: testTeamHead, KeyHead: keyHead}}
					f.assertInReviewReceipts(wantReceipts...)
					wantDelivered := []string{first.ID}
					if changed {
						id := f.registered("acme/app#1").SliceID
						if _, err := f.engine.PRApproved(t.Context(), "github", "", id, pr.HeadSHA, "reviewer"); err != nil {
							t.Fatal(err)
						}
						pr.HeadSHA = testTeamNextHead
						poll, reviews := f.inReviewPoller(pr)
						reviews.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{
							ID: "feedback", Body: "Please add coverage", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: f.now,
						}}}}
						pollInReview(t, poll)
						var sl flow.Slice
						f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
						if sl.Status != flow.SlicePROpen || sl.ReviewHold == nil {
							t.Fatalf("new head did not wait for the hold: %+v", sl)
						}
						loop := f.loop()
						f.round(loop, nil)
						reviews.activity.Threads[0].Resolved = true
						pollInReview(t, poll)
						f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
						if sl.Status != flow.SliceInReview {
							t.Fatalf("new head did not clear the hold: %+v", sl)
						}
						if f.cfg.TeamNotify.PerHead {
							next := f.stage(loop, "acme/app#1", "in_review")
							wantID := flow.TeamNoticeID("acme/app#1|example|in_review|" + testTeamNextHead)
							if next.ID != wantID || next.ID == first.ID || next.HeadSHA != testTeamNextHead {
								t.Fatalf("new head notice: %+v, want ID %s", next, wantID)
							}
							wantDelivered = append(wantDelivered, next.ID)
							wantReceipts = append(wantReceipts, flow.TeamStageAck{Stage: "in_review", Head: testTeamNextHead, KeyHead: testTeamNextHead})
						} else {
							f.round(loop, nil)
						}
						f.round(loop, nil)
						f.restart()
						f.round(f.loop(), nil)
					}
					f.assertInReviewReceipts(wantReceipts...)
					data, err := os.ReadFile(filepath.Join(f.dir, "delivered"))
					if err != nil {
						t.Fatal(err)
					}
					var delivered []string
					if json.Unmarshal(data, &delivered) != nil || !slices.Equal(delivered, wantDelivered) {
						t.Fatalf("visible deliveries: %s", data)
					}
				})
			}
		}
	}
}

func TestTeamNotifyInReviewCutoffAndPrecedence(t *testing.T) {
	for _, mode := range []string{"before", "equal", "after", "checks jump", "empty reviewers", "unknown review", "review ready"} {
		t.Run(mode, func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			pr := f.add("acme/app", 1, false, github.ChecksSuccess)
			pr.Mergeable, pr.MergeState = "MERGEABLE", "CLEAN"
			f.now = f.now.Add(time.Minute)
			f.admitInReview(pr)
			if mode == "unknown review" || mode == "review ready" {
				if _, err := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"ai"})}); err != nil {
					t.Fatal(err)
				}
				pr.ChecksGreenAt = f.now
				reviews := f.app.reviews.(*teamReviewSource)
				reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "review", Author: github.Author{Login: "ai[bot]", Bot: true}, CreatedAt: f.now}, State: github.ReviewCommented, CommitSHA: pr.HeadSHA}}
				reviews.activity.Truncated = mode == "unknown review"
			}
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			switch mode {
			case "before":
				f.cfg.TeamNotify.StagesSince = f.now.Add(time.Nanosecond)
			case "equal":
				f.cfg.TeamNotify.StagesSince = f.now
			case "after":
				f.cfg.TeamNotify.StagesSince = f.now.Add(-time.Nanosecond)
			case "checks jump":
				f.cfg.TeamNotify.Stages = []string{"checks_green", "in_review"}
			case "empty reviewers", "unknown review", "review ready":
				f.cfg.TeamNotify.Stages = []string{"in_review", "review_ready"}
			}
			if mode == "before" {
				f.round(f.loop(), nil)
				if !f.registered("acme/app#1").NoticedAt.IsZero() {
					t.Fatal("passed stage raised floor")
				}
				f.assertInReviewReceipts()
				f.cfg.TeamNotify.StagesSince = f.now
			}
			want := "in_review"
			if mode == "review ready" {
				want = "review_ready"
			}
			f.stage(f.loop(), "acme/app#1", want)
		})
	}
}

func TestTeamNotifyInReviewPathsRequiredChecks(t *testing.T) {
	for _, regress := range []bool{false, true} {
		t.Run(fmt.Sprint(regress), func(t *testing.T) {
			f := newPathFixture(t, 5)
			pr := f.add("acme/app", 1, github.ChecksSuccess)
			pr.Title, pr.Author, pr.AuthorIsBot = "Example change", "app/example-bot", true
			if _, err := f.engine.SetOwner(t.Context(), "pat", "", f.registered("acme/app#1").ItemID, "team"); err != nil {
				t.Fatal(err)
			}
			f.cfg.TeamNotify.PerHead = true
			f.admitInReview(pr)
			checks := &inReviewChecks{teamPRReads: f.source, result: github.ChecksSuccess}
			f.app.prs = checks
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			f.cfg.Teams = append(f.cfg.Teams, instance.Team{Name: "second", Stages: []string{"in_review"}}, instance.Team{Name: "early", Stages: []string{"ready"}})
			f.report("", pathEntry("acme/app#1", pathTeam("example"), pathTeam("second"), pathTeam("early")))
			pr.HeadChecks = github.ChecksFailure
			loop := f.loop()
			checks.result = github.ChecksFailure
			f.round(loop, nil, "acme/app#1|early|ready") // Persist the route before testing confirmation.
			checks.calls = 0
			checks.result = github.ChecksSuccess
			if regress {
				f.onRead = func(string) error { checks.result = github.ChecksFailure; return nil }
			}
			if regress {
				f.round(loop, nil)
			} else {
				f.round(loop, nil, "acme/app#1|example|in_review", "acme/app#1|second|in_review")
				data, err := os.ReadFile(filepath.Join(f.dir, "attempt"))
				var attempt teamNotifyAttempt
				if err != nil || json.Unmarshal(data, &attempt) != nil {
					t.Fatalf("attempt: %v", err)
				}
				assertTeamMetadataKeys(t, f.dir)
				for _, got := range attempt.Notices {
					if got.Title != pr.Title || got.Author != pr.Author || !got.AuthorIsBot || got.ItemOwner != "team" || got.SourceOwner != "pat" || got.HeadSHA != pr.HeadSHA ||
						got.ID != flow.TeamNoticeID("acme/app#1|"+got.Team+"|in_review|"+pr.HeadSHA) {
						t.Fatalf("path in_review metadata or ID = %+v", got)
					}
				}
			}
			if checks.calls != 2 {
				t.Fatalf("required reads=%d, want one per initial/confirmation snapshot", checks.calls)
			}
		})
	}
}

func TestTeamNotifyInReviewPerHeadRenewedHold(t *testing.T) {
	for _, path := range []string{"runner", "approval withdrawal"} {
		for _, perHead := range []bool{false, true} {
			for _, higher := range []string{"", "review_ready", "approved"} {
				t.Run(fmt.Sprintf("%s/per_head=%v/floor=%s", path, perHead, higher), func(t *testing.T) {
					f := newTeamNotifyFixture(t, 5)
					f.cfg.TeamNotify.Stages = []string{"ready", "in_review"}
					f.cfg.TeamNotify.PerHead = perHead
					pr := f.add("acme/app", 1, false, github.ChecksSuccess)
					f.admitInReview(pr)
					id := f.registered("acme/app#1").SliceID
					first := f.stage(f.loop(), "acme/app#1", "in_review")
					if higher != "" {
						if _, err := f.engine.RecordStageNotices(t.Context(), "instance", []flow.TeamStageNotice{{TeamNotice: flow.TeamNotice{PR: "acme/app#1", Team: "example"}, TeamStageAck: flow.TeamStageAck{Stage: higher, Head: pr.HeadSHA}}}, nil); err != nil {
							t.Fatal(err)
						}
					}
					if path == "runner" {
						if _, err := f.engine.PRRework(t.Context(), "github", "", id, pr.HeadSHA, flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{}); err != nil {
							t.Fatal(err)
						}
						result, err := f.engine.Claim(t.Context(), "runner", "", "example", "default", id)
						if err != nil {
							t.Fatal(err)
						}
						claim, ok := flow.ClaimFrom(result)
						if !ok {
							t.Fatal("missing claim")
						}
						if _, err := f.engine.Submit(t.Context(), "runner", "", claim.RunID, "example-1"); err != nil {
							t.Fatal(err)
						}
					} else {
						if _, err := f.engine.PRApproved(t.Context(), "github", "", id, pr.HeadSHA, "reviewer"); err != nil {
							t.Fatal(err)
						}
					}
					pr.HeadSHA = testTeamNextHead
					poll, reviews := f.inReviewPoller(pr)
					reviews.activity.Truncated = true
					// The new head must re-enter pr_open and clear the hold before it can repeat.
					result, err := poll.Once(t.Context())
					if err != nil || len(result.Errors) != 1 {
						t.Fatalf("held poll errors=%v (%v)", result.Errors, err)
					}
					var sl flow.Slice
					f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
					if sl.Status != flow.SlicePROpen {
						t.Fatalf("new head did not return to pr_open: %+v", sl)
					}
					blockedActivity, blockedBoard := reviews.reads, f.boardReads
					f.round(f.loop(), nil)
					if reviews.reads != blockedActivity || f.boardReads != blockedBoard {
						t.Fatal("incomplete-activity notifier read activity or board")
					}
					reviews.activity.Truncated = false
					pollInReview(t, poll)
					loop := f.loop()
					if perHead && higher == "" {
						second := f.stage(loop, "acme/app#1", "in_review")
						if second.ID != flow.TeamNoticeID("acme/app#1|example|in_review|"+testTeamNextHead) || first.ID == second.ID {
							t.Fatalf("new head notice ID=%s", second.ID)
						}
						f.assertInReviewReceipts(
							flow.TeamStageAck{Stage: "in_review", Head: testTeamHead, KeyHead: testTeamHead},
							flow.TeamStageAck{Stage: "in_review", Head: testTeamNextHead, KeyHead: testTeamNextHead},
						)
					} else {
						f.round(loop, nil)
					}
					f.round(loop, nil)
					f.restart()
					f.round(f.loop(), nil)
				})
			}
		}
	}
}

func TestTeamNotifyInReviewThreadFollowups(t *testing.T) {
	for _, origin := range []string{"ready", "in_review"} {
		for _, end := range []string{"in_review", "approved", "merged"} {
			t.Run(origin+"/"+end, func(t *testing.T) {
				f := newTeamNotifyFixture(t, 5)
				f.cfg.TeamNotify.Stages = []string{"in_review", "approved", "merged"}
				if origin == "ready" {
					f.cfg.TeamNotify.Stages = append([]string{"ready"}, f.cfg.TeamNotify.Stages...)
				}
				f.cfg.TeamNotify.PerHead = true
				f.cfg.TeamNotify.ReportVersion = 2
				f.mode("v2")
				const thread = "example-private-thread"
				f.thread(thread)
				pr := f.add("acme/app", 1, false, github.ChecksPending)
				pr.Title, pr.Author, pr.AuthorIsBot = "Example change", "app/example-bot", true
				if _, err := f.engine.SetOwner(t.Context(), "pat", "", f.registered("acme/app#1").ItemID, "team"); err != nil {
					t.Fatal(err)
				}
				wantThread := ""
				if origin == "ready" {
					if got := f.stage(f.loop(), "acme/app#1", "ready"); got.Thread != "" {
						t.Fatal(got)
					}
					wantThread = thread
				}
				pr.HeadChecks = github.ChecksSuccess
				f.admitInReview(pr)
				got := f.stage(f.loop(), "acme/app#1", "in_review")
				if got.Thread != wantThread || got.ID != flow.TeamNoticeID("acme/app#1|example|in_review|"+pr.HeadSHA) {
					t.Fatalf("first in_review notice = %+v, want thread %q and head-scoped ID", got, wantThread)
				}
				assertTeamMetadataKeys(t, f.dir)
				if got.Title != pr.Title || got.Author != pr.Author || !got.AuthorIsBot || got.ItemOwner != "team" || got.SourceOwner != "pat" || got.HeadSHA != pr.HeadSHA {
					t.Fatalf("in_review metadata = %+v", got)
				}
				id := f.registered("acme/app#1").SliceID
				// Replay the receipt before following up: an in_review-originated
				// handle must persist just like one first recorded by ready.
				f.restart()
				f.round(f.loop(), nil)
				if _, err := f.engine.PRApproved(t.Context(), "github", "", id, pr.HeadSHA, "reviewer"); err != nil {
					t.Fatal(err)
				}
				if end == "in_review" {
					pr.HeadSHA = testTeamNextHead
					poll, _ := f.inReviewPoller(pr)
					pollInReview(t, poll)
				}
				if end == "merged" {
					pr.State = github.PRMerged
					pr.MergedAt = f.now
				}
				if got := f.stage(f.loop(), "acme/app#1", end); got.Thread != thread {
					t.Fatal(got)
				}
				f.round(f.loop(), nil)
				var data json.RawMessage
				if err := f.app.client.Get(t.Context(), "/v1/events", &data); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), thread) {
					t.Fatal("public event leaked thread")
				}
			})
		}
	}
}

type inReviewReplySource struct {
	*teamReviewSource
	postErr error
	posts   int
}

func (s *inReviewReplySource) CommentOnPR(context.Context, string, int, string) (string, error) {
	s.posts++
	return "reply", s.postErr
}

func TestTeamNotifyInReviewPendingReplies(t *testing.T) {
	f := newTeamNotifyFixture(t, 5)
	f.cfg.TeamNotify.Stages = []string{"in_review"}
	pr := f.add("acme/app", 1, false, github.ChecksSuccess)
	f.admitInReview(pr)
	// Capture feedback through the poller, then let a real rework claim submit its
	// reply. The notifier has not run on either head yet.
	poll, base := f.inReviewPoller(pr)
	reviews := &inReviewReplySource{teamReviewSource: base, postErr: errors.New("reply unavailable")}
	poll.Reviews = reviews
	f.app.reviews = reviews
	reviews.activity.Conversation = []github.Comment{{ID: "fix", Body: "/metronome fix\nAdd coverage", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: f.now.Add(time.Second)}}
	f.now = f.now.Add(time.Minute)
	pollInReview(t, poll)
	id := f.registered("acme/app#1").SliceID
	result, err := f.engine.Claim(t.Context(), "runner", "", "example", "default", id)
	if err != nil {
		t.Fatal(err)
	}
	claim, ok := flow.ClaimFrom(result)
	if !ok {
		t.Fatal("missing claim")
	}
	if _, err := f.engine.Submit(t.Context(), "runner", "", claim.RunID, "example-1", []flow.ReviewReply{{Comment: "fix", Addressed: true}}); err != nil {
		t.Fatal(err)
	}
	pr.HeadSHA = testTeamNextHead
	reviews.activity.HeadSHA = pr.HeadSHA
	resultPoll, err := poll.Once(t.Context())
	if err != nil || len(resultPoll.Errors) != 1 {
		t.Fatalf("pending replies: %v (%v)", resultPoll.Errors, err)
	}
	var sl flow.Slice
	f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
	if sl.Status != flow.SlicePROpen || len(sl.PendingReplies) == 0 || reviews.posts == 0 {
		t.Fatalf("reply hold: %+v posts=%d", sl, reviews.posts)
	}
	blockedActivity, blockedBoard := reviews.reads, f.boardReads
	f.round(f.loop(), nil)
	if reviews.reads != blockedActivity || f.boardReads != blockedBoard {
		t.Fatal("pending-reply notifier read activity or board")
	}
	reviews.postErr = nil
	pollInReview(t, poll)
	f.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
	if len(sl.PendingReplies) != 0 || sl.Status != flow.SliceInReview {
		t.Fatalf("reply did not clear: %+v", sl)
	}
	beforeActivity, beforeBoard := reviews.reads, f.boardReads
	f.stage(f.loop(), "acme/app#1", "in_review")
	f.round(f.loop(), nil)
	if reviews.reads != beforeActivity || f.boardReads != beforeBoard {
		t.Fatal("notifier read activity or board")
	}
}

func TestTeamNotifyInReviewRequiredChecksPollAdmission(t *testing.T) {
	f := newTeamNotifyFixture(t, 5)
	f.cfg.TeamNotify.Stages = []string{"in_review"}
	pr := f.add("acme/app", 1, false, github.ChecksFailure)
	poll, _ := f.inReviewPoller(pr)
	required := &inReviewChecks{teamPRReads: f.source, result: github.ChecksSuccess}
	poll.Source = required
	f.app.prs = required
	pollInReview(t, poll)
	// Each live read starts from the full rollup (an optional check is failing).
	pr.HeadChecks = github.ChecksFailure
	f.stage(f.loop(), "acme/app#1", "in_review")
	if required.calls != 2 {
		t.Fatalf("required-check calls=%d, want poller and notifier", required.calls)
	}
}

func TestTeamNotifyInReviewPathsClosedReopen(t *testing.T) {
	for _, perHead := range []bool{false, true} {
		t.Run(fmt.Sprint(perHead), func(t *testing.T) {
			f := newPathFixture(t, 5)
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			f.cfg.TeamNotify.PerHead = perHead
			pr := f.add("acme/app", 1, github.ChecksSuccess)
			f.admitInReview(pr)
			f.report("", pathEntry("acme/app#1", pathTeam("example")))
			loop := f.loop()
			if perHead {
				f.round(loop, nil, "acme/app#1|example|in_review")
			}
			pr.State = github.PRClosed
			pr.ClosedAt = f.now
			f.round(loop, nil)
			f.restart()
			loop = f.loop()
			reads := len(f.source.reads)
			f.round(loop, nil)
			if len(f.source.reads) == reads {
				t.Fatal("closed current PR was not watched")
			}
			pr.State = github.PROpen
			if perHead {
				id := f.registered("acme/app#1").SliceID
				if _, err := f.engine.PRApproved(t.Context(), "github", "", id, pr.HeadSHA, "reviewer"); err != nil {
					t.Fatal(err)
				}
				pr.HeadSHA = strings.Repeat("c", 40)
				poll, _ := f.inReviewPoller(pr)
				pollInReview(t, poll)
			}
			f.round(loop, nil, "acme/app#1|example|in_review")
			f.round(loop, nil)
		})
	}
}

func TestTeamNotifyInReviewDurableAdapterState(t *testing.T) {
	for _, pathMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("paths=%v", pathMode), func(t *testing.T) {
			var f *teamNotifyFixture
			var paths *pathFixture
			var pr *github.PullRequest
			if pathMode {
				paths = newPathFixture(t, 5)
				f = paths.teamNotifyFixture
				pr = paths.add("acme/app", 1, github.ChecksSuccess)
				paths.report("", pathEntry("acme/app#1", pathTeam("example")))
			} else {
				f = newTeamNotifyFixture(t, 5)
				pr = f.add("acme/app", 1, false, github.ChecksSuccess)
			}
			f.cfg.TeamNotify.Stages = []string{"in_review"}
			f.admitInReview(pr)
			const state = "adapter cursor\n界"
			if err := os.WriteFile(filepath.Join(f.dir, "state-output"), []byte(state), 0600); err != nil {
				t.Fatal(err)
			}
			if paths != nil {
				paths.round(paths.loop(), nil, "acme/app#1|example|in_review")
				paths.restart()
				paths.round(paths.loop(), nil)
			} else {
				f.stage(f.loop(), "acme/app#1", "in_review")
				f.restart()
				f.round(f.loop(), nil)
			}
			if f.engine.TeamNoticeState() != state {
				t.Fatal("adapter state lost on replay")
			}
			f.assertInReviewReceipts(flow.TeamStageAck{Stage: "in_review", Head: pr.HeadSHA})
		})
	}
}

func TestTeamNotifyInReviewPathsExplicitUnroutable(t *testing.T) {
	f := newPathFixture(t, 5)
	f.cfg.TeamNotify.Stages = []string{"in_review"}
	pr := f.add("acme/app", 1, github.ChecksSuccess)
	f.admitInReview(pr)
	f.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`,
		`{"pr":"acme/app#1","unroutable":{"reason":"No owning team"}}`)
	loop := f.loop()
	f.round(loop, nil)
	f.assertInReviewReceipts()
	if f.recordCalls != 0 {
		t.Fatal("explicit unroutable result delivered through repo fallback")
	}
	f.restart()
	// A recorded unroutable decision is cached for the head/base pair. A base
	// change reroutes without replacing the head that passed the review hold.
	pr.BaseSHA = strings.Repeat("d", 40)
	f.report("", pathEntry("acme/app#1", pathTeam("example")))
	f.round(f.loop(), nil, "acme/app#1|example|in_review")
	f.assertInReviewReceipts(flow.TeamStageAck{Stage: "in_review", Head: pr.HeadSHA})
}

// Required checks are green but the "Approval count" gate is pending, so the
// full rollup stays pending. The read reports green only when that gate is listed.
type approvalGateChecks struct {
	github.Source
	*teamPRReads
	seen [][]string
}

func (s *approvalGateChecks) RequiredChecks(_ context.Context, pr *github.Snapshot) error {
	s.seen = append(s.seen, slices.Clone(pr.ApprovalChecks))
	pr.HeadChecks, pr.ApprovalWaiting = github.ChecksPending, nil
	if slices.Contains(pr.ApprovalChecks, "Approval count") {
		pr.HeadChecks, pr.ApprovalWaiting = github.ChecksSuccess, []string{"Approval count"}
	}
	return nil
}

func TestTeamNotifyApprovalChecksReleaseReviewNotices(t *testing.T) {
	for _, want := range []string{"in_review", "review_ready"} {
		for _, configured := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/approval_checks=%v", want, configured), func(t *testing.T) {
				f := newTeamNotifyFixture(t, 5)
				pr := f.add("acme/app", 1, false, github.ChecksSuccess)
				pr.Mergeable = "MERGEABLE"
				f.admitInReview(pr)
				review := flow.PartialReviewSettings{}
				if configured {
					review.ApprovalChecks = new([]string{"Approval count", "Required review"})
				}
				f.cfg.TeamNotify.Stages = []string{"in_review"}
				if want == "review_ready" {
					review.RequiredAIReviewers = new([]string{"ai"})
					pr.ChecksGreenAt = f.now
					reviews := f.app.reviews.(*teamReviewSource)
					reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "review", Author: github.Author{Login: "ai[bot]", Bot: true}, CreatedAt: f.now}, State: github.ReviewCommented, CommitSHA: pr.HeadSHA}}
					f.cfg.TeamNotify.Stages = []string{"in_review", "review_ready"}
				}
				if _, err := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", review); err != nil {
					t.Fatal(err)
				}
				pr.HeadChecks, pr.MergeState = github.ChecksPending, "BLOCKED"
				checks := &approvalGateChecks{teamPRReads: f.source}
				f.app.prs = checks
				if !configured {
					f.round(f.loop(), nil)
					f.assertInReviewReceipts()
					return
				}
				f.stage(f.loop(), "acme/app#1", want)
				if len(checks.seen) == 0 || !slices.ContainsFunc(checks.seen, func(seen []string) bool { return slices.Equal(seen, []string{"Approval count", "Required review"}) }) {
					t.Fatalf("required-check reads did not carry the workstream's approval checks: %v", checks.seen)
				}
				if pr.HeadChecks != github.ChecksPending {
					t.Fatal("notifier mutated the full rollup")
				}
			})
		}
	}
}

// The required build completes at greenAt while the "Approval count" gate stays
// pending, so the green time comes only from the required-check read.
type approvalGateCheckData struct {
	github.Source
	*teamPRReads
	greenAt time.Time
}

func (s *approvalGateCheckData) RequiredChecks(ctx context.Context, pr *github.Snapshot) error {
	build := fmt.Sprintf(`{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","startedAt":%q,"completedAt":%q,"isRequired":true,"checkSuite":{"workflowRun":{"databaseId":1,"workflow":{"name":"CI"}}}}`,
		s.greenAt.Add(-time.Minute).Format(time.RFC3339Nano), s.greenAt.Format(time.RFC3339Nano))
	gate := fmt.Sprintf(`{"__typename":"StatusContext","context":"Approval count","state":"PENDING","createdAt":%q,"isRequired":true}`, s.greenAt.Format(time.RFC3339Nano))
	page := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"headRefOid":%q,"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[%s,%s]}}}}]}}}}}`,
		pr.HeadSHA, pr.HeadSHA, build, gate)
	return github.GH{Run: func(context.Context, ...string) ([]byte, error) { return []byte(page), nil }}.RequiredChecks(ctx, pr)
}

func TestTeamNotifyApprovalChecksReviewReadyReachesAtNonGateGreen(t *testing.T) {
	for _, greenAfterSince := range []bool{true, false} {
		t.Run(fmt.Sprintf("green_after_since=%t", greenAfterSince), func(t *testing.T) {
			f := newTeamNotifyFixture(t, 5)
			pr := f.add("acme/app", 1, false, github.ChecksSuccess)
			pr.Mergeable = "MERGEABLE"
			f.admitInReview(pr)
			first := f.registered("acme/app#1").FirstSeenAt
			review := flow.PartialReviewSettings{ApprovalChecks: new([]string{"Approval count"}), RequiredAIReviewers: new([]string{"ai"})}
			if _, err := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", review); err != nil {
				t.Fatal(err)
			}
			reviews := f.app.reviews.(*teamReviewSource)
			reviews.activity.ReviewBodies = []github.ReviewBody{{Comment: github.Comment{ID: "review", Author: github.Author{Login: "ai[bot]", Bot: true}, CreatedAt: first}, State: github.ReviewCommented, CommitSHA: pr.HeadSHA}}
			pr.HeadChecks, pr.MergeState, pr.ChecksGreenAt = github.ChecksPending, "BLOCKED", time.Time{}
			since := first.Add(30 * time.Minute)
			checks := &approvalGateCheckData{teamPRReads: f.source, greenAt: since.Add(15 * time.Minute)}
			if !greenAfterSince {
				checks.greenAt = since.Add(-15 * time.Minute)
			}
			f.app.prs = checks
			f.now = since.Add(time.Hour)
			f.cfg.TeamNotify.Stages = []string{"review_ready"}
			f.cfg.TeamNotify.StagesSince = since
			if !greenAfterSince {
				if notices := f.round(f.loop(), nil); len(notices) != 0 {
					t.Fatalf("review_ready reached before stages_since was noticed: %+v", notices)
				}
				return
			}
			f.stage(f.loop(), "acme/app#1", "review_ready")
			if !pr.ChecksGreenAt.IsZero() || pr.HeadChecks != github.ChecksPending {
				t.Fatal("notifier mutated the full rollup")
			}
		})
	}
}
