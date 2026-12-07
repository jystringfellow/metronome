package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

const eligibleMember = `{"id":"U123","team_id":"T123","profile":{"email":"pat@example.com"},"is_email_confirmed":true,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false}`

type deliveryFixture struct {
	t       *testing.T
	engine  *flow.Engine
	storage *store.Memory
	now     time.Time
	id      string
	config  instance.Config
}

func newDeliveryFixture(t *testing.T, actor string) *deliveryFixture {
	t.Helper()
	f := &deliveryFixture{t: t, storage: store.NewMemory(), now: time.Now(), config: instance.Config{
		BoardURL: "https://board.example.com/nested/board",
		Auth:     &instance.Auth{ActorClaim: "email", ActorDomain: "example.com", RequireEmailVerified: true},
		Slack:    &instance.Slack{EmailDomains: []string{"example.com"}},
	}}
	f.restart()
	tier := 0
	f.ok(f.engine.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "private item", Owner: "pat", PredictedTier: &tier}}))
	f.propose(actor)
	return f
}

func (f *deliveryFixture) propose(actor string) {
	f.t.Helper()
	ctx := f.t.Context()
	raised := f.ok(f.engine.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "private question", actor))
	var flag struct {
		ID string `json:"flag_id"`
	}
	if err := json.Unmarshal(raised.Events[0].Data, &flag); err != nil {
		f.t.Fatal(err)
	}
	f.id = f.ok(f.engine.ProposeAction(flow.WithAuth(ctx, "https://login.example.com", "bot-id"), "bot", "", flow.ProposalRequest{
		Kind: flow.ProposalAnswer, FlagID: flag.ID, Args: json.RawMessage(`{"answer":"private answer"}`), Note: "private note",
	})).ProposalID
}

func (f *deliveryFixture) ok(result flow.Result, err error) flow.Result {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

func (f *deliveryFixture) restart() {
	f.t.Helper()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"pat"}
	engine, err := flow.NewEngine(f.t.Context(), cfg, f.storage, func() time.Time { return f.now })
	if err != nil {
		f.t.Fatal(err)
	}
	f.engine = engine
}

func (f *deliveryFixture) decideOnBoard(action string) {
	f.t.Helper()
	ctx := f.t.Context()
	issuer := oidctest.New(f.t)
	issuer.Token = func(url.Values) map[string]any {
		return map[string]any{"id_token": oidctest.Sign(f.t, "RS256", "first", map[string]any{
			"iss": issuer.URL, "aud": "metronome", "sub": "pat-id", "email": "pat@example.com",
			"email_verified": true, "exp": f.now.Add(time.Hour).Unix(),
		})}
	}
	const origin = "https://board.example.com"
	service := api.NewService(api.AuthOptions{
		Authenticator: oidc.Issuers{issuer.URL: {Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome",
			Mapping: oidc.Mapping{Claim: "email", Domain: "example.com", RequireEmailVerified: true}}},
		Config:      api.AuthConfig{Issuer: issuer.URL, ClientID: "board", CLIToken: "id_token"},
		BoardOrigin: origin, Context: ctx, Wait: func(context.Context, time.Duration) error { return nil },
	})
	service.Ready(f.engine, f.storage)
	post := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+path, strings.NewReader(`{}`))
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Metronome-Board", "1")
		r.Header.Set(api.HeaderRequestID, "board-decision")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		service.ServeHTTP(w, r)
		return w
	}
	started := post("/v1/session/start", nil)
	if started.Code != http.StatusOK {
		f.t.Fatalf("start board session: %s", started.Body)
	}
	pending := started.Result().Cookies()[0]
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); runtime.Gosched() {
		polled := post("/v1/session/poll", pending)
		if polled.Code == http.StatusAccepted {
			continue
		}
		if polled.Code != http.StatusOK {
			f.t.Fatalf("poll board session: %s", polled.Body)
		}
		for _, cookie := range polled.Result().Cookies() {
			if cookie.Name == "__Host-metronome-session" {
				decided := post("/v1/proposals/"+f.id+"/"+action, cookie)
				if decided.Code != http.StatusOK {
					f.t.Fatalf("board decision: %s", decided.Body)
				}
				return
			}
		}
		f.t.Fatal("board session cookie missing")
	}
	f.t.Fatal("board sign-in did not complete")
}

type deliverySlack struct {
	team, member string
	calls        map[string]int
	messages     []string
	failUpdate   bool
}

func (fake *deliverySlack) client(t *testing.T, proposalID string) *Client {
	t.Helper()
	fake.calls = make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		fake.calls[method]++
		switch method {
		case "auth.test":
			fmt.Fprintf(w, `{"ok":true,"team_id":%q}`, fake.team)
		case "users.lookupByEmail":
			if r.URL.Query().Get("email") != "pat@example.com" {
				t.Error("wrong lookup address")
			}
			fmt.Fprintf(w, `{"ok":true,"user":%s}`, fake.member)
		case "conversations.open":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, map[string]string{"users": "U123"}) {
				t.Error("invalid one-user open")
			}
			fmt.Fprint(w, `{"ok":true,"channel":{"id":"D123"}}`)
		case "chat.postMessage", "chat.update":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			text, _ := body["text"].(string)
			want := map[string]any{"channel": "D123", "text": text, "unfurl_links": false, "unfurl_media": false}
			if method == "chat.update" {
				want["ts"] = "123.0001"
				want["blocks"] = []any{}
			}
			if !reflect.DeepEqual(body, want) || !strings.HasSuffix(text, " <https://board.example.com/nested/board?proposal="+proposalID+"|Open on the board>") {
				t.Errorf("invalid message payload: %v", body)
			}
			fake.messages = append(fake.messages, strings.Split(text, " <")[0])
			if method == "chat.update" && fake.failUpdate {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, `{"ok":true,"channel":"D123","ts":"123.0001"}`)
		default:
			t.Errorf("unexpected Slack method %s", method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client := New("test-token")
	client.base = server.URL
	return client
}

func TestDeliveryRejectsUnverifiedRecipients(t *testing.T) {
	for _, test := range []struct {
		name, actor, from, to, skip string
		lookup                      bool
	}{
		{name: "unconfigured", actor: "pat", skip: "unconfigured"},
		{name: "auth off", actor: "pat", skip: "auth-off"},
		{name: "uppercase", actor: "Pat", skip: "invalid-actor"},
		{name: "malformed", actor: "pat@", skip: "invalid-actor"},
		{name: "outside domain", actor: "pat", skip: "domain-denied"},
		{"no user", "pat", eligibleMember, `null`, "no-user", true},
		{"unconfirmed", "pat", `"is_email_confirmed":true`, `"is_email_confirmed":false`, "identity-denied", true},
		{"missing confirmation", "pat", `"is_email_confirmed":true,`, "", "identity-denied", true},
		{"null confirmation", "pat", `"is_email_confirmed":true`, `"is_email_confirmed":null`, "identity-denied", true},
		{"guest", "pat", `"is_restricted":false`, `"is_restricted":true`, "identity-denied", true},
		{"one-channel guest", "pat", `"is_ultra_restricted":false`, `"is_ultra_restricted":true`, "identity-denied", true},
		{"bot", "pat", `"is_bot":false`, `"is_bot":true`, "identity-denied", true},
		{"external member", "pat", `"is_bot":false`, `"is_bot":false,"is_stranger":false,"is_external":true`, "identity-denied", true},
		{"workflow bot", "pat", `"is_bot":false`, `"is_bot":false,"is_workflow_bot":true`, "identity-denied", true},
		{"deleted", "pat", `"deleted":false`, `"deleted":true`, "identity-denied", true},
		{"missing membership flag", "pat", `"is_bot":false,`, "", "identity-denied", true},
		{"wrong workspace", "pat", `T123`, `T456`, "identity-denied", true},
		{"wrong email", "pat", `pat@example.com`, `other@example.com`, "identity-denied", true},
		{"lookalike email", "pat", `pat@example.com`, `p\u0430t@example.com`, "identity-denied", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t, test.actor)
			cfg := f.config
			switch test.name {
			case "unconfigured":
				cfg.Slack = nil
			case "auth off":
				cfg.Auth = nil
			case "outside domain":
				cfg.Auth.ActorDomain = ""
				f = newDeliveryFixture(t, "pat@example.net")
			}
			fake := &deliverySlack{team: "T123", member: strings.Replace(eligibleMember, test.from, test.to, 1)}
			counts, err := fake.client(t, f.id).Deliver(t.Context(), f.engine, cfg)
			wantCalls := map[string]int{}
			if test.lookup {
				wantCalls = map[string]int{"auth.test": 1, "users.lookupByEmail": 1}
			}
			if err != nil || counts.String() != "posted=0 updated=0 failed=0 skipped=map["+test.skip+":1]" || !reflect.DeepEqual(fake.calls, wantCalls) {
				t.Fatalf("pass %s, calls %v, error %v", counts, fake.calls, err)
			}
		})
	}
}

func TestDeliveryAcceptsMixedCaseProfileEmail(t *testing.T) {
	f := newDeliveryFixture(t, "pat")
	fake := &deliverySlack{team: "T123", member: strings.Replace(eligibleMember, `pat@example.com`, `Pat@Example.COM`, 1)}
	counts, err := fake.client(t, f.id).Deliver(t.Context(), f.engine, f.config)
	if err != nil || counts.Posted != 1 || counts.Failed != 0 || len(counts.Skipped) != 0 {
		t.Fatalf("pass %s: %v", counts, err)
	}
}

func TestDeliveryReplaysOneReceiptThroughDecision(t *testing.T) {
	for _, decision := range []string{"confirm", "decline", "expire", "withdraw", "stale"} {
		t.Run(decision, func(t *testing.T) {
			f := newDeliveryFixture(t, "pat")
			fake := &deliverySlack{team: "T123", member: eligibleMember}
			client := fake.client(t, f.id)
			pass := func(posted, updated int) {
				t.Helper()
				counts, err := client.Deliver(t.Context(), f.engine, f.config)
				if err != nil || counts.Posted != posted || counts.Updated != updated || counts.Failed != 0 || len(counts.Skipped) != 0 {
					t.Fatalf("pass %s: %v", counts, err)
				}
			}
			pass(1, 0)
			pass(0, 0)
			initial, _ := f.engine.SlackProposal(f.id)
			var status string
			switch decision {
			case "confirm":
				f.decideOnBoard(decision)
				status = "Confirmed and applied."
			case "decline":
				f.decideOnBoard(decision)
				status = "Declined."
			case "expire":
				f.now = f.now.Add(f.engine.Config().AskTimeout + time.Second)
				pass(0, 0)
				f.ok(f.engine.Tick(t.Context()))
				status = "Expired."
			case "withdraw":
				f.ok(f.engine.WithdrawAction(flow.WithAuth(t.Context(), "https://login.example.com", "bot-id"), "bot", "withdraw", f.id, "private reason"))
				status = "Withdrawn."
			case "stale":
				f.ok(f.engine.ResolveFlag(t.Context(), "pat", "resolve", "F1", "different private answer"))
				status = "No longer actionable."
			}
			f.restart()
			fake.team = "T456"
			counts, err := client.Deliver(t.Context(), f.engine, f.config)
			if err != nil || counts.Skipped["workspace-changed"] != 1 || fake.calls["chat.update"] != 0 {
				t.Fatalf("workspace change: %s %v", counts, err)
			}
			fake.team = "T123"
			fake.failUpdate = true
			counts, err = client.Deliver(t.Context(), f.engine, f.config)
			failed, _ := f.engine.SlackProposal(f.id)
			if err == nil || counts.Failed != 1 || failed.Receipt != initial.Receipt {
				t.Fatalf("failed update: %s %v, receipt %+v", counts, err, failed.Receipt)
			}
			fake.failUpdate = false
			pass(0, 1)
			f.restart()
			pass(0, 0)
			latest, _ := f.engine.SlackProposal(f.id)
			wantReceipt := initial.Receipt
			wantReceipt.Revision = latest.Revision
			if latest.Receipt != wantReceipt || latest.Revision <= initial.Revision || fake.calls["conversations.open"] != 1 || fake.calls["chat.postMessage"] != 1 ||
				!reflect.DeepEqual(fake.messages, []string{"Metronome: Pending confirmation.", "Metronome: " + status, "Metronome: " + status}) {
				t.Fatalf("latest %+v; calls %v; messages %v", latest, fake.calls, fake.messages)
			}
		})
	}
}

func TestDeliveryRechecksUncertainSlackReceiptBeforeWriting(t *testing.T) {
	for _, test := range []struct {
		hook   string
		update bool
	}{
		{hook: "conversations.open"},
		{hook: "auth.test", update: true},
	} {
		t.Run(test.hook, func(t *testing.T) {
			ctx := t.Context()
			f := newDeliveryFixture(t, "pat")
			fake := &deliverySlack{team: "T123", member: eligibleMember}
			client := fake.client(t, f.id)
			if test.update {
				counts, err := client.Deliver(ctx, f.engine, f.config)
				if err != nil || counts.Posted != 1 {
					t.Fatalf("could not send initial proposal: %s, %v", counts, err)
				}
				f.ok(f.engine.ResolveFlag(ctx, "pat", "resolve", "F1", "different answer"))
			}
			storage := &askTestStore{Store: f.storage, digestFault: "lost ack and read"}
			engine, err := flow.NewEngine(ctx, f.engine.Config(), storage, func() time.Time { return f.now })
			if err != nil {
				t.Fatal(err)
			}
			setting := f.ok(engine.SetSlackPreference(flow.WithAuth(ctx, "https://login.example.com", "sam-id"), "sam", "", flow.SlackPreference{Mode: "digest", Every: "1h"}))
			receipt := flow.SlackDigestSent{SlackDigestKey: flow.SlackDigestKey{Person: "sam", BasisSeq: setting.Events[0].Seq}, Channel: "DSAM", TS: "123.0002", Listed: 1}
			candidates := engine.SlackProposals()
			if len(candidates) != 1 || candidates[0].ID != f.id {
				t.Fatalf("expected proposal to be eligible: %+v", candidates)
			}
			injected := false
			client.http.Transport = askTransport(func(req *http.Request) (*http.Response, error) {
				if !injected && req.URL.Path == "/"+test.hook {
					injected = true
					if _, err := engine.RecordSlackDigestSent(ctx, receipt); err == nil || !storage.digestReadLost {
						t.Fatal("receipt commit did not become uncertain")
					}
				}
				return http.DefaultTransport.RoundTrip(req)
			})
			before := len(fake.messages)
			counts, err := client.Deliver(ctx, engine, f.config)
			if !injected || err != nil || counts.Skipped["proposal-changed"] != 1 || len(fake.messages) != before {
				t.Fatalf("proposal delivery was not blocked by an uncertain receipt: %s, %v, messages %v", counts, err, fake.messages)
			}
			if got, ok := engine.SlackProposal(f.id); !ok || got != candidates[0] {
				t.Fatalf("Socket Mode proposal read changed during uncertainty: %+v, %v", got, ok)
			}
			storage.digestReadLost = false
			if result := f.ok(engine.RecordSlackDigestSent(ctx, receipt)); !result.Duplicate || len(storage.digestAttempts) != 1 {
				t.Fatalf("receipt was not reconciled without another append: %+v", result)
			}
			counts, err = client.Deliver(ctx, engine, f.config)
			if err != nil || counts.Posted+counts.Updated != 1 || (counts.Updated == 1) != test.update || len(fake.messages) != before+1 {
				t.Fatalf("proposal delivery did not resume after reconciliation: %s, %v, messages %v", counts, err, fake.messages)
			}
		})
	}
}

func TestDeliveryIsLinkOnlyAtEveryTierAuthority(t *testing.T) {
	for _, test := range []struct {
		name  string
		tier  *int
		reset bool
	}{
		{name: "unconfirmed"},
		{name: "confirmed zero", tier: new(0)},
		{name: "confirmed three", tier: new(3)},
		{name: "reset", tier: new(3), reset: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t, "pat")
			ctx := t.Context()
			if test.tier != nil {
				f.ok(f.engine.StartPlan(ctx, "pat", "", "default", "I1"))
				f.ok(f.engine.ProposePlan(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "private slice", Repo: "example/app"}}, "pat"))
				f.ok(f.engine.ApprovePlan(ctx, "pat", "", "I1", test.tier))
				if test.reset {
					f.ok(f.engine.SendBackPlan(ctx, "pat", "", "I1", "needs revision"))
				}
				f.propose("pat")
			}
			f.engine.View(func(st *flow.State) {
				item := st.Items["I1"]
				confirmed := test.tier != nil && !test.reset
				if (item.PlanApprovedBy != "") != confirmed || (confirmed && item.ConfirmedTier != *test.tier) || (!confirmed && item.ConfirmedTier != 0) {
					t.Fatalf("incorrect fixture tier: %d approved by %q", item.ConfirmedTier, item.PlanApprovedBy)
				}
			})
			fake := &deliverySlack{team: "T123", member: eligibleMember}
			counts, err := fake.client(t, f.id).Deliver(ctx, f.engine, f.config)
			if err != nil || counts.Posted != 1 || !reflect.DeepEqual(fake.messages, []string{"Metronome: Pending confirmation."}) {
				t.Fatalf("not link-only: %s, %v, %v", counts, fake.messages, err)
			}
		})
	}
}

func TestDeliveryRejectsOccupiedPostKey(t *testing.T) {
	f := newDeliveryFixture(t, "pat")
	key := flow.SlackRequestID(f.id, false, 0)
	f.ok(f.engine.RaiseFlag(t.Context(), "bot", key, flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "other action", "pat"))
	fake := &deliverySlack{team: "T123", member: eligibleMember}
	counts, err := fake.client(t, f.id).Deliver(t.Context(), f.engine, f.config)
	if err == nil || counts.Failed != 1 || !reflect.DeepEqual(fake.calls, map[string]int{"auth.test": 1}) {
		t.Fatalf("pass %s, calls %v, error %v", counts, fake.calls, err)
	}
}
