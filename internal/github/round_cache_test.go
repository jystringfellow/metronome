package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type roundTransport func(*http.Request) (*http.Response, error)

func TestMergeReconsiderationKeyChanges(t *testing.T) {
	for _, change := range []string{"ask", "generation", "owner", "approver", "tier", "slice approvers", "sibling checks", "sibling reviews"} {
		t.Run(change, func(t *testing.T) {
			poller := Poller{ReviewCache: &ReviewCache{}}
			item := flow.Item{ID: "item", Owner: "pat", Approver: "sam", PlanConfirmedTier: true, ConfirmedTier: 1}
			sl := flow.Slice{ID: "slice", ItemID: item.ID, Status: flow.SliceApproved, MergeAsk: &flow.Flag{ID: "ask"}, PR: &flow.PR{Repo: "acme/app", Number: 1, HeadSHA: "head"}}
			sibling := flow.Slice{ID: "sibling", ItemID: item.ID, Status: flow.SliceApproved, PR: &flow.PR{Repo: "acme/app", Number: 2, HeadSHA: "head", ChecksGreen: true}}
			board := api.Board{Slices: []flow.Slice{sl, sibling}}
			snapshot := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head"}
			siblingSnapshot := &Snapshot{Repo: "acme/app", Number: 2, HeadSHA: "head"}
			poller.observeReviews(sibling.ID, siblingSnapshot)
			key := func() string {
				board.Slices[0] = sl
				return poller.reconsiderationKey(sl, board, item, flow.MergeSettings{}, flow.ReviewSettings{}, snapshot)
			}
			before := key()
			if key() != before {
				t.Fatal("unstable key")
			}
			switch change {
			case "ask":
				sl.MergeAsk.ID = "new-ask"
			case "generation":
				sl.AutoMergeHoldGen++
			case "owner":
				item.Owner = "lee"
			case "approver":
				item.Approver = "lee"
			case "tier":
				item.ConfirmedTier++
			case "slice approvers":
				sl.Approvers = []string{"lee"}
			case "sibling checks":
				board.Slices[1].PR.ChecksGreen = false
			case "sibling reviews":
				siblingSnapshot.Reviews = []Review{{ID: "review", State: ReviewApproved}}
				poller.observeReviews(sibling.ID, siblingSnapshot)
			}
			if key() == before {
				t.Fatal("change did not invalidate key", change)
			}
		})
	}
}

func TestMergeReconsiderationPostOutcomes(t *testing.T) {
	for _, outcome := range []string{"duplicate", "conflict", "error", "events", "empty"} {
		t.Run(outcome, func(t *testing.T) {
			now := time.Now()
			cache := &ReviewCache{}
			before := mergeReconsideration{key: "key", delay: time.Minute, next: now}
			cache.reconsiderations.Store("slice", before)
			poller := Poller{ReviewCache: cache, Now: func() time.Time { return now }, Client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				result := flow.Result{}
				switch outcome {
				case "duplicate":
					result.Duplicate = true
					result.Events = []flow.Event{{Type: flow.EvAutoMergeHoldStarted}}
				case "conflict":
					rec.WriteHeader(http.StatusConflict)
				case "error":
					rec.WriteHeader(http.StatusInternalServerError)
				case "events":
					result.Events = []flow.Event{{Type: flow.EvAutoMergeHoldStarted}}
				}
				_ = json.NewEncoder(rec).Encode(result)
				return rec.Result(), nil
			})}}}
			res := poller.newPollResult()
			poller.recordActions(t.Context(), []Action{{Event: "merge-ready", RequestID: "request", Request: api.GitHubRequest{SliceID: "slice", Success: true}, reconsiderationKey: "key"}}, &res)
			value, exists := cache.reconsiderations.Load("slice")
			switch outcome {
			case "events":
				if exists {
					t.Fatal(value)
				}
			case "empty":
				if !exists || value != (mergeReconsideration{key: "key", delay: 2 * time.Minute, next: now.Add(2 * time.Minute)}) {
					t.Fatal(value)
				}
			default:
				if !exists || value != before {
					t.Fatal(value)
				}
			}
		})
	}
}

func (f roundTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cacheReviews struct {
	activity Activity
	effects  int
}

func (r *cacheReviews) Activity(context.Context, string, int) (*Activity, error) {
	return &r.activity, nil
}
func (*cacheReviews) CanWrite(context.Context, string, string) (bool, error) { return true, nil }
func (r *cacheReviews) ReplyToThread(context.Context, string, int, string, string) (string, error) {
	r.effects++
	return "reply", nil
}
func (r *cacheReviews) ResolveThread(context.Context, string, string) error { r.effects++; return nil }
func (r *cacheReviews) CommentOnPR(context.Context, string, int, string) (string, error) {
	r.effects++
	return "comment", nil
}

func TestRoundBoardPostOutcomes(t *testing.T) {
	for _, wrapper := range []string{"actions", "capture", "hold", "merge", "replies"} {
		for _, outcome := range []string{"duplicate", "empty", "events", "conflict", "error"} {
			t.Run(wrapper+"/"+outcome, func(t *testing.T) {
				boards, posts := 0, 0
				first := flow.Slice{ID: "first", PR: &flow.PR{Repo: "acme/app", Number: 1, HeadSHA: "head"}, PendingReplies: []flow.PendingReplies{{RunID: "run", Repo: "acme/app", Number: 1, Head: "head"}}}
				board := api.Board{Slices: []flow.Slice{first, {ID: "next"}}}
				poller := Poller{Client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if r.Method == http.MethodGet {
						boards++
						_ = json.NewEncoder(rec).Encode(board)
					} else {
						posts++
						result := flow.Result{}
						switch outcome {
						case "duplicate":
							result.Duplicate = true
							result.Events = []flow.Event{{Type: flow.EvPROpened}}
						case "events":
							result.Events = []flow.Event{{Type: flow.EvPROpened}}
						case "conflict":
							rec.WriteHeader(http.StatusConflict)
						case "error":
							rec.WriteHeader(http.StatusInternalServerError)
						}
						_ = json.NewEncoder(rec).Encode(result)
					}
					return rec.Result(), nil
				})}}}
				res := poller.newPollResult()
				res.round.stale = true
				if _, err := poller.cachedSlice(t.Context(), &res, "next"); err != nil {
					t.Fatal(err)
				}
				action := Action{Event: "checks", RequestID: "test", Request: api.GitHubRequest{SliceID: "first"}}
				switch wrapper {
				case "actions":
					poller.recordActions(t.Context(), []Action{action}, &res)
				case "capture":
					poller.postCaptureAction(t.Context(), action, &res)
				case "hold":
					poller.postReviewHold(t.Context(), "first", "review-hold", "test", nil, &res)
				case "merge":
					poller.postMergeAction(t.Context(), action, &flow.Result{}, &res)
				case "replies":
					poller.Reviews = &cacheReviews{activity: Activity{Viewer: "bot", HeadSHA: "head"}}
					poller.postReplies(t.Context(), first, &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head"}, &ActivityRead{}, &res)
				}
				// The reply acknowledgment requires one preflight GET. Count it
				// before the next slice read, separately from invalidation.
				preflightBoards := 1
				if wrapper == "replies" {
					preflightBoards++
				}
				if boards != preflightBoards {
					t.Fatalf("preflight boards=%d want=%d", boards, preflightBoards)
				}
				if _, err := poller.cachedSlice(t.Context(), &res, "next"); err != nil {
					t.Fatal(err)
				}
				want := preflightBoards
				if outcome == "events" || outcome == "conflict" || outcome == "error" {
					want++
				}
				if boards != want || posts != 1 {
					t.Fatalf("boards=%d want=%d posts=%d", boards, want, posts)
				}
			})
		}
	}
}

func TestCoverageDiffOnlyAttemptedParts(t *testing.T) {
	snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head"}
	part := api.ReviewReadPart{Part: "activity.comments", Read: 1, Total: 2, Reason: "budget exhausted", ObservedAt: time.Now()}
	note := api.BoardReviewRead{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA, Parts: []api.ReviewReadPart{part}}
	later := part
	later.ObservedAt = later.ObservedAt.Add(time.Hour)
	for _, tc := range []struct {
		name  string
		parts []api.ReviewReadPart
		want  bool
	}{
		{"timestamp", []api.ReviewReadPart{later}, false},
		{"unattempted", []api.ReviewReadPart{{Part: "snapshot.reviews", Complete: true}}, false},
		{"clear", []api.ReviewReadPart{{Part: part.Part, Complete: true}}, true},
		{"missing incomplete", []api.ReviewReadPart{{Part: "activity.reviews", Reason: "unread"}}, true},
		{"read", []api.ReviewReadPart{{Part: part.Part, Read: 0, Total: 2, Reason: part.Reason}}, true},
		{"total", []api.ReviewReadPart{{Part: part.Part, Read: 1, Total: 3, Reason: part.Reason}}, true},
		{"reason", []api.ReviewReadPart{{Part: part.Part, Read: 1, Total: 2, Reason: "unread"}}, true},
		{"threads", []api.ReviewReadPart{{Part: part.Part, Read: 1, Total: 2, Threads: 1, Reason: part.Reason}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := coverageChanged(tc.parts, note, snap); got != tc.want {
				t.Fatal(got, tc.want)
			}
		})
	}
	note.HeadSHA = "old"
	if !coverageChanged([]api.ReviewReadPart{part}, note, snap) || coverageChanged([]api.ReviewReadPart{{Part: part.Part, Complete: true}}, note, snap) {
		t.Fatal("different PR note matched")
	}
}

func roundSlice(now time.Time) flow.Slice {
	return flow.Slice{ID: "I1.1", ItemID: "I1", Workstream: "default", Status: flow.SliceApproved, Version: 3,
		PR:              &flow.PR{Repo: "acme/app", Number: 1, HeadSHA: "head", HeadSeenAt: now.Add(-time.Hour), ChecksRecorded: true, ChecksGreen: true, ReadySince: now.Add(-time.Hour)},
		CommandTracking: &flow.CommandTracking{Repo: "acme/app", Number: 1, Since: now.Add(-time.Hour), Held: true}}
}

func copyRoundSlice(sl flow.Slice) flow.Slice {
	pr := *sl.PR
	sl.PR = &pr
	return sl
}

func roundFixture(t *testing.T, sl flow.Slice, fresh func() flow.Slice, post func(string)) (Poller, *PollResult) {
	t.Helper()
	board := func(sl flow.Slice) api.Board {
		return api.Board{Slices: []flow.Slice{sl}, Items: []flow.Item{{ID: "I1", Owner: "pat", Status: flow.ItemExecuting}}, Workstreams: []flow.WorkstreamView{{Name: "default", Review: flow.DefaultReviewSettings(), Merge: flow.DefaultMergeSettings()}}}
	}
	poller := Poller{Client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(rec).Encode(board(fresh()))
		} else {
			post(r.URL.Path)
			_ = json.NewEncoder(rec).Encode(flow.Result{Events: []flow.Event{{Type: flow.EvPROpened}}})
		}
		return rec.Result(), nil
	})}}}
	res := poller.newPollResult()
	res.round.board = board(sl)
	res.reviewSettings(res.round.board)
	return poller, &res
}

func TestMergeReadinessPreflightKeepsReplacementAsk(t *testing.T) {
	for _, change := range []string{"head", "generation", "ask", "status", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
			sl := roundSlice(now)
			sl.MergeAsk = &flow.Flag{ID: "original"}
			current := copyRoundSlice(sl)
			switch change {
			case "head":
				current.PR.HeadSHA = "new"
				current.MergeAsk = &flow.Flag{ID: "replacement"}
			case "generation":
				current.PR.HeadSeenAt = now
				current.MergeAsk = &flow.Flag{ID: "replacement"}
			case "ask":
				current.MergeAsk = &flow.Flag{ID: "replacement"}
			case "status":
				current.Status = flow.SliceMerged
			}
			posts := 0
			poller, res := roundFixture(t, sl, func() flow.Slice { return current }, func(string) { posts++ })
			snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, Draft: true}
			poller.recordMergeReadiness(t.Context(), sl.ID, snap, flow.DefaultReviewSettings(), &ActivityRead{}, false, res)
			want := 0
			if change == "unchanged" {
				want = 1
			}
			if posts != want || current.MergeAsk.Closed {
				t.Fatal(posts, want, current.MergeAsk, res.Errors)
			}
		})
	}
}

type cacheMerges struct {
	effects int
	after   func()
}

func (*cacheMerges) BaseHead(context.Context, string, int) (string, error) { return "base", nil }
func (*cacheMerges) BaseWorkflowChanges(context.Context, string, string, string) (bool, bool, error) {
	return false, true, nil
}
func (m *cacheMerges) UpdateBranch(context.Context, string, int, string) (UpdateOutcome, error) {
	m.effects++
	if m.after != nil {
		m.after()
	}
	return UpdateOutcome{Status: "refused"}, nil
}
func (m *cacheMerges) RerunFailedChecks(context.Context, string, string, RerunScope) error {
	m.effects++
	if m.after != nil {
		m.after()
	}
	return nil
}

func TestMergeEffectsPreflight(t *testing.T) {
	for _, kind := range []string{"update", "rerun"} {
		for _, change := range []string{"head before intent", "status before intent", "head after intent", "status after intent", "attempt after intent", "resolved after intent", "head after effect"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl := roundSlice(now)
				current := copyRoundSlice(sl)
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "BEHIND", FailedAt: now}
				if kind == "rerun" {
					snap.MergeState = "UNSTABLE"
					snap.HeadChecks = ChecksFailure
				}
				if change == "head before intent" {
					current.PR.HeadSHA = "new"
				}
				if change == "status before intent" {
					current.Status = flow.SliceQueued
				}
				posts := 0
				poller, res := roundFixture(t, sl, func() flow.Slice { return current }, func(string) {
					posts++
					current.BranchUpdate = &flow.HeadAttempt{HeadSHA: "head", BaseSHA: "base", Seq: 1, At: now}
					current.ChecksRerun = &flow.HeadAttempt{HeadSHA: "head", FailedAt: now, At: now}
					switch change {
					case "head after intent":
						current.PR.HeadSHA = "new"
					case "status after intent":
						current.Status = flow.SliceQueued
					case "resolved after intent":
						current.BranchUpdate.Resolved = true
						current.ChecksRerun.HeadSHA = "other"
					case "attempt after intent":
						current.BranchUpdate.Seq++
						current.ChecksRerun.FailedAt = now.Add(time.Minute)
					}
				})
				merges := &cacheMerges{}
				if change == "head after effect" {
					merges.after = func() { current.PR.HeadSHA = "new" }
				}
				poller.Merges, poller.Now = merges, func() time.Time { return now }
				poller.Reviews = &cacheReviews{activity: Activity{Viewer: "viewer", HeadSHA: snap.HeadSHA}}
				poller.mergeEffects(t.Context(), sl, snap, flow.DefaultMergeSettings(), res)
				wantPosts, wantEffects := 1, 0
				if change == "head before intent" || change == "status before intent" {
					wantPosts = 0
				}
				if change == "head after effect" {
					wantEffects = 1
				}
				if posts != wantPosts || merges.effects != wantEffects {
					t.Fatal(posts, wantPosts, merges.effects, wantEffects, res.Errors)
				}
			})
		}
	}
}

func TestHeldReviewPreflight(t *testing.T) {
	for _, replies := range []bool{false, true} {
		for _, change := range []string{"head", "status"} {
			t.Run(fmt.Sprintf("replies=%v/%s", replies, change), func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl := roundSlice(now)
				sl.Status = flow.SlicePROpen
				current := copyRoundSlice(sl)
				if change == "head" {
					current.PR.HeadSHA = "new"
				} else {
					current.Status = flow.SliceQueued
				}
				if replies {
					sl.PendingReplies = []flow.PendingReplies{{RunID: "run", Repo: "acme/app", Number: 1, Head: "head", StartHead: "old", Comments: []flow.ReviewComment{{ID: "thread", Kind: "thread"}}, Replies: []flow.ReviewReply{{Addressed: true}}}}
					current.PendingReplies = sl.PendingReplies
				}
				posts := 0
				poller, res := roundFixture(t, sl, func() flow.Slice { return current }, func(string) { posts++ })
				reviews := &cacheReviews{activity: Activity{Viewer: "bot", HeadSHA: "head", Threads: []Thread{{ID: "thread"}}}}
				poller.Reviews = reviews
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess}
				_, admitted := poller.holdReadyForReview(t.Context(), sl, snap, flow.DefaultReviewSettings(), Action{Event: "ready-for-review", RequestID: "admit", Request: api.GitHubRequest{SliceID: sl.ID}}, &ActivityRead{}, res)
				if admitted || posts != 0 || reviews.effects != 0 {
					t.Fatal(admitted, posts, reviews.effects, res.Errors)
				}
			})
		}
	}
}

func replyPreflightScenario(now time.Time, operation string) (flow.Slice, *Snapshot, *cacheReviews) {
	sl := roundSlice(now)
	sl.Status, sl.Repo, sl.Branch = flow.SliceInReview, "acme/app", "feature"
	sl.Approvers = []string{"rev"}
	pending := flow.PendingReplies{RunID: "run", Repo: "acme/app", Number: 1, Head: "head", StartHead: "old",
		Comments: []flow.ReviewComment{{ID: "thread", Kind: "thread"}}, Replies: []flow.ReviewReply{{Addressed: true}}}
	marker := Comment{ID: "posted", Author: Author{Login: "bot", Bot: true}, Body: "<!-- metronome:reply run thread -->"}
	reviews := &cacheReviews{activity: Activity{Viewer: "bot", HeadSHA: "head", Visibility: "PRIVATE"}}
	switch operation {
	case "reply":
		pending.Replies[0].Addressed = false
		reviews.activity.Threads = []Thread{{ID: "thread"}}
	case "resolve":
		reviews.activity.Threads = []Thread{{ID: "thread", Comments: []Comment{marker}}}
	case "conversation":
		pending.Comments[0].Kind = "conversation"
	case "marker":
		reviews.activity.Threads = []Thread{{ID: "thread", Resolved: true, Comments: []Comment{marker}}}
	case "missing thread":
	case "empty":
		pending.Comments, pending.Replies = nil, nil
	default:
		panic("unknown reply operation")
	}
	sl.PendingReplies = []flow.PendingReplies{pending}
	snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
	return sl, snap, reviews
}

func TestOrdinaryReplyPreflight(t *testing.T) {
	for _, operation := range []string{"reply", "resolve", "conversation", "marker", "missing thread", "empty"} {
		for _, change := range []string{"head", "generation", "status", "removed pending", "unchanged"} {
			t.Run(operation+"/"+change, func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl, snap, reviews := replyPreflightScenario(now, operation)
				current := copyRoundSlice(sl)
				switch change {
				case "head":
					current.PR.HeadSHA = "new"
				case "generation":
					current.PR.HeadSeenAt = now
				case "status":
					current.Status = flow.SliceQueued
				case "removed pending":
					current.PendingReplies = nil
				}
				posts, boards := 0, 0
				poller, res := roundFixture(t, sl, func() flow.Slice { boards++; return current }, func(path string) {
					if path != "/v1/github/review-replies" {
						t.Fatalf("unexpected POST %s", path)
					}
					posts++
				})
				poller.Reviews = reviews
				changed := poller.postReplies(t.Context(), sl, snap, &ActivityRead{}, res)
				wantPosts, wantEffects := 0, 0
				if change == "unchanged" {
					wantPosts = 1
					if operation == "reply" || operation == "resolve" || operation == "conversation" {
						wantEffects = 1
					}
				}
				if posts != wantPosts || reviews.effects != wantEffects || boards != 1 || changed != (wantEffects != 0) {
					t.Fatal(posts, wantPosts, reviews.effects, wantEffects, boards, changed, res.Errors)
				}
			})
		}
	}
}

type roundSource struct{ snap *Snapshot }

func (s roundSource) PRForBranch(context.Context, string, string) (*Snapshot, error) {
	return s.snap, nil
}

func TestFollowRefreshesAfterRejectedReplyPreflight(t *testing.T) {
	for _, decision := range []string{"verdict", "human-review"} {
		for _, operation := range []string{"reply", "resolve", "conversation", "marker", "missing thread", "empty"} {
			for _, change := range []string{"head", "status", "unchanged"} {
				t.Run(decision+"/"+operation+"/"+change, func(t *testing.T) {
					now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
					sl, snap, reviews := replyPreflightScenario(now, operation)
					current := copyRoundSlice(sl)
					if change == "head" {
						current.PR.HeadSHA = "new"
					}
					if change == "status" {
						current.Status = flow.SliceQueued
					}
					acknowledgments, decisions := 0, 0
					poller, res := roundFixture(t, sl, func() flow.Slice { return current }, func(path string) {
						switch path {
						case "/v1/github/review-replies":
							acknowledgments++
						case "/v1/github/approved", "/v1/github/human-review":
							decisions++
						default:
							t.Errorf("unexpected POST %s", path)
						}
					})
					if decision == "verdict" {
						snap.Reviews = []Review{{ID: "approval", Author: "rev", State: ReviewApproved, CommitSHA: "head", SubmittedAt: now}}
					} else {
						settings := flow.DefaultReviewSettings()
						settings.RequiredAIReviewers = []string{"ai"}
						res.settings[sl.Workstream] = settings
						snap.ChecksGreenAt = now.Add(-time.Minute)
						reviews.activity.ReviewBodies = []ReviewBody{{Comment: Comment{ID: "ai-review", Author: Author{Login: "ai[bot]", Bot: true}, CreatedAt: now.Add(-time.Minute)}, State: ReviewCommented, CommitSHA: "head"}}
					}
					poller.Source, poller.Reviews = roundSource{snap}, reviews
					poller.Now = func() time.Time { return now }
					poller.follow(t.Context(), sl, nil, res)
					want := 0
					if change == "unchanged" {
						want = 1
					}
					if acknowledgments != want || decisions != want || (change != "unchanged" && reviews.effects != 0) {
						t.Fatal(acknowledgments, decisions, want, reviews.effects, res.Errors)
					}
				})
			}
		}
	}
}

func TestMergeHoldReadsLazilyAfterSuccessfulPost(t *testing.T) {
	for _, blockerPresent := range []bool{false, true} {
		for _, outcome := range []string{"empty", "bypassed", "events"} {
			t.Run(fmt.Sprintf("blocker=%v/%s", blockerPresent, outcome), func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl := roundSlice(now)
				older := copyRoundSlice(sl)
				older.ID = "I2.1"
				older.PR.Number = 2
				boards, posts := 0, 0
				poller, res := roundFixture(t, sl, func() flow.Slice { return sl }, func(string) {})
				board := res.round.board
				board.Slices = append(board.Slices, older)
				board.Workstreams[0].Merge.LandOlderFirst = true
				res.round.board = board
				poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if r.Method == http.MethodGet {
						boards++
						if posts != 0 {
							rec.WriteHeader(http.StatusServiceUnavailable)
						} else {
							_ = json.NewEncoder(rec).Encode(board)
						}
					} else {
						posts++
						result := flow.Result{}
						if outcome == "bypassed" {
							result.Notes = []string{flow.MergeHoldBypassed}
						}
						if outcome == "events" {
							result.Events = []flow.Event{{Type: flow.EvMergeHoldLifted}}
						}
						_ = json.NewEncoder(rec).Encode(result)
					}
					return rec.Result(), nil
				})
				var blocker *flow.Slice
				preflights := 1
				if blockerPresent {
					blocker = &older
					preflights++
				}
				if !poller.recordMergeHold(t.Context(), sl, blocker, "example", res) || posts != 1 || boards != preflights || len(res.Errors) != 0 {
					t.Fatal(posts, boards, preflights, res.Errors)
				}
				_, err := poller.cachedSlice(t.Context(), res, sl.ID)
				wantBoards := preflights
				if outcome == "events" {
					wantBoards++
				}
				if boards != wantBoards || (err != nil) != (outcome == "events") || posts != 1 {
					t.Fatal(boards, wantBoards, posts, err)
				}
			})
		}
	}
}

func TestMergeHoldReadFailureDoesNotWithdrawAskAfterLift(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	sl := roundSlice(now)
	sl.MergeHold = &flow.MergeHold{Repo: sl.PR.Repo, PRNumber: 1, HeadSHA: "head"}
	sl.MergeAsk = &flow.Flag{ID: "merge-ask"}
	poller, res := roundFixture(t, sl, func() flow.Slice { return sl }, func(string) {})
	initial := res.round.board
	fresh := initial
	lifted := copyRoundSlice(sl)
	lifted.MergeHold = nil
	fresh.Slices = []flow.Slice{lifted}
	posted, failedRead, withdrawals := false, false, 0
	poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if r.Method == http.MethodGet {
			if posted && !failedRead {
				failedRead = true
				rec.WriteHeader(http.StatusServiceUnavailable)
			} else if posted {
				_ = json.NewEncoder(rec).Encode(fresh)
			} else {
				_ = json.NewEncoder(rec).Encode(initial)
			}
		} else {
			if r.URL.Path == "/v1/github/merge-hold-lifted" {
				posted = true
			} else {
				withdrawals++
				sl.MergeAsk.Closed = true
			}
			_ = json.NewEncoder(rec).Encode(flow.Result{Events: []flow.Event{{Type: flow.EvMergeHoldLifted}}})
		}
		return rec.Result(), nil
	})
	snap := &Snapshot{Repo: sl.PR.Repo, Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []Review{{Author: "rev", State: ReviewApproved, CommitSHA: "head"}}}
	res.mergeObservations[sl.ID] = mergeObservation{snap: snap, reconciled: true}
	poller.evaluateMergeHolds(t.Context(), initial, res)
	if !posted || !failedRead || withdrawals != 0 || sl.MergeAsk.Closed || len(res.Errors) != 1 {
		t.Fatal(posted, failedRead, withdrawals, sl.MergeAsk, res.Errors)
	}
}

func TestMergeReadinessConfirmsEvaluatedHoldBeforePosting(t *testing.T) {
	for _, holdEvaluated := range []bool{false, true} {
		for _, cleared := range []bool{false, true} {
			t.Run(fmt.Sprintf("evaluated=%v/cleared=%v", holdEvaluated, cleared), func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl := roundSlice(now)
				sl.MergeHold = &flow.MergeHold{Repo: "acme/app", PRNumber: 1, HeadSHA: "head"}
				current := copyRoundSlice(sl)
				if cleared {
					current.MergeHold = nil
				}
				boards, posts := 0, 0
				poller, res := roundFixture(t, sl, func() flow.Slice { boards++; return current }, func(path string) {
					if path != "/v1/github/merge-ready" {
						t.Errorf("unexpected POST %s", path)
					}
					posts++
				})
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []Review{{Author: "rev", State: ReviewApproved, CommitSHA: "head"}}}
				res.mergeObservations[sl.ID] = mergeObservation{snap: snap, reconciled: true}
				poller.Reviews = &cacheReviews{activity: Activity{HeadSHA: "head", Viewer: "bot"}}
				poller.recordMergeReadiness(t.Context(), sl.ID, snap, flow.DefaultReviewSettings(), &ActivityRead{}, holdEvaluated, res)
				wantPosts, wantBoards := 0, 0
				if holdEvaluated {
					wantBoards = 1
					if cleared {
						wantPosts = 1
					}
				}
				if boards != wantBoards || posts != wantPosts {
					t.Fatal(boards, wantBoards, posts, wantPosts, res.Errors)
				}
			})
		}
	}
}

func TestCriteriaSyncRoundBoardAcknowledgment(t *testing.T) {
	for _, outcome := range []string{"events", "duplicate", "empty", "conflict", "error"} {
		t.Run(outcome, func(t *testing.T) {
			// The round began before revision 2. A fresh read must sync both
			// revisions, then expose acknowledgments to later poll decisions.
			pending := func(rev int64) flow.PendingCriteriaSync {
				return flow.PendingCriteriaSync{CriteriaChange: flow.CriteriaChange{Revision: rev, Criteria: []string{"current"}}, Repo: "acme/app", Number: 1}
			}
			sl := flow.Slice{ID: "I1.1", Status: flow.SliceInReview, PR: &flow.PR{Repo: "acme/app", Number: 1}, Adopted: &flow.AdoptedPR{Repo: "acme/app", Number: 1}, CriteriaMetadata: flow.CriteriaMetadata{CriteriaRevision: 1}, PendingCriteriaSync: []flow.PendingCriteriaSync{pending(1)}}
			current := sl
			current.CriteriaRevision = 2
			current.PendingCriteriaSync = []flow.PendingCriteriaSync{pending(1), pending(2)}
			reviews := &cacheReviews{activity: Activity{Viewer: "bot"}}
			for _, rev := range []int64{1, 2} {
				reviews.activity.Conversation = append(reviews.activity.Conversation, Comment{ID: fmt.Sprint(rev), Author: Author{Login: "bot"}, Body: "\n\n" + criteriaRevisionMarker(sl.ID, rev)})
			}
			boards, posts := 0, 0
			poller := Poller{Reviews: reviews, Client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: roundTransport(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if r.Method == http.MethodGet {
					boards++
					_ = json.NewEncoder(rec).Encode(api.Board{Slices: []flow.Slice{current}})
				} else {
					if r.URL.Path != "/v1/github/criteria-synced" {
						t.Fatalf("unexpected POST %s", r.URL.Path)
					}
					posts++
					var req flow.CriteriaPRSyncedRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Revision != int64(posts) {
						t.Fatal("incorrect revision acknowledged", req, err)
					}
					result := flow.Result{}
					switch outcome {
					case "events":
						result.Events = []flow.Event{{Type: flow.EvCriteriaPRSynced}}
					case "duplicate":
						result.Duplicate = true
					case "conflict":
						rec.WriteHeader(http.StatusConflict)
					case "error":
						rec.WriteHeader(http.StatusServiceUnavailable)
					}
					if outcome != "conflict" && outcome != "error" {
						current.PendingCriteriaSync = current.PendingCriteriaSync[1:]
					}
					_ = json.NewEncoder(rec).Encode(result)
				}
				return rec.Result(), nil
			})}}}
			res := poller.newPollResult()
			res.round = roundBoard{board: api.Board{Slices: []flow.Slice{sl}}}
			synced := poller.syncCriteria(t.Context(), sl, &Snapshot{Repo: "acme/app", Number: 1, State: PROpen}, &ActivityRead{}, &res)
			failed := outcome == "conflict" || outcome == "error"
			if failed {
				if !res.round.stale || posts != 1 || len(res.Errors) != 1 {
					t.Fatal("uncertain acknowledgment left a usable cache", res, posts)
				}
			} else if res.round.stale || posts != 2 || len(synced.PendingCriteriaSync) != 0 || synced.CriteriaRevision != 2 {
				t.Fatal("successful sync did not refresh criteria", synced, res, posts)
			}
			before := boards
			cached, err := poller.cachedSlice(t.Context(), &res, sl.ID)
			wantBoards := before
			if failed {
				wantBoards++
			}
			if err != nil || boards != wantBoards || cached.CriteriaRevision != 2 || len(cached.PendingCriteriaSync) != len(current.PendingCriteriaSync) || reviews.effects != 0 {
				t.Fatal("later poll decision used stale criteria or reposted notice", cached, err, boards, wantBoards, reviews.effects)
			}
		})
	}
}

func TestAutoMergeHoldPreflightReevaluatesExpiryAndWithdrawal(t *testing.T) {
	for _, expiry := range []bool{false, true} {
		for _, change := range []string{"unchanged", "head", "generation", "ask", "merge hold", "cancel", "veto", "policy", "policy with hold", "deadline"} {
			t.Run(fmt.Sprintf("expiry=%v/%s", expiry, change), func(t *testing.T) {
				now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				sl := roundSlice(now)
				sl.AutoMergeHoldGen = 1
				sl.AutoMergeHoldAsk = &flow.Flag{ID: "hold-ask"}
				sl.AutoMergeHold = &flow.AutoMergeHold{Repo: "acme/app", Number: 1, HeadSHA: "head", Generation: 1, ExpiresAt: now.Add(-time.Minute)}
				current := copyRoundSlice(sl)
				hold := *sl.AutoMergeHold
				current.AutoMergeHold = &hold
				switch change {
				case "head":
					current.PR.HeadSHA = "new"
				case "generation":
					current.AutoMergeHoldGen = 3
					current.AutoMergeHold.Generation = 3
				case "ask":
					current.AutoMergeHoldAsk = &flow.Flag{ID: "new-ask"}
				case "merge hold":
					current.MergeHoldRecheck = true
				case "cancel", "policy":
					current.AutoMergeHold, current.AutoMergeHoldAsk = nil, nil
				case "veto":
					current.AutoMergeHold, current.AutoMergeHoldAsk = nil, nil
					current.AutoMergeVeto = &flow.AutoMergeVeto{By: "pat", Reason: "Please revise"}
				case "deadline":
					current.AutoMergeHold.ExpiresAt = now.Add(time.Hour)
				}
				posts := 0
				poller, res := roundFixture(t, sl, func() flow.Slice { return current }, func(path string) {
					posts++
					want := "/v1/github/merge-ready"
					if expiry {
						want = "/v1/github/auto-merge-hold-expire"
					}
					if path != want {
						t.Fatal(path, want)
					}
				})
				policy := flow.DefaultMergeSettings()
				policy.AutoTiers = []int{1}
				res.round.board.Workstreams[0].Merge = policy
				res.round.board.Items[0].PlanConfirmedTier, res.round.board.Items[0].ConfirmedTier = true, 1
				tracker := poller.Client.HTTP.Transport
				poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						rec := httptest.NewRecorder()
						board := res.round.board
						board.Slices = []flow.Slice{current}
						if change == "policy" || change == "policy with hold" {
							board.Workstreams = []flow.WorkstreamView{{Name: "default", Merge: flow.DefaultMergeSettings(), Review: flow.DefaultReviewSettings()}}
						}
						_ = json.NewEncoder(rec).Encode(board)
						return rec.Result(), nil
					}
					return tracker.RoundTrip(r)
				})
				res.mergeObservations[sl.ID] = mergeObservation{}
				res.mergeSettings[sl.Workstream] = policy
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", Reviews: []Review{{ID: "review-1", Author: "pat", AuthorPerson: true, CommitSHA: "head", State: ReviewApproved}}}
				if !expiry {
					snap.Draft = true
				}
				poller.Now = func() time.Time { return now }
				poller.Reviews = &cacheReviews{activity: Activity{HeadSHA: "head", Visibility: "PRIVATE", Viewer: "poller"}}
				poller.recordMergeReadiness(t.Context(), sl.ID, snap, flow.DefaultReviewSettings(), &ActivityRead{}, false, res)
				want := 0
				if change == "unchanged" || (!expiry && (change == "deadline" || change == "policy with hold")) {
					want = 1
				}
				if posts != want || len(res.Errors) != 0 {
					t.Fatal(posts, want, res.Errors)
				}
			})
		}
	}
}
