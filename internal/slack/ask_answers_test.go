package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func answerFixture(t *testing.T) (*deliveryFixture, flow.SlackAsk) {
	t.Helper()
	f := newDeliveryFixture(t, "pat")
	for _, ask := range f.engine.SlackAsks() {
		if ask.Action == "answer" {
			return f, ask
		}
	}
	t.Fatal("missing answer action")
	return nil, flow.SlackAsk{}
}
func recordAnswer(f *deliveryFixture, ask flow.SlackAsk) {
	f.t.Helper()
	f.ok(f.engine.RecordSlackAskMessage(f.t.Context(), flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: "U123", SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T123", Channel: "D123", TS: "123.0001"}}))
}
func answerClick(t *testing.T, ask flow.SlackAsk) interaction {
	click := approvalClick(t, ask)
	click.Actions[0].ID = askAnswerButton
	click.TriggerID = "trigger"
	return click
}
func answerSubmission(t *testing.T, handle, answer string) interaction {
	t.Helper()
	var click interaction
	data := fmt.Sprintf(`{"type":"view_submission","team":{"id":"T123"},"user":{"id":"U123","team_id":"T123"},"view":{"callback_id":%q,"private_metadata":%q,"state":{"values":{"answer":{"text":{"type":"plain_text_input","value":%q}}}}}}`, answerCallback, handle, answer)
	if err := json.Unmarshal([]byte(data), &click); err != nil {
		t.Fatal(err)
	}
	return click
}
func openedHandle(t *testing.T, body map[string]json.RawMessage) string {
	t.Helper()
	var view struct {
		Metadata string `json:"private_metadata"`
	}
	if err := json.Unmarshal(body["view"], &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Metadata) != 64 {
		t.Fatal("not opaque", view.Metadata)
	}
	return view.Metadata
}

func TestAskAnswerModalSocketAndNonEcho(t *testing.T) {
	f, ask := answerFixture(t)
	wire := newSocketWire(t, f)
	conn := wire.start()
	sender := NewAskSender(wire.bot)
	counts := sender.Deliver(t.Context(), f.engine, f.config)
	if counts.Posted != 1 {
		t.Fatal(counts)
	}
	posted := receive(t, wire.ctx, wire.messages)
	if !strings.Contains(string(posted["blocks"]), askAnswerButton) {
		t.Fatal("missing Answer button")
	}
	click := answerClick(t, ask)
	data, _ := json.Marshal(map[string]any{"type": "interactive", "envelope_id": "open", "payload": click})
	before := f.engine.LastSeq()
	wire.send(conn, string(data), "open")
	body := receive(t, wire.ctx, wire.views)
	handle := openedHandle(t, body)
	if f.engine.LastSeq() != before || string(body["trigger_id"]) != `"trigger"` {
		t.Fatal("open wrote command")
	}
	var view map[string]any
	json.Unmarshal(body["view"], &view)
	if view["callback_id"] != answerCallback {
		t.Fatal(view)
	}
	blocks := view["blocks"].([]any)
	input := blocks[1].(map[string]any)["element"].(map[string]any)
	if input["type"] != "plain_text_input" || input["multiline"] != true || input["max_length"] != float64(3000) || input["min_length"] != float64(1) {
		t.Fatal(input)
	}
	answer := " \t<!channel> <https://example.com|literal>\nanswer "
	submit := answerSubmission(t, handle, answer)
	data, _ = json.Marshal(map[string]any{"type": "interactive", "envelope_id": "submit", "payload": submit})
	wire.send(conn, string(data), "submit")
	// A verified retry waits behind the first command and produces the replay response.
	data, _ = json.Marshal(map[string]any{"type": "interactive", "envelope_id": "retry", "payload": submit})
	wire.send(conn, string(data), "retry")
	wire.reply(replayReply)
	counts = sender.Deliver(t.Context(), f.engine, f.config)
	if counts.Updated != 1 {
		t.Fatal(counts)
	}
	edited := receive(t, wire.ctx, wire.messages)
	if string(edited["blocks"]) != "[]" || strings.Contains(string(edited["text"]), "literal") || strings.Contains(string(edited["text"]), "channel") {
		t.Fatal("answer echoed", edited)
	}
	f.engine.View(func(s *flow.State) {
		if s.Flags[ask.FlagID].Answer != answer || !s.Flags[ask.FlagID].Closed {
			t.Fatal("answer changed")
		}
	})
	if strings.Contains(string(body["view"]), answer) {
		t.Fatal("answer reached modal request")
	}
}

func TestAskAnswerFreshIdentityAndHandleRefusals(t *testing.T) {
	for _, change := range []string{"success", "unconfirmed", "wrong email", "wrong workspace", "missing field", "bot", "guest", "wrong user", "wrong team", "user team", "unknown", "expired", "restart", "callback", "missing input", "type", "changed answer", "nonboard", "moved", "closed", "tier3"} {
		t.Run(change, func(t *testing.T) {
			f, ask := answerFixture(t)
			recordAnswer(f, ask)
			wire := newSocketWire(t, f)
			if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != "" {
				t.Fatal(got)
			}
			handle := openedHandle(t, receive(t, wire.ctx, wire.views))
			submit := answerSubmission(t, handle, "<!channel> literal answer")
			switch change {
			case "unconfirmed":
				wire.member = strings.Replace(eligibleMember, `"is_email_confirmed":true`, `"is_email_confirmed":false`, 1)
			case "wrong email":
				wire.member = strings.Replace(eligibleMember, "pat@example.com", "other@example.com", 1)
			case "wrong workspace":
				wire.member = strings.Replace(eligibleMember, "T123", "T456", 1)
			case "missing field":
				wire.member = strings.Replace(eligibleMember, `,"deleted":false`, "", 1)
			case "bot":
				wire.member = strings.Replace(eligibleMember, `"is_bot":false`, `"is_bot":true`, 1)
			case "guest":
				wire.member = strings.Replace(eligibleMember, `"is_restricted":false`, `"is_restricted":true`, 1)
			case "wrong user":
				submit.User.ID = "U456"
			case "wrong team":
				submit.Team.ID = "T456"
			case "user team":
				submit.User.Team = "T456"
			case "unknown":
				submit.View.Metadata = "unknown"
			case "expired":
				wire.bot.now = func() time.Time { return time.Now().Add(modalLifetime) }
			case "restart":
				wire.bot = NewWithTransport("example-bot", wire.bot.http.Transport)
				wire.bot.base = wire.app.base
			case "callback":
				submit.View.CallbackID = "other"
			case "missing input":
				submit.View.State.Values = nil
			case "type":
				input := submit.View.State.Values[answerBlock][answerInput]
				input.Type = "other"
				submit.View.State.Values[answerBlock][answerInput] = input
			case "changed answer":
				if got := wire.bot.decide(t.Context(), f.engine, f.config, submit); got != "" {
					t.Fatal(got)
				}
				submit = answerSubmission(t, handle, "different")
			case "nonboard":
				cfg := f.engine.Config()
				cfg.Operators = nil
				var err error
				f.engine, err = flow.NewEngine(t.Context(), cfg, f.storage, func() time.Time { return f.now })
				if err != nil {
					t.Fatal(err)
				}
			case "moved":
				f.ok(f.engine.SetOwner(t.Context(), "pat", "", "I1", "sam"))
			case "closed":
				f.ok(f.engine.ResolveFlagAsOwner(t.Context(), "pat", "", ask.FlagID, "board", "pat"))
			case "tier3":
				reloadAskFixtureTier(f, 3)
			}
			before := f.engine.LastSeq()
			got := wire.bot.decide(t.Context(), f.engine, f.config, submit)
			if change == "success" {
				if got != "" {
					t.Fatal(got)
				}
				after := f.engine.LastSeq()
				if got = wire.bot.decide(t.Context(), f.engine, f.config, submit); got != replayReply || f.engine.LastSeq() != after {
					t.Fatal("replay failed", got)
				}
				wire.member = strings.Replace(eligibleMember, `"is_email_confirmed":true`, `"is_email_confirmed":false`, 1)
				if got = wire.bot.decide(t.Context(), f.engine, f.config, submit); got != refusedReply || f.engine.LastSeq() != after {
					t.Fatal("replay skipped verification", got)
				}
			} else if got != refusedReply || f.engine.LastSeq() != before {
				t.Fatal("unsafe submission", got)
			}
		})
	}
}

func TestAnswerModalBoundsExpiryAndOpenFailure(t *testing.T) {
	client := New("test")
	now := time.Now()
	client.now = func() time.Time { return now }
	var wg sync.WaitGroup
	for i := range modalCapacity {
		wg.Go(func() {
			if _, ok := client.allocateAnswerModal(answerModal{SlackDecision: flow.SlackDecision{Team: "T123", User: fmt.Sprintf("U%d", i)}}); !ok {
				t.Error("capacity allocation failed")
			}
		})
	}
	wg.Wait()
	if _, ok := client.allocateAnswerModal(answerModal{}); ok {
		t.Fatal("unbounded handles")
	}
	now = now.Add(modalLifetime)
	if _, ok := client.allocateAnswerModal(answerModal{}); !ok {
		t.Fatal("expired entries not reclaimed")
	}
	f, ask := answerFixture(t)
	recordAnswer(f, ask)
	calls := map[string]int{}
	client = NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
		method := strings.TrimPrefix(req.URL.Path, "/api/")
		calls[method]++
		text := `{"ok":true,"team_id":"T123"}`
		if method == "users.info" {
			text = `{"ok":true,"user":` + eligibleMember + `}`
		}
		if method == "views.open" {
			text = `{"ok":false}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text)), Header: make(http.Header)}, nil
	}))
	before := f.engine.LastSeq()
	for range modalUserCapacity + 1 {
		if got := client.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != refusedReply || len(client.modals) != 0 || f.engine.LastSeq() != before {
			t.Fatal("failed open retained handle", got)
		}
	}
	for _, method := range []string{"auth.test", "users.info", "views.open"} {
		if calls[method] != modalUserCapacity+1 {
			t.Fatal("failed open did not release user slot", calls)
		}
	}
}

type answerCommitStore struct {
	flow.Store
	before func(context.Context)
	lost   bool
}

func (s *answerCommitStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if strings.HasPrefix(events[0].ID, "slack-ask:answer:") {
		if s.before != nil {
			s.before(ctx)
		}
		stored, err := s.Store.Append(ctx, events)
		if err != nil {
			return nil, err
		}
		if s.lost {
			return nil, fmt.Errorf("acknowledgement lost")
		}
		return stored, nil
	}
	return s.Store.Append(ctx, events)
}
func TestAskAnswerWorkerDeadlineAndUncertainty(t *testing.T) {
	for _, phase := range []string{"auth.test", "users.info", "append", "uncertain"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, ask := answerFixture(t)
				recordAnswer(f, ask)
				client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
					method := strings.TrimPrefix(req.URL.Path, "/api/")
					if method == phase {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					text := `{"ok":true,"team_id":"T123"}`
					if method == "users.info" {
						text = `{"ok":true,"user":` + eligibleMember + `}`
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text)), Header: make(http.Header)}, nil
				}))
				handle, ok := client.allocateAnswerModal(answerModal{Span: ask.SlackAskSpan, SlackDecision: flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}})
				if !ok {
					t.Fatal("handle")
				}
				wrapped := &answerCommitStore{Store: f.storage, lost: phase == "uncertain"}
				if phase == "append" {
					wrapped.before = func(ctx context.Context) {
						time.Sleep(11 * time.Second)
						if ctx.Err() != nil {
							t.Error("append canceled")
						}
					}
				}
				var err error
				f.engine, err = flow.NewEngine(t.Context(), f.engine.Config(), wrapped, func() time.Time { return f.now })
				if err != nil {
					t.Fatal(err)
				}
				before := f.engine.LastSeq()
				submit := answerSubmission(t, handle, "literal <!channel>")
				got := client.decide(t.Context(), f.engine, f.config, submit)
				switch phase {
				case "append":
					if got != "" || f.engine.LastSeq() == before {
						t.Fatal(got)
					}
				case "uncertain":
					if got != uncertainReply || got == refusedReply {
						t.Fatal(got)
					}
					stored, _ := f.storage.Load(t.Context())
					if got = client.decide(t.Context(), f.engine, f.config, submit); got != replayReply {
						t.Fatal(got)
					}
					after, _ := f.storage.Load(t.Context())
					if !reflect.DeepEqual(stored, after) {
						t.Fatal("retry appended")
					}
				default:
					if got != refusedReply || f.engine.LastSeq() != before {
						t.Fatal(got)
					}
				}
			})
		})
	}
}

func TestSocketAnswerPhasesACKAndBusy(t *testing.T) {
	for _, submission := range []bool{false, true} {
		t.Run(fmt.Sprint(submission), func(t *testing.T) {
			f, ask := answerFixture(t)
			recordAnswer(f, ask)
			wire := newSocketWire(t, f)
			click := answerClick(t, ask)
			if submission {
				handle, ok := wire.bot.allocateAnswerModal(answerModal{Span: ask.SlackAskSpan, SlackDecision: flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}})
				if !ok {
					t.Fatal("handle")
				}
				click = answerSubmission(t, handle, "literal <!channel>")
			}
			entered, release := make(chan struct{}, decisionSlots), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			wire.info = func(context.Context) { entered <- struct{}{}; <-release }
			conn := wire.start()
			for i := range decisionSlots {
				key := fmt.Sprintf("phase%d", i)
				data, _ := json.Marshal(map[string]any{"type": "interactive", "envelope_id": key, "payload": click})
				wire.send(conn, string(data), key)
				receive(t, wire.ctx, entered) // ACK arrives before identity is released.
			}
			data, _ := json.Marshal(map[string]any{"type": "interactive", "envelope_id": "overflow", "payload": click})
			wire.send(conn, string(data), "overflow")
			wire.reply(busyReply)
			close(release)
			if submission {
				for range decisionSlots - 1 {
					wire.reply(replayReply)
				}
			} else {
				for range decisionSlots {
					receive(t, wire.ctx, wire.views)
				}
			}
		})
	}
}

func TestAnswerModalPreviewEscapesAndNeverSendsAnswer(t *testing.T) {
	var captured string
	client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		captured = string(body)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	}))
	if err := client.openModal(t.Context(), "trigger", "opaque", "<!channel> <@U123> <https://example.com|forged> & *question*"); err != nil {
		t.Fatal(err)
	}
	var body struct {
		View struct {
			Blocks []struct{ Text struct{ Text string } }
		}
	}
	if err := json.Unmarshal([]byte(captured), &body); err != nil {
		t.Fatal(err)
	}
	text := body.View.Blocks[0].Text.Text
	for _, raw := range []string{"<!channel>", "<@U123>", "<https://example.com|forged>"} {
		if strings.Contains(text, raw) {
			t.Fatal("unescaped question", text)
		}
	}
	if !strings.Contains(text, "&lt;!channel&gt;") {
		t.Fatal("missing escaped preview", text)
	}
}

func TestAskAnswerDeliveredBeforeHello(t *testing.T) {
	f, ask := answerFixture(t)
	wire := newSocketWire(t, f)
	sender := NewAskSender(wire.bot)
	counts := sender.Deliver(t.Context(), f.engine, f.config)
	if counts.Posted != 1 {
		t.Fatal(counts)
	}
	posted := receive(t, wire.ctx, wire.messages)
	if strings.Contains(string(posted["blocks"]), askAnswerButton) {
		t.Fatal("Answer button offered before hello")
	}
	receipt, ok := f.engine.SlackAskReceipt(ask.FlagID, ask.OwnedSeq)
	if !ok || receipt.Action != "" || receipt.Recipient != "" || receipt.Tier != nil || receipt.PlanRevision != 0 || receipt.AmendRevision != 0 {
		t.Fatal("pre-hello receipt contains action metadata", receipt)
	}
	before := f.engine.LastSeq()
	stored, err := f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != refusedReply {
		t.Fatal("forged Answer click accepted", got)
	}
	after, err := f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if f.engine.LastSeq() != before || !reflect.DeepEqual(stored, after) {
		t.Fatal("forged pre-hello click wrote events")
	}
	wire.bot.buttons.Store(true)
	counts = sender.Deliver(t.Context(), f.engine, f.config)
	if counts.Posted != 0 || counts.Updated != 0 {
		t.Fatal("hello retrofitted existing DM", counts)
	}
	select {
	case <-wire.views:
		t.Fatal("forged pre-hello click opened a modal")
	default:
	}
}

func TestAskAnswerDeliveredBeforeDigestPreference(t *testing.T) {
	f, ask := answerFixture(t)
	wire := newSocketWire(t, f)
	wire.bot.buttons.Store(true)
	sender := NewAskSender(wire.bot)
	counts := sender.Deliver(t.Context(), f.engine, f.config)
	if counts.Posted != 1 {
		t.Fatal(counts)
	}
	posted := receive(t, wire.ctx, wire.messages)
	if !strings.Contains(string(posted["blocks"]), askAnswerButton) {
		t.Fatal("delivered DM lacks Answer button")
	}
	f.ok(f.engine.SetSlackPreference(flow.WithAuth(t.Context(), "https://issuer.example.com", "pat"), "pat", "", flow.SlackPreference{Mode: "digest", Every: "1h"}))
	if _, ok := f.engine.SlackAsk(ask.SlackAskSpan); ok {
		t.Fatal("fixture should filter open digest-mode asks from delivery")
	}
	before := f.engine.LastSeq()
	if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != "" {
		t.Fatal("digest preference revoked delivered Answer button", got)
	}
	body := receive(t, wire.ctx, wire.views)
	handle := openedHandle(t, body)
	var view struct {
		Blocks []struct{ Text struct{ Text string } }
	}
	if err := json.Unmarshal(body["view"], &view); err != nil {
		t.Fatal(err)
	}
	if view.Blocks[0].Text.Text != askText(ask.Question, askPreviewSize) || f.engine.LastSeq() != before {
		t.Fatal("opening changed question or wrote events")
	}
	submission := answerSubmission(t, handle, "Use JSON")
	if got := wire.bot.decide(t.Context(), f.engine, f.config, submission); got != "" {
		t.Fatal("digest-mode submission refused", got)
	}
	before = f.engine.LastSeq()
	if got := wire.bot.decide(t.Context(), f.engine, f.config, submission); got != replayReply || f.engine.LastSeq() != before {
		t.Fatal("digest-mode replay failed", got)
	}
}

func TestAnswerModalEmptyPreviewFallback(t *testing.T) {
	for _, question := range []string{"", " \t\n", "\x00\x7f\r", "\u200b"} {
		t.Run(fmt.Sprintf("%x", question), func(t *testing.T) {
			var preview string
			client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/views.open" {
					t.Fatal("unexpected method", req.URL.Path)
				}
				var body struct {
					View struct {
						Blocks []struct{ Text struct{ Text string } }
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				preview = body.View.Blocks[0].Text.Text
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
			}))
			if err := client.openModal(t.Context(), "trigger", "opaque", question); err != nil {
				t.Fatal(err)
			}
			if preview != "Answer ask." {
				t.Fatal("empty question lacks fallback", preview)
			}
		})
	}
}

func TestAnswerEphemeralUserTeamBinding(t *testing.T) {
	for _, team := range []string{"", "T123", "T456"} {
		t.Run(team, func(t *testing.T) {
			calls := 0
			client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/api/chat.postEphemeral" {
					t.Fatal("unexpected method", req.URL.Path)
				}
				var body map[string]string
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body["channel"] != "D123" || body["user"] != "U123" || body["text"] != refusedReply {
					t.Fatal("unbound reply", body)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
			}))
			handle, ok := client.allocateAnswerModal(answerModal{SlackDecision: flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}})
			if !ok {
				t.Fatal("handle allocation failed")
			}
			click := answerSubmission(t, handle, "private answer")
			click.User.Team = team
			click.Container.Channel, click.Channel.ID = "D456", "D456"
			sent := client.ephemeral(t.Context(), click, refusedReply)
			if team == "T456" {
				if sent || calls != 0 {
					t.Fatal("mismatched user team sent an ephemeral reply")
				}
			} else if !sent || calls != 1 {
				t.Fatal("matching user team reply failed")
			}
		})
	}
}

func TestAnswerModalUserCapacity(t *testing.T) {
	client := New("test")
	now := time.Now()
	client.now = func() time.Time { return now }
	modal := answerModal{SlackDecision: flow.SlackDecision{Team: "T123", User: "U123"}}
	var handles []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range modalCapacity {
		wg.Go(func() {
			if handle, ok := client.allocateAnswerModal(modal); ok {
				mu.Lock()
				handles = append(handles, handle)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(handles) != modalUserCapacity {
		t.Fatalf("admitted %d concurrent user handles, want %d", len(handles), modalUserCapacity)
	}
	for _, principal := range []flow.SlackDecision{
		{Team: "T123", User: "U456"},
		{Team: "T456", User: "U123"},
	} {
		if _, ok := client.allocateAnswerModal(answerModal{SlackDecision: principal}); !ok {
			t.Fatal("user cap affected another team/user pair")
		}
	}
	now = now.Add(modalLifetime - time.Nanosecond)
	if _, ok := client.allocateAnswerModal(modal); ok {
		t.Fatal("user slots expired early")
	}
	for _, handle := range handles {
		if _, ok := client.lookupAnswerModal(handle); !ok {
			t.Fatal("capacity refusal evicted existing handle")
		}
	}
	now = now.Add(time.Nanosecond)
	if _, ok := client.allocateAnswerModal(modal); !ok || len(client.modals) != 1 {
		t.Fatal("expiry did not release both limits")
	}
	for _, handle := range handles {
		if _, ok := client.lookupAnswerModal(handle); ok {
			t.Fatal("expired handle retained")
		}
	}
}

func TestAskAnswerUserCapPreservesSubmissionAndReplay(t *testing.T) {
	f, ask := answerFixture(t)
	recordAnswer(f, ask)
	wire := newSocketWire(t, f)
	before, err := f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var handle string
	for range modalUserCapacity {
		if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != "" {
			t.Fatal("eligible opening refused", got)
		}
		handle = openedHandle(t, receive(t, wire.ctx, wire.views))
	}
	if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != refusedReply {
		t.Fatal("fifth opening accepted", got)
	}
	select {
	case <-wire.views:
		t.Fatal("capped opening called views.open")
	default:
	}
	after, err := f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("modal opening changed durable history")
	}
	submit := answerSubmission(t, handle, "literal <!channel>")
	if got := wire.bot.decide(t.Context(), f.engine, f.config, submit); got != "" {
		t.Fatal("cap revoked issued handle", got)
	}
	before, err = f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := wire.bot.decide(t.Context(), f.engine, f.config, submit); got != replayReply {
		t.Fatal("cap revoked verified replay", got)
	}
	after, err = f.storage.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) || len(wire.bot.modals) != modalUserCapacity {
		t.Fatal("replay appended or submission released retained slot")
	}
	if _, ok := wire.bot.allocateAnswerModal(answerModal{SlackDecision: flow.SlackDecision{Team: "T123", User: "U123"}}); ok {
		t.Fatal("submitted handle stopped counting toward user cap")
	}
}

func TestAnswerModalOffersReleaseChoicesOnlyWhenAsked(t *testing.T) {
	for _, choices := range []bool{false, true} {
		var captured string
		client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			captured = string(body)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		}))
		if err := client.openChoiceModal(t.Context(), "trigger", "opaque", "Release failed", choices); err != nil {
			t.Fatal(err)
		}
		var body struct {
			View struct {
				Blocks []struct {
					BlockID string `json:"block_id"`
					Element struct {
						Type          string `json:"type"`
						ActionID      string `json:"action_id"`
						InitialOption struct {
							Value string `json:"value"`
						} `json:"initial_option"`
						Options []struct {
							Value string `json:"value"`
						} `json:"options"`
					} `json:"element"`
				} `json:"blocks"`
			} `json:"view"`
		}
		if err := json.Unmarshal([]byte(captured), &body); err != nil {
			t.Fatal(err)
		}
		blocks := body.View.Blocks
		if !choices {
			if len(blocks) != 2 || blocks[1].BlockID != answerBlock {
				t.Fatal("plain modal changed", captured)
			}
			continue
		}
		if len(blocks) != 3 || blocks[1].BlockID != choiceBlock || blocks[2].BlockID != answerBlock {
			t.Fatal(captured)
		}
		menu := blocks[1].Element
		var got []string
		for _, option := range menu.Options {
			got = append(got, option.Value)
		}
		if menu.Type != "static_select" || menu.ActionID != choiceInput || menu.InitialOption.Value != flow.ReleaseChoiceRunAgain || !reflect.DeepEqual(got, flow.ReleaseChoices) {
			t.Fatal(menu)
		}
	}
}

func choiceSubmission(t *testing.T, handle, choice, answer string) interaction {
	t.Helper()
	click := answerSubmission(t, handle, answer)
	data := fmt.Sprintf(`{"choice":{"release_choice":{"type":"static_select","selected_option":{"value":%q}}}}`, choice)
	var extra struct {
		Choice map[string]struct {
			Type           string  `json:"type"`
			Value          *string `json:"value"`
			SelectedOption *struct {
				Value string `json:"value"`
			} `json:"selected_option"`
		} `json:"choice"`
	}
	if err := json.Unmarshal([]byte(data), &extra); err != nil {
		t.Fatal(err)
	}
	click.View.State.Values[choiceBlock] = extra.Choice
	return click
}

func TestAnswerSubmissionChoiceShapeAndEngineGuard(t *testing.T) {
	principal := flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}
	for _, c := range []struct {
		name    string
		choices bool
		submit  func(t *testing.T, handle string) interaction
		want    string
	}{
		{"menu shown, no choice sent", true, func(t *testing.T, h string) interaction { return answerSubmission(t, h, "x") }, refusedReply},
		{"menu not shown, choice sent", false, func(t *testing.T, h string) interaction {
			return choiceSubmission(t, h, flow.ReleaseChoiceRunAgain, "x")
		}, refusedReply},
		{"fix forward on an ask that is not a failed release", true, func(t *testing.T, h string) interaction {
			return choiceSubmission(t, h, flow.ReleaseChoiceFixForward, "x")
		}, refusedReply},
		{"drop on an ask that is not a failed release", true, func(t *testing.T, h string) interaction { return choiceSubmission(t, h, flow.ReleaseChoiceDrop, "x") }, refusedReply},
		{"unknown choice", true, func(t *testing.T, h string) interaction { return choiceSubmission(t, h, "nonsense", "x") }, refusedReply},
		{"run again is a plain answer", true, func(t *testing.T, h string) interaction {
			return choiceSubmission(t, h, flow.ReleaseChoiceRunAgain, "x")
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, ask := answerFixture(t)
			recordAnswer(f, ask)
			wire := newSocketWire(t, f)
			handle, ok := wire.bot.allocateAnswerModal(answerModal{Span: ask.SlackAskSpan, Choices: c.choices, SlackDecision: principal})
			if !ok {
				t.Fatal("handle")
			}
			before := f.engine.LastSeq()
			got := wire.bot.decide(t.Context(), f.engine, f.config, c.submit(t, handle))
			if got != c.want {
				t.Fatal(got)
			}
			if c.want == refusedReply && f.engine.LastSeq() != before {
				t.Fatal("a refused submission wrote")
			}
			if c.want == "" && f.engine.LastSeq() == before {
				t.Fatal("the answer was not recorded")
			}
		})
	}
}

func failedReleaseFixture(t *testing.T) (*deliveryFixture, flow.SlackAsk, string) {
	t.Helper()
	f := newDeliveryFixture(t, "pat")
	ctx := t.Context()
	f.ok(f.engine.StartPlan(ctx, "test", "", "", "I1"))
	f.ok(f.engine.ProposePlan(ctx, "test", "", "I1", []flow.SliceSpec{{Title: "slice 1", Repo: "acme/app", Approvers: []string{"rev"}}}, ""))
	tier := 2
	f.ok(f.engine.ApprovePlan(ctx, "pat", "", "I1", &tier))
	claim, ok := flow.ClaimFrom(f.ok(f.engine.Claim(ctx, "laptop", "", "laptop", "", "")))
	if !ok {
		t.Fatal("no slice claimed")
	}
	slice := claim.SliceID
	f.ok(f.engine.Submit(ctx, "runner", "", claim.RunID, "metronome/"+slice))
	f.ok(f.engine.PROpened(ctx, "github", "", slice, "acme/app", 10, "sha"))
	f.ok(f.engine.ChecksCompleted(ctx, "github", "", slice, "sha", true))
	f.ok(f.engine.ReadyForReview(ctx, "github", "", slice))
	f.ok(f.engine.PRApproved(ctx, "github", "", slice, "sha", "rev"))
	f.ok(f.engine.PRMerged(ctx, "github", "", slice, ""))
	for _, other := range f.engine.SlackAsks() {
		f.ok(f.engine.ResolveFlag(ctx, "pat", "", other.FlagID, "answered on the board"))
	}
	release, ok := flow.ReleaseClaimFrom(f.ok(f.engine.ClaimRelease(ctx, "runner", "", flow.ReleaseClaimRequest{Runner: "release-runner"})))
	if !ok {
		t.Fatal("no release run")
	}
	f.ok(f.engine.ReportRelease(ctx, "runner", "", release.RunID, flow.ReleaseReport{Outcome: "failed", Reason: "Health check failed"}))
	var failure string
	f.engine.View(func(s *flow.State) { failure = s.Items["I1"].ReleaseFailure })
	for _, ask := range f.engine.SlackAsks() {
		if ask.Action == "answer" && ask.FlagID == failure {
			return f, ask, slice
		}
	}
	t.Fatal("the failed-release ask is not offered in Slack")
	return nil, flow.SlackAsk{}, ""
}

func TestSlackFailedReleaseAskOffersAndAppliesChoices(t *testing.T) {
	for _, choice := range flow.ReleaseChoices {
		t.Run(choice, func(t *testing.T) {
			f, ask, _ := failedReleaseFixture(t)
			recordAnswer(f, ask)
			wire := newSocketWire(t, f)
			if got := wire.bot.decide(t.Context(), f.engine, f.config, answerClick(t, ask)); got != "" {
				t.Fatal(got)
			}
			body := receive(t, wire.ctx, wire.views)
			if !strings.Contains(string(body["view"]), choiceInput) || !strings.Contains(string(body["view"]), flow.ReleaseChoiceFixForward) {
				t.Fatal("the modal has no choice menu", string(body["view"]))
			}
			submit := choiceSubmission(t, openedHandle(t, body), choice, "the reason")
			if got := wire.bot.decide(t.Context(), f.engine, f.config, submit); got != "" {
				t.Fatal(got)
			}
			var item flow.Item
			var history flow.ReleaseHistory
			f.engine.View(func(s *flow.State) {
				item = *s.Items["I1"]
				history, _ = s.ReleaseHistoryOf("I1")
			})
			resolution := history.Attempts[0].FailureResolution
			if resolution == nil {
				t.Fatal("the answer is missing from the release history", history)
			}
			switch choice {
			case flow.ReleaseChoiceRunAgain:
				if item.Status != flow.ItemReleasing || len(item.Slices) != 1 || resolution.Answer != "the reason" {
					t.Fatal(item, resolution)
				}
			case flow.ReleaseChoiceFixForward:
				if item.Status != flow.ItemExecuting || len(item.Slices) != 1 || !item.AmendPending() || resolution.Answer != "fix-forward: the reason" {
					t.Fatal(item, resolution)
				}
			case flow.ReleaseChoiceReleaseDone:
				if item.Status != flow.ItemDone || resolution.Answer != "release-done: the reason" {
					t.Fatal(item, resolution)
				}
			case flow.ReleaseChoiceDrop:
				if item.Status != flow.ItemDropped || resolution.Answer != "drop: the reason" {
					t.Fatal(item, resolution)
				}
			}
		})
	}
}

func TestSlackFailedReleaseChoicePermissions(t *testing.T) {
	for _, choice := range []string{flow.ReleaseChoiceFixForward, flow.ReleaseChoiceReleaseDone, flow.ReleaseChoiceDrop} {
		t.Run(choice, func(t *testing.T) {
			f, ask, _ := failedReleaseFixture(t)
			recordAnswer(f, ask)
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"operator"}
			eng, err := flow.NewEngine(t.Context(), cfg, f.storage, func() time.Time { return f.now })
			if err != nil {
				t.Fatal(err)
			}
			f.engine = eng
			f.ok(eng.AddCollaborator(t.Context(), "operator", "", "default", "sam"))
			f.ok(eng.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
			f.ok(eng.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
			f.ok(eng.SyncBacklog(t.Context(), "other-owner", "", "other", []flow.BacklogItem{{Ref: "ACME-2", Title: "Other", Owner: "other-owner"}}))
			claim := f.ok(eng.ClaimPlan(t.Context(), "lee", "", "planner", "other", "I2"))
			grant, err := eng.RunGrant(claim.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(2 * cfg.Lease)
			principal := flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}
			snapshot := func() string {
				var data []byte
				eng.View(func(st *flow.State) { data, _ = json.Marshal(st) })
				return string(data)
			}
			before, state := eng.LastSeq(), snapshot()
			for _, actor := range []string{"pat", "visitor", "sam", "lee"} {
				for _, c := range []context.Context{t.Context(), flow.WithLocalLoop(t.Context()), flow.WithRunGrant(t.Context(), grant)} {
					r, err := eng.AnswerSlackAskChoice(c, actor, ask.FlagID, ask.OwnedSeq, choice, "Patch the failure", principal)
					if flow.CodeOf(err) != flow.CodeForbidden || len(r.Events) != 0 || eng.LastSeq() != before || snapshot() != state {
						t.Fatal("unauthorized choice changed state", actor, r, err)
					}
				}
			}
			f.ok(eng.AddCollaborator(t.Context(), "operator", "", "default", "pat"))
			f.ok(eng.AnswerSlackAskChoice(t.Context(), "pat", ask.FlagID, ask.OwnedSeq, choice, "Patch the failure", principal))
			if !f.ok(eng.AnswerSlackAskChoice(t.Context(), "pat", ask.FlagID, ask.OwnedSeq, choice, "Patch the failure", principal)).Duplicate {
				t.Fatal("authorized retry did not replay")
			}
			f.ok(eng.RemoveCollaborator(t.Context(), "operator", "", "default", "pat"))
			before, state = eng.LastSeq(), snapshot()
			r, err := eng.AnswerSlackAskChoice(t.Context(), "pat", ask.FlagID, ask.OwnedSeq, choice, "Patch the failure", principal)
			if flow.CodeOf(err) != flow.CodeForbidden || len(r.Events) != 0 || eng.LastSeq() != before || snapshot() != state {
				t.Fatal("revoked retry changed state", r, err)
			}
		})
	}
}

func TestSlackUnroledFailedReleaseOwnerCanRunAgain(t *testing.T) {
	for _, choice := range []string{"", flow.ReleaseChoiceRunAgain} {
		t.Run(choice, func(t *testing.T) {
			f, ask, _ := failedReleaseFixture(t)
			recordAnswer(f, ask)
			cfg := flow.DefaultConfig()
			cfg.SignIn = true
			cfg.Operators = []string{"operator"}
			eng, err := flow.NewEngine(t.Context(), cfg, f.storage, func() time.Time { return f.now })
			if err != nil {
				t.Fatal(err)
			}
			f.ok(eng.AnswerSlackAskChoice(t.Context(), "pat", ask.FlagID, ask.OwnedSeq, choice, "Try again", flow.SlackDecision{Team: "T123", User: "U123", Channel: "D123", TS: "123.0001"}))
			eng.View(func(st *flow.State) {
				it := st.Items["I1"]
				if it.Status != flow.ItemReleasing || it.ReleaseFailure != "" || !it.HoldsRelease {
					t.Fatal(it)
				}
			})
		})
	}
}
