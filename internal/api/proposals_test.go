package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

type proposalAPI struct {
	t       *testing.T
	eng     *flow.Engine
	store   *store.Memory
	service *api.Service
	issuer  string
	tokens  map[string]string
	now     time.Time
}

func newProposalAPI(t *testing.T) *proposalAPI {
	mem := store.NewMemory()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	now := time.Now().UTC()
	f := &proposalAPI{t: t, store: mem, tokens: map[string]string{}, now: now}
	eng, err := flow.NewEngine(t.Context(), cfg, mem, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	issuer, other := oidctest.New(t), oidctest.New(t)
	verifier := func(url string) oidc.Verifier {
		return oidc.Verifier{Keys: &oidc.KeySet{Issuer: url}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"}}
	}
	svc := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: verifier(issuer.URL), other.URL: verifier(other.URL)}, AnonymousReads: true})
	svc.Ready(eng, mem)
	f.eng, f.service, f.issuer = eng, svc, issuer.URL
	sign := func(url, actor, subject string) string {
		return oidctest.Sign(t, "RS256", "first", map[string]any{"iss": url, "aud": "metronome", "exp": now.Add(time.Hour).Unix(), "sub": subject, "preferred_username": actor})
	}
	for _, actor := range []string{"bot", "pat", "other", "operator"} {
		f.tokens[actor] = sign(issuer.URL, actor, actor+"-id")
	}
	f.tokens["other issuer"] = sign(other.URL, "bot", "bot-id")
	f.ok(eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}, {Ref: "ACME-2", Title: "Import", Owner: "pat"}}))
	f.ok(eng.RaiseFlag(t.Context(), "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	return f
}

func (f *proposalAPI) ok(result flow.Result, err error) flow.Result {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

const answerProposalBody = `{"kind":"answer","flag_id":"F1","args":{"answer":"JSON secret"},"note":"private note"}`

func TestProposalGETReportsAnswerTimeoutWithoutTick(t *testing.T) {
	f := newProposalAPI(t)
	pending := f.create("pending", answerProposalBody).ProposalID
	declined := f.create("declined", answerProposalBody).ProposalID
	withdrawn := f.create("withdrawn", answerProposalBody).ProposalID
	f.request("POST", "/v1/proposals/"+declined+"/decline", "pat", "decline", "{}", 200, nil)
	f.request("POST", "/v1/proposals/"+withdrawn+"/withdraw", "bot", "withdraw", "{}", 200, nil)
	f.ok(f.eng.RaiseFlag(t.Context(), "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I2"}, flow.AskAnswer, "Which format?", "pat"))
	confirmed := f.create("confirmed", strings.Replace(answerProposalBody, "F1", "F2", 1)).ProposalID
	f.request("POST", "/v1/proposals/"+confirmed+"/confirm", "pat", "confirm", "", 200, nil)

	f.now = f.now.Add(f.eng.Config().AskTimeout + time.Second)
	for _, ticked := range []bool{false, true} {
		if ticked {
			f.ok(f.eng.Tick(t.Context()))
		}
		before := f.eng.LastSeq()
		for _, actor := range []string{"pat", "operator"} {
			listPath := "/v1/proposals"
			if actor == "operator" {
				listPath += "?all=1"
			}
			var records []flow.Proposal
			f.request("GET", listPath, actor, "", "", 200, &records)
			statuses := map[string]string{pending: "stale", declined: "declined", withdrawn: "withdrawn", confirmed: "confirmed"}
			if len(records) != len(statuses) {
				t.Fatalf("%s list: got %d records, want %d", actor, len(records), len(statuses))
			}
			for _, listed := range records {
				var shown flow.Proposal
				rec := f.request("GET", "/v1/proposals/"+listed.ID, actor, "", "", 200, &shown)
				wantReason := ""
				if listed.ID == pending {
					wantReason = "timed_out"
				}
				if !reflect.DeepEqual(listed, shown) || shown.Status != statuses[listed.ID] || shown.StaleReason != wantReason || shown.Redacted != (actor == "operator") || strings.Contains(rec.Body.String(), `"stale_reason"`) != (wantReason != "") {
					t.Fatalf("ticked=%t actor=%s: listed %+v, shown %s", ticked, actor, listed, rec.Body)
				}
			}
		}
		if after := f.eng.LastSeq(); after != before {
			t.Fatalf("GET appended events: before %d, after %d", before, after)
		}
		f.eng.View(func(state *flow.State) {
			if flag := state.Flags["F1"]; flag.Closed != ticked || (ticked && flag.Outcome != "timed_out") {
				t.Fatalf("after GETs, ticked=%t: %+v", ticked, flag)
			}
		})
	}
}

func (f *proposalAPI) request(method, path, actor, key, body string, want int, out any) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token := f.tokens[actor]; token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if actor == "anonymous header" {
		req.Header.Set(api.HeaderActor, "bot")
	}
	if key != "" {
		req.Header.Set(api.HeaderRequestID, key)
	}
	rec := httptest.NewRecorder()
	f.service.ServeHTTP(rec, req)
	if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("%s %s as %q: %d, %q, %s; want %d, no-store", method, path, actor, rec.Code, rec.Header().Get("Cache-Control"), rec.Body, want)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			f.t.Fatal(err)
		}
	}
	return rec
}

func (f *proposalAPI) create(key, body string) flow.Result {
	f.t.Helper()
	var result flow.Result
	f.request("POST", "/v1/proposals", "bot", key, body, 200, &result)
	return result
}

func TestPlanApprovalProposalShowsOnlyPinnedAssumptions(t *testing.T) {
	f := newProposalAPI(t)
	ctx := t.Context()
	f.ok(f.eng.StartPlan(ctx, "planner", "", "", "I1"))
	specs := []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}
	f.ok(f.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", specs,
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "JSON only"}}, "pat"))
	proposal := f.create("", `{"kind":"plan_approve","item_id":"I1","args":{"tier":2}}`)
	path := "/v1/proposals/" + proposal.ProposalID
	for _, actor := range []string{"pat", "bot", "operator"} {
		var view struct {
			Target *struct{ Decisions []flow.PlanDecision }
		}
		f.request("GET", path, actor, "", "", 200, &view)
		if actor == "operator" {
			if view.Target != nil {
				t.Fatalf("non-party saw target: %+v", view.Target)
			}
		} else if view.Target == nil || !reflect.DeepEqual(view.Target.Decisions,
			[]flow.PlanDecision{{Question: "Which format?", Assumed: "JSON only"}}) {
			t.Fatalf("%s received wrong assumptions: %+v", actor, view.Target)
		}
	}
	f.ok(f.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", specs,
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "CSV only"}}, "pat"))
	stale := f.request("GET", path, "pat", "", "", 200, nil).Body.String()
	if !strings.Contains(stale, `"status":"stale"`) || strings.Contains(stale, `"target"`) {
		t.Fatalf("superseded proposal exposed a target: %s", stale)
	}
	before := f.eng.LastSeq()
	f.request("POST", path+"/confirm", "pat", "", "{}", 409, nil)
	if f.eng.LastSeq() != before {
		t.Fatal("superseded proposal wrote confirmation events")
	}
	replacement := f.create("", `{"kind":"plan_approve","item_id":"I1","args":{"tier":2}}`)
	f.request("POST", "/v1/proposals/"+replacement.ProposalID+"/confirm", "pat", "", "{}", 200, nil)
	f.eng.View(func(state *flow.State) {
		answers := state.Items["I1"].Decisions
		if len(answers) != 1 || answers[0].Answer != "CSV only" || answers[0].AnsweredBy != "pat" {
			t.Errorf("recorded answers = %+v", answers)
		}
	})
}

func TestProposalRoutesRequireVerifiedBearer(t *testing.T) {
	f := newProposalAPI(t)
	id := f.create("create", answerProposalBody).ProposalID
	open := api.NewService()
	open.Ready(f.eng, f.store)
	ctx := flow.WithAuth(t.Context(), f.issuer, "pat-id")
	run := f.ok(f.eng.ClaimPlan(ctx, "pat", "", "laptop", "", "I2")).RunToken
	if _, err := f.eng.RunGrant(run); err != nil {
		t.Fatal(err)
	}
	before := f.eng.LastSeq()
	for _, route := range []struct{ method, path, body string }{
		{"POST", "/v1/proposals", answerProposalBody},
		{"GET", "/v1/proposals", ""},
		{"GET", "/v1/proposals/" + id, ""},
		{"POST", "/v1/proposals/" + id + "/confirm", ""},
		{"POST", "/v1/proposals/" + id + "/decline", `{"reason":"no"}`},
		{"POST", "/v1/proposals/" + id + "/withdraw", `{"reason":"no"}`},
	} {
		for _, caller := range []struct {
			name, actor, token string
			client             *http.Client
			service            http.Handler
		}{
			{name: "auth off", service: open},
			{name: "auth off, actor", actor: "pat", service: open},
			{name: "trusted local", actor: "pat", token: f.tokens["pat"], client: api.LocalHTTP(f.service)},
			{name: "trusted local, no actor", client: api.LocalHTTP(f.service)},
			{name: "valid run token", token: run, service: f.service},
		} {
			t.Run(caller.name+" "+route.method+" "+route.path, func(t *testing.T) {
				req := httptest.NewRequest(route.method, "http://localhost"+route.path, strings.NewReader(route.body))
				if caller.actor != "" {
					req.Header.Set(api.HeaderActor, caller.actor)
				}
				if caller.token != "" {
					req.Header.Set("Authorization", "Bearer "+caller.token)
				}
				var status int
				if caller.client == nil {
					rec := httptest.NewRecorder()
					caller.service.ServeHTTP(rec, req)
					status = rec.Code
				} else {
					req.RequestURI = ""
					resp, err := caller.client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					status = resp.StatusCode
				}
				if status != 403 || f.eng.LastSeq() != before {
					t.Fatalf("got %d and events %+v; want 403 with no events", status, f.eng.EventsAfter(before, 0))
				}
			})
		}
	}
}

func TestProposalHTTPCommandsReplayAndVisibility(t *testing.T) {
	f := newProposalAPI(t)
	first := f.create("create", answerProposalBody)
	path := "/v1/proposals/" + first.ProposalID
	before := f.eng.LastSeq()
	if dup := f.create("create", answerProposalBody); !dup.Duplicate || dup.ProposalID != first.ProposalID || f.eng.LastSeq() != before {
		t.Fatalf("unexpected replay %+v", dup)
	}
	for _, actor := range []string{"other issuer", "other"} {
		f.request("POST", "/v1/proposals", actor, "create", answerProposalBody, 409, nil)
	}
	f.request("POST", "/v1/flags/F1/resolve", "bot", "create", `{"answer":"direct"}`, 409, nil)
	f.request("POST", "/v1/tick", "bot", "create", "", 200, nil)
	for _, actor := range []string{"bot", "operator", "other"} {
		f.request("POST", path+"/confirm", actor, "confirm", "", 403, nil)
	}
	if f.eng.LastSeq() != before {
		t.Fatalf("rejected commands appended events: %+v", f.eng.EventsAfter(before, 0))
	}
	var listed []flow.Proposal
	for _, test := range []struct {
		actor, suffix string
		count         int
		redacted      bool
	}{{"bot", "", 1, false}, {"pat", "", 1, false}, {"other", "", 0, false}, {"operator", "", 0, false}, {"operator", "?all=1", 1, true}} {
		f.request("GET", "/v1/proposals"+test.suffix, test.actor, "", "", 200, &listed)
		if len(listed) != test.count {
			t.Fatalf("list as %s: %+v", test.actor, listed)
		}
		if len(listed) == 1 {
			checkProposalView(t, f, listed[0], first.ProposalID, test.redacted)
		}
	}
	f.request("GET", "/v1/proposals?all=1", "bot", "", "", 403, nil)
	for _, actor := range []string{"bot", "pat", "operator", "other"} {
		if actor == "other" {
			f.request("GET", path, actor, "", "", 404, nil)
			continue
		}
		var p flow.Proposal
		f.request("GET", path, actor, "", "", 200, &p)
		checkProposalView(t, f, p, first.ProposalID, actor == "operator")
	}
	f.ok(f.eng.RaiseFlag(t.Context(), "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Another question?", "pat"))
	for _, op := range []struct{ name, actor, body string }{
		{"decline", "pat", `{"reason":"private reason"}`}, {"withdraw", "bot", `{"reason":"private reason"}`}, {"confirm", "pat", ""},
	} {
		draft := answerProposalBody
		if op.name == "confirm" {
			draft = strings.Replace(draft, `"F1"`, `"F2"`, 1)
		}
		id := f.create("", draft).ProposalID
		target := "/v1/proposals/" + id + "/" + op.name
		var result, duplicate flow.Result
		f.request("POST", target, op.actor, op.name, op.body, 200, &result)
		seq := f.eng.LastSeq()
		f.request("POST", target, op.actor, op.name, op.body, 200, &duplicate)
		if !duplicate.Duplicate || !reflect.DeepEqual(result.Events, duplicate.Events) {
			t.Fatalf("wrong duplicate %+v", duplicate)
		}
		f.request("POST", path+"/"+op.name, op.actor, op.name, op.body, 409, nil)
		f.request("POST", "/v1/proposals", op.actor, op.name, answerProposalBody, 409, nil)
		f.request("POST", target, op.actor, "", op.body, 409, nil)
		if f.eng.LastSeq() != seq {
			t.Fatal("replay added events")
		}
	}
	before = f.eng.LastSeq()
	f.request("POST", "/v1/flags/F1/resolve", "pat", "confirm", `{"answer":"direct"}`, 409, nil)
	if f.eng.LastSeq() != before {
		t.Fatal("legacy replay added events")
	}
	f.request("POST", "/v1/flags/F1/resolve", "pat", "", `{"answer":"direct"}`, 200, nil)
	var stale flow.Proposal
	f.request("GET", path, "pat", "", "", 200, &stale)
	if stale.Status != "stale" {
		t.Fatalf("status %s, want stale", stale.Status)
	}
	before = f.eng.LastSeq()
	f.request("POST", path+"/confirm", "pat", "", "", 409, nil)
	f.request("POST", path+"/decline", "pat", "", "", 409, nil)
	f.request("POST", path+"/withdraw", "bot", "", "", 409, nil)
	if f.eng.LastSeq() != before {
		t.Fatalf("rejected commands appended events: %+v", f.eng.EventsAfter(before, 0))
	}
	for _, path := range []string{"/v1/board", "/v1/inbox/pat"} {
		body := f.request("GET", path, "pat", "", "", 200, nil).Body.String()
		for _, hidden := range []string{`"proposals"`, `"proposal_id"`, `"proposal_seq"`, `"proposal_flag"`, `"proposalEvents"`, "private note"} {
			if strings.Contains(body, hidden) {
				t.Fatalf("%s exposed %s", path, hidden)
			}
		}
	}
}

func TestProposalReplayPrecedesWorkstreamSettingsAuthorization(t *testing.T) {
	f := newProposalAPI(t)
	const path = "/v1/workstreams/default/run-as"
	const body = `{"run_as":"other"}`
	const proposalKey = "create-identity"
	const settingsKey = "legacy-settings"
	f.create(proposalKey, answerProposalBody)
	var written flow.Result
	f.request("POST", path, "operator", settingsKey, body, 200, &written)
	before := f.eng.LastSeq()
	for _, actor := range []string{"other", "operator"} {
		var problem flow.Error
		f.request("POST", path, actor, proposalKey, body, 409, &problem)
		if problem.Code != flow.CodeConflict || problem.Message != "request ID belongs to a proposal operation" {
			t.Fatalf("wrong proposal replay error for %s: %+v", actor, problem)
		}
	}
	for _, key := range []string{"unused-settings", settingsKey} {
		f.request("POST", path, "other", key, body, 403, nil)
	}
	var replay flow.Result
	f.request("POST", path, "operator", settingsKey, body, 200, &replay)
	if !replay.Duplicate || !reflect.DeepEqual(replay.Events, written.Events) {
		t.Fatalf("legacy settings replay changed: %+v", replay)
	}
	f.request("POST", "/v1/tick", "pat", proposalKey, "", 200, nil)
	f.request("POST", "/v1/tick", "pat", settingsKey, "", 403, nil)
	if f.eng.LastSeq() != before {
		t.Fatalf("rejected or replayed commands appended events: %+v", f.eng.EventsAfter(before, 0))
	}
}

func checkProposalView(t *testing.T, f *proposalAPI, p flow.Proposal, id string, redacted bool) {
	t.Helper()
	if p.ID != id || p.Proposer.Actor != "bot" || p.Proposer.Issuer != f.issuer || p.Proposer.Subject != "bot-id" || p.Redacted != redacted {
		t.Fatalf("wrong proposal view: %+v", p)
	}
	if redacted && (len(p.Args) != 0 || p.Note != "" || p.Reason != "") || !redacted && (!bytes.Contains(p.Args, []byte("JSON secret")) || p.Note != "private note") {
		t.Fatalf("wrong redaction for %+v", p)
	}
}

func TestProposalEventRedactionOnIsolatedPages(t *testing.T) {
	f := newProposalAPI(t)
	ctx := t.Context()
	item := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	f.ok(f.eng.RaiseFlag(ctx, "bot", "", item, flow.AskAnswer, "Which format?", "pat"))
	direct := f.ok(f.eng.ResolveFlag(ctx, "bot", "", "F2", "direct answer")).Events[0]
	answer := f.create("", answerProposalBody)
	declined := f.create("", answerProposalBody)
	var answerResult, planResult, closeResult flow.Result
	f.request("POST", "/v1/proposals/"+declined.ProposalID+"/decline", "pat", "", `{"reason":"private reason"}`, 200, &closeResult)
	f.request("POST", "/v1/proposals/"+answer.ProposalID+"/confirm", "pat", "", "", 200, &answerResult)
	f.ok(f.eng.StartPlan(ctx, "planner", "", "", "I1"))
	revision := f.ok(f.eng.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, "pat")).Events[0].Seq
	f.ok(f.eng.RaiseFlag(ctx, "bot", "", item, flow.AskApprove, "Another approval?", "other"))
	plan := f.create("", `{"kind":"plan_approve","item_id":"I1","args":{"tier":3}}`)
	f.request("POST", "/v1/proposals/"+plan.ProposalID+"/confirm", "pat", "", "", 200, &planResult)
	for _, actor := range []string{"", "anonymous header", "other", "operator", "bot", "pat"} {
		party := actor == "bot" || actor == "pat"
		for _, test := range []struct {
			event           flow.Event
			id, kind        string
			flag, sensitive string
		}{
			{answer.Events[0], answer.ProposalID, "answer", "F1", "args"},
			{closeResult.Events[0], declined.ProposalID, "answer", "F1", "reason"},
			{answerResult.Events[0], answer.ProposalID, "answer", "F1", "answer"},
			{planResult.Events[0], plan.ProposalID, "plan_approve", "F3", "answer"},
			{planResult.Events[1], plan.ProposalID, "plan_approve", "F4", "answer"},
			{planResult.Events[2], plan.ProposalID, "plan_approve", "F3", "confirmed_tier"},
			{answerResult.Events[1], answer.ProposalID, "answer", "F1", ""},
			{direct, "", "", "F2", ""},
		} {
			ev := test.event
			page := fmt.Sprintf("/v1/events?after=%d&limit=1", ev.Seq-1)
			var got []flow.Event
			f.request("GET", page, actor, "", "", 200, &got)
			if len(got) != 1 || got[0].ID != ev.ID || got[0].Type != ev.Type || got[0].Seq != ev.Seq || got[0].Actor != ev.Actor {
				t.Fatalf("incorrect envelope on page %s as %q: %+v", page, actor, got)
			}
			if party || test.sensitive == "" {
				if !reflect.DeepEqual(ev, got[0]) {
					t.Fatalf("event changed for %q: %s versus %s", actor, ev.Data, got[0].Data)
				}
			} else {
				var data map[string]any
				if err := json.Unmarshal(got[0].Data, &data); err != nil {
					t.Fatal(err)
				}
				if data["proposal_id"] != test.id || data["kind"] != test.kind || data["item_id"] != "I1" || data["flag_id"] != test.flag || data["addressee"] != "pat" || data["redacted"] != true || data[test.sensitive] != nil || data["note"] != nil {
					t.Fatalf("incorrect redaction as %q: %v", actor, data)
				}
				if ev.Type == flow.EvPlanApproved && data["revision"] != float64(revision) {
					t.Fatalf("redacted approval revision = %v, want %d", data["revision"], revision)
				}
			}
			if stored := f.eng.EventsAfter(ev.Seq-1, 1)[0]; !bytes.Equal(stored.Data, ev.Data) {
				t.Fatalf("stored payload changed for %s", ev.ID)
			}
		}
	}
	for _, actor := range []string{"pat", "operator"} {
		response := f.request("GET", "/v1/proposals/"+declined.ProposalID, actor, "", "", 200, nil)
		if strings.Contains(response.Body.String(), "private reason") != (actor == "pat") {
			t.Fatalf("reason visibility for %s: %s", actor, response.Body)
		}
	}
}
