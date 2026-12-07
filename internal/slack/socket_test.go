package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jystringfellow/metronome/internal/flow"
)

type socketStore struct {
	flow.Store
	before func(context.Context) error
}

func (s socketStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if strings.HasPrefix(events[0].ID, "slack:P") {
		if err := s.before(ctx); err != nil {
			return nil, err
		}
	}
	return s.Store.Append(ctx, events)
}

type socketWire struct {
	f                *deliveryFixture
	bot, app         *Client
	connections      chan *websocket.Conn
	replies          chan map[string]string
	messages         chan map[string]json.RawMessage
	views            chan map[string]json.RawMessage
	logs             chan string
	health           chan string
	ctx              context.Context
	member           string
	info             func(context.Context)
	ephemeralFailure bool
}

func newSocketWire(t *testing.T, f *deliveryFixture) *socketWire {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	wire := &socketWire{f: f, bot: New("example-bot"), app: New("example-app"), ctx: ctx, member: eligibleMember,
		connections: make(chan *websocket.Conn, 4), replies: make(chan map[string]string, 16),
		messages: make(chan map[string]json.RawMessage, 4), views: make(chan map[string]json.RawMessage, 4), logs: make(chan string, 16), health: make(chan string, 32)}
	server := httptest.NewTLSServer(http.HandlerFunc(wire.serve))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	for _, client := range []*Client{wire.bot, wire.app} {
		client.base, client.http.Transport = server.URL, server.Client().Transport
	}
	return wire
}

func (w *socketWire) serve(out http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	auth := "Bearer example-bot"
	switch method {
	case "apps.connections.open":
		auth = "Bearer example-app"
	case "socket":
		auth = ""
	}
	if r.TLS == nil || r.Header.Get("Authorization") != auth {
		w.f.t.Error("incorrect TLS or token routing")
	}
	switch method {
	case "apps.connections.open":
		if r.Method != http.MethodPost {
			w.f.t.Error("expected POST")
		}
		fmt.Fprintf(out, `{"ok":true,"url":"wss://%s/socket?ticket=example-ticket"}`, r.Host)
	case "socket":
		if r.URL.Query().Get("ticket") != "example-ticket" {
			w.f.t.Error("ticket not forwarded")
		}
		conn, err := websocket.Accept(out, r, nil)
		if err != nil {
			w.f.t.Error(err)
			return
		}
		w.f.t.Cleanup(func() { conn.CloseNow() })
		if err := wsjson.Write(w.ctx, conn, map[string]string{"type": "hello"}); err != nil {
			w.f.t.Error(err)
			return
		}
		w.connections <- conn
	case "auth.test":
		fmt.Fprint(out, `{"ok":true,"team_id":"T123"}`)
	case "users.lookupByEmail":
		fmt.Fprintf(out, `{"ok":true,"user":%s}`, eligibleMember)
	case "users.info":
		if r.URL.Query().Get("user") != "U123" {
			w.f.t.Error("unexpected users.info recipient")
		}
		if w.info != nil {
			w.info(r.Context())
		}
		fmt.Fprintf(out, `{"ok":true,"user":%s}`, w.member)
	case "conversations.open":
		fmt.Fprint(out, `{"ok":true,"channel":{"id":"D123"}}`)
	case "chat.postMessage", "chat.update":
		var data map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			w.f.t.Error(err)
		}
		w.messages <- data
		fmt.Fprint(out, `{"ok":true,"channel":"D123","ts":"123.0001"}`)
	case "views.open":
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.f.t.Error(err)
		}
		w.views <- body
		fmt.Fprint(out, `{"ok":true}`)
	case "chat.postEphemeral":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.f.t.Error(err)
		}
		w.replies <- body
		fmt.Fprintf(out, `{"ok":%t}`, !w.ephemeralFailure)
	default:
		w.f.t.Errorf("unexpected method: %s", method)
		http.NotFound(out, r)
	}
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case val := <-ch:
		return val
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func (w *socketWire) start() *websocket.Conn {
	ctx, cancel := context.WithCancel(w.ctx)
	done := make(chan struct{})
	w.f.t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		w.bot.RunSocket(ctx, w.app, w.f.engine, w.f.config, func(msg string) { w.health <- msg }, func(msg string) { w.logs <- msg })
	}()
	return w.connection()
}

func (w *socketWire) connection() *websocket.Conn {
	conn := receive(w.f.t, w.ctx, w.connections)
	w.send(conn, `{"type":"unsupported","envelope_id":"probe"}`, "probe")
	return conn
}

func (w *socketWire) send(conn *websocket.Conn, data, envelope string) {
	w.f.t.Helper()
	ctx, cancel := context.WithTimeout(w.ctx, 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
		w.f.t.Fatal(err)
	}
	var ack map[string]string
	if err := wsjson.Read(ctx, conn, &ack); err != nil || len(ack) != 1 || ack["envelope_id"] != envelope {
		w.f.t.Fatalf("ACK for %q: %v %v", envelope, ack, err)
	}
}

func clickJSON(envelope, id, user, team, channel, ts, button string) string {
	return fmt.Sprintf(`{"type":"interactive","envelope_id":%q,"payload":{"type":"block_actions","team":{"id":%q},"user":{"id":%q},"container":{"type":"message","channel_id":%q,"message_ts":%q},"actions":[{"type":"button","action_id":%q,"value":%q}]}}`, envelope, team, user, channel, ts, button, id)
}

func (w *socketWire) click(conn *websocket.Conn, key, button string) {
	w.send(conn, clickJSON(key, w.f.id, "U123", "T123", "D123", "123.0001", button), key)
}

func (w *socketWire) pass(posted, updated int) map[string]json.RawMessage {
	w.f.t.Helper()
	counts, err := w.bot.Deliver(w.ctx, w.f.engine, w.f.config)
	if err != nil || counts.Posted != posted || counts.Updated != updated {
		w.f.t.Fatalf("deliver: %s: %v", counts, err)
	}
	return receive(w.f.t, w.ctx, w.messages)
}

func (w *socketWire) reply(want string) {
	w.f.t.Helper()
	if reply := receive(w.f.t, w.ctx, w.replies); len(reply) != 3 || reply["text"] != want {
		w.f.t.Fatalf("unexpected ephemeral reply: %v", reply)
	}
}

func buildSocketEngine(f *deliveryFixture, before func(context.Context) error) {
	var err error
	f.engine, err = flow.NewEngine(f.t.Context(), f.engine.Config(), socketStore{f.storage, before}, func() time.Time { return f.now })
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestSocketReconnectCommitsOnce(t *testing.T) {
	f := newDeliveryFixture(t, "pat")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	buildSocketEngine(f, func(ctx context.Context) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	w := newSocketWire(t, f)
	conn := w.start()
	post := w.pass(1, 0)
	if blocks := string(post["blocks"]); !strings.Contains(blocks, confirmButton) || !strings.Contains(blocks, declineButton) || strings.Contains(blocks, "private") {
		t.Fatalf("invalid decision blocks: %s", blocks)
	}
	seq := f.engine.LastSeq()
	w.click(conn, "first", confirmButton)
	receive(t, w.ctx, entered)
	if err := wsjson.Write(w.ctx, conn, map[string]string{"type": "disconnect"}); err != nil {
		t.Fatal(err)
	}
	conn = w.connection()
	w.click(conn, "first", confirmButton)
	close(release)
	w.reply(replayReply)
	w.click(conn, "redelivered", confirmButton)
	w.reply(replayReply)
	w.click(conn, "opposite", declineButton)
	w.reply(refusedReply)
	events := f.engine.EventsAfter(seq, 0)
	if len(events) != 2 || events[0].Type != flow.EvFlagResolved || events[1].Type != flow.EvActionConfirmed || events[1].Actor != "pat" {
		t.Fatalf("expected one effect and one decision: %+v", events)
	}
	var audit flow.SlackDecisionAudit
	if err := json.Unmarshal(events[1].Data, &audit); err != nil || audit != (flow.SlackDecisionAudit{Via: "slack", SlackTeam: "T123", SlackUser: "U123"}) {
		t.Fatalf("missing Slack audit: %+v, %v", audit, err)
	}
	stored, err := f.storage.Load(t.Context())
	if err != nil || string(stored[len(stored)-1].Data) != string(events[1].Data) {
		t.Fatal("audit was not stored")
	}
	updated := w.pass(0, 1)
	if string(updated["blocks"]) != "[]" || !strings.Contains(string(updated["text"]), "Confirmed and applied") {
		t.Fatal(updated)
	}
}

func TestSocketBusyACKDoesNotCommit(t *testing.T) {
	f := newDeliveryFixture(t, "pat")
	fill, _ := f.engine.SlackProposal(f.id)
	fillReceipt := flow.SlackReceipt{Team: "T123", Recipient: "U123", Channel: "D123", TS: "123.0002", Buttons: true, Revision: fill.Revision}
	f.ok(f.engine.RecordSlackDelivery(t.Context(), fill.ID, false, fillReceipt))
	f.propose("pat")
	w := newSocketWire(t, f)
	entered, release := make(chan struct{}, decisionSlots), make(chan struct{})
	w.info = func(ctx context.Context) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	conn := w.start()
	w.pass(1, 0)
	overflow, _ := f.engine.SlackProposal(f.id)
	if !overflow.ButtonsEligible || !overflow.Receipt.Buttons {
		t.Fatal("overflow proposal must be eligible for Slack confirmation")
	}
	seq := f.engine.LastSeq()
	for index := range decisionSlots {
		key := fmt.Sprintf("fill%d", index)
		w.send(conn, clickJSON(key, fill.ID, fillReceipt.Recipient, fillReceipt.Team, fillReceipt.Channel, fillReceipt.TS, declineButton), key)
		receive(t, w.ctx, entered)
	}
	w.click(conn, "overflow", confirmButton)
	w.reply(busyReply)
	if initial, busy := receive(t, w.ctx, w.health), receive(t, w.ctx, w.health); initial != "busy=0 ephemeral_failed=0" || busy != "busy=1 ephemeral_failed=0" {
		t.Fatalf("unexpected health %q, %q", initial, busy)
	}
	close(release)
	for range decisionSlots - 1 {
		w.reply(replayReply)
	}
	events := f.engine.EventsAfter(seq, 0)
	if len(events) != 1 || events[0].Type != flow.EvActionClosed || events[0].ID != "slack:"+fill.ID+":decline/0" {
		t.Fatalf("expected only the fill proposal's decline, got %+v", events)
	}
	if pending, _ := f.engine.SlackProposal(f.id); pending.Status != "pending" {
		t.Fatalf("busy click changed the overflow proposal to %s", pending.Status)
	}
}

func TestSocketOnlyAddsButtonsToNewEligibleDMs(t *testing.T) {
	f := newDeliveryFixture(t, "pat")
	w := newSocketWire(t, f)
	if post := w.pass(1, 0); post["blocks"] != nil {
		t.Fatal("bot-only delivery posted buttons")
	}
	legacy := f.id
	conn := w.start()
	w.click(conn, "legacy", confirmButton)
	w.reply(refusedReply)
	for _, tier := range []int{3, -1} {
		f.engine.View(func(state *flow.State) {
			state.Items["I1"].PredictedTier = max(tier, 0)
			state.Items["I1"].TierDefaulted = tier < 0
		})
		f.propose("pat")
		if post := w.pass(1, 0); post["blocks"] != nil {
			t.Fatalf("ineligible tier %d received buttons", tier)
		}
	}
	f.engine.View(func(state *flow.State) { state.Items["I1"].TierDefaulted = false })
	f.propose("pat")
	w.pass(1, 0)
	changed := f.engine.Changed()
	w.click(conn, "decline", declineButton)
	receive(t, w.ctx, changed)
	w.click(conn, "decline-replay", declineButton)
	w.reply(replayReply)
	updated := w.pass(0, 1)
	if string(updated["blocks"]) != "[]" || !strings.Contains(string(updated["text"]), "Declined") {
		t.Fatal("decline did not remove buttons")
	}
	f.engine.View(func(state *flow.State) {
		p := state.Proposal(f.id)
		if state.Flags[p.FlagID].Closed || state.Proposal(legacy).Status != "pending" || p.Proposer.Actor != "bot" || p.ClosedBy != "pat" {
			t.Fatal("decline closed the ask, changed another action or lost the actor roles")
		}
	})
}

func TestSocketDiagnostic(t *testing.T) {
	for _, test := range []struct{ name, want string }{
		{"hello", ""}, {"app rejected", "API rejected"}, {"unsafe URL", "invalid socket URL"}, {"no hello", "did not receive hello"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const token = "example-credential"
			const ticket = "example-ticket"
			server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/apps.connections.open" {
					if r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("missing app credential")
					}
					switch test.name {
					case "app rejected":
						fmt.Fprintf(out, `{"ok":false,"error":%q}`, token)
					case "unsafe URL":
						fmt.Fprintf(out, `{"ok":true,"url":"ws://%s/socket?ticket=%s"}`, r.Host, ticket)
					default:
						fmt.Fprintf(out, `{"ok":true,"url":"wss://%s/socket?ticket=%s"}`, r.Host, ticket)
					}
					return
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("app token reached the upgrade")
				}
				conn, err := websocket.Accept(out, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				if test.name == "hello" {
					if err := wsjson.Write(t.Context(), conn, map[string]string{"type": "hello"}); err != nil {
						t.Error(err)
					}
				}
			}))
			defer server.Close()
			client := New(token)
			client.base, client.http.Transport = server.URL, server.Client().Transport
			err := client.CheckSocket(t.Context())
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("expected %q: %v", test.want, err)
			}
			if err != nil && (strings.Contains(err.Error(), token) || strings.Contains(err.Error(), ticket)) {
				t.Fatal("diagnostic leaked a credential")
			}
		})
	}
}

func TestSocketRefusedClicks(t *testing.T) {
	for _, test := range []struct{ name, user, team, channel, ts, old, replacement string }{
		{name: "another user", user: "U456"}, {name: "another team", team: "T456"},
		{name: "another channel", channel: "D456"}, {name: "another message", ts: "123.0002"},
		{name: "unrecorded"}, {name: "legacy receipt"}, {name: "expired"}, {name: "stale"}, {name: "board decision"},
		{name: "reserved key collision"}, {name: "transient append", old: "", replacement: ""},
		{name: "missing ID", old: `"id":"U123",`, replacement: ""}, {name: "different ID", old: `"U123"`, replacement: `"U456"`},
		{name: "missing team", old: `"team_id":"T123",`, replacement: ""}, {name: "different home team", old: `"T123"`, replacement: `"T456"`},
		{name: "lookalike email", old: `pat@example.com`, replacement: `p\u0430t@example.com`},
		{name: "different domain", old: `pat@example.com`, replacement: `pat@example.net`},
		{name: "unknown confirmation", old: `"is_email_confirmed":true,`, replacement: ""},
		{name: "ambiguous membership", old: `"deleted":false,`, replacement: ""},
		{name: "external", old: `"deleted":false`, replacement: `"deleted":false,"is_external":true`},
		{name: "failed ephemeral", user: "U456"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t, "pat")
			if test.name == "transient append" {
				buildSocketEngine(f, func(context.Context) error { return errors.New("private append error") })
			}
			w := newSocketWire(t, f)
			w.member = strings.Replace(eligibleMember, test.old, test.replacement, 1)
			w.ephemeralFailure = test.name == "failed ephemeral"
			if test.name == "legacy receipt" {
				p, _ := f.engine.SlackProposal(f.id)
				f.ok(f.engine.RecordSlackDelivery(t.Context(), f.id, false, flow.SlackReceipt{Team: "T123", Channel: "D123", TS: "123.0001", Revision: p.Revision}))
			}
			conn := w.start()
			if test.name != "unrecorded" && test.name != "legacy receipt" {
				w.pass(1, 0)
			}
			switch test.name {
			case "expired":
				timeout := f.engine.Config().AskTimeout
				f.engine.View(func(*flow.State) { f.now = f.now.Add(timeout + time.Second) })
			case "stale":
				f.ok(f.engine.ResolveFlag(t.Context(), "pat", "resolve", "F1", "different answer"))
			case "board decision":
				f.ok(f.engine.ConfirmAction(flow.WithAuth(t.Context(), "https://login.example.com", "pat-id"), "pat", "board", f.id))
			case "reserved key collision":
				f.ok(f.engine.RaiseFlag(t.Context(), "pat", "slack:"+f.id+":confirm", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "different question", "pat"))
			}
			value := func(override, fallback string) string {
				if override != "" {
					return override
				}
				return fallback
			}
			seq := f.engine.LastSeq()
			w.send(conn, clickJSON("refused", f.id, value(test.user, "U123"), value(test.team, "T123"), value(test.channel, "D123"), value(test.ts, "123.0001"), confirmButton), "refused")
			w.reply(refusedReply)
			if test.name == "failed ephemeral" {
				if log := receive(t, w.ctx, w.logs); log != "Slack ephemeral reply failed" {
					t.Fatal(log)
				}
				receive(t, w.ctx, w.health)
				if health := receive(t, w.ctx, w.health); health != "busy=0 ephemeral_failed=1" {
					t.Fatal(health)
				}
			}
			if f.engine.LastSeq() != seq {
				t.Fatal("refused click changed history")
			}
		})
	}
}
