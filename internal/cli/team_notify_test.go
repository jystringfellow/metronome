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

const (
	testTeamChannel  = "#example-private-channel"
	testTeamMention  = "@example-private-mention"
	testRouteChannel = "#routed-private-channel"
	testRouteMention = "@routed-private-mention"
)

type teamNotifyAttempt struct {
	teamNoticeBatch
	File          string
	FileMode      os.FileMode
	DirectoryMode os.FileMode
	Credentials   []string
}

type teamRouteAttempt struct {
	Repos         []string `json:"repos"`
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
	fmt.Fprintln(os.Stderr, testTeamChannel, testTeamMention)
	ids := make([]string, 0, len(attempt.Notices))
	for _, notice := range attempt.Notices {
		ids = append(ids, notice.ID)
	}
	switch string(mode) {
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
	queryBodies  []string
	destinations map[string]instance.Team
	recordCalls  int
	endedCalls   int
	failRecord   bool
	onRecord     func(*http.Request)
	loopContext  context.Context
	out          bytes.Buffer
}

func newTeamNotifyFixture(t *testing.T, batch int) *teamNotifyFixture {
	t.Helper()
	fixture := &teamNotifyFixture{t: t, dir: t.TempDir(), now: time.Now().UTC(), flowConfig: flow.DefaultConfig()}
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
	service.Ready(engine, fixture.storage)
	httpClient := api.LocalHTTP(service)
	local := httpClient.Transport
	httpClient.Transport = teamNotifyTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, teamNotifyPath+"/") {
			body, err := req.GetBody()
			if err != nil {
				fixture.t.Fatal(err)
			}
			data, err := io.ReadAll(body)
			body.Close()
			if err != nil || hasPrivateTeamDetails(string(data)) {
				fixture.t.Fatalf("private or unreadable request: %s (%v)", data, err)
			}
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

func (fixture *teamNotifyFixture) add(repo string, number int, draft bool, checks github.Checks) *github.PullRequest {
	return fixture.addTo("default", repo, number, draft, checks)
}

func (fixture *teamNotifyFixture) addTo(workstream, repo string, number int, draft bool, checks github.Checks) *github.PullRequest {
	fixture.t.Helper()
	key := github.FormatPRRef(repo, number)
	pr := &github.PullRequest{Snapshot: github.Snapshot{State: github.PROpen, Draft: draft, HeadChecks: checks, Number: number}, URL: "https://example.com/pull/" + key}
	fixture.source.prs[key] = pr
	if _, err := fixture.engine.AdoptPR(fixture.t.Context(), "instance", "", flow.Adoption{
		Workstream: workstream, Repo: repo, Number: number, HeadRepo: repo, Branch: fmt.Sprintf("example-%d", number), HeadSHA: "head", Author: "pat", Title: "Example PR",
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
		if notice.ID != flow.TeamNoticeID(notice.PR) || notice.Team != team.Name || notice.Channel != team.Channel || notice.Mention != team.Mention ||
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
