package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type executionMerger struct {
	puts          int
	previews      int
	err           error
	outcome       github.MergeOutcome
	beforePreview func()
	target        github.MergeTarget
}

func (m *executionMerger) MergePreview(_ context.Context, target github.MergeTarget) (github.MergePreview, error) {
	m.previews++
	if m.beforePreview != nil {
		m.beforePreview()
	}
	if !target.RequireChecksRead {
		return github.MergePreview{}, errors.New("strict checks required")
	}
	return github.MergePreview{Repo: target.Repo, Number: target.Number, Head: target.Head, Method: "squash"}, m.err
}
func (m *executionMerger) PutMerge(_ context.Context, target github.MergeTarget, method string) (github.MergeOutcome, error) {
	m.puts++
	m.target = target
	if method != "squash" {
		return github.MergeOutcome{}, errors.New("unexpected method")
	}
	return m.outcome, nil
}

type executionReviews struct {
	mergeEligibilityReviews
	feedbackPR      int
	feedbackReview  *github.ReviewBody
	conversation    *github.Comment
	activityErr     error
	truncated       bool
	gap             bool
	thread          bool
	decision        *string
	decisionUnknown bool
}

func (r *executionReviews) Activity(ctx context.Context, repo string, number int) (*github.Activity, error) {
	if r.activityErr != nil {
		return nil, r.activityErr
	}
	activity, err := r.mergeEligibilityReviews.Activity(ctx, repo, number)
	if err != nil {
		return activity, err
	}
	if r.decision != nil {
		activity.ReviewDecision = *r.decision
		activity.ReviewDecisionUnknown = false
	}
	activity.ReviewDecisionUnknown = activity.ReviewDecisionUnknown || r.decisionUnknown
	if r.conversation != nil && (r.feedbackPR == 0 || r.feedbackPR == number) {
		activity.Conversation = []github.Comment{*r.conversation}
	}
	if r.feedbackReview != nil && (r.feedbackPR == 0 || r.feedbackPR == number) {
		activity.ReviewBodies = append(activity.ReviewBodies, *r.feedbackReview)
	}
	activity.Truncated = r.truncated
	if r.gap {
		activity.Gaps = []github.Gap{{Part: "reviews"}}
	}
	if r.thread && (r.feedbackPR == 0 || r.feedbackPR == number) {
		activity.Threads = []github.Thread{{Comments: []github.Comment{{ID: "thread", Body: "Please explain this behavior", Author: github.Author{Login: "pat", Person: true}, CreatedAt: time.Now()}}}}
	}
	return activity, nil
}

type executionFixture struct {
	storage      *store.Memory
	cfg          flow.Config
	handler      http.Handler
	t            *testing.T
	now          time.Time
	engine       *flow.Engine
	poller       github.Poller
	merger       *executionMerger
	reviews      *executionReviews
	source       fakeGitHub
	afterStart   func()
	responseMode string
	loseResult   bool
}

func newExecutionFixture(t *testing.T, tier int, delegate, overlap bool, count int, requiredAI ...bool) *executionFixture {
	t.Helper()
	f := prepareExecutionFixture(t, tier, delegate, overlap, count, requiredAI...)
	for range 3 {
		f.poll()
	}
	if sl := f.view(); sl.AutoMergeHold == nil {
		t.Fatal("fixture lacks hold", sl)
	}
	f.now = f.now.Add(time.Second)
	return f
}

func prepareExecutionFixture(t *testing.T, tier int, delegate, overlap bool, count int, requiredAI ...bool) *executionFixture {
	t.Helper()
	f := &executionFixture{t: t, now: time.Now(), source: fakeGitHub{}, merger: &executionMerger{outcome: github.MergeOutcome{Merged: true, SHA: strings.Repeat("a", 40)}}}
	f.reviews = &executionReviews{mergeEligibilityReviews: mergeEligibilityReviews{approvalReviews: &approvalReviews{fakeReviews: &fakeReviews{}, write: true}, prs: map[string]*github.Snapshot{}}}
	cfg := operatedConfig()
	cfg.ApprovalVerifier = github.LiveReviews{Source: f.reviews}
	specs := make([]flow.SliceSpec, count)
	for i := range specs {
		specs[i] = flow.SliceSpec{Title: "Example", Repo: "acme/app"}
	}
	f.storage = store.NewMemory()
	f.cfg = cfg
	f.cfg.CriteriaSyncActor = "github"

	var err error
	f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	ok := func(r flow.Result, e error) { must(t, r, e) }
	if tier == 1 {
		ok(f.engine.SetPlanGate(t.Context(), "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	}
	ok(f.engine.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: new(tier)}}))
	claimed, e := f.engine.ClaimPlan(flow.WithAuth(t.Context(), "https://example.com", "planner"), "planner", "", "planner", "", "I1")
	must(t, claimed, e)
	plan, found := flow.PlanClaimFrom(claimed)
	if !found {
		t.Fatal("no planning claim")
	}
	grant, grantErr := f.engine.RunGrant(claimed.RunToken)
	if grantErr != nil {
		t.Fatal(grantErr)
	}
	ok(f.engine.ProposePlanForRun(flow.WithRunGrant(t.Context(), grant), "planner", "", plan.RunID, "I1", specs))
	if tier != 1 {
		ok(f.engine.ApprovePlan(t.Context(), "pat", "", "I1", new(tier)))
	}
	for i := range count {
		id := fmt.Sprintf("I1.%d", i+1)
		r, e := f.engine.Claim(t.Context(), "laptop", "", "laptop", "", id)
		must(t, r, e)
		var run string
		f.engine.View(func(s *flow.State) { run = s.Slices[id].RunID })
		ok(f.engine.Submit(t.Context(), "laptop", "", run, "metronome/"+id))
	}

	settings := flow.PartialMergeSettings{AutoTiers: new([]int{tier}), AutoMergeDelay: new("1s")}
	login := "pat"
	if delegate {
		login = "example[bot]"
		settings.Approvers = new([]string{"example"})
	}
	result, err := f.engine.SetMergeSettings(t.Context(), "operator", "", "default", settings)
	must(t, result, err)
	if overlap {
		result, err = f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{TrustedBots: new([]string{"example"}), RequiredAIReviewers: new([]string{"example"})})
		must(t, result, err)
	}
	for i := range count {
		head := strings.Repeat(fmt.Sprintf("%x", 11+i), 40)
		pr := &github.Snapshot{Repo: "acme/app", Number: 7 + i, HeadSHA: head, State: github.PROpen, HeadChecks: github.ChecksSuccess, Mergeable: "MERGEABLE", MergeState: "CLEAN", ReviewDecision: "APPROVED", Reviews: []github.Review{{ID: fmt.Sprintf("review-%d", i), Author: login, AuthorPerson: !delegate, AuthorBot: delegate, CommitSHA: head, State: github.ReviewApproved, SubmittedAt: f.now.Add(-time.Minute)}}}
		f.source[fmt.Sprintf("acme/app metronome/I1.%d", i+1)] = pr
		f.reviews.prs[fmt.Sprintf("acme/app#%d", pr.Number)] = pr
	}
	if len(requiredAI) > 0 && requiredAI[0] {
		r, e := f.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"review-agent"})})
		must(t, r, e)
		for _, pr := range f.source {
			pr.Reviews = append(pr.Reviews, github.Review{ID: "ai-review", Author: "review-agent[bot]", AuthorBot: true, CommitSHA: pr.HeadSHA, State: github.ReviewCommented, SubmittedAt: f.now.Add(-time.Minute)})
		}
	}
	f.handler = api.Handler(f.engine)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/github/auto-merge-result" && f.loseResult {
			http.Error(w, "unavailable", 503)
			return
		}
		if r.URL.Path == "/v1/github/auto-merge-start" && f.responseMode != "" {
			data, _ := io.ReadAll(r.Body)
			var req flow.AutoMergeStart
			_ = json.Unmarshal(data, &req)
			if f.responseMode == "wrong nonce" {
				req.AttemptID = "wrong"
			}
			payload, _ := json.Marshal(flow.AutoMergeAttempt{AutoMergeStart: req})
			out := flow.Result{Duplicate: f.responseMode == "duplicate", Events: []flow.Event{{Type: flow.EvAutoMergeAttempted, Data: payload}}}
			if f.responseMode == "empty" {
				out.Events = nil
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		f.handler.ServeHTTP(w, r)
		if r.URL.Path == "/v1/github/auto-merge-start" && f.afterStart != nil {
			f.afterStart()
		}
	})}}}
	f.poller = github.Poller{Client: client, Source: f.source, Reviews: f.reviews, Merger: f.merger, Now: func() time.Time { return f.now }}
	return f
}
func (f *executionFixture) poll() github.PollResult {
	f.t.Helper()
	out, err := f.poller.Once(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}
func TestPollExecutesFencedAutoMerge(t *testing.T) {
	for _, test := range []struct {
		name              string
		tier              int
		delegate, overlap bool
	}{{"tier2 delegate", 2, true, false}, {"overlapping bot", 2, true, true}, {"tier2 human", 2, false, false}, {"plan gate tier1", 1, false, false}, {"explicit tier3", 3, false, false}} {
		t.Run(test.name, func(t *testing.T) {
			f := newExecutionFixture(t, test.tier, test.delegate, test.overlap, 1)
			res := f.poll()
			if len(res.Errors) != 0 {
				t.Fatal(res.Errors, res.Notes)
			}
			sl := f.view()
			if f.merger.puts != 1 || sl.Status != flow.SliceMerged || f.merger.target.Head != strings.Repeat("b", 40) || f.merger.previews != 2 {
				t.Fatal("merge execution", f.merger, sl, res)
			}
			found := false
			for _, ev := range f.engine.EventsAfter(0, 0) {
				if ev.Type == flow.EvPRMerged {
					var p struct {
						AutoMerge *flow.AutoMergeRecord `json:"auto_merge"`
					}
					_ = json.Unmarshal(ev.Data, &p)
					if p.AutoMerge == nil || p.AutoMerge.Tier != test.tier || !p.AutoMerge.Policy.AutoTierAllowed(test.tier) {
						t.Fatal(string(ev.Data))
					}
					kind, by := "human", "pat"
					if test.delegate {
						kind, by = "delegate", "example[bot]"
					}
					if p.AutoMerge.ApprovedBy != by || p.AutoMerge.ApprovedKind != kind {
						t.Fatal(string(ev.Data))
					}
					found = true
				}
			}
			if !found {
				t.Fatal("no provenance")
			}
			for range 2 {
				f.poll()
			}
			if f.merger.puts != 1 {
				t.Fatal("duplicate PUT")
			}
		})
	}
}
func TestPollAutoMergeCarriesClassicProtection(t *testing.T) {
	for _, setting := range []string{"evaluate", "refuse", ""} {
		t.Run("setting "+setting, func(t *testing.T) {
			f := newExecutionFixture(t, 2, false, false, 1)
			if setting != "" {
				result, err := f.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{ClassicProtection: new(setting)})
				must(t, result, err)
			}
			if res := f.poll(); len(res.Errors) != 0 {
				t.Fatal(res.Errors, res.Notes)
			}
			want := ""
			if setting == "evaluate" {
				want = "evaluate"
			}
			if f.merger.puts != 1 || f.merger.target.ClassicProtection != want {
				t.Fatalf("puts = %d, target = %+v", f.merger.puts, f.merger.target)
			}
		})
	}
}
func TestPollLiveGatesBeforeAndAfterAttempt(t *testing.T) {
	for _, stage := range []string{"hold", "after start"} {
		for _, gate := range []string{"head", "closed", "draft", "checks", "mergeability", "changes requested", "dismissed", "wrong author", "unknown author", "read only", "permission error", "unresolved", "activity gap", "activity truncated", "activity error", "required AI", "100 reviews", "preview refusal", "preview transient", "sibling review", "sibling checks", "review required", "decision changes requested", "decision missing", "decision unknown", "activity decision mismatch", "activity decision missing", "sibling decision", "policy"} {
			t.Run(stage+"/"+gate, func(t *testing.T) {
				count := 1
				if gate == "sibling review" || gate == "sibling checks" || gate == "sibling decision" {
					count = 2
				}
				f := newExecutionFixture(t, 1, false, false, count, gate == "required AI")
				mutate := func() {
					pr := f.source["acme/app metronome/I1.1"]
					switch gate {
					case "head":
						pr.HeadSHA = strings.Repeat("c", 40)
					case "closed":
						pr.State = github.PRClosed
					case "draft":
						pr.Draft = true
					case "checks":
						pr.HeadChecks = github.ChecksFailure
					case "mergeability":
						pr.Mergeable = "CONFLICTING"
					case "changes requested":
						pr.Reviews[0].State = github.ReviewChangesRequested
					case "dismissed":
						pr.Reviews[0].State = github.ReviewDismissed
					case "wrong author":
						pr.Reviews[0].Author = "other"
					case "unknown author":
						pr.Reviews[0].AuthorPerson = false
					case "read only":
						f.reviews.write = false
					case "permission error":
						f.reviews.err = errors.New("permission unavailable")
					case "unresolved":
						f.reviews.thread = true
					case "activity gap":
						f.reviews.gap = true
					case "activity truncated":
						f.reviews.truncated = true
					case "activity error":
						f.reviews.activityErr = errors.New("read unavailable")
					case "required AI":
						pr.Reviews = pr.Reviews[:1]
					case "100 reviews":
						for len(pr.Reviews) < 100 {
							pr.Reviews = append(pr.Reviews, pr.Reviews[0])
						}
					case "preview refusal":
						f.merger.err = github.ErrMergeRefused
					case "preview transient":
						f.merger.err = errors.New("GitHub unavailable")
					case "sibling review":
						f.source["acme/app metronome/I1.2"].Reviews[0].State = github.ReviewDismissed
					case "sibling checks":
						f.source["acme/app metronome/I1.2"].HeadChecks = github.ChecksFailure
					case "review required":
						pr.ReviewDecision = "REVIEW_REQUIRED"
					case "decision changes requested":
						pr.ReviewDecision = "CHANGES_REQUESTED"
					case "decision missing":
						pr.ReviewDecisionUnknown = true
					case "decision unknown":
						pr.ReviewDecision = "FUTURE"
					case "activity decision mismatch":
						f.reviews.decision = new("REVIEW_REQUIRED")
					case "activity decision missing":
						f.reviews.decisionUnknown = true
					case "sibling decision":
						f.source["acme/app metronome/I1.2"].ReviewDecision = "REVIEW_REQUIRED"
					case "policy":
						r, err := f.engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{})})
						must(t, r, err)
					}
				}
				var started flow.AutoMergeStart
				before := f.engine.LastSeq()
				if stage == "hold" {
					mutate()
				} else {
					f.afterStart = func() {
						sl := f.view()
						if sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID == "" || sl.LastAutoMergeAttempt == nil || sl.LastAutoMergeAttempt.Outcome != "" {
							t.Fatal("gate mutation requires a recorded pending attempt", sl)
						}
						started = sl.LastAutoMergeAttempt.AutoMergeStart
						if started.AttemptID != sl.AutoMergeHold.AttemptID || started.HeadSHA != sl.PR.HeadSHA {
							t.Fatal("attempt does not match active hold and head", sl)
						}
						mutate()
					}
				}
				out := f.poll()
				if f.merger.puts != 0 {
					t.Fatal("gate change allowed merge", gate)
				}
				sl := f.view()
				if stage == "after start" {
					if started.AttemptID == "" || sl.LastAutoMergeAttempt == nil || sl.LastAutoMergeAttempt.AutoMergeStart != started || sl.LastAutoMergeAttempt.Outcome != "failed" || sl.AutoMergeHold != nil || sl.AutoMergeHoldAsk != nil || sl.AutoMergeManualHead != started.HeadSHA {
						t.Fatal("gate change must finalize the recorded attempt as failed", started, sl, out)
					}
					attempts, failures := 0, 0
					for _, event := range f.engine.EventsAfter(before, 0) {
						switch event.Type {
						case flow.EvAutoMergeAttempted:
							var attempt flow.AutoMergeAttempt
							if err := json.Unmarshal(event.Data, &attempt); err != nil {
								t.Fatal(err)
							}
							if attempt.AutoMergeStart == started {
								attempts++
							}
						case flow.EvAutoMergeFailed:
							var result flow.AutoMergeResult
							if err := json.Unmarshal(event.Data, &result); err != nil {
								t.Fatal(err)
							}
							if result.AutoMergeStart == started && result.Outcome == "failed" {
								failures++
							}
						}
					}
					if attempts != 1 || failures != 1 {
						t.Fatal("missing matching attempt/failure events", attempts, failures, out)
					}
					unready := false
					switch gate {
					case "head", "closed", "draft", "checks", "mergeability", "changes requested", "dismissed", "wrong author", "unresolved", "required AI", "sibling review", "sibling checks", "review required", "decision changes requested", "decision unknown", "sibling decision":
						unready = true
					}
					if unready {
						if sl.MergeAsk != nil {
							t.Fatal("unready PR advertises manual readiness", sl)
						}
						withdrawn := false
						for _, event := range f.engine.EventsAfter(before, 0) {
							if event.Type == flow.EvFlagResolved {
								var resolved struct {
									Answer string `json:"answer"`
								}
								if err := json.Unmarshal(event.Data, &resolved); err != nil {
									t.Fatal(err)
								}
								if resolved.Answer == "live merge readiness lost" {
									withdrawn = true
								}
							}
						}
						if !withdrawn {
							t.Fatal("missing live readiness withdrawal", out)
						}
					} else if sl.MergeAsk == nil || sl.MergeAsk.Question != "Automatic merge failed; inspect GitHub and merge manually. No automatic retry." {
						t.Fatal("missing explicit manual fallback", sl, out)
					}
				}
				if gate == "closed" || gate == "draft" || gate == "checks" || gate == "mergeability" || gate == "unresolved" || gate == "required AI" || gate == "dismissed" || gate == "sibling review" {
					if sl.AutoMergeHold != nil || sl.MergeAsk != nil {
						t.Fatal("unready PR retained hold or ready ask", sl)
					}
				}
				if stage == "hold" && (gate == "decision missing" || gate == "activity decision missing" || gate == "activity decision mismatch") {
					if sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID != "" || sl.LastAutoMergeAttempt != nil {
						t.Fatal("incomplete decision consumed hold", sl, out)
					}
					for _, event := range f.engine.EventsAfter(before, 0) {
						if event.Type == flow.EvAutoMergeAttempted {
							t.Fatal("incomplete decision authorized an attempt", event)
						}
					}
				}
				if stage == "hold" && (gate == "read only" || gate == "permission error" || gate == "preview refusal") {
					if sl.AutoMergeHold != nil || sl.AutoMergeManualHead == "" || sl.MergeAsk == nil {
						t.Fatal("missing manual fallback", sl)
					}
				}
				if stage == "hold" && (gate == "preview transient" || gate == "activity error") {
					if sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID != "" {
						t.Fatal("transient consumed hold", sl)
					}
					f.merger.err = nil
					f.reviews.activityErr = nil
					f.poll()
					if recovered := f.view(); f.merger.puts != 1 || recovered.Status != flow.SliceMerged {
						t.Fatal("transient read did not recover safely", recovered, f.merger.puts)
					}
				}
			})
		}
	}
}
func TestPollStartResponseNeverReplaysPUT(t *testing.T) {
	for _, mode := range []string{"duplicate", "wrong nonce", "empty"} {
		t.Run(mode, func(t *testing.T) {
			f := newExecutionFixture(t, 1, false, false, 1)
			f.responseMode = mode
			f.poll()
			if f.merger.puts != 0 {
				t.Fatal("unfenced response permitted PUT")
			}
		})
	}
}
func TestPollAttemptsDoNotRetryAfterRestart(t *testing.T) {
	for _, mode := range []string{"crash before PUT", "result POST lost", "failed", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := newExecutionFixture(t, 1, false, false, 1)
			if mode == "crash before PUT" {
				sl := f.view()
				h := sl.AutoMergeHold
				r, e := f.engine.StartAutoMerge(t.Context(), "github", "crash", flow.AutoMergeStart{SliceID: sl.ID, Repo: h.Repo, Number: h.Number, HeadSHA: h.HeadSHA, HoldID: sl.AutoMergeHoldAsk.ID, Generation: h.Generation, AttemptID: "lost", Method: "squash"})
				must(t, r, e)
			} else {
				f.loseResult = mode == "result POST lost"
				f.merger.outcome = github.MergeOutcome{Unknown: mode == "unknown"}
				f.poll()
			}
			before := f.merger.puts
			beforeState := autoExecutionState(f.engine)
			var err error
			f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
			if err != nil {
				t.Fatal(err)
			}
			f.handler = api.Handler(f.engine)
			if after := autoExecutionState(f.engine); after != beforeState {
				t.Fatal("replayed state differs")
			}
			f.poller = github.Poller{Client: f.poller.Client, Source: f.source, Reviews: f.reviews, Merger: f.merger, Now: func() time.Time { return f.now }}
			f.loseResult = false
			if mode == "crash before PUT" || mode == "result POST lost" {
				f.poll()
				if sl := f.view(); sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID == "" {
					t.Fatal("recovered before bound", sl)
				}
			}
			f.now = f.now.Add(flow.AutoMergeRecoveryDelay)
			for range 3 {
				f.poll()
			}
			if sl := f.view(); sl.AutoMergeHold != nil || sl.MergeAsk == nil {
				t.Fatal("no manual recovery", sl)
			}
			if mode == "unknown" {
				f.source["acme/app metronome/I1.1"].State = github.PRMerged
				f.poll()
				if sl := f.view(); sl.Status != flow.SliceMerged {
					t.Fatal("merge not observed", sl)
				}
				found := false
				for _, ev := range f.engine.EventsAfter(0, 0) {
					if ev.Type == flow.EvPRMerged {
						var p struct {
							AutoMerge *flow.AutoMergeRecord `json:"auto_merge"`
						}
						_ = json.Unmarshal(ev.Data, &p)
						if p.AutoMerge == nil || p.AutoMerge.ApprovedBy != "pat" {
							t.Fatal("lost observed provenance", string(ev.Data))
						}
						found = true
					}
				}
				if !found {
					t.Fatal("no observed merge event")
				}
			} else {
				sl := f.view()
				r, e := f.engine.PRRework(t.Context(), "github", "", sl.ID, sl.PR.HeadSHA, flow.ResumeConflictsWithBase, "conflict", flow.ReworkOutcome{})
				must(t, r, e)
			}
			if f.merger.puts != before {
				t.Fatal("restart retried PUT")
			}
		})
	}
}

func (f *executionFixture) view() flow.Slice {
	var sl flow.Slice
	f.engine.View(func(s *flow.State) { sl = s.SliceView("I1.1") })
	return sl
}

func autoExecutionState(engine *flow.Engine) string {
	var data []byte
	engine.View(func(s *flow.State) { data, _ = json.Marshal(s) })
	return string(data)
}

type racingReviews struct{ *executionReviews }

func (r racingReviews) CanWrite(context.Context, string, string) (bool, error) { return true, nil }

type racingMerger struct {
	previews atomic.Int32
	puts     atomic.Int32
	arrived  chan struct{}
	release  chan struct{}
}

func (m *racingMerger) MergePreview(_ context.Context, target github.MergeTarget) (github.MergePreview, error) {
	n := m.previews.Add(1)
	if n <= 2 {
		m.arrived <- struct{}{}
		<-m.release
	}
	return github.MergePreview{Repo: target.Repo, Number: target.Number, Head: target.Head, Method: "squash"}, nil
}
func (m *racingMerger) PutMerge(context.Context, github.MergeTarget, string) (github.MergeOutcome, error) {
	m.puts.Add(1)
	return github.MergeOutcome{Merged: true, SHA: strings.Repeat("a", 40)}, nil
}
func TestRacingPollersSendOneMergePUT(t *testing.T) {
	f := newExecutionFixture(t, 1, false, false, 1)
	safe := racingReviews{f.reviews}
	f.cfg.ApprovalVerifier = github.LiveReviews{Source: safe}
	var err error
	f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	f.handler = api.Handler(f.engine)
	merger := &racingMerger{arrived: make(chan struct{}, 2), release: make(chan struct{})}
	poller := f.poller
	poller.Merger = merger
	poller.Reviews = safe
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := poller
			p.ReviewCache = &github.ReviewCache{}
			_, err := p.Once(t.Context())
			outcomes <- err
		}()
	}
	<-merger.arrived
	<-merger.arrived
	close(merger.release)
	wg.Wait()
	close(outcomes)
	for err := range outcomes {
		if err != nil {
			t.Fatal(err)
		}
	}
	if merger.puts.Load() != 1 {
		t.Fatal("racing pollers PUT count", merger.puts.Load())
	}
}

type executionChecks struct {
	fakeGitHub
	err   error
	reads int
}

func (s *executionChecks) RequiredChecks(_ context.Context, snap *github.Snapshot) error {
	s.reads++
	if s.err != nil {
		return s.err
	}
	snap.HeadChecks = github.ChecksSuccess
	snap.NonRequiredFailing = []string{"optional"}
	return nil
}

func TestPollAutoMergeReadsRequiredChecks(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(fmt.Sprint(unavailable), func(t *testing.T) {
			f := newExecutionFixture(t, 1, false, false, 1)
			checks := &executionChecks{fakeGitHub: f.source}
			if unavailable {
				checks.err = errors.New("required checks unavailable")
			} else {
				f.source["acme/app metronome/I1.1"].HeadChecks = github.ChecksFailure
			}
			f.poller.Source = checks
			f.poll()
			if checks.reads < 2 {
				t.Fatal("missing fresh required checks read", checks.reads)
			}
			if unavailable {
				if f.merger.puts != 0 || f.view().AutoMergeHold == nil || f.view().AutoMergeHold.AttemptID != "" {
					t.Fatal("unavailable read consumed hold", f.view())
				}
			} else if f.merger.puts != 1 {
				t.Fatal("optional failure blocked merge", f.view())
			}
		})
	}
}
func TestPollAutoMergeLooksUpRecordedForkPR(t *testing.T) {
	f := newExecutionFixture(t, 1, false, false, 1)
	pr := f.source["acme/app metronome/I1.1"]
	source := &adoptionSource{prs: map[int]*github.PullRequest{7: {Snapshot: *pr, HeadRepo: "example/app", HeadRef: "metronome/I1.1", CrossRepository: true}}, reads: map[int]int{}, errs: map[int]error{}}
	f.engine.View(func(s *flow.State) { s.Slices["I1.1"].PushRepo = "example/app" })
	f.poller.Adopt = source
	delete(f.source, "acme/app metronome/I1.1")
	f.poll()
	if f.merger.puts != 1 || source.reads[7] < 2 {
		t.Fatal("recorded fork lookup failed", source.reads, f.view())
	}
}

func TestPollCancelsUnreadyHoldBeforeExpiry(t *testing.T) {
	for _, gate := range []string{"closed", "draft", "checks", "mergeability", "unresolved"} {
		t.Run(gate, func(t *testing.T) {
			f := newExecutionFixture(t, 1, false, false, 1)
			f.now = f.now.Add(-time.Second)
			pr := f.source["acme/app metronome/I1.1"]
			switch gate {
			case "closed":
				pr.State = github.PRClosed
			case "draft":
				pr.Draft = true
			case "checks":
				pr.HeadChecks = github.ChecksFailure
			case "mergeability":
				pr.Mergeable = "CONFLICTING"
			case "unresolved":
				f.reviews.thread = true
			}
			f.poll()
			if sl := f.view(); sl.AutoMergeHold != nil || sl.MergeAsk != nil || f.merger.puts != 0 {
				t.Fatal("unready hold not cancelled", sl)
			}
		})
	}
}

func TestPollDismissedApprovalNeverRaisesReadyAskAtExpiry(t *testing.T) {
	for _, subject := range []string{"target", "sibling"} {
		t.Run(subject, func(t *testing.T) {
			count, branch := 1, "acme/app metronome/I1.1"
			if subject == "sibling" {
				count, branch = 2, "acme/app metronome/I1.2"
			}
			f := newExecutionFixture(t, 2, false, false, count)
			before := len(f.engine.EventsAfter(0, 0))
			f.source[branch].Reviews[0].State = github.ReviewDismissed
			f.poll()
			if f.merger.puts != 0 {
				t.Fatal("dismissed approval permitted a merge PUT")
			}
			f.engine.View(func(s *flow.State) {
				for _, id := range s.Items["I1"].Slices {
					sl := s.SliceView(id)
					if sl.AutoMergeHold != nil || sl.MergeAsk != nil {
						t.Fatal("first expiry poll retained hold or advertised readiness", sl)
					}
				}
			})
			for _, event := range f.engine.EventsAfter(0, 0)[before:] {
				if event.Type != flow.EvFlagRaised {
					continue
				}
				var flag struct {
					Ask flow.AskType `json:"ask"`
				}
				if err := json.Unmarshal(event.Data, &flag); err != nil {
					t.Fatal(err)
				}
				if flag.Ask == flow.AskMerge {
					t.Fatal("dismissed review raised a merge ask during expiry", string(event.Data))
				}
			}
		})
	}
}

func TestPollAutoMergeAllowsExplicitEmptyReviewDecision(t *testing.T) {
	for _, stage := range []string{"hold", "after start"} {
		t.Run(stage, func(t *testing.T) {
			f := newExecutionFixture(t, 2, false, false, 1)
			mutate := func() { f.source["acme/app metronome/I1.1"].ReviewDecision = "" }
			if stage == "hold" {
				mutate()
			} else {
				f.afterStart = mutate
			}
			out := f.poll()
			if f.merger.puts != 1 || f.view().Status != flow.SliceMerged || len(out.Errors) != 0 {
				t.Fatal("explicit empty decision blocked eligible merge", f.view(), out)
			}
		})
	}
}

func TestPollLostLiveReviewGatesDoNotReopenManualReadiness(t *testing.T) {
	for _, scenario := range []string{"sibling one hold", "sibling both held", "sibling superseded approval", "human missing AI", "human missing AI after attempt"} {
		t.Run(scenario, func(t *testing.T) {
			sibling := strings.HasPrefix(scenario, "sibling")
			count := 1
			if sibling {
				count = 2
			}
			f := newExecutionFixture(t, 2, false, false, count, !sibling)
			f.poller.ReviewCache = &github.ReviewCache{}
			if scenario == "sibling one hold" {
				sl := f.view()
				r, err := f.engine.MergeReadiness(t.Context(), "github", "", sl.ID, sl.PR.Repo, sl.PR.Number, sl.PR.HeadSHA, "", false, "await sibling readiness")
				must(t, r, err)
			}
			pr := f.source["acme/app metronome/I1.1"]
			mutate := func() { pr.Reviews = pr.Reviews[:1] }
			if sibling {
				pr = f.source["acme/app metronome/I1.2"]
				mutate = func() { pr.Reviews[0].State = github.ReviewDismissed }
				if scenario == "sibling superseded approval" {
					mutate = func() {
						dismissed := pr.Reviews[0]
						dismissed.ID, dismissed.State = "dismissed-review", github.ReviewDismissed
						dismissed.SubmittedAt = f.now
						other := pr.Reviews[0]
						other.ID, other.Author = "other-review", "sam"
						pr.Reviews = append(pr.Reviews, dismissed, other)
					}
				}
			}
			original := append([]github.Review(nil), pr.Reviews...)
			if scenario == "human missing AI after attempt" {
				f.afterStart = mutate
			} else {
				mutate()
			}
			for round := range 3 {
				out := f.poll()
				if f.merger.puts != 0 || len(out.Errors) != 0 {
					t.Fatal("lost live review gate allowed a PUT or failed polling", round, out, f.merger.puts)
				}
				f.engine.View(func(s *flow.State) {
					for _, id := range s.Items["I1"].Slices {
						sl := s.SliceView(id)
						if sl.AutoMergeHold != nil || sl.MergeAsk != nil {
							t.Fatal("unsatisfied live review gate advertised readiness", round, sl)
						}
					}
				})
			}
			before := autoExecutionState(f.engine)
			var err error
			f.engine, err = flow.NewEngine(t.Context(), f.cfg, f.storage, func() time.Time { return f.now })
			if err != nil || autoExecutionState(f.engine) != before {
				t.Fatal("replay changed withdrawn readiness", err)
			}
			f.handler = api.Handler(f.engine)
			f.poller.ReviewCache = &github.ReviewCache{}
			f.afterStart = nil
			f.poll()
			if f.merger.puts != 0 || f.view().MergeAsk != nil {
				t.Fatal("restart reopened readiness without review evidence", f.view())
			}
			pr.Reviews = original
			f.poll()
			sl := f.view()
			if scenario == "human missing AI after attempt" {
				if f.merger.puts != 0 || sl.AutoMergeHold != nil || sl.MergeAsk == nil || sl.AutoMergeManualHead != sl.PR.HeadSHA {
					t.Fatal("restored evidence did not retain manual attempt recovery", sl)
				}
			} else if f.merger.puts != 0 || sl.AutoMergeHold == nil {
				t.Fatal("restored evidence did not restart the veto hold", sl)
			}
		})
	}
}

func TestPollNullOrMissingSnapshotDecisionFailsClosed(t *testing.T) {
	for _, field := range []string{`"reviewDecision":null,`, ""} {
		for _, stage := range []string{"hold", "after start"} {
			t.Run(field+stage, func(t *testing.T) {
				f := newExecutionFixture(t, 2, false, false, 1)
				mutate := func() {
					pr := f.source["acme/app metronome/I1.1"]
					parsed, err := github.ParsePRList(pr.Repo, fmt.Appendf(nil, `[{%s"number":%d,"headRefOid":%q,"state":"OPEN"}]`, field, pr.Number, pr.HeadSHA))
					if err != nil {
						t.Fatal(err)
					}
					pr.ReviewDecision, pr.ReviewDecisionUnknown = parsed.ReviewDecision, parsed.ReviewDecisionUnknown
					f.reviews.decision = new("")
				}
				if stage == "hold" {
					mutate()
				} else {
					f.afterStart = mutate
				}
				f.poll()
				f.poll()
				sl := f.view()
				if f.merger.puts != 0 {
					t.Fatal("unreadable snapshot decision allowed a PUT")
				}
				if stage == "hold" {
					if sl.LastAutoMergeAttempt != nil || sl.AutoMergeHold == nil || sl.AutoMergeHold.AttemptID != "" {
						t.Fatal("unreadable decision consumed retryable hold", sl)
					}
				} else if sl.LastAutoMergeAttempt == nil || sl.LastAutoMergeAttempt.Outcome != "failed" || sl.AutoMergeHold != nil || sl.AutoMergeManualHead != sl.PR.HeadSHA {
					t.Fatal("unreadable decision did not finalize without PUT", sl)
				}
			})
		}
	}
}

func TestPollManualPermissionFallbackSurvivesLiveReadinessChecks(t *testing.T) {
	for _, mode := range []string{"revoked", "permission error"} {
		t.Run(mode, func(t *testing.T) {
			f := newExecutionFixture(t, 2, false, false, 1)
			if mode == "revoked" {
				f.reviews.write = false
			} else {
				f.reviews.err = errors.New("permission read unavailable")
			}
			for round := range 3 {
				f.poll()
				sl := f.view()
				if f.merger.puts != 0 || sl.AutoMergeHold != nil || sl.MergeAsk == nil || sl.AutoMergeManualHead != sl.PR.HeadSHA {
					t.Fatal("live review readiness lost permission-denied manual recovery", round, sl)
				}
			}
			f.reviews.write, f.reviews.err = true, nil
			for range 2 {
				f.poll()
			}
			if sl := f.view(); f.merger.puts != 0 || sl.MergeAsk == nil || sl.AutoMergeHold != nil {
				t.Fatal("restored permission retried automatic merge", sl)
			}
		})
	}
}

func TestPollLiveTriageFeedbackBlocksAutoMerge(t *testing.T) {
	for _, stage := range []string{"hold", "after start"} {
		for _, kind := range []string{"thread", "conversation"} {
			for _, count := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s/%s/slices%d", stage, kind, count), func(t *testing.T) {
					f := newExecutionFixture(t, 2, false, false, count)
					f.reviews.feedbackPR = 7 + count - 1
					mutate := func() {
						c := github.Comment{ID: "feedback", Author: github.Author{Login: "pat", Person: true}, Body: "Please explain this behavior", CreatedAt: f.now}
						if kind == "thread" {
							f.reviews.thread = true
						} else {
							f.reviews.conversation = &c
						}
					}
					if stage == "hold" {
						mutate()
					} else {
						f.afterStart = mutate
					}
					for round := range 2 {
						out := f.poll()
						if f.merger.puts != 0 || len(out.Errors) != 0 {
							t.Fatalf("pending feedback allowed merge: round=%d puts=%d errors=%v", round, f.merger.puts, out.Errors)
						}
						f.engine.View(func(s *flow.State) {
							for _, id := range s.Items["I1"].Slices {
								sl := s.SliceView(id)
								if sl.MergeAsk != nil || sl.AutoMergeHold != nil || sl.Status == flow.SliceMerged {
									t.Fatalf("pending feedback advertised merge readiness: round=%d slice=%s status=%s ask=%v hold=%v", round, id, sl.Status, sl.MergeAsk, sl.AutoMergeHold)
								}
							}
						})
					}
				})
			}
		}
	}
}
