package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

// Use the real tracker so a recorded intent and conditional withdrawal survive reads.
func preflightEngine(t *testing.T) (*flow.Engine, func() flow.Slice, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cfg := flow.DefaultConfig()
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tier := 1
	ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "example", Title: "example", Owner: "pat", PredictedTier: &tier, Slices: []flow.SliceSpec{{Title: "example", Repo: "acme/app", Approvers: []string{"rev"}}}}}))
	ok(eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	ok(eng.ApprovePlan(t.Context(), "pat", "", "I1", nil))
	result, err := eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
	ok(result, err)
	claim, found := flow.ClaimFrom(result)
	if !found {
		t.Fatal("claim missing")
	}
	ok(eng.Submit(t.Context(), "runner", "", claim.RunID, "feature"))
	ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 1, "head"))
	ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "head", true))
	ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
	ok(eng.PRApproved(t.Context(), "github", "", "I1.1", "head", "rev"))
	view := func() (sl flow.Slice) { eng.View(func(s *flow.State) { sl = s.SliceView("I1.1") }); return }
	return eng, view, now
}

type preflightMerges struct {
	cacheMerges
	t     *testing.T
	kind  string
	calls int
	scope RerunScope
}

func (m *preflightMerges) UpdateBranch(_ context.Context, repo string, number int, head string) (UpdateOutcome, error) {
	if m.kind != "update" || repo != "acme/app" || number != 1 || head != "head" {
		m.t.Fatalf("unexpected update: %s#%d %s", repo, number, head)
	}
	m.calls++
	return UpdateOutcome{Status: "accepted"}, nil
}
func (m *preflightMerges) RerunFailedChecks(_ context.Context, repo, head string, scope RerunScope) error {
	if m.kind != "rerun" || repo != "acme/app" || head != "head" || !reflect.DeepEqual(scope, m.scope) {
		m.t.Fatalf("unexpected rerun: %s %s %+v", repo, head, scope)
	}
	m.calls++
	return nil
}

func boardReadFailure(mode string, rec *httptest.ResponseRecorder) error {
	switch mode {
	case "transport":
		return errors.New("board transport unavailable")
	case "decode":
		_, _ = rec.WriteString("invalid board JSON")
	default:
		http.Error(rec, "board unavailable", http.StatusServiceUnavailable)
	}
	return nil
}

func TestMergeEffectsBoardReadFailure(t *testing.T) {
	for _, kind := range []string{"update", "rerun"} {
		for _, mode := range []string{"http", "transport", "decode", "before intent", "missing slice", "new generation", "duplicate", "empty", "rejected"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				eng, view, now := preflightEngine(t)
				if kind == "rerun" {
					if _, err := eng.ChecksCompleted(t.Context(), "github", "failed-checks", "I1.1", "head", false); err != nil {
						t.Fatal(err)
					}
				}
				sl := view()
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "BEHIND", FailedAt: now, RerunScope: RerunScope{Scoped: true, Runs: []int64{42}}}
				if kind == "rerun" {
					snap.HeadChecks, snap.MergeState = ChecksFailure, "UNSTABLE"
				}
				posts, failed := 0, false
				tracker := api.Handler(eng)
				poller, res := roundFixture(t, sl, view, func(string) {})
				poller.Client.Actor = "github"
				poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if r.Method == http.MethodGet && (mode == "before intent" || (posts > 0 && (mode == "http" || mode == "transport" || mode == "decode"))) {
						failed = true
						if err := boardReadFailure(mode, rec); err != nil {
							return nil, err
						}
					} else if r.Method == http.MethodGet && posts > 0 && (mode == "missing slice" || mode == "new generation") {
						current := view()
						current.PR.HeadSeenAt = now.Add(time.Second)
						board := api.Board{}
						if mode != "missing slice" {
							board.Slices = []flow.Slice{current}
						}
						_ = json.NewEncoder(rec).Encode(board)
					} else if r.Method == http.MethodPost {
						posts++
						if mode == "rejected" {
							http.Error(rec, "intent rejected", 503)
						} else if mode == "duplicate" || mode == "empty" {
							_ = json.NewEncoder(rec).Encode(flow.Result{Duplicate: mode == "duplicate"})
						} else {
							tracker.ServeHTTP(rec, r)
						}
					} else {
						tracker.ServeHTTP(rec, r)
					}
					return rec.Result(), nil
				})
				merges := &preflightMerges{t: t, kind: kind, scope: snap.RerunScope}
				poller.Merges, poller.Now = merges, func() time.Time { return now }
				poller.Reviews = &cacheReviews{activity: Activity{Viewer: "viewer", HeadSHA: snap.HeadSHA}}
				poller.mergeEffects(t.Context(), sl, snap, flow.DefaultMergeSettings(), res)
				wantCalls, wantPosts := 0, 1
				if mode == "http" || mode == "transport" || mode == "decode" {
					wantCalls = 1
				}
				if mode == "before intent" {
					wantPosts = 0
				}
				if posts != wantPosts || merges.calls != wantCalls {
					t.Fatalf("posts=%d calls=%d want=%d/%d errors=%v", posts, merges.calls, wantPosts, wantCalls, res.Errors)
				}
				if failed && (len(res.Errors) != 1 || !res.round.stale) {
					t.Fatalf("lost failed read: %+v", res)
				}
				if wantCalls == 1 {
					// The recorded attempt now waits on an effect that really was invoked.
					next := poller.newPollResult()
					next.reviewSettings(res.round.board)
					poller.mergeEffects(t.Context(), view(), snap, flow.DefaultMergeSettings(), &next)
					if merges.calls != 1 || posts != 1 || len(next.Notes) != 1 || !strings.Contains(next.Notes[0], "waiting for") {
						t.Fatalf("attempt repeated: %d %d %+v", merges.calls, posts, next)
					}
				}
			})
		}
	}
}

type outcomeMerges struct {
	preflightMerges
	outcome UpdateOutcome
	err     error
}

func (m *outcomeMerges) UpdateBranch(ctx context.Context, repo string, number int, head string) (UpdateOutcome, error) {
	_, _ = m.preflightMerges.UpdateBranch(ctx, repo, number, head)
	return m.outcome, m.err
}

func (m *outcomeMerges) RerunFailedChecks(ctx context.Context, repo, head string, scope RerunScope) error {
	_ = m.preflightMerges.RerunFailedChecks(ctx, repo, head, scope)
	return m.err
}

func TestMergeEffectsReworkAfterIntent(t *testing.T) {
	for _, outcome := range []string{"record rerun", "update refused", "update forbidden", "update error", "rerun error"} {
		for _, mode := range []string{"http", "transport", "decode", "working", "before intent", "new head", "new generation", "changed status", "missing slice", "superseded attempt"} {
			t.Run(outcome+"/"+mode, func(t *testing.T) {
				eng, view, now := preflightEngine(t)
				isUpdate := strings.HasPrefix(outcome, "update")
				if !isUpdate {
					if _, err := eng.ChecksCompleted(t.Context(), "github", "failed-checks", "I1.1", "head", false); err != nil {
						t.Fatal(err)
					}
				}
				sl := view()
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, HeadChecks: ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "BEHIND", FailedAt: now}
				kind, intent, reason := "update", "branch-update", flow.ResumeBranchUpdateFailed
				if !isUpdate {
					kind, intent, reason = "rerun", "checks-rerun", flow.ResumeChecksFailedAfterApproval
					snap.HeadChecks, snap.MergeState = ChecksFailure, "UNSTABLE"
				}
				merges := &outcomeMerges{preflightMerges: preflightMerges{t: t, kind: kind}}
				wantDetail := "specific GitHub failure"
				switch outcome {
				case "record rerun":
					snap.Unrerunnable = []string{"external-check"}
					wantDetail = "re-run not possible: external-check are not GitHub Actions runs"
				case "update refused":
					merges.outcome = UpdateOutcome{Status: "refused", Message: "cannot update (HTTP 422)"}
					wantDetail = "GitHub refused the branch update: cannot update (HTTP 422)"
				case "update forbidden":
					merges.outcome = UpdateOutcome{Status: "forbidden", Message: "permission denied (HTTP 403)"}
					wantDetail = "GitHub returned 403 for the branch update. Updating a branch is documented to need Contents: write. GitHub: permission denied (HTTP 403)"
				default:
					merges.err = errors.New(wantDetail)
				}
				tracker := api.Handler(eng)
				poller, res := roundFixture(t, sl, view, func(string) {})
				poller.Client.Actor = "github"
				var posts []string
				var request api.GitHubRequest
				var recorded flow.Result
				var requestID string
				readsAfterIntent, failures := 0, 0
				poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if r.Method == http.MethodGet {
						if len(posts) > 0 {
							readsAfterIntent++
						}
						if mode == "before intent" || (len(posts) > 0 && (mode == "http" || mode == "transport" || mode == "decode")) {
							failures++
							if err := boardReadFailure(mode, rec); err != nil {
								return nil, err
							}
						} else if readsAfterIntent == 2 && mode != "working" {
							current := copyRoundSlice(view())
							switch mode {
							case "new head":
								current.PR.HeadSHA = "new"
							case "new generation":
								current.PR.HeadSeenAt = now.Add(time.Second)
							case "changed status":
								current.Status = flow.SliceQueued
							case "superseded attempt":
								if isUpdate {
									attempt := *current.BranchUpdate
									attempt.Seq++
									current.BranchUpdate = &attempt
								} else {
									current.PR.HeadSeenAt = now.Add(time.Second)
								}
							}
							board := api.Board{Slices: []flow.Slice{current}}
							if mode == "missing slice" {
								board.Slices = nil
							}
							_ = json.NewEncoder(rec).Encode(board)
						} else {
							tracker.ServeHTTP(rec, r)
						}
					} else {
						posts = append(posts, strings.TrimPrefix(r.URL.Path, "/v1/github/"))
						if r.URL.Path == "/v1/github/pr-rework" {
							body, err := io.ReadAll(r.Body)
							if err != nil {
								t.Fatal(err)
							}
							if err := json.Unmarshal(body, &request); err != nil {
								t.Fatal(err)
							}
							r.Body = io.NopCloser(bytes.NewReader(body))
							requestID = r.Header.Get(api.HeaderRequestID)
						}
						tracker.ServeHTTP(rec, r)
						if r.URL.Path == "/v1/github/pr-rework" {
							if err := json.Unmarshal(rec.Body.Bytes(), &recorded); err != nil {
								t.Fatal(err)
							}
						}
					}
					return rec.Result(), nil
				})
				poller.Merges, poller.Now = merges, func() time.Time { return now }
				poller.Reviews = &cacheReviews{activity: Activity{Viewer: "viewer", HeadSHA: snap.HeadSHA}}
				poller.mergeEffects(t.Context(), sl, snap, flow.DefaultMergeSettings(), res)
				wantPosts := []string{intent}
				wantRework := mode == "working" || mode == "http" || mode == "transport" || mode == "decode"
				if wantRework {
					wantPosts = append(wantPosts, "pr-rework")
				}
				wantCalls := 1
				if outcome == "record rerun" || mode == "before intent" {
					wantCalls = 0
				}
				if mode == "before intent" {
					wantPosts = nil
				}
				if !reflect.DeepEqual(posts, wantPosts) || merges.calls != wantCalls {
					t.Fatalf("posts=%v want=%v calls=%d want=%d errors=%v", posts, wantPosts, merges.calls, wantCalls, res.Errors)
				}
				if len(res.Errors) != failures && mode != "missing slice" {
					t.Fatalf("read failures=%d errors=%v", failures, res.Errors)
				}
				if !wantRework {
					if view().Rework {
						t.Fatal("stale rework accepted")
					}
					return
				}
				if request.Reason != reason || request.Detail != wantDetail || request.HeadSHA != "head" || request.Permission != (outcome == "update forbidden") || request.TimedOut {
					t.Fatalf("wrong outcome: %+v", request)
				}
				wantID := "github:I1.1:acme/app#1:rework:" + reason + ":head"
				if !isUpdate {
					wantID += fmt.Sprintf(":v%d", sl.Version)
				}
				if isUpdate {
					wantID += ":base:1"
					if request.BaseSHA != "base" || request.Attempt != 1 {
						t.Fatalf("unbound update: %+v", request)
					}
				}
				if requestID != wantID || len(res.Recorded) != 2 || res.Recorded[1].Event != "pr-rework" {
					t.Fatalf("outcome accounting: %s %+v", requestID, res.Recorded)
				}
				if current := view(); current.Status != flow.SliceQueued || !current.Rework || current.ReworkReason != reason {
					t.Fatalf("tracker still waiting: %+v", current)
				}
				found := false
				for _, event := range recorded.Events {
					if event.Type == flow.EvPRReworkRequested {
						var fact api.GitHubRequest
						if err := json.Unmarshal(event.Data, &fact); err != nil {
							t.Fatal(err)
						}
						if fact.Detail != wantDetail || fact.Reason != reason {
							t.Fatalf("lost specific reason: %+v", fact)
						}
						found = true
					}
				}
				if !found {
					t.Fatal("tracker did not record rework")
				}
			})
		}
	}
}

func TestMergeHoldFailureWithdrawsWithoutRead(t *testing.T) {
	for _, path := range []string{"round read", "observation", "hold preflight", "hold write", "lift preflight", "lift write"} {
		for _, mode := range []string{"http", "transport", "withdrawal rejected"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				eng, view, _ := preflightEngine(t)
				if _, err := eng.MergeReadiness(t.Context(), "github", "ready", "I1.1", "acme/app", 1, "head", "", true, ""); err != nil {
					t.Fatal(err)
				}
				sl := view()
				if sl.MergeAsk == nil {
					t.Fatal("ask missing")
				}
				if strings.HasPrefix(path, "lift") {
					sl.MergeHold = &flow.MergeHold{Repo: "acme/app", PRNumber: 1, HeadSHA: "head"}
				}
				poller, res := roundFixture(t, sl, func() flow.Slice { return sl }, func(string) {})
				initial := res.round.board
				if strings.HasPrefix(path, "hold") {
					older := copyRoundSlice(sl)
					older.ID, older.PR.Number = "I2.1", 2
					older.PR.FirstSeenAt = sl.PR.FirstSeenAt.Add(-time.Hour)
					initial.Slices = append(initial.Slices, older)
					initial.Workstreams[0].Merge.LandOlderFirst = true
					res.mergeIdentities[mergePRKey{"acme/app", 2}] = mergeObservation{err: errors.New("older PR unavailable")}
				}
				res.round.board = initial
				snap := &Snapshot{Repo: "acme/app", Number: 1, HeadSHA: "head", State: PROpen, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
				res.mergeObservations[sl.ID] = mergeObservation{snap: snap, reconciled: path != "observation"}
				if path == "round read" {
					res.round.stale = true
				}
				tracker := api.Handler(eng)
				gets, withdrawals, holdPosts := 0, 0, 0
				outage := path == "round read"
				poller.Client.Actor = "github"
				poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if r.Method == http.MethodGet {
						gets++
						if strings.HasSuffix(path, "preflight") {
							outage = true
						}
						if outage {
							if err := boardReadFailure(mode, rec); err != nil {
								return nil, err
							}
						} else {
							_ = json.NewEncoder(rec).Encode(initial)
						}
					} else if r.URL.Path == "/v1/github/merge-ready" {
						withdrawals++
						wantBefore := 1
						if path == "observation" {
							wantBefore = 0
						}
						if path == "hold write" {
							wantBefore = 2
						}
						if gets != wantBefore {
							t.Fatalf("GET before fail-safe withdrawal: got %d want %d", gets, wantBefore)
						}
						var req api.GitHubRequest
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Fatal(err)
						}
						if req.Success || req.AfterAskID != sl.MergeAsk.ID || req.HeadSHA != "head" || !strings.Contains(r.Header.Get(api.HeaderRequestID), sl.MergeAsk.ID) {
							t.Fatalf("unsafe withdrawal: %+v", req)
						}
						if mode == "withdrawal rejected" {
							http.Error(rec, "withdrawal rejected", 503)
						} else {
							body, err := json.Marshal(req)
							if err != nil {
								t.Fatal(err)
							}
							r.Body = io.NopCloser(bytes.NewReader(body))
							tracker.ServeHTTP(rec, r)
						}
					} else {
						holdPosts++
						outage = true
						http.Error(rec, "hold write unavailable", 503)
					}
					return rec.Result(), nil
				})
				poller.evaluateMergeHolds(t.Context(), initial, res)
				wantGets := 0
				if path != "observation" {
					wantGets = 1
				}
				if path == "hold write" {
					wantGets++
				}
				// The final count refresh follows a withdrawal, but must never precede it.
				if path != "round read" {
					wantGets++
				}
				if withdrawals != 1 || gets != wantGets || (view().MergeAsk != nil) != (mode == "withdrawal rejected") {
					t.Fatalf("withdrawals=%d gets=%d want=%d ask=%+v errors=%v", withdrawals, gets, wantGets, view().MergeAsk, res.Errors)
				}
				if strings.HasSuffix(path, "write") && holdPosts != 1 {
					t.Fatal("hold write not attempted")
				}
				if mode == "withdrawal rejected" && !strings.Contains(strings.Join(res.Errors, " "), "withdrawal rejected") {
					t.Fatal("withdrawal failure not reported", res.Errors)
				}
				if path != "observation" || mode == "withdrawal rejected" {
					if len(res.Errors) == 0 {
						t.Fatal("failure not reported")
					}
				}
			})
		}
	}
}

func TestFailSafeWithdrawalConditions(t *testing.T) {
	for _, change := range []string{"unchanged", "replacement ask", "new head", "no ask", "no PR"} {
		t.Run(change, func(t *testing.T) {
			eng, view, _ := preflightEngine(t)
			ok := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ok(eng.MergeReadiness(t.Context(), "github", "ready", "I1.1", "acme/app", 1, "head", "", true, ""))
			sl := view()
			if change == "replacement ask" || change == "new head" {
				ok(eng.WithdrawMergeAsk(t.Context(), "github", "close", "I1.1", "acme/app", 1, "head", sl.MergeAsk.ID, "changed"))
				head := "head"
				if change == "new head" {
					head = "new"
					ok(eng.PROpened(t.Context(), "github", "new-head", "I1.1", "acme/app", 1, head))
					ok(eng.ChecksCompleted(t.Context(), "github", "new-checks", "I1.1", head, true))
					ok(eng.ReadyForReview(t.Context(), "github", "new-ready", "I1.1"))
					ok(eng.PRApproved(t.Context(), "github", "new-approved", "I1.1", head, "rev"))
				}
				ok(eng.MergeReadiness(t.Context(), "github", "replacement", "I1.1", "acme/app", 1, head, "", true, ""))
			}
			before := view().MergeAsk
			if change == "no ask" {
				sl.MergeAsk = nil
			}
			if change == "no PR" {
				sl.PR = nil
			}
			poller, res := roundFixture(t, sl, view, func(string) {})
			tracker := api.Handler(eng)
			posts := 0
			poller.Client.Actor = "github"
			poller.Client.HTTP.Transport = roundTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					t.Fatal("withdrawal performed a GET")
				}
				posts++
				rec := httptest.NewRecorder()
				tracker.ServeHTTP(rec, r)
				return rec.Result(), nil
			})
			poller.withdrawMergeAsk(t.Context(), sl, "observation unavailable", res)
			wantPosts := 1
			if change == "no ask" || change == "no PR" {
				wantPosts = 0
			}
			if posts != wantPosts || len(res.Errors) != 0 {
				t.Fatal(posts, res.Errors)
			}
			after := view().MergeAsk
			if change == "unchanged" {
				if after != nil {
					t.Fatal("matching ask stayed open")
				}
			} else if after == nil || after.ID != before.ID {
				t.Fatal("replacement ask changed")
			}
		})
	}
}
