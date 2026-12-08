package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestRepoRenameAPI(t *testing.T) {
	storage := store.NewMemory()
	cfg := operatedConfig()
	cfg.Operators = append(cfg.Operators, "other-operator")
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := boardRequireResult(t)
	ok(eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
	ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{
		{Ref: "acme/app#1", Title: "Work", Owner: "pat"},
		{Ref: "taken/app#2", Title: "Other", Owner: "pat"},
	}))
	post := func(actor, key, body string, want int) flow.Result {
		t.Helper()
		before := eng.LastSeq()
		req := httptest.NewRequest("POST", "/v1/repos/rename", strings.NewReader(body))
		req.Header.Set(api.HeaderActor, actor)
		req.Header.Set(api.HeaderRequestID, key)
		rec := httptest.NewRecorder()
		api.Handler(eng).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d, want %d: %s", body, rec.Code, want, rec.Body)
		}
		if want != 200 && eng.LastSeq() != before {
			t.Fatal("rejected rename wrote events")
		}
		var result flow.Result
		if want == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	const body = `{"from":"acme/app","to":"beta/newapp"}`
	post("pat", "", body, 403)
	for _, invalid := range []string{
		`{`, `{}`, `{"from":"acme/app"}`, `{"from":"acme/app","to":"beta"}`,
		`{"from":"acme/app","to":"ACME/APP"}`, `{"from":"acme/app","to":"beta/newapp","extra":true}`,
		body + ` {}`, `{"from":"acme/app","to":"beta/` + string([]byte{255}) + `"}`,
	} {
		post("operator", "", invalid, 400)
	}
	post("operator", "", `{"from":"acme/app","to":"taken/app"}`, 409)
	post("operator", "", `{"from":"unknown/app","to":"beta/newapp"}`, 409)
	first := post("operator", "transfer", body, 200)
	if len(first.Events) != 1 || first.Events[0].Type != flow.EvRepoRenamed || string(first.Events[0].Data) != body {
		t.Fatal(first)
	}
	seq := eng.LastSeq()
	if retry := post("operator", "transfer", body, 200); !retry.Duplicate || eng.LastSeq() != seq {
		t.Fatal(retry)
	}
	post("other-operator", "transfer", body, 409)
	post("operator", "transfer", `{"from":"beta/newapp","to":"next/app"}`, 409)
	post("operator", "", body, 409)
	post("operator", "", `{"from":"beta/newapp","to":"acme/app"}`, 409)
	eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	if retry := post("operator", "transfer", body, 200); !retry.Duplicate || eng.LastSeq() != seq {
		t.Fatal(retry)
	}
	eng.View(func(st *flow.State) {
		if st.Items["I1"].Ref != "beta/newapp#1" || st.CanonicalRepo("ACME/APP") != "beta/newapp" {
			t.Fatal(st.Items["I1"])
		}
	})
	post("operator", "chain", `{"from":"beta/newapp","to":"next/app"}`, 200)
	eng.View(func(st *flow.State) {
		if st.CanonicalRepo("acme/app") != "next/app" {
			t.Fatal("forward chain lost")
		}
	})
}

func TestRepoRenameCredentials(t *testing.T) {
	f := newBoardFixture(t, false)
	cookie := f.signIn("operator", "operator-id", time.Hour)
	call := f.marked("/v1/repos/rename", cookie)
	call.body = `{"from":"acme/app","to":"beta/newapp"}`
	before := f.eng.LastSeq()
	f.request(call).check(t, 403)
	if f.eng.LastSeq() != before {
		t.Fatal("board session wrote rename")
	}

	eng, storage := boardEngine(t)
	ok := boardRequireResult(t)
	ok(eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "acme/app#1", Title: "Work", Owner: "operator"}}))
	claim, err := eng.ClaimPlan(t.Context(), "operator", "", "runner", "", "I1")
	if err != nil {
		t.Fatal(err)
	}
	for _, anonymous := range []bool{false, true} {
		svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{}, AnonymousReads: anonymous})
		svc.Ready(eng, storage)
		for _, token := range []string{"", claim.RunToken} {
			before := eng.LastSeq()
			req := httptest.NewRequest("POST", "/v1/repos/rename", strings.NewReader(call.body))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, req)
			want := http.StatusUnauthorized
			if token != "" {
				want = http.StatusForbidden
			}
			if rec.Code != want || eng.LastSeq() != before {
				t.Fatal(rec.Code, rec.Body.String())
			}
		}
	}
}

func TestRepoRenameReviewReadCanonicalGeneration(t *testing.T) {
	eng, _ := humanReviewFixture(t)
	svc := api.NewService()
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(svc)}
	req := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	if err := client.Post(t.Context(), "/v1/repos/rename", "rename", api.RepoRenameRequest{From: req.Repo, To: "beta/newapp"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"acme/app", "BETA/NewApp"} {
		req.Repo = repo
		req.Parts = []api.ReviewReadPart{{Part: "activity.comments", Read: 1, Total: 2, Reason: "not reached", ObservedAt: req.HeadSeenAt}}
		if err := client.Post(t.Context(), reviewReadPath, "", req, nil); err != nil {
			t.Fatal(err)
		}
		note := getReviewReadBoard(t, client).ReviewReads[req.SliceID]
		if note.Repo != "beta/newapp" || len(note.Parts) != 1 {
			t.Fatal(note)
		}
	}
	for _, change := range []func(*api.ReviewReadRequest){
		func(r *api.ReviewReadRequest) { r.Repo = "other/app" },
		func(r *api.ReviewReadRequest) { r.Number++ },
		func(r *api.ReviewReadRequest) { r.HeadSHA = "stale" },
		func(r *api.ReviewReadRequest) { r.HeadSeenAt = r.HeadSeenAt.Add(-time.Second) },
	} {
		before := getReviewReadBoard(t, client).ReviewReads[req.SliceID]
		stale := req
		change(&stale)
		if err := client.Post(t.Context(), reviewReadPath, "", stale, nil); flow.CodeOf(err) != flow.CodeConflict {
			t.Fatal(err)
		}
		if after := getReviewReadBoard(t, client).ReviewReads[req.SliceID]; !reflect.DeepEqual(before, after) {
			t.Fatal("rejected generation changed coverage", before, after)
		}
	}
	req.Parts = []api.ReviewReadPart{{Part: "activity.comments", Complete: true, ObservedAt: req.HeadSeenAt.Add(time.Second)}}
	if err := client.Post(t.Context(), reviewReadPath, "", req, nil); err != nil {
		t.Fatal(err)
	}
	if len(getReviewReadBoard(t, client).ReviewReads) != 0 {
		t.Fatal("completion did not clear note")
	}
}

func TestRepoRenameDestinationPRRecordedBeforeRename(t *testing.T) {
	eng, _ := boardEngine(t)
	client := &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(eng))}
	items := []flow.BacklogItem{{Ref: "acme/app#1", Title: "Work", Owner: "operator"}}
	intake := func() {
		t.Helper()
		if err := client.Post(t.Context(), "/v1/backlog/intake", "", api.IntakeRequest{Workstream: "default", Items: &items}, nil); err != nil {
			t.Fatal(err)
		}
	}
	intake()
	seq := eng.LastSeq()
	items[0].PRs = []string{"beta/newapp#7"}
	intake()
	updated := false
	for _, ev := range eng.EventsAfter(seq, 0) {
		if ev.Type == flow.EvItemUpdated {
			updated = true
		}
	}
	if !updated {
		t.Fatal("destination PR was not recorded through item_updated")
	}
	var before flow.Item
	eng.View(func(st *flow.State) { before = *st.Items["I1"] })
	seq = eng.LastSeq()
	err := client.Post(t.Context(), "/v1/repos/rename", "transfer", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil)
	if flow.CodeOf(err) != flow.CodeConflict || !strings.Contains(err.Error(), "destination repository is already followed") {
		t.Fatal(err)
	}
	if eng.LastSeq() != seq {
		t.Fatal("rejected rename wrote events")
	}
	eng.View(func(st *flow.State) {
		if !reflect.DeepEqual(before, *st.Items["I1"]) || st.Items["I1"].Ref != "acme/app#1" || !reflect.DeepEqual(st.Items["I1"].PRs, []string{"beta/newapp#7"}) || st.CanonicalRepo("acme/app") != "acme/app" {
			t.Fatal(st.Items["I1"])
		}
	})
}
