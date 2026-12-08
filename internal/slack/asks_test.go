package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

type askTransport func(*http.Request) (*http.Response, error)

func (fake askTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fake(req) }

type askWrite struct{ method, channel, ts, text string }

type askSlack struct {
	team    string
	hook    func(method string)
	writes  []askWrite
	calls   map[string]int
	limited string
	latency map[string]time.Duration
}

func (fake *askSlack) client() *Client {
	fake.calls = make(map[string]int)
	fake.team = "T123"
	return NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
		method := strings.TrimPrefix(req.URL.Path, "/api/")
		fake.calls[method]++
		if fake.hook != nil {
			fake.hook(method)
		}
		resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
		var text string
		if fake.limited == method {
			resp.StatusCode = 429
			resp.Header.Set("Retry-After", "15")
			resp.Body = io.NopCloser(strings.NewReader("private response"))
			return resp, nil
		}
		switch method {
		case "auth.test":
			text = fmt.Sprintf(`{"ok":true,"team_id":%q}`, fake.team)
		case "users.lookupByEmail":
			email := req.URL.Query().Get("email")
			person, _, _ := strings.Cut(email, "@")
			text = `{"ok":false,"error":"users_not_found"}`
			if person != "missing" {
				text = fmt.Sprintf(`{"ok":true,"user":{"id":%q,"team_id":%q,"profile":{"email":%q},"is_email_confirmed":%t,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false}}`,
					"U"+strings.Map(func(c rune) rune {
						if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
							return c
						}
						return -1
					}, strings.ToUpper(person)), fake.team, email, person != "denied")
			}
		case "conversations.open":
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			text = fmt.Sprintf(`{"ok":true,"channel":{"id":%q}}`, "D"+body["users"][1:])
		case "chat.postMessage", "chat.update":
			var body struct{ Channel, TS, Text string }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			if method == "chat.postMessage" {
				body.TS = fmt.Sprintf("123.%06d", len(fake.writes)+1)
			}
			fake.writes = append(fake.writes, askWrite{method, body.Channel, body.TS, body.Text})
			text = fmt.Sprintf(`{"ok":true,"channel":%q,"ts":%q}`, body.Channel, body.TS)
		default:
			return nil, errors.New("unexpected Slack method")
		}
		if delay := fake.latency[method]; delay > 0 {
			time.Sleep(delay)
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
		}
		resp.Body = io.NopCloser(strings.NewReader(text))
		return resp, nil
	}))
}

type askTestStore struct {
	flow.Store
	fail           bool
	digestFault    string
	digestReadLost bool
	digestAttempts []flow.Event
}

func (st *askTestStore) Load(ctx context.Context) ([]flow.Event, error) {
	if st.digestReadLost {
		return nil, errors.New("digest receipt read failed")
	}
	return st.Store.Load(ctx)
}

func (st *askTestStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st.fail && len(events) == 1 && events[0].Type == flow.EvSlackAskMessage {
		return nil, errors.New("receipt append failed")
	}
	if len(events) == 1 && events[0].Type == flow.EvSlackDigestSent {
		st.digestAttempts = append(st.digestAttempts, events[0])
		switch st.digestFault {
		case "reject":
			return nil, errors.New("digest append rejected before commit")
		case "lost ack", "lost ack and read":
			if _, err := st.Store.Append(ctx, events); err != nil {
				return nil, err
			}
			st.digestReadLost = st.digestFault == "lost ack and read"
			return nil, errors.New("digest append committed without acknowledgement")
		}
	}
	return st.Store.Append(ctx, events)
}

type askFixture struct {
	test   *testing.T
	eng    *flow.Engine
	st     *askTestStore
	fake   *askSlack
	sender *AskSender
	cfg    instance.Config
	now    time.Time
}

func newAskFixture(t *testing.T) *askFixture {
	t.Helper()
	return newAskFixtureWithStore(t, store.NewMemory())
}

func newAskFixtureWithStore(t *testing.T, storage flow.Store) *askFixture {
	return newAskFixtureWithRef(t, storage, "ACME-1")
}

func newAskFixtureWithRef(t *testing.T, storage flow.Store, ref string) *askFixture {
	t.Helper()
	fake := &askSlack{}
	fixture := &askFixture{test: t, st: &askTestStore{Store: storage}, fake: fake, sender: NewAskSender(fake.client()), now: time.Now(),
		cfg: instance.Config{BoardURL: "https://board.example.com/nested%20path/", Slack: &instance.Slack{EmailDomains: []string{"example.com"}},
			Auth: &instance.Auth{ActorClaim: "email", RequireEmailVerified: true}}}
	fixture.restart()
	fixture.must(fixture.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: ref, Title: "Export", Owner: "pat@example.com"}}))
	return fixture
}

func (f *askFixture) restart() {
	f.test.Helper()
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"operator"}
	var err error
	f.eng, err = flow.NewEngine(f.test.Context(), cfg, f.st, func() time.Time { return f.now })
	if err != nil {
		f.test.Fatal(err)
	}
}

func (f *askFixture) must(result flow.Result, err error) flow.Result {
	f.test.Helper()
	if err != nil {
		f.test.Fatal(err)
	}
	return result
}

func (f *askFixture) raise(owner string) string {
	f.test.Helper()
	result := f.must(f.eng.RaiseFlag(f.test.Context(), "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Tell me", owner))
	var flag struct {
		FlagID string `json:"flag_id"`
	}
	if err := json.Unmarshal(result.Events[0].Data, &flag); err != nil {
		f.test.Fatal(err)
	}
	return flag.FlagID
}

func (f *askFixture) deliver() AskCounts { return f.sender.Deliver(f.test.Context(), f.eng, f.cfg) }

func (f *askFixture) mode(person, mode string) {
	f.test.Helper()
	f.must(f.eng.SetSlackPreference(flow.WithAuth(f.test.Context(), "https://issuer.example.com", person), person, "", flow.SlackPreference{Mode: mode}))
}

func TestSlackAskSenderMovesAndOptOut(t *testing.T) {
	f := newAskFixture(t)
	ctx := t.Context()
	flag := f.raise("")
	f.mode("pat@example.com", "off")
	if counts := f.deliver(); counts.Skipped["off"] != 1 || len(f.fake.writes) != 0 {
		t.Fatalf("opt-out did not skip the open ask: %+v", counts)
	}
	f.mode("pat@example.com", "each")
	f.deliver()
	f.mode("pat@example.com", "off")
	beforeIdle := maps.Clone(f.fake.calls)
	if counts := f.deliver(); len(counts.Skipped) != 0 || !maps.Equal(f.fake.calls, beforeIdle) {
		t.Fatalf("delivered ask was scanned or counted after opt-out: %+v, calls %v before %v", counts, f.fake.calls, beforeIdle)
	}
	f.must(f.eng.SetOwner(ctx, "operator", "", "I1", "sam@example.com"))
	f.deliver()
	f.must(f.eng.SetOwner(ctx, "operator", "", "I1", "pat@example.com"))
	if counts := f.deliver(); counts.Skipped["off"] != 1 || len(f.fake.writes) != 4 {
		t.Fatalf("opted-out return span posted, or historical edits did not run: %+v %v", counts, f.fake.writes)
	}
	f.mode("pat@example.com", "each")
	if counts := f.deliver(); len(counts.Skipped) != 0 {
		t.Fatalf("stale skip gauge: %+v", counts)
	}
	f.mode("pat@example.com", "off")
	f.must(f.eng.ResolveFlag(ctx, "pat@example.com", "", flag, "never include answer text"))
	if counts := f.deliver(); len(counts.Skipped) != 0 {
		t.Fatalf("closed ask counted as skipped: %+v", counts)
	}
	writes := f.fake.writes
	if len(writes) != 6 {
		t.Fatal(writes)
	}
	for step, want := range []struct{ method, channel, text string }{
		{"chat.postMessage", "DPAT", "Tell me"}, {"chat.update", "DPAT", "Moved to sam@example.com"},
		{"chat.postMessage", "DSAM", "Tell me"}, {"chat.update", "DSAM", "Moved to pat@example.com"},
		{"chat.postMessage", "DPAT", "Tell me"}, {"chat.update", "DPAT", "Answered by pat@example.com"},
	} {
		got := writes[step]
		if got.method != want.method || got.channel != want.channel || !strings.Contains(got.text, want.text) || strings.Contains(got.text, "never include answer text") {
			t.Fatalf("write %d: %+v", step, got)
		}
		if step%2 == 1 && writes[step-1].ts != got.ts {
			t.Fatalf("edited a different message: %+v", got)
		}
	}
	if writes[0].ts == writes[4].ts {
		t.Fatal("returning owner reused the old message")
	}
}

func TestSlackAskSenderMoveToNoOwner(t *testing.T) {
	f := newAskFixture(t)
	flag := f.raise("")
	f.deliver()
	data, err := json.Marshal(map[string]any{"item_id": "I1", "previous": "pat@example.com", "owner": "", "flags": []string{flag}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Append(t.Context(), []flow.Event{{ID: "unassign", Type: flow.EvItemOwnerChanged, At: f.now, Actor: "operator", Data: data}}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	counts := f.deliver()
	if counts.Posted != 0 || counts.Updated != 1 || len(counts.Skipped) != 1 || counts.Skipped["no_owner"] != 1 || len(f.fake.writes) != 2 {
		t.Fatalf("unexpected unassignment delivery: %+v %v", counts, f.fake.writes)
	}
	if edit, post := f.fake.writes[1], f.fake.writes[0]; !strings.HasPrefix(edit.text, "No longer assigned.\nMetronome:") || edit.channel != post.channel || edit.ts != post.ts {
		t.Fatalf("old message was not edited for unassignment: %+v", edit)
	}
}

func TestSlackAskChangesBeforeAndDuringPost(t *testing.T) {
	for _, test := range []struct{ method, change, owner, want string }{
		{"conversations.open", "close", "", ""},
		{"conversations.open", "move to ineligible owner", "missing@example.com", ""},
		{"conversations.open", "move to eligible owner", "sam@example.com", "DSAM"},
		{"chat.postMessage", "close", "", "Answered by pat@example.com"},
		{"chat.postMessage", "move then close", "sam@example.com", "Moved to sam@example.com"},
	} {
		t.Run(test.method+"/"+test.change, func(t *testing.T) {
			f := newAskFixture(t)
			flag := f.raise("")
			f.fake.hook = func(called string) {
				if called != test.method {
					return
				}
				f.fake.hook = nil
				if test.owner != "" {
					f.must(f.eng.SetOwner(t.Context(), "operator", "", "I1", test.owner))
					if test.method == "chat.postMessage" {
						f.must(f.eng.ResolveFlag(t.Context(), test.owner, "", flag, "secret answer"))
					}
				} else {
					f.must(f.eng.ResolveFlag(t.Context(), "pat@example.com", "", flag, "secret answer"))
				}
			}
			f.st.fail = test.method == "chat.postMessage"
			counts := f.deliver()
			if test.method == "conversations.open" {
				if len(f.fake.writes) != 0 {
					t.Fatalf("obsolete unsent span posted or edited: %v", f.fake.writes)
				}
				f.deliver()
				if test.want == "" {
					if len(f.fake.writes) != 0 || f.fake.calls["conversations.open"] != 1 {
						t.Fatalf("wrote to a closed or ineligible span: %v; calls %v", f.fake.writes, f.fake.calls)
					}
				} else if len(f.fake.writes) != 1 || f.fake.writes[0].method != "chat.postMessage" ||
					f.fake.writes[0].channel != test.want || !strings.Contains(f.fake.writes[0].text, "Tell me") {
					t.Fatalf("expected only a post to the eligible successor: %v", f.fake.writes)
				}
				return
			}
			if counts.Pending != 1 || len(f.fake.writes) != 1 {
				t.Fatalf("late post did not stay pending: %+v, %v", counts, f.fake.writes)
			}
			f.st.fail = false
			if counts := f.deliver(); counts.Pending != 0 || len(f.fake.writes) != 2 {
				t.Fatalf("receipt retry did not reconcile: %+v, %v", counts, f.fake.writes)
			}
			post, edit := f.fake.writes[0], f.fake.writes[1]
			if post.method != "chat.postMessage" || post.channel != "DPAT" || edit.method != "chat.update" ||
				edit.channel != post.channel || edit.ts != post.ts || !strings.Contains(edit.text, test.want) || strings.Contains(edit.text, "secret answer") {
				t.Fatalf("late receipt failed to reconcile: %v", f.fake.writes)
			}
		})
	}
}

func TestSlackAskLookupFailuresAreNotSkips(t *testing.T) {
	for _, method := range []string{"auth.test", "users.lookupByEmail"} {
		t.Run(method, func(t *testing.T) {
			f := newAskFixture(t)
			f.raise("")
			f.mode("pat@example.com", "off")
			if counts := f.deliver(); counts.Skipped["off"] != 1 {
				t.Fatalf("expected verified opt-out: %+v", counts)
			}
			f.fake.limited = method
			if counts := f.deliver(); counts.Failed != 1 || len(counts.Skipped) != 0 || len(f.fake.writes) != 0 {
				t.Fatalf("failed verification counted as a skip: %+v", counts)
			}
		})
	}
}

func TestSlackAskPendingRetryAndRestart(t *testing.T) {
	f := newAskFixture(t)
	f.raise("")
	f.raise("")
	f.sender.capacity = 1
	f.st.fail = true
	if first := f.deliver(); first.Pending != 1 || first.Failed != 1 || len(f.fake.writes) != 1 || f.fake.calls["conversations.open"] != 1 {
		t.Fatalf("unexpected first pass: %+v %v", first, f.fake.writes)
	}
	if retry := f.deliver(); retry.Pending != 1 || len(f.fake.writes) != 1 || f.fake.calls["conversations.open"] != 1 {
		t.Fatalf("retried Slack or posted with a full pending list: %+v", retry)
	}
	f.mode("pat@example.com", "off")
	if retry := f.deliver(); retry.Pending != 1 || retry.Skipped["off"] != 1 || len(f.fake.writes) != 1 || f.fake.calls["conversations.open"] != 1 {
		t.Fatalf("expected pending and undelivered asks to count separately: %+v", retry)
	}
	f.mode("pat@example.com", "each")
	f.st.fail = false
	if counts := f.deliver(); counts.Pending != 0 || len(f.fake.writes) != 2 {
		t.Fatalf("failed to drain pending storage and send the next post: %+v", counts)
	}
	f.restart()
	f.sender = NewAskSender(f.sender.client)
	if counts := f.deliver(); len(f.fake.writes) != 2 || counts.Posted != 0 {
		t.Fatalf("replayed a Slack post: %+v", counts)
	}
}

func TestSlackAskPendingPostIsNotScanned(t *testing.T) {
	f := newAskFixture(t)
	f.raise("")
	f.st.fail = true
	if counts := f.deliver(); counts.Posted != 1 || counts.Pending != 1 {
		t.Fatalf("expected a post pending receipt: %+v", counts)
	}
	f.mode("pat@example.com", "off")
	beforeRetry := maps.Clone(f.fake.calls)
	if counts := f.deliver(); counts.Pending != 1 || len(counts.Skipped) != 0 || !maps.Equal(f.fake.calls, beforeRetry) {
		t.Fatalf("pending post was scanned or counted as a skip: %+v, calls %v before %v", counts, f.fake.calls, beforeRetry)
	}
}

func TestSlackAskSkipsAndMethodCooldownDoNotBlockProposal(t *testing.T) {
	f := newAskFixture(t)
	ctx := t.Context()
	f.sender.client.now = func() time.Time { return f.now }
	for _, person := range []string{"missing@example.com", "denied@example.com", "Pat@example.com", "pat@other.example.com"} {
		f.raise(person)
		f.mode(person, "off")
	}
	if got := f.deliver().Skipped; len(got) != 4 || got["no-user"] != 1 || got["identity-denied"] != 1 || got["invalid-actor"] != 1 || got["domain-denied"] != 1 {
		t.Fatalf("unexpected skip precedence: %v", got)
	}
	if f.fake.calls["conversations.open"] != 0 || len(f.fake.writes) != 0 {
		t.Fatalf("ineligible identities received Slack action details: %v", f.fake.writes)
	}
	first := f.raise("")
	f.deliver()
	f.must(f.eng.ResolveFlag(ctx, "pat@example.com", "", first, "secret answer"))
	for range askBatch + 3 {
		f.raise("")
	}
	f.fake.limited = "chat.update"
	if counts := f.deliver(); counts.Failed != 1 || counts.Posted != askBatch {
		t.Fatalf("edit cooldown stopped unrelated ask posts: %+v", counts)
	}
	flag := f.raise("")
	f.must(f.eng.ProposeAction(flow.WithAuth(ctx, "https://issuer.example.com", "bot"), "bot", "", flow.ProposalRequest{Kind: flow.ProposalAnswer, FlagID: flag, Args: json.RawMessage(`{"answer":"private proposal"}`)}))
	f.fake.limited = ""
	counts, err := f.sender.client.Deliver(ctx, f.eng, f.cfg)
	if err != nil || counts.Posted != 1 {
		t.Fatalf("ask failures/backlog blocked a proposal: %+v %v", counts, err)
	}
	if counts := f.deliver(); f.fake.calls["chat.update"] != 1 || counts.Posted != 4 {
		t.Fatalf("cooldown hit Slack or backlog failed to progress: %+v %v", counts, f.fake.calls)
	}
	f.now = f.now.Add(15 * time.Second)
	if counts := f.deliver(); counts.Updated != 1 || f.fake.calls["chat.update"] != 2 {
		t.Fatalf("edit did not retry after method cooldown: %+v", counts)
	}
}

func TestSlackAskBacklogKeepsAcknowledgementsAtPhaseBoundary(t *testing.T) {
	for _, test := range []struct {
		name          string
		backlog       int
		sharedLimiter bool
	}{
		{"steady latency", 38, false},
		{"shared limiter recovery", 34, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAskFixture(t)
				ctx := t.Context()
				var old string
				if test.sharedLimiter {
					old = f.raise("")
					if counts := f.deliver(); counts.Posted != 1 {
						t.Fatalf("missing initial post: %+v", counts)
					}
				}
				flags := make(map[string]bool)
				var last string
				for range test.backlog {
					last = f.raise("")
					flags[last] = true
				}
				f.fake.latency = map[string]time.Duration{
					"conversations.open": 63 * time.Millisecond,
					"chat.postMessage":   65 * time.Millisecond,
				}
				if test.sharedLimiter {
					f.must(f.eng.ProposeAction(flow.WithAuth(ctx, "https://issuer.example.com", "bot"), "bot", "", flow.ProposalRequest{
						Kind: flow.ProposalAnswer, FlagID: last, Args: json.RawMessage(`{"answer":"private proposal"}`),
					}))
					if counts, err := f.sender.client.Deliver(ctx, f.eng, f.cfg); err != nil || counts.Posted != 1 ||
						!strings.Contains(f.fake.writes[len(f.fake.writes)-1].text, "?proposal=") {
						t.Fatalf("proposal was not posted ahead of backlog: %+v, %v", counts, err)
					}
					f.fake.limited = "chat.postMessage"
					f.deliver()
					f.fake.limited = ""
					attempts := f.fake.calls["chat.postMessage"]
					f.must(f.eng.ResolveFlag(ctx, "pat@example.com", "", old, "private answer"))
					if counts := f.deliver(); counts.Updated != 1 || f.fake.calls["chat.postMessage"] != attempts {
						t.Fatalf("post cooldown should permit edits but suppress posts: %+v", counts)
					}
					time.Sleep(15 * time.Second)
				}
				firstWrite := len(f.fake.writes)
				f.deliver()
				if admitted := len(f.fake.writes) - firstWrite; admitted < 1 || admitted >= test.backlog {
					t.Fatalf("first pass should deliver only a bounded part of the backlog, got %d posts", admitted)
				}
				for range 5 {
					f.deliver()
				}
				receipts := make(map[string]string)
				events, err := f.st.Load(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if event.Type != flow.EvSlackAskMessage {
						continue
					}
					var msg flow.SlackAskMessage
					if err := json.Unmarshal(event.Data, &msg); err != nil {
						t.Fatal(err)
					}
					if flags[msg.FlagID] && msg.Op == flow.SlackAskPost {
						receipts[msg.TS] = msg.FlagID
					}
				}
				if len(receipts) != test.backlog {
					t.Fatalf("backlog did not converge: %d receipts for %d asks", len(receipts), test.backlog)
				}
				for _, write := range f.fake.writes[firstWrite:] {
					if write.method != "chat.postMessage" || receipts[write.ts] == "" {
						t.Errorf("Slack accepted a write that was not receipted: %+v", write)
					}
				}
				if accepted := len(f.fake.writes) - firstWrite; accepted != test.backlog {
					t.Errorf("Slack accepted %d posts for %d asks", accepted, test.backlog)
				}
			})
		})
	}
}

func TestSlackAskCloseResolutionAndWorkspace(t *testing.T) {
	for _, test := range []struct{ name, resolution, want string }{
		{"closed", "closed_without_answer", "Closed without answer by operator."},
		{"legacy", "", "Resolved by operator."},
		{"timeout", "", "Timed out."},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAskFixture(t)
			flag := f.raise("")
			f.deliver()
			if test.name == "timeout" {
				f.now = f.now.Add(f.eng.Config().AskTimeout)
				f.must(f.eng.Tick(t.Context()))
			} else {
				data, _ := json.Marshal(map[string]string{"flag_id": flag, "answer": "never include answer text", "resolution": test.resolution})
				events := []flow.Event{{ID: "close", Type: flow.EvFlagResolved, Actor: "operator", At: f.now, Data: data}}
				if _, err := f.st.Append(t.Context(), events); err != nil {
					t.Fatal(err)
				}
				f.restart()
			}
			f.fake.team = "TNEW"
			f.deliver()
			if len(f.fake.writes) != 1 {
				t.Fatal("edited using the wrong Slack workspace")
			}
			f.fake.team = "T123"
			f.deliver()
			if len(f.fake.writes) != 2 || !strings.HasPrefix(f.fake.writes[1].text, test.want+"\nMetronome:") || strings.Contains(f.fake.writes[1].text, "never include answer text") {
				t.Fatalf("unexpected resolution edit: %v", f.fake.writes)
			}
		})
	}
}

func TestSlackAskParkEditsSentSpanAndDoesNotPostExpiredAsk(t *testing.T) {
	f := newAskFixture(t)
	ctx := t.Context()
	subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	f.must(f.eng.StartPlan(ctx, "operator", "", "", "I1"))
	f.must(f.eng.RaiseFlag(ctx, "operator", "", subject, flow.AskApprove, "Approve this plan?", ""))
	if counts := f.deliver(); counts.Posted != 1 {
		t.Fatalf("expected a post before parking: %+v", counts)
	}
	f.raise("")
	f.now = f.now.Add(f.eng.Config().AskTimeout)
	if counts := f.deliver(); counts.Posted != 0 || counts.Updated != 0 || len(f.fake.writes) != 1 {
		t.Fatalf("already expired ask sent or edited before Tick: %+v", counts)
	}
	f.must(f.eng.Tick(ctx))
	f.eng.View(func(state *flow.State) {
		if state.Items["I1"].Status != flow.ItemReady {
			t.Fatalf("fixture did not park item: %+v", state.Items["I1"])
		}
	})
	if counts := f.deliver(); counts.Posted != 0 || counts.Updated != 1 || len(f.fake.writes) != 2 {
		t.Fatalf("expected one park edit and no expired ask post: %+v", counts)
	}
	post, edit := f.fake.writes[0], f.fake.writes[1]
	if edit.method != "chat.update" || edit.channel != post.channel || edit.ts != post.ts || !strings.HasPrefix(edit.text, "Closed without answer by metronome.\nMetronome:") {
		t.Fatalf("wrong park edit: %+v", edit)
	}
}

func TestSlackAskItemLinkEscapesPathSegment(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/a%2Fb/")
	text := askMessage(board, flow.SlackAsk{Op: flow.SlackAskPost, ItemID: "I /?", Ask: flow.AskAnswer})
	if !strings.Contains(text, "<https://board.example.com/a%2Fb/items/I%20%2F%3F|") {
		t.Fatal(text)
	}
}

func TestAutoMergeHoldMessageOffersVetoInsteadOfAnswer(t *testing.T) {
	board, _ := url.Parse("https://board.example.com")
	text := askMessage(board, flow.SlackAsk{Ask: flow.AskAutoMergeHold, ItemID: "I1", SliceID: "I1.1", Question: "Auto-merge hold until the deadline"})
	if !strings.Contains(text, "metronome merge veto I1.1 --reason TEXT") || strings.Contains(text, "metronome answer") || !strings.Contains(text, "https://board.example.com/items/I1") {
		t.Fatal(text)
	}
}

func TestStandardAskEditEscapingAndFallback(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/a%2Fb/?query=<x>|&next=2")
	for _, op := range []string{flow.SlackAskMove, flow.SlackAskClose} {
		ask := flow.SlackAsk{SlackAskSpan: flow.SlackAskSpan{FlagID: "F1"}, Op: op, ItemID: "I /?<>|&", Ref: "A&", Title: "<title>", Ask: flow.AskAnswer, Question: strings.Repeat("界", askPreviewSize+1), NextOwner: "sam", Resolution: "Answered", Resolver: "pat"}
		status := "Moved to sam."
		if op == flow.SlackAskClose {
			status = "Answered by pat."
		}
		want := status + "\nMetronome: A&amp; — &lt;title&gt; (item-level, answer ask F1)\n" + strings.Repeat("界", askPreviewSize-1) + "…\n<https://board.example.com/a%2Fb/items/I%20%2F%3F%3C%3E%7C&amp;?query=%3Cx%3E%7C&amp;next=2|Open on the board>"
		if got := askMessage(board, ask); got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
		ask.ItemID = ""
		if got := askMessage(board, ask); got != "Metronome ask F1: "+status {
			t.Fatal(got)
		}
	}
}

func TestSlackAskPostedHeaderSurvivesLateReceipt(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprint(pending), func(t *testing.T) {
			f := newAskFixtureWithRef(t, store.NewMemory(), "acme/app#1")
			flag := f.raise("")
			span := f.eng.SlackAsks()[0].SlackAskSpan
			f.fake.hook = func(method string) {
				if method != "chat.postMessage" {
					return
				}
				f.fake.hook = nil
				f.must(f.eng.RenameRepo(t.Context(), "operator", "", "acme/app", "acme/new"))
				f.must(f.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "acme/new#1", Title: "Updated", Owner: "pat@example.com"}}))
				f.st.fail = pending
			}
			f.deliver()
			f.st.fail = false
			f.deliver()
			f.restart()
			receipt, ok := f.eng.SlackAskReceipt(flag, span.OwnedSeq)
			if !ok || receipt.PostedRef == nil || *receipt.PostedRef != "acme/app#1" || receipt.PostedTitle == nil || *receipt.PostedTitle != "Export" {
				t.Fatal(receipt)
			}
			f.must(f.eng.ResolveFlag(t.Context(), "pat@example.com", "", flag, "private answer"))
			f.deliver()
			if len(f.fake.writes) != 2 {
				t.Fatal(f.fake.writes)
			}
			edit := f.fake.writes[1].text
			if !strings.HasPrefix(edit, "Answered by pat@example.com.\nMetronome: acme/app#1 — Export") || !strings.Contains(edit, "Tell me\n<") || strings.Contains(edit, "Updated") || strings.Contains(edit, "acme/new") || strings.Contains(edit, "private answer") || strings.Contains(edit, "metronome answer") {
				t.Fatal(edit)
			}
		})
	}
}

func TestADOEmailOwnerAskDelivery(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(fmt.Sprintf("raw=%t", raw), func(t *testing.T) {
			ctx := t.Context()
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			work, err := ado.ParseWorkItems([]byte(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","System.AssignedTo":{"uniqueName":"Pat.Lee@example.com"}}}]}`))
			if err != nil {
				t.Fatal(err)
			}
			backlog, err := ado.Backlog(work, "", []string{"New"}, "", "", "pat.lee@example.com")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.IntakeSource(ctx, "intake", "", "default", "", backlog.Items); err != nil {
				t.Fatal(err)
			}
			owner := ""
			if raw {
				owner = "Pat.Lee@example.com"
			}
			if _, err := eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", owner); err != nil {
				t.Fatal(err)
			}
			fake := &askSlack{}
			sender := NewAskSender(fake.client())
			cfg := instance.Config{BoardURL: "https://board.example.com/", Slack: &instance.Slack{EmailDomains: []string{"example.com"}}, Auth: &instance.Auth{ActorClaim: "email", RequireEmailVerified: true}}
			counts := sender.Deliver(ctx, eng, cfg)
			if raw {
				if counts.Skipped["invalid-actor"] != 1 || counts.Posted != 0 || fake.calls["chat.postMessage"] != 0 || len(fake.writes) != 0 {
					t.Fatal(counts, fake.writes)
				}
			} else if counts.Posted != 1 || counts.Failed != 0 || counts.Skipped["invalid-actor"] != 0 || fake.calls["chat.postMessage"] != 1 || len(fake.writes) != 1 || fake.writes[0].method != "chat.postMessage" || fake.writes[0].channel != "DPATLEE" {
				t.Fatal(counts, fake.calls, fake.writes)
			}
		})
	}
}
