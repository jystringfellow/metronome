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
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestTeamNotifyStateAPI(t *testing.T) {
	ctx := t.Context()
	storage := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Limits.Review = 100
	eng, err := flow.NewEngine(ctx, cfg, storage, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService()
	service.Ready(eng, storage)
	server := httptest.NewServer(service)
	defer server.Close()
	const path = "/v1/team-notify"
	response, err := server.Client().Get(server.URL + path + "/state")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("non-local state request: %d", response.StatusCode)
	}
	client := &api.Client{BaseURL: server.URL, HTTP: api.LocalHTTP(service), Actor: "instance"}
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	repo := "acme/" + strings.Repeat("a", 2500)
	var receipts []flow.TeamStageNotice
	for number := 1; number <= 100; number++ {
		if _, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Repo: repo, HeadRepo: repo, Number: number, Branch: fmt.Sprintf("example-%d", number), HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
			t.Fatal(err)
		}
		receipts = append(receipts, flow.TeamStageNotice{TeamNotice: flow.TeamNotice{PR: fmt.Sprintf("%s#%d", repo, number), Team: "example"}, TeamStageAck: flow.TeamStageAck{Stage: "ready", Head: head}, Thread: strings.Repeat("<", 512)})
	}
	state := strings.Repeat("<", flow.MaxTeamNoticeState)
	request := api.TeamNotifyRecordRequest{StageNotices: receipts, State: &state}
	encodedReceipts, err := json.Marshal(receipts)
	if err != nil || len(encodedReceipts) <= 512<<10 {
		t.Fatal("receipt fixture too small")
	}
	for _, token := range []string{`null`, `"\ud800"`, `"\udc00"`, `"\u0000"`, `123`, `true`, `{}`, `[]`, `"` + strings.Repeat("a", flow.MaxTeamNoticeState+1) + `"`} {
		payload := json.RawMessage(fmt.Sprintf(`{"stage_notices":%s,"state":%s}`, encodedReceipts, token))
		if err := client.Post(ctx, path+"/record", "", payload, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid state accepted: %v", err)
		}
	}
	for _, payload := range []string{
		fmt.Sprintf(`{"stage_notices":%s,"state":"ok","unknown":true}`, encodedReceipts),
		fmt.Sprintf(`{"stage_notices":[{"pr":%q,"team":"example","stage":"ready","head":%q,"unknown":true}],"state":"ok"}`, receipts[0].PR, head),
		fmt.Sprintf(`{"notices":[{"pr":%q,"team":"example","unknown":true}],"state":"ok"}`, receipts[0].PR),
	} {
		if err := client.Post(ctx, path+"/record", "", json.RawMessage(payload), nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("unknown field accepted: %v", err)
		}
	}
	invalid := fmt.Sprintf("{\"stage_notices\":%s,\"state\":\"\xff\"}", encodedReceipts)
	rawRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path+"/record", strings.NewReader(invalid))
	if err != nil {
		t.Fatal(err)
	}
	rawRequest.Header.Set(api.HeaderActor, "instance")
	response, err = client.HTTP.Do(rawRequest)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatal("invalid UTF-8 accepted")
	}
	var result flow.Result
	if err := client.Post(ctx, path+"/record", "", request, &result); err != nil || len(result.Events) != 2 || result.Events[1].Type != flow.EvTeamNoticeStateUpdated || string(result.Events[1].Data) != `{"redacted":true}` {
		t.Fatalf("large record failed or was not redacted: %v", err)
	}
	checkReceipts := func(event flow.Event) {
		t.Helper()
		var payload struct {
			Notices  []flow.TeamStageNotice `json:"notices"`
			Redacted bool                   `json:"redacted"`
		}
		if event.Type != flow.EvPRStageNoticesRecorded || json.Unmarshal(event.Data, &payload) != nil || len(payload.Notices) != len(receipts) || !payload.Redacted || strings.Contains(string(event.Data), `"thread"`) {
			t.Fatal("receipt event not redacted")
		}
	}
	checkReceipts(result.Events[0])
	stages := []string{"ready", "checks_green"}
	projected := map[string]bool{}
	var cursor *flow.PRCursor
	for {
		page, err := eng.TeamNotifyCandidates([]flow.TeamRoute{{Repo: repo, Team: "example", Since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Stages: stages}}, cursor, nil, nil, 100, flow.TeamStagesPolicy{Stages: stages})
		if err != nil {
			t.Fatal(err)
		}
		for _, candidate := range page.Candidates {
			if len(candidate.Acks) != 1 || candidate.Acks[0].Stage != "ready" || candidate.Thread != receipts[0].Thread || projected[candidate.PR] {
				t.Fatal("receipt or thread missing in projection")
			}
			projected[candidate.PR] = true
		}
		if page.Exhausted {
			break
		}
		if page.Next == nil || len(page.Candidates) == 0 {
			t.Fatal("projection did not advance")
		}
		cursor = page.Next
	}
	if len(projected) != len(receipts) {
		t.Fatal("incomplete receipt projection")
	}
	var saved api.TeamNotifyStateResponse
	if err := client.Get(ctx, path+"/state", &saved); err != nil || saved.State != state {
		t.Fatalf("state read failed: %v", err)
	}
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil || len(events) == 0 || string(events[len(events)-1].Data) != `{"redacted":true}` {
		t.Fatalf("state event is not redacted: %v", err)
	}
	checkReceipts(events[len(events)-2])
	stored, err := storage.Load(ctx)
	if err != nil || len(stored) == 0 {
		t.Fatal(err)
	}
	var raw api.TeamNotifyStateResponse
	if err := json.Unmarshal(stored[len(stored)-1].Data, &raw); err != nil || raw.State != state {
		t.Fatal("raw state event not retained")
	}
	var rawReceipts struct {
		Notices []flow.TeamStageNotice `json:"notices"`
	}
	if err := json.Unmarshal(stored[len(stored)-2].Data, &rawReceipts); err != nil || !slices.Equal(rawReceipts.Notices, receipts) {
		t.Fatal("raw receipts or threads not retained")
	}
	for _, route := range []struct {
		path string
		size int
		body string
	}{{path + "/record", (1 << 20) + 6*flow.MaxTeamNoticeState + (1 << 10), fmt.Sprintf(`{"stage_notices":%s}`, encodedReceipts)}, {path + "/repos", 1 << 20, `{"since":"2026-01-01T00:00:00Z","limit":1}`}} {
		for _, extra := range []int{0, 1} {
			body := route.body + strings.Repeat(" ", route.size+extra-len(route.body))
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+route.path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(api.HeaderActor, "instance")
			response, err := client.HTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			want := http.StatusOK
			if extra == 1 {
				want = http.StatusBadRequest
			}
			if response.StatusCode != want {
				t.Fatalf("%s body size %d: got %d want %d", route.path, len(body), response.StatusCode, want)
			}
		}
	}
	if err := client.Get(ctx, path+"/state", &saved); err != nil || saved.State != state {
		t.Fatal("omitted state did not preserve value")
	}
	clear := ""
	if err := client.Post(ctx, path+"/record", "", api.TeamNotifyRecordRequest{Notices: []flow.TeamNotice{receipts[0].TeamNotice}, State: &clear}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Get(ctx, path+"/state", &saved); err != nil || saved.State != "" {
		t.Fatal("legacy state clear failed")
	}
}

func TestTeamNotifyUnroutableReplay(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, operatedConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SetWorkstreamLimits(ctx, "operator", "", "default", flow.PartialLimits{Review: new(30)}); err != nil {
		t.Fatal(err)
	}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var observations []flow.PRRouteObservation
	for number := 1; number <= 25; number++ {
		key := fmt.Sprintf("acme/app#%d", number)
		if _, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Workstream: "default", Repo: "acme/app", HeadRepo: "acme/app", Number: number, Branch: fmt.Sprintf("example-%d", number), HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
			t.Fatal(err)
		}
		observations = append(observations, flow.PRRouteObservation{PR: key, Head: head, Base: base, State: "open", Routed: &flow.PRRouted{PR: key, Head: head, Base: base, Teams: []string{}, Unroutable: &flow.PRUnroutable{Reason: "private reason"}}})
	}
	if _, err := eng.ObservePRRoutes(ctx, "instance", observations); err != nil {
		t.Fatal(err)
	}
	seq := eng.LastSeq()
	if _, err := eng.ObservePRRoutes(ctx, "instance", observations); err != nil || eng.LastSeq() != seq {
		t.Fatalf("duplicate markers: %v", err)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			eng, err = flow.NewEngine(ctx, operatedConfig(), storage, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
		}
		service := api.NewService()
		service.TeamNotifyScope(now, []string{"default"})
		service.Health(supervise.NewHealth(nil, func(text string) string { return strings.ReplaceAll(text, "private", "[redacted]") }))
		service.Ready(eng, storage)
		client := &api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(service), Actor: "instance"}
		const path = "/v1/team-notify/unroutable"
		var page flow.TeamUnroutablePage
		if err := client.Get(ctx, path+"?limit=20", &page); err != nil || page.Count != 25 || len(page.PRs) != 20 || page.Exhausted || page.Next == nil || page.Next.Number != 20 || page.PRs[0].Reason != "[redacted] reason" {
			t.Fatalf("preview: %+v (%v)", page, err)
		}
		if err := client.Get(ctx, path+"?after=acme%2Fapp%2320", &page); err != nil || len(page.PRs) != 5 || !page.Exhausted || page.PRs[0].PR != "acme/app#21" {
			t.Fatalf("overflow: %+v (%v)", page, err)
		}
		for _, query := range []string{"limit=0", "limit=101", "limit=no", "after=invalid", "after=Acme%2Fapp%231", "after=acme%2Fapp%2301"} {
			if err := client.Get(ctx, path+"?"+query, &page); flow.CodeOf(err) != flow.CodeInvalid {
				t.Fatalf("accepted %s: %v", query, err)
			}
		}
	}
}

func TestTeamNotifyUnroutableBoardAuth(t *testing.T) {
	fixture := newBoardFixture(t, false)
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if _, err := fixture.eng.AdoptPR(t.Context(), "operator", "", flow.Adoption{Repo: "acme/app", HeadRepo: "acme/app", Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.eng.ObservePRRoutes(t.Context(), "operator", []flow.PRRouteObservation{{PR: "acme/app#1", Head: head, Base: base, State: "open", Routed: &flow.PRRouted{PR: "acme/app#1", Head: head, Base: base, Teams: []string{}, Unroutable: &flow.PRUnroutable{Reason: "No owner"}}}}); err != nil {
		t.Fatal(err)
	}
	service := fixture.backend.Load()
	scope := []string{"default"}
	service.TeamNotifyScope(time.Time{}, scope)
	scope[0] = "excluded" // The service owns its scope rather than retaining caller storage.
	cookie := fixture.signIn("operator", "operator-sub", time.Hour)
	const path = "/v1/team-notify/unroutable"
	for _, call := range []boardRequest{
		{method: "GET", path: path, authorization: "Bearer " + fixture.token("pat", "pat-sub", time.Hour)},
		{method: "GET", path: path, cookies: []*http.Cookie{cookie}},
	} {
		response := fixture.request(call)
		var page flow.TeamUnroutablePage
		if response.status != http.StatusOK || json.Unmarshal(response.data, &page) != nil || page.Count != 1 || page.PRs[0].Reason != "No owner" || page.PRs[0].Head != head || page.PRs[0].Base != base {
			t.Fatalf("authenticated page: status=%d body=%s", response.status, response.data)
		}
	}
	if got := fixture.request(boardRequest{method: "GET", path: path}); got.status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", got.status)
	}
	fixture.options.AnonymousReads = true
	fixture.use(fixture.options, false)
	fixture.backend.Load().TeamNotifyScope(time.Time{}, []string{"default"})
	if got := fixture.request(boardRequest{method: "GET", path: path}); got.status != http.StatusOK || !strings.Contains(string(got.data), "No owner") {
		t.Fatalf("anonymous page: status=%d body=%s", got.status, got.data)
	}
}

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
	for _, suffix := range []string{"/repos", "/candidates", "/ended", "/record", "/observe"} {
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

func TestTeamNotifyPathObservation(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const key, head, base = "acme/app#1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := eng.AdoptPR(ctx, "instance", "", flow.Adoption{Workstream: "default", Repo: "acme/app", HeadRepo: "acme/app", Number: 1, Branch: "example", HeadSHA: head, Author: "pat", Title: "Example"}); err != nil {
		t.Fatal(err)
	}
	service := api.NewService()
	service.Ready(eng, storage)
	client := &api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(service), Actor: "instance"}
	obs := flow.PRRouteObservation{PR: key, Head: head, Base: base, State: "open", Routed: &flow.PRRouted{PR: key, Head: head, Base: base, Teams: []string{"other", "example"}}}
	closing := obs
	closing.State = "closed"
	bad := obs
	bad.PR = "acme/app#2"
	const observe = "/v1/team-notify/observe"
	for _, invalid := range []any{
		api.TeamNotifyObserveRequest{Observations: []flow.PRRouteObservation{closing, bad}},
		api.TeamNotifyObserveRequest{Observations: []flow.PRRouteObservation{obs, obs}},
		api.TeamNotifyObserveRequest{Observations: make([]flow.PRRouteObservation, 101)},
		json.RawMessage(`{"observations":[{"pr_routed":{"paths":["private"]}}]}`),
	} {
		if err := client.Post(ctx, observe, "", invalid, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("invalid observation accepted: %v", err)
		}
	}
	for range 2 {
		if err := client.Post(ctx, observe, "", api.TeamNotifyObserveRequest{Observations: []flow.PRRouteObservation{obs}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	events, err := storage.Load(ctx)
	if err != nil || len(events) == 0 {
		t.Fatalf("events: %v (%v)", events, err)
	}
	count := 0
	for _, event := range events {
		if event.Type == flow.EvPREnded {
			t.Fatal("valid close from an invalid batch was committed")
		}
		if event.Type == flow.EvPRRouted {
			count++
			want := fmt.Sprintf(`{"pr":%q,"head":%q,"base":%q,"teams":["example","other"]}`, key, head, base)
			if string(event.Data) != want {
				t.Fatalf("unexpected marker: %s", event.Data)
			}
		}
	}
	if count != 1 {
		t.Fatalf("want one marker despite invalid/repeated records, got %d", count)
	}
	repos := []string{"acme/app"}
	var page flow.TeamCandidates
	policy := flow.TeamStagesPolicy{RoutePaths: true, Stages: []string{"ready"}}
	request := api.TeamNotifyCandidatesRequest{Repos: &repos, Since: now, TeamStagesPolicy: policy, Limit: 1}
	const candidates = "/v1/team-notify/candidates"
	if err := client.Post(ctx, candidates, "", request, &page); err != nil || len(page.Candidates) != 1 || !page.Candidates[0].Routed.Matches(head, base) {
		t.Fatalf("asked repo without a route: %+v (%v)", page, err)
	}
	fresh := request
	fresh.Since = now.Add(time.Nanosecond)
	if err := client.Post(ctx, candidates, "", fresh, &page); err != nil || len(page.Candidates) != 0 {
		t.Fatalf("fresh candidates ignored the discovery floor: %+v (%v)", page, err)
	}
	noRepos := []string{}
	carry := request
	carry.Repos, carry.Carry = &noRepos, []string{key}
	if err := client.Post(ctx, candidates, "", carry, &page); err != nil || len(page.Candidates) != 0 {
		t.Fatalf("unasked carry became a candidate: %+v (%v)", page, err)
	}
	carry.CarryRepos = repos
	page = flow.TeamCandidates{}
	if err := client.Post(ctx, candidates, "", carry, &page); err != nil || len(page.Candidates) != 1 || page.Next != nil {
		t.Fatalf("asked carry did not stay separate from fresh pagination: %+v (%v)", page, err)
	}
	carry.Since = now.Add(time.Nanosecond)
	if err := client.Post(ctx, candidates, "", carry, &page); err != nil || len(page.Candidates) != 0 {
		t.Fatalf("carry ignored the discovery floor: %+v (%v)", page, err)
	}
	carry.Since, carry.Carry = now, nil
	if err := client.Post(ctx, candidates, "", carry, &page); err != nil || len(page.Candidates) != 0 {
		t.Fatalf("carry-only repo supplied fresh work: %+v (%v)", page, err)
	}
	request.Routes = []flow.TeamRoute{{Repo: "acme/app", Since: now}}
	if err := client.Post(ctx, candidates, "", request, nil); flow.CodeOf(err) != flow.CodeInvalid {
		t.Fatalf("accepted both route and allowlist: %v", err)
	}
	for _, request := range []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"repos":["acme/app"],"routes":null,"since":%q,"route_paths":true,"stages":["ready"]}`, now.Format(time.RFC3339Nano))),
		json.RawMessage(fmt.Sprintf(`{"repos":null,"routes":[{"repo":"acme/app","since":%q}]}`, now.Format(time.RFC3339Nano))),
	} {
		if err := client.Post(ctx, candidates, "", request, nil); flow.CodeOf(err) != flow.CodeInvalid {
			t.Fatalf("accepted mixed route and allowlist with an explicit null: %v", err)
		}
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
