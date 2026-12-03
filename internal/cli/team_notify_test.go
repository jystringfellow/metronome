package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	testTeamChannel = "#example-private-channel"
	testTeamMention = "@example-private-mention"
)

type teamNotifyAttempt struct {
	teamNoticeBatch
	File          string
	FileMode      os.FileMode
	DirectoryMode os.FileMode
	Credentials   []string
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
	t           *testing.T
	dir         string
	now         time.Time
	storage     *store.SQLite
	engine      *flow.Engine
	app         *app
	cfg         instance.Config
	source      *teamPRReads
	requests    []api.TeamNotifyCandidatesRequest
	failRecord  bool
	onRecord    func(*http.Request)
	loopContext context.Context
	out         bytes.Buffer
}

func newTeamNotifyFixture(t *testing.T, batch int) *teamNotifyFixture {
	t.Helper()
	fixture := &teamNotifyFixture{t: t, dir: t.TempDir(), now: time.Now().UTC()}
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
	engine, err := flow.NewEngine(fixture.t.Context(), flow.DefaultConfig(), fixture.storage, func() time.Time { return fixture.now })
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
			if err != nil || strings.Contains(string(data), testTeamChannel) || strings.Contains(string(data), testTeamMention) {
				fixture.t.Fatalf("private or unreadable request: %s (%v)", data, err)
			}
			switch req.URL.Path {
			case teamNotifyPath + "/candidates":
				var candidates api.TeamNotifyCandidatesRequest
				if err := json.Unmarshal(data, &candidates); err != nil {
					fixture.t.Fatal(err)
				}
				fixture.requests = append(fixture.requests, candidates)
			case teamNotifyPath + "/record":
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
	fixture.t.Helper()
	key := github.FormatPRRef(repo, number)
	pr := &github.PullRequest{Snapshot: github.Snapshot{State: github.PROpen, Draft: draft, HeadChecks: checks, Number: number}, URL: "https://example.com/pull/" + key}
	fixture.source.prs[key] = pr
	if _, err := fixture.engine.AdoptPR(fixture.t.Context(), "instance", "", flow.Adoption{
		Repo: repo, Number: number, HeadRepo: repo, Branch: fmt.Sprintf("example-%d", number), HeadSHA: "head", Author: "pat", Title: "Example PR",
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
		if notice.ID != flow.TeamNoticeID(notice.PR) || notice.Team != "example" || notice.Channel != testTeamChannel || notice.Mention != testTeamMention ||
			!notice.ObservedAt.Equal(fixture.now) || notice.URL != fixture.source.prs[notice.PR].URL || notice.Number < 1 ||
			notice.Repo != "acme/app" || notice.Workstream != "default" || notice.ItemID == "" || notice.Ref == "" || notice.ItemTitle != "Example PR" || notice.SliceID == "" || notice.SliceTitle != "Example PR" {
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
		if strings.Contains(string(event.Data), testTeamChannel) || strings.Contains(string(event.Data), testTeamMention) {
			fixture.t.Fatalf("private event: %s", event.Data)
		}
	}
	if strings.Contains(fixture.out.String(), testTeamChannel) || strings.Contains(fixture.out.String(), testTeamMention) {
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
