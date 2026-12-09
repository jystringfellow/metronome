package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

type skillAccessStore struct {
	*store.Memory
	reads  int
	broken bool
}

func (s *skillAccessStore) VerifiedSkillArchive(ctx context.Context, digest string) ([]byte, error) {
	s.reads++
	if s.broken {
		return nil, errors.New("private storage diagnostic")
	}
	return s.Memory.VerifiedSkillArchive(ctx, digest)
}

func TestRunSkillArchiveAccessAndRelease(t *testing.T) {
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed guidance")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	storage := &skillAccessStore{Memory: store.NewMemory()}
	if err := storage.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
		t.Fatal(err)
	}
	policy := instance.Config{SkillSources: []instance.SkillSource{{Repo: "acme/skills", URL: "https://example.com/acme/skills.git"}}, Skills: []instance.SkillEntry{{Name: "review", Repo: "acme/skills", Path: "review", Commit: strings.Repeat("a", 40), Digest: blob.Digest}}, Workstreams: []instance.Workstream{{Name: "default", Dispatch: []instance.Dispatcher{{Name: "build", Skill: "review"}}}}}
	cfg := operatedConfig()
	cfg.SignIn = true
	cfg.Skills = policy
	cfg.SafeIdentity = func(s string) bool { return !strings.Contains(s, "configured-sentinel") }
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(r flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	must(eng.SyncBacklog(t.Context(), "operator", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}, {Ref: "ACME-2", Title: "Other", Owner: "owner"}}))
	must(eng.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"owner"}}))
	must(eng.AddCollaborator(t.Context(), "operator", "", "default", "runner"))
	hosted := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
	own := must(eng.ClaimPlan(hosted, "runner", "", "runner", "default", "I1"))
	other := must(eng.ClaimPlan(t.Context(), "runner", "", "runner", "default", "I2"))
	claim, _ := flow.PlanClaimFrom(own)
	svc := api.NewService(api.AuthOptions{Authenticator: ruleAuthenticator{"operator-login": "operator", "reader-login": "reader"}, AnonymousReads: true})
	svc.Ready(eng, storage)
	request := func(service *api.Service, method, path, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if service != svc {
			req.Header.Set(api.HeaderActor, "runner")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		service.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec
	}
	path := "/v1/runs/" + claim.RunID
	for _, token := range []string{own.RunToken, "operator-login"} {
		res := request(svc, "GET", path+"/skill", token, "", 200)
		if !bytes.Equal(res.Body.Bytes(), blob.Archive) || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("archive mismatch")
		}
		if rec := request(svc, "HEAD", path+"/skill", token, "", 200); rec.Body.Len() != 0 {
			t.Fatal("HEAD body")
		}
	}
	reads := storage.reads
	request(svc, "GET", path+"/skill", other.RunToken, "", 403)
	request(svc, "GET", path+"/skill", "reader-login", "", 403)
	request(svc, "GET", path+"/skill", "", "", 401)
	if storage.reads != reads {
		t.Fatal("unauthorized archive request read storage")
	}
	storage.broken = true
	for _, method := range []string{"GET", "HEAD"} {
		rec := request(svc, method, path+"/skill", own.RunToken, "", 409)
		if bytes.Contains(rec.Body.Bytes(), blob.Archive) || strings.Contains(rec.Body.String(), "private storage") || rec.Header().Get("Content-Type") == "application/gzip" {
			t.Fatal("corrupt delivery exposed bytes or success metadata")
		}
	}
	storage.broken = false
	request(svc, "GET", "/v1/runs/unknown/skill", "operator-login", "", 404)
	otherClaim, _ := flow.PlanClaimFrom(other)
	request(svc, "GET", "/v1/runs/"+otherClaim.RunID+"/skill", other.RunToken, "", 404)
	client := api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(svc)}
	var archive bytes.Buffer
	if err := client.Download(t.Context(), path+"/skill", &archive, skill.DefaultMaxBytes); err != nil || !bytes.Equal(archive.Bytes(), blob.Archive) {
		t.Fatal(err)
	}
	open := api.NewService()
	open.Ready(eng, storage)
	request(open, "GET", path+"/skill", "", "", 200)
	for _, route := range []string{path, path + "/brief", "/v1/board"} {
		rec := request(svc, "GET", route, "operator-login", "", 200)
		if !strings.Contains(rec.Body.String(), blob.Digest) || !strings.Contains(rec.Body.String(), claim.BundleHash) || !strings.Contains(rec.Body.String(), "example.com") {
			t.Fatal("missing provenance", rec.Body)
		}
	}
	before := eng.LastSeq()
	for _, token := range []string{"operator-login", "reader-login", other.RunToken} {
		request(svc, "POST", path+"/release", token, `{"skill_fetch_error":"failed"}`, 403)
	}
	request(open, "POST", path+"/release", "", `{"skill_fetch_error":"failed"}`, 403)
	client.Actor = "runner"
	if err := client.Post(t.Context(), path+"/release", "", map[string]string{"skill_fetch_error": "failed"}, nil); flow.CodeOf(err) != flow.CodeForbidden {
		t.Fatal("in-process skill failure without a run grant was not forbidden", err)
	}
	for _, body := range []string{`{"skill_fetch_err":"failed"}`, `{"skill_fetch_error":"failed","extra":true}`} {
		request(svc, "POST", path+"/release", own.RunToken, body, 400)
	}
	if eng.LastSeq() != before {
		t.Fatal("rejected release changed the event log")
	}
	for _, message := range []string{strings.Repeat("é", 251), "line\nbreak", "\x00", own.RunToken, "configured-sentinel"} {
		body, _ := json.Marshal(map[string]string{"skill_fetch_error": message})
		rec := request(svc, "POST", path+"/release", own.RunToken, string(body), 400)
		if strings.Contains(rec.Body.String(), message) {
			t.Fatal("rejected error reflected")
		}
	}
	request(svc, "POST", path+"/release", own.RunToken, "{\"skill_fetch_error\":\"\xff\"}", 400)
	request(svc, "POST", path+"/release", "reader-login", "", 403)
	if eng.LastSeq() != before {
		t.Fatal("invalid or unauthorized release wrote events")
	}
	eng.View(func(s *flow.State) {
		if s.Runs[claim.RunID].Closed {
			t.Fatal("rejected release closed the run")
		}
	})
	body, _ := json.Marshal(map[string]any{"skill_fetch_error": strings.Repeat("é", 250), "remote_terminated": true})
	request(svc, "POST", path+"/release", own.RunToken, string(body), 200)
	for _, event := range eng.EventsAfter(before, 1000) {
		if event.Type == flow.EvRunClosed {
			var closed struct {
				RemoteTerminated bool `json:"remote_terminated"`
			}
			if err := json.Unmarshal(event.Data, &closed); err != nil {
				t.Fatal(err)
			}
			if closed.RemoteTerminated {
				t.Fatal("skill failure reported with a run grant confirmed remote termination")
			}
		}
	}
	request(svc, "GET", path+"/skill", own.RunToken, "", 401)
	request(svc, "GET", path+"/skill", "operator-login", "", 200)
	second := must(eng.ClaimPlan(hosted, "runner", "", "runner", "default", "I1"))
	grant, err := eng.RunGrant(second.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	must(eng.ReleaseRun(flow.WithRunGrant(t.Context(), grant), "runner", "", grant.RunID, "failed again"))
	count := 0
	for _, e := range eng.EventsAfter(0, 1000) {
		if e.Type == flow.EvSkillFetchFailed {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("failure events: %d", count)
	}
	request(svc, "POST", "/v1/runs/"+otherClaim.RunID+"/release", other.RunToken, "", 200)
}
