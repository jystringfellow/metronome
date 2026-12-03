package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestTeamNotifyRoutes(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateWorkstream(ctx, "instance", "", "excluded", flow.PartialLimits{}); err != nil {
		t.Fatal(err)
	}
	for number, repo := range []string{"acme/app", "acme/app", "acme/unmapped"} {
		workstream := "default"
		if repo == "acme/unmapped" {
			workstream = "excluded"
		}
		_, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Workstream: workstream, Repo: repo, HeadRepo: repo, Number: number + 1, Branch: fmt.Sprintf("example-%d", number), HeadSHA: "head", Author: "pat", Title: "Example"})
		if err != nil {
			t.Fatal(err)
		}
	}
	service := api.NewService()
	service.Ready(eng, storage)
	server := httptest.NewServer(service)
	defer server.Close()
	const path = "/v1/team-notify"
	client := &api.Client{BaseURL: server.URL, HTTP: api.LocalHTTP(service), Actor: "instance"}
	for _, suffix := range []string{"/repos", "/candidates", "/ended", "/record"} {
		response, err := server.Client().Post(server.URL+path+suffix, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "notify requires an in-process loop") {
			t.Fatalf("ordinary %s: %d %s (%v)", suffix, response.StatusCode, body, err)
		}
		if err := client.Post(ctx, path+suffix, "", map[string]any{"channel": "#example"}, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("local %s accepted extra field: %v", suffix, err)
		}
	}
	var repos flow.TeamRepos
	if err := client.Post(ctx, path+"/repos", "", api.TeamNotifyReposRequest{Since: now, Limit: 1}, &repos); err != nil ||
		!slices.Equal(repos.Repos, []string{"acme/app"}) || repos.Exhausted || repos.Next == nil || *repos.Next != "acme/app" {
		t.Fatalf("repos page: %+v (%v)", repos, err)
	}
	if err := client.Post(ctx, path+"/repos", "", api.TeamNotifyReposRequest{Since: now, Limit: 201}, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("invalid repos limit: %v", err)
	}
	var status *api.StatusError
	if err := client.Post(ctx, "/v1/github/team-notify/candidates", "", struct{}{}, nil); !errors.As(err, &status) || status.Code != http.StatusNotFound {
		t.Fatalf("unexpected route: %v", err)
	}
	route := flow.TeamRoute{Repo: "acme/app", Since: now}
	var scopedRepos flow.TeamRepos
	if err := client.Post(ctx, path+"/repos", "", api.TeamNotifyReposRequest{
		Since: now, Limit: 200, Workstreams: []string{"default"}, Carry: []string{"acme/unmapped#3", "acme/app#2"},
	}, &scopedRepos); err != nil || !scopedRepos.Exhausted || !slices.Equal(scopedRepos.Repos, []string{"acme/app"}) ||
		!slices.Equal(scopedRepos.Carry, []string{"acme/app#2"}) {
		t.Fatalf("scoped repos: %+v (%v)", scopedRepos, err)
	}
	var scopedCandidates flow.TeamCandidates
	if err := client.Post(ctx, path+"/candidates", "", api.TeamNotifyCandidatesRequest{
		Routes: []flow.TeamRoute{route, {Repo: "acme/unmapped", Since: now}}, Limit: 50, Workstreams: []string{"default"}, Carry: []string{"acme/unmapped#3"},
	}, &scopedCandidates); err != nil || !scopedCandidates.Exhausted || len(scopedCandidates.Candidates) != 2 ||
		scopedCandidates.Candidates[0].Repo != "acme/app" || scopedCandidates.Candidates[1].Repo != "acme/app" {
		t.Fatalf("scoped candidates: %+v (%v)", scopedCandidates, err)
	}
	for suffix, invalid := range map[string]any{
		"/repos":      api.TeamNotifyReposRequest{Since: now, Limit: 200, Workstreams: []string{"Bad Name"}},
		"/candidates": api.TeamNotifyCandidatesRequest{Routes: []flow.TeamRoute{route}, Limit: 50, Workstreams: []string{"Bad Name"}},
	} {
		if err := client.Post(ctx, path+suffix, "", invalid, nil); !errors.As(err, &status) || status.Code != http.StatusBadRequest || flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("%s accepted invalid workstream: %v", suffix, err)
		}
	}
	request := api.TeamNotifyCandidatesRequest{Routes: []flow.TeamRoute{route}, Carry: []string{"acme/app#2"}, Limit: 1}
	var page flow.TeamCandidates
	if err := client.Post(ctx, path+"/candidates", "", request, &page); err != nil || len(page.Candidates) != 1 || page.Candidates[0].PR != "acme/app#2" || page.Next != nil || page.Exhausted {
		t.Fatalf("carry page: %+v (%v)", page, err)
	}
	for _, invalid := range []api.TeamNotifyCandidatesRequest{
		{Limit: 1}, {Routes: []flow.TeamRoute{route}}, {Routes: request.Routes, Limit: 101},
		{Routes: []flow.TeamRoute{route, route}, Limit: 1}, {Routes: []flow.TeamRoute{{Repo: route.Repo}}, Limit: 1},
		{Routes: request.Routes, After: &flow.PRCursor{Repo: route.Repo}, Limit: 1},
		{Routes: request.Routes, Carry: make([]string, 101), Limit: 1},
	} {
		if err := client.Post(ctx, path+"/candidates", "", invalid, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid candidates: %v", err)
		}
	}
	ended := api.TeamNotifyEndedRequest{PR: "acme/app#2", State: "merged"}
	record := api.TeamNotifyRecordRequest{Notices: []flow.TeamNotice{{PR: "acme/app#1", Team: "example"}, {PR: "acme/app#2", Team: "example"}}}
	withoutActor := *client
	withoutActor.Actor = ""
	for suffix, payload := range map[string]any{"/ended": ended, "/record": record} {
		if err := withoutActor.Post(ctx, path+suffix, "", payload, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("%s accepts missing actor: %v", suffix, err)
		}
	}
	var result flow.Result
	if err := client.Post(ctx, path+"/ended", "", ended, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPREnded {
		t.Fatalf("ended: %+v (%v)", result, err)
	}
	if got := string(result.Events[0].Data); got != `{"pr":"acme/app#2","state":"merged"}` {
		t.Fatalf("legacy pr_ended changed: %s", got)
	}
	result = flow.Result{}
	if err := client.Post(ctx, path+"/ended", "", ended, &result); err != nil || len(result.Events) != 0 {
		t.Fatalf("repeat end: %+v (%v)", result, err)
	}
	for _, invalid := range [][]flow.TeamNotice{
		nil, make([]flow.TeamNotice, 101), {{PR: "acme/app#1", Team: strings.Repeat("x", 1<<20)}},
		{record.Notices[0], {PR: "acme/app#99", Team: "example"}},
	} {
		if err := client.Post(ctx, path+"/record", "", api.TeamNotifyRecordRequest{Notices: invalid}, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid record: %v", err)
		}
	}
	record.Notices = append(record.Notices, record.Notices[0])
	if err := client.Post(ctx, path+"/record", "", record, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPRNoticesRecorded || strings.Contains(string(result.Events[0].Data), "acme/app#2") || strings.Count(string(result.Events[0].Data), "acme/app#1") != 1 {
		t.Fatalf("record: %+v (%v)", result, err)
	}
	if got := string(result.Events[0].Data); got != `{"notices":[{"pr":"acme/app#1","team":"example"}]}` {
		t.Fatalf("legacy pr_notices_recorded changed: %s", got)
	}
	result = flow.Result{}
	if err := client.Post(ctx, path+"/record", "", record, &result); err != nil || len(result.Events) != 0 {
		t.Fatalf("repeat record: %+v (%v)", result, err)
	}
	page = flow.TeamCandidates{}
	if err := client.Post(ctx, path+"/candidates", "", request, &page); err != nil || len(page.Candidates) != 0 || !page.Exhausted {
		t.Fatalf("after recording: %+v (%v)", page, err)
	}
}

func TestTeamNotifyThreadPrivacy(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const repo, head, thread = "acme/app", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "example-private-thread"
	if _, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Repo: repo, HeadRepo: repo, Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	server := api.NewService()
	server.Ready(eng, storage)
	client := &api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(server), Actor: "instance"}
	const path = "/v1/team-notify"
	record := func(threadToken string, out any) error {
		payload := fmt.Sprintf(`{"stage_notices":[{"pr":"acme/app#1","team":"example","stage":"ready","key_head":"","head":%q,"thread":%s}]}`, head, threadToken)
		return client.Post(ctx, path+"/record", "", json.RawMessage(payload), out)
	}
	for _, token := range []string{`""`, `null`, `"\n"`, `"\ud800"`} {
		var status *api.StatusError
		if err := record(token, nil); !errors.As(err, &status) || status.Code != http.StatusBadRequest {
			t.Fatalf("invalid thread token %s returned %v", token, err)
		}
	}
	assertPrivate := func(surface string, body json.RawMessage, redacted bool) {
		t.Helper()
		text := string(body)
		if strings.Contains(text, thread) || strings.Contains(text, `"thread"`) || (redacted && !strings.Contains(text, `"redacted":true`)) {
			t.Fatalf("%s did not redact the thread", surface)
		}
	}
	var body json.RawMessage
	if err := record(fmt.Sprintf("%q", thread), &body); err != nil {
		t.Fatal(err)
	}
	assertPrivate("record", body, true)
	for _, endpoint := range []string{"/v1/events", "/healthz"} {
		if err := client.Get(ctx, endpoint, &body); err != nil {
			t.Fatal(err)
		}
		assertPrivate(endpoint, body, endpoint == "/v1/events")
	}
	stages := []string{"ready", "checks_green"}
	request := api.TeamNotifyCandidatesRequest{Routes: []flow.TeamRoute{{Repo: repo, Since: now, Team: "example", Stages: stages}}, Limit: 1, TeamStagesPolicy: flow.TeamStagesPolicy{Stages: stages}}
	if err := client.Post(ctx, path+"/candidates", "", request, &body); err != nil || !strings.Contains(string(body), `"thread":"`+thread+`"`) {
		t.Fatalf("routed candidate lacked the recorded thread: %v", err)
	}
	request.Routes[0].Team = "team"
	if err := client.Post(ctx, path+"/candidates", "", request, &body); err != nil {
		t.Fatal(err)
	}
	assertPrivate("another team's candidates", body, false)
}

func TestTeamNotifyStageRoutes(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const key, head = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Repo: "acme/app", HeadRepo: "acme/app", Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	server := api.NewService()
	server.Ready(eng, storage)
	const path = "/v1/team-notify"
	client := &api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(server), Actor: "instance"}
	reopen := api.TeamNotifyReopenedRequest{PR: key}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path+"/reopened", strings.NewReader(`{"pr":"acme/app#1"}`)))
	if response.Code != http.StatusForbidden {
		t.Fatalf("remote reopen returned %d", response.Code)
	}
	withoutActor := *client
	withoutActor.Actor = ""
	if err := withoutActor.Post(ctx, path+"/reopened", "", reopen, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("reopen without actor returned %v", err)
	}
	end := api.TeamNotifyEndedRequest{PR: key, State: "closed", Staged: true, Draft: true, ReachAt: now}
	if err := client.Post(ctx, path+"/ended", "", end, nil); err != nil {
		t.Fatal(err)
	}
	entry := fmt.Sprintf(`{"pr":%q,"team":"example","stage":"checks_green","key_head":%q,"head":%q}`, key, head, head)
	for _, bad := range []string{
		`{}`, `{"notices":null,"stage_notices":[` + entry + `]}`, `{"notices":[],"stage_notices":[` + entry + `]}`,
		`{"stage_notices":[` + entry + `,` + strings.Replace(entry, `"checks_green"`, `"ready"`, 1) + `]}`,
		`{"stage_notices":[` + strings.Replace(entry, `"key_head":"`+head+`",`, "", 1) + `]}`,
		`{"stage_notices":[` + strings.Replace(entry, `"head":"`+head+`"`, `"head":"invalid"`, 1) + `]}`,
	} {
		var payload map[string]any
		if err := json.Unmarshal([]byte(bad), &payload); err != nil {
			t.Fatal(err)
		}
		if err := client.Post(ctx, path+"/record", "", payload, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("bad receipt %s: %v", bad, err)
		}
	}
	var result flow.Result
	stage := flow.TeamStageNotice{TeamNotice: flow.TeamNotice{PR: key, Team: "example"}, TeamStageAck: flow.TeamStageAck{Stage: "checks_green", KeyHead: head, Head: head}}
	record := api.TeamNotifyRecordRequest{StageNotices: []flow.TeamStageNotice{stage, stage}}
	if err := client.Post(ctx, path+"/record", "", record, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPRStageNoticesRecorded || string(result.Events[0].Data) != `{"notices":[`+entry+`]}` {
		t.Fatalf("record after end: %+v (%v)", result, err)
	}
	result = flow.Result{}
	if err := client.Post(ctx, path+"/record", "", record, &result); err != nil || len(result.Events) != 0 {
		t.Fatalf("duplicate stage receipt: %+v (%v)", result, err)
	}
	if err := client.Post(ctx, path+"/reopened", "", reopen, &result); err != nil || len(result.Events) != 1 || result.Events[0].Type != flow.EvPRReopened {
		t.Fatalf("reopen: %+v (%v)", result, err)
	}
	end.Draft = false
	if err := client.Post(ctx, path+"/ended", "", end, nil); err != nil {
		t.Fatal(err)
	}
	end.State, end.ReachAt = "merged", now.Add(time.Minute)
	if err := client.Post(ctx, path+"/ended", "", end, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(ctx, path+"/reopened", "", reopen, nil); flow.CodeOf(err) != flow.CodeConflict {
		t.Fatalf("merged PR not final: %v", err)
	}
	eng.View(func(state *flow.State) {
		if pr, _ := state.RegisteredPR(key); pr.EndState != "merged" || pr.EndDraft || !pr.EndReachAt.Equal(end.ReachAt) {
			t.Fatalf("close not upgraded to merged: %+v", pr)
		}
	})
}
