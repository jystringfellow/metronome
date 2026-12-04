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
	"time"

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
					"U"+strings.ToUpper(person), fake.team, email, person != "denied")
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
		resp.Body = io.NopCloser(strings.NewReader(text))
		return resp, nil
	}))
}

type askTestStore struct {
	*store.Memory
	fail bool
}

func (st *askTestStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if st.fail && len(events) == 1 && events[0].Type == flow.EvSlackAskMessage {
		return nil, errors.New("receipt append failed")
	}
	return st.Memory.Append(ctx, events)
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
	fake := &askSlack{}
	fixture := &askFixture{test: t, st: &askTestStore{Memory: store.NewMemory()}, fake: fake, sender: NewAskSender(fake.client()), now: time.Now(),
		cfg: instance.Config{BoardURL: "https://board.example.com/nested%20path/", Slack: &instance.Slack{EmailDomains: []string{"example.com"}},
			Auth: &instance.Auth{ActorClaim: "email", RequireEmailVerified: true}}}
	fixture.restart()
	fixture.must(fixture.eng.SyncBacklog(t.Context(), "operator", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat@example.com"}}))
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
	if edit, post := f.fake.writes[1], f.fake.writes[0]; !strings.HasSuffix(edit.text, "No longer assigned.") || edit.channel != post.channel || edit.ts != post.ts {
		t.Fatalf("old message was not edited for unassignment: %+v", edit)
	}
}

func TestSlackAskChangesBeforeAndDuringPost(t *testing.T) {
	for _, method := range []string{"conversations.open", "chat.postMessage"} {
		for _, move := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/move=%t", method, move), func(t *testing.T) {
				f := newAskFixture(t)
				flag := f.raise("")
				f.fake.hook = func(called string) {
					if called != method {
						return
					}
					f.fake.hook = nil
					if move {
						f.must(f.eng.SetOwner(t.Context(), "operator", "", "I1", "sam@example.com"))
						f.must(f.eng.ResolveFlag(t.Context(), "sam@example.com", "", flag, "secret answer"))
					} else {
						f.must(f.eng.ResolveFlag(t.Context(), "pat@example.com", "", flag, "secret answer"))
					}
				}
				f.deliver()
				f.deliver()
				if method == "conversations.open" {
					if len(f.fake.writes) != 0 {
						t.Fatal("obsolete unsent span posted or edited")
					}
					return
				}
				want := "Answered by pat@example.com"
				if move {
					want = "Moved to sam@example.com"
				}
				if len(f.fake.writes) != 2 || !strings.Contains(f.fake.writes[1].text, want) || strings.Contains(f.fake.writes[1].text, "secret answer") {
					t.Fatalf("late receipt failed to reconcile: %v", f.fake.writes)
				}
			})
		}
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

func TestSlackAskCloseResolutionAndWorkspace(t *testing.T) {
	for _, test := range []struct{ name, resolution, want string }{
		{"closed", "closed_without_answer", "Closed without answer by operator"},
		{"legacy", "", "Resolved by operator"},
		{"parked", "", "Closed without answer by operator"},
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
				answer := "never include answer text"
				if test.name == "parked" {
					answer = "item parked"
				}
				data, _ := json.Marshal(map[string]string{"flag_id": flag, "answer": answer, "resolution": test.resolution})
				events := []flow.Event{{ID: "close", Type: flow.EvFlagResolved, Actor: "operator", At: f.now, Data: data}}
				if test.name == "parked" {
					events = append(events, flow.Event{ID: "park", Type: flow.EvItemParked, Actor: "operator", At: f.now, Data: json.RawMessage(`{"item_id":"I1"}`)})
				}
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
			if len(f.fake.writes) != 2 || !strings.Contains(f.fake.writes[1].text, test.want) || strings.Contains(f.fake.writes[1].text, "never include answer text") {
				t.Fatalf("unexpected resolution edit: %v", f.fake.writes)
			}
		})
	}
}

func TestSlackAskItemLinkEscapesPathSegment(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/a%2Fb/")
	text := askMessage(board, flow.SlackAsk{Op: flow.SlackAskPost, ItemID: "I /?", Ask: flow.AskAnswer})
	if !strings.Contains(text, "<https://board.example.com/a%2Fb/items/I%20%2F%3F|") {
		t.Fatal(text)
	}
}
