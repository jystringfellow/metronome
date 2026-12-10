package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type pollBoardTransport struct {
	t     *testing.T
	board api.Board
}

func (transport pollBoardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "GET" || req.URL.Path != "/v1/board" {
		transport.t.Fatal(req.Method, req.URL.Path)
	}
	data, err := json.Marshal(transport.board)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func TestInstanceGitHubPollPassesReviewPageBudget(t *testing.T) {
	for _, field := range []string{"", `,"review_page_budget":1`} {
		cfg, err := instance.Parse(strings.NewReader(`{"version":1,"actor":"github","github_poll":{"every":"1m"` + field + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		var calls int
		gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "isRequired") {
				return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"abc","commits":{"nodes":[{"commit":{"oid":"abc","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[{"__typename":"StatusContext","context":"CI","state":"SUCCESS","isRequired":true}]}}}}]}}}}}`), nil
			}
			if args[0] == "pr" {
				return []byte(`[{"number":7,"state":"OPEN","reviewDecision":"","isDraft":true,"headRefOid":"abc","reviews":[` + strings.Repeat(`{},`, 99) + `{}],"statusCheckRollup":[{"__typename":"StatusContext","state":"SUCCESS"}]}]`), nil
			}
			calls++
			if calls == 1 {
				return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"abc","reviews":{"totalCount":2,"nodes":[{"id":"R1"}],"pageInfo":{"hasNextPage":true,"endCursor":"cursor"}}}}}}`), nil
			}
			if !slices.Contains(args, "after=cursor") {
				t.Fatal(args)
			}
			return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"abc","reviews":{"totalCount":2,"nodes":[{"id":"R2"}]}}}}}`), nil
		}}
		sl := flow.Slice{ID: "I1.1", Repo: "acme/app", Branch: "metronome/I1.1", Status: flow.SliceApproved,
			PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "abc", ChecksRecorded: true, ChecksGreen: true}}
		var output bytes.Buffer
		local := app{out: &output, errOut: &output, prs: gh, pullRequests: gh, reviews: gh,
			client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: pollBoardTransport{t, api.Board{Slices: []flow.Slice{sl}}}}}}
		loops := local.instanceLoops(cfg)
		if len(loops) != 1 || loops[0].Kind != "github_poll" {
			t.Fatal(loops)
		}
		err = loops[0].Round(t.Context())
		if strings.Contains(output.String(), "required-check data unavailable") {
			t.Fatalf("unexpected required-check fallback for config %q:\n%s", field, output.String())
		}
		if field == "" && (err != nil || calls != 2) {
			t.Fatal(field, calls, err, output.String())
		}
		if field != "" && (err == nil || calls != 1 || !strings.Contains(output.String(), "snapshot.reviews 1/2 (budget exhausted)")) {
			t.Fatal(field, calls, err, output.String())
		}
	}
}

func TestInstanceConfigPinsLegacySettingsOnce(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	configPath := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(configPath, []byte(`{"version":1,"workstreams":[{"name":"default","limits":{"ready":10},"merge":{"on_behind":"update"},"release":{"claim_tiers":"2_and_3"},"review":{"changes_requested":true,"trusted_bots":["example-bot"]}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	legacy := flow.Event{ID: "legacy", Type: flow.EvWorkstreamReviewSet, Data: []byte(`{"workstream":"default","settings":{"changes_requested":true,"command":"/metronome fix","quiet_seconds":600,"trust":"auto","trusted_bots":["example-bot"]}}`)}
	if _, err := storage.Append(ctx, []flow.Event{legacy}); err != nil {
		t.Fatal(err)
	}
	read := func(engine *flow.Engine) flow.WorkstreamView {
		var result flow.WorkstreamView
		engine.View(func(state *flow.State) { result = state.WorkstreamViews()[0] })
		result.Sources = nil
		return result
	}
	for _, wantNew := range []int{4, 0} {
		cfg, err := instance.Load(configPath)
		if err != nil {
			t.Fatal(err)
		}
		engine, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
		if err != nil {
			t.Fatal(err)
		}
		before := read(engine)
		previous, err := storage.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		service := app{client: &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}, out: io.Discard}
		if err := service.applyInstance(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if after := read(engine); !reflect.DeepEqual(before, after) {
			t.Fatal(before, after)
		}
		events, err := storage.Load(ctx)
		if err != nil || len(events)-len(previous) != wantNew {
			t.Fatal(events, err)
		}
		if wantNew > 0 {
			var types []string
			for _, event := range events[len(previous):] {
				types = append(types, event.Type)
			}
			if !slices.Equal(types, []string{flow.EvWorkstreamLimitsSet, flow.EvWorkstreamReleaseSet, flow.EvWorkstreamMergeSet, flow.EvWorkstreamReviewSet}) {
				t.Fatal(types)
			}
		}
	}
}

func TestInstanceOwnerOnClaimOverridesPersistedDriver(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	config := flow.DefaultConfig()
	config.Operators = []string{"operator"}
	engine, err := flow.NewEngine(ctx, config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	service := app{client: &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(engine))}, out: &output}
	list := func(want string) {
		t.Helper()
		output.Reset()
		if err := service.workstream(ctx, []string{"list", "--json"}); err != nil {
			t.Fatal(err)
		}
		var views []flow.WorkstreamView
		if err := json.Unmarshal(output.Bytes(), &views); err != nil || len(views) != 1 || views[0].OwnerOnClaim != want {
			t.Fatal(output.String(), err)
		}
	}
	list("keep")
	output.Reset()
	if err := service.workstream(ctx, []string{"set", "default", "--owner-on-claim", "driver"}); err != nil {
		t.Fatal(err)
	}
	engine, err = flow.NewEngine(ctx, config, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.client.Actor = "instance"
	service.client.HTTP = api.LocalHTTP(api.Handler(engine))
	list("driver")
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"workstreams":[{"name":"default","owner_on_claim":"keep"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := instance.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := service.applyInstance(ctx, cfg); err != nil || output.String() != "config: workstream default owner_on_claim set\n" {
		t.Fatal(output.String(), err)
	}
	list("keep")
}

type flushSink struct {
	attempts *[]string
	err      error
}

func (sink flushSink) Write(data []byte) (int, error) {
	*sink.attempts = append(*sink.attempts, string(data))
	if strings.HasPrefix(string(data), "example: partial ") {
		return 0, sink.err
	}
	return len(data), nil
}

func TestInstanceNotifyRulesRegistration(t *testing.T) {
	local := &app{client: &api.Client{}, out: io.Discard, errOut: io.Discard}
	for _, rules := range []string{"", `,"rules":false`, `,"rules":true`} {
		cfg, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"default","notify":{"every":"1s","command":["example"]` + rules + `}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		var names, kinds []string
		for _, loop := range local.instanceLoops(cfg) {
			names, kinds = append(names, loop.Name), append(kinds, loop.Kind)
		}
		wantNames, wantKinds := []string{"notify default"}, []string{"notify"}
		if cfg.Workstreams[0].Notify.Rules {
			wantNames, wantKinds = append(wantNames, "notify-rules default"), append(wantKinds, "notify_rules")
		}
		if !slices.Equal(names, wantNames) || !slices.Equal(kinds, wantKinds) {
			t.Fatal(rules, names, kinds)
		}
	}
}

func TestBuildLoopIgnoresDeferredFlushErrors(t *testing.T) {
	roundFailure := errors.New("private-value round failed")
	for _, tc := range []struct {
		name     string
		redact   func(string) string
		roundErr error
		wantLine string
		wantErr  string
	}{
		{name: "successful round", wantLine: "[redacted]"},
		{name: "app-redacted error", roundErr: roundFailure, wantLine: "[redacted]", wantErr: "[redacted] round failed"},
		{name: "loop-specific redaction", roundErr: roundFailure, wantLine: "[hidden]", wantErr: roundFailure.Error(),
			redact: func(text string) string { return strings.ReplaceAll(text, "private-value", "[hidden]") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts []string
			stdoutErr, stderrErr := errors.New("stdout sink failed"), errors.New("stderr sink failed")
			service := app{
				client: &api.Client{}, envSecrets: []string{"private-value"},
				out: flushSink{&attempts, stdoutErr}, errOut: flushSink{&attempts, stderrErr},
			}
			loop := service.buildLoop(supervise.Loop{Name: "example", Redact: tc.redact}, instance.Schedule{}, func(_ context.Context, local *app) error {
				if _, err := io.WriteString(local.out, "partial stdout private-value"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(local.errOut, "partial stderr private-value"); err != nil {
					t.Fatal(err)
				}
				if len(attempts) != 0 {
					t.Fatalf("partial lines reached the sinks before flush: %q", attempts)
				}
				return tc.roundErr
			})
			err := loop.Round(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("round error = %v, want %q", err, tc.wantErr)
			}
			if tc.redact != nil && err != roundFailure {
				t.Fatalf("loop-specific round error lost its identity: %v", err)
			}
			if want := []string{"example: partial stderr " + tc.wantLine + "\n", "example: partial stdout " + tc.wantLine + "\n"}; !slices.Equal(attempts, want) {
				t.Fatalf("flush attempts = %q, want %q", attempts, want)
			}
		})
	}
}

func TestInstanceLiveApprovalUsesReviewPageBudget(t *testing.T) {
	for _, config := range []string{`{"version":1}`, `{"version":1,"github_poll":{"every":"1m"}}`, `{"version":1,"github_poll":{"every":"1m","review_page_budget":1}}`} {
		t.Run(config, func(t *testing.T) {
			cfg, err := instance.Parse(strings.NewReader(config))
			if err != nil {
				t.Fatal(err)
			}
			calls, permissions := 0, 0
			gh := github.GH{ReviewPageBudget: 7, Run: func(_ context.Context, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[0] == "api" && strings.HasSuffix(args[1], "/collaborators/rev/permission") {
					permissions++
					return []byte(`{"permission":"write"}`), nil
				}
				if len(args) < 2 || args[0] != "api" || args[1] != "graphql" {
					t.Fatalf("unexpected GitHub operation: %v", args)
				}
				calls++
				if calls == 1 {
					return []byte(`{"data":{"viewer":{"login":"poller"},"repository":{"visibility":"PRIVATE","pullRequest":{"reviewDecision":"","headRefOid":"head","author":{"login":"runner","__typename":"User"},"reviewThreads":{"totalCount":0,"nodes":[]},"comments":{"totalCount":0,"nodes":[]},"reviews":{"totalCount":2,"pageInfo":{"hasPreviousPage":true,"startCursor":"cursor"},"nodes":[{"id":"R2","author":{"login":"rev","__typename":"User"},"submittedAt":"2026-01-02T00:00:00Z","state":"APPROVED","commit":{"oid":"head"}}]}}}}}`), nil
				}
				if !slices.Contains(args, "withReviews=true") {
					t.Fatal(args)
				}
				return []byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"","headRefOid":"head","reviewThreads":{"totalCount":0,"nodes":[],"pageInfo":{}},"comments":{"totalCount":0,"nodes":[],"pageInfo":{}},"reviews":{"totalCount":2,"pageInfo":{},"nodes":[{"id":"R2","author":{"login":"rev","__typename":"User"},"submittedAt":"2026-01-02T00:00:00Z","state":"APPROVED","commit":{"oid":"head"}},{"id":"R1","author":{"login":"rev","__typename":"User"},"submittedAt":"2026-01-01T00:00:00Z","state":"COMMENTED","commit":{"oid":"head"}}]}}}}}`), nil
			}}
			local := app{reviews: gh}
			reader := local.liveReviews(cfg)
			if gh.ReviewPageBudget != 7 || local.reviews.(github.GH).ReviewPageBudget != 7 {
				t.Fatal("review budget mutated shared source")
			}
			flowConfig := flow.DefaultConfig()
			flowConfig.ApprovalVerifier = reader
			flowConfig.Operators = []string{"operator"}
			eng, err := flow.NewEngine(t.Context(), flowConfig, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			ok := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ok(eng.SyncBacklog(t.Context(), "source", "", "", []flow.BacklogItem{{Ref: "example-1", Title: "Example", Owner: "pat"}}))
			ok(eng.StartPlan(t.Context(), "planner", "", "", "I1"))
			ok(eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
			ok(eng.ApprovePlan(t.Context(), "pat", "", "I1", new(1)))
			ok(eng.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{AutoTiers: new([]int{1})}))
			result, err := eng.Claim(t.Context(), "runner", "", "runner", "", "")
			ok(result, err)
			claim, found := flow.ClaimFrom(result)
			if !found {
				t.Fatal(result)
			}
			ok(eng.Submit(t.Context(), "runner", "", claim.RunID, "metronome/I1.1"))
			ok(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "head"))
			ok(eng.ChecksCompleted(t.Context(), "github", "", "I1.1", "head", true))
			ok(eng.ReadyForReview(t.Context(), "github", "", "I1.1"))
			ok(eng.PRApprovedWith(t.Context(), "github", "", "I1.1", "head", "rev", "User", true))
			before := eng.LastSeq()
			_, readinessErr := eng.MergeReadiness(t.Context(), "github", "readiness", "I1.1", "acme/app", 7, "head", "", true, "")
			budget := github.DefaultReviewPageBudget
			if cfg.GitHubPoll != nil {
				budget = cfg.GitHubPoll.Budget()
			}
			unchanged := eng.LastSeq() == before && !eng.Seen("readiness")
			eng.View(func(s *flow.State) {
				sl := s.SliceView("I1.1")
				if budget == 1 {
					if readinessErr == nil || !unchanged || calls != 1 || permissions != 0 || sl.AutoMergeHold != nil || sl.MergeAsk != nil {
						t.Fatal(calls, permissions, sl)
					}
				} else if readinessErr != nil || calls != 2 || permissions == 0 || sl.AutoMergeHold == nil || sl.MergeAsk != nil {
					t.Fatal(calls, permissions, sl)
				}
			})
		})
	}
}

func TestInstanceArchivedDeclarationPreflight(t *testing.T) {
	for _, declarations := range []string{`[{"name":"old"}]`, `[{"name":"new"},{"name":"default","limits":{"ready":1}},{"name":"old"}]`} {
		cfg, err := instance.Parse(strings.NewReader(`{"version":1,"workstreams":` + declarations + `}`))
		if err != nil {
			t.Fatal(err)
		}
		config := flow.DefaultConfig()
		config.Operators = []string{"operator"}
		engine, err := flow.NewEngine(t.Context(), config, store.NewMemory(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = engine.CreateWorkstream(t.Context(), "operator", "", "old", flow.PartialLimits{}); err != nil {
			t.Fatal(err)
		}
		if _, err = engine.ArchiveWorkstream(t.Context(), "operator", "", "old"); err != nil {
			t.Fatal(err)
		}
		service := app{client: &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(engine))}, out: io.Discard}
		before := engine.LastSeq()
		err = service.applyInstance(t.Context(), cfg)
		if err == nil || !strings.Contains(err.Error(), "old") || before != engine.LastSeq() {
			t.Fatalf("preflight: %v seq %d -> %d", err, before, engine.LastSeq())
		}
	}
}

func TestServeArchivedDeclaration(t *testing.T) {
	cleanStartupEnv(t)
	path := filepath.Join(t.TempDir(), "events.db")
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := flow.NewEngine(t.Context(), cfg, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = engine.CreateWorkstream(t.Context(), "operator", "", "old", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err = engine.ArchiveWorkstream(t.Context(), "operator", "", "old"); err != nil {
		t.Fatal(err)
	}
	before, err := db.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	config := startupConfig(t, `{"version":1,"actor":"operator","operators":["operator"],"workstreams":[{"name":"new"},{"name":"old"}]}`)
	var output bytes.Buffer
	code := Run(t.Context(), []string{"serve", "--config", config, "--db", path, "--addr", "127.0.0.1:0"}, &output, &output)
	if code == 0 || !strings.Contains(output.String(), "archived workstreams: old") {
		t.Fatal(code, output.String())
	}
	db, err = store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after, err := db.Load(t.Context())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("startup changed event log", err)
	}
}

type closedRetainedPRSource struct {
	github.PRSource
	pr    github.PullRequest
	reads int
}

func (source *closedRetainedPRSource) PR(context.Context, string, int) (*github.PullRequest, error) {
	source.reads++
	return &source.pr, nil
}

func TestInstanceGitHubPollRetainsDroppedPRTracker(t *testing.T) {
	for _, field := range []string{"", `,"dropped_pr_closed_window":"1m"`} {
		t.Run(field, func(t *testing.T) {
			cfg, err := instance.Parse(strings.NewReader(`{"version":1,"actor":"github","github_poll":{"every":"1m"` + field + `}}`))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			now := start
			source := &closedRetainedPRSource{pr: github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed, ClosedAt: start}}}
			sl := flow.Slice{ID: "I1.1", ItemID: "I1", Status: flow.SliceDropped, PR: &flow.PR{Repo: "acme/app", Number: 7}}
			var output bytes.Buffer
			local := app{out: &output, errOut: &output, pullRequests: source, now: func() time.Time { return now },
				client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: pollBoardTransport{t, api.Board{Slices: []flow.Slice{sl}}}}}}
			loop := local.instanceLoops(cfg)[0]
			round := func(want int) {
				t.Helper()
				if err := loop.Round(t.Context()); err != nil || source.reads != want {
					t.Fatal(now, err, source.reads, output.String())
				}
			}
			round(1)
			now = start.Add(30 * time.Second)
			round(1)
			// The default must keep observing after a minute; the custom window retires.
			now = start.Add(time.Minute)
			if field != "" {
				round(2)
			} else {
				round(1)
			}
			now = start.Add(5 * time.Minute)
			round(2)
			now = start.Add(168 * time.Hour)
			if field == "" {
				round(3)
			} else {
				round(2)
			}
			reads := source.reads
			now = now.Add(24 * time.Hour)
			round(reads)
			loop = local.instanceLoops(cfg)[0]
			round(reads + 1) // A new loop lifetime permits one fresh, already-stale read.
			round(reads + 1)
		})
	}
}

func TestReviewPollerDroppedPRConfiguration(t *testing.T) {
	local := app{}
	tracker := &github.DroppedPRTracker{}
	skipped := &github.SkippedCommands{}
	cache := &github.ReviewCache{}
	promotions := &github.DraftPromotionTracker{}
	poller := local.reviewPoller(nil, 3, skipped, time.Minute, tracker, promotions, cache)
	if poller.DroppedPRs != tracker || poller.DroppedPRClosedWindow != time.Minute || poller.Skipped != skipped || poller.ReviewCache != cache || poller.DraftPromotions != promotions || poller.Drafts != nil {
		t.Fatal(poller)
	}
}

func TestGitHubPollOneShotHasFreshDroppedPRTracker(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	source := &closedRetainedPRSource{pr: github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 7, State: github.PRClosed, ClosedAt: now.Add(-time.Hour)}}}
	sl := flow.Slice{ID: "I1.1", ItemID: "I1", Status: flow.SliceDropped, PR: &flow.PR{Repo: "acme/app", Number: 7}}
	var output bytes.Buffer
	local := app{out: &output, errOut: &output, pullRequests: source, now: func() time.Time { return now },
		client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: pollBoardTransport{t, api.Board{Slices: []flow.Slice{sl}}}}}}
	for i := 1; i <= 2; i++ {
		if err := local.githubPoll(t.Context(), []string{"--dropped-pr-closed-window", "1m"}); err != nil || source.reads != i {
			t.Fatal(err, source.reads)
		}
	}
}

func TestReviewPollerWiresIntegrationMerger(t *testing.T) {
	gh := github.GH{}
	local := app{prs: gh, credentials: &credentials{getenv: func(key string) string {
		if key == "GH_HOST" {
			return "git.example.com"
		}
		return ""
	}}}
	poller := local.reviewPoller(nil, 3, nil, 0, nil, nil, nil)
	if _, ok := poller.Merger.(github.GH); !ok || poller.MergeHost != "git.example.com" {
		t.Fatal("integration merge capability or host missing", poller)
	}
	if _, ok := poller.Drafts.(github.GH); !ok {
		t.Fatal("draft promoter missing", poller)
	}
}
