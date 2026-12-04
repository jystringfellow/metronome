package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	sessionStart   = "/v1/session/start"
	sessionPoll    = "/v1/session/poll"
	sessionSignOut = "/v1/session/sign-out"
	sessionCookie  = "__Host-metronome-session"
	pendingCookie  = "__Host-metronome-pending"
	boardAssign    = "/v1/items/I1/assign"
	boardUnassign  = "/v1/items/I1/unassign"
	boardApprove   = "/v1/items/I1/plan/approve"
)

type boardFixture struct {
	t        *testing.T
	issuer   *oidctest.Issuer
	options  api.AuthOptions
	cfg      flow.Config
	eng      *flow.Engine
	storage  *store.Memory
	origin   string
	backend  atomic.Pointer[api.Service]
	hosted   *http.Client
	now      func() time.Time
	offset   atomic.Int64
	waiting  chan time.Duration
	advance  chan struct{}
	result   atomic.Pointer[map[string]any]
	complete atomic.Pointer[string]
	interval atomic.Int64
}

func newBoardFixture(t *testing.T, hosted bool) *boardFixture {
	t.Helper()
	f := &boardFixture{t: t, issuer: oidctest.New(t), cfg: operatedConfig(), storage: store.NewMemory(),
		origin: "https://board.example.com", waiting: make(chan time.Duration, 128), advance: make(chan struct{})}
	if hosted {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				t.Error("proxy backend must be plain HTTP")
			}
			service := f.backend.Load()
			if r.Header.Get("X-Test-Local") != "" {
				response, err := api.LocalHTTP(service).Transport.RoundTrip(r)
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				defer response.Body.Close()
				for name, values := range response.Header {
					w.Header()[name] = values
				}
				w.WriteHeader(response.StatusCode)
				_, _ = io.Copy(w, response.Body)
				return
			}
			service.ServeHTTP(w, r)
		}))
		t.Cleanup(backend.Close)
		target, err := url.Parse(backend.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		direct := proxy.Director
		proxy.Director = func(r *http.Request) {
			direct(r)
			r.Header.Set("X-Forwarded-Proto", "http")
			r.Header.Set("X-Forwarded-Host", "other.example.com")
			r.Header.Set("X-Forwarded-For", "192.0.2.10")
			r.Header.Set("X-Forwarded-User", "other")
			if r.Header.Get("X-Test-Proxy-Actor") != "" {
				r.Header.Set(api.HeaderActor, r.Header.Get("X-Test-Proxy-Actor"))
				r.Header.Del("X-Test-Proxy-Actor")
			}
		}
		server := httptest.NewTLSServer(proxy)
		t.Cleanup(server.Close)
		f.origin, f.hosted = server.URL, server.Client()
		f.hosted.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	now := time.Now().Truncate(time.Second)
	f.now = func() time.Time { return now.Add(time.Duration(f.offset.Load())) }
	var err error
	f.eng, err = flow.NewEngine(t.Context(), f.cfg, f.storage, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.issuer.Device = func(form url.Values) map[string]any {
		if form.Get("client_id") != "board" {
			t.Error("wrong device flow client")
		}
		return map[string]any{"device_code": "example-device", "user_code": "EXAMPLE", "verification_uri": f.issuer.URL + "/verify",
			"verification_uri_complete": *f.complete.Load(), "expires_in": 600, "interval": f.interval.Load()}
	}
	f.complete.Store(new(f.issuer.URL + "/verify?code=EXAMPLE"))
	f.tokenResult(map[string]any{"error": "authorization_pending"})
	f.issuer.Token = func(form url.Values) map[string]any {
		if form.Get("device_code") != "example-device" {
			t.Error("wrong device code sent to issuer")
		}
		return *f.result.Load()
	}
	f.options = api.AuthOptions{
		Authenticator: oidc.Issuers{f.issuer.URL: {
			Keys: &oidc.KeySet{Issuer: f.issuer.URL, Now: f.now}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
		}},
		Config:      api.AuthConfig{Issuer: f.issuer.URL, ClientID: "board", Audience: "metronome", CLIToken: "id_token"},
		BoardOrigin: f.origin, Context: t.Context(), Now: f.now,
		Wait: func(ctx context.Context, interval time.Duration) error {
			f.waiting <- interval
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.advance:
				return nil
			}
		},
	}
	f.use(f.options, false)
	return f
}

func (f *boardFixture) use(options api.AuthOptions, bootstrapping bool) {
	svc := api.NewService(options)
	branding := boardBrand()
	branding.Theme = []byte(":root {}")
	svc.Brand(branding)
	if bootstrapping {
		svc.Bootstrap(f.eng, f.storage)
	} else {
		svc.Ready(f.eng, f.storage)
	}
	f.backend.Store(svc)
}

func (f *boardFixture) token(actor, subject string, expires time.Duration) string {
	return oidctest.Sign(f.t, "RS256", "first", map[string]any{"iss": f.issuer.URL, "aud": "metronome", "sub": subject,
		"preferred_username": actor, "exp": f.now().Add(expires).Unix()})
}

func (f *boardFixture) tokenResult(result map[string]any) { f.result.Store(&result) }

func (f *boardFixture) waitForIssuer() time.Duration {
	f.t.Helper()
	select {
	case interval := <-f.waiting:
		return interval
	case <-time.After(5 * time.Second):
		f.t.Fatal("device flow did not reach issuer wait")
		return 0
	}
}

type boardRequest struct {
	method, path, origin, authorization, actor, body, key string
	marked, local                                         bool
	cookies                                               []*http.Cookie
}

type boardResponse struct {
	status  int
	header  http.Header
	data    []byte
	cookies []*http.Cookie
}

func (f *boardFixture) request(call boardRequest) boardResponse {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.t.Context(), call.method, f.origin+call.path, strings.NewReader(call.body))
	if err != nil {
		f.t.Fatal(err)
	}
	if call.marked {
		request.Header.Set("X-Metronome-Board", "1")
	}
	for name, value := range map[string]string{"Origin": call.origin, "Authorization": call.authorization, api.HeaderRequestID: call.key} {
		if value != "" {
			request.Header.Set(name, value)
		}
	}
	if call.actor != "" {
		name := api.HeaderActor
		if f.hosted != nil && !call.local {
			name = "X-Test-Proxy-Actor"
		}
		request.Header.Set(name, call.actor)
	}
	if call.local && f.hosted != nil {
		request.Header.Set("X-Test-Local", "1")
	}
	for _, cookie := range call.cookies {
		request.AddCookie(cookie)
	}
	var response *http.Response
	switch {
	case f.hosted != nil:
		response, err = f.hosted.Do(request)
	case call.local:
		response, err = api.LocalHTTP(f.backend.Load()).Do(request)
	default:
		recorder := httptest.NewRecorder()
		f.backend.Load().ServeHTTP(recorder, request)
		response = recorder.Result()
	}
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return boardResponse{response.StatusCode, response.Header, data, response.Cookies()}
}

func (f *boardFixture) marked(path string, cookies ...*http.Cookie) boardRequest {
	return boardRequest{method: http.MethodPost, path: path, origin: f.origin, marked: true, cookies: cookies}
}

func (response boardResponse) check(t *testing.T, status int, cookieChanges ...string) {
	t.Helper()
	if response.status != status {
		t.Fatalf("status %d, want %d: %s", response.status, status, response.data)
	}
	if len(response.cookies) != len(cookieChanges) {
		t.Fatalf("got %d Set-Cookie headers, want %v", len(response.cookies), cookieChanges)
	}
	for index, change := range cookieChanges {
		cookie := response.cookies[index]
		clear := strings.HasPrefix(change, "-")
		if cookie.Name != strings.TrimPrefix(change, "-") || cookie.Secure != strings.HasPrefix(cookie.Name, "__Host-") ||
			!cookie.HttpOnly || cookie.Path != "/" || cookie.SameSite != http.SameSiteStrictMode || cookie.Domain != "" || !cookie.Expires.IsZero() ||
			(clear && (cookie.Value != "" || cookie.MaxAge != -1)) || (!clear && (cookie.Value == "" || cookie.MaxAge != 0)) {
			t.Fatalf("unexpected attributes for cookie %s (expected %s)", cookie.Name, change)
		}
	}
}

func boardDecode[Value any](t *testing.T, response boardResponse) Value {
	t.Helper()
	var value Value
	if err := json.Unmarshal(response.data, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func (f *boardFixture) started(stale ...*http.Cookie) boardResponse {
	f.t.Helper()
	response := f.request(f.marked(sessionStart, stale...))
	response.check(f.t, 200, pendingCookie)
	f.waitForIssuer()
	return response
}

func (f *boardFixture) finish(pending *http.Cookie, result map[string]any) boardResponse {
	f.t.Helper()
	f.tokenResult(result)
	f.advance <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response := f.request(f.marked(sessionPoll, pending))
		if response.status != 202 {
			return response
		}
		runtime.Gosched()
	}
	f.t.Fatal("device flow never completed")
	return boardResponse{}
}

func (f *boardFixture) signIn(actor, subject string, expires time.Duration) *http.Cookie {
	f.t.Helper()
	pending := f.started().cookies[0]
	response := f.finish(pending, map[string]any{"id_token": f.token(actor, subject, expires), "access_token": "not-selected", "refresh_token": "must-not-be-kept"})
	response.check(f.t, 200, "-"+pendingCookie, sessionCookie)
	id := boardDecode[api.Identity](f.t, response)
	if id.Actor != actor || id.Subject != subject || id.Issuer != f.issuer.URL || !id.Session || !id.Authenticated || !id.SessionExpires.Equal(f.now().Add(expires)) {
		f.t.Fatalf("unexpected identity: %+v", id)
	}
	return response.cookies[1]
}

func TestBoardSessionProposalDecisionAndSlackReceiptReplay(t *testing.T) {
	for _, action := range []string{"confirm", "decline"} {
		t.Run(action, func(t *testing.T) {
			f := newBoardFixture(t, false)
			ctx := t.Context()
			ok := boardRequireResult(t)
			ok(f.eng.AddOwner(ctx, "operator", "", "default", "pat"))
			ok(f.eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Export", Owner: "pat"}}))
			ok(f.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Pinned question", "pat"))
			proposed, err := f.eng.ProposeAction(flow.WithAuth(ctx, f.issuer.URL, "bot-sub"), "bot", "propose", flow.ProposalRequest{
				Kind: flow.ProposalAnswer, FlagID: "F1", Args: json.RawMessage(`{"answer":"Draft answer"}`),
			})
			ok(proposed, err)
			id := proposed.ProposalID
			pending, _ := f.eng.SlackProposal(id)
			receipt := flow.SlackReceipt{Team: "TSECRET", Channel: "DSECRET", TS: "123.001", Revision: pending.Revision}
			ok(f.eng.RecordSlackDelivery(ctx, id, false, receipt))
			path := "/v1/proposals/" + id
			read := boardRequest{method: "GET", path: path}
			f.request(read).check(t, 401)
			other := f.signIn("operator", "operator-sub", time.Hour)
			read.cookies = []*http.Cookie{other}
			redacted := f.request(read)
			redacted.check(t, 200)
			if strings.Contains(string(redacted.data), "Draft answer") || strings.Contains(string(redacted.data), "Pinned question") {
				t.Fatal("non-party read exposed a preview")
			}
			wrongActor := f.marked(path+"/"+action, other)
			wrongActor.key, wrongActor.body = "wrong-actor", "{}"
			f.request(wrongActor).check(t, 403)
			signed := f.signIn("pat", "pat-sub", time.Hour)
			read.cookies = []*http.Cookie{signed}
			shown := f.request(read)
			shown.check(t, 200)
			if !strings.Contains(string(shown.data), "Draft answer") || !strings.Contains(string(shown.data), "Pinned question") {
				t.Fatalf("missing pinned preview: %s", shown.data)
			}
			post := f.marked(path+"/"+action, signed)
			post.key, post.body, post.origin = "board-decision", "{}", "https://other.example.com"
			f.request(post).check(t, 403)
			post.origin = f.origin
			f.request(post).check(t, 200)
			seq := f.eng.LastSeq()
			replay := f.request(post)
			replay.check(t, 200)
			if !boardDecode[flow.Result](t, replay).Duplicate || f.eng.LastSeq() != seq {
				t.Fatalf("ordinary HTTP key did not deduplicate: %s", replay.data)
			}
			events := f.request(boardRequest{method: "GET", path: "/v1/events", cookies: []*http.Cookie{signed}})
			events.check(t, 200)
			for _, secret := range []string{receipt.Team, receipt.Channel, receipt.TS, "slack:post:"} {
				if strings.Contains(string(events.data), secret) {
					t.Fatalf("event feed exposed Slack receipt: %s", events.data)
				}
			}
			reopened, err := flow.NewEngine(ctx, f.cfg, f.storage, f.now)
			if err != nil {
				t.Fatal(err)
			}
			decided, _ := reopened.SlackProposal(id)
			if decided.Receipt != receipt || decided.Revision <= receipt.Revision || decided.Status != strings.TrimSuffix(action, "e")+"ed" || decided.Applied != (action == "confirm") {
				t.Fatalf("replayed view: %+v", decided)
			}
			duplicate, err := reopened.RecordSlackDelivery(ctx, id, false, receipt)
			ok(duplicate, err)
			if !duplicate.Duplicate || reopened.LastSeq() != seq {
				t.Fatal("internal Slack key did not deduplicate")
			}
			receipt.Channel = "DOTHER"
			if _, err := reopened.RecordSlackDelivery(ctx, id, false, receipt); err == nil {
				t.Fatal("mismatched receipt accepted as duplicate")
			}
		})
	}
}

func TestSlackDecisionAuditOnlyVisibleToProposalParties(t *testing.T) {
	f := newBoardFixture(t, false)
	ctx := t.Context()
	ok := boardRequireResult(t)
	tier := 0
	ok(f.eng.AddOwner(ctx, "operator", "", "default", "pat"))
	ok(f.eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "EX-1", Title: "Export", Owner: "pat", PredictedTier: &tier}}))
	ok(f.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Pinned question", "pat"))
	proposed, err := f.eng.ProposeAction(flow.WithAuth(ctx, f.issuer.URL, "bot-sub"), "bot", "propose", flow.ProposalRequest{
		Kind: flow.ProposalAnswer, FlagID: "F1", Args: json.RawMessage(`{"answer":"Draft answer"}`),
	})
	ok(proposed, err)
	id := proposed.ProposalID
	pending, _ := f.eng.SlackProposal(id)
	receipt := flow.SlackReceipt{Team: "TSECRET", Recipient: "USECRET", Channel: "DSECRET", TS: "123.001", Buttons: true, Revision: pending.Revision}
	ok(f.eng.RecordSlackDelivery(ctx, id, false, receipt))
	ok(f.eng.ConfirmAction(flow.WithSlackDecision(ctx, flow.SlackDecision{Team: receipt.Team, User: receipt.Recipient, Channel: receipt.Channel, TS: receipt.TS}), "pat", "slack:"+id+":confirm", id))
	for _, actor := range []string{"operator", "pat"} {
		cookie := f.signIn(actor, actor+"-sub", time.Hour)
		response := f.request(boardRequest{method: "GET", path: "/v1/events", cookies: []*http.Cookie{cookie}})
		response.check(t, 200)
		payload := string(response.data)
		if strings.Contains(payload, receipt.Channel) || strings.Contains(payload, receipt.TS) {
			t.Fatal("the event feed exposed a routing receipt")
		}
		for _, field := range []string{receipt.Team, receipt.Recipient, `"via":"slack"`, "Draft answer"} {
			if strings.Contains(payload, field) != (actor == "pat") {
				t.Fatalf("incorrect audit visibility for %s: %s", actor, field)
			}
		}
	}
}

func TestOwnerOnClaimBoardSessionAssignment(t *testing.T) {
	f := newBoardFixture(t, false)
	f.cfg.SignIn = true
	var err error
	f.eng, err = flow.NewEngine(t.Context(), f.cfg, f.storage, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.eng.SeedOwners(t.Context(), "operator", map[string][]string{"default": {"alice"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.eng.SetOwnerOnClaim(t.Context(), "operator", "", "default", "driver"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "acme-team"}}); err != nil {
		t.Fatal(err)
	}
	f.use(f.options, false)
	cookie := f.signIn("alice", "alice-id", time.Hour)
	assign := f.marked(boardAssign, cookie)
	assign.body = `{"runner":"runner"}`
	f.request(assign).check(t, 200)
	f.eng.View(func(state *flow.State) {
		if got := state.Items["I1"].Assignment; got == nil || got.By != "alice" || got.Issuer != f.issuer.URL || got.Subject != "alice-id" {
			t.Fatalf("assignment: %+v", got)
		}
	})
	f.request(boardRequest{method: http.MethodPost, path: "/v1/plan/claims", authorization: "Bearer " + f.token("runner", "runner-id", time.Hour),
		body: `{"runner_id":"runner","item_id":"I1","assigned":true}`}).check(t, 200)
	f.eng.View(func(state *flow.State) {
		if got := state.Items["I1"]; got.Owner != "alice" || !got.OwnerDriven {
			t.Fatalf("item owner %q, driven %t", got.Owner, got.OwnerDriven)
		}
	})
}

func TestOwnerOnClaimAPI(t *testing.T) {
	f := newBoardFixture(t, false)
	check := func(want string) {
		t.Helper()
		list := f.request(boardRequest{method: http.MethodGet, path: "/v1/workstreams", local: true})
		list.check(t, 200)
		board := f.request(boardRequest{method: http.MethodGet, path: "/v1/board", local: true})
		board.check(t, 200)
		for _, views := range [][]flow.WorkstreamView{boardDecode[[]flow.WorkstreamView](t, list), boardDecode[api.Board](t, board).Workstreams} {
			if len(views) != 1 || views[0].OwnerOnClaim != want {
				t.Fatalf("workstreams %+v, want %q", views, want)
			}
		}
	}
	check("keep")
	set := boardRequest{method: http.MethodPost, path: "/v1/workstreams/default/owner-on-claim", actor: "alice", local: true, body: `{"owner_on_claim":"driver"}`}
	f.request(set).check(t, 403)
	set.actor, set.body = "operator", `{"owner_on_claim":"other"}`
	f.request(set).check(t, 400)
	set.body = `{"owner_on_claim":"driver"}`
	f.request(set).check(t, 200)
	check("driver")
}

func TestOwnerOnClaimRunTokenRoutesRefused(t *testing.T) {
	f := newBoardFixture(t, false)
	if _, err := f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "acme-team"}, {Ref: "ACME-2", Title: "Import", Owner: "acme-team"},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := f.eng.ClaimPlan(t.Context(), "operator", "claim", "runner", "", "I2")
	if err != nil || result.RunToken == "" {
		t.Fatal("could not mint run token", err)
	}
	before := len(f.eng.EventsAfter(0, 100))
	for path, body := range map[string]string{
		boardAssign: `{"runner":"runner"}`, "/v1/plan/start": `{"item_id":"I1"}`,
		"/v1/workstreams/default/owner-on-claim": `{"owner_on_claim":"driver"}`,
	} {
		f.request(boardRequest{method: http.MethodPost, path: path, body: body, authorization: "Bearer " + result.RunToken}).check(t, 403)
	}
	if got := len(f.eng.EventsAfter(0, 100)); got != before {
		t.Fatalf("refusals wrote %d events", got-before)
	}
}

func TestBoardSessionRequestTable(t *testing.T) {
	for _, front := range []string{"direct", "hosted"} {
		t.Run(front, func(t *testing.T) {
			f := newBoardFixture(t, front == "hosted")
			ok := boardRequireResult(t)
			ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
			ok(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Export", Owner: "pat"}}))
			patToken := f.token("pat", "pat-sub", time.Hour)
			claim := f.request(boardRequest{method: "POST", path: "/v1/plan/claims", authorization: "Bearer " + patToken,
				body: `{"item_id":"I1", "runner_id":"laptop"}`, key: "claim"})
			claim.check(t, 200)
			runAuth := "Bearer " + boardDecode[flow.Result](t, claim).RunToken
			briefRequest := boardRequest{method: "GET", path: "/v1/runs/R1/brief", authorization: runAuth}
			brief := f.request(briefRequest)
			brief.check(t, 200)
			disabled := f.options
			disabled.BoardOrigin = ""
			f.use(disabled, false)
			legacyBrief := f.request(briefRequest)
			legacyBrief.check(t, 200)
			if string(brief.data) != string(legacyBrief.data) {
				t.Fatal("board sign-in changed the plan brief")
			}
			f.use(f.options, false)
			proposal := f.marked("/v1/runs/R1/propose")
			proposal.authorization, proposal.key = runAuth, "run-proposal"
			proposal.body = `{"item_id":"I1","slices":[{"title":"Export","repo":"example/app"}]}`
			stale := &http.Cookie{Name: sessionCookie, Value: "not-a-session"}
			proposal.cookies = []*http.Cookie{stale}
			proposal.origin = "https://wrong.example.com"
			response := f.request(proposal)
			response.check(t, 200)
			proposed := boardDecode[flow.Result](t, response)
			if len(proposed.Events) == 0 || proposed.Duplicate {
				t.Fatal("run proposal did not write events")
			}
			var revision int64
			f.eng.View(func(state *flow.State) { revision = state.Items["I1"].ProposalRevision })
			if revision == 0 {
				t.Fatal("missing proposal revision")
			}
			tick, err := f.eng.Tick(t.Context())
			ok(tick, err)
			if len(tick.Events) != 0 {
				t.Fatal("fixture is not quiescent")
			}
			signed := f.signIn("pat", "pat-sub", time.Minute)
			anonymous := f.options
			anonymous.AnonymousReads = true
			legacy := anonymous
			legacy.BoardOrigin = ""
			off := api.AuthOptions{}
			read := func(path string, cookies ...*http.Cookie) boardRequest {
				return boardRequest{method: "GET", path: path, cookies: cookies}
			}
			update := func(request boardRequest, edit func(*boardRequest)) boardRequest { edit(&request); return request }
			type row struct {
				name         string
				request      boardRequest
				status       int
				cookies      []string
				message      string
				events       []string
				sessionActor string
			}
			run := func(rows ...row) {
				t.Helper()
				for _, test := range rows {
					t.Run(test.name, func(t *testing.T) {
						seq := f.eng.LastSeq()
						resp := f.request(test.request)
						resp.check(t, test.status, test.cookies...)
						if test.message != "" && !strings.Contains(string(resp.data), test.message) {
							t.Fatalf("missing %q in %s", test.message, resp.data)
						}
						if test.sessionActor != "" {
							identity := boardDecode[api.Identity](t, resp)
							if !identity.Session || identity.Actor != test.sessionActor {
								t.Fatalf("want session identity for %s, got %+v", test.sessionActor, identity)
							}
						}
						events := f.eng.EventsAfter(seq, 0)
						if len(events) != len(test.events) {
							t.Fatalf("expected events %v, got %+v", test.events, events)
						}
						for index, event := range events {
							if event.Type != test.events[index] {
								t.Fatalf("event %d = %s, want %s", index, event.Type, test.events[index])
							}
							if event.Actor != "pat" || event.Auth == nil || event.Auth.Issuer != f.issuer.URL || event.Auth.Subject != "pat-sub" || event.Auth.Request == "" {
								t.Fatalf("wrong audit event: %+v", event)
							}
						}
					})
				}
			}
			approve := f.marked(boardApprove, signed)
			approve.body, approve.key = fmt.Sprintf(`{"proposal_revision":%d}`, revision), "approve-board"
			pending := f.started(stale).cookies[0]
			run(
				row{name: "R1 run replay ignores marker and cookie", request: proposal, status: 200, message: `"duplicate":true`},
				row{name: "R1 closed bearer cannot use session routes", request: update(f.marked(sessionSignOut, signed), func(r *boardRequest) { r.authorization = runAuth }), status: 401},
				row{name: "R2 LocalHTTP bypasses session", request: update(read("/v1/whoami", stale), func(r *boardRequest) { r.local, r.actor = true, "local" }), status: 200, message: `"actor":"local"`},
				row{name: "R2 LocalHTTP has no session routes", request: update(f.marked(sessionStart, stale), func(r *boardRequest) { r.local = true }), status: 404},
				row{name: "R5 public ignores cookie and marker", request: update(read("/", stale), func(r *boardRequest) { r.marked = true }), status: 200},
				row{name: "R5 redirects", request: read("/ui-v2/items/I1", stale), status: 301},
				row{name: "R5 config", request: read("/v1/auth/config", stale), status: 200, message: `"browser_sessions":true`},
				row{name: "R6 method before authorization", request: update(read(sessionStart, stale), func(r *boardRequest) { r.authorization = "Basic ignored" }), status: 405},
				row{name: "R6 authorization before origin", request: update(f.marked(sessionStart, stale), func(r *boardRequest) { r.origin, r.authorization = "", "Basic ignored" }), status: 400},
				row{name: "R6 marker required", request: update(f.marked(sessionStart, stale), func(r *boardRequest) { r.marked = false }), status: 403},
				row{name: "R6 origin required", request: update(f.marked(sessionSignOut, stale), func(r *boardRequest) { r.origin = "http://other.example.com" }), status: 403},
				row{name: "R6 poll origin required", request: update(f.marked(sessionPoll, pending), func(r *boardRequest) { r.origin = "https://other.example.com" }), status: 403},
				row{name: "R6 pending poll ignores stale session", request: f.marked(sessionPoll, stale, pending), status: 202},
				row{name: "R6 stale sign-out", request: f.marked(sessionSignOut, stale), status: 200, cookies: []string{"-" + sessionCookie}},
				row{name: "R6 absent sign-out", request: f.marked(sessionSignOut), status: 200, cookies: []string{"-" + sessionCookie}},
				row{name: "R7 origin before authorization", request: update(approve, func(r *boardRequest) { r.origin, r.authorization = "http://other.example.com", "Bearer "+patToken }), status: 403},
				row{name: "R7 authorization before cookie", request: update(approve, func(r *boardRequest) { r.authorization, r.cookies = "Bearer "+patToken, nil }), status: 400},
				row{name: "R7 no cookie", request: update(approve, func(r *boardRequest) { r.cookies = nil }), status: 401, message: "sign-in required"},
				row{name: "R7 unknown cookie", request: update(approve, func(r *boardRequest) { r.cookies = []*http.Cookie{stale} }), status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"},
				row{name: "R7 conflicting actor", request: update(approve, func(r *boardRequest) { r.actor = "other" }), status: 403},
				row{name: "R7 approval", request: approve, status: 200, events: []string{flow.EvFlagResolved, flow.EvPlanApproved}},
				row{name: "R8 CLI bearer ignores stale cookie", request: update(read("/v1/whoami", stale), func(r *boardRequest) { r.authorization = "Bearer " + patToken }), status: 200, message: `"actor":"pat"`},
				row{name: "R8 invalid bearer ignores valid cookie", request: update(read("/v1/board", signed), func(r *boardRequest) { r.authorization = "Bearer invalid" }), status: 401},
				row{name: "R9 session identity ignores actor header on reads", request: update(read("/v1/whoami", signed), func(r *boardRequest) { r.actor = "other" }), status: 200, sessionActor: "pat"},
				row{name: "R10 unmarked POST", request: update(approve, func(r *boardRequest) { r.marked = false }), status: 401},
				row{name: "R10 no anonymous read", request: read("/v1/board"), status: 401},
			)
			f.finish(pending, map[string]any{"error": "access_denied"}).check(t, 401, "-"+pendingCookie)
			run(
				row{name: "R7 assign", request: update(f.marked(boardAssign, signed), func(r *boardRequest) { r.key, r.body = "table-assign", `{"runner":"laptop"}` }),
					status: 200, events: []string{flow.EvItemAssigned}},
				row{name: "R7 unassign", request: update(f.marked(boardUnassign, signed), func(r *boardRequest) { r.key = "table-unassign" }),
					status: 200, events: []string{flow.EvItemUnassigned}},
				row{name: "R7 send back", request: update(f.marked("/v1/items/I1/plan/send-back", signed), func(r *boardRequest) {
					r.key, r.body = "table-send-back", fmt.Sprintf(`{"revision":%d,"reason":"Needs another slice"}`, revision)
				}), status: 200, events: []string{flow.EvPlanSentBack}},
			)
			ok(f.eng.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
			run(row{name: "R7 answer", request: update(f.marked("/v1/flags/F2/resolve", signed), func(r *boardRequest) { r.key, r.body = "table-answer", `{"answer":"CSV"}` }),
				status: 200, events: []string{flow.EvFlagResolved}})
			public := []string{"/items/I1", "/favicon.svg", "/brand/logo", "/brand/logo-dark", "/brand/favicon", "/brand/theme.css", "/healthz", "/readyz"}
			for _, path := range append(public, boardAssetPaths(t)...) {
				run(row{name: "R5 HEAD " + path, request: update(read(path, stale), func(r *boardRequest) { r.method, r.marked = "HEAD", true }), status: 200})
			}
			allowed := map[string]bool{"GET /v1/whoami": true, "GET /v1/board": true, "GET /v1/events": true, "GET /v1/workstreams": true,
				"GET /v1/proposals/{id}": true, "POST /v1/proposals/{id}/confirm": true, "POST /v1/proposals/{id}/decline": true,
				"POST /v1/items/{id}/assign": true, "POST /v1/items/{id}/unassign": true, "POST /v1/items/{id}/plan/approve": true,
				"POST /v1/items/{id}/plan/send-back": true, "POST /v1/flags/{id}/resolve": true}
			wildcard := regexp.MustCompile(`\{[^}]+\}`)
			for _, pattern := range api.RoutePatterns(f.eng, boardBrand()) {
				method, path, _ := strings.Cut(pattern, " ")
				if !strings.HasPrefix(path, "/v1/") || path == "/v1/auth/config" {
					continue
				}
				path = wildcard.ReplaceAllString(path, "I1")
				switch {
				case !allowed[pattern]:
					message := "not available to board sessions"
					if strings.HasSuffix(path, "/remote-task") || strings.HasSuffix(path, "/recoverable-runs") {
						message = "only available in-process"
					}
					run(row{name: "R7/R9 disallowed " + pattern, request: boardRequest{method: method, path: path, marked: true, origin: f.origin, cookies: []*http.Cookie{signed}}, status: 403, message: message})
				case pattern == "GET /v1/proposals/{id}":
					run(row{name: "R9 allowed " + pattern, request: read(path, signed), status: 404})
				case method == "GET":
					run(row{name: "R9 allowed " + pattern, request: read(path, signed), status: 200})
				}
			}
			ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "sam"))
			revokedWrite := f.signIn("sam", "sam-sub", time.Hour)
			revokedRead := f.signIn("sam", "sam-sub", time.Hour)
			f.request(boardRequest{method: "POST", path: "/v1/workstreams/default/owners/remove",
				authorization: "Bearer " + f.token("operator", "operator-sub", time.Hour), body: `{"actor":"sam"}`}).check(t, 200)
			assign := f.marked(boardAssign, revokedWrite)
			assign.body = `{"runner":"laptop"}`
			readBoard := read("/v1/board", revokedRead)
			run(
				row{name: "R7 revoked actor", request: assign, status: 403, cookies: []string{"-" + sessionCookie}, message: "no longer an operator or workstream owner"},
				row{name: "R7 revoked session dropped", request: assign, status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"},
				row{name: "R9 revoked actor", request: readBoard, status: 403, cookies: []string{"-" + sessionCookie}, message: "no longer an operator or workstream owner"},
				row{name: "R9 revoked session dropped", request: readBoard, status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"},
			)
			f.offset.Store(int64(time.Minute))
			run(row{name: "R7 expired", request: approve, status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"})
			expiredRead := f.signIn("pat", "pat-sub", time.Minute)
			f.offset.Add(int64(time.Minute))
			run(row{name: "R9 expired HEAD", request: update(read("/v1/board", expiredRead), func(r *boardRequest) { r.method = "HEAD" }), status: 401, cookies: []string{"-" + sessionCookie}})
			beforeRestart := f.signIn("pat", "pat-sub", time.Minute)
			f.use(anonymous, false)
			run(
				row{name: "R7 restarted", request: f.marked(boardAssign, beforeRestart), status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"},
				row{name: "R9 restarted despite anonymous reads", request: read("/v1/board", beforeRestart), status: 401, cookies: []string{"-" + sessionCookie}, message: "sign-in required"},
				row{name: "R10 anonymous read", request: read("/v1/board"), status: 200},
			)
			f.use(legacy, false)
			run(
				row{name: "R4 disabled route", request: f.marked(sessionSignOut, stale), status: 404},
				row{name: "R4 disabled write", request: approve, status: 403, message: "board actions need board sign-in"},
				row{name: "R4 cookie ignored", request: read("/v1/board", beforeRestart), status: 200},
			)
			f.use(off, false)
			run(
				row{name: "R3 disabled route", request: read(sessionStart, stale), status: 404},
				row{name: "R3 disabled write", request: approve, status: 403, message: "board actions need board sign-in"},
				row{name: "R3 actor header unchanged", request: update(read("/v1/whoami", stale), func(r *boardRequest) { r.actor = "other" }), status: 200, message: `"actor":"other"`},
			)
			f.use(off, true)
			run(row{name: "B0 auth off", request: read("/v1/auth/config", stale), status: 404})
			f.use(f.options, true)
			run(
				row{name: "B0 health", request: read("/healthz", stale), status: 200},
				row{name: "B0 readiness", request: read("/readyz", stale), status: 503},
				row{name: "B0 config", request: read("/v1/auth/config", stale), status: 200, message: `"browser_sessions":true`},
				row{name: "B0 marked POST", request: approve, status: 503},
				row{name: "B0 session route", request: f.marked(sessionStart, stale), status: 503},
			)
		})
	}
}

func TestBoardSessionsWhileEngineStarts(t *testing.T) {
	f := newBoardFixture(t, false)
	f.backend.Store(api.NewService(f.options))
	var deviceCalls atomic.Int64
	device := f.issuer.Device
	f.issuer.Device = func(form url.Values) map[string]any {
		deviceCalls.Add(1)
		return device(form)
	}
	session := &http.Cookie{Name: sessionCookie, Value: "old-session"}
	pending := &http.Cookie{Name: pendingCookie, Value: "old-pending-flow"}
	for _, request := range []boardRequest{
		f.marked(sessionStart), f.marked(sessionPoll, pending), f.marked(sessionSignOut, session),
		f.marked(boardAssign, session), {method: "GET", path: "/v1/board", cookies: []*http.Cookie{session}},
	} {
		t.Run(request.method+" "+request.path, func(t *testing.T) {
			before := f.eng.LastSeq()
			response := f.request(request)
			response.check(t, 503)
			failure := boardDecode[flow.Error](t, response)
			if response.header.Get("Retry-After") != "1" || failure.Code != "unavailable" || failure.Message != "metronome is starting" {
				t.Fatalf("unexpected startup response: %v, %+v", response.header, failure)
			}
			if f.eng.LastSeq() != before || deviceCalls.Load() != 0 {
				t.Fatal("startup board request wrote events or contacted the device endpoint")
			}
		})
	}
}

func TestBoardDeviceFlow(t *testing.T) {
	f := newBoardFixture(t, false)
	seq := f.eng.LastSeq()
	f.request(f.marked(sessionPoll)).check(t, 401)
	f.request(f.marked(sessionPoll, &http.Cookie{Name: pendingCookie, Value: "unknown"})).check(t, 401, "-"+pendingCookie)
	stale := &http.Cookie{Name: sessionCookie, Value: "stale"}
	response := f.request(f.marked(sessionStart, stale))
	response.check(t, 200, pendingCookie)
	device := boardDecode[map[string]any](t, response)
	if interval := f.waitForIssuer(); interval != 5*time.Second || device["interval"] != float64(5) ||
		device["user_code"] != "EXAMPLE" || device["verification_uri"] != f.issuer.URL+"/verify" ||
		device["verification_uri_complete"] != *f.complete.Load() || device["expires_in"] != float64(600) || device["device_code"] != nil {
		t.Fatalf("unexpected device flow response: %v", device)
	}
	pending := response.cookies[0]
	for range 2 {
		f.advance <- struct{}{}
		f.waitForIssuer()
		f.request(f.marked(sessionPoll, pending, stale)).check(t, 202)
	}
	signed := f.finish(pending, map[string]any{"id_token": f.token("operator", "operator-sub", time.Minute), "refresh_token": "discard"})
	signed.check(t, 200, "-"+pendingCookie, sessionCookie)
	assertSessionShape(t, f.backend.Load())
	active := signed.cookies[1]
	f.request(f.marked(sessionSignOut, active)).check(t, 200, "-"+sessionCookie)
	f.request(boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{active}}).check(t, 401, "-"+sessionCookie)
	if f.eng.LastSeq() != seq {
		t.Fatal("device flow wrote events")
	}
	f.interval.Store(-1)
	for _, complete := range []string{"http://issuer.example.com/verify", f.issuer.URL + "/verify#fragment"} {
		f.complete.Store(&complete)
		response := f.started()
		device := boardDecode[map[string]any](t, response)
		if _, ok := device["verification_uri_complete"]; ok || device["interval"] != float64(5) {
			t.Fatalf("unexpected completion URL or interval: %v", device)
		}
		f.finish(response.cookies[0], map[string]any{"error": "access_denied"}).check(t, 401, "-"+pendingCookie)
	}
	pending = f.started().cookies[0]
	f.finish(pending, map[string]any{"error": "expired_token"}).check(t, 401, "-"+pendingCookie)
	pending = f.started().cookies[0]
	f.offset.Add(int64(10 * time.Minute))
	f.request(f.marked(sessionPoll, pending)).check(t, 401, "-"+pendingCookie)
	pending = f.started().cookies[0]
	f.finish(pending, map[string]any{"id_token": f.token("pat", "pat-sub", time.Minute)}).check(t, 403, "-"+pendingCookie)
	if f.eng.LastSeq() != seq {
		t.Fatal("device refusals wrote events")
	}
	operator := "Bearer " + f.token("operator", "operator-sub", time.Minute)
	f.request(boardRequest{method: "POST", path: "/v1/workstreams/default/owners/add", authorization: operator, body: `{"actor":"pat"}`}).check(t, 200)
	owner := f.signIn("pat", "pat-sub", time.Minute)
	f.request(boardRequest{method: "POST", path: "/v1/workstreams/default/owners/remove", authorization: operator, body: `{"actor":"pat"}`}).check(t, 200)
	seq = f.eng.LastSeq()
	read := boardRequest{method: "GET", path: "/v1/whoami", cookies: []*http.Cookie{owner}}
	f.request(read).check(t, 403, "-"+sessionCookie)
	f.request(read).check(t, 401, "-"+sessionCookie)
	if f.eng.LastSeq() != seq {
		t.Fatal("revoked-session requests wrote events")
	}
}

func assertSessionShape(t *testing.T, svc *api.Service) {
	t.Helper()
	if fields := api.StoredBoardSessionFields(svc); !reflect.DeepEqual(fields, []string{"Actor", "Issuer", "Subject", "Expires"}) {
		t.Fatalf("unexpected stored session fields: %v", fields)
	}
}

func TestBoardPendingCapAndLoopbackCookies(t *testing.T) {
	f := newBoardFixture(t, false)
	f.origin = "http://127.0.0.1:9000"
	f.options.BoardOrigin = f.origin
	f.use(f.options, false)
	for range 64 {
		f.request(f.marked(sessionStart)).check(t, 200, "metronome-pending")
		f.waitForIssuer()
	}
	f.request(f.marked(sessionStart)).check(t, 429)
	f.offset.Add(int64(10 * time.Minute))
	f.request(f.marked(sessionStart)).check(t, 200, "metronome-pending")
}

func TestBoardActionReplay(t *testing.T) {
	f := newBoardFixture(t, true)
	ok := boardRequireResult(t)
	ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
	ok(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Export", Owner: "pat"}}))
	ok(f.eng.StartPlan(t.Context(), "pat", "", "", "I1"))
	ok(f.eng.ProposePlan(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "example/app"}}, "pat"))
	owner := f.signIn("pat", "pat-sub", time.Hour)
	operator := f.signIn("operator", "operator-sub", time.Hour)
	sameActorDifferentSubject := f.signIn("pat", "different-sub", time.Hour)
	preApproval := f.request(boardRequest{method: "GET", path: "/v1/board", cookies: []*http.Cookie{owner}})
	preApproval.check(t, 200)
	board := boardDecode[api.Board](t, preApproval)
	checkLegacyBoard(t, preApproval, board)
	proposed := board.Proposals["I1"]
	if proposed.Source != "hand" || proposed.HandProposer != "planner" || proposed.Revision == 0 {
		t.Fatalf("unexpected board proposal: %+v", proposed)
	}
	approveJSON := fmt.Sprintf(`{"proposal_revision":%d}`, proposed.Revision)
	chosenTier := "1"
	approveWithTier := func(tier string) string {
		return fmt.Sprintf(`{"tier":%s,"proposal_revision":%d}`, tier, proposed.Revision)
	}
	const noAppend = 0
	call := func(cookie *http.Cookie, path, key, body string, status, appended int, message string) flow.Result {
		t.Helper()
		request := f.marked(path, cookie)
		request.key, request.body = key, body
		before := f.eng.LastSeq()
		response := f.request(request)
		response.check(t, status)
		if since := f.eng.EventsAfter(before, 0); len(since) != appended {
			t.Fatalf("%s/%s wrote %d events, want %d: %+v", path, key, len(since), appended, since)
		}
		if message != "" && !strings.Contains(string(response.data), message) {
			t.Fatalf("%s/%s missing %q in %s", path, key, message, response.data)
		}
		if status == 200 {
			return boardDecode[flow.Result](t, response)
		}
		return flow.Result{}
	}
	duplicate := func(first, second flow.Result) {
		t.Helper()
		if first.Duplicate || !second.Duplicate || len(first.Events) == 0 || !reflect.DeepEqual(first.Events, second.Events) {
			t.Fatalf("did not replay original events: %+v / %+v", first, second)
		}
	}
	staleRevision := fmt.Sprintf(`{"proposal_revision":%d}`, proposed.Revision+1)
	call(owner, boardApprove, "missing", `{}`, 400, noAppend, "proposal_revision is required")
	call(owner, boardApprove, "stale", staleRevision, 409, noAppend, "changed")
	first := call(owner, boardApprove, "approve", approveWithTier(chosenTier), 200, 2, "")
	alias := fmt.Sprintf(`{ "revision":%d, "tier":%s }`, proposed.Revision, chosenTier)
	duplicate(first, call(owner, boardApprove, "approve", alias, 200, noAppend, ""))
	call(owner, boardApprove, "approve", staleRevision, 409, noAppend, "different command or sign-in")
	call(owner, boardApprove, "repeat", approveJSON, 200, noAppend, "already approved")
	call(owner, boardApprove, "repeat-tier", approveWithTier(chosenTier), 200, noAppend, "already approved")
	call(owner, boardApprove, "other-tier", approveWithTier("3"), 409, noAppend, "already approved")
	call(operator, boardApprove, "other-actor", approveJSON, 409, noAppend, "already approved")
	assign := call(owner, boardAssign, "assign", `{"runner":"laptop"}`, 200, 1, "")
	duplicate(assign, call(owner, boardAssign, "assign", ` { "runner" : "laptop" } `, 200, noAppend, ""))
	call(owner, boardUnassign, "assign", `{}`, 409, noAppend, "different command or sign-in")
	call(owner, boardAssign, "assign", `{"runner":"other"}`, 409, noAppend, "different command or sign-in")
	call(operator, boardAssign, "assign", `{"runner":"laptop"}`, 409, noAppend, "different command or sign-in")
	call(sameActorDifferentSubject, boardAssign, "assign", `{"runner":"laptop"}`, 409, noAppend, "different command or sign-in")
	call(owner, boardAssign, "assign-noop", `{"runner":"laptop"}`, 200, noAppend, "")
	call(operator, boardAssign, "assign-operator", `{"runner":"laptop"}`, 200, 1, "")
	call(operator, boardUnassign, "unassign", ``, 200, 1, "")
	call(operator, boardUnassign, "unassign-noop", `{}`, 200, noAppend, "")
	cli := boardRequest{method: "POST", path: boardAssign, key: "cli", authorization: "Bearer " + f.token("pat", "pat-sub", time.Hour), body: `{"runner":"laptop"}`}
	response := f.request(cli)
	response.check(t, 200)
	cliAssign := boardDecode[flow.Result](t, response)
	if len(cliAssign.Events) != 1 || cliAssign.Events[0].Auth == nil || cliAssign.Events[0].Auth.Request != "" {
		t.Fatalf("unexpected CLI result: %+v", cliAssign)
	}
	cli.body = `{"runner":"other"}`
	response = f.request(cli)
	response.check(t, 200)
	duplicate(cliAssign, boardDecode[flow.Result](t, response))
	call(owner, boardAssign, "cli", `{"runner":"laptop"}`, 409, noAppend, "different command or sign-in")
	ok(f.eng.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "pat"))
	answer := call(owner, "/v1/flags/F2/resolve", "answer", `{"answer":"CSV","owner":"pat"}`, 200, 1, "")
	duplicate(answer, call(owner, "/v1/flags/F2/resolve", "answer", `{"owner":"pat","answer":"CSV"}`, 200, noAppend, ""))
	call(owner, "/v1/flags/F2/resolve", "answer-fresh", `{"answer":"CSV"}`, 409, noAppend, "already closed")
	call(owner, "/v1/flags/F2/resolve", "answer", `{"answer":"XML","owner":"pat"}`, 409, noAppend, "different command or sign-in")

	f.eng = checkLegacyEventReplay(t, f.eng, f.cfg, f.now, f.storage)
	f.use(f.options, false)
	newSession := f.signIn("pat", "pat-sub", time.Hour)
	duplicate(assign, call(newSession, boardAssign, "assign", `{"runner":"laptop"}`, 200, noAppend, ""))
	call(newSession, boardAssign, "assign", `{"runner":"other"}`, 409, noAppend, "different command or sign-in")
	call(newSession, boardUnassign, "assign", `{}`, 409, noAppend, "different command or sign-in")
	call(f.signIn("operator", "operator-sub", time.Hour), boardAssign, "assign", `{"runner":"laptop"}`, 409, noAppend, "different command or sign-in")
	call(f.signIn("pat", "different-sub", time.Hour), boardAssign, "assign", `{"runner":"laptop"}`, 409, noAppend, "different command or sign-in")
	otherIssuer := flow.WithSessionAuth(t.Context(), "https://other.example.com", "pat-sub", assign.Events[0].Auth.Request)
	beforeIssuer := f.eng.LastSeq()
	if _, err := f.eng.Assign(otherIssuer, "pat", "assign", "I1", "laptop"); flow.CodeOf(err) != flow.CodeConflict || f.eng.LastSeq() != beforeIssuer {
		t.Fatalf("different issuer did not conflict without writing events: %v", err)
	}
	call(newSession, boardApprove, "repeat-after-restart", approveJSON, 200, noAppend, "already approved")
	sendBack := fmt.Sprintf(`{"reason":"Needs more detail","revision":%d}`, proposed.Revision)
	call(newSession, "/v1/items/I1/plan/send-back", "send-back", sendBack, 200, 1, "")
	call(newSession, boardApprove, "after-send-back", approveJSON, 409, noAppend, "no proposed plan")
}

func TestBoardSendBackAutoApprovedPlan(t *testing.T) {
	f := newBoardFixture(t, true)
	ok := boardRequireResult(t)
	ok(f.eng.AddOwner(t.Context(), "operator", "", "default", "pat"))
	ok(f.eng.SetPlanGate(t.Context(), "operator", "", "default", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	ok(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "EXAMPLE-1", Title: "Auto plan", Owner: "pat", PredictedTier: new(1)}}))
	claim := f.request(boardRequest{method: "POST", path: "/v1/plan/claims", authorization: "Bearer " + f.token("planner", "planner-sub", time.Hour),
		body: `{"item_id":"I1","runner_id":"laptop"}`})
	claim.check(t, 200)
	proposal := f.request(boardRequest{method: "POST", path: "/v1/runs/R1/propose", authorization: "Bearer " + boardDecode[flow.Result](t, claim).RunToken,
		body: `{"item_id":"I1","slices":[{"title":"Auto plan","repo":"example/app"}]}`})
	proposal.check(t, 200)
	var revision int64
	f.eng.View(func(state *flow.State) {
		item := state.Items["I1"]
		if item.AutoApproval == nil || item.Status != flow.ItemExecuting || state.Slices["I1.1"].Status != flow.SliceQueued {
			t.Fatal("expected a queued, auto-approved plan")
		}
		revision = item.ProposalRevision
	})
	owner := f.signIn("pat", "pat-sub", time.Hour)
	sendBack := f.marked("/v1/items/I1/plan/send-back", owner)
	sendBack.body = fmt.Sprintf(`{"revision":%d,"reason":"Needs more detail"}`, revision)
	before := f.eng.LastSeq()
	f.request(sendBack).check(t, 200)
	events := f.eng.EventsAfter(before, 0)
	if len(events) != 2 || events[0].Type != flow.EvFlagResolved || events[1].Type != flow.EvPlanSentBack || events[1].Auth == nil || events[1].Auth.Request == "" {
		t.Fatalf("unexpected send-back events: %+v", events)
	}
	approve := f.marked(boardApprove, owner)
	approve.body = fmt.Sprintf(`{"proposal_revision":%d}`, revision)
	before = f.eng.LastSeq()
	f.request(approve).check(t, 409)
	if f.eng.LastSeq() != before {
		t.Fatal("obsolete revision wrote events")
	}
}

func checkLegacyEventReplay(t *testing.T, original *flow.Engine, cfg flow.Config, clock func() time.Time, storage *store.Memory) *flow.Engine {
	t.Helper()
	type previousAuth struct {
		Issuer   string `json:"issuer"`
		Subject  string `json:"subject"`
		RunToken string `json:"run_token,omitempty"`
	}
	type previousEvent struct {
		flow.Event
		Auth *previousAuth `json:"auth,omitempty"`
	}
	events, err := storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	var previous []previousEvent
	if err := json.Unmarshal(wire, &previous); err != nil {
		t.Fatal(err)
	}
	legacy := store.NewMemory()
	for _, event := range previous {
		if event.Auth != nil {
			event.Event.Auth = &flow.EventAuth{Issuer: event.Auth.Issuer, Subject: event.Auth.Subject, RunToken: event.Auth.RunToken}
		}
		if _, err := legacy.Append(t.Context(), []flow.Event{event.Event}); err != nil {
			t.Fatal(err)
		}
	}
	rolledBack, err := flow.NewEngine(t.Context(), cfg, legacy, clock)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := flow.NewEngine(t.Context(), cfg, storage, clock)
	if err != nil {
		t.Fatal(err)
	}
	original.View(func(want *flow.State) {
		rolledBack.View(func(got *flow.State) {
			if !reflect.DeepEqual(want.Items, got.Items) || !reflect.DeepEqual(want.Flags, got.Flags) || !reflect.DeepEqual(want.Slices, got.Slices) {
				t.Fatal("state changed after legacy auth decoding and replay")
			}
		})
	})
	return restarted
}
