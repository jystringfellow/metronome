package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type mergePathsFunc func(repo string, number int, head string, count int) ([]string, bool, error)

func (read mergePathsFunc) PRMergeChangedPaths(_ context.Context, repo string, number int, head string, count int) ([]string, bool, error) {
	return read(repo, number, head, count)
}

type mergeHoldPollFixture struct {
	engine      *flow.Engine
	poller      github.Poller
	snaps       map[int]*github.Snapshot
	branch      fakeGitHub
	adopt       *adoptionSource
	paths       map[int][]string
	reads       map[int]int
	writes      []github.Action
	reject      map[string]bool
	board       func(*api.Board)
	beforeWrite func(string)
	now         time.Time
	fork        bool
	adjustPR    func(int, *github.PullRequest)
}

func newMergeHoldPoll(t *testing.T) *mergeHoldPollFixture {
	t.Helper()
	return newMergeHoldPollWithAdoption(t, false)
}

func newMergeHoldPollWithAdoption(t *testing.T, adopt bool) *mergeHoldPollFixture {
	return newMergeHoldPollWithFork(t, adopt, false)
}

func newMergeHoldPollWithFork(t *testing.T, adopt, fork bool) *mergeHoldPollFixture {
	return newMergeHoldPollWithSibling(t, adopt, fork, false)
}

func newMergeHoldPollWithSibling(t *testing.T, adopt, fork, sibling bool, siblingItems ...int) *mergeHoldPollFixture {
	t.Helper()
	return newMergeHoldPollWithConfig(t, operatedConfig(), adopt, fork, sibling, siblingItems...)
}

func newMergeHoldPollWithConfig(t *testing.T, cfg flow.Config, adopt, fork, sibling bool, siblingItems ...int) *mergeHoldPollFixture {
	t.Helper()
	ctx := t.Context()
	fixture := &mergeHoldPollFixture{snaps: map[int]*github.Snapshot{}, branch: fakeGitHub{}, reads: map[int]int{}, reject: map[string]bool{}, now: time.Now(),
		paths: map[int][]string{1: {"old.go", "new.go"}, 2: {"old.go"}, 3: {"elsewhere.go"}},
		adopt: &adoptionSource{prs: map[int]*github.PullRequest{}, reads: map[int]int{}, errs: map[int]error{}}}
	fixture.fork = fork
	if fork {
		cfg.Forks = map[string]string{"acme/app": "example/app"}
	}
	cfg.Limits.Release, cfg.Limits.Review = 4, 4
	var err error
	fixture.engine, err = flow.NewEngine(ctx, cfg, store.NewMemory(), func() time.Time { return fixture.now })
	if err != nil {
		t.Fatal(err)
	}
	check := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
	for number := 1; number <= 3; number++ {
		item := fmt.Sprintf("I%d", number)
		id, branch := item+".1", "feature-"+item
		snap := &github.Snapshot{Repo: "acme/app", Number: number, HeadSHA: "head", ChangedFiles: intp(1), State: github.PROpen,
			HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN",
			Reviews: []github.Review{{ID: "review", Author: "rev", State: github.ReviewApproved, CommitSHA: "head", SubmittedAt: fixture.now}}}
		fixture.snaps[number], fixture.branch["acme/app "+branch] = snap, snap
		if adopt && number > 1 {
			headRepo := snap.Repo
			if fork {
				headRepo = "example/app"
			}
			check(fixture.engine.AdoptPR(ctx, "github", "", flow.Adoption{Repo: snap.Repo, HeadRepo: headRepo, Branch: branch, Number: number,
				HeadSHA: snap.HeadSHA, Author: "pat", Title: item}))
			delete(fixture.branch, "acme/app "+branch)
		} else {
			check(fixture.engine.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-" + item, Title: item, Owner: "pat",
				PredictedTier: intp(1), Slices: []flow.SliceSpec{{Title: item, Repo: "acme/app", Approvers: []string{"rev"}}}}}))
			check(fixture.engine.StartPlan(ctx, "pat", "", "", item))
			if sibling && (number == 1 || slices.Contains(siblingItems, number)) {
				check(fixture.engine.ProposePlan(ctx, "runner", "", item, []flow.SliceSpec{{Title: item, Repo: "acme/app", Approvers: []string{"rev"}}, {Title: "sibling", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
			}
			check(fixture.engine.ApprovePlan(ctx, "pat", "", item, nil))
			result, err := fixture.engine.Claim(ctx, "runner", "", "runner", "", id)
			check(result, err)
			claimed, ok := flow.ClaimFrom(result)
			if !ok {
				t.Fatalf("did not claim %s", id)
			}
			check(fixture.engine.Submit(ctx, "runner", "", claimed.RunID, branch))
			check(fixture.engine.PROpened(ctx, "github", "", id, snap.Repo, number, snap.HeadSHA))
		}
		check(fixture.engine.ChecksCompleted(ctx, "github", "", id, snap.HeadSHA, true))
		check(fixture.engine.ReadyForReview(ctx, "github", "", id))
		check(fixture.engine.PRApprovedWith(ctx, "github", "", id, snap.HeadSHA, "rev", "User", true))
	}
	on, timeout := true, "1m"
	check(fixture.engine.SetMergeSettings(ctx, "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on, HoldTimeout: &timeout}))
	tracker := api.Handler(fixture.engine)
	fixture.poller = github.Poller{Source: fixture.branch, Adopt: fixture.adopt, Reviews: settledReviews(fixture.snaps[2]),
		MergeFiles: mergePathsFunc(func(repo string, number int, head string, count int) ([]string, bool, error) {
			fixture.reads[number]++
			if repo != fixture.snaps[number].Repo || head != fixture.snaps[number].HeadSHA || count != *fixture.snaps[number].ChangedFiles {
				t.Fatalf("unexpected file read %s#%d/%s (%d)", repo, number, head, count)
			}
			return fixture.paths[number], false, nil
		}), Client: &api.Client{BaseURL: "http://tracker.example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if event, ok := strings.CutPrefix(r.URL.Path, "/v1/github/"); ok && (event == "merge-ready" || event == "merge-hold" || event == "merge-hold-lifted") {
				var req api.GitHubRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				fixture.writes = append(fixture.writes, github.Action{Event: event, Request: req, RequestID: r.Header.Get(api.HeaderRequestID)})
				if fixture.beforeWrite != nil {
					fixture.beforeWrite(event)
				}
				if fixture.reject[event] {
					http.Error(w, "write rejected", http.StatusServiceUnavailable)
					return
				}
				body, _ := json.Marshal(req)
				r = r.Clone(r.Context())
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			if r.URL.Path == "/v1/board" && fixture.board != nil {
				response, err := (handlerTransport{tracker}).RoundTrip(r)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				var board api.Board
				if err := json.NewDecoder(response.Body).Decode(&board); err != nil {
					t.Fatal(err)
				}
				fixture.board(&board)
				_ = json.NewEncoder(w).Encode(board)
				return
			}
			tracker.ServeHTTP(w, r)
		})}}}}
	return fixture
}

func (fixture *mergeHoldPollFixture) view(id string) flow.Slice {
	var sl flow.Slice
	fixture.engine.View(func(s *flow.State) { sl = s.SliceView(id) })
	return sl
}

func (fixture *mergeHoldPollFixture) run(t *testing.T, target string) github.PollResult {
	t.Helper()
	fixture.writes = nil
	fixture.adopt.prs = map[int]*github.PullRequest{}
	for number, snap := range fixture.snaps {
		if snap != nil {
			pr := &github.PullRequest{Snapshot: *snap}
			if fixture.fork {
				pr.HeadRepo, pr.HeadRef = "example/app", fmt.Sprintf("feature-I%d", number)
			}
			if fixture.adjustPR != nil {
				fixture.adjustPR(number, pr)
			}
			fixture.adopt.prs[number] = pr
		}
	}
	var res github.PollResult
	var err error
	if target == "" {
		res, err = fixture.poller.Once(t.Context())
	} else {
		res, err = fixture.poller.Follow(t.Context(), target)
	}
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (fixture *mergeHoldPollFixture) openAsk(t *testing.T) string {
	t.Helper()
	result, err := fixture.engine.MergeReadiness(t.Context(), "github", "seed-ready", "I2.1", "acme/app", 2, "head", "", true, "")
	must(t, result, err)
	if ask := fixture.view("I2.1").MergeAsk; ask != nil {
		return ask.ID
	}
	t.Fatal("fixture did not open ask")
	return ""
}

func TestPollMergeHoldOverlapAndDisjoint(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		for _, conflict := range []string{"dirty", "tracker rework"} {
			t.Run(method+"/"+conflict, func(t *testing.T) {
				fixture := newMergeHoldPollWithAdoption(t, method == "follow")
				ask := fixture.openAsk(t)
				if conflict == "dirty" {
					fixture.snaps[1].MergeState = "DIRTY"
				} else {
					result, err := fixture.engine.PRRework(t.Context(), "github", "", "I1.1", "head", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{})
					must(t, result, err)
				}
				target := ""
				if method == "follow" {
					target = "I2.1"
				}
				res := fixture.run(t, target)
				if sl := fixture.view("I2.1"); res.MergeHolds != 1 || len(res.Errors) != 0 || sl.MergeHold == nil || sl.MergeHold.WaitsOnPR != 1 || sl.MergeAsk != nil || sl.LastMergeAskID != ask {
					t.Fatalf("overlapping PR: %+v; errors=%v", sl, res.Errors)
				}
				if method == "follow" {
					res = fixture.run(t, "I3.1")
				} else if fixture.reads[1] != 1 {
					t.Fatalf("successful paths should be cached for this round: %v", fixture.reads)
				}
				if sl := fixture.view("I3.1"); res.MergeHolds != 1 || len(res.Errors) != 0 || sl.MergeHold != nil || sl.MergeAsk == nil {
					t.Fatalf("disjoint PR: %+v; errors=%v", sl, res.Errors)
				}
			})
		}
	}
}

func TestPollMergeHoldDroppedBlocker(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		t.Run(method, func(t *testing.T) {
			fixture := newMergeHoldPollWithSibling(t, method == "follow", false, true)
			ask := fixture.openAsk(t)
			fixture.snaps[1].MergeState = "DIRTY"
			result, err := fixture.engine.DropSlice(t.Context(), "pat", "", "I1.1", "")
			must(t, result, err)
			target := ""
			if method == "follow" {
				target = "I2.1"
			}
			res := fixture.run(t, target)
			if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.MergeHold != nil || sl.MergeAsk == nil || sl.MergeAsk.ID != ask {
				t.Fatalf("dropped PR blocked newer PR: %+v; errors=%v", sl, res.Errors)
			}
		})
	}
}

func TestPollLeavesDroppedPRUntouched(t *testing.T) {
	fixture := newMergeHoldPollWithSibling(t, false, false, true, 2)
	fixture.snaps[1].MergeState = "DIRTY"
	result, err := fixture.engine.DropSlice(t.Context(), "pat", "", "I2.1", "")
	must(t, result, err)
	before := fixture.view("I2.1")
	fixture.engine.View(func(st *flow.State) {
		if st.Items["I2"].Status != flow.ItemExecuting || st.Slices["I2.2"].Status != flow.SliceQueued {
			t.Fatal("dropped PR needs a live sibling")
		}
	})
	res := fixture.run(t, "")
	if len(res.Errors) != 0 || fixture.reads[2] != 0 || fixture.view("I2.1").MergeHold != nil {
		t.Fatal(res, fixture.reads)
	}
	for _, action := range fixture.writes {
		if action.Request.SliceID == before.ID || action.Request.Number == before.PR.Number {
			t.Fatal("wrote action for dropped PR", action)
		}
	}
	if sl := fixture.view("I2.1"); sl.Status != flow.SliceDropped || sl.PR == nil || sl.PR.Number != before.PR.Number {
		t.Fatal(sl)
	}
}

func TestPollMergeHoldWithdrawsOpenAsk(t *testing.T) {
	for _, reason := range []string{"missing source", "missing count", "truncated", "old head changed", "new head changed", "unknown", "missing merge state", "missing mergeability", "read failed", "wrong identity", "hold write failed", "both writes failed"} {
		t.Run(reason, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			ask := fixture.openAsk(t)
			fixture.snaps[1].MergeState = "DIRTY"
			hold := true
			switch reason {
			case "missing source":
				fixture.poller.MergeFiles = nil
			case "missing count":
				fixture.snaps[2].ChangedFiles = nil
			case "truncated", "old head changed", "new head changed":
				fixture.poller.MergeFiles = mergePathsFunc(func(_ string, number int, _ string, _ int) ([]string, bool, error) {
					if reason == "truncated" {
						return fixture.paths[number], true, nil
					}
					if (reason == "old head changed" && number == 1) || (reason == "new head changed" && number == 2) {
						return []string{"incorrect.go"}, false, errors.New("head changed between files and metadata")
					}
					return fixture.paths[number], false, nil
				})
			case "unknown":
				fixture.snaps[1].MergeState = "UNKNOWN"
			case "missing merge state":
				fixture.snaps[1].MergeState = ""
			case "missing mergeability":
				fixture.snaps[1].MergeState, fixture.snaps[1].Mergeable = "CLEAN", ""
			case "read failed":
				fixture.adopt.errs[1] = errors.New("PR observation failed")
			case "wrong identity":
				fixture.snaps[1].Number = 20
			case "hold write failed", "both writes failed":
				hold, fixture.reject["merge-hold"] = false, true
				fixture.reject["merge-ready"] = reason == "both writes failed"
			}
			res := fixture.run(t, "I2.1")
			sl := fixture.view("I2.1")
			if (sl.MergeHold != nil) != hold || (res.MergeHolds == 1) != hold || (sl.MergeAsk != nil) != (reason == "both writes failed") || sl.LastMergeAskID != ask {
				t.Fatalf("state does not match outcome: hold=%+v ask=%+v errors=%v count=%d", sl.MergeHold, sl.MergeAsk, res.Errors, res.MergeHolds)
			}
			withdrawn := false
			for _, write := range fixture.writes {
				if write.Event == "merge-ready" {
					if write.Request.Success || write.RequestID != "github:I2.1:acme/app#2:merge-unready:"+ask {
						t.Fatalf("unexpected readiness write: %+v", write)
					}
					withdrawn = true
				}
			}
			if withdrawn == hold || (reason == "both writes failed" && len(res.Errors) != 2) {
				t.Fatalf("wrong withdrawal path: writes=%+v errors=%v", fixture.writes, res.Errors)
			}
			if reason == "both writes failed" {
				clear(fixture.reject)
				res = fixture.run(t, "I2.1")
				if sl := fixture.view("I2.1"); res.MergeHolds != 1 || len(res.Errors) != 0 || sl.MergeAsk != nil {
					t.Fatalf("retry did not withdraw ask: %+v, %v", sl, res.Errors)
				}
			}
		})
	}
}

func TestPollMergeHoldLiftAndBypass(t *testing.T) {
	for _, transition := range []string{"merged", "merged and branch reused", "closed", "closed and branch reused", "closed and branch reused in Follow", "open and branch reused", "resolved", "disjoint", "disabled", "timeout", "released", "truncated paths timeout", "truncated paths released", "dropped fixture", "unknown", "missing merge state", "read failed", "wrong identity", "failed paths"} {
		t.Run(transition, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			if strings.HasPrefix(transition, "truncated paths") {
				fixture.snaps[1].ChangedFiles = intp(301)
				fixture.poller.MergeFiles = mergePathsFunc(func(_ string, number int, _ string, count int) ([]string, bool, error) {
					if count > 300 {
						return nil, true, nil
					}
					return fixture.paths[number], false, nil
				})
			}
			if res := fixture.run(t, "I2.1"); res.MergeHolds != 1 || len(res.Errors) != 0 {
				t.Fatalf("initial hold: %+v", res)
			}
			target := ""
			if strings.HasPrefix(transition, "truncated paths") {
				target = "I2.1"
			}
			bypass, staysHeld := false, false
			if strings.Contains(transition, "branch reused") {
				fixture.now = fixture.now.Add(time.Second)
				fixture.branch["acme/app feature-I1"] = &github.Snapshot{Repo: "acme/app", Number: 99, HeadSHA: "replacement", State: github.PROpen}
				fixture.adopt.reads[1] = 0
			}
			switch transition {
			case "merged", "merged and branch reused":
				fixture.snaps[1].State, fixture.snaps[1].MergedBy = github.PRMerged, "rev"
			case "closed", "closed and branch reused", "closed and branch reused in Follow":
				fixture.snaps[1].State = github.PRClosed
				if strings.HasSuffix(transition, "in Follow") {
					target = "I2.1"
				}
			case "open and branch reused":
				staysHeld = true
			case "resolved":
				fixture.snaps[1].MergeState = "CLEAN"
			case "disjoint":
				fixture.paths[1] = []string{"different.go"}
			case "disabled":
				off := false
				res, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &off})
				must(t, res, err)
			case "timeout", "truncated paths timeout":
				fixture.now = fixture.now.Add(time.Minute)
				res, err := fixture.engine.Tick(t.Context())
				must(t, res, err)
				bypass = true
			case "released", "truncated paths released":
				res, err := fixture.engine.ReleaseMergeHold(t.Context(), "operator", "", "I2.1")
				must(t, res, err)
				bypass = true
			case "dropped fixture":
				fixture.board = func(board *api.Board) {
					for index := range board.Items {
						if board.Items[index].ID == "I1" {
							board.Items[index].Status = flow.ItemDropped
						}
					}
				}
				target = "I2.1"
			case "unknown":
				fixture.snaps[1].MergeState, staysHeld = "UNKNOWN", true
			case "missing merge state":
				fixture.snaps[1].MergeState, staysHeld = "", true
			case "read failed":
				fixture.adopt.errs[1], target, staysHeld = errors.New("PR observation failed"), "I2.1", true
			case "wrong identity":
				fixture.snaps[1].Number, target, staysHeld = 20, "I2.1", true
			case "failed paths":
				fixture.poller.MergeFiles = mergePathsFunc(func(string, int, string, int) ([]string, bool, error) {
					return []string{"unverified.go"}, false, errors.New("head changed")
				})
				staysHeld = true
			}
			res := fixture.run(t, target)
			if sl := fixture.view("I2.1"); (sl.MergeHold != nil) != staysHeld || (sl.MergeAsk == nil) != staysHeld {
				t.Fatalf("merge state after %s: hold=%+v ask=%+v errors=%v", transition, sl.MergeHold, sl.MergeAsk, res.Errors)
			}
			for _, write := range fixture.writes {
				if staysHeld && write.Event == "merge-ready" && write.Request.SliceID == "I2.1" && write.Request.Success {
					t.Fatalf("posted readiness for held slice: %+v", write)
				}
			}
			if !staysHeld && (res.MergeHolds != 0 || len(res.Errors) != 0) {
				t.Fatalf("hold did not lift after %s: %+v", transition, res)
			}
			if strings.Contains(transition, "branch reused") {
				blocker := fixture.view("I1.1")
				want := 1
				if transition == "closed and branch reused" {
					want = 99
				}
				if fixture.adopt.reads[1] != 1 || blocker.PR.Number != want || (transition == "merged and branch reused" && blocker.Status != flow.SliceMerged) {
					t.Fatalf("wrong recorded PR after %s: PR=%+v status=%s identity reads=%v", transition, blocker.PR, blocker.Status, fixture.adopt.reads)
				}
			}
			if transition == "disjoint" {
				fixture.paths[1] = []string{"old.go"}
				res = fixture.run(t, "I2.1")
				if sl := fixture.view("I2.1"); res.MergeHolds != 1 || len(res.Errors) != 0 || sl.MergeHold == nil || sl.MergeAsk != nil {
					t.Fatalf("ordinary lift did not allow recurrence: %+v, %v", sl, res.Errors)
				}
			}
			if bypass {
				snap := fixture.snaps[2]
				snap.HeadSHA, snap.Reviews[0].CommitSHA = "next", "next"
				ctx := t.Context()
				check := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
				check(fixture.engine.PROpened(ctx, "github", "", "I2.1", snap.Repo, snap.Number, snap.HeadSHA))
				check(fixture.engine.ChecksCompleted(ctx, "github", "", "I2.1", snap.HeadSHA, true))
				check(fixture.engine.ReadyForReview(ctx, "github", "", "I2.1"))
				check(fixture.engine.PRApproved(ctx, "github", "", "I2.1", snap.HeadSHA, "rev"))
				res = fixture.run(t, "I2.1")
				expired := strings.Contains(transition, "timeout")
				if sl := fixture.view("I2.1"); len(res.Errors) != 0 || (sl.MergeHold == nil) != expired || (sl.MergeAsk != nil) != expired {
					t.Fatalf("new head did not hold again: %+v; %v", sl, res.Errors)
				}
			}
		})
	}
}

func TestPollMergeHoldRechecksReadinessAfterSettingsChange(t *testing.T) {
	fixture := newMergeHoldPoll(t)
	ask := fixture.openAsk(t)
	fixture.snaps[1].MergeState = "DIRTY"
	boardReads := 0
	fixture.board = func(board *api.Board) {
		boardReads++
		if boardReads == 3 {
			for index := range board.Workstreams {
				board.Workstreams[index].Merge.LandOlderFirst = false
			}
		}
	}
	res := fixture.run(t, "I2.1")
	if len(res.Errors) != 0 || len(fixture.writes) != 1 || fixture.writes[0].Event != "merge-ready" ||
		fixture.writes[0].Request.Success || fixture.writes[0].Request.AfterAskID != ask || fixture.view("I2.1").MergeAsk != nil {
		t.Fatalf("expected withdrawal after older-first was re-enabled: writes=%+v errors=%v", fixture.writes, res.Errors)
	}
}

func TestPollMergeHoldDoesNotCacheUnusablePaths(t *testing.T) {
	for _, test := range []struct {
		name      string
		truncated bool
		err       error
	}{
		{name: "truncated", truncated: true},
		{name: "head changed", err: errors.New("head changed during pagination")},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.poller.MergeFiles = mergePathsFunc(func(_ string, number int, _ string, _ int) ([]string, bool, error) {
				fixture.reads[number]++
				if number == 1 && fixture.reads[number] == 1 {
					return []string{"elsewhere.go"}, test.truncated, test.err
				}
				return fixture.paths[number], false, nil
			})
			res := fixture.run(t, "")
			held, disjoint := fixture.view("I2.1"), fixture.view("I3.1")
			if res.MergeHolds != 1 || fixture.reads[1] != 2 || held.MergeHold == nil || held.MergeAsk != nil || disjoint.MergeAsk == nil {
				t.Fatalf("unusable evidence was accepted or reused: holds=%d, reads=%v, held=%+v, disjoint=%+v, errors=%v",
					res.MergeHolds, fixture.reads, held, disjoint, res.Errors)
			}
		})
	}
}

func TestPollMergeHoldBypassRejectsStaleTargetHead(t *testing.T) {
	for _, cause := range []error{github.ErrMergeHeadUnverified, errors.New("unclassified source failure")} {
		t.Run(cause.Error(), func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.run(t, "I2.1")
			result, err := fixture.engine.ReleaseMergeHold(t.Context(), "operator", "", "I2.1")
			must(t, result, err)
			fixture.run(t, "I2.1")
			if fixture.view("I2.1").MergeAsk == nil {
				t.Fatal("expected a merge ask after release")
			}
			fixture.poller.MergeFiles = mergePathsFunc(func(_ string, number int, _ string, _ int) ([]string, bool, error) {
				if number == 2 {
					return fixture.paths[number], false, cause
				}
				return fixture.paths[number], false, nil
			})
			res := fixture.run(t, "I2.1")
			if sl := fixture.view("I2.1"); len(res.Errors) != 1 || sl.MergeHold != nil || sl.MergeAsk != nil {
				t.Fatalf("stale target head did not withdraw the ask on the bypassed head: %+v, %v", sl.MergeAsk, res.Errors)
			}
			for _, write := range fixture.writes {
				if write.Event == "merge-ready" && write.Request.Success {
					t.Fatal("published readiness for a stale head")
				}
			}
		})
	}
}

func TestPollMergeHoldBypassAllowsUnavailablePaths(t *testing.T) {
	for _, transition := range []string{"release", "timeout"} {
		t.Run(transition, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "UNKNOWN"
			res := fixture.run(t, "I2.1")
			if sl := fixture.view("I2.1"); res.MergeHolds != 1 || sl.MergeHold == nil || sl.MergeHold.WaitsOnPR != 1 {
				t.Fatalf("uncertainty must have a visible hold: %+v", sl)
			}
			if transition == "release" {
				result, err := fixture.engine.ReleaseMergeHold(t.Context(), "operator", "", "I2.1")
				must(t, result, err)
			} else {
				fixture.now = fixture.now.Add(time.Minute)
				result, err := fixture.engine.Tick(t.Context())
				must(t, result, err)
			}
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.poller.MergeFiles = mergePathsFunc(func(_ string, _ int, _ string, _ int) ([]string, bool, error) {
				return nil, false, github.ErrMergePathsUnavailable
			})
			for range 2 {
				res = fixture.run(t, "I2.1")
				if sl := fixture.view("I2.1"); res.MergeHolds != 0 || sl.MergeAsk == nil {
					t.Fatalf("path-only failure defeated bypass: %+v, %v", sl, res.Errors)
				}
			}
		})
	}
}

func TestPollMergeHoldLiftAtDeadline(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprint("pending=", pending), func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.run(t, "I2.1")
			deadline := fixture.view("I2.1").MergeHold.ExpiresAt
			if pending {
				snap := fixture.snaps[2]
				snap.HeadSHA, snap.Reviews[0].CommitSHA = "updated", "updated"
				check := func(result flow.Result, err error) { t.Helper(); must(t, result, err) }
				check(fixture.engine.PROpened(t.Context(), "github", "", "I2.1", snap.Repo, snap.Number, snap.HeadSHA))
				check(fixture.engine.ChecksCompleted(t.Context(), "github", "", "I2.1", snap.HeadSHA, true))
				check(fixture.engine.ReadyForReview(t.Context(), "github", "", "I2.1"))
				check(fixture.engine.PRApproved(t.Context(), "github", "", "I2.1", snap.HeadSHA, "rev"))
			}
			fixture.snaps[1].MergeState = "CLEAN"
			fixture.beforeWrite = func(event string) {
				if event == "merge-hold-lifted" {
					fixture.now = deadline
				}
			}
			res := fixture.run(t, "I2.1")
			if sl := fixture.view("I2.1"); len(res.Errors) != 0 || res.MergeHolds != 0 || sl.MergeHoldRecheck || sl.MergeAsk == nil || sl.MergeHoldBypassHead != sl.PR.HeadSHA {
				t.Fatalf("lift at deadline failed: %+v, %v", sl, res.Errors)
			}
		})
	}
}

func TestPollMergeHoldTerminalWithoutObservations(t *testing.T) {
	for _, terminal := range []string{"done", "dropped", "merged"} {
		t.Run(terminal, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.run(t, "I2.1")
			fixture.board = func(board *api.Board) {
				for index := range board.Slices {
					board.Slices[index].Branch = ""
					if terminal == "merged" && board.Slices[index].ID == "I2.1" {
						board.Slices[index].Status = flow.SliceMerged
					}
				}
				for index := range board.Items {
					if board.Items[index].ID == "I2" && terminal != "merged" {
						board.Items[index].Status = flow.ItemStatus(terminal)
					}
				}
			}
			res := fixture.run(t, "")
			if sl := fixture.view("I2.1"); res.MergeHolds != 0 || len(res.Errors) != 0 || sl.MergeHold != nil || len(res.Coverage) != 0 {
				t.Fatalf("terminal hold not cleared: %+v, %+v", sl, res)
			}
		})
	}
}

func TestPollMergeHoldPersistentUncertaintyTimesOut(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		t.Run(method, func(t *testing.T) {
			fixture := newMergeHoldPollWithAdoption(t, method == "follow")
			ask := fixture.openAsk(t)
			fixture.snaps[1].MergeState = "UNKNOWN"
			target := ""
			if method == "follow" {
				target = "I2.1"
			}
			fixture.run(t, target)
			first := fixture.view("I2.1")
			if first.MergeHold == nil || first.MergeHold.WaitsOnPR != 1 || first.MergeAsk != nil || first.LastMergeAskID != ask {
				t.Fatalf("uncertainty should close the ask with a visible hold: %+v", first)
			}
			fixture.now = fixture.now.Add(30 * time.Second)
			fixture.run(t, target)
			if current := fixture.view("I2.1").MergeHold; current == nil || current.ExpiresAt != first.MergeHold.ExpiresAt {
				t.Fatalf("uncertainty reset the deadline: %+v", current)
			}
			fixture.now = fixture.now.Add(30 * time.Second)
			fixture.run(t, target)
			if current := fixture.view("I2.1"); current.MergeHold != nil || current.MergeAsk == nil {
				t.Fatalf("persistent uncertainty defeated the timeout: %+v", current)
			}
		})
	}
}

func TestPollMergeHoldReplacementWithdrawsHumanReview(t *testing.T) {
	fixture := newReviewPollFixture(t, []string{"ai"}, nil)
	on := true
	result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{LandOlderFirst: &on})
	must(t, result, err)
	_, _, before := fixture.poll()
	if before.Status != flow.SliceInReview || len(before.ReviewAsks) != 1 {
		t.Fatalf("expected an open review ask: %+v", before)
	}
	lookup := &reviewHoldLookup{t: t, pr: &github.PullRequest{Snapshot: github.Snapshot{
		Repo: before.PR.Repo, Number: before.PR.Number, HeadSHA: before.PR.HeadSHA, State: github.PRClosed,
	}}}
	fixture.poller.Adopt = lookup
	fixture.number, fixture.head, fixture.activityHead = 8, "head-b", "head-b"
	res, _, after := fixture.poll()
	if lookup.reads != 1 || len(res.Errors) != 0 || after.PR.Number != 8 || len(after.ReviewAsks) != 0 {
		t.Fatalf("replacement did not reconcile and withdraw review ask: %+v; %+v", res, after)
	}
}

func TestPollMergeHoldKeepsOldestAndLifetime(t *testing.T) {
	for _, departure := range []string{"resolved", "closed", "merged"} {
		t.Run(departure, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState, fixture.snaps[2].MergeState = "DIRTY", "DIRTY"
			fixture.paths[3] = []string{"old.go"}
			fixture.run(t, "I3.1")
			first := fixture.view("I3.1").MergeHold
			if first == nil || first.WaitsOnPR != 1 {
				t.Fatalf("did not select oldest PR by number on tie: %+v", first)
			}
			target := "I3.1"
			switch departure {
			case "resolved":
				fixture.snaps[1].MergeState = "CLEAN"
			case "closed":
				fixture.snaps[1].State = github.PRClosed
			case "merged":
				fixture.snaps[1].State, fixture.snaps[1].MergedBy = github.PRMerged, "rev"
				target = ""
			}
			fixture.now = fixture.now.Add(30 * time.Second)
			res := fixture.run(t, target)
			sl := fixture.view("I3.1")
			if res.MergeHolds != 1 || len(res.Errors) != 0 || sl.MergeAsk != nil || sl.MergeHold == nil || sl.MergeHold.WaitsOnPR != 2 ||
				!sl.MergeHold.HeldAt.Equal(first.HeldAt) || !sl.MergeHold.ExpiresAt.Equal(first.ExpiresAt) {
				t.Fatalf("blocker shift reset lifetime or opened ask: initial=%+v current=%+v errors=%v", first, sl.MergeHold, res.Errors)
			}
			for _, write := range fixture.writes {
				if write.Event == "merge-ready" && write.Request.SliceID == sl.ID && write.Request.Success {
					t.Fatal("posted readiness during blocker handoff")
				}
			}
		})
	}
}

func TestPollMergeHoldDoesNotCompareAcrossScopes(t *testing.T) {
	for _, scope := range []string{"workstream", "repository"} {
		t.Run(scope, func(t *testing.T) {
			fixture := newMergeHoldPoll(t)
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.board = func(board *api.Board) {
				for index := range board.Slices {
					if sl := &board.Slices[index]; sl.ID == "I1.1" {
						if scope == "workstream" {
							sl.Workstream = "other"
						} else {
							sl.PR.Repo = "acme/other"
						}
					}
				}
			}
			res := fixture.run(t, "I2.1")
			if res.MergeHolds != 0 || len(res.Errors) != 0 || fixture.view("I2.1").MergeAsk == nil || fixture.adopt.reads[1] != 0 {
				t.Fatalf("out-of-scope PR affected the merge: holds=%d, errors=%v, reads=%v", res.MergeHolds, res.Errors, fixture.adopt.reads)
			}
		})
	}
}

func TestPollForkMergeHoldOrdering(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		t.Run(method, func(t *testing.T) {
			fixture := newMergeHoldPollWithFork(t, method == "follow", true)
			source := &forkDiscoverySource{}
			fixture.poller.Source = source
			ask := fixture.openAsk(t)
			fixture.snaps[1].MergeState = "DIRTY"
			target := ""
			if method == "follow" {
				target = "I2.1"
			}
			res := fixture.run(t, target)
			if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.MergeHold == nil || sl.MergeHold.WaitsOnPR != 1 || sl.MergeAsk != nil || sl.LastMergeAskID != ask {
				t.Fatalf("fork overlap did not withdraw readiness: %+v; %v", sl, res.Errors)
			}
			if method == "follow" {
				res = fixture.run(t, "I3.1")
			}
			if sl := fixture.view("I3.1"); len(res.Errors) != 0 || sl.MergeHold != nil || sl.MergeAsk == nil {
				t.Fatalf("disjoint fork blocked: %+v; %v", sl, res.Errors)
			}
			fixture.paths[2] = []string{"separate.go"}
			res = fixture.run(t, target)
			if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.MergeHold != nil || sl.MergeAsk == nil || sl.MergeAsk.ID == ask {
				t.Fatalf("disjoint fork did not lift hold: %+v; %v", sl, res.Errors)
			}
			if len(source.legacy) != 0 || len(source.discovered) != 0 || len(source.forkReads) != 0 {
				t.Fatalf("recorded fork used branch lookup: %+v", source)
			}
		})
	}
}

func TestPollForkMergeHoldBlockerIdentity(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		for _, mode := range []string{"wrong number", "wrong upstream", "foreign URL closed", "foreign URL merged", "wrong fork", "wrong branch", "missing head repo", "missing head branch", "missing PR", "read error", "closed", "merged"} {
			t.Run(method+"/"+mode, func(t *testing.T) {
				fixture := newMergeHoldPollWithFork(t, false, true)
				source := &forkDiscoverySource{}
				fixture.poller.Source = source
				fixture.snaps[1].MergeState = "DIRTY"
				target := ""
				if method == "follow" {
					target = "I2.1"
				}
				fixture.run(t, target)
				if fixture.view("I2.1").MergeHold == nil {
					t.Fatal("expected initial hold")
				}
				reads := fixture.adopt.reads[1]
				fixture.adjustPR = func(number int, pr *github.PullRequest) {
					if number != 1 {
						return
					}
					// Invalid ended observations must not establish that a blocker departed.
					pr.State = github.PRClosed
					switch mode {
					case "wrong number":
						pr.Number = 20
					case "wrong upstream":
						pr.Repo = "other/app"
					case "foreign URL closed", "foreign URL merged":
						pr.URL = "https://github.com/other/app/pull/1"
						if mode == "foreign URL merged" {
							pr.State, pr.MergedBy = github.PRMerged, "pat"
						}
					case "wrong fork":
						pr.HeadRepo = "other/app"
					case "wrong branch":
						pr.HeadRef = "other-branch"
					case "missing head repo":
						pr.HeadRepo = ""
					case "missing head branch":
						pr.HeadRef = ""
					case "merged":
						pr.State, pr.MergedBy = github.PRMerged, "pat"
					}
				}
				if mode == "missing PR" {
					delete(fixture.snaps, 1)
				}
				if mode == "read error" {
					fixture.adopt.errs[1] = errors.New("detail unavailable")
				}
				res := fixture.run(t, target)
				ended := mode == "closed" || mode == "merged"
				if sl := fixture.view("I2.1"); ended && (sl.MergeHold != nil || sl.MergeAsk == nil) || !ended && (sl.MergeHold == nil || sl.MergeAsk != nil) {
					t.Fatalf("blocker identity not respected: %+v; %v", sl, res.Errors)
				}
				if fixture.adopt.reads[1] != reads+1 || len(source.legacy) != 0 || len(source.discovered) != 0 {
					t.Fatalf("blocker re-read or legacy lookup: reads=%v, source=%+v", fixture.adopt.reads, source)
				}
				if !ended {
					for _, action := range res.Recorded {
						if action.Event == "merged" || action.Event == "approved" || action.Event == "merge-hold-lifted" || action.Event == "merge-ready" && action.Request.Success {
							t.Fatalf("invalid blocker permitted fact: %+v", action)
						}
					}
				}
			})
		}
	}
}

func TestPollForkMergeHoldRecordedReworkMerge(t *testing.T) {
	for _, state := range []string{"queued", "stalled", "running"} {
		t.Run(state, func(t *testing.T) {
			fixture := newMergeHoldPollWithFork(t, false, true)
			result, err := fixture.engine.PRRework(t.Context(), "github", "", "I1.1", "head", flow.ResumeConflictsWithBase, "", flow.ReworkOutcome{})
			must(t, result, err)
			if state != "queued" {
				result, err = fixture.engine.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
				must(t, result, err)
				claim, ok := flow.ClaimFrom(result)
				if !ok {
					t.Fatal(result)
				}
				if state == "stalled" {
					result, err = fixture.engine.ReleaseRun(t.Context(), "runner", "", claim.RunID)
					must(t, result, err)
				}
			}
			source := &forkDiscoverySource{pr: &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 20, State: github.PROpen}, HeadRepo: "example/app", HeadRef: "feature-I1"}}
			fixture.poller.Source = source
			fixture.snaps[1].State, fixture.snaps[1].MergedBy, fixture.snaps[1].MergedAt = github.PRMerged, "pat", fixture.now
			res := fixture.run(t, "I1.1")
			if sl := fixture.view("I1.1"); len(res.Errors) != 0 || sl.Status != flow.SliceMerged || sl.PR.Number != 1 || fixture.adopt.reads[1] != 1 || len(source.forkReads) != 0 || len(source.legacy) != 0 {
				t.Fatalf("recorded rework merge lost to branch reuse: %+v; %+v", sl, res)
			}
		})
	}
}

func TestPollForkMergeHoldReplacementReadiness(t *testing.T) {
	fixture := newMergeHoldPollWithFork(t, false, true)
	source := &forkDiscoverySource{}
	fixture.poller.Source = source
	fixture.snaps[1].MergeState = "DIRTY"
	fixture.run(t, "I2.1")
	if fixture.view("I2.1").MergeHold == nil {
		t.Fatal("expected initial hold")
	}
	fixture.now = fixture.now.Add(time.Minute)
	fixture.snaps[2].State = github.PRClosed
	replacement := *fixture.snaps[2]
	replacement.Number, replacement.HeadSHA, replacement.State = 8, "replacement", github.PROpen
	replacement.Reviews = []github.Review{{ID: "new-review", Author: "rev", State: github.ReviewApproved, CommitSHA: replacement.HeadSHA, SubmittedAt: fixture.now}}
	fixture.snaps[8], fixture.paths[8] = &replacement, []string{"old.go"}
	fixture.poller.Reviews = settledReviews(&replacement)
	fixture.adjustPR = func(number int, pr *github.PullRequest) {
		if number == 8 {
			pr.HeadRef = "feature-I2"
		}
	}
	source.pr = &github.PullRequest{Snapshot: replacement, HeadRepo: "example/app", HeadRef: "feature-I2"}
	oldReads := fixture.adopt.reads[2]
	res := fixture.run(t, "I2.1")
	if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.PR.Number != 8 || sl.MergeAsk != nil || sl.MergeHold != nil || !sl.PR.FirstSeenAt.Equal(fixture.now) {
		t.Fatalf("replacement retained old readiness or age: %+v; %+v", sl, res)
	}
	res = fixture.run(t, "I2.1")
	if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.PR.Number != 8 || sl.MergeHold == nil || sl.MergeHold.WaitsOnPR != 1 || sl.MergeAsk != nil {
		t.Fatalf("replacement bypassed ordering: %+v; %+v", sl, res)
	}
	fixture.paths[8] = []string{"separate.go"}
	res = fixture.run(t, "I2.1")
	if sl := fixture.view("I2.1"); len(res.Errors) != 0 || sl.MergeHold != nil || sl.MergeAsk == nil || sl.PR.Number != 8 {
		t.Fatalf("replacement did not earn readiness: %+v; %+v", sl, res)
	}
	if fixture.adopt.reads[2] != oldReads+1 || fixture.adopt.reads[8] != 2 || len(source.forkReads) != 1 || len(source.legacy) != 0 || len(source.discovered) != 0 {
		t.Fatalf("replacement not followed by validated number: reads=%v, source=%+v", fixture.adopt.reads, source)
	}
}

func submitForkBlockerOnNewBranch(t *testing.T, fixture *mergeHoldPollFixture) {
	t.Helper()
	fixture.snaps[1].HeadSHA, fixture.snaps[1].HeadChecks = "failed-head", github.ChecksFailure
	result, err := fixture.engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 1, "failed-head")
	must(t, result, err)
	result, err = fixture.engine.ChecksCompleted(t.Context(), "github", "", "I1.1", "failed-head", false)
	must(t, result, err)
	result, err = fixture.engine.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
	must(t, result, err)
	claim, ok := flow.ClaimFrom(result)
	if !ok {
		t.Fatal(result)
	}
	result, err = fixture.engine.Submit(t.Context(), "runner", "", claim.RunID, "new-topic")
	must(t, result, err)
}

func TestPollForkMergeHoldRetainsUnconfirmedBlocker(t *testing.T) {
	for _, mode := range []string{"missing", "new branch"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newMergeHoldPollWithFork(t, false, true)
			// Limit the board to the older blocker and its held successor.
			fixture.board = func(board *api.Board) {
				kept := board.Slices[:0]
				for _, sl := range board.Slices {
					if sl.ID != "I3.1" {
						kept = append(kept, sl)
					}
				}
				board.Slices = kept
			}
			source := &forkDiscoverySource{}
			fixture.poller.Source = source
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.run(t, "I2.1")
			if fixture.view("I2.1").MergeHold == nil {
				t.Fatal("expected initial hold")
			}
			original := fixture.snaps[1]
			firstSeen := fixture.view("I1.1").PR.FirstSeenAt
			fixture.now = fixture.now.Add(10 * time.Second)
			if mode == "missing" {
				delete(fixture.snaps, 1)
			} else {
				submitForkBlockerOnNewBranch(t, fixture)
			}
			source.pr = &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 20, State: github.PROpen, HeadSHA: "new-head"}, HeadRepo: "example/app", HeadRef: fixture.view("I1.1").Branch}
			for range 2 {
				res := fixture.run(t, "")
				older, newer := fixture.view("I1.1"), fixture.view("I2.1")
				if len(res.Errors) != 0 || older.PR.Number != 1 || !older.PR.FirstSeenAt.Equal(firstSeen) || newer.MergeHold == nil || newer.MergeHold.WaitsOnPR != 1 || newer.MergeAsk != nil {
					t.Fatalf("unconfirmed blocker replaced or hold lifted: older=%+v; newer=%+v; %+v", older, newer, res)
				}
				if len(source.forkReads) != 0 {
					t.Fatalf("unconfirmed blocker triggered replacement lookup: %+v", source)
				}
			}
			// Only a confirmed closure permits the identity and age to change.
			fixture.snaps[1] = original
			original.State = github.PRClosed
			fixture.snaps[20] = &source.pr.Snapshot
			fixture.poller.Reviews = &adoptionReviews{source: fixture.adopt}
			res := fixture.run(t, "")
			older, newer := fixture.view("I1.1"), fixture.view("I2.1")
			if len(res.Errors) != 0 || older.PR.Number != 20 || !older.PR.FirstSeenAt.Equal(fixture.now) || newer.MergeHold != nil || newer.MergeAsk == nil || len(source.forkReads) != 1 || len(source.legacy) != 0 || len(source.discovered) != 0 {
				t.Fatalf("confirmed closure did not allow replacement: older=%+v; newer=%+v; %+v", older, newer, res)
			}
		})
	}
}

func TestPollForkMergeHoldBlockerAfterBranchChange(t *testing.T) {
	for _, mode := range []string{"open", "closed", "merged", "wrong fork", "missing head"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newMergeHoldPollWithFork(t, false, true)
			source := &forkDiscoverySource{}
			fixture.poller.Source = source
			fixture.snaps[1].MergeState = "DIRTY"
			fixture.run(t, "I2.1")
			if fixture.view("I2.1").MergeHold == nil {
				t.Fatal("expected initial hold")
			}
			submitForkBlockerOnNewBranch(t, fixture)
			reads := fixture.adopt.reads[1]
			switch mode {
			case "closed", "wrong fork", "missing head":
				fixture.snaps[1].State = github.PRClosed
			case "merged":
				fixture.snaps[1].State = github.PRMerged
			}
			fixture.adjustPR = func(number int, pr *github.PullRequest) {
				if number == 1 {
					if mode == "wrong fork" {
						pr.HeadRepo = "other/app"
					} else if mode == "missing head" {
						pr.HeadRef = ""
					}
				}
			}
			res := fixture.run(t, "I2.1")
			ended := mode == "closed" || mode == "merged"
			if sl := fixture.view("I2.1"); ended && (sl.MergeHold != nil || sl.MergeAsk == nil) || !ended && (sl.MergeHold == nil || sl.MergeAsk != nil) {
				t.Fatalf("old-branch identity not respected: %+v; %+v", sl, res)
			}
			wantErrors := 0
			if mode == "wrong fork" || mode == "missing head" {
				wantErrors = 1
			}
			if len(res.Errors) != wantErrors || fixture.adopt.reads[1] != reads+1 || len(source.forkReads) != 0 || len(source.legacy) != 0 {
				t.Fatalf("old-branch blocker fetch failed validation: %+v; reads=%v", res, fixture.adopt.reads)
			}
		})
	}
}

func TestPollMergeHoldCancelsAutoMergeAndAllowsSameHeadReentry(t *testing.T) {
	for _, method := range []string{"once", "follow"} {
		for _, transition := range []string{"resolved", "disjoint", "released"} {
			t.Run(method+"/"+transition, func(t *testing.T) {
				reviews := &approvalReviews{fakeReviews: &fakeReviews{activity: github.Activity{
					HeadSHA: "head", Visibility: "PRIVATE", Viewer: "poller",
					ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "review", Author: github.Author{Login: "rev", Person: true}}, State: github.ReviewApproved, CommitSHA: "head"}},
				}}, write: true}
				cfg := operatedConfig()
				cfg.ApprovalVerifier = github.LiveReviews{Source: reviews}
				fixture := newMergeHoldPollWithConfig(t, cfg, false, false, false)
				fixture.poller.Reviews = reviews
				fixture.poller.Now = func() time.Time { return fixture.now }
				result, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})})
				must(t, result, err)
				target := ""
				if method == "follow" {
					target = "I2.1"
				}
				res := fixture.run(t, target)
				initial := fixture.view("I2.1")
				if len(res.Errors) != 0 || initial.AutoMergeHold == nil || initial.AutoMergeHoldAsk == nil || initial.MergeAsk != nil {
					t.Fatalf("initial auto-merge hold: %+v; errors=%v", initial, res.Errors)
				}

				fixture.snaps[1].MergeState = "DIRTY"
				res = fixture.run(t, target)
				blocked := fixture.view("I2.1")
				if len(res.Errors) != 0 || blocked.MergeHold == nil || blocked.AutoMergeHold != nil || blocked.AutoMergeHoldAsk != nil || blocked.MergeAsk != nil || blocked.AutoMergeManualHead != "" || blocked.AutoMergeHoldGen != initial.AutoMergeHoldGen+1 {
					t.Fatalf("older conflict retained auto-merge eligibility: %+v; errors=%v", blocked, res.Errors)
				}
				if method == "once" {
					if disjoint := fixture.view("I3.1"); disjoint.AutoMergeHold == nil || disjoint.MergeHold != nil {
						t.Fatalf("disjoint PR lost its auto-merge hold: %+v", disjoint)
					}
				}

				switch transition {
				case "resolved":
					fixture.snaps[1].MergeState = "CLEAN"
				case "disjoint":
					fixture.paths[1] = []string{"different.go"}
				case "released":
					result, err = fixture.engine.ReleaseMergeHold(t.Context(), "operator", "", "I2.1")
					must(t, result, err)
				}
				res = fixture.run(t, target)
				reentered := fixture.view("I2.1")
				if len(res.Errors) != 0 || reentered.MergeHold != nil || reentered.AutoMergeHold == nil || reentered.AutoMergeHoldAsk == nil || reentered.AutoMergeHoldAsk.ID == initial.AutoMergeHoldAsk.ID || reentered.AutoMergeHoldGen != blocked.AutoMergeHoldGen+1 || reentered.PR.HeadSHA != initial.PR.HeadSHA {
					t.Fatalf("same head did not re-enter auto-merge hold: %+v; errors=%v", reentered, res.Errors)
				}
				fixture.now = reentered.AutoMergeHold.ExpiresAt
				res = fixture.run(t, target)
				expired := fixture.view("I2.1")
				if len(res.Errors) != 0 || expired.AutoMergeHold != nil || expired.AutoMergeHoldAsk != nil || expired.MergeAsk == nil || expired.AutoMergeManualHead != "head" {
					t.Fatalf("re-entered hold did not expire to manual merge: %+v; errors=%v", expired, res.Errors)
				}
			})
		}
	}
}
