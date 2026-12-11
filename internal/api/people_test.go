package api_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func newPeopleFixture(t *testing.T, setup func(*flow.Config)) (*boardFixture, func(flow.Result, error) flow.Result) {
	t.Helper()
	f := newBoardFixture(t, false)
	f.cfg.SignIn = true
	if setup != nil {
		setup(&f.cfg)
	}
	var err error
	if f.eng, err = flow.NewEngine(t.Context(), f.cfg, f.storage, f.now); err != nil {
		t.Fatal(err)
	}
	ok := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	ok(f.eng.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"pat"}}))
	ok(f.eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
	f.options.BoardSignIn = "anyone"
	f.use(f.options, false)
	return f, ok
}

func (f *boardFixture) people(name string) (owners, collaborators []string) {
	f.eng.View(func(st *flow.State) {
		owners = slices.Clone(st.Workstreams[name].Owners)
		collaborators = st.ActiveCollaborators(f.eng.Config(), name)
	})
	slices.Sort(owners)
	return owners, collaborators
}

func TestBoardSessionRoleChanges(t *testing.T) {
	f, _ := newPeopleFixture(t, nil)
	pat := f.signIn("pat", "pat-sub", time.Hour)
	sam := f.signIn("sam", "sam-sub", time.Hour)
	kim := f.signIn("kim", "kim-sub", time.Hour)
	operator := f.signIn("operator", "operator-sub", time.Hour)
	post := func(cookie *http.Cookie, path, actor string, status int, message string, events ...string) {
		t.Helper()
		before := f.eng.LastSeq()
		request := f.marked("/v1/workstreams/default/" + path)
		if cookie != nil {
			request.cookies = []*http.Cookie{cookie}
		}
		request.body = `{"actor":"` + actor + `"}`
		response := f.request(request)
		if response.status != status || !strings.Contains(string(response.data), message) {
			t.Fatalf("POST %s %s: status %d, want %d with %q: %s", path, actor, response.status, status, message, response.data)
		}
		got := []string{}
		for _, event := range f.eng.EventsAfter(before, 0) {
			got = append(got, event.Type)
		}
		if !slices.Equal(got, append([]string{}, events...)) {
			t.Fatalf("POST %s %s: events %v, want %v", path, actor, got, events)
		}
	}
	const refusal = "workstream management requires an owner or operator"

	for name, cookie := range map[string]*http.Cookie{"collaborator": sam, "no role": kim} {
		t.Run(name+" cannot change roles", func(t *testing.T) {
			post(cookie, "owners/add", "sam", 403, refusal)
			post(cookie, "owners/add", "kim", 403, refusal)
			post(cookie, "owners/remove", "pat", 403, refusal)
			post(cookie, "collaborators/add", "kim", 403, refusal)
			post(cookie, "collaborators/remove", "sam", 403, refusal)
		})
	}
	post(nil, "owners/add", "kim", 401, "sign-in required")

	t.Run("last owner", func(t *testing.T) {
		post(pat, "owners/remove", "pat", 409, flow.LastOwnerRefusal)
		post(operator, "owners/remove", "pat", 409, flow.LastOwnerRefusal)
	})

	t.Run("owner promotes and demotes", func(t *testing.T) {
		post(pat, "owners/add", "sam", 200, "", flow.EvOwnerAdded)
		post(pat, "collaborators/remove", "sam", 200, "", flow.EvCollaboratorRemoved)
		if owners, collaborators := f.people("default"); !slices.Equal(owners, []string{"pat", "sam"}) || len(collaborators) != 0 {
			t.Fatalf("after promotion owners %v collaborators %v", owners, collaborators)
		}
		post(pat, "collaborators/add", "pat", 200, "", flow.EvCollaboratorAdded)
		post(pat, "owners/remove", "pat", 200, "", flow.EvOwnerRemoved)
		if owners, collaborators := f.people("default"); !slices.Equal(owners, []string{"sam"}) || !slices.Equal(collaborators, []string{"pat"}) {
			t.Fatalf("after demotion owners %v collaborators %v", owners, collaborators)
		}
		post(pat, "owners/add", "pat", 403, refusal)
	})

	t.Run("operator changes roles without changing operators", func(t *testing.T) {
		post(operator, "owners/remove", "sam", 409, flow.LastOwnerRefusal)
		post(operator, "owners/add", "pat", 200, "", flow.EvOwnerAdded)
		post(operator, "collaborators/remove", "pat", 200, "", flow.EvCollaboratorRemoved)
		post(operator, "owners/add", "operator", 200, "", flow.EvOwnerAdded)
		post(operator, "owners/remove", "operator", 200, "", flow.EvOwnerRemoved)
		if operators := f.eng.Config().Operators; !slices.Equal(operators, []string{"operator"}) {
			t.Fatalf("operators changed to %v", operators)
		}
		for actor, cookie := range map[string]*http.Cookie{"operator": operator, "pat": pat} {
			identity := boardDecode[api.Identity](t, f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{cookie}}))
			if identity.Operator != (actor == "operator") {
				t.Fatalf("%s whoami operator = %t", actor, identity.Operator)
			}
		}
	})

	t.Run("bearer removal keeps its rules", func(t *testing.T) {
		bearer := "Bearer " + f.token("operator", "operator-sub", time.Hour)
		for _, owner := range []string{"pat", "sam"} {
			response := f.request(boardRequest{method: http.MethodPost, path: "/v1/workstreams/default/owners/remove", authorization: bearer, body: `{"actor":"` + owner + `"}`})
			response.check(t, 200)
		}
		if owners, _ := f.people("default"); len(owners) != 0 {
			t.Fatalf("bearer could not remove every owner: %v", owners)
		}
	})
}

func TestBoardSessionOwnerAddIdentityRules(t *testing.T) {
	f, ok := newPeopleFixture(t, func(cfg *flow.Config) {
		cfg.ServiceActors = map[string]bool{"intake": true}
		cfg.SafeIdentity = func(actor string) bool { return !strings.Contains(actor, "opaque-example") }
	})
	ok(f.eng.CreateWorkstream(t.Context(), "operator", "", "other", flow.PartialLimits{}))
	ok(f.eng.SetRunAs(t.Context(), "operator", "", "other", "runner-bot"))
	pat := f.signIn("pat", "pat-sub", time.Hour)
	post := func(path, actor string) boardResponse {
		t.Helper()
		request := f.marked("/v1/workstreams/default/"+path, pat)
		request.body = `{"actor":"` + actor + `"}`
		return f.request(request)
	}
	for actor, refusal := range map[string]string{
		"intake":           "cannot add collaborator: reserved service identity",
		"runner-bot":       "cannot add collaborator: used as a workstream run_as identity",
		"opaque-example-1": "invalid collaborator identity",
	} {
		t.Run(actor, func(t *testing.T) {
			before := f.eng.LastSeq()
			collaborator := post("collaborators/add", actor)
			owner := post("owners/add", actor)
			for path, response := range map[string]boardResponse{"collaborators/add": collaborator, "owners/add": owner} {
				if response.status != http.StatusBadRequest || !strings.Contains(string(response.data), refusal) {
					t.Fatalf("POST %s %s: status %d, want 400 with %q: %s", path, actor, response.status, refusal, response.data)
				}
			}
			if events := f.eng.EventsAfter(before, 0); len(events) != 0 {
				t.Fatalf("refused adds emitted %+v", events)
			}
			if owners, _ := f.people("default"); slices.Contains(owners, actor) {
				t.Fatalf("board added %s as an owner: %v", actor, owners)
			}
		})
	}

	t.Run("bearer owner add keeps its rules", func(t *testing.T) {
		bearer := "Bearer " + f.token("operator", "operator-sub", time.Hour)
		response := f.request(boardRequest{method: http.MethodPost, path: "/v1/workstreams/default/owners/add", authorization: bearer, body: `{"actor":"intake"}`})
		response.check(t, 200)
		if owners, _ := f.people("default"); !slices.Contains(owners, "intake") {
			t.Fatalf("bearer owner add changed behaviour: %v", owners)
		}
	})
}

func TestPeopleSuggestions(t *testing.T) {
	f, ok := newPeopleFixture(t, func(cfg *flow.Config) {
		cfg.ServiceActors = map[string]bool{"service": true}
		cfg.Members = map[string][]string{"other": {"service", "morgan"}}
	})
	ok(f.eng.CreateWorkstream(t.Context(), "alex", "", "other", flow.PartialLimits{}))
	ok(f.eng.AddCollaborator(t.Context(), "alex", "", "other", "lee"))
	ok(f.eng.AddCollaborator(t.Context(), "alex", "", "other", "alana"))
	ok(f.eng.SetRunAs(t.Context(), "operator", "", "other", "deploy-bot"))
	ok(f.eng.SyncBacklog(t.Context(), "pat", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}))
	claim := ok(f.eng.ClaimPlan(t.Context(), "pat", "", "runner", "default", "I1"))
	pat := f.signIn("pat", "pat-sub", time.Hour)
	sam := f.signIn("sam", "sam-sub", time.Hour)
	kim := f.signIn("kim", "kim-sub", time.Hour)
	operator := f.signIn("operator", "operator-sub", time.Hour)
	suggest := func(cookie *http.Cookie, query string, status int, message string) []string {
		t.Helper()
		request := boardRequest{method: "GET", path: "/v1/workstreams/default/people/suggestions?q=" + url.QueryEscape(query)}
		if cookie != nil {
			request.cookies = []*http.Cookie{cookie}
		}
		response := f.request(request)
		if response.status != status || !strings.Contains(string(response.data), message) {
			t.Fatalf("suggestions %q: status %d, want %d with %q: %s", query, response.status, status, message, response.data)
		}
		if status != 200 {
			return nil
		}
		if response.header.Get("Cache-Control") != "no-store" {
			t.Fatal("suggestions are cacheable")
		}
		return boardDecode[api.PeopleSuggestionsResponse](t, response).People
	}

	all := suggest(pat, "", 200, "")
	if want := []string{"alana", "alex", "lee", "morgan", "operator"}; !slices.Equal(all, want) {
		t.Fatalf("suggestions %v, want %v", all, want)
	}
	for query, want := range map[string][]string{"a": {"alana", "alex", "morgan", "operator"}, "o": {"operator", "morgan"}, "al": {"alana", "alex"}, "ale": {"alex"}, "ALE": {"alex"}, "zz": {}} {
		if got := suggest(operator, query, 200, ""); !slices.Equal(got, want) {
			t.Fatalf("suggestions %q = %v, want %v", query, got, want)
		}
	}

	visible := map[string]bool{}
	for _, event := range boardDecode[[]flow.Event](t, f.request(boardRequest{method: "GET", path: "/v1/events", cookies: []*http.Cookie{pat}})) {
		visible[event.Actor] = true
	}
	for _, view := range boardDecode[[]flow.WorkstreamView](t, f.request(boardRequest{method: "GET", path: "/v1/workstreams", cookies: []*http.Cookie{pat}})) {
		for _, actor := range view.Owners {
			visible[actor] = true
		}
		for _, actor := range view.Collaborators {
			visible[actor] = true
		}
		for _, member := range view.Members {
			visible[member.Actor] = true
		}
	}
	for _, actor := range all {
		if !visible[actor] {
			t.Fatalf("suggested %s, whom the caller cannot otherwise see", actor)
		}
	}

	suggest(sam, "", 403, "people suggestions require an owner or operator")
	suggest(kim, "", 403, "people suggestions require an owner or operator")
	suggest(nil, "", 401, "sign-in required")
	suggest(pat, strings.Repeat("a", 255), 400, "people query is too long")
	f.request(boardRequest{method: "GET", path: "/v1/workstreams/missing/people/suggestions", cookies: []*http.Cookie{pat}}).check(t, 404)

	before := f.eng.LastSeq()
	runToken := f.request(boardRequest{method: "GET", path: "/v1/workstreams/default/people/suggestions", authorization: "Bearer " + claim.RunToken})
	if runToken.status != 403 || !strings.Contains(string(runToken.data), "run token") {
		t.Fatalf("run token: %d %s", runToken.status, runToken.data)
	}
	bearer := "Bearer " + f.token("pat", "pat-sub", time.Hour)
	f.request(boardRequest{method: "GET", path: "/v1/workstreams/default/people/suggestions?q=lee", authorization: bearer}).check(t, 200)
	f.request(boardRequest{method: http.MethodPost, path: "/v1/workstreams/default/people/suggestions", authorization: bearer, body: `{}`}).check(t, 405)
	boardWrite := f.marked("/v1/workstreams/default/people/suggestions", pat)
	boardWrite.body = `{}`
	f.request(boardWrite).check(t, 403)
	if f.eng.LastSeq() != before {
		t.Fatal("suggestion reads wrote events")
	}
}
