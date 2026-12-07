package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	"golang.org/x/sys/unix"
)

const (
	testTeamChannel  = "#example-private-channel"
	testTeamMention  = "@example-private-mention"
	testRouteChannel = "#routed-private-channel"
	testRouteMention = "@routed-private-mention"
	testTeamHead     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testTeamNextHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type teamNotifyAttempt struct {
	teamNoticeBatch
	Payload       json.RawMessage
	File          string
	FileMode      os.FileMode
	DirectoryMode os.FileMode
	Credentials   []string
}

type teamRouteAttempt struct {
	teamRouteInput
	Payload       json.RawMessage
	File          string
	FileMode      os.FileMode
	DirectoryMode os.FileMode
	Credentials   []string
}

func TestTeamRouteHelperProcess(t *testing.T) {
	dir := os.Getenv("EXAMPLE_TEAM_NOTIFY_TEST")
	if dir == "" {
		return
	}
	if _, ok := os.LookupEnv("METRONOME_NOTICE_STATE"); ok {
		t.Fatal("route command received notice state")
	}
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	file := os.Getenv("METRONOME_REPOS")
	data, err := os.ReadFile(file)
	check(err)
	var attempt teamRouteAttempt
	check(json.Unmarshal(data, &attempt))
	attempt.Payload = data
	fileInfo, err := os.Stat(file)
	check(err)
	dirInfo, err := os.Stat(filepath.Dir(file))
	check(err)
	attempt.File, attempt.FileMode, attempt.DirectoryMode = file, fileInfo.Mode().Perm(), dirInfo.Mode().Perm()
	for _, key := range notifyCredentialKeys {
		if _, ok := os.LookupEnv(key); ok {
			attempt.Credentials = append(attempt.Credentials, key)
		}
	}
	encoded, err := json.Marshal(attempt)
	check(err)
	check(os.WriteFile(filepath.Join(dir, "route-attempt"), encoded, 0600))
	log, err := os.OpenFile(filepath.Join(dir, "route-attempts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	check(err)
	_, err = log.Write(append(encoded, '\n'))
	check(err)
	check(log.Close())
	mode, err := os.ReadFile(filepath.Join(dir, "route-mode"))
	check(err)
	fmt.Fprintln(os.Stderr, testRouteChannel, testRouteMention)
	switch string(mode) {
	case "fail":
		fmt.Println(testRouteChannel)
		os.Exit(1)
	case "oversized":
		fmt.Print(strings.Repeat(testRouteMention, maxNotifyReport))
	default:
		data, err := os.ReadFile(filepath.Join(dir, "route-output"))
		check(err)
		_, err = os.Stdout.Write(data)
		check(err)
	}
	os.Exit(0)
}

func hasPrivateTeamDetails(data string) bool {
	for _, value := range []string{testTeamChannel, testTeamMention, testRouteChannel, testRouteMention} {
		if strings.Contains(data, value) {
			return true
		}
	}
	return false
}

func TestTeamNotifyHelperProcess(t *testing.T) {
	dir := os.Getenv("EXAMPLE_TEAM_NOTIFY_TEST")
	if dir == "" {
		return
	}
	check := func(err error) {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	file := os.Getenv("METRONOME_TEAM_NOTICES")
	data, err := os.ReadFile(file)
	check(err)
	var attempt teamNotifyAttempt
	check(json.Unmarshal(data, &attempt.teamNoticeBatch))
	attempt.Payload = data
	fileInfo, err := os.Stat(file)
	check(err)
	dirInfo, err := os.Stat(filepath.Dir(file))
	check(err)
	attempt.File, attempt.FileMode, attempt.DirectoryMode = file, fileInfo.Mode().Perm(), dirInfo.Mode().Perm()
	for _, key := range notifyCredentialKeys {
		if _, ok := os.LookupEnv(key); ok {
			attempt.Credentials = append(attempt.Credentials, key)
		}
	}
	encoded, err := json.Marshal(attempt)
	check(err)
	check(os.WriteFile(filepath.Join(dir, "attempt"), encoded, 0600))
	mode, err := os.ReadFile(filepath.Join(dir, "mode"))
	check(err)
	statePath := os.Getenv("METRONOME_NOTICE_STATE")
	stateInfo, err := os.Stat(statePath)
	check(err)
	if stateInfo.Mode().Perm() != 0600 || filepath.Dir(statePath) != filepath.Dir(file) {
		os.Exit(2)
	}
	stateData, err := os.ReadFile(statePath)
	check(err)
	check(os.WriteFile(filepath.Join(dir, "state-input"), stateData, 0600))
	if next, err := os.ReadFile(filepath.Join(dir, "state-output")); err == nil {
		if len(next) == 0 {
			check(os.Truncate(statePath, 0))
		} else {
			check(os.WriteFile(statePath+".new", next, 0600))
			check(os.Rename(statePath+".new", statePath))
		}
	} else if !os.IsNotExist(err) {
		check(err)
	}
	if operation, err := os.ReadFile(filepath.Join(dir, "state-operation")); err == nil {
		switch string(operation) {
		case "swap-valid", "swap-missing", "swap-invalid":
			// Keep both directories under the fixture so its cleanup removes the
			// renamed original that the runner's pathname cleanup cannot reach.
			original := filepath.Join(dir, "state-original")
			replacement := filepath.Join(dir, "state-replacement")
			check(os.Mkdir(replacement, 0700))
			check(os.WriteFile(filepath.Join(replacement, "state"), []byte("replacement-directory-state"), 0600))
			if string(operation) == "swap-missing" {
				check(os.Remove(statePath))
			} else if string(operation) == "swap-invalid" {
				check(os.WriteFile(statePath, []byte{0xff}, 0600))
			}
			check(os.Rename(filepath.Dir(statePath), original))
			check(os.Symlink(replacement, filepath.Dir(statePath)))
		case "symlink-in", "symlink-out":
			target := filepath.Join(filepath.Dir(statePath), "other")
			if string(operation) == "symlink-out" {
				target = filepath.Join(dir, "state-target")
			}
			check(os.WriteFile(target, []byte("symlink-target-state"), 0600))
			check(os.Remove(statePath))
			check(os.Symlink(target, statePath))
		case "missing":
			check(os.Remove(statePath))
		case "directory":
			check(os.Remove(statePath))
			check(os.Mkdir(statePath, 0700))
		case "fifo":
			check(os.Remove(statePath))
			check(unix.Mkfifo(statePath, 0600))
		default:
			os.Exit(2)
		}
	} else if !os.IsNotExist(err) {
		check(err)
	}
	fmt.Fprintln(os.Stderr, testTeamChannel, testTeamMention)
	ids := make([]string, 0, len(attempt.Notices))
	var legacy struct {
		Notices []struct {
			ID string `json:"id"`
		} `json:"notices"`
	}
	check(json.Unmarshal(data, &legacy))
	for _, notice := range legacy.Notices {
		ids = append(ids, notice.ID)
	}
	switch string(mode) {
	case "outcomes-v1", "outcomes-v2":
		data, err := os.ReadFile(filepath.Join(dir, "delivery-outcomes"))
		check(err)
		var outcomes map[string]map[string]any
		check(json.Unmarshal(data, &outcomes))
		entries := make([]any, 0, len(ids))
		for _, notice := range attempt.Notices {
			outcome := outcomes[notice.PR+"|"+notice.Team+"|"+notice.Stage]
			if outcome == nil {
				outcome = outcomes[notice.PR]
			}
			if outcome != nil {
				outcome["id"] = notice.ID
				entries = append(entries, outcome)
			} else if string(mode) == "outcomes-v2" {
				entries = append(entries, map[string]string{"id": notice.ID, "thread": "example-thread"})
			} else {
				entries = append(entries, notice.ID)
			}
		}
		check(json.NewEncoder(os.Stdout).Encode(map[string]any{"delivered": entries}))
		os.Exit(0)
	case "report":
		body, err := os.ReadFile(filepath.Join(dir, "delivery-output"))
		check(err)
		_, err = os.Stdout.Write(body)
		check(err)
		os.Exit(0)
	case "deduplicate":
		ledger := filepath.Join(dir, "delivered")
		var delivered []string
		data, err := os.ReadFile(ledger)
		if !os.IsNotExist(err) {
			check(err)
			check(json.Unmarshal(data, &delivered))
		}
		for _, id := range ids {
			if !slices.Contains(delivered, id) {
				delivered = append(delivered, id)
			}
		}
		data, err = json.Marshal(delivered)
		check(err)
		check(os.WriteFile(ledger, data, 0600))
	case "v2", "v2-invalid", "v2-by-team":
		thread, err := os.ReadFile(filepath.Join(dir, "thread"))
		if !os.IsNotExist(err) {
			check(err)
		}
		delivered := make([]map[string]string, 0, len(ids))
		for index, id := range ids {
			entry := map[string]string{"id": id}
			if len(thread) > 0 {
				entry["thread"] = string(thread)
			}
			if string(mode) == "v2-by-team" {
				entry["thread"] = "example-private-" + attempt.Notices[index].Team
			}
			if string(mode) == "v2-invalid" {
				entry["unexpected"] = "example"
			}
			delivered = append(delivered, entry)
		}
		check(json.NewEncoder(os.Stdout).Encode(map[string]any{"delivered": delivered}))
		os.Exit(0)
	case "duplicate":
		ids = append(ids, ids[0])
	case "oversized":
		fmt.Print(strings.Repeat(testTeamChannel, maxNotifyReport))
	case "fail":
		fmt.Println(testTeamMention)
		os.Exit(1)
	}
	check(json.NewEncoder(os.Stdout).Encode(map[string][]string{"delivered": ids}))
	os.Exit(0)
}

type teamPRReads struct {
	prs   map[string]*github.PullRequest
	fails map[string]bool
	reads []string
}

type teamNotifyTransport func(*http.Request) (*http.Response, error)

func (transport teamNotifyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func (source *teamPRReads) PR(_ context.Context, repo string, number int) (*github.PullRequest, error) {
	key := github.FormatPRRef(repo, number)
	source.reads = append(source.reads, key)
	if source.fails[key] {
		return nil, errors.New(testTeamMention)
	}
	return source.prs[key], nil
}

func (source *teamPRReads) LabelledPRs(context.Context, string, string) ([]github.LabelledPR, error) {
	return nil, errors.New("unexpected GitHub list")
}

type teamNotifyFixture struct {
	t            *testing.T
	dir          string
	now          time.Time
	storage      *store.SQLite
	engine       *flow.Engine
	flowConfig   flow.Config
	app          *app
	cfg          instance.Config
	source       *teamPRReads
	requests     []api.TeamNotifyCandidatesRequest
	repoRequests []api.TeamNotifyReposRequest
	wire         []string
	queryBodies  []string
	destinations map[string]instance.Team
	recordCalls  int
	endedCalls   int
	boardReads   int
	githubPosts  []string
	failRecord   bool
	failEndPath  string
	onRecord     func(*http.Request)
	loopContext  context.Context
	out          bytes.Buffer
}

func newTeamNotifyFixture(t *testing.T, batch int) *teamNotifyFixture {
	t.Helper()
	// Helpers finish synchronously; avoid the race runtime's one-second exit delay
	// on every router and delivery invocation while retaining other race options.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	fixture := &teamNotifyFixture{t: t, dir: t.TempDir(), now: time.Now().UTC(), flowConfig: flow.DefaultConfig()}
	fixture.flowConfig.Operators = []string{"operator"}
	fixture.source = &teamPRReads{prs: map[string]*github.PullRequest{}, fails: map[string]bool{}}
	var err error
	fixture.storage, err = store.OpenSQLite(t.Context(), filepath.Join(fixture.dir, "team.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fixture.storage.Close() })
	fixture.restart()
	fixture.cfg = instance.Config{
		Actor: "instance",
		Teams: []instance.Team{{Name: "example", Repos: []string{"acme/app"}, Since: fixture.now, Channel: testTeamChannel, Mention: testTeamMention}},
		TeamNotify: &instance.TeamNotify{Schedule: instance.Schedule{Every: "1m", Actor: "instance"},
			Batch: &batch, Command: []string{os.Args[0], "-test.run=^TestTeamNotifyHelperProcess$"}},
	}
	fixture.loopContext = t.Context()
	t.Setenv("EXAMPLE_TEAM_NOTIFY_TEST", fixture.dir)
	for _, key := range notifyCredentialKeys {
		t.Setenv(key, "example-credential")
	}
	fixture.mode("ok")
	return fixture
}

func (fixture *teamNotifyFixture) restart() {
	fixture.t.Helper()
	engine, err := flow.NewEngine(fixture.t.Context(), fixture.flowConfig, fixture.storage, func() time.Time { return fixture.now })
	if err != nil {
		fixture.t.Fatal(err)
	}
	fixture.engine = engine
	service := api.NewService()
	if fixture.cfg.TeamNotify != nil && fixture.cfg.TeamNotify.RoutePaths {
		service.TeamNotifyScope(fixture.cfg.TeamRouteFloor(), fixture.cfg.TeamNotify.Workstreams)
	}
	service.Ready(engine, fixture.storage)
	httpClient := api.LocalHTTP(service)
	local := httpClient.Transport
	httpClient.Transport = teamNotifyTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/board" {
			fixture.boardReads++
		}
		if req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/v1/github/") {
			fixture.githubPosts = append(fixture.githubPosts, req.URL.Path)
		}
		if req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, teamNotifyPath+"/") && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				fixture.t.Fatal(err)
			}
			data, err := io.ReadAll(body)
			body.Close()
			if err != nil || hasPrivateTeamDetails(string(data)) {
				fixture.t.Fatalf("private or unreadable request: %s (%v)", data, err)
			}
			fixture.wire = append(fixture.wire, strings.TrimPrefix(req.URL.Path, teamNotifyPath)+" "+string(data))
			switch req.URL.Path {
			case teamNotifyPath + "/repos":
				fixture.queryBodies = append(fixture.queryBodies, string(data))
				var repos api.TeamNotifyReposRequest
				if err := json.Unmarshal(data, &repos); err != nil {
					fixture.t.Fatal(err)
				}
				fixture.repoRequests = append(fixture.repoRequests, repos)
			case teamNotifyPath + "/candidates":
				fixture.queryBodies = append(fixture.queryBodies, string(data))
				var candidates api.TeamNotifyCandidatesRequest
				if err := json.Unmarshal(data, &candidates); err != nil {
					fixture.t.Fatal(err)
				}
				fixture.requests = append(fixture.requests, candidates)
			case teamNotifyPath + "/ended":
				fixture.endedCalls++
				if fixture.failEndPath == req.URL.Path {
					return nil, errors.New("injected end failure")
				}
			case teamNotifyPath + "/reopened", teamNotifyPath + "/observe":
				if fixture.failEndPath == req.URL.Path {
					return nil, errors.New("injected reopen failure")
				}
			case teamNotifyPath + "/record":
				fixture.recordCalls++
				if fixture.onRecord != nil {
					fixture.onRecord(req)
				}
				if fixture.failRecord {
					fixture.failRecord = false
					return nil, errors.New("injected record failure")
				}
			}
		}
		return local.RoundTrip(req)
	})
	fixture.app = &app{client: &api.Client{BaseURL: "http://127.0.0.1", HTTP: httpClient}, pullRequests: fixture.source,
		now: func() time.Time { return fixture.now }, out: &fixture.out, errOut: &fixture.out}
}

func (fixture *teamNotifyFixture) mode(mode string) {
	fixture.t.Helper()
	if err := os.WriteFile(filepath.Join(fixture.dir, "mode"), []byte(mode), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *teamNotifyFixture) thread(thread string) {
	fixture.t.Helper()
	if err := os.WriteFile(filepath.Join(fixture.dir, "thread"), []byte(thread), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *teamNotifyFixture) add(repo string, number int, draft bool, checks github.Checks) *github.PullRequest {
	return fixture.addTo("default", repo, number, draft, checks)
}

func (fixture *teamNotifyFixture) addTo(workstream, repo string, number int, draft bool, checks github.Checks) *github.PullRequest {
	fixture.t.Helper()
	key := github.FormatPRRef(repo, number)
	pr := &github.PullRequest{Snapshot: github.Snapshot{State: github.PROpen, Draft: draft, HeadChecks: checks, Repo: repo, Number: number, HeadSHA: testTeamHead}, URL: "https://example.com/pull/" + key}
	fixture.source.prs[key] = pr
	if _, err := fixture.engine.AdoptPR(fixture.t.Context(), "instance", "", flow.Adoption{
		Workstream: workstream, Repo: repo, Number: number, HeadRepo: repo, Branch: fmt.Sprintf("example-%d", number), HeadSHA: testTeamHead, Author: "pat", Title: "Example PR",
	}); err != nil {
		fixture.t.Fatal(err)
	}
	return pr
}

func (fixture *teamNotifyFixture) loop() supervise.Loop {
	fixture.t.Helper()
	if len(fixture.app.instanceLoops(instance.Config{})) != 0 {
		fixture.t.Fatal("team notify is not opt-in")
	}
	loops := fixture.app.instanceLoops(fixture.cfg)
	if len(loops) != 1 || loops[0].Kind != "team_notify" || loops[0].Workstream != "" || loops[0].Every != time.Minute {
		fixture.t.Fatalf("bad instance loop: %+v", loops)
	}
	return loops[0]
}

func (fixture *teamNotifyFixture) round(loop supervise.Loop, wantErr error, want ...string) []teamNoticeInput {
	fixture.t.Helper()
	file := filepath.Join(fixture.dir, "attempt")
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		fixture.t.Fatal(err)
	}
	err := loop.Round(fixture.loopContext)
	if (wantErr == nil && err != nil) || (wantErr != nil && (err == nil || err.Error() != wantErr.Error())) {
		fixture.t.Fatalf("round: got %v, want %v", err, wantErr)
	}
	data, err := os.ReadFile(file)
	if len(want) == 0 && os.IsNotExist(err) {
		return nil
	}
	var attempt teamNotifyAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil {
		fixture.t.Fatalf("missing or invalid command attempt: %s (%v)", data, err)
	}
	if attempt.FileMode != 0600 || attempt.DirectoryMode != 0700 || len(attempt.Credentials) != 0 {
		fixture.t.Fatalf("input not private: %+v", attempt)
	}
	if _, err := os.Stat(filepath.Dir(attempt.File)); !os.IsNotExist(err) {
		fixture.t.Fatalf("command input directory was not removed: %v", err)
	}
	var got []string
	for _, notice := range attempt.Notices {
		got = append(got, notice.PR)
		team := instance.Team{Name: "example", Channel: testTeamChannel, Mention: testTeamMention}
		if fixture.destinations != nil {
			team = fixture.destinations[notice.Repo]
		}
		idKey := notice.PR
		if fixture.cfg.TeamStaged() {
			keyHead := ""
			if flow.TeamStagePerHead(notice.Stage) && fixture.cfg.TeamNotify.PerHead {
				keyHead = notice.HeadSHA
			}
			idKey = strings.Join([]string{notice.PR, team.Name, notice.Stage, keyHead}, "|")
			if notice.Stage == "" || notice.HeadSHA != fixture.source.prs[notice.PR].HeadSHA {
				fixture.t.Fatalf("bad staged input: %+v", notice)
			}
		}
		if notice.ID != flow.TeamNoticeID(idKey) || notice.Team != team.Name || notice.Channel != team.Channel || notice.Mention != team.Mention ||
			!notice.ObservedAt.Equal(fixture.now) || notice.URL != fixture.source.prs[notice.PR].URL || notice.Number < 1 ||
			github.FormatPRRef(notice.Repo, notice.Number) != notice.PR || notice.Workstream != fixture.registered(notice.PR).Workstream || notice.ItemID == "" || notice.Ref == "" || notice.ItemTitle != "Example PR" || notice.SliceID == "" || notice.SliceTitle != "Example PR" {
			fixture.t.Fatalf("bad command input: %+v", notice)
		}
	}
	if !slices.Equal(got, want) {
		fixture.t.Fatalf("issued %v, want %v", got, want)
	}
	events, err := fixture.storage.Load(fixture.t.Context())
	if err != nil {
		fixture.t.Fatal(err)
	}
	for _, event := range events {
		if hasPrivateTeamDetails(string(event.Data)) {
			fixture.t.Fatalf("private event: %s", event.Data)
		}
	}
	if hasPrivateTeamDetails(fixture.out.String()) {
		fixture.t.Fatal("command output leaked")
	}
	return attempt.Notices
}

func (fixture *teamNotifyFixture) registered(key string) flow.RegisteredPR {
	fixture.t.Helper()
	var pr flow.RegisteredPR
	fixture.engine.View(func(state *flow.State) {
		var ok bool
		pr, ok = state.RegisteredPR(key)
		if !ok {
			fixture.t.Fatal("missing registered PR", key)
		}
	})
	return pr
}

func (fixture *teamNotifyFixture) stage(loop supervise.Loop, key, stage string) teamNoticeInput {
	fixture.t.Helper()
	notice := fixture.round(loop, nil, key)[0]
	if notice.Stage != stage {
		fixture.t.Fatalf("stage = %q, want %q", notice.Stage, stage)
	}
	return notice
}

func (fixture *teamNotifyFixture) approve(key, head string) {
	fixture.t.Helper()
	ctx, slice := fixture.t.Context(), fixture.registered(key).SliceID
	if _, err := fixture.engine.ChecksCompleted(ctx, "instance", "", slice, head, true); err != nil {
		fixture.t.Fatal(err)
	}
	if _, err := fixture.engine.ReadyForReview(ctx, "instance", "", slice); err != nil {
		fixture.t.Fatal(err)
	}
	if _, err := fixture.engine.PRApproved(ctx, "instance", "", slice, head, "reviewer"); err != nil {
		fixture.t.Fatal(err)
	}
}

type teamReviewSource struct {
	github.ReviewSource
	activity               github.Activity
	readErr, permissionErr error
	reads                  int
}

func (source *teamReviewSource) Activity(context.Context, string, int) (*github.Activity, error) {
	source.reads++
	if source.readErr != nil {
		return nil, source.readErr
	}
	return &source.activity, nil
}

func (source *teamReviewSource) CanWrite(context.Context, string, string) (bool, error) {
	return source.permissionErr == nil, source.permissionErr
}

func (fixture *teamNotifyFixture) reviewReady() (*github.PullRequest, *teamReviewSource, string) {
	fixture.t.Helper()
	ctx := fixture.t.Context()
	pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
	pr.Mergeable, pr.MergeState, pr.ChecksGreenAt = "MERGEABLE", "CLEAN", fixture.now.Add(time.Minute)
	id := fixture.registered("acme/app#1").SliceID
	check := func(_ flow.Result, err error) {
		fixture.t.Helper()
		if err != nil {
			fixture.t.Fatal(err)
		}
	}
	check(fixture.engine.ChecksCompleted(ctx, "instance", "", id, pr.HeadSHA, true))
	check(fixture.engine.ReadyForReview(ctx, "instance", "", id))
	check(fixture.engine.ReviewCommandsTracked(ctx, "instance", "", id, pr.Repo, pr.Number))
	check(fixture.engine.SetReviewSettings(ctx, "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{"ai"})}))
	reviews := &teamReviewSource{activity: github.Activity{Viewer: "viewer", HeadSHA: pr.HeadSHA, Visibility: "PUBLIC",
		ReviewBodies: []github.ReviewBody{{Comment: github.Comment{ID: "review", Author: github.Author{Login: "ai[bot]", Bot: true}, CreatedAt: fixture.now.Add(time.Minute)}, State: github.ReviewCommented, CommitSHA: pr.HeadSHA}}}}
	fixture.app.reviews = reviews
	fixture.now = fixture.now.Add(5 * time.Minute)
	return pr, reviews, id
}

func TestTeamNotifyInReviewPollAdmission(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	fixture.cfg.TeamNotify.Stages = []string{"in_review"}
	const key = "acme/app#1"
	pr := fixture.add("acme/app", 1, false, github.ChecksPending)
	reviews := &teamReviewSource{activity: github.Activity{Viewer: "viewer", HeadSHA: pr.HeadSHA, Visibility: "PUBLIC"}}
	fixture.app.reviews = reviews
	client := *fixture.app.client
	client.Actor = "github"
	poll := github.Poller{Client: &client, Adopt: fixture.source, Reviews: reviews, Now: fixture.app.now}
	loop := fixture.loop()
	round := func(want ...string) {
		t.Helper()
		if _, err := poll.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		activityReads, boardReads := reviews.reads, fixture.boardReads
		fixture.round(loop, nil, want...)
		if reviews.reads != activityReads || fixture.boardReads != boardReads {
			t.Fatal("notifier read activity or board")
		}
	}
	round()
	pr.HeadChecks = github.ChecksSuccess
	reviews.activity.Truncated = true
	round()
	reviews.activity.Truncated = false
	round(key)
	if !slices.Contains(fixture.githubPosts, "/v1/github/ready-for-review") {
		t.Fatal("poller did not record review admission")
	}
	fixture.round(loop, nil)
	fixture.restart()
	fixture.round(fixture.loop(), nil)
}

func TestTeamNotifyReviewReadyPollParity(t *testing.T) {
	const key = "acme/app#1"
	for _, test := range []struct {
		name    string
		want    github.Readiness
		setting flow.PartialMergeSettings
		edit    func(*github.PullRequest, *teamReviewSource, time.Time)
	}{
		{name: "ready", want: github.ReadinessReady},
		{name: "conflict", want: github.ReadinessNotReady, edit: func(pr *github.PullRequest, _ *teamReviewSource, _ time.Time) { pr.Mergeable = "CONFLICTING" }},
		{name: "behind until approved", want: github.ReadinessReady, edit: func(pr *github.PullRequest, _ *teamReviewSource, _ time.Time) { pr.MergeState = "BEHIND" }},
		{name: "behind must update first", want: github.ReadinessNotReady, setting: flow.PartialMergeSettings{UpdateBehind: new("always")}, edit: func(pr *github.PullRequest, _ *teamReviewSource, _ time.Time) { pr.MergeState = "BEHIND" }},
		{name: "truncated", want: github.ReadinessUnknown, edit: func(_ *github.PullRequest, reviews *teamReviewSource, _ time.Time) { reviews.activity.Truncated = true }},
		{name: "truncated visible blocker", want: github.ReadinessNotReady, edit: func(_ *github.PullRequest, reviews *teamReviewSource, now time.Time) {
			reviews.activity.Truncated = true
			reviews.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{ID: "comment", Author: github.Author{Login: "ai[bot]"}, CreatedAt: now}}}}
		}},
		{name: "stale thread", want: github.ReadinessUnknown, edit: func(_ *github.PullRequest, reviews *teamReviewSource, now time.Time) {
			reviews.activity.HeadSHA = testTeamNextHead
			reviews.activity.Threads = []github.Thread{{ID: "thread", Comments: []github.Comment{{ID: "comment", Author: github.Author{Login: "ai[bot]"}, CreatedAt: now}}}}
		}},
		{name: "read failed", want: github.ReadinessUnknown, edit: func(_ *github.PullRequest, reviews *teamReviewSource, _ time.Time) {
			reviews.readErr = errors.New("read unavailable")
		}},
		{name: "missing required review", want: github.ReadinessNotReady, edit: func(_ *github.PullRequest, reviews *teamReviewSource, _ time.Time) {
			reviews.activity.ReviewBodies = nil
		}},
		{name: "empty required reviewers", want: github.ReadinessNotReady},
		{name: "new head", want: github.ReadinessNotReady, edit: func(pr *github.PullRequest, reviews *teamReviewSource, _ time.Time) {
			pr.HeadSHA, reviews.activity.HeadSHA = testTeamNextHead, testTeamNextHead
		}},
		{name: "changes requested", want: github.ReadinessNotReady, edit: func(pr *github.PullRequest, reviews *teamReviewSource, now time.Time) {
			pr.Reviews = []github.Review{{ID: "request", State: github.ReviewChangesRequested, Author: "reviewer", CommitSHA: pr.HeadSHA, SubmittedAt: now}}
			reviews.activity.ReviewBodies = append(reviews.activity.ReviewBodies, github.ReviewBody{Comment: github.Comment{
				ID: "request", Body: "Please fix", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: now,
			}, State: github.ReviewChangesRequested, CommitSHA: pr.HeadSHA})
		}},
		{name: "approval", want: github.ReadinessNotReady, edit: func(pr *github.PullRequest, _ *teamReviewSource, now time.Time) {
			pr.Reviews = []github.Review{{ID: "approval", State: github.ReviewApproved, Author: "reviewer", CommitSHA: pr.HeadSHA, SubmittedAt: now}}
		}},
		{name: "fix command", want: github.ReadinessNotReady, edit: func(_ *github.PullRequest, reviews *teamReviewSource, now time.Time) {
			reviews.activity.Conversation = []github.Comment{{ID: "command", Body: "/metronome fix", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: now}}
		}},
		{name: "stored fix command", want: github.ReadinessNotReady},
		{name: "snapshot reviews incomplete", want: github.ReadinessUnknown, edit: func(pr *github.PullRequest, reviews *teamReviewSource, _ time.Time) {
			pr.ReviewsIncomplete, reviews.activity.Truncated = true, true
		}},
		{name: "permission failed", want: github.ReadinessUnknown, edit: func(_ *github.PullRequest, reviews *teamReviewSource, now time.Time) {
			reviews.activity.Conversation = []github.Comment{{ID: "command", Body: "/metronome fix", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: now}}
			reviews.permissionErr = errors.New("permission unavailable")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			pr, reviews, id := fixture.reviewReady()
			if test.edit != nil {
				test.edit(pr, reviews, fixture.now)
			}
			switch test.name {
			case "empty required reviewers":
				if _, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{RequiredAIReviewers: new([]string{})}); err != nil {
					t.Fatal(err)
				}
			case "stored fix command":
				if _, err := fixture.engine.ReviewCommandRecorded(t.Context(), "instance", "", id, flow.RecordedCommand{
					Repo: pr.Repo, Number: pr.Number, HistoryCommand: flow.HistoryCommand{
						CommandID: "command", EntryID: "command", Kind: "conversation", Author: "reviewer", CreatedAt: fixture.now, Text: "Fix this",
					},
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.setting != (flow.PartialMergeSettings{}) {
				if _, err := fixture.engine.SetMergeSettings(t.Context(), "operator", "", "default", test.setting); err != nil {
					t.Fatal(err)
				}
			}
			var sl flow.Slice
			var ws flow.WorkstreamView
			fixture.engine.View(func(state *flow.State) { sl, ws = state.SliceView(id), state.WorkstreamViews()[0] })
			read := github.ReadReviewActivity(t.Context(), reviews, &pr.Snapshot)
			decision := github.EvaluateHumanReview(sl, ws.Review, ws.Merge, &pr.Snapshot, read, fixture.now, github.CachedReviewPermission(t.Context(), reviews, pr.Repo, map[string]bool{}))
			if decision.Readiness != test.want || decision.AskEligible {
				t.Fatalf("read-only decision = %+v, want %d and no ask eligibility", decision, test.want)
			}
			fixture.cfg.TeamNotify.Stages = []string{"review_ready"}
			if test.want == github.ReadinessReady {
				fixture.stage(fixture.loop(), key, "review_ready")
			} else {
				fixture.round(fixture.loop(), nil)
			}
			if len(fixture.githubPosts) != 0 {
				t.Fatalf("notifier posted GitHub events: %v", fixture.githubPosts)
			}
			client := *fixture.app.client
			client.Actor = "github"
			poll := github.Poller{Client: &client, Adopt: fixture.source, Reviews: reviews, Now: fixture.app.now}
			if _, err := poll.Once(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(fixture.githubPosts, "/v1/github/human-review"); got != (test.want == github.ReadinessReady) {
				t.Fatalf("poll posts = %v, want a raise only on Ready", fixture.githubPosts)
			}
		})
	}
}

func TestTeamNotifyReviewReadyIndependentOfAskDelivery(t *testing.T) {
	for _, hasOwner := range []bool{true, false} {
		t.Run(fmt.Sprintf("has owner %t", hasOwner), func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 2)
			pr, reviews, id := fixture.reviewReady()
			key := github.FormatPRRef(pr.Repo, pr.Number)
			if !hasOwner {
				itemID := fixture.registered(key).ItemID
				fixture.engine.View(func(state *flow.State) { state.Items[itemID].Owner = "" })
			}
			client := *fixture.app.client
			client.Actor = "github"
			poll := github.Poller{Client: &client, Adopt: fixture.source, Reviews: reviews, Now: fixture.app.now}
			res, err := poll.Once(t.Context())
			if err != nil || len(res.Errors) > 0 {
				t.Fatal(res, err)
			}
			fixture.engine.View(func(state *flow.State) {
				if sl := state.SliceView(id); (len(sl.ReviewAsks) > 0) != hasOwner {
					t.Fatal(sl.ReviewAsks)
				}
			})
			fixture.githubPosts = nil
			fixture.cfg.TeamNotify.Stages = []string{"review_ready"}
			fixture.stage(fixture.loop(), key, "review_ready")
			if len(fixture.githubPosts) != 0 {
				t.Fatal(fixture.githubPosts)
			}
		})
	}
}

func TestTeamNotifyReviewReadyMatchesRepoRegardlessOfCase(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 2)
	pr, _, id := fixture.reviewReady()
	if _, err := fixture.engine.PROpened(t.Context(), "instance", "", id, "Acme/App", pr.Number, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	fixture.cfg.TeamNotify.Stages = []string{"review_ready"}
	fixture.stage(fixture.loop(), "acme/app#1", "review_ready")
}

func TestTeamNotifyReviewReadyCutoffAndJump(t *testing.T) {
	const key = "acme/app#1"
	for _, latest := range []string{"checks", "review", "thread reply", "missing timestamp"} {
		for _, offset := range []time.Duration{-time.Second, 0, time.Second} {
			t.Run(fmt.Sprintf("%s/%s", latest, offset), func(t *testing.T) {
				fixture := newTeamNotifyFixture(t, 2)
				pr, reviews, _ := fixture.reviewReady()
				at := fixture.now
				reviews.activity.Threads = []github.Thread{{Resolved: true, Comments: []github.Comment{
					{CreatedAt: at.Add(-2 * time.Minute)}, {CreatedAt: at.Add(-time.Minute)},
				}}}
				switch latest {
				case "checks":
					pr.ChecksGreenAt = at
				case "review":
					reviews.activity.ReviewBodies[0].CreatedAt = at
				case "thread reply":
					reviews.activity.Threads[0].Comments[1].CreatedAt = at
				case "missing timestamp":
					reviews.activity.ReviewBodies[0].CreatedAt = time.Time{}
					at = fixture.registered(key).FirstSeenAt
				}
				reviews.activity.ReviewBodies = append(reviews.activity.ReviewBodies, github.ReviewBody{
					Comment: github.Comment{Author: github.Author{Login: "ai"}, CreatedAt: fixture.now.Add(time.Hour)},
					State:   github.ReviewApproved, CommitSHA: testTeamNextHead,
				})
				fixture.cfg.TeamNotify.Stages = []string{"checks_green", "review_ready"}
				fixture.cfg.TeamNotify.StagesSince = at.Add(offset)
				if offset <= 0 {
					fixture.stage(fixture.loop(), key, "review_ready")
				} else {
					fixture.round(fixture.loop(), nil)
				}
			})
		}
	}
}

func TestTeamNotifyReviewReadyThreadAndPerHead(t *testing.T) {
	const key, thread = "acme/app#1", "example-private-thread"
	fixture := newTeamNotifyFixture(t, 1)
	pr, reviews, id := fixture.reviewReady()
	fixture.cfg.TeamNotify.Stages, fixture.cfg.TeamNotify.ReportVersion = []string{"ready", "review_ready"}, 2
	fixture.mode("v2")
	fixture.thread(thread)
	reviews.activity.Truncated = true
	loop := fixture.loop()
	if notice := fixture.stage(loop, key, "ready"); notice.Thread != "" {
		t.Fatal(notice)
	}
	reviews.activity.Truncated = false
	if notice := fixture.stage(loop, key, "review_ready"); notice.Thread != thread {
		t.Fatal(notice)
	}
	fixture.cfg.TeamNotify.PerHead = true
	fixture.restart()
	fixture.app.reviews = reviews
	loop = fixture.loop()
	before := reviews.reads
	fixture.round(loop, nil)
	if reviews.reads != before {
		t.Fatal("already-told head reread review activity")
	}
	pr.HeadSHA, reviews.activity.HeadSHA = testTeamNextHead, testTeamNextHead
	fixture.round(loop, nil)
	if reviews.reads != before {
		t.Fatal("untracked head read review activity")
	}
	if _, err := fixture.engine.PROpened(t.Context(), "instance", "", id, pr.Repo, pr.Number, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	fixture.round(loop, nil)
	reviews.activity.ReviewBodies[0].CommitSHA = pr.HeadSHA
	if notice := fixture.stage(loop, key, "review_ready"); notice.Thread != thread {
		t.Fatal(notice)
	}
}

func TestTeamNotifyReadyRequires(t *testing.T) {
	const key = "acme/app#1"
	for _, staged := range []bool{false, true} {
		for _, policy := range []string{flow.ReadyRequiresChecks, flow.ReadyRequiresCompleteActivity, flow.ReadyRequiresNoOpenThreads} {
			t.Run(fmt.Sprintf("%t/%s", staged, policy), func(t *testing.T) {
				fixture := newTeamNotifyFixture(t, 3)
				pr, reviews, _ := fixture.reviewReady()
				pr.HeadChecks = github.ChecksFailure
				if staged {
					fixture.cfg.TeamNotify.ReportVersion = 2
					fixture.mode("v2")
				}
				if _, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{ReadyRequires: &policy}); err != nil {
					t.Fatal(err)
				}
				reviews.activity.Truncated = true
				reviews.activity.Threads = []github.Thread{{ID: "thread", Outdated: true, Comments: []github.Comment{
					{ID: "opener", Author: github.Author{Login: "reviewer", Person: true}, CreatedAt: fixture.now},
				}}}
				loop := fixture.loop()
				wantReads := 0
				if policy != flow.ReadyRequiresChecks {
					fixture.round(loop, nil)
					wantReads++
					reviews.activity.Truncated = false
				}
				if policy == flow.ReadyRequiresNoOpenThreads {
					fixture.round(loop, nil)
					wantReads++
					reviews.activity.Threads[0].Comments = append(reviews.activity.Threads[0].Comments, github.Comment{
						ID: "reply", Author: github.Author{Login: "viewer"}, CreatedAt: fixture.now.Add(time.Second),
					})
				}
				if staged {
					fixture.stage(loop, key, "ready")
				} else {
					fixture.round(loop, nil, key)
				}
				if policy != flow.ReadyRequiresChecks {
					wantReads++
				}
				if reviews.reads != wantReads || (policy == flow.ReadyRequiresChecks && fixture.boardReads != 0) {
					t.Fatalf("reads = %d activity, %d board; want %d activity", reviews.reads, fixture.boardReads, wantReads)
				}
			})
		}
	}
}

func TestTeamNotifyNoOpenThreadsSkipsUnrecordedHead(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprint(staged), func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 3)
			pr, reviews, _ := fixture.reviewReady()
			pr.HeadSHA = strings.Repeat("b", 40)
			reviews.activity.HeadSHA = pr.HeadSHA
			if staged {
				fixture.cfg.TeamNotify.ReportVersion = 2
				fixture.mode("v2")
			}
			if _, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{ReadyRequires: new(flow.ReadyRequiresNoOpenThreads)}); err != nil {
				t.Fatal(err)
			}
			fixture.round(fixture.loop(), nil)
			if reviews.reads != 0 || fixture.boardReads != 1 {
				t.Fatalf("activity reads = %d, board reads = %d; want 0 and 1", reviews.reads, fixture.boardReads)
			}
		})
	}
}

func TestTeamNotifyStrictPolicySharesReadAndSkipsEnds(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 3)
	_, reviews, _ := fixture.reviewReady()
	merged := fixture.add("acme/app", 2, false, github.ChecksNone)
	closed := fixture.add("acme/app", 3, false, github.ChecksNone)
	merged.State, closed.State = github.PRMerged, github.PRClosed
	if _, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{ReadyRequires: new(flow.ReadyRequiresNoOpenThreads)}); err != nil {
		t.Fatal(err)
	}
	fixture.cfg.TeamNotify.Stages = []string{"review_ready", "merged", "closed"}
	notices := fixture.round(fixture.loop(), nil, "acme/app#1", "acme/app#2", "acme/app#3")
	if notices[0].Stage != "review_ready" || notices[1].Stage != "merged" || notices[2].Stage != "closed" || reviews.reads != 1 || fixture.boardReads != 1 {
		t.Fatalf("notices = %+v, activity reads = %d, board reads = %d", notices, reviews.reads, fixture.boardReads)
	}
}

const teamEndTestPR = "acme/app#1"

func countTeamEndTestPR(keys []string) int {
	count := 0
	for _, key := range keys {
		if key == teamEndTestPR {
			count++
		}
	}
	return count
}

func (fixture *teamNotifyFixture) requireEndTestReads(before, want int) {
	fixture.t.Helper()
	if got := countTeamEndTestPR(fixture.source.reads[before:]); got != want {
		fixture.t.Fatalf("candidate GitHub reads = %d, want %d", got, want)
	}
}

func (fixture *teamNotifyFixture) requireNoDelivery(records int) {
	fixture.t.Helper()
	if _, err := os.Stat(filepath.Join(fixture.dir, "attempt")); !os.IsNotExist(err) {
		fixture.t.Fatalf("expected no delivery command attempt, stat error = %v", err)
	}
	if fixture.recordCalls != records {
		fixture.t.Fatalf("receipt calls = %d, want %d", fixture.recordCalls, records)
	}
}

func (fixture *teamNotifyFixture) setLiveEnd(pr *github.PullRequest, state github.PRState) time.Time {
	fixture.now = fixture.now.Add(2 * time.Minute)
	reach := fixture.now.Add(-time.Minute)
	pr.State = state
	if state == github.PRMerged {
		pr.MergedAt = reach
	} else {
		pr.ClosedAt = reach
	}
	return reach
}

func (fixture *teamNotifyFixture) requireEnd(state github.PRState, at, reach time.Time, draft bool) {
	fixture.t.Helper()
	pr := fixture.registered(teamEndTestPR)
	if pr.EndState != strings.ToLower(string(state)) || !pr.EndedAt.Equal(at) || !pr.EndReachAt.Equal(reach) || pr.EndDraft != draft {
		fixture.t.Fatalf("end = (%s, %s, %s, draft=%v), want (%s, %s, %s, draft=%v)",
			pr.EndState, pr.EndedAt, pr.EndReachAt, pr.EndDraft, state, at, reach, draft)
	}
}

func (fixture *teamNotifyFixture) endTestOpen(stage string) {
	fixture.t.Helper()
	notice := fixture.stage(fixture.loop(), teamEndTestPR, stage)
	if stage == "" && (notice.HeadSHA != fixture.source.prs[teamEndTestPR].HeadSHA || notice.Thread != "") {
		fixture.t.Fatalf("legacy notice includes staged fields: %+v", notice)
	}
	if end := fixture.registered(teamEndTestPR); end.EndState != "" || !end.EndedAt.IsZero() {
		fixture.t.Fatalf("open control left a persisted end: %+v", end)
	}
}

func (fixture *teamNotifyFixture) endTestRound(pr *github.PullRequest, state github.PRState, terminal string, reviews *teamReviewSource) {
	fixture.t.Helper()
	prior := fixture.registered(teamEndTestPR)
	reach := fixture.setLiveEnd(pr, state)
	reads, records, ends := len(fixture.source.reads), fixture.recordCalls, fixture.endedCalls
	activity, board := reviews.reads, fixture.boardReads
	if terminal != "" && strings.EqualFold(terminal, string(state)) && !pr.Draft {
		fixture.stage(fixture.loop(), teamEndTestPR, terminal)
		if fixture.recordCalls != records+1 {
			fixture.t.Fatalf("receipt calls = %d, want %d", fixture.recordCalls, records+1)
		}
	} else {
		fixture.round(fixture.loop(), nil)
		fixture.requireNoDelivery(records)
	}
	fixture.requireEndTestReads(reads, 1)
	if fixture.endedCalls != ends+1 || reviews.reads != activity || fixture.boardReads != board {
		fixture.t.Fatalf("ended, review and board call deltas = %d, %d, %d; want 1, 0, 0",
			fixture.endedCalls-ends, reviews.reads-activity, fixture.boardReads-board)
	}
	at := fixture.now
	if !prior.EndedAt.IsZero() {
		at = prior.EndedAt
	}
	staged := fixture.cfg.TeamStaged()
	if !staged {
		reach = time.Time{}
	}
	fixture.requireEnd(state, at, reach, staged && pr.Draft)
	fixture.restart()
	fixture.requireEnd(state, at, reach, staged && pr.Draft)
}

func TestTeamNotifyFirstRoundEnded(t *testing.T) {
	for _, test := range []struct {
		name, target, terminal string
		approved               bool
	}{
		{name: "legacy"},
		{name: "in review ready", target: "ready"},
		{name: "in review checks and merged", target: "checks_green", terminal: "merged"},
		{name: "in review review ready", target: "review_ready"},
		{name: "in review review ready and closed", target: "review_ready", terminal: "closed"},
		{name: "approved ready", target: "ready", approved: true},
		{name: "approved checks", target: "checks_green", approved: true},
		{name: "approved", target: "approved", approved: true},
		{name: "merge ready and closed", target: "merge_ready", terminal: "closed", approved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, state := range []github.PRState{github.PROpen, github.PRMerged, github.PRClosed} {
				t.Run(string(state), func(t *testing.T) {
					fixture := newTeamNotifyFixture(t, 5)
					var pr *github.PullRequest
					var reviews *teamReviewSource
					if test.approved {
						pr = fixture.add("acme/app", 1, false, github.ChecksSuccess)
						pr.Mergeable, pr.MergeState, pr.ChecksGreenAt = "MERGEABLE", "CLEAN", fixture.now
						fixture.approve(teamEndTestPR, pr.HeadSHA)
						if _, err := fixture.engine.MergeReadiness(t.Context(), "instance", "", fixture.registered(teamEndTestPR).SliceID,
							pr.Repo, pr.Number, pr.HeadSHA, "", true, ""); err != nil {
							t.Fatal(err)
						}
						reviews = &teamReviewSource{}
						fixture.app.reviews = reviews
					} else {
						pr, reviews, _ = fixture.reviewReady()
						if _, err := fixture.engine.SetReviewSettings(t.Context(), "operator", "", "default",
							flow.PartialReviewSettings{ReadyRequires: new(flow.ReadyRequiresNoOpenThreads)}); err != nil {
							t.Fatal(err)
						}
					}
					if test.target != "" {
						fixture.cfg.TeamNotify.Stages = []string{test.target}
					}
					if test.terminal != "" {
						fixture.cfg.TeamNotify.Stages = append(fixture.cfg.TeamNotify.Stages, test.terminal)
					}
					if staged := fixture.cfg.TeamStaged(); staged != (test.target != "") {
						t.Fatalf("TeamStaged() = %v for %s", staged, test.name)
					}
					if state == github.PROpen {
						fixture.endTestOpen(test.target)
						return
					}
					fixture.endTestRound(pr, state, test.terminal, reviews)
				})
			}
		})
	}
	t.Run("closed draft", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		pr, reviews, _ := fixture.reviewReady()
		pr.Draft = true
		fixture.cfg.TeamNotify.Stages = []string{"review_ready", "closed"}
		fixture.endTestRound(pr, github.PRClosed, "closed", reviews)
	})
}

func TestTeamNotifyReconfiguredRoundEnded(t *testing.T) {
	for _, test := range []struct {
		name, oldStage, target, terminal string
		perHead, untold, priorClose      bool
	}{
		{name: "stage set", oldStage: "ready", target: "review_ready", terminal: "merged"},
		{name: "enable per head", oldStage: "checks_green", target: "checks_green", perHead: true},
		{name: "legacy to staged", target: "checks_green", terminal: "closed"},
		{name: "watch legacy close", target: "checks_green", terminal: "merged", priorClose: true},
		{name: "staged to legacy", oldStage: "ready", untold: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, state := range []github.PRState{github.PROpen, github.PRMerged, github.PRClosed} {
				if test.priorClose && state == github.PRClosed {
					continue
				}
				t.Run(string(state), func(t *testing.T) {
					fixture := newTeamNotifyFixture(t, 5)
					pr, reviews, _ := fixture.reviewReady()
					notify := fixture.cfg.TeamNotify
					if test.oldStage != "" {
						notify.Stages = []string{test.oldStage}
					}
					if fixture.cfg.TeamStaged() != (test.oldStage != "") {
						t.Fatal("wrong initial mode")
					}
					switch {
					case test.priorClose:
						fixture.setLiveEnd(pr, github.PRClosed)
						fixture.round(fixture.loop(), nil)
						fixture.requireNoDelivery(0)
						fixture.requireEnd(github.PRClosed, fixture.now, time.Time{}, false)
						pr.State, pr.ClosedAt = github.PROpen, time.Time{}
					case !test.untold:
						fixture.endTestOpen(test.oldStage)
					}
					notify.Stages, notify.PerHead = nil, test.perHead
					if test.target != "" {
						notify.Stages = []string{test.target}
					}
					if test.terminal != "" {
						notify.Stages = append(notify.Stages, test.terminal)
					}
					seeded := fixture.registered(teamEndTestPR)
					fixture.restart()
					if replayed := fixture.registered(teamEndTestPR); !reflect.DeepEqual(seeded, replayed) {
						t.Fatalf("restart changed the seeded PR state: before %+v, after %+v", seeded, replayed)
					}
					fixture.app.reviews = reviews
					if fixture.cfg.TeamStaged() != (test.target != "") {
						t.Fatal("wrong reconfigured mode")
					}
					if test.perHead {
						pr.HeadSHA, pr.ChecksGreenAt = testTeamNextHead, fixture.now
					}
					if state == github.PROpen {
						fixture.endTestOpen(test.target)
						return
					}
					fixture.endTestRound(pr, state, test.terminal, reviews)
				})
			}
		})
	}
}

func TestTeamNotifyReconfiguredReplaySkipsCandidate(t *testing.T) {
	for _, priorEnd := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior end=%v", priorEnd), func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
			fixture.cfg.TeamNotify.Stages = []string{"ready"}
			if priorEnd {
				fixture.setLiveEnd(pr, github.PRMerged)
				fixture.round(fixture.loop(), nil)
				fixture.requireEnd(github.PRMerged, fixture.now, pr.MergedAt, false)
			} else {
				fixture.stage(fixture.loop(), teamEndTestPR, "ready")
			}
			pr.State, pr.MergedAt = github.PROpen, time.Time{}
			fixture.cfg.TeamNotify.Stages = nil
			fixture.restart()
			before := fixture.registered(teamEndTestPR)
			reads, records := len(fixture.source.reads), fixture.recordCalls
			fixture.round(fixture.loop(), nil)
			fixture.requireEndTestReads(reads, 0)
			fixture.requireNoDelivery(records)
			if after := fixture.registered(teamEndTestPR); !reflect.DeepEqual(before, after) {
				t.Fatalf("replay changed the registered PR: before %+v, after %+v", before, after)
			}
		})
	}
}

func TestTeamNotifyDurableState(t *testing.T) {
	for _, mode := range []string{"legacy", "staged", "v2", "repo-route", "path-route"} {
		t.Run(mode, func(t *testing.T) {
			var fixture *teamNotifyFixture
			var paths *pathFixture
			if mode == "path-route" {
				paths = newPathFixture(t, 5)
				fixture = paths.teamNotifyFixture
			} else {
				fixture = newTeamNotifyFixture(t, 1)
			}
			if mode == "staged" || mode == "v2" {
				fixture.cfg.TeamNotify.Stages = []string{"ready"}
			}
			if mode == "v2" {
				fixture.cfg.TeamNotify.ReportVersion = 2
				fixture.mode("v2")
				fixture.thread("example-thread")
			}
			if mode == "repo-route" {
				fixture.configureRoute()
				fixture.destinations["acme/app"] = fixture.cfg.Teams[0]
				fixture.routeReport("ok")
			}
			t.Setenv("METRONOME_NOTICE_STATE", "inherited-value")
			previous := ""
			for index, next := range []string{"line\n\t界", "line\n\t界", "", ""} {
				key := fmt.Sprintf("acme/app#%d", index+1)
				if paths != nil {
					paths.add("acme/app", index+1, github.ChecksNone)
					paths.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`)
				} else {
					fixture.add("acme/app", index+1, false, github.ChecksNone)
				}
				if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(next), 0600); err != nil {
					t.Fatal(err)
				}
				before := fixture.engine.LastSeq()
				wireBefore := len(fixture.wire)
				if paths != nil {
					paths.round(paths.loop(), nil, key+"|example|ready")
				} else {
					fixture.round(fixture.loop(), nil, key)
				}
				data, err := os.ReadFile(filepath.Join(fixture.dir, "state-input"))
				if err != nil || string(data) != previous || fixture.engine.TeamNoticeState() != next {
					t.Fatalf("state round %d did not preserve contents: %v", index, err)
				}
				events, err := fixture.storage.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				var receipts, updates int
				for _, event := range events {
					if event.Seq <= before {
						continue
					}
					switch event.Type {
					case flow.EvPRNoticesRecorded, flow.EvPRStageNoticesRecorded:
						receipts++
					case flow.EvTeamNoticeStateUpdated:
						updates++
					}
				}
				if receipts != 1 || (updates == 1) != (previous != next) || updates > 1 {
					t.Fatal("unexpected receipt or state events")
				}
				for _, entry := range fixture.wire[wireBefore:] {
					if strings.HasPrefix(entry, "/record ") && strings.Contains(entry, `"state":`) != (previous != next) {
						t.Fatal("unexpected state on record wire")
					}
				}
				if paths != nil {
					paths.restart()
				} else {
					fixture.restart()
				}
				if fixture.engine.TeamNoticeState() != next {
					t.Fatal("state lost on replay")
				}
				previous = next
			}
		})
	}
}

func TestTeamNoticeStateRegularFile(t *testing.T) {
	for _, kind := range []string{"regular", "missing", "invalid", "oversized", "nul", "symlink-in", "symlink-out", "directory", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "state")
			fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			switch kind {
			case "regular":
				err = os.WriteFile(path, []byte("new"), 0600)
			case "invalid":
				err = os.WriteFile(path, []byte{0xff}, 0600)
			case "oversized":
				err = os.WriteFile(path, []byte(strings.Repeat("x", flow.MaxTeamNoticeState+1)), 0600)
			case "nul":
				err = os.WriteFile(path, []byte{0}, 0600)
			case "symlink-in", "symlink-out":
				target := filepath.Join(dir, "other")
				if kind == "symlink-out" {
					target = filepath.Join(t.TempDir(), "other")
				}
				if err := os.WriteFile(target, []byte("valid target"), 0600); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(target, path)
			case "directory":
				err = os.Mkdir(path, 0700)
			case "fifo":
				err = unix.Mkfifo(path, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			state := noticeStateFile{initial: "previous", local: &app{}}
			started := time.Now()
			state.read(fd)
			if time.Since(started) > time.Second {
				t.Fatal("state read did not refuse promptly")
			}
			if kind == "regular" {
				if state.refusal != nil || state.value == nil || *state.value != "new" {
					t.Fatal("valid regular file refused")
				}
			} else if !errors.Is(state.refusal, errTeamNoticeState) || state.value != nil {
				t.Fatal("invalid file accepted")
			}
		})
	}
}

func TestTeamNotifyStatePinnedDirectory(t *testing.T) {
	for _, mode := range []string{"legacy", "staged", "path"} {
		operations := []string{"swap-valid", "swap-missing", "swap-invalid"}
		if mode == "legacy" {
			operations = append(operations, "symlink-in", "symlink-out", "missing", "directory", "fifo", "oversized", "invalid", "nul")
		}
		for _, operation := range operations {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				fixture := newTeamNotifyFixture(t, 5)
				var paths *pathFixture
				if mode == "path" {
					paths = &pathFixture{teamNotifyFixture: fixture}
					fixture.configureRoute()
					fixture.cfg.TeamNotify.RoutePaths = true
					fixture.app.changedFiles = paths
					paths.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`)
				}
				if mode != "legacy" {
					fixture.cfg.TeamNotify.Stages = []string{"ready"}
					fixture.cfg.TeamNotify.ReportVersion = 2
					fixture.mode("v2")
					fixture.thread("example-thread")
				}
				add := func(number int) {
					if paths != nil {
						paths.add("acme/app", number, github.ChecksNone)
					} else {
						fixture.add("acme/app", number, false, github.ChecksNone)
					}
				}
				round := func(loop supervise.Loop, wantErr error, key string) {
					t.Helper()
					var want []string
					if key != "" {
						if paths != nil {
							key += "|example|ready"
						}
						want = []string{key}
					}
					if paths != nil {
						paths.round(loop, wantErr, want...)
					} else {
						fixture.round(loop, wantErr, want...)
					}
				}
				const previous = "previous\n\t界"
				if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(previous), 0600); err != nil {
					t.Fatal(err)
				}
				add(1)
				round(fixture.loop(), nil, "acme/app#1")
				output := previous
				switch operation {
				case "oversized":
					output = strings.Repeat("x", flow.MaxTeamNoticeState+1)
				case "invalid":
					output = "\xff"
				case "nul":
					output = "\x00"
				default:
					if err := os.WriteFile(filepath.Join(fixture.dir, "state-operation"), []byte(operation), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(output), 0600); err != nil {
					t.Fatal(err)
				}
				add(2)
				before := fixture.engine.LastSeq()
				loop := fixture.loop()
				health := supervise.NewHealth(time.Now, nil)
				supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{
					Health: health, Out: &fixture.out, Err: &fixture.out,
					Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
				})
				status := health.Snapshot().Loops[0]
				if operation == "swap-valid" {
					if status.State == "failing" || status.LastError != "" {
						t.Fatalf("unchanged original state refused: %+v", status)
					}
				} else if status.State != "failing" || status.LastError != errTeamNoticeState.Error() {
					t.Fatalf("unexpected refusal health: %+v", status)
				}
				if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() {
					t.Fatal("original state or valid receipt lost")
				}
				events, err := fixture.storage.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				receipts := 0
				for _, event := range events {
					if strings.Contains(string(event.Data), "replacement-directory-state") || strings.Contains(string(event.Data), "symlink-target-state") {
						t.Fatal("replacement state entered event store")
					}
					if event.Seq <= before {
						continue
					}
					if event.Type == flow.EvTeamNoticeStateUpdated {
						t.Fatal("state changed after pathname manipulation")
					}
					if event.Type == flow.EvPRNoticesRecorded || event.Type == flow.EvPRStageNoticesRecorded {
						receipts++
						if mode != "legacy" && !strings.Contains(string(event.Data), `"thread":"example-thread"`) {
							t.Fatal("valid thread receipt lost")
						}
					}
				}
				if receipts != 1 {
					t.Fatalf("got %d receipt events", receipts)
				}
				data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
				var attempt teamNotifyAttempt
				if err != nil || json.Unmarshal(data, &attempt) != nil {
					t.Fatal("missing attempt")
				}
				for _, marker := range []string{previous, "replacement-directory-state", "symlink-target-state", filepath.Dir(attempt.File)} {
					if strings.Contains(fixture.out.String(), marker) || strings.Contains(status.LastError, marker) {
						t.Fatal("state or temporary pathname leaked")
					}
				}
				calls := fixture.recordCalls
				for range maxTeamCarryRounds + 2 {
					round(loop, nil, "")
				}
				if fixture.recordCalls != calls {
					t.Fatal("accepted receipt was retried")
				}
				if err := os.Remove(filepath.Join(fixture.dir, "state-operation")); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(fixture.dir, "state-output")); err != nil {
					t.Fatal(err)
				}
				if paths != nil {
					paths.restart()
				} else {
					fixture.restart()
				}
				if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() {
					t.Fatal("restart lost original state or receipt")
				}
				add(3)
				round(fixture.loop(), nil, "acme/app#3")
				data, err = os.ReadFile(filepath.Join(fixture.dir, "state-input"))
				if err != nil || string(data) != previous {
					t.Fatal("subsequent delivery did not receive original state")
				}
			})
		}
	}
}

func TestTeamNotifyStateReceiptFailures(t *testing.T) {
	for _, pathMode := range []bool{false, true} {
		for _, test := range []struct {
			name       string
			output     string
			failRecord bool
			wantErr    error
		}{
			{"refusal", "\x00", false, errTeamNoticeState},
			{"oversized", strings.Repeat("x", flow.MaxTeamNoticeState+1), false, errTeamNoticeState},
			{"invalid UTF-8", "\xff", false, errTeamNoticeState},
			{"missing", "", false, errTeamNoticeState},
			{"directory", "", false, errTeamNoticeState},
			{"fifo", "", false, errTeamNoticeState},
			{"symlink-in", "", false, errTeamNoticeState},
			{"symlink-out", "", false, errTeamNoticeState},
			{"refusal and record", "\xff", true, joinTeamErrors(errTeamNotifyRecord, errTeamNoticeState)},
			{"record only", "uncommitted", true, errTeamNotifyRecord},
		} {
			t.Run(fmt.Sprintf("paths=%t/%s", pathMode, test.name), func(t *testing.T) {
				var fixture *teamNotifyFixture
				var paths *pathFixture
				if pathMode {
					paths = newPathFixture(t, 5)
					fixture = paths.teamNotifyFixture
					paths.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`)
				} else {
					fixture = newTeamNotifyFixture(t, 5)
					fixture.cfg.TeamNotify.Stages = []string{"ready"}
				}
				fixture.cfg.TeamNotify.ReportVersion = 2
				fixture.mode("v2")
				fixture.thread("example-thread")
				const previous = "previous-state"
				writeState := func(value string) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
				add := func(number int) {
					if paths != nil {
						paths.add("acme/app", number, github.ChecksNone)
					} else {
						fixture.add("acme/app", number, false, github.ChecksNone)
					}
				}
				round := func(loop supervise.Loop, wantErr error, want ...string) {
					t.Helper()
					if paths != nil {
						for index := range want {
							want[index] += "|example|ready"
						}
						paths.round(loop, wantErr, want...)
					} else {
						fixture.round(loop, wantErr, want...)
					}
				}
				add(1)
				writeState(previous)
				round(fixture.loop(), nil, "acme/app#1")
				add(2)
				writeState(test.output)
				if slices.Contains([]string{"missing", "directory", "fifo", "symlink-in", "symlink-out"}, test.name) {
					if err := os.WriteFile(filepath.Join(fixture.dir, "state-operation"), []byte(test.name), 0600); err != nil {
						t.Fatal(err)
					}
				}
				fixture.failRecord = test.failRecord
				loop := fixture.loop()
				health := supervise.NewHealth(time.Now, nil)
				supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{
					Health: health, Out: &fixture.out, Err: &fixture.out,
					Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
				})
				status := health.Snapshot().Loops[0]
				if status.State != "failing" || status.LastError != test.wantErr.Error() || strings.ContainsAny(status.LastError, "\r\n") || strings.Contains(fixture.out.String(), previous) {
					t.Fatalf("unexpected loop health: %+v", status)
				}
				if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() != test.failRecord {
					t.Fatal("failed round stored unexpected state or receipts")
				}
				var attempt teamNotifyAttempt
				data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
				if err != nil || json.Unmarshal(data, &attempt) != nil || len(attempt.Notices) != 1 || attempt.Notices[0].PR != "acme/app#2" {
					t.Fatal("missing delivery attempt")
				}
				if strings.Contains(status.LastError, filepath.Dir(attempt.File)) || strings.Contains(fixture.out.String(), filepath.Dir(attempt.File)) {
					t.Fatal("temp directory exposed in diagnostics")
				}
				before := fixture.recordCalls
				wireBefore := len(fixture.wire)
				if test.failRecord {
					fixture.failRecord = true
					round(loop, errTeamNotifyRecord)
					if fixture.recordCalls != before+1 || !fixture.registered("acme/app#2").NoticedAt.IsZero() || fixture.engine.TeamNoticeState() != previous {
						t.Fatal("failed pending retry committed receipts or state")
					}
					for _, entry := range fixture.wire[wireBefore:] {
						if strings.HasPrefix(entry, "/record ") && strings.Contains(entry, `"state":`) {
							t.Fatal("failed pending retry sent state")
						}
					}
					before = fixture.recordCalls
					wireBefore = len(fixture.wire)
				}
				round(loop, nil)
				if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() {
					t.Fatal("receipt retry did not preserve previous state")
				}
				if test.failRecord {
					var retry string
					for _, entry := range fixture.wire[wireBefore:] {
						if strings.HasPrefix(entry, "/record ") {
							retry = entry
						}
					}
					if fixture.recordCalls != before+1 || strings.Contains(retry, `"state":`) || !strings.Contains(retry, `"pr":"acme/app#2"`) || !strings.Contains(retry, `"thread":"example-thread"`) {
						t.Fatal("pending receipt retry stored state")
					}
				} else if fixture.recordCalls != before {
					t.Fatal("accepted receipts were reissued")
				}
				events, err := fixture.storage.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				found := 0
				for _, event := range events {
					if event.Type != flow.EvPRStageNoticesRecorded {
						continue
					}
					var payload struct {
						Notices []flow.TeamStageNotice `json:"notices"`
					}
					if err := json.Unmarshal(event.Data, &payload); err != nil {
						t.Fatal(err)
					}
					for _, notice := range payload.Notices {
						if notice.PR == "acme/app#2" {
							if notice.Thread != "example-thread" {
								t.Fatal("thread missing from durable receipt")
							}
							found++
						}
					}
				}
				if found != 1 {
					t.Fatalf("got %d durable receipts", found)
				}
				if paths != nil {
					paths.restart()
				} else {
					fixture.restart()
				}
				before = fixture.recordCalls
				round(fixture.loop(), nil)
				if fixture.recordCalls != before || fixture.registered("acme/app#2").NoticedAt.IsZero() || fixture.engine.TeamNoticeState() != previous {
					t.Fatal("committed receipt lost or reissued after replay")
				}
				if test.failRecord {
					add(3)
					fixture.failRecord = true
					writeState("\x00")
					round(fixture.loop(), joinTeamErrors(errTeamNotifyRecord, errTeamNoticeState), "acme/app#3")
					if paths != nil {
						paths.restart()
					} else {
						fixture.restart()
					}
					if !fixture.registered("acme/app#3").NoticedAt.IsZero() || fixture.engine.TeamNoticeState() != previous {
						t.Fatal("uncommitted state or receipt survived restart")
					}
					round(fixture.loop(), errTeamNoticeState, "acme/app#3")
				}
			})
		}
	}
}

func TestTeamNoticeStateCommandFailures(t *testing.T) {
	for _, deliveryMode := range []string{"legacy", "staged", "path"} {
		for _, mode := range []string{"fail", "duplicate", "oversized"} {
			t.Run(deliveryMode+"/"+mode, func(t *testing.T) {
				fixture := newTeamNotifyFixture(t, 5)
				var paths *pathFixture
				if deliveryMode == "path" {
					paths = &pathFixture{teamNotifyFixture: fixture}
					fixture.configureRoute()
					fixture.cfg.TeamNotify.RoutePaths = true
					fixture.app.changedFiles = paths
					paths.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`)
				} else if deliveryMode == "staged" {
					fixture.cfg.TeamNotify.Stages = []string{"ready"}
				}
				add := func(number int) {
					if paths != nil {
						paths.add("acme/app", number, github.ChecksNone)
					} else {
						fixture.add("acme/app", number, false, github.ChecksNone)
					}
				}
				round := func(loop supervise.Loop, wantErr error, key string) string {
					t.Helper()
					if paths == nil {
						return fixture.round(loop, wantErr, key)[0].ID
					}
					paths.round(loop, wantErr, key+"|example|ready")
					data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
					var attempt teamNotifyAttempt
					if err != nil || json.Unmarshal(data, &attempt) != nil || len(attempt.Notices) != 1 {
						t.Fatal("missing command attempt")
					}
					return attempt.Notices[0].ID
				}
				const previous = "previous-state"
				if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(previous), 0600); err != nil {
					t.Fatal(err)
				}
				add(1)
				round(fixture.loop(), nil, "acme/app#1")
				const key = "acme/app#2"
				add(2)
				if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte("new-state"), 0600); err != nil {
					t.Fatal(err)
				}
				fixture.mode(mode)
				loop := fixture.loop()
				wantErr := teamDeliveryErrors.report
				if mode == "fail" {
					wantErr = teamDeliveryErrors.command
				}
				before := fixture.recordCalls
				first := round(loop, wantErr, key)
				if fixture.recordCalls != before || fixture.engine.TeamNoticeState() != previous || !fixture.registered(key).NoticedAt.IsZero() {
					t.Fatal("failed command committed state or receipt")
				}
				fixture.mode("ok")
				retry := round(loop, nil, key)
				if retry != first || fixture.engine.TeamNoticeState() != "new-state" || !slices.Contains(fixture.requests[len(fixture.requests)-1].Carry, key) {
					t.Fatal("retry did not preserve delivery identity and state")
				}
				data, err := os.ReadFile(filepath.Join(fixture.dir, "state-input"))
				if err != nil || string(data) != previous {
					t.Fatal("retry received uncommitted state")
				}
			})
		}
	}
}

func TestTeamNoticeStateLegacyRecordFailure(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%t", refused), func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			const previous = "previous-state"
			if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(previous), 0600); err != nil {
				t.Fatal(err)
			}
			fixture.add("acme/app", 1, false, github.ChecksNone)
			fixture.round(fixture.loop(), nil, "acme/app#1")
			output := "uncommitted-state"
			wantErr := errTeamNotifyRecord
			if refused {
				output = "\x00"
				wantErr = joinTeamErrors(errTeamNotifyRecord, errTeamNoticeState)
			}
			if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(output), 0600); err != nil {
				t.Fatal(err)
			}
			fixture.add("acme/app", 2, false, github.ChecksNone)
			fixture.failRecord = true
			loop := fixture.loop()
			first := fixture.round(loop, wantErr, "acme/app#2")[0]
			if fixture.engine.TeamNoticeState() != previous || !fixture.registered("acme/app#2").NoticedAt.IsZero() {
				t.Fatal("failed record stored state or receipt")
			}
			fixture.restart()
			if fixture.engine.TeamNoticeState() != previous || !fixture.registered("acme/app#2").NoticedAt.IsZero() {
				t.Fatal("uncommitted state or receipt replayed")
			}
			if err := os.Remove(filepath.Join(fixture.dir, "state-output")); err != nil {
				t.Fatal(err)
			}
			retry := fixture.round(fixture.loop(), nil, "acme/app#2")[0]
			if retry.ID != first.ID || fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() {
				t.Fatal("legacy retry lost identity or previous state")
			}
		})
	}
}

func TestTeamNoticeStateEndFailures(t *testing.T) {
	for _, staged := range []bool{false, true} {
		for _, endpoint := range []string{"/ended", "/reopened"} {
			if !staged && endpoint == "/reopened" {
				continue
			}
			for _, refused := range []bool{false, true} {
				t.Run(fmt.Sprintf("staged=%t/%s/refused=%t", staged, endpoint, refused), func(t *testing.T) {
					fixture := newTeamNotifyFixture(t, 5)
					if staged {
						fixture.cfg.TeamNotify.Stages = []string{"ready", "closed"}
					}
					const previous = "previous-state"
					if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(previous), 0600); err != nil {
						t.Fatal(err)
					}
					fixture.add("acme/app", 3, false, github.ChecksNone)
					fixture.round(fixture.loop(), nil, "acme/app#3")
					other := fixture.add("acme/app", 1, false, github.ChecksNone)
					if endpoint == "/ended" {
						other.State = github.PRClosed
					} else {
						if _, err := fixture.engine.RecordPREnded(t.Context(), "instance", "acme/app#1", "closed", true, false, fixture.now); err != nil {
							t.Fatal(err)
						}
					}
					fixture.add("acme/app", 2, false, github.ChecksNone)
					fixture.failEndPath = teamNotifyPath + endpoint
					output := "new-state"
					wantErr := errTeamNotifyEnded
					if refused {
						output = "\x00"
						wantErr = joinTeamErrors(errTeamNotifyEnded, errTeamNoticeState)
					}
					if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(output), 0600); err != nil {
						t.Fatal(err)
					}
					fixture.round(fixture.loop(), wantErr, "acme/app#2")
					if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#2").NoticedAt.IsZero() {
						t.Fatal("end failure did not preserve state and receipt")
					}
				})
			}
		}
	}
}

func TestTeamNotifyLegacyWire(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	fixture.now = time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	fixture.cfg.Teams[0].Since = fixture.now
	fixture.configureRoute()
	fixture.destinations["acme/app"] = fixture.cfg.Teams[0]
	fixture.routeReport("ok")
	fixture.add("acme/app", 1, false, github.ChecksFailure)
	closed := fixture.add("acme/app", 2, false, github.ChecksNone)
	closed.State = github.PRClosed
	loop := fixture.loop()
	fixture.round(loop, nil, "acme/app#1")
	want := []string{
		`/repos {"since":"2026-12-03T07:00:00Z","limit":200}`,
		`/candidates {"routes":[{"repo":"acme/app","since":"2026-12-03T08:00:00Z"}],"carry":null,"limit":5}`,
		`/ended {"pr":"acme/app#2","state":"closed"}`,
		`/record {"notices":[{"pr":"acme/app#1","team":"example"}]}`,
	}
	if !slices.Equal(fixture.wire, want) {
		t.Fatalf("legacy wire = %q, want %q", fixture.wire, want)
	}
	data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
	var attempt teamNotifyAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil {
		t.Fatalf("legacy notice attempt: %v", err)
	}
	const input = `{"notices":[{"id":"t-75d9d023c5cd82fce97dec0fc2d8af7c51318d23c99eb23becb589f93dabf30c","pr":"acme/app#1","repo":"acme/app","number":1,"url":"https://example.com/pull/acme/app#1","title":"","author":"","author_is_bot":false,"team":"example","channel":"#example-private-channel","mention":"@example-private-mention","observed_at":"2026-12-03T08:00:00Z","workstream":"default","item_id":"I1","ref":"acme/app#1","item_title":"Example PR","item_owner":"pat","source_owner":"pat","slice_id":"I1.1","slice_title":"Example PR","head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`
	if string(attempt.Payload) != input {
		t.Fatalf("legacy notice input = %s, want %s", attempt.Payload, input)
	}
	closed.State = github.PROpen
	fixture.restart()
	fixture.round(fixture.loop(), nil)
	if len(fixture.source.reads) != 2 {
		t.Fatal("legacy closed PR was revisited")
	}
}

func TestTeamNotifyMetadata(t *testing.T) {
	for _, staged := range []bool{false, true} {
		for _, test := range []struct {
			field, author string
			bot           bool
		}{
			{`,"author":{"login":"pat","is_bot":false}`, "pat", false},
			{`,"author":{"login":"app/example-bot","is_bot":true}`, "app/example-bot", true},
			{`,"author":{"login":"example-bot[bot]"}`, "example-bot[bot]", true},
			{`,"author":{"login":"app/","is_bot":true}`, "", false},
			{`,"author":null`, "", false},
			{"", "", false},
		} {
			fixture := newTeamNotifyFixture(t, 5)
			if staged {
				fixture.cfg.TeamNotify.Stages = []string{"ready"}
			}
			pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
			parsed, err := github.ParsePR("acme/app", []byte(`{"title":"Example change"`+test.field+`}`))
			if err != nil {
				t.Fatal(err)
			}
			pr.Title, pr.Author, pr.AuthorIsBot = parsed.Title, parsed.Author, parsed.AuthorIsBot
			if _, err := fixture.engine.SetOwner(t.Context(), "pat", "", fixture.registered("acme/app#1").ItemID, "team"); err != nil {
				t.Fatal(err)
			}
			if !staged {
				pr.HeadSHA = "short"
			}
			notices := fixture.round(fixture.loop(), nil, "acme/app#1")
			assertTeamMetadataKeys(t, fixture.dir)
			if len(notices) != 1 || notices[0].Title != "Example change" || notices[0].Author != test.author || notices[0].AuthorIsBot != test.bot || notices[0].ItemOwner != "team" || notices[0].SourceOwner != "pat" || notices[0].HeadSHA != pr.HeadSHA || len(fixture.source.reads) != 1 || fixture.boardReads != 0 {
				t.Fatalf("staged=%v author=%s notices=%+v reads=%v", staged, test.field, notices, fixture.source.reads)
			}
		}
	}
}

func assertTeamMetadataKeys(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "attempt"))
	var attempt teamNotifyAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil {
		t.Fatalf("attempt: %v", err)
	}
	var raw struct {
		Notices []map[string]any `json:"notices"`
	}
	if err := json.Unmarshal(attempt.Payload, &raw); err != nil {
		t.Fatal(err)
	}
	for _, notice := range raw.Notices {
		for _, key := range []string{"title", "author", "item_owner", "source_owner", "head_sha"} {
			if _, ok := notice[key].(string); !ok {
				t.Fatalf("missing string field %s", key)
			}
		}
		if _, ok := notice["author_is_bot"].(bool); !ok {
			t.Fatal("missing boolean author_is_bot")
		}
	}
}

func TestTeamNotifyStagePredicates(t *testing.T) {
	for _, test := range []struct {
		name, head, mergeable, mergeState, want string
		current, askOpen                        bool
		checks                                  github.Checks
	}{
		{"highest reached", testTeamHead, "MERGEABLE", "CLEAN", "merge_ready", true, true, github.ChecksSuccess},
		{"new unrecorded head", testTeamNextHead, "MERGEABLE", "CLEAN", "checks_green", true, true, github.ChecksSuccess},
		{"different PR", testTeamHead, "MERGEABLE", "CLEAN", "checks_green", false, true, github.ChecksSuccess},
		{"closed merge ask", testTeamHead, "MERGEABLE", "CLEAN", "approved", true, false, github.ChecksSuccess},
		{"live red", testTeamHead, "MERGEABLE", "CLEAN", "approved", true, true, github.ChecksFailure},
		{"live red and not approved", testTeamHead, "MERGEABLE", "CLEAN", "ready", false, false, github.ChecksFailure},
		{"behind", testTeamHead, "MERGEABLE", "BEHIND", "approved", true, true, github.ChecksSuccess},
		{"dirty", testTeamHead, "MERGEABLE", "DIRTY", "approved", true, true, github.ChecksSuccess},
		{"conflict", testTeamHead, "CONFLICTING", "UNKNOWN", "approved", true, true, github.ChecksSuccess},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := flow.TeamCandidate{Current: test.current, ApprovedSHA: testTeamHead, MergeAsk: &flow.TeamMergeAsk{Open: test.askOpen}}
			pr := github.Snapshot{State: github.PROpen, HeadSHA: test.head, HeadChecks: test.checks, Mergeable: test.mergeable, MergeState: test.mergeState}
			reader := teamReviewReader{}
			if got := reader.selectStage(t.Context(), candidate, pr, []string{"ready", "checks_green", "approved", "merge_ready"}, false, time.Time{}); got != test.want {
				t.Fatalf("stage = %q, want %q", got, test.want)
			}
			if got := reader.selectStage(t.Context(), candidate, pr, []string{"ready"}, false, time.Time{}); got != "ready" {
				t.Fatalf("ready-only stage = %q, want ready", got)
			}
		})
	}
}

func TestTeamNotifyUsesLiveChecksAndMergeAsk(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	const key = "acme/app#1"
	fixture.cfg.TeamNotify.Stages = []string{"checks_green", "merge_ready"}
	pr := fixture.add("acme/app", 1, false, github.ChecksFailure)
	slice := fixture.registered(key).SliceID
	if _, err := fixture.engine.ChecksCompleted(t.Context(), "instance", "", slice, pr.HeadSHA, true); err != nil {
		t.Fatal(err)
	}
	loop := fixture.loop()
	fixture.round(loop, nil)
	fixture.approve(key, pr.HeadSHA)
	if _, err := fixture.engine.MergeReadiness(t.Context(), "instance", "", slice, "acme/app", 1, pr.HeadSHA, "", true, ""); err != nil {
		t.Fatal(err)
	}
	fixture.round(loop, nil)
	pr.HeadChecks, pr.MergeState = github.ChecksSuccess, "BEHIND"
	fixture.stage(loop, key, "checks_green")
	pr.MergeState = "CLEAN"
	fixture.stage(loop, key, "merge_ready")
}

func TestTeamNotifyReadyWithGreenChecks(t *testing.T) {
	for _, test := range []struct {
		name    string
		stages  []string
		perHead bool
	}{
		{name: "ready only", stages: []string{"ready"}},
		{name: "per-head defaults to ready", perHead: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			fixture.cfg.TeamNotify.Stages, fixture.cfg.TeamNotify.PerHead = test.stages, test.perHead
			fixture.add("acme/app", 1, false, github.ChecksSuccess)
			loop := fixture.loop()
			fixture.stage(loop, "acme/app#1", "ready")
			fixture.round(loop, nil)
			if got := len(fixture.source.reads); got != 1 {
				t.Fatalf("GitHub reads = %d, want 1", got)
			}
		})
	}
}

func TestTeamNotifyPerHeadPreservesStageFloor(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	fixture.cfg.TeamNotify.Stages = []string{"ready", "checks_green"}
	fixture.cfg.TeamNotify.PerHead = true
	pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
	loop := fixture.loop()
	first := fixture.stage(loop, "acme/app#1", "checks_green")
	pr.HeadSHA, pr.HeadChecks = testTeamNextHead, github.ChecksPending
	fixture.round(loop, nil)
	pr.HeadChecks = github.ChecksSuccess
	second := fixture.stage(loop, "acme/app#1", "checks_green")
	if first.ID == second.ID {
		t.Fatal("checks receipts on different heads share an ID")
	}
}

func TestTeamNotifyStageFloorStopsScan(t *testing.T) {
	const key = "acme/app#1"
	for _, test := range []struct {
		name             string
		stages           []string
		perHead, closePR bool
	}{
		{name: "approved skips ready and checks", stages: []string{"ready", "checks_green", "approved"}},
		{name: "approved skips per-head checks", stages: []string{"checks_green", "approved"}, perHead: true},
		{name: "approved and closed satisfy all stages", stages: []string{"ready", "approved", "closed"}, closePR: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			fixture.cfg.TeamNotify.Stages, fixture.cfg.TeamNotify.PerHead = test.stages, test.perHead
			pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
			fixture.approve(key, pr.HeadSHA)
			loop := fixture.loop()
			fixture.stage(loop, key, "approved")
			wantReads := 1
			if test.closePR {
				pr.State = github.PRClosed
				fixture.stage(loop, key, "closed")
				wantReads++
			}
			fixture.round(loop, nil)
			fixture.restart()
			fixture.round(fixture.loop(), nil)
			if got := len(fixture.source.reads); got != wantReads {
				t.Fatalf("GitHub reads = %d, want %d", got, wantReads)
			}
		})
	}
}

func TestTeamNotifyStageCutoffAndJump(t *testing.T) {
	const key = "acme/app#1"
	t.Run("checks after cutoff, first seen before", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"checks_green"}
		pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
		fixture.cfg.TeamNotify.StagesSince = fixture.now.Add(time.Minute)
		fixture.now = fixture.now.Add(2 * time.Minute)
		pr.ChecksGreenAt = fixture.now
		fixture.stage(fixture.loop(), key, "checks_green")
	})
	t.Run("approval before cutoff, merged after", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"approved", "merged"}
		pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
		fixture.approve(key, pr.HeadSHA)
		fixture.cfg.TeamNotify.StagesSince = fixture.now.Add(time.Minute)
		fixture.now = fixture.now.Add(2 * time.Minute)
		loop := fixture.loop()
		fixture.round(loop, nil)
		pr.State, pr.MergedAt = github.PRMerged, fixture.now
		fixture.stage(loop, key, "merged")
	})
	t.Run("withdrawal and new approval after cutoff", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"approved"}
		pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
		fixture.approve(key, pr.HeadSHA)
		fixture.cfg.TeamNotify.StagesSince = fixture.now.Add(time.Minute)
		fixture.now = fixture.now.Add(2 * time.Minute)
		loop := fixture.loop()
		fixture.round(loop, nil)
		pr.HeadSHA = testTeamNextHead
		if _, err := fixture.engine.PROpened(t.Context(), "instance", "", fixture.registered(key).SliceID, "acme/app", 1, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		fixture.approve(key, pr.HeadSHA)
		fixture.stage(loop, key, "approved")
	})
	t.Run("old merge observed after upgrade leaves scan", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"merged"}
		pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
		pr.State, pr.MergedAt = github.PRMerged, fixture.now
		fixture.cfg.TeamNotify.StagesSince = fixture.now.Add(time.Minute)
		fixture.now = fixture.now.Add(2 * time.Minute)
		loop := fixture.loop()
		fixture.round(loop, nil)
		fixture.round(loop, nil)
		if len(fixture.source.reads) != 1 || !fixture.registered(key).EndReachAt.Equal(pr.MergedAt) {
			t.Fatalf("old merge was not pruned: %v", fixture.source.reads)
		}
	})
	t.Run("ready before cutoff by first seen", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"ready"}
		fixture.add("acme/app", 1, false, github.ChecksNone)
		fixture.cfg.TeamNotify.StagesSince = fixture.now.Add(time.Minute)
		fixture.now = fixture.now.Add(2 * time.Minute)
		fixture.round(fixture.loop(), nil)
		if len(fixture.source.reads) != 0 {
			t.Fatal("ready with unknown reach should be passed")
		}
	})
}

func TestTeamNotifyStagedReopen(t *testing.T) {
	const key = "acme/app#1"
	t.Run("closed told then same-head reopen and merge", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"ready", "closed", "merged"}
		pr := fixture.add("acme/app", 1, false, github.ChecksNone)
		loop := fixture.loop()
		fixture.stage(loop, key, "ready")
		pr.State, pr.ClosedAt = github.PRClosed, fixture.now
		fixture.stage(loop, key, "closed")
		pr.State = github.PROpen
		fixture.round(loop, nil)
		if !fixture.registered(key).EndedAt.IsZero() {
			t.Fatal("live same-head reopen did not clear closed end")
		}
		pr.State, pr.MergedAt = github.PRMerged, fixture.now
		fixture.stage(loop, key, "merged")
		fixture.restart()
		fixture.round(fixture.loop(), nil)
		if len(fixture.source.reads) != 4 {
			t.Fatalf("merged PR stayed in scan: %v", fixture.source.reads)
		}
	})
	t.Run("reopened PR resumes above ready", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"ready", "approved"}
		pr := fixture.add("acme/app", 1, false, github.ChecksNone)
		loop := fixture.loop()
		fixture.stage(loop, key, "ready")
		pr.State = github.PRClosed
		fixture.round(loop, nil)
		pr.State = github.PROpen
		fixture.approve(key, pr.HeadSHA)
		if fixture.registered(key).EndState != "closed" {
			t.Fatal("approval reopened the PR")
		}
		fixture.stage(loop, key, "approved")
	})
	t.Run("closed draft later readied", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"ready", "closed"}
		pr := fixture.add("acme/app", 1, true, github.ChecksNone)
		pr.State = github.PRClosed
		loop := fixture.loop()
		fixture.round(loop, nil)
		if !fixture.registered(key).EndDraft {
			t.Fatal("closed draft not recorded")
		}
		pr.State, pr.Draft = github.PROpen, false
		fixture.stage(loop, key, "ready")
	})
	t.Run("fully told closed leaves scan", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"ready", "closed"}
		pr := fixture.add("acme/app", 1, false, github.ChecksNone)
		loop := fixture.loop()
		fixture.stage(loop, key, "ready")
		pr.State = github.PRClosed
		fixture.stage(loop, key, "closed")
		fixture.round(loop, nil)
		if len(fixture.source.reads) != 2 {
			t.Fatalf("fully told closed PR stayed in scan: %v", fixture.source.reads)
		}
	})
}

func TestTeamNotifyRecordedMergeAfterClose(t *testing.T) {
	const key = "acme/app#1"
	for _, test := range []struct {
		name                                         string
		legacyClose, restartAfterMerge, explicitTime bool
	}{
		{name: "legacy close then recorded merge after upgrade", legacyClose: true, explicitTime: true},
		{name: "staged close then timestamp-omitted merge after restart", restartAfterMerge: true},
		{name: "staged close then timestamp-omitted merge without restart"},
		{name: "explicit timestamp control", explicitTime: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 5)
			cutoff := fixture.now.Add(time.Minute)
			if !test.legacyClose {
				fixture.cfg.TeamNotify.Stages = []string{"merged"}
				fixture.cfg.TeamNotify.StagesSince = cutoff
			}
			pr := fixture.add("acme/app", 1, false, github.ChecksNone)
			pr.State, pr.ClosedAt = github.PRClosed, fixture.now
			loop := fixture.loop()
			fixture.round(loop, nil)
			closed := fixture.registered(key)
			if closed.EndState != "closed" || !closed.EndedAt.Before(cutoff) {
				t.Fatalf("did not record a pre-cutoff close: %+v", closed)
			}
			if test.legacyClose {
				fixture.restart()
				fixture.cfg.TeamNotify.Stages = []string{"merged"}
				fixture.cfg.TeamNotify.StagesSince = cutoff
				fixture.configureRoute()
				fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
				loop = fixture.loop()
			}
			fixture.now = cutoff.Add(time.Minute)
			pr.State, pr.MergedAt = github.PRMerged, fixture.now
			var details flow.MergeDetails
			if test.explicitTime {
				details.MergedAt = pr.MergedAt
			}
			if _, err := fixture.engine.PRMerged(t.Context(), "instance", "", closed.SliceID, "reviewer", details); err != nil {
				t.Fatal(err)
			}
			if test.restartAfterMerge {
				fixture.restart()
				loop = fixture.loop()
			}
			fixture.stage(loop, key, "merged")
			if merged := fixture.registered(key); merged.EndState != "merged" || !merged.EndedAt.Equal(closed.EndedAt) || !merged.EndReachAt.Equal(pr.MergedAt) {
				t.Fatalf("did not retain the first end and learn the merge reach: %+v", merged)
			}
			fixture.restart()
			fixture.round(fixture.loop(), nil)
			if got := len(fixture.source.reads); got != 2 {
				t.Fatalf("GitHub reads = %d, want one close and one merge", got)
			}
		})
	}
}

func TestTeamNotifyStagePendingReceipt(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	const key = "acme/app#1"
	fixture.cfg.TeamNotify.Stages = []string{"ready", "approved"}
	pr := fixture.add("acme/app", 1, false, github.ChecksNone)
	loop := fixture.loop()
	fixture.failRecord = true
	first := fixture.round(loop, errTeamNotifyRecord, key)[0]
	if first.Stage != "ready" || !fixture.registered(key).NoticedAt.IsZero() {
		t.Fatalf("unexpected first delivery: %+v", first)
	}
	fixture.approve(key, pr.HeadSHA)
	fixture.failRecord = true
	before := len(fixture.wire)
	fixture.round(loop, errTeamNotifyRecord)
	if len(fixture.wire) != before+1 || !strings.HasPrefix(fixture.wire[before], "/record ") {
		t.Fatalf("new work while a receipt was pending: %v", fixture.wire[before:])
	}
	fixture.onRecord = func(_ *http.Request) {
		if fixture.recordCalls != 4 {
			return
		}
		if _, err := fixture.engine.RecordPREnded(t.Context(), "instance", key, "closed", true, false, fixture.now); err != nil {
			t.Fatal(err)
		}
	}
	before = len(fixture.wire)
	fixture.stage(loop, key, "approved")
	if len(fixture.wire) != before+3 || !strings.Contains(fixture.wire[before], `"stage":"ready"`) ||
		!strings.HasPrefix(fixture.wire[before+1], "/candidates ") || !strings.Contains(fixture.wire[before+2], `"stage":"approved"`) {
		t.Fatalf("receipt order: %v", fixture.wire[before:])
	}
	fixture.restart()
	fixture.round(fixture.loop(), nil)
	if fixture.registered(key).EndState != "closed" || len(fixture.source.reads) != 2 {
		t.Fatal("a receipt was lost when the PR ended before record")
	}
}

func TestTeamNotifyThreadFollowUp(t *testing.T) {
	const key, thread = "acme/app#1", "example-private-thread"
	for _, test := range []struct {
		name                        string
		report, failRecord, restart bool
	}{
		{name: "normal", report: true},
		{name: "no handle"},
		{name: "replay", report: true, restart: true},
		{name: "pending", report: true, failRecord: true},
		{name: "pending lost on restart", report: true, failRecord: true, restart: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.cfg.TeamNotify.ReportVersion = 2
			fixture.cfg.TeamNotify.Stages = []string{"ready", "checks_green"}
			fixture.mode("v2")
			if test.report {
				fixture.thread(thread)
			}
			pr := fixture.add("acme/app", 1, false, github.ChecksNone)
			loop := fixture.loop()
			var wantErr error
			if test.failRecord {
				fixture.failRecord, wantErr = true, errTeamNotifyRecord
			}
			assertInput := func(wantThread string) {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
				var attempt teamNotifyAttempt
				if err != nil || json.Unmarshal(data, &attempt) != nil {
					t.Fatalf("could not read adapter input: %v", err)
				}
				containsThread := bytes.Contains(attempt.Payload, []byte(`"thread"`))
				if containsThread != (wantThread != "") || attempt.Notices[0].Thread != wantThread {
					t.Fatal("adapter input has the wrong thread")
				}
			}
			if first := fixture.round(loop, wantErr, key)[0]; first.Stage != "ready" {
				t.Fatalf("first stage = %q", first.Stage)
			}
			assertInput("")
			if test.restart {
				fixture.restart()
				loop = fixture.loop()
			}
			fixture.thread("")
			pr.HeadChecks = github.ChecksSuccess
			before := len(fixture.wire)
			fixture.stage(loop, key, "checks_green")
			var wantThread string
			if test.report && !(test.restart && test.failRecord) {
				wantThread = thread
			}
			assertInput(wantThread)
			wire := fixture.wire[before:]
			if test.failRecord && !test.restart {
				if len(wire) != 3 || !strings.HasPrefix(wire[0], "/record ") || !strings.Contains(wire[0], `"stage":"ready"`) ||
					!strings.Contains(wire[0], `"thread":"`+thread+`"`) {
					t.Fatal("the pending ready receipt was not retried with its thread before selection")
				}
				wire = wire[1:]
			}
			if len(wire) != 2 || !strings.HasPrefix(wire[0], "/candidates ") || !strings.HasPrefix(wire[1], "/record ") ||
				!strings.Contains(wire[1], `"stage":"checks_green"`) || strings.Contains(wire[1], `"thread"`) {
				t.Fatal("the follow-up did not record exactly one checks_green receipt without a new thread")
			}
		})
	}
}

func TestTeamNotifyThreadReportFailureKeepsCarry(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.cfg.TeamNotify.ReportVersion = 2
	fixture.add("acme/app", 1, false, github.ChecksSuccess)
	const key = "acme/app#1"
	loop := fixture.loop()
	fixture.mode("v2-invalid")
	first := fixture.round(loop, teamDeliveryErrors.report, key)[0]
	if first.Stage != "ready" || fixture.recordCalls != 0 {
		t.Fatal("v2 alone did not issue ready, or recorded an invalid report")
	}
	fixture.mode("v2")
	second := fixture.stage(loop, key, "ready")
	if second.ID != first.ID || !slices.Equal(fixture.requests[1].Carry, []string{key}) {
		t.Fatal("invalid report lost its carried PR or changed its ID")
	}
}

func TestTeamNotifyV1RejectsThreadReport(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.cfg.TeamNotify.ReportVersion = 1
	fixture.cfg.TeamNotify.Stages = []string{"ready"}
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.thread("example-private-thread")
	fixture.mode("v2")
	fixture.round(fixture.loop(), teamDeliveryErrors.report, "acme/app#1")
	if fixture.recordCalls != 0 {
		t.Fatal("v1 recorded an object report")
	}
}

func TestTeamNotifyStageModeSwitches(t *testing.T) {
	const key = "acme/app#1"
	t.Run("legacy and staged ready", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.add("acme/app", 1, false, github.ChecksNone)
		fixture.round(fixture.loop(), nil, key)
		fixture.cfg.TeamNotify.Stages = []string{"ready"}
		fixture.restart()
		fixture.round(fixture.loop(), nil)
		if len(fixture.source.reads) != 1 {
			t.Fatal("legacy ready was not replayed for the staged team")
		}
	})
	t.Run("per-head both directions and staged to legacy", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.cfg.TeamNotify.Stages = []string{"checks_green"}
		pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
		fixture.stage(fixture.loop(), key, "checks_green")
		fixture.cfg.TeamNotify.PerHead = true
		fixture.restart()
		loop := fixture.loop()
		fixture.round(loop, nil)
		pr.HeadSHA = testTeamNextHead
		fixture.stage(loop, key, "checks_green")
		fixture.cfg.Teams[0].Name = "other"
		fixture.destinations = map[string]instance.Team{"acme/app": fixture.cfg.Teams[0]}
		fixture.stage(fixture.loop(), key, "checks_green")
		fixture.restart()
		fixture.cfg.TeamNotify.PerHead = false
		pr.HeadSHA = testTeamHead
		fixture.round(fixture.loop(), nil)
		fixture.cfg.TeamNotify.Stages = nil
		fixture.round(fixture.loop(), nil)
	})
	t.Run("route matching stage-only team and default ready", func(t *testing.T) {
		fixture := newTeamNotifyFixture(t, 5)
		fixture.configureRoute()
		fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "routed", Stages: []string{"checks_green"}})
		fixture.cfg.Teams[0].Repos = append(fixture.cfg.Teams[0].Repos, "acme/other")
		fixture.add("acme/app", 1, false, github.ChecksSuccess)
		fixture.add("acme/other", 1, false, github.ChecksNone)
		fixture.destinations["acme/other"] = fixture.cfg.Teams[0]
		fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
		loop := fixture.loop()
		notices := fixture.round(loop, nil, key, "acme/other#1")
		if notices[0].Stage != "checks_green" || notices[1].Stage != "ready" {
			t.Fatalf("unexpected resolved stages: %+v", notices)
		}
		fixture.round(loop, nil)
		if len(fixture.source.reads) != 2 {
			t.Fatal("conservative repo scan triggered extra PR reads")
		}
	})
}

func TestTeamNotifyRotatesAndReadsDrafts(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.source.fails["acme/app#1"] = true
	draft := fixture.add("acme/app", 2, true, github.ChecksFailure)
	fixture.add("acme/app", 3, false, github.ChecksNone)
	fixture.add("acme/app", 4, false, github.ChecksFailure)
	fixture.add("acme/unmapped", 1, false, github.ChecksNone)
	fixture.now = fixture.now.Add(-time.Nanosecond)
	fixture.add("acme/app", 5, false, github.ChecksNone)
	fixture.now = fixture.now.Add(time.Nanosecond)
	loop := fixture.loop()
	fixture.round(loop, errTeamNotifyReads)
	fixture.round(loop, nil)
	fixture.round(loop, nil, "acme/app#3")
	fixture.round(loop, nil, "acme/app#4")
	draft.Draft = false
	fixture.round(loop, errTeamNotifyReads)
	fixture.round(loop, nil, "acme/app#2")
	fixture.round(loop, errTeamNotifyReads)
	if want := []string{"acme/app#1", "acme/app#2", "acme/app#3", "acme/app#4", "acme/app#1", "acme/app#2", "acme/app#1"}; !slices.Equal(fixture.source.reads, want) {
		t.Fatalf("reads = %v; want %v", fixture.source.reads, want)
	}
}

func TestTeamNotifyRetriesAndReplays(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 8)
	closed := fixture.add("acme/app", 1, false, github.ChecksNone)
	merged := fixture.add("acme/app", 2, false, github.ChecksFailure)
	backToDraft := fixture.add("acme/app", 3, false, github.ChecksNone)
	fixture.add("acme/app", 4, false, github.ChecksNone)
	replaced := fixture.registered("acme/app#4")
	if _, err := fixture.engine.PROpened(t.Context(), "instance", "", replaced.SliceID, "acme/app", 5, "new"); err != nil {
		t.Fatal(err)
	}
	fixture.source.prs["acme/app#5"] = &github.PullRequest{Snapshot: github.Snapshot{State: github.PROpen}, URL: "https://example.com/pull/5"}
	loop := fixture.loop()
	fixture.failRecord = true
	first := fixture.round(loop, errTeamNotifyRecord, "acme/app#1", "acme/app#2", "acme/app#3", "acme/app#4", "acme/app#5")
	if !fixture.registered("acme/app#4").NoticedAt.IsZero() {
		t.Fatal("failed record was applied")
	}
	closed.State, merged.State, backToDraft.Draft = github.PRClosed, github.PRMerged, true
	fixture.add("acme/app", 6, false, github.ChecksNone).State = github.PRClosed
	fixture.add("acme/app", 7, false, github.ChecksNone)
	delete(fixture.source.prs, "acme/app#7")
	fixture.mode("duplicate")
	fixture.round(loop, teamDeliveryErrors.report, "acme/app#4", "acme/app#5")
	fixture.mode("ok")
	retry := fixture.round(loop, nil, "acme/app#4", "acme/app#5")
	if !slices.Equal(fixture.requests[2].Carry, []string{"acme/app#4", "acme/app#5"}) || retry[0].ID != first[3].ID || retry[1].ID != first[4].ID {
		t.Fatal("retry changed IDs or kept a non-issuable PR in carry")
	}
	for key, want := range map[string]string{"acme/app#1": "closed", "acme/app#2": "merged", "acme/app#6": "closed"} {
		if pr := fixture.registered(key); pr.EndState != want || pr.EndedAt.IsZero() || !pr.NoticedAt.IsZero() {
			t.Fatalf("terminal PR: %+v", pr)
		}
	}
	fixture.restart()
	closed.State, merged.State = github.PROpen, github.PROpen
	fixture.source.reads = nil
	fixture.round(fixture.loop(), nil)
	if !slices.Equal(fixture.source.reads, []string{"acme/app#3", "acme/app#7"}) || fixture.registered("acme/app#4").NoticedAt.IsZero() {
		t.Fatalf("replay reopened terminal or acknowledged PRs: %v", fixture.source.reads)
	}
}

func TestTeamNotifyRecordSurvivesCancellation(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.add("acme/app", 1, false, github.ChecksNone)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture.loopContext = ctx
	fixture.onRecord = func(req *http.Request) {
		cancel()
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > 5*time.Second || req.Context().Err() != nil {
			t.Fatal("record did not use a bounded non-cancelled context")
		}
	}
	fixture.round(fixture.loop(), nil, "acme/app#1")
	if fixture.registered("acme/app#1").NoticedAt.IsZero() {
		t.Fatal("notice was not recorded after cancellation")
	}
}

func TestTeamNotifyDoesNotExposePrivateDiagnostics(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.mode("fail")
	health := supervise.NewHealth(time.Now, nil)
	supervise.Run(t.Context(), []supervise.Loop{fixture.loop()}, supervise.Options{
		Health: health, Out: &fixture.out, Err: &fixture.out,
		Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
	})
	status := health.Snapshot().Loops[0]
	if status.LastError != teamDeliveryErrors.command.Error() || status.Kind != "team_notify" || status.Workstream != "" {
		t.Fatalf("unexpected loop health: %+v", status)
	}
	for _, private := range []string{testTeamChannel, testTeamMention} {
		if strings.Contains(fixture.out.String(), private) {
			t.Fatal("diagnostics contain private command output")
		}
	}
}

func TestTeamNotifyThreadDoesNotReachDiagnostics(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.cfg.TeamNotify.ReportVersion = 2
	fixture.add("acme/app", 1, false, github.ChecksNone)
	const thread = "example-private-thread"
	fixture.thread(thread)
	fixture.mode("v2")
	health := supervise.NewHealth(time.Now, nil)
	supervise.Run(t.Context(), []supervise.Loop{fixture.loop()}, supervise.Options{
		Health: health, Out: &fixture.out, Err: &fixture.out,
		Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
	})
	status := health.Snapshot()
	if status.Loops[0].LastError != "" || fixture.recordCalls != 1 || status.Loops[0].Summary != "told 1 PR(s)" {
		t.Fatalf("did not exercise successful delivery: %+v", status)
	}
	data, err := json.Marshal(status)
	if err != nil || bytes.Contains(data, []byte(thread)) || strings.Contains(fixture.out.String(), thread) {
		t.Fatal("thread exposed in health or output")
	}
}

func TestTeamNotifyCarryCapAndOverflow(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.add("acme/app", 2, false, github.ChecksNone)
	loop := fixture.loop()
	fixture.mode("oversized")
	fixture.round(loop, teamDeliveryErrors.report, "acme/app#1")
	fixture.mode("fail")
	for range maxTeamCarryRounds {
		fixture.round(loop, teamDeliveryErrors.command, "acme/app#1")
	}
	fixture.mode("ok")
	fixture.round(loop, nil, "acme/app#2")
	if len(fixture.requests[len(fixture.requests)-1].Carry) != 0 {
		t.Fatal("failed carry monopolized the next page")
	}
}

func (fixture *teamNotifyFixture) configureRoute() {
	fixture.cfg.TeamNotify.RouteCommand = []string{os.Args[0], "-test.run=^TestTeamRouteHelperProcess$"}
	fixture.cfg.TeamNotify.RouteSince = fixture.now.Add(-time.Hour)
	fixture.destinations = map[string]instance.Team{}
}

func (fixture *teamNotifyFixture) routeReport(mode string, entries ...string) {
	fixture.t.Helper()
	for name, content := range map[string]string{"route-mode": mode, "route-output": `{"routes":[` + strings.Join(entries, ",") + `]}`} {
		if err := os.WriteFile(filepath.Join(fixture.dir, name), []byte(content), 0600); err != nil {
			fixture.t.Fatal(err)
		}
	}
}

func checkTeamNotifyCommandEnv(fixture *teamNotifyFixture) {
	fixture.t.Helper()
	fixture.app.fileSecrets = map[string]string{
		"EXAMPLE_ADAPTER_TOKEN": "example-adapter-value",
		"GH_TOKEN":              "example-file-github-value",
		"METRONOME_DB":          "example-database-value",
	}
	for name := range fixture.app.fileSecrets {
		fixture.t.Setenv(name+"_FILE", "example-unused-path")
	}
	fixture.t.Setenv("METRONOME_SLACK_BOT_TOKEN", "example-slack-value")
	fixture.t.Setenv("METRONOME_SLACK_APP_TOKEN", "example-slack-app-value")
	fixture.t.Setenv("METRONOME_SLACK_APP_TOKEN_EXTRA", "example-keep-value")
	wrap := func(args []string) []string {
		return append([]string{"sh", "-ec", `
			test "$EXAMPLE_ADAPTER_TOKEN" = example-adapter-value
			test -z "${EXAMPLE_ADAPTER_TOKEN_FILE+x}${GH_TOKEN+x}${GH_TOKEN_FILE+x}"
			test -z "${METRONOME_DB+x}${METRONOME_DB_FILE+x}${METRONOME_SLACK_BOT_TOKEN+x}"
			test -z "${METRONOME_SLACK_APP_TOKEN+x}"
			test "$METRONOME_SLACK_APP_TOKEN_EXTRA" = example-keep-value
			exec "$@"
		`, "team-adapter"}, args...)
	}
	fixture.cfg.TeamNotify.RouteCommand = wrap(fixture.cfg.TeamNotify.RouteCommand)
	fixture.cfg.TeamNotify.Command = wrap(fixture.cfg.TeamNotify.Command)
}

func TestTeamNotifyRepoRouteCommandEnv(t *testing.T) {
	for _, mode := range []string{"ok", "v2"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.configureRoute()
			fixture.routeReport("ok")
			fixture.destinations["acme/app"] = fixture.cfg.Teams[0]
			if mode == "v2" {
				fixture.cfg.TeamNotify.ReportVersion = 2
			}
			fixture.mode(mode)
			checkTeamNotifyCommandEnv(fixture)
			fixture.add("acme/app", 1, false, github.ChecksNone)
			fixture.round(fixture.loop(), nil, "acme/app#1")
		})
	}
}

func (fixture *teamNotifyFixture) routeEntry(repo string, since time.Time) string {
	team := instance.Team{Name: "routed", Channel: testRouteChannel, Mention: testRouteMention}
	fixture.destinations[repo] = team
	entry := fmt.Sprintf(`{"repo":%q,"team":%q,"channel":%q,"mention":%q`, repo, team.Name, team.Channel, team.Mention)
	if !since.IsZero() {
		entry += fmt.Sprintf(`,"since":%q`, since.Format(time.RFC3339Nano))
	}
	return entry + `}`
}

func (fixture *teamNotifyFixture) checkRouteAttempt(want ...string) {
	fixture.t.Helper()
	path := filepath.Join(fixture.dir, "route-attempt")
	data, err := os.ReadFile(path)
	var attempt teamRouteAttempt
	if err != nil || json.Unmarshal(data, &attempt) != nil || !slices.Equal(attempt.Repos, want) ||
		attempt.FileMode != 0600 || attempt.DirectoryMode != 0700 || len(attempt.Credentials) != 0 {
		fixture.t.Fatalf("unexpected route attempt: %+v (%v), want repos %v", attempt, err, want)
	}
	if _, err := os.Stat(filepath.Dir(attempt.File)); !os.IsNotExist(err) {
		fixture.t.Fatalf("route input directory wasn't removed: %v", err)
	}
	if err := os.Remove(path); err != nil {
		fixture.t.Fatal(err)
	}
}

func TestTeamNotifyUnscopedRequestBodies(t *testing.T) {
	for _, mode := range []string{"file", "route"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.now = time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
			fixture.cfg.Teams[0].Since = fixture.now
			const repoBody = `{"since":"2026-12-03T08:00:00Z","limit":200}`
			const first = `{"routes":[{"repo":"acme/app","since":"2026-12-03T08:00:00Z"}],"carry":null,"limit":1}`
			const retry = `{"routes":[{"repo":"acme/app","since":"2026-12-03T08:00:00Z"}],"after":{"repo":"acme/app","number":1},"carry":["acme/app#1"],"limit":1}`
			want := []string{first, retry}
			if mode == "route" {
				fixture.configureRoute()
				fixture.cfg.TeamNotify.RouteSince = fixture.now
				fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
				want = []string{repoBody, first, repoBody, retry}
			}
			fixture.add("acme/app", 1, false, github.ChecksNone)
			fixture.add("acme/app", 2, false, github.ChecksNone)
			loop := fixture.loop()
			fixture.mode("fail")
			fixture.round(loop, teamDeliveryErrors.command, "acme/app#1")
			fixture.mode("ok")
			fixture.round(loop, nil, "acme/app#1")
			if !slices.Equal(fixture.queryBodies, want) {
				t.Fatalf("request bodies:\ngot  %q\nwant %q", fixture.queryBodies, want)
			}
		})
	}
}

func TestTeamNotifyWorkstreamScope(t *testing.T) {
	for _, mode := range []string{"file", "route"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.cfg.TeamNotify.Workstreams = []string{"default"}
			fixture.cfg.Teams[0].Repos = []string{"acme/app", "acme/other", "acme/excluded"}
			if _, err := fixture.engine.CreateWorkstream(t.Context(), "instance", "", "excluded", flow.PartialLimits{}); err != nil {
				t.Fatal(err)
			}
			if mode == "route" {
				fixture.configureRoute()
				fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
			}
			fixture.add("acme/app", 1, false, github.ChecksNone)
			fixture.addTo("excluded", "acme/excluded", 1, false, github.ChecksNone)
			fixture.addTo("excluded", "acme/excluded", 2, false, github.ChecksNone).State = github.PRMerged
			loop := fixture.loop()
			fixture.mode("fail")
			fixture.round(loop, teamDeliveryErrors.command, "acme/app#1")
			if mode == "route" {
				fixture.checkRouteAttempt("acme/app")
			}
			if fixture.recordCalls != 0 || fixture.endedCalls != 0 || len(fixture.source.reads) == 0 {
				t.Fatalf("unexpected first round: reads %v, records %d, ends %d", fixture.source.reads, fixture.recordCalls, fixture.endedCalls)
			}
			for _, key := range fixture.source.reads {
				if key != "acme/app#1" {
					t.Fatalf("read out-of-scope PR: %s", key)
				}
			}
			sliceID := fixture.registered("acme/excluded#1").SliceID
			if _, err := fixture.engine.PROpened(t.Context(), "instance", "", sliceID, "acme/app", 1, "new-head"); err != nil {
				t.Fatal(err)
			}
			if pr := fixture.registered("acme/app#1"); pr.Workstream != "excluded" {
				t.Fatalf("PR did not change workstreams: %+v", pr)
			}
			fixture.add("acme/other", 1, false, github.ChecksNone)
			if mode == "route" {
				fixture.routeReport("ok", fixture.routeEntry("acme/other", time.Time{}))
			}
			fixture.source.reads = nil
			fixture.mode("ok")
			fixture.round(loop, nil, "acme/other#1")
			carry := fixture.requests[1].Carry
			if mode == "route" {
				fixture.checkRouteAttempt("acme/other")
				if !slices.Equal(fixture.repoRequests[1].Carry, []string{"acme/app#1"}) || len(carry) != 0 {
					t.Fatalf("carry not filtered before candidates: repos %+v, candidates %v", fixture.repoRequests[1], carry)
				}
			} else if !slices.Equal(carry, []string{"acme/app#1"}) {
				t.Fatalf("missing file-mode carry: %v", carry)
			}
			for _, key := range fixture.source.reads {
				if key != "acme/other#1" {
					t.Fatalf("read out-of-scope PR: %s", key)
				}
			}
			if fixture.endedCalls != 0 || fixture.recordCalls != 1 {
				t.Fatalf("unexpected writes: %d ends, %d records", fixture.endedCalls, fixture.recordCalls)
			}
			for _, key := range []string{"acme/app#1", "acme/excluded#1", "acme/excluded#2"} {
				if pr := fixture.registered(key); !pr.EndedAt.IsZero() || !pr.NoticedAt.IsZero() {
					t.Fatalf("out-of-scope PR was changed: %+v", pr)
				}
			}
		})
	}
}

func TestTeamNotifyScopedRouteCursorWraps(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.configureRoute()
	fixture.cfg.Teams = nil
	fixture.cfg.TeamNotify.Workstreams = []string{"default"}
	fixture.flowConfig.Limits.Review = 206
	fixture.restart()
	if _, err := fixture.engine.CreateWorkstream(t.Context(), "instance", "", "excluded", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	fixture.addTo("excluded", "acme/z", 1, false, github.ChecksNone)
	fixture.routeReport("ok")
	loop := fixture.loop()
	assertEmptyRound := func() {
		t.Helper()
		health := supervise.NewHealth(time.Now, nil)
		supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{
			Health: health, Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
		})
		if status := health.Snapshot().Loops[0]; status.Summary != "no PRs to tell" || len(fixture.requests) != 0 || len(fixture.source.reads) != 0 {
			t.Fatalf("unexpected empty round: %+v", status)
		}
		if _, err := os.Stat(filepath.Join(fixture.dir, "route-attempt")); !os.IsNotExist(err) {
			t.Fatalf("route command attempt was not absent: %v", err)
		}
	}
	assertEmptyRound()
	var firstPage []string
	for index := range 201 {
		repo := fmt.Sprintf("acme/r%03d", index)
		fixture.add(repo, 1, false, github.ChecksNone)
		if index < 200 {
			firstPage = append(firstPage, repo)
		}
	}
	fixture.round(loop, nil)
	fixture.checkRouteAttempt(firstPage...)
	sliceID := fixture.registered("acme/z#1").SliceID
	if _, err := fixture.engine.PROpened(t.Context(), "instance", "", sliceID, "acme/r200", 1, "new-head"); err != nil {
		t.Fatal(err)
	}
	assertEmptyRound()
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
	fixture.round(loop, nil, "acme/app#1")
	fixture.checkRouteAttempt(append([]string{"acme/app"}, firstPage...)[:200]...)
	if fixture.repoRequests[2].After != "acme/r199" || fixture.repoRequests[3].After != "" {
		t.Fatalf("repo cursor did not wrap: %+v", fixture.repoRequests)
	}
}

func TestTeamNotifyRoutePrecedence(t *testing.T) {
	for _, test := range []struct {
		name       string
		file       bool
		command    bool
		sinceDelta time.Duration
		want       bool
	}{
		{"overrides file with later route cutoff", true, true, 15 * time.Minute, true},
		{"route only", false, true, 0, true},
		{"early report cutoff limited by route since", false, true, -time.Hour, true},
		{"late report cutoff excludes PR despite file", true, true, 45 * time.Minute, false},
		{"omitted repo keeps file cutoff", true, false, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.configureRoute()
			if !test.file {
				fixture.cfg.Teams = nil
			}
			now := fixture.now
			fixture.now = now.Add(-30 * time.Minute)
			fixture.add("acme/app", 1, false, github.ChecksNone)
			fixture.now = now
			effective := now
			if test.command {
				effective = fixture.cfg.TeamNotify.RouteSince
				var reportSince time.Time
				if test.sinceDelta != 0 {
					reportSince = effective.Add(test.sinceDelta)
				}
				fixture.routeReport("ok", fixture.routeEntry("acme/app", reportSince))
				if reportSince.After(effective) {
					effective = reportSince
				}
			} else {
				fixture.routeReport("ok")
			}
			if test.want {
				fixture.round(fixture.loop(), nil, "acme/app#1")
				events, err := fixture.storage.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				last := events[len(events)-1]
				if last.Type != flow.EvPRNoticesRecorded || !strings.Contains(string(last.Data), `"team":"routed"`) {
					t.Fatalf("winning team not recorded: %+v", last)
				}
			} else {
				fixture.round(fixture.loop(), nil)
			}
			fixture.checkRouteAttempt("acme/app")
			if !fixture.repoRequests[0].Since.Equal(fixture.cfg.TeamNotify.RouteSince) || len(fixture.requests[0].Routes) != 1 ||
				!fixture.requests[0].Routes[0].Since.Equal(effective) || fixture.registered("acme/app#1").NoticedAt.IsZero() == test.want {
				t.Fatalf("unexpected cutoffs or record: %+v %+v", fixture.repoRequests, fixture.requests)
			}
		})
	}
}

func TestTeamNotifyRoutePages(t *testing.T) {
	for _, fileFallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("file fallback %t", fileFallback), func(t *testing.T) {
			fixture := newTeamNotifyFixture(t, 1)
			fixture.configureRoute()
			fixture.flowConfig.Limits.Review = 206
			fixture.restart()
			now := fixture.now
			fixture.now = now.Add(-30 * time.Minute)
			var firstPage []string
			for index := range 205 {
				repo := fmt.Sprintf("acme/r%03d", index)
				fixture.add(repo, 1, false, github.ChecksNone)
				if index < 200 {
					firstPage = append(firstPage, repo)
				}
			}
			fixture.add("acme/r200", 2, false, github.ChecksNone)
			fixture.now = now
			if fileFallback {
				fixture.cfg.Teams[0].Repos = firstPage[:100]
			}
			fixture.routeReport("ok")
			loop := fixture.loop()
			fixture.round(loop, nil)
			fixture.checkRouteAttempt(firstPage...)
			if (!fileFallback && len(fixture.requests) != 0) || (fileFallback && len(fixture.requests) != 1) || len(fixture.source.reads) != 0 {
				t.Fatalf("first page should not read PRs: %+v", fixture.requests)
			}
			fixture.routeReport("ok", fixture.routeEntry("acme/r200", time.Time{}))
			for number := 1; number <= 2; number++ {
				var wantErr error
				if number == 2 {
					fixture.mode("fail")
					wantErr = teamDeliveryErrors.command
				}
				fixture.round(loop, wantErr, fmt.Sprintf("acme/r200#%d", number))
				fixture.checkRouteAttempt("acme/r200", "acme/r201", "acme/r202", "acme/r203", "acme/r204")
				request := fixture.requests[len(fixture.requests)-1]
				wantCursor := flow.PRCursor{Repo: "acme/r199", Number: math.MaxInt}
				if number == 2 {
					wantCursor = flow.PRCursor{Repo: "acme/r200", Number: 1}
				}
				if fixture.repoRequests[number].After != "acme/r199" || request.After == nil || *request.After != wantCursor || len(request.Routes) != 1 {
					t.Fatalf("incorrect paging: %+v %+v", fixture.repoRequests, request)
				}
			}
			fixture.mode("ok")
			fixture.round(loop, nil, "acme/r200#2")
			fixture.checkRouteAttempt(append(firstPage, "acme/r200")...)
			request := fixture.requests[len(fixture.requests)-1]
			if fixture.repoRequests[3].After != "" || request.After != nil || !slices.Equal(request.Carry, []string{"acme/r200#2"}) {
				t.Fatalf("did not wrap and carry from outside the page: %+v %+v", fixture.repoRequests, request)
			}
		})
	}
}

func TestTeamNotifyRouteFailsClosedAndKeepsCarry(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 1)
	fixture.configureRoute()
	fixture.add("acme/app", 1, false, github.ChecksNone)
	fixture.add("acme/app", 2, false, github.ChecksNone)
	entry := fixture.routeEntry("acme/app", time.Time{})
	fixture.routeReport("ok", entry)
	loop := fixture.loop()
	fixture.mode("fail")
	fixture.round(loop, teamDeliveryErrors.command, "acme/app#1")
	fixture.checkRouteAttempt("acme/app")
	initialEvents, err := fixture.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode    string
		entries []string
		want    error
	}{
		{"fail", nil, teamRouteErrors.command}, {"oversized", nil, teamRouteErrors.report},
		{"ok", []string{strings.Replace(entry, "acme/app", "acme/unasked", 1)}, teamRouteErrors.report},
		{"ok", []string{entry, entry}, teamRouteErrors.report},
	} {
		fixture.routeReport(test.mode, test.entries...)
		fixture.round(loop, test.want)
		fixture.checkRouteAttempt("acme/app")
	}
	fixture.routeReport("fail")
	health := supervise.NewHealth(time.Now, nil)
	supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{
		Health: health, Out: &fixture.out, Err: &fixture.out,
		Wait: func(context.Context, time.Duration) error { return errors.New("test complete") },
	})
	if status := health.Snapshot().Loops[0]; status.LastError != teamRouteErrors.command.Error() || hasPrivateTeamDetails(fixture.out.String()) {
		t.Fatalf("unexpected diagnostics: %+v", status)
	}
	if events, err := fixture.storage.Load(t.Context()); err != nil || len(events) != len(initialEvents) ||
		len(fixture.requests) != 1 || fixture.recordCalls != 0 || len(fixture.source.reads) != 1 {
		t.Fatalf("lookup failure had side effects: %d events, %d candidates, %d records, %v reads (%v)", len(events), len(fixture.requests), fixture.recordCalls, fixture.source.reads, err)
	}
	fixture.routeReport("ok", entry)
	for range maxTeamCarryRounds {
		fixture.round(loop, teamDeliveryErrors.command, "acme/app#1")
		request := fixture.requests[len(fixture.requests)-1]
		if !slices.Equal(request.Carry, []string{"acme/app#1"}) || request.After == nil || *request.After != (flow.PRCursor{Repo: "acme/app", Number: 1}) {
			t.Fatalf("carry or cursor moved: %+v", request)
		}
	}
	fixture.mode("ok")
	fixture.round(loop, nil, "acme/app#2")
	if len(fixture.requests[len(fixture.requests)-1].Carry) != 0 {
		t.Fatal("failed carry monopolized the next page")
	}
}
