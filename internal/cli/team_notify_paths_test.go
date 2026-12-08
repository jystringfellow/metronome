package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const (
	testRoutePath   = "src/example/private-name.go"
	testRouteStdout = "example-private-route-stdout"
)

func hasPrivatePathRouteData(text string) bool {
	return strings.Contains(text, testRoutePath) || strings.Contains(text, testRouteStdout) || hasPrivateTeamDetails(text)
}

type pathFixture struct {
	*teamNotifyFixture
	files     []string
	onRead    func(string) error
	truncated bool
}

func newPathFixture(t *testing.T, batch int) *pathFixture {
	fixture := &pathFixture{teamNotifyFixture: newTeamNotifyFixture(t, batch)}
	fixture.configureRoute()
	fixture.cfg.TeamNotify.RoutePaths = true
	fixture.app.changedFiles = fixture
	return fixture
}

func TestTeamNoticeStatePathObserveFailure(t *testing.T) {
	fixture := newPathFixture(t, 5)
	fixture.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`)
	const previous = "previous-state"
	if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte(previous), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.add("acme/app", 1, github.ChecksNone)
	fixture.round(fixture.loop(), nil, "acme/app#1|example|ready")
	fixture.add("acme/app", 2, github.ChecksNone)
	if err := os.WriteFile(filepath.Join(fixture.dir, "state-output"), []byte("uncommitted-state"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.failEndPath = teamNotifyPath + "/observe"
	before := fixture.recordCalls
	fixture.round(fixture.loop(), errTeamNotifyEnded)
	if fixture.recordCalls != before || fixture.engine.TeamNoticeState() != previous || !fixture.registered("acme/app#2").NoticedAt.IsZero() {
		t.Fatal("failed observation committed state or receipt")
	}
	fixture.restart()
	if fixture.engine.TeamNoticeState() != previous || !fixture.registered("acme/app#2").NoticedAt.IsZero() {
		t.Fatal("failed observation changed replayed state or receipt")
	}
}

func TestTeamNotifyPathsMetadata(t *testing.T) {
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
		fixture := newPathFixture(t, 5)
		const key = "acme/app#1"
		pr := fixture.add("acme/app", 1, github.ChecksSuccess)
		pr.Title, pr.Author = "Initial", "initial"
		if _, err := fixture.engine.SetOwner(t.Context(), "pat", "", fixture.registered(key).ItemID, "team"); err != nil {
			t.Fatal(err)
		}
		fixture.report("", pathEntry(key, pathTeam("first"), pathTeam("second")))
		fixture.onRead = func(string) error {
			parsed, err := github.ParsePR("acme/app", []byte(`{"title":"Confirmed"`+test.field+`}`))
			if err != nil {
				return err
			}
			confirmed := *pr
			confirmed.Title, confirmed.Author, confirmed.AuthorIsBot = parsed.Title, parsed.Author, parsed.AuthorIsBot
			fixture.source.prs[key] = &confirmed
			return nil
		}
		lookup := fixture.round(fixture.loop(), nil, key+"|first|ready", key+"|second|ready")
		if len(lookup.PRs) != 1 || lookup.PRs[0].BaseRef != "main" || lookup.PRs[0].Workstream != "default" || lookup.PRs[0].Item != fixture.registered(key).ItemID || lookup.PRs[0].Ref == "" || lookup.PRs[0].Owner != "team" || lookup.PRs[0].SourceOwner != "pat" {
			t.Fatalf("route metadata: %+v", lookup.PRs)
		}
		assertTeamMetadataKeys(t, fixture.dir)
		data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
		var attempt teamNotifyAttempt
		if err != nil || json.Unmarshal(data, &attempt) != nil {
			t.Fatalf("attempt: %v", err)
		}
		for _, notice := range attempt.Notices {
			if notice.Title != "Confirmed" || notice.Author != test.author || notice.AuthorIsBot != test.bot || notice.ItemOwner != "team" || notice.SourceOwner != "pat" || notice.HeadSHA != testTeamHead {
				t.Fatalf("unexpected metadata: %+v", notice)
			}
		}
		if len(attempt.Notices) != 2 || len(fixture.source.reads) != 2 || fixture.boardReads != 0 {
			t.Fatalf("notices=%d reads=%v board=%d", len(attempt.Notices), fixture.source.reads, fixture.boardReads)
		}
	}
}

func TestTeamNotifyPathsDefaultedOwnerInput(t *testing.T) {
	fixture := newPathFixture(t, 5)
	const key = "acme/app#1"
	if _, err := fixture.engine.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "EX-1", Title: "Example", Owner: "pat", OwnerDefaulted: true, PRs: []string{key}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.engine.AdoptPR(t.Context(), "instance", "", flow.Adoption{ItemID: "I1", Repo: "acme/app", HeadRepo: "acme/app", Number: 1, Branch: "example-1", HeadSHA: testTeamHead}); err != nil {
		t.Fatal(err)
	}
	fixture.source.prs[key] = &github.PullRequest{Snapshot: github.Snapshot{State: github.PROpen, Repo: "acme/app", Number: 1, HeadSHA: testTeamHead, BaseSHA: testTeamNextHead, ChangedFiles: new(1)}, BaseRef: "main"}
	fixture.report("", pathEntry(key, pathTeam("example")))
	lookup := fixture.round(fixture.loop(), nil, key+"|example|ready")
	if len(lookup.PRs) != 1 {
		t.Fatalf("router input: %+v", lookup)
	}
	var raw struct {
		PRs []map[string]json.RawMessage `json:"prs"`
	}
	if err := json.Unmarshal(lookup.Payload, &raw); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"base_ref": "main", "workstream": "default", "item": fixture.registered(key).ItemID, "ref": "EX-1", "owner": "pat", "source_owner": ""}
	for name, value := range want {
		encoded, _ := json.Marshal(value)
		if string(raw.PRs[0][name]) != string(encoded) {
			t.Fatalf("%s = %s, want %s", name, raw.PRs[0][name], encoded)
		}
	}
}

func TestTeamNotifyPathsUnlinkedInput(t *testing.T) {
	fixture := newPathFixture(t, 5)
	const key = "acme/app#1"
	fixture.add("acme/app", 1, github.ChecksNone)
	// Historical registry entries can have no linked item. Exercise the router wire contract
	// independently of the candidate projection covered by the engine tests.
	transport := fixture.app.client.HTTP.Transport
	fixture.app.client.HTTP.Transport = teamNotifyTransport(func(req *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(req)
		if err != nil || req.URL.Path != teamNotifyPath+"/candidates" {
			return response, err
		}
		defer response.Body.Close()
		var page flow.TeamCandidates
		if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		for index := range page.Candidates {
			candidate := &page.Candidates[index]
			candidate.ItemID, candidate.Ref, candidate.ItemOwner, candidate.SourceOwner = "", "", "", ""
		}
		data, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		response.Body = io.NopCloser(strings.NewReader(string(data)))
		response.ContentLength = int64(len(data))
		return response, nil
	})
	fixture.report("", pathEntry(key, pathTeam("example")))
	lookup := fixture.round(fixture.loop(), nil, key+"|example|ready")
	var raw struct {
		PRs []map[string]json.RawMessage `json:"prs"`
	}
	if err := json.Unmarshal(lookup.Payload, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.PRs) != 1 {
		t.Fatalf("router input: %+v", raw)
	}
	for _, name := range []string{"item", "ref", "owner", "source_owner"} {
		if string(raw.PRs[0][name]) != `""` {
			t.Fatalf("%s missing or nonempty: %s", name, raw.PRs[0][name])
		}
	}
	for name, want := range map[string]string{"base_ref": `"main"`, "workstream": `"default"`} {
		if string(raw.PRs[0][name]) != want {
			t.Fatalf("%s = %s", name, raw.PRs[0][name])
		}
	}
}

func TestTeamNotifyPathsCommandEnv(t *testing.T) {
	for _, mode := range []string{"ok", "v2"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newPathFixture(t, 1)
			fixture.report("", pathEntry("acme/app#1", pathTeam("example")))
			if mode == "v2" {
				fixture.cfg.TeamNotify.ReportVersion = 2
			}
			fixture.mode(mode)
			checkTeamNotifyCommandEnv(fixture.teamNotifyFixture)
			fixture.add("acme/app", 1, github.ChecksNone)
			attempt := fixture.round(fixture.loop(), nil, "acme/app#1|example|ready")
			if len(attempt.PRs) != 1 || attempt.PRs[0].PR != "acme/app#1" {
				t.Fatal("path router did not receive the PR")
			}
		})
	}
}

func TestTeamNotifyPathsUnroutableHealth(t *testing.T) {
	fixture := newPathFixture(t, 5)
	first := fixture.add("acme/app", 1, github.ChecksNone)
	second := fixture.add("acme/app", 2, github.ChecksNone)
	fixture.cfg.TeamNotify.RouteSince = fixture.now.Add(time.Minute)
	reason1, reason2 := strings.Repeat("x", 256), strings.Repeat("y", 256)
	entry := func(number int, reason string) string {
		return fmt.Sprintf(`{"pr":"acme/app#%d","unroutable":{"reason":%q}}`, number, reason)
	}
	fixture.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`, entry(1, reason1), entry(2, reason2))
	loop := fixture.loop()
	health := supervise.NewHealth(nil, nil)
	round := func() supervise.LoopStatus {
		supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
		return health.Snapshot().Loops[0]
	}
	status := round()
	if status.State != "healthy" || status.Summary != "no PRs to tell; 2 unroutable" || status.Unroutable == nil || status.Unroutable.Count != 2 || status.Unroutable.PRs[0].Reason != reason1 || status.Unroutable.PRs[1].Reason != reason2 || fixture.recordCalls != 0 {
		t.Fatalf("health: %+v", status)
	}
	oldHead := first.HeadSHA
	first.HeadSHA = strings.Repeat("c", 40)
	fixture.report("", entry(1, " invalid "))
	status = round()
	if status.State != "failing" || status.Unroutable == nil || status.Unroutable.PRs[0].Head != oldHead || status.Unroutable.PRs[0].Reason != reason1 || len(fixture.markers()) != 2 {
		t.Fatalf("failed reroute: %+v", status)
	}
	fixture.report("")
	second.State = github.PRClosed
	second.ClosedAt = fixture.now
	status = round()
	if status.State != "healthy" || status.Unroutable != nil {
		t.Fatalf("clearing: %+v", status)
	}
}

func TestTeamNotifyPathsUnroutableStateRefusal(t *testing.T) {
	fixture := newPathFixture(t, 5)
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
	writeState(previous)
	fixture.add("acme/app", 1, github.ChecksNone)
	fixture.report("", pathEntry("acme/app#1", pathTeam("example")))
	fixture.round(fixture.loop(), nil, "acme/app#1|example|ready")

	fixture.add("acme/app", 2, github.ChecksNone)
	fixture.add("acme/app", 3, github.ChecksNone)
	fixture.report("", `{"pr":"acme/app#2","unroutable":{"reason":"No owner"}}`, pathEntry("acme/app#3", pathTeam("example")))
	writeState("\x00")
	before := fixture.engine.LastSeq()
	loop, health := fixture.loop(), supervise.NewHealth(nil, nil)
	round := func() supervise.LoopStatus {
		t.Helper()
		supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
		return health.Snapshot().Loops[0]
	}
	status := round()
	if status.State != "failing" || status.LastError != errTeamNoticeState.Error() || status.Unroutable == nil || status.Unroutable.Count != 1 || len(status.Unroutable.PRs) != 1 || status.Unroutable.PRs[0].PR != "acme/app#2" || status.Unroutable.PRs[0].Reason != "No owner" {
		t.Fatalf("state refusal health: %+v", status)
	}
	if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#3").NoticedAt.IsZero() {
		t.Fatal("state refusal lost previous state or valid delivery")
	}
	calls := fixture.recordCalls
	if status := round(); status.State != "healthy" || status.Summary != "no PRs to tell; 1 unroutable" || fixture.recordCalls != calls {
		t.Fatalf("receipt was reissued after state refusal: %+v", status)
	}
	events, err := fixture.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	recorded := 0
	for _, event := range events {
		if event.Seq <= before {
			continue
		}
		if event.Type == flow.EvTeamNoticeStateUpdated {
			t.Fatal("refused state was committed")
		}
		if event.Type == flow.EvPRStageNoticesRecorded {
			var payload struct {
				Notices []flow.TeamStageNotice `json:"notices"`
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil || len(payload.Notices) != 1 || payload.Notices[0].PR != "acme/app#3" || payload.Notices[0].Thread != "example-thread" {
				t.Fatalf("valid receipt or thread lost: %s (%v)", event.Data, err)
			}
			recorded++
		}
	}
	if recorded != 1 {
		t.Fatalf("receipt events = %d, want 1", recorded)
	}
	fixture.restart()
	if fixture.engine.TeamNoticeState() != previous || fixture.registered("acme/app#3").NoticedAt.IsZero() {
		t.Fatal("replay lost previous state or valid delivery")
	}
}

func TestTeamNotifyPathsUnroutableOverflow(t *testing.T) {
	fixture := newPathFixture(t, 30)
	if _, err := fixture.engine.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Review: new(30)}); err != nil {
		t.Fatal(err)
	}
	var entries []string
	for number := 1; number <= 25; number++ {
		fixture.add("acme/app", number, github.ChecksNone)
		entries = append(entries, fmt.Sprintf(`{"pr":"acme/app#%d","unroutable":{"reason":"No owner %d"}}`, number, number))
	}
	fixture.report("", entries...)
	loop := fixture.loop()
	health := supervise.NewHealth(nil, nil)
	supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
	status := health.Snapshot().Loops[0]
	if status.State != "healthy" || status.Unroutable == nil || status.Unroutable.Count != 25 || len(status.Unroutable.PRs) != 20 || status.Unroutable.Exhausted {
		t.Fatalf("preview: %+v", status)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			fixture.restart()
		}
		fixture.out.Reset()
		if err := fixture.app.board(t.Context(), []string{"--all-unroutable"}); err != nil {
			t.Fatal(err)
		}
		if strings.Count(fixture.out.String(), "  unroutable: ") != 25 || !strings.Contains(fixture.out.String(), "No owner 25") {
			t.Fatalf("board: %s", fixture.out.String())
		}
	}
}

func TestTeamNotifyPathsUnroutablePreviewRefill(t *testing.T) {
	fixture := newPathFixture(t, 30)
	if _, err := fixture.engine.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Review: new(40)}); err != nil {
		t.Fatal(err)
	}
	var entries []string
	for number := 1; number <= 25; number++ {
		fixture.add("acme/app", number, github.ChecksNone)
		entries = append(entries, fmt.Sprintf(`{"pr":"acme/app#%d","unroutable":{"reason":"No owner"}}`, number))
	}
	fixture.report("", entries...)
	loop, health := fixture.loop(), supervise.NewHealth(nil, nil)
	round := func(count int, first string) {
		t.Helper()
		supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
		status := health.Snapshot().Loops[0]
		if status.State != "healthy" || status.Unroutable == nil || status.Unroutable.Count != count || len(status.Unroutable.PRs) != 20 || status.Unroutable.Exhausted || status.Unroutable.PRs[0].PR != first {
			t.Fatalf("preview: %+v", status)
		}
	}
	round(25, "acme/app#1")
	fixture.add("acme/app", 26, github.ChecksNone)
	fixture.report("", `{"pr":"acme/app#26","unroutable":{"reason":"New owner gap"}}`)
	round(26, "acme/app#1")
	// Clear rows at the start of a full preview, leaving overflow to refill it.
	for number := 1; number <= 5; number++ {
		pr := fixture.source.prs[fmt.Sprintf("acme/app#%d", number)]
		pr.State, pr.ClosedAt = github.PRClosed, fixture.now
	}
	fixture.report("")
	round(21, "acme/app#6")
	page := health.Snapshot().Loops[0].Unroutable
	if page.Next == nil || page.Next.Number != 25 {
		t.Fatalf("refill cursor: %+v", page)
	}
}

func TestTeamNotifyPathsUnroutableMixedFailure(t *testing.T) {
	for _, failure := range []string{"delivery", "receipt"} {
		t.Run(failure, func(t *testing.T) {
			fixture := newPathFixture(t, 5)
			fixture.add("acme/app", 1, github.ChecksNone)
			fixture.add("acme/app", 2, github.ChecksNone)
			fixture.report("", `{"pr":"acme/app#1","unroutable":{"reason":"No owner"}}`, pathEntry("acme/app#2", pathTeam("example")))
			if failure == "delivery" {
				fixture.mode("fail")
			} else {
				fixture.failRecord = true
			}
			loop, health := fixture.loop(), supervise.NewHealth(nil, nil)
			round := func(state string) {
				t.Helper()
				supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
				status := health.Snapshot().Loops[0]
				if status.State != state || status.Unroutable == nil || status.Unroutable.Count != 1 || status.Unroutable.PRs[0].PR != "acme/app#1" || status.Unroutable.PRs[0].Head != testTeamHead {
					t.Fatalf("health after %s: %+v", failure, status)
				}
			}
			round("failing")
			if len(fixture.markers()) != 2 {
				t.Fatal("markers not committed before delivery")
			}
			if failure == "receipt" {
				reads, files, queries := len(fixture.source.reads), len(fixture.files), len(fixture.repoRequests)
				for range 2 {
					fixture.failRecord = true
					round("failing")
				}
				round("healthy")
				if len(fixture.source.reads) != reads || len(fixture.files) != files || len(fixture.repoRequests) != queries {
					t.Fatal("pending receipts reissued routing")
				}
			} else {
				fixture.mode("ok")
				fixture.report("")
				round("healthy")
			}
		})
	}
}

func TestTeamNotifyPathsUnroutableFailedReroute(t *testing.T) {
	for _, failure := range []string{"command", "invalid"} {
		for _, end := range []github.PRState{github.PRClosed, github.PRMerged} {
			t.Run(failure+"/"+string(end), func(t *testing.T) {
				fixture := newPathFixture(t, 5)
				pr := fixture.add("acme/app", 1, github.ChecksNone)
				fixture.report("", `{"pr":"acme/app#1","unroutable":{"reason":"No owner"}}`)
				loop, health := fixture.loop(), supervise.NewHealth(nil, nil)
				round := func() supervise.LoopStatus {
					supervise.Run(t.Context(), []supervise.Loop{loop}, supervise.Options{Health: health, Out: &fixture.out, Err: &fixture.out, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
					return health.Snapshot().Loops[0]
				}
				if status := round(); status.State != "healthy" {
					t.Fatalf("initial: %+v", status)
				}
				seq := fixture.engine.LastSeq()
				pr.HeadSHA = strings.Repeat("c", 40)
				if failure == "command" {
					fixture.routeReport("fail")
				} else {
					fixture.report("", `{"pr":"acme/app#1","unroutable":{"reason":" padded "}}`)
				}
				status := round()
				if status.State != "failing" || status.Unroutable == nil || status.Unroutable.PRs[0].Head != testTeamHead || status.Unroutable.PRs[0].Base != testTeamNextHead || fixture.engine.LastSeq() != seq {
					t.Fatalf("failed reroute: %+v", status)
				}
				pr.State = end
				pr.ClosedAt, pr.MergedAt = fixture.now, fixture.now
				fixture.report("", `{"pr":"acme/app#1","unroutable":{"reason":"No owner"}}`)
				if status := round(); status.State != "healthy" || status.Unroutable != nil {
					t.Fatalf("end: %+v", status)
				}
				for _, text := range []string{fixture.out.String(), status.LastError} {
					if hasPrivatePathRouteData(text) {
						t.Fatal("route details leaked")
					}
				}
			})
		}
	}
}

func (fixture *pathFixture) PRChangedFiles(_ context.Context, repo string, number, changed int) ([]string, bool, error) {
	key := github.FormatPRRef(repo, number)
	fixture.files = append(fixture.files, key)
	if fixture.onRead != nil {
		if err := fixture.onRead(key); err != nil {
			return nil, false, err
		}
	}
	if changed == 0 {
		return nil, false, nil
	}
	return []string{testRoutePath}, fixture.truncated, nil
}

func (fixture *pathFixture) add(repo string, number int, checks github.Checks) *github.PullRequest {
	pr := fixture.teamNotifyFixture.add(repo, number, false, checks)
	pr.BaseRef = "main"
	pr.BaseSHA, pr.ChangedFiles = testTeamNextHead, new(1)
	return pr
}

func (fixture *pathFixture) restart() {
	fixture.teamNotifyFixture.restart()
	fixture.app.changedFiles = fixture
}

func (fixture *pathFixture) report(repos string, entries ...string) {
	fixture.t.Helper()
	fixture.routeReport("ok")
	body := `{"routes":[` + repos + `],"pr_routes":[` + strings.Join(entries, ",") + `]}`
	if err := os.WriteFile(filepath.Join(fixture.dir, "route-output"), []byte(body), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

func pathEntry(pr string, teams ...string) string {
	return fmt.Sprintf(`{"pr":%q,"teams":[%s]}`, pr, strings.Join(teams, ","))
}

func pathTeam(name string, since ...time.Time) string {
	entry := fmt.Sprintf(`{"team":%q,"channel":%q,"mention":%q`, name, testRouteChannel, testRouteMention)
	if len(since) > 0 {
		entry += fmt.Sprintf(`,"since":%q`, since[0].Format(time.RFC3339Nano))
	}
	return entry + "}"
}

func (fixture *pathFixture) round(loop supervise.Loop, wantErr error, want ...string) teamRouteAttempt {
	fixture.t.Helper()
	for _, name := range []string{"attempt", "route-attempt"} {
		if err := os.Remove(filepath.Join(fixture.dir, name)); err != nil && !os.IsNotExist(err) {
			fixture.t.Fatal(err)
		}
	}
	if err := loop.Round(fixture.loopContext); err != nil && hasPrivatePathRouteData(err.Error()) {
		fixture.t.Fatal("round error leaked private route data")
	} else if (err == nil) != (wantErr == nil) || err != nil && err.Error() != wantErr.Error() {
		fixture.t.Fatalf("round: got %v, want %v", err, wantErr)
	}
	var got []string
	var delivery teamNotifyAttempt
	if data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt")); err == nil {
		if err := json.Unmarshal(data, &delivery); err != nil {
			fixture.t.Fatal(err)
		}
		for _, notice := range delivery.Notices {
			tuple := notice.PR + "|" + notice.Team + "|" + notice.Stage
			keyHead := ""
			if fixture.cfg.TeamNotify.PerHead && flow.TeamStagePerHead(notice.Stage) {
				keyHead = notice.HeadSHA
			}
			if notice.ID != flow.TeamNoticeID(tuple+"|"+keyHead) || strings.Contains(string(delivery.Payload), testRoutePath) || strings.Contains(string(delivery.Payload), testRouteStdout) {
				fixture.t.Fatal("unexpected receipt identity or leaked route data")
			}
			got = append(got, tuple)
		}
	} else if !os.IsNotExist(err) {
		fixture.t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		fixture.t.Fatalf("issued %v, want %v", got, want)
	}
	var lookup teamRouteAttempt
	if data, err := os.ReadFile(filepath.Join(fixture.dir, "route-attempt")); err == nil {
		if err := json.Unmarshal(data, &lookup); err != nil || lookup.FileMode != 0600 || lookup.DirectoryMode != 0700 || len(lookup.Credentials) != 0 {
			fixture.t.Fatalf("invalid route input: %+v (%v)", lookup, err)
		}
		if _, err := os.Stat(filepath.Dir(lookup.File)); !os.IsNotExist(err) {
			fixture.t.Fatalf("route input was not removed: %v", err)
		}
	} else if !os.IsNotExist(err) {
		fixture.t.Fatal(err)
	}
	for _, text := range append(slices.Clone(fixture.wire), fixture.out.String()) {
		if hasPrivatePathRouteData(text) {
			fixture.t.Fatal("route data leaked outside the subprocess")
		}
	}
	return lookup
}

func (fixture *pathFixture) markers() []flow.PRRouted {
	fixture.t.Helper()
	events, err := fixture.storage.Load(fixture.t.Context())
	if err != nil {
		fixture.t.Fatal(err)
	}
	var markers []flow.PRRouted
	for _, event := range events {
		if hasPrivatePathRouteData(string(event.Data)) {
			fixture.t.Fatal("event leaked private route data")
		}
		if event.Type == flow.EvPRRouted {
			var marker flow.PRRouted
			if err := json.Unmarshal(event.Data, &marker); err != nil {
				fixture.t.Fatal(err)
			}
			markers = append(markers, marker)
		}
	}
	return markers
}

func TestTeamNotifyPathsMultiTeamFallbackAndMarkerReplay(t *testing.T) {
	fixture := newPathFixture(t, 10)
	const key = "acme/app#1"
	fixture.cfg.Teams[0].Repos = []string{"acme/app", "acme/file"}
	fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "checks", Stages: []string{"checks_green"}})
	fixture.cfg.TeamNotify.RouteSince = fixture.now.Add(time.Minute)
	fixture.add("acme/app", 5, github.ChecksSuccess)
	fixture.add("acme/file", 3, github.ChecksSuccess)
	firstSeen := fixture.registered("acme/file#3").FirstSeenAt
	if firstSeen.Before(fixture.cfg.Teams[0].Since) || !firstSeen.Before(fixture.cfg.TeamNotify.RouteSince) {
		t.Fatal("file fallback PR must predate the route cutoff without predating the file cutoff")
	}
	fixture.now = fixture.now.Add(time.Minute)
	pr := fixture.add("acme/app", 1, github.ChecksSuccess)
	fixture.add("acme/app", 2, github.ChecksSuccess)
	fixture.add("acme/unmapped", 4, github.ChecksSuccess)
	fixture.report(fixture.routeEntry("acme/app", time.Time{}), pathEntry(key,
		pathTeam("ready"), pathTeam("checks"), pathTeam("too-new", fixture.now.Add(time.Minute))),
		pathEntry("acme/app#5", pathTeam("before-route-cutoff")))
	loop := fixture.loop()
	lookup := fixture.round(loop, nil, key+"|checks|checks_green", key+"|ready|ready", "acme/app#2|routed|ready", "acme/file#3|example|ready")
	if len(lookup.PRs) != 5 || lookup.PRs[0].PR != key || lookup.PRs[0].Head != testTeamHead || lookup.PRs[0].Base != testTeamNextHead ||
		!slices.Equal(lookup.PRs[0].Paths, []string{testRoutePath}) || lookup.PRs[0].PathsTruncated {
		t.Fatalf("bad path payload: %+v", lookup.PRs)
	}
	if markers := fixture.markers(); len(markers) != 5 || !slices.Equal(markers[0].Teams, []string{"checks", "ready"}) ||
		markers[1].PR != "acme/app#2" || !slices.Equal(markers[1].Teams, []string{"routed"}) ||
		markers[2].PR != "acme/app#5" || markers[2].Teams == nil || len(markers[2].Teams) != 0 ||
		markers[3].PR != "acme/file#3" || !slices.Equal(markers[3].Teams, []string{"example"}) ||
		markers[4].Teams == nil || len(markers[4].Teams) != 0 {
		t.Fatalf("unexpected markers: %+v", markers)
	}
	for round := range 2 {
		if round == 1 {
			fixture.restart()
			loop = fixture.loop()
		}
		if lookup := fixture.round(loop, nil); len(lookup.PRs) != 0 {
			t.Fatal("settled revision looked up again")
		}
	}
	if len(fixture.files) != 5 || len(fixture.source.reads) != 20 || len(fixture.markers()) != 5 {
		t.Fatalf("unexpected stable scan cost: files=%v PRs=%v", fixture.files, fixture.source.reads)
	}
	pr.BaseSHA = strings.Repeat("c", 40)
	fixture.report("", pathEntry(key, pathTeam("ready"), pathTeam("checks")))
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 1 || lookup.PRs[0].Base != pr.BaseSHA || len(fixture.markers()) != 6 {
		t.Fatalf("base-only edit was not routed: %+v", lookup)
	}
}

func TestTeamNotifyPathsReviewReadyPerTeam(t *testing.T) {
	const key = "acme/app#1"
	fixture := newPathFixture(t, 5)
	pr, reviews, id := fixture.reviewReady()
	pr.BaseRef = "main"
	pr.BaseSHA, pr.ChangedFiles = testTeamNextHead, new(1)
	fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "review", Stages: []string{"review_ready"}})
	fixture.cfg.TeamNotify.PerHead = true
	first := fixture.registered(key).FirstSeenAt
	cutoff := first.Add(time.Minute)
	fixture.cfg.TeamNotify.StagesSince = cutoff
	pr.ChecksGreenAt, reviews.activity.ReviewBodies[0].CreatedAt = first, first
	fixture.report("", pathEntry(key, pathTeam("ready"), pathTeam("review")))
	client := *fixture.app.client
	client.Actor = "github"
	poll := github.Poller{Client: &client, Adopt: fixture.source, Reviews: reviews, Now: fixture.app.now}
	if result, err := poll.Once(t.Context()); err != nil || len(result.Errors) != 0 {
		t.Fatal(result, err)
	}
	fixture.engine.View(func(state *flow.State) {
		if len(state.SliceView(id).ReviewAsks) == 0 {
			t.Fatal("poller did not raise a review ask")
		}
	})
	fixture.githubPosts = nil
	loop := fixture.loop()
	fixture.round(loop, nil)
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 0 {
		t.Fatal("pre-cutoff review evidence triggered a reroute")
	}

	reviews.activity.ReviewBodies[0].CreatedAt = cutoff
	fixture.round(loop, nil, key+"|review|review_ready")
	fixture.cfg.TeamNotify.StagesSince = first
	loop = fixture.loop()
	fixture.round(loop, nil, key+"|ready|ready")
	fixture.restart()
	fixture.app.reviews = reviews
	loop = fixture.loop()
	before := reviews.reads
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 0 || reviews.reads != before {
		t.Fatal("replayed receipts did not settle the current head")
	}

	pr.State, pr.ClosedAt = github.PRClosed, fixture.now
	fixture.round(loop, nil)
	pr.State, pr.HeadSHA = github.PROpen, testTeamNextHead
	reviews.activity.HeadSHA, reviews.activity.ReviewBodies[0].CommitSHA = pr.HeadSHA, pr.HeadSHA
	if _, err := fixture.engine.PROpened(t.Context(), "instance", "", id, pr.Repo, pr.Number, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	fixture.round(loop, nil, key+"|review|review_ready")
	markers := fixture.markers()
	if len(markers) != 2 || markers[1].Head != pr.HeadSHA || fixture.registered(key).EndState != "" || len(fixture.githubPosts) != 0 {
		t.Fatalf("unexpected reopen state: markers=%+v end=%q posts=%v", markers, fixture.registered(key).EndState, fixture.githubPosts)
	}
}

func TestTeamNotifyPathsReviewReadyUsesConfirmedSnapshot(t *testing.T) {
	const key = "acme/app#1"
	fixture := newPathFixture(t, 5)
	pr, reviews, _ := fixture.reviewReady()
	pr.BaseRef = "main"
	pr.BaseSHA, pr.ChangedFiles = testTeamNextHead, new(1)
	fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "first", Stages: []string{"review_ready"}}, instance.Team{Name: "second", Stages: []string{"review_ready"}})
	fixture.report("", pathEntry(key, pathTeam("first"), pathTeam("second")))
	reviews.activity.Truncated = true
	loop := fixture.loop()
	fixture.round(loop, nil)
	if reviews.reads != 1 {
		t.Fatalf("teams did not share activity for one snapshot: %d reads", reviews.reads)
	}
	reviews.activity.Truncated = false
	fixture.onRead = func(string) error {
		reviews.activity.Truncated = true
		return nil
	}
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 1 || reviews.reads != 3 {
		t.Fatalf("did not refresh review evidence after checking files: %d lookups, %d reads", len(lookup.PRs), reviews.reads)
	}
	fixture.onRead = nil
	reviews.activity.Truncated = false
	fixture.round(loop, nil, key+"|first|review_ready", key+"|second|review_ready")
}

func TestTeamNotifyPathsThreadsFollowEachTeamAfterRestart(t *testing.T) {
	fixture := newPathFixture(t, 10)
	const key = "acme/app#1"
	fixture.cfg.TeamNotify.ReportVersion = 2
	fixture.cfg.TeamNotify.Stages = []string{"ready", "checks_green"}
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	fixture.report("", pathEntry(key, pathTeam("frontend"), pathTeam("services")))
	fixture.mode("v2-invalid")
	fixture.thread("example-private-invalid")
	loop := fixture.loop()
	fixture.round(loop, teamDeliveryErrors.report, key+"|frontend|ready", key+"|services|ready")
	if fixture.recordCalls != 0 {
		t.Fatal("invalid report recorded a receipt")
	}
	fixture.mode("v2-by-team")
	fixture.round(loop, nil, key+"|frontend|ready", key+"|services|ready")
	fixture.restart()
	pr.HeadChecks = github.ChecksSuccess
	lookup := fixture.round(fixture.loop(), nil, key+"|frontend|checks_green", key+"|services|checks_green")
	data, err := os.ReadFile(filepath.Join(fixture.dir, "attempt"))
	var followup teamNotifyAttempt
	if err != nil || json.Unmarshal(data, &followup) != nil {
		t.Fatal("could not read follow-up input")
	}
	for _, notice := range followup.Notices {
		if notice.Thread != "example-private-"+notice.Team {
			t.Fatalf("follow-up for %s lost its own thread", notice.Team)
		}
	}
	for _, endpoint := range []string{"/v1/events", "/healthz"} {
		var body json.RawMessage
		if err := fixture.app.client.Get(t.Context(), endpoint, &body); err != nil || strings.Contains(string(body), "example-private-") {
			t.Fatalf("public %s failed or exposed a thread: %v", endpoint, err)
		}
	}
	for _, text := range []string{string(lookup.Payload), fixture.out.String()} {
		if strings.Contains(text, "example-private-") {
			t.Fatal("router input or diagnostics exposed a thread")
		}
	}
	fixture.markers()
}

func TestTeamNotifyPathsSkipsFailedReadInMixedPage(t *testing.T) {
	fixture := newPathFixture(t, 2)
	const failed, good = "acme/app#1", "acme/app#2"
	closing := fixture.add("acme/app", 1, github.ChecksNone)
	closing.State = github.PRClosed
	fixture.add("acme/app", 2, github.ChecksNone)
	fixture.onRead = func(key string) error {
		if key == failed {
			return errors.New(testRoutePath)
		}
		return nil
	}
	fixture.routeReport("ok")
	loop := fixture.loop()
	lookup := fixture.round(loop, nil, good+"|example|ready")
	if len(lookup.PRs) != 1 || lookup.PRs[0].PR != good || fixture.registered(failed).EndState != "" {
		t.Fatalf("failed live close reached routing or the registry: %+v", lookup.PRs)
	}
	if markers := fixture.markers(); len(markers) != 1 || markers[0].PR != good {
		t.Fatalf("failed read produced a marker: %+v", markers)
	}
	fixture.round(loop, nil)
	if len(fixture.requests[1].Carry) != 0 {
		t.Fatal("failed read entered carry")
	}
}

func TestTeamNotifyPathsRejectsRouteForUnconfirmedPR(t *testing.T) {
	fixture := newPathFixture(t, 2)
	const changed, good = "acme/app#1", "acme/app#2"
	closing := fixture.add("acme/app", 1, github.ChecksNone)
	closing.State, closing.ClosedAt = github.PRClosed, fixture.now
	neighbor := fixture.add("acme/app", 2, github.ChecksNone)
	fixture.onRead = func(key string) error {
		if key == changed {
			updated := *fixture.source.prs[key]
			if updated.BaseSHA == testTeamNextHead {
				updated.BaseSHA = testTeamHead
			} else {
				updated.BaseSHA = testTeamNextHead
			}
			fixture.source.prs[key] = &updated
		}
		return nil
	}
	goodRoute := pathEntry(good, pathTeam("example"))
	repoRoute := fixture.routeEntry("acme/app", time.Time{})
	fixture.report(repoRoute, goodRoute, pathEntry(changed, pathTeam(testRouteStdout)))
	loop := fixture.loop()
	before := len(fixture.wire)
	lookup := fixture.round(loop, teamRouteErrors.report)
	if len(lookup.PRs) != 1 || lookup.PRs[0].PR != good || lookup.PRs[0].Base != neighbor.BaseSHA || !slices.Equal(lookup.PRs[0].Paths, []string{testRoutePath}) {
		t.Fatalf("expected only the confirmed neighbor in the router input, got %d rows", len(lookup.PRs))
	}
	if len(fixture.wire) != before+2 || len(fixture.markers()) != 0 || fixture.registered(changed).EndState != "" {
		t.Fatal("report for an unconfirmed PR caused a mutation")
	}
	failedQuery := slices.Clone(fixture.wire[before:])
	before = len(fixture.wire)
	fixture.report(repoRoute, goodRoute)
	fixture.round(loop, nil, good+"|example|ready")
	if !slices.Equal(fixture.wire[before:before+2], failedQuery) {
		t.Fatal("invalid report changed the next query")
	}
	if markers := fixture.markers(); len(markers) != 1 || markers[0].PR != good || !slices.Equal(markers[0].Teams, []string{"example"}) {
		t.Fatal("valid retry did not record only the confirmed PR and its team")
	}
}

func TestTeamNotifyPathsEmptyBaseRef(t *testing.T) {
	fixture := newPathFixture(t, 1)
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	pr.BaseRef = ""
	fixture.report("")
	if lookup := fixture.round(fixture.loop(), errTeamNotifyReads); len(lookup.PRs) != 0 || len(fixture.files) != 0 || len(fixture.markers()) != 0 {
		t.Fatal("missing base ref reached routing")
	}
}

func TestTeamNotifyPathsChangedOrFailedSnapshotIsSkipped(t *testing.T) {
	for _, cause := range []string{"head", "base", "base ref", "page error"} {
		t.Run(cause, func(t *testing.T) {
			fixture := newPathFixture(t, 1)
			const key = "acme/app#1"
			pr := fixture.add("acme/app", 1, github.ChecksNone)
			fixture.add("acme/app", 2, github.ChecksNone)
			fixture.onRead = func(string) error {
				fixture.onRead = nil
				updated := *pr
				switch cause {
				case "head":
					updated.HeadSHA = strings.Repeat("c", 40)
				case "base":
					updated.BaseSHA = strings.Repeat("c", 40)
				case "base ref":
					updated.BaseRef = "other"
				default:
					return errors.New(testRoutePath)
				}
				fixture.source.prs[key] = &updated
				return nil
			}
			fixture.routeReport("ok")
			loop := fixture.loop()
			if lookup := fixture.round(loop, errTeamNotifyReads); len(lookup.PRs) != 0 || len(fixture.markers()) != 0 {
				t.Fatal("discarded snapshot reached the router or event log")
			}
			wantReads := 2
			if cause == "page error" {
				wantReads = 1
			}
			if len(fixture.source.reads) != wantReads {
				t.Fatalf("reads: %v", fixture.source.reads)
			}
			fixture.round(loop, nil, "acme/app#2|example|ready")
			if len(fixture.requests[1].Carry) != 0 {
				t.Fatal("failed read entered carry")
			}
		})
	}
}

func TestTeamNotifyPathsFailedRecheckDropsCarry(t *testing.T) {
	fixture := newPathFixture(t, 2)
	const carried, fresh = "acme/app#1", "acme/app#2"
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	fixture.cfg.TeamNotify.Stages = []string{"ready", "closed"}
	fixture.report("", pathEntry(carried, pathTeam("alpha"), pathTeam("bravo"), pathTeam("charlie")))
	loop := fixture.loop()
	fixture.round(loop, nil, carried+"|alpha|ready", carried+"|bravo|ready")
	fixture.add("acme/app", 2, github.ChecksNone)
	pr.State = github.PRClosed
	fixture.onRead = func(key string) error {
		if key == carried {
			updated := *pr
			updated.BaseSHA = strings.Repeat("c", 40)
			fixture.source.prs[key] = &updated
			fixture.onRead = nil
		}
		return nil
	}
	fixture.routeReport("ok")
	lookup := fixture.round(loop, nil, fresh+"|example|ready")
	if !slices.Equal(fixture.requests[1].Carry, []string{carried}) || len(lookup.PRs) != 1 || lookup.PRs[0].PR != fresh || fixture.registered(carried).EndState != "" || len(fixture.markers()) != 2 {
		t.Fatal("failed carry recheck affected routing, fallback, or tracker state")
	}
	fixture.source.fails[carried] = true
	fixture.round(loop, nil)
	if len(fixture.requests[2].Carry) != 0 {
		t.Fatalf("failed recheck remained in carry: %v", fixture.requests[2].Carry)
	}
}

func TestTeamNotifyPathsConfirmsEmptyOrTruncatedFiles(t *testing.T) {
	for _, test := range []struct {
		name         string
		initialCount int
		truncated    bool
		finalCount   int
		want         string
	}{
		{name: "empty with final stage evidence", want: "merged"},
		{name: "empty with final shortfall", finalCount: 1},
		{name: "nonempty with final shortfall", initialCount: 1, finalCount: 2},
		{name: "nonempty with initial shortfall", initialCount: 2, finalCount: 1},
		{name: "truncated with final stage evidence", initialCount: 1, truncated: true, finalCount: 2, want: "merged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPathFixture(t, 2)
			fixture.cfg.TeamNotify.Stages = []string{"ready", "merged"}
			const key, sibling = "acme/app#1", "acme/app#2"
			pr := fixture.add("acme/app", 1, github.ChecksNone)
			fixture.add("acme/app", 2, github.ChecksNone)
			pr.ChangedFiles = &test.initialCount
			fixture.truncated = test.truncated
			fixture.onRead = func(key string) error {
				final := *pr
				final.State, final.MergedAt, final.ChangedFiles = github.PRMerged, fixture.now, &test.finalCount
				fixture.source.prs[key] = &final
				fixture.onRead = nil
				return nil
			}
			fixture.routeReport("ok")
			var want []string
			if test.want != "" {
				want = append(want, key+"|example|"+test.want)
			}
			loop := fixture.loop()
			lookup := fixture.round(loop, nil, append(want, sibling+"|example|ready")...)
			if !slices.Equal(fixture.source.reads, []string{key, key, sibling, sibling}) || len(lookup.PRs) != len(want)+1 ||
				len(fixture.markers()) != len(want)+1 || fixture.registered(key).EndState != test.want {
				t.Fatalf("unexpected snapshot outcome: reads=%v routes=%+v end=%q", fixture.source.reads, lookup.PRs, fixture.registered(key).EndState)
			}
			if len(want) != 0 && (lookup.PRs[0].PR != key || lookup.PRs[0].Paths == nil || len(lookup.PRs[0].Paths) != test.initialCount || lookup.PRs[0].PathsTruncated != test.truncated) {
				t.Fatalf("unexpected confirmed path prefix: %+v", lookup.PRs[0])
			}
			fixture.source.fails[key] = true
			fixture.round(loop, nil)
			if len(fixture.requests[1].Carry) != 0 {
				t.Fatalf("discarded snapshot entered carry: %v", fixture.requests[1].Carry)
			}
		})
	}
}

func TestTeamNotifyPathsFanoutReceiptFailureAndRestart(t *testing.T) {
	fixture := newPathFixture(t, 2)
	fixture.mode("deduplicate")
	const key = "acme/app#1"
	for number := 1; number <= 3; number++ {
		fixture.add("acme/app", number, github.ChecksSuccess)
	}
	fixture.report("", pathEntry(key, pathTeam("charlie"), pathTeam("bravo"), pathTeam("alpha")))
	loop := fixture.loop()
	fixture.failRecord = true
	fixture.round(loop, errTeamNotifyRecord, key+"|alpha|ready", key+"|bravo|ready")
	before := len(fixture.wire)
	fixture.round(loop, nil)
	if len(fixture.wire) != before+1 || !strings.HasPrefix(fixture.wire[before], "/record ") || fixture.wire[before] != fixture.wire[before-1] {
		t.Fatalf("receipt retry was not isolated: %v", fixture.wire[before:])
	}
	fixture.restart()
	loop = fixture.loop()
	fixture.round(loop, nil, key+"|charlie|ready", "acme/app#2|example|ready")
	fixture.routeReport("ok")
	fixture.round(loop, nil, "acme/app#3|example|ready")
	fixture.round(loop, nil)
	assertPathDeliveries(t, fixture, key+"|alpha|ready", key+"|bravo|ready", key+"|charlie|ready", "acme/app#2|example|ready", "acme/app#3|example|ready")
}

func TestTeamNotifyPathsRestartBeforeReceiptRecovery(t *testing.T) {
	fixture := newPathFixture(t, 2)
	fixture.mode("deduplicate")
	const key, second, third = "acme/app#1", "acme/app#2", "acme/app#3"
	for number := 1; number <= 3; number++ {
		fixture.add("acme/app", number, github.ChecksNone)
	}
	fixture.report("", pathEntry(key, pathTeam("alpha"), pathTeam("bravo"), pathTeam("charlie")))
	const alpha, bravo, charlie = key + "|alpha|ready", key + "|bravo|ready", key + "|charlie|ready"
	fixture.failRecord = true
	fixture.round(fixture.loop(), errTeamNotifyRecord, alpha, bravo)
	fixture.restart()
	loop := fixture.loop()
	fixture.round(loop, nil, alpha, bravo)
	fixture.round(loop, nil, charlie, second+"|example|ready")
	fixture.routeReport("ok")
	fixture.round(loop, nil, third+"|example|ready")
	fixture.round(loop, nil)
	assertPathDeliveries(t, fixture, alpha, bravo, charlie, second+"|example|ready", third+"|example|ready")
}

func assertPathDeliveries(t *testing.T, fixture *pathFixture, tuples ...string) {
	t.Helper()
	var delivered, want []string
	data, err := os.ReadFile(filepath.Join(fixture.dir, "delivered"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &delivered); err != nil {
		t.Fatal(err)
	}
	for _, tuple := range tuples {
		want = append(want, flow.TeamNoticeID(tuple+"|"))
	}
	if !slices.Equal(delivered, want) {
		t.Fatalf("adapter deliveries: %v, want %v", delivered, want)
	}
}

func TestTeamNotifyPathsInvalidReportDoesNotObserveOrAdvance(t *testing.T) {
	fixture := newPathFixture(t, 100)
	fixture.flowConfig.Limits.Review = 206
	fixture.restart()
	fixture.cfg.TeamNotify.Stages = []string{"ready", "closed", "merged"}
	fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "merge-only", Stages: []string{"merged"}})
	for index := range 200 {
		fixture.add(fmt.Sprintf("acme/a%03d", index), 1, github.ChecksNone).Draft = true
	}
	const key, closingKey, reopeningKey = "acme/app#1", "acme/app#4", "acme/app#5"
	fixture.add("acme/app", 1, github.ChecksNone)
	fixture.add("acme/app", 2, github.ChecksNone).Draft = true
	fixture.add("acme/app", 3, github.ChecksNone).Draft = true
	closing := fixture.add("acme/app", 4, github.ChecksNone)
	reopening := fixture.add("acme/app", 5, github.ChecksNone)
	fixture.add("acme/app", 6, github.ChecksNone)
	fixture.report("")
	loop := fixture.loop()
	fixture.round(loop, nil)
	fixture.round(loop, nil)
	*fixture.cfg.TeamNotify.Batch = 3
	good := pathEntry(key, pathTeam("alpha"), pathTeam("bravo"), pathTeam("charlie"), pathTeam("delta"))
	fixture.report("", good)
	fixture.round(loop, nil, key+"|alpha|ready", key+"|bravo|ready", key+"|charlie|ready")
	closing.State = github.PRClosed
	marker := &flow.PRRouted{PR: reopeningKey, Head: reopening.HeadSHA, Base: reopening.BaseSHA, Teams: []string{"merge-only"}}
	if _, err := fixture.engine.ObservePRRoutes(t.Context(), "instance", []flow.PRRouteObservation{{PR: reopeningKey, Head: marker.Head, Base: marker.Base, State: "closed", Routed: marker}}); err != nil {
		t.Fatal(err)
	}
	fixture.report("", good, pathEntry(closingKey, fmt.Sprintf(`{"team":%q,"channel":"room","mention":"team","stages":["closed"]}`, testRouteStdout)))
	before := len(fixture.wire)
	markers := len(fixture.markers())
	lookup := fixture.round(loop, teamRouteErrors.report)
	if len(lookup.PRs) != 2 || lookup.PRs[0].PR != key || lookup.PRs[1].PR != closingKey {
		t.Fatalf("unexpected lookup rows, including an already routed reopen: %+v", lookup.PRs)
	}
	failedQuery := fixture.wire[before:]
	if len(failedQuery) != 2 || !strings.HasPrefix(failedQuery[0], "/repos ") || !strings.HasPrefix(failedQuery[1], "/candidates ") ||
		len(fixture.markers()) != markers || fixture.registered(closingKey).EndState != "" || fixture.registered(reopeningKey).EndState != "closed" {
		t.Fatalf("invalid report changed state: %v", failedQuery)
	}
	repoQuery := fixture.repoRequests[len(fixture.repoRequests)-1]
	query := fixture.requests[len(fixture.requests)-1]
	if repoQuery.After != "acme/a199" || query.After == nil || query.After.Repo != "acme/app" || query.After.Number != 3 || !slices.Equal(query.Carry, []string{key}) {
		t.Fatalf("expected advanced repo and PR cursors and spill in the invalid round: %+v %+v", repoQuery, query)
	}
	before = len(fixture.wire)
	fixture.report(`{"repo":"acme/app","team":"example","channel":"room","mention":"team"}`, good,
		pathEntry(closingKey, `{"team":"wrong","channel":"room","mention":"team","workstreams":["team"]}`))
	fixture.round(loop, teamRouteErrors.report)
	if !slices.Equal(fixture.wire[before:], failedQuery) || len(fixture.markers()) != markers || fixture.registered(closingKey).EndState != "" || fixture.registered(reopeningKey).EndState != "closed" {
		t.Fatalf("report with a valid repo route and invalid PR route affected the round: %v", fixture.wire[before:])
	}
	before = len(fixture.wire)
	fixture.routeReport("fail")
	fixture.round(loop, teamRouteErrors.command)
	if !slices.Equal(fixture.wire[before:], failedQuery) || len(fixture.markers()) != markers || fixture.registered(closingKey).EndState != "" || fixture.registered(reopeningKey).EndState != "closed" {
		t.Fatalf("route command failure affected the round: %v", fixture.wire[before:])
	}
	before = len(fixture.wire)
	fixture.report("", good)
	fixture.round(loop, nil, key+"|delta|ready", closingKey+"|example|closed")
	if !slices.Equal(fixture.wire[before:before+2], failedQuery) || fixture.registered(reopeningKey).EndState != "" {
		t.Fatalf("valid retry did not get same candidate page or clear end: %v", fixture.wire[before:])
	}
	fixture.routeReport("ok")
	fixture.round(loop, nil, "acme/app#6|example|ready")
}

func TestTeamNotifyLegacyCloseThenReopenWithRouting(t *testing.T) {
	const key = "acme/app#1"
	for _, mode := range []string{"repos", "paths"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newPathFixture(t, 5)
			fixture.cfg.TeamNotify.RoutePaths = false
			fixture.cfg.TeamNotify.RouteCommand = nil
			fixture.cfg.TeamNotify.RouteSince = time.Time{}
			pr := fixture.add("acme/app", 1, github.ChecksSuccess)
			pr.State = github.PRClosed
			fixture.round(fixture.loop(), nil)
			if closed := fixture.registered(key); closed.EndState != "closed" || closed.Staged {
				t.Fatalf("missing legacy close: %+v", closed)
			}
			fixture.restart()
			fixture.configureRoute()
			fixture.cfg.TeamNotify.RoutePaths = mode == "paths"
			fixture.cfg.TeamNotify.Stages = []string{"ready", "merged"}
			team := "example"
			if mode == "paths" {
				fixture.report("", pathEntry(key, pathTeam(team)))
			} else {
				team = "routed"
				fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
			}
			loop := fixture.loop()
			pr.State = github.PROpen
			fixture.round(loop, nil, key+"|"+team+"|ready")
			if end := fixture.registered(key).EndState; end != "" {
				t.Fatalf("reopen left end state %q", end)
			}
			pr.State, pr.MergedAt = github.PRMerged, fixture.now
			fixture.round(loop, nil, key+"|"+team+"|merged")
			fixture.restart()
			before := len(fixture.source.reads)
			fixture.round(fixture.loop(), nil)
			if len(fixture.source.reads) != before {
				t.Fatal("settled merge remained in discovery after restart")
			}
		})
	}
}

func TestTeamNotifyPathsClosedWatchAndFinalMergeStop(t *testing.T) {
	fixture := newPathFixture(t, 5)
	const key = "acme/app#1"
	fixture.cfg.TeamNotify.Stages = []string{"ready", "checks_green", "closed", "merged"}
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	fixture.routeReport("ok")
	loop := fixture.loop()
	fixture.round(loop, nil, key+"|example|ready")
	pr.State, pr.ClosedAt = github.PRClosed, fixture.now
	fixture.round(loop, nil, key+"|example|closed")
	pr.State = github.PROpen
	before := len(fixture.files)
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 0 || len(fixture.files) != before || fixture.registered(key).EndState != "" {
		t.Fatal("same-pair reopen with no stage owed did not clear the close without routing")
	}
	pr.State = github.PRClosed
	fixture.round(loop, nil)
	pr.State, pr.HeadChecks = github.PROpen, github.ChecksSuccess
	if lookup := fixture.round(loop, nil, key+"|example|checks_green"); len(lookup.PRs) != 1 || fixture.registered(key).EndState != "" {
		t.Fatal("same-pair reopen did not clear the close and route the newly reached stage")
	}
	pr.State, pr.MergedAt = github.PRMerged, fixture.now
	fixture.round(loop, nil, key+"|example|merged")
	fixture.now = fixture.now.AddDate(0, 0, 30)
	for round := range 2 {
		if round == 1 {
			fixture.restart()
			loop = fixture.loop()
		}
		before := len(fixture.source.reads)
		fixture.round(loop, nil)
		query := fixture.requests[len(fixture.requests)-1]
		if len(fixture.source.reads) != before || len(*query.Repos) != 0 {
			t.Fatalf("completed merge stayed in scan: %+v", query)
		}
	}
	if markers := fixture.markers(); len(markers) != 1 {
		t.Fatalf("unchanged route repeatedly recorded: %+v", markers)
	}
}

func TestTeamNotifyPathsSameRevisionMergeWithNoStageOwed(t *testing.T) {
	fixture := newPathFixture(t, 2)
	const key = "acme/app#1"
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	fixture.routeReport("ok")
	loop := fixture.loop()
	fixture.round(loop, nil, key+"|example|ready")
	pr.State, pr.MergedAt = github.PRMerged, fixture.now
	reads, files := len(fixture.source.reads), len(fixture.files)
	if lookup := fixture.round(loop, nil); len(lookup.PRs) != 0 || len(fixture.files) != files || len(fixture.source.reads) != reads+1 || fixture.registered(key).EndState != "merged" {
		t.Fatal("same-revision merge did not record its end using only the normal PR read")
	}
	fixture.restart()
	reads = len(fixture.source.reads)
	fixture.round(fixture.loop(), nil)
	if len(fixture.source.reads) != reads || len(fixture.markers()) != 1 {
		t.Fatal("settled merge returned to the scan after restart or recorded another marker")
	}
}

const teamEndTestRoute = "routed"

func (fixture *pathFixture) requireEndTestMarker(pr *github.PullRequest, count int) {
	fixture.t.Helper()
	markers := fixture.markers()
	if len(markers) != count {
		fixture.t.Fatalf("route markers = %+v, want %d", markers, count)
	}
	marker := markers[count-1]
	if marker.PR != teamEndTestPR || !marker.Matches(pr.HeadSHA, pr.BaseSHA) || !slices.Equal(marker.Teams, []string{teamEndTestRoute}) {
		fixture.t.Fatalf("route marker = %+v, want %s at %s/%s routed to %s", marker, teamEndTestPR, pr.HeadSHA, pr.BaseSHA, teamEndTestRoute)
	}
}

func (fixture *pathFixture) requireNoRouteAttempt(files int) {
	fixture.t.Helper()
	if _, err := os.Stat(filepath.Join(fixture.dir, "route-attempt")); !os.IsNotExist(err) {
		fixture.t.Fatalf("expected no routing command attempt, stat error = %v", err)
	}
	if got := countTeamEndTestPR(fixture.files[files:]); got != 0 {
		fixture.t.Fatalf("candidate changed-files reads = %d, want 0", got)
	}
}

func TestTeamNotifyPathsFirstAndReconfiguredRoundsEnded(t *testing.T) {
	for _, test := range []struct {
		name, stage            string
		restart, matchingRoute bool
	}{
		{name: "first round", stage: "checks_green"},
		{name: "reconfigured fresh route", stage: "checks_green", restart: true},
		{name: "reconfigured matching route", stage: "review_ready", restart: true, matchingRoute: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, state := range []github.PRState{github.PROpen, github.PRMerged, github.PRClosed} {
				t.Run(string(state), func(t *testing.T) {
					fixture := newPathFixture(t, 5)
					var pr *github.PullRequest
					var reviews *teamReviewSource
					if test.stage == "review_ready" {
						pr, reviews, _ = fixture.reviewReady()
						pr.BaseRef = "main"
						pr.BaseSHA, pr.ChangedFiles = testTeamNextHead, new(1)
					} else {
						pr = fixture.add("acme/app", 1, github.ChecksSuccess)
					}
					fixture.report("", pathEntry(teamEndTestPR, pathTeam(teamEndTestRoute)))
					markerCount := 0
					if test.restart {
						fixture.round(fixture.loop(), nil, teamEndTestPR+"|"+teamEndTestRoute+"|ready")
						fixture.requireEndTestMarker(pr, 1)
						markerCount = 1
					}
					fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: teamEndTestRoute, Stages: []string{test.stage}})
					if test.restart {
						fixture.restart()
						if reviews != nil {
							fixture.app.reviews = reviews
						}
						if !test.matchingRoute {
							pr.BaseSHA = strings.Repeat("c", 40)
						}
					}
					if prior := fixture.registered(teamEndTestPR); prior.EndState != "" || !prior.EndedAt.IsZero() {
						t.Fatalf("candidate already ended before the measured round: %+v", prior)
					}
					if state == github.PROpen {
						lookup := fixture.round(fixture.loop(), nil, teamEndTestPR+"|"+teamEndTestRoute+"|"+test.stage)
						if len(lookup.PRs) != 1 || lookup.PRs[0].PR != teamEndTestPR {
							t.Fatalf("open control did not route the candidate: %+v", lookup.PRs)
						}
						return
					}
					reach := fixture.setLiveEnd(pr, state)
					reads, files, records := len(fixture.source.reads), len(fixture.files), fixture.recordCalls
					lookup := fixture.round(fixture.loop(), nil)
					fixture.requireNoDelivery(records)
					if test.matchingRoute {
						fixture.requireEndTestReads(reads, 1)
						fixture.requireNoRouteAttempt(files)
					} else {
						fixture.requireEndTestReads(reads, 2)
						if countTeamEndTestPR(fixture.files[files:]) != 1 || len(lookup.PRs) != 1 || lookup.PRs[0].PR != teamEndTestPR ||
							lookup.PRs[0].Head != pr.HeadSHA || lookup.PRs[0].Base != pr.BaseSHA || !slices.Equal(lookup.PRs[0].Paths, []string{testRoutePath}) {
							t.Fatalf("missing candidate routing lookup: files=%v, PRs=%+v", fixture.files[files:], lookup.PRs)
						}
						markerCount++
					}
					fixture.requireEndTestMarker(pr, markerCount)
					fixture.requireEnd(state, fixture.now, reach, false)
					fixture.restart()
					fixture.requireEnd(state, fixture.now, reach, false)
				})
			}
		})
	}
}

func TestTeamNotifyPathsReconfiguredReplaySkipsMergedCandidate(t *testing.T) {
	fixture := newPathFixture(t, 5)
	pr := fixture.add("acme/app", 1, github.ChecksSuccess)
	fixture.report("", pathEntry(teamEndTestPR, pathTeam(teamEndTestRoute)))
	loop := fixture.loop()
	fixture.round(loop, nil, teamEndTestPR+"|"+teamEndTestRoute+"|ready")
	reach := fixture.setLiveEnd(pr, github.PRMerged)
	fixture.round(loop, nil)
	fixture.requireEnd(github.PRMerged, fixture.now, reach, false)
	fixture.requireEndTestMarker(pr, 1)
	fixture.cfg.TeamNotify.Stages = []string{"checks_green"}
	fixture.restart()
	before := fixture.registered(teamEndTestPR)
	reads, files, records := len(fixture.source.reads), len(fixture.files), fixture.recordCalls
	fixture.round(fixture.loop(), nil)
	fixture.requireEndTestReads(reads, 0)
	fixture.requireNoDelivery(records)
	fixture.requireNoRouteAttempt(files)
	fixture.requireEndTestMarker(pr, 1)
	if after := fixture.registered(teamEndTestPR); !reflect.DeepEqual(before, after) {
		t.Fatalf("replay changed the registered PR: before %+v, after %+v", before, after)
	}
}

func TestTeamNotifyPathsClosedWatchUsesMarkedTeamFloor(t *testing.T) {
	for _, test := range []struct {
		name    string
		stages  []string
		perHead bool
		watch   bool
	}{
		{name: "only unrelated team can resume", stages: []string{"closed"}},
		{name: "marked team already told ready", stages: []string{"ready", "closed"}},
		{name: "marked team already told checks", stages: []string{"checks_green", "closed"}},
		{name: "marked team can repeat checks on a new head", stages: []string{"checks_green", "closed"}, perHead: true, watch: true},
		{name: "marked team can still merge", stages: []string{"ready", "closed", "merged"}, watch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPathFixture(t, 5)
			const key = "acme/app#1"
			fixture.cfg.TeamNotify.Stages = []string{"ready", "approved", "merged"}
			fixture.cfg.TeamNotify.PerHead = test.perHead
			fixture.cfg.Teams[0].Stages = test.stages
			pr := fixture.add("acme/app", 1, github.ChecksSuccess)
			fixture.report("", pathEntry(key, pathTeam("example")))
			loop := fixture.loop()
			if test.stages[0] == "closed" {
				fixture.round(loop, nil)
			} else {
				fixture.round(loop, nil, key+"|example|"+test.stages[0])
			}
			pr.State, pr.ClosedAt = github.PRClosed, fixture.now
			fixture.round(loop, nil, key+"|example|closed")
			fixture.restart()
			pr.State = github.PROpen
			before := len(fixture.source.reads)
			lookup := fixture.round(fixture.loop(), nil)
			if len(lookup.PRs) != 0 || (len(fixture.source.reads) > before) != test.watch || (fixture.registered(key).EndState == "") != test.watch {
				t.Fatalf("unexpected reopen watch (want %v): reads=%v end=%q", test.watch, fixture.source.reads[before:], fixture.registered(key).EndState)
			}
		})
	}
}

func TestTeamNotifyPathsOldMergeSettlesAfterLastTeamAndStaysSettled(t *testing.T) {
	fixture := newPathFixture(t, 1)
	fixture.cfg.TeamNotify.Stages = []string{"merged"}
	fixture.cfg.Teams = append(fixture.cfg.Teams, instance.Team{Name: "watch", Stages: []string{"ready"}})
	const key = "acme/app#1"
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	pr.State, pr.MergedAt = github.PRMerged, fixture.now
	fixture.now = fixture.now.AddDate(0, 0, 30)
	if _, err := fixture.engine.RecordPREnded(t.Context(), "instance", key, "merged", true, false, pr.MergedAt); err != nil {
		t.Fatal(err)
	}
	fixture.report("", pathEntry(key, pathTeam("bravo"), pathTeam("alpha"), pathTeam("watch")))
	loop := fixture.loop()
	fixture.round(loop, nil, key+"|alpha|merged")
	fixture.round(loop, nil, key+"|bravo|merged")
	for round := range 2 {
		if round == 1 {
			fixture.restart()
			loop = fixture.loop()
		}
		before := len(fixture.source.reads)
		fixture.round(loop, nil)
		query := fixture.requests[len(fixture.requests)-1]
		if len(fixture.source.reads) != before || len(*query.Repos) != 0 {
			t.Fatalf("settled old merge stayed in scan: %+v", query)
		}
		policy := query.TeamStagesPolicy
		page, err := fixture.engine.TeamNotifyPathCandidates([]string{"acme/app"}, nil, query.Since, nil, []string{key}, nil, 1, policy)
		if err != nil || len(page.Candidates) != 0 {
			t.Fatalf("settled old merge stayed in candidates: %+v (%v)", page, err)
		}
	}
	if len(fixture.markers()) != 1 {
		t.Fatal("terminal delivery rewrote the unchanged route marker")
	}
}

func TestTeamNotifyPathsPreCutoffMergeSettlesWithoutNotice(t *testing.T) {
	fixture := newPathFixture(t, 2)
	fixture.cfg.TeamNotify.Stages = []string{"merged"}
	const key = "acme/app#1"
	pr := fixture.add("acme/app", 1, github.ChecksNone)
	pr.State, pr.MergedAt = github.PRMerged, fixture.now.Add(time.Hour)
	fixture.cfg.TeamNotify.StagesSince = pr.MergedAt.Add(time.Hour)
	fixture.now = fixture.cfg.TeamNotify.StagesSince.Add(time.Hour)
	if _, err := fixture.engine.RecordPREnded(t.Context(), "instance", key, "merged", true, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	fixture.report("", pathEntry(key, pathTeam("example")))
	lookup := fixture.round(fixture.loop(), nil)
	if len(lookup.PRs) != 1 || lookup.PRs[0].PR != key || len(fixture.source.reads) != 2 || !slices.Equal(fixture.files, []string{key}) {
		t.Fatal("ended PR without a marker did not receive one confirmed lookup")
	}
	registered := fixture.registered(key)
	if !registered.EndReachAt.Equal(pr.MergedAt) || !registered.EndedAt.After(fixture.cfg.TeamNotify.StagesSince) {
		t.Fatal("merge reach and observation must be on opposite sides of the cutoff")
	}
	fixture.restart()
	lookup = fixture.round(fixture.loop(), nil)
	if len(lookup.PRs) != 0 || len(fixture.source.reads) != 2 || len(fixture.files) != 1 || len(fixture.markers()) != 1 {
		t.Fatal("pre-cutoff merge did not stay settled after replay")
	}
}

func TestTeamNotifyPathsCarryPrecedesEarlierFreshPRs(t *testing.T) {
	fixture := newPathFixture(t, 2)
	const carried = "acme/app#20"
	fixture.add("acme/app", 20, github.ChecksNone)
	entry := pathEntry(carried, pathTeam("charlie"), pathTeam("bravo"), pathTeam("alpha"))
	fixture.report("", entry)
	loop := fixture.loop()
	fixture.round(loop, nil, carried+"|alpha|ready", carried+"|bravo|ready")
	fixture.add("acme/app", 10, github.ChecksNone)
	fixture.add("acme/app", 2, github.ChecksNone)
	fixture.round(loop, nil, carried+"|charlie|ready", "acme/app#2|example|ready")
	fixture.routeReport("ok")
	fixture.round(loop, nil, "acme/app#10|example|ready")
}

func TestTeamNotifyPathsDropsCarrySkippedByCandidates(t *testing.T) {
	for _, test := range []struct {
		name  string
		batch int
	}{
		{name: "exhausted", batch: 1},
		{name: "fresh replacement at carry limit", batch: 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPathFixture(t, test.batch)
			if _, err := fixture.engine.SetWorkstreamLimits(t.Context(), "operator", "", "default", flow.PartialLimits{Review: new(test.batch + 1)}); err != nil {
				t.Fatal(err)
			}
			var keys, notices []string
			add := func(number int) {
				fixture.add("acme/app", number, github.ChecksNone)
				key := github.FormatPRRef("acme/app", number)
				keys = append(keys, key)
				notices = append(notices, key+"|example|ready")
			}
			for number := 1; number <= test.batch; number++ {
				add(number)
			}
			fixture.routeReport("ok")
			fixture.mode("fail")
			loop := fixture.loop()
			fixture.round(loop, teamDeliveryErrors.command, notices...)
			sentCarry := slices.Clone(keys)
			var wantErr error
			if test.batch == 100 {
				add(test.batch + 1)
				wantErr = teamDeliveryErrors.command
			}

			httpClient := fixture.app.client.HTTP
			transport := httpClient.Transport
			httpClient.Transport = teamNotifyTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == teamNotifyPath+"/candidates" {
					if _, err := fixture.engine.ObservePRRoutes(req.Context(), "instance", []flow.PRRouteObservation{{
						PR: keys[0], Head: testTeamHead, Base: testTeamNextHead, State: "merged", ReachAt: fixture.now,
					}}); err != nil {
						t.Fatal(err)
					}
				}
				return transport.RoundTrip(req)
			})
			fixture.round(loop, wantErr, notices[1:]...)
			httpClient.Transport = transport
			if !slices.Equal(fixture.requests[1].Carry, sentCarry) {
				t.Fatalf("candidates did not receive the full carry: %v", fixture.requests[1].Carry)
			}

			fixture.mode("ok")
			fixture.round(loop, nil, notices[1:]...)
			if got := fixture.repoRequests[2].Carry; !slices.Equal(got, keys[1:]) {
				t.Fatalf("next repo request carried %v, want %v", got, keys[1:])
			}
		})
	}
}

func TestTeamNotifyPathsPreservesUnvisitedCarryTail(t *testing.T) {
	const skipped, first, tail, fresh = "acme/app#10", "acme/app#20", "acme/app#30", "acme/app#1"
	fixture := newPathFixture(t, 3)
	large := *fixture.add("acme/app", 10, github.ChecksNone)
	large.Number, large.URL = 20, "https://example.com/pull/20"
	fixture.source.prs[first] = &large
	if _, err := fixture.engine.AdoptPR(t.Context(), "instance", "", flow.Adoption{
		Workstream: "default", Repo: "acme/app", Number: 20, HeadRepo: "acme/app", Branch: "example-20",
		HeadSHA: testTeamHead, Author: "pat", Title: strings.Repeat("x", flow.NotifyRecordBudget/2-(4<<10)),
	}); err != nil {
		t.Fatal(err)
	}
	fixture.add("acme/app", 30, github.ChecksNone)
	fixture.report("", pathEntry(tail, pathTeam("alpha"), pathTeam("bravo")))
	fixture.mode("fail")
	loop := fixture.loop()
	for range maxTeamCarryRounds {
		fixture.round(loop, teamDeliveryErrors.command, skipped+"|example|ready", first+"|example|ready", tail+"|alpha|ready")
	}

	var evidence []flow.TeamStageNotice
	for index := range 4 {
		evidence = append(evidence, flow.TeamStageNotice{
			TeamNotice:   flow.TeamNotice{PR: tail, Team: fmt.Sprintf("other-%d", index)},
			TeamStageAck: flow.TeamStageAck{Stage: "ready", Head: testTeamHead},
			Thread:       strings.Repeat("<", 512),
		})
	}
	if _, err := fixture.engine.RecordStageNotices(t.Context(), "instance", evidence, nil); err != nil {
		t.Fatal(err)
	}
	httpClient := fixture.app.client.HTTP
	transport := httpClient.Transport
	httpClient.Transport = teamNotifyTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == teamNotifyPath+"/candidates" {
			if _, err := fixture.engine.ObservePRRoutes(req.Context(), "instance", []flow.PRRouteObservation{{
				PR: skipped, Head: testTeamHead, Base: testTeamNextHead, State: "merged", ReachAt: fixture.now,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		return transport.RoundTrip(req)
	})
	fixture.routeReport("ok")
	fixture.mode("ok")
	partial := fixture.round(loop, nil, first+"|example|ready")
	httpClient.Transport = transport
	if got := fixture.requests[maxTeamCarryRounds].Carry; !slices.Equal(got, []string{skipped, first, tail}) ||
		len(partial.PRs) != 1 || partial.PRs[0].PR != first {
		t.Fatalf("expected a partial carry page after skipping %s: carry=%v, routed=%+v", skipped, got, partial.PRs)
	}

	fixture.add("acme/app", 1, github.ChecksNone)
	fixture.report("", pathEntry(tail, pathTeam("alpha"), pathTeam("bravo")))
	fixture.mode("fail")
	fixture.round(loop, teamDeliveryErrors.command, tail+"|alpha|ready", tail+"|bravo|ready", fresh+"|example|ready")
	if got := fixture.repoRequests[maxTeamCarryRounds+1].Carry; !slices.Equal(got, []string{tail}) {
		t.Fatalf("next repo request carried %v, want only %s", got, tail)
	}
	fixture.mode("ok")
	fixture.round(loop, nil, fresh+"|example|ready", tail+"|bravo|ready")
}

func TestTeamNotifyPathsSpillDoesNotUseRetries(t *testing.T) {
	fixture := newPathFixture(t, 1)
	const key = "acme/app#1"
	fixture.add("acme/app", 1, github.ChecksNone)
	names := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	var teams []string
	for _, name := range names {
		teams = append(teams, pathTeam(name))
	}
	fixture.report("", pathEntry(key, teams...))
	loop := fixture.loop()
	for idx, name := range names {
		fixture.round(loop, nil, key+"|"+name+"|ready")
		if idx > 0 && !slices.Equal(fixture.requests[idx].Carry, []string{key}) {
			t.Fatalf("spill disappeared after %d rounds: %+v", idx, fixture.requests[idx])
		}
	}
	fixture.round(loop, nil)
}

func TestTeamNotifyPathsOnlyIssuedFailuresUseRetries(t *testing.T) {
	fixture := newPathFixture(t, 1)
	const key = "acme/app#1"
	fixture.add("acme/app", 1, github.ChecksNone)
	fixture.report("", pathEntry(key, pathTeam("alpha"), pathTeam("bravo"), pathTeam("charlie")))
	loop := fixture.loop()
	fixture.mode("fail")
	for round := 0; round <= maxTeamCarryRounds; round++ {
		fixture.round(loop, teamDeliveryErrors.command, key+"|alpha|ready")
		if round > 0 && !slices.Equal(fixture.requests[round].Carry, []string{key}) {
			t.Fatalf("failed issue was not retried from carry: %+v", fixture.requests[round])
		}
	}
	fixture.mode("ok")
	fixture.round(loop, nil, key+"|bravo|ready")
	fixture.round(loop, nil, key+"|charlie|ready")
	if !slices.Equal(fixture.requests[maxTeamCarryRounds+2].Carry, []string{key}) {
		t.Fatal("spill disappeared when an issued tuple used up its retries")
	}
}

func TestTeamNotifyPathsWorkstreamScope(t *testing.T) {
	fixture := newPathFixture(t, 5)
	fixture.cfg.TeamNotify.Workstreams = []string{"default"}
	if _, err := fixture.engine.CreateWorkstream(t.Context(), "instance", "", "excluded", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	fixture.addTo("excluded", "acme/app", 1, false, github.ChecksSuccess)
	fixture.addTo("excluded", "acme/excluded", 2, false, github.ChecksSuccess)
	fixture.add("acme/app", 3, github.ChecksSuccess)
	fixture.routeReport("ok")
	lookup := fixture.round(fixture.loop(), nil, "acme/app#3|example|ready")
	if !slices.Equal(lookup.Repos, []string{"acme/app"}) || len(lookup.PRs) != 1 || !slices.Equal(fixture.files, []string{"acme/app#3"}) || len(fixture.source.reads) != 2 {
		t.Fatalf("out-of-scope work reached the router or reader: %+v, %v", lookup, fixture.source.reads)
	}
}

func TestTeamNotifyStagedRepoRouteReopens(t *testing.T) {
	fixture := newTeamNotifyFixture(t, 5)
	const key = "acme/app#1"
	fixture.configureRoute()
	fixture.cfg.TeamNotify.Stages = []string{"ready", "closed", "merged"}
	fixture.routeReport("ok", fixture.routeEntry("acme/app", time.Time{}))
	pr := fixture.add("acme/app", 1, false, github.ChecksSuccess)
	loop := fixture.loop()
	fixture.stage(loop, key, "ready")
	pr.State, pr.ClosedAt = github.PRClosed, fixture.now
	fixture.stage(loop, key, "closed")
	pr.State = github.PROpen
	fixture.round(loop, nil)
	if fixture.registered(key).EndState != "" || len(fixture.source.reads) != 3 {
		t.Fatal("repo-only staged lookup did not watch or reopen the closed PR")
	}
	pr.State, pr.MergedAt = github.PRMerged, fixture.now
	fixture.stage(loop, key, "merged")
}
