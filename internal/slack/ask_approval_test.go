package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestAskApprovalDisclosure(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/")
	for _, amend := range []bool{false, true} {
		for _, long := range []bool{false, true} {
			ask := flow.SlackAsk{Action: "approve", Op: flow.SlackAskPost, ItemID: "I1", Title: "<!channel> <https://example.com|forged> & *title*", Ref: "ACME-1", PlanRevision: 42, Tier: 2, SliceCount: 3, Decisions: []flow.PlanDecision{{Question: "<!channel> <@U123> <https://example.com|fake>", Assumed: "Use *CSV* & export"}}}
			if amend {
				ask.PlanRevision = 0
				ask.AmendRevision = 51
				ask.Affected = []int{1, 2}
			}
			if long {
				ask.Decisions[0].Assumed = strings.Repeat("<&界", 2000)
			}
			text := askMessage(board, ask)
			if len(text) >= 2800 || !strings.Contains(text, "tier 2, 3 slices") || strings.Contains(text, "<!channel>") || strings.Contains(text, "<@U123>") || strings.Contains(text, "<https://example.com|fake>") {
				t.Fatal(text)
			}
			if amend && (!strings.Contains(text, "amend revision 51") || !strings.Contains(text, "Affected positions: [1 2]")) {
				t.Fatal(text)
			}
			if !amend && !strings.Contains(text, "plan revision 42") {
				t.Fatal(text)
			}
			if amend {
				if strings.Contains(text, "assumed decisions") || strings.Contains(text, "Use ＊CSV＊") {
					t.Fatal(text)
				}
			} else if long {
				if !strings.Contains(text, "Approving accepts 1 assumed decisions — review on the board") || strings.Contains(text, "Use ＊CSV＊") {
					t.Fatal(text)
				}
			} else if !strings.Contains(text, "Use ＊CSV＊ &amp; export") {
				t.Fatal(text)
			}
		}
	}
}

func newAskApprovalFixture(t *testing.T) (*deliveryFixture, flow.SlackAsk) {
	t.Helper()
	f := newDeliveryFixture(t, "pat")
	f.ok(f.engine.StartPlan(t.Context(), "planner", "", "", "I1"))
	f.ok(f.engine.ProposePlanWithDecisions(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, []flow.PlanDecision{{Question: "Format?", Assumed: "CSV", Affects: []int{1}}}, "pat"))
	for _, ask := range f.engine.SlackAsks() {
		if ask.Action == "approve" {
			return f, ask
		}
	}
	t.Fatal("approval not offered")
	return nil, flow.SlackAsk{}
}

func approvalClick(t *testing.T, ask flow.SlackAsk) interaction {
	t.Helper()
	var envelope struct {
		Payload interaction `json:"payload"`
	}
	if err := json.Unmarshal([]byte(clickJSON("ask", fmt.Sprintf("%s:%d", ask.FlagID, ask.OwnedSeq), "U123", "T123", "D123", "123.0001", askApproveButton)), &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Payload
}

func recordApproval(f *deliveryFixture, ask flow.SlackAsk, buttons bool) {
	f.t.Helper()
	receipt := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T123", Channel: "D123", TS: "123.0001"}}
	if buttons {
		receipt.Tier = &ask.Tier
		receipt.Recipient, receipt.Action, receipt.PlanRevision, receipt.AmendRevision = "U123", "approve", ask.PlanRevision, ask.AmendRevision
	}
	f.ok(f.engine.RecordSlackAskMessage(f.t.Context(), receipt))
}

func TestAskApprovalPostHelloAndClose(t *testing.T) {
	for _, hello := range []bool{false, true} {
		t.Run(fmt.Sprint(hello), func(t *testing.T) {
			f, ask := newAskApprovalFixture(t)
			wire := newSocketWire(t, f)
			wire.bot.buttons.Store(hello)
			sender := NewAskSender(wire.bot)
			counts := sender.Deliver(t.Context(), f.engine, f.config)
			if counts.Posted != 2 {
				t.Fatalf("posted %+v", counts)
			}
			var posted map[string]json.RawMessage
			for range counts.Posted {
				msg := receive(t, wire.ctx, wire.messages)
				if strings.Contains(string(msg["text"]), "plan revision") {
					posted = msg
				}
			}
			if posted == nil {
				t.Fatal("no approval disclosure")
			}
			var blocks []struct {
				Elements []struct {
					ID    string `json:"action_id"`
					Value string `json:"value"`
				}
			}
			if raw := posted["blocks"]; len(raw) > 0 {
				if err := json.Unmarshal(raw, &blocks); err != nil {
					t.Fatal(err)
				}
			}
			receipt, ok := f.engine.SlackAskReceipt(ask.FlagID, ask.OwnedSeq)
			if !ok {
				t.Fatal("receipt missing")
			}
			if hello {
				if len(blocks) != 2 || len(blocks[1].Elements) != 1 || blocks[1].Elements[0].ID != askApproveButton || blocks[1].Elements[0].Value != fmt.Sprintf("%s:%d", ask.FlagID, ask.OwnedSeq) || receipt.Recipient != "U123" || receipt.PlanRevision != ask.PlanRevision || receipt.Action != "approve" || receipt.Tier == nil || *receipt.Tier != ask.Tier {
					t.Fatalf("blocks=%+v receipt=%+v", blocks, receipt)
				}
				if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != "" {
					t.Fatal(got)
				}
				counts = sender.Deliver(t.Context(), f.engine, f.config)
				if counts.Updated != 2 {
					t.Fatal(counts)
				}
				for range counts.Updated {
					msg := receive(t, wire.ctx, wire.messages)
					if string(msg["blocks"]) != "[]" {
						t.Fatalf("buttons retained: %s", msg["blocks"])
					}
				}
			} else {
				if len(blocks) != 0 || receipt.Action != "" || receipt.Recipient != "" || receipt.PlanRevision != 0 || receipt.Tier != nil {
					t.Fatal(receipt)
				}
				wire.bot.buttons.Store(true)
				if counts = sender.Deliver(t.Context(), f.engine, f.config); counts.Posted != 0 || counts.Updated != 0 {
					t.Fatal("retrofitted old message")
				}
				before := f.engine.LastSeq()
				if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != refusedReply || f.engine.LastSeq() != before {
					t.Fatalf("prehello click: %q", got)
				}
			}
		})
	}
}

func TestAskApprovalIdentityAndReplay(t *testing.T) {
	for _, change := range []string{"success", "unconfirmed", "bot", "guest", "wrong member", "wrong email", "missing field", "workspace", "receipt user", "receipt channel", "receipt time", "receipt team", "malformed", "unmapped", "nonboard"} {
		t.Run(change, func(t *testing.T) {
			f, ask := newAskApprovalFixture(t)
			recordApproval(f, ask, true)
			wire := newSocketWire(t, f)
			click := approvalClick(t, ask)
			switch change {
			case "unconfirmed":
				wire.member = strings.Replace(eligibleMember, `"is_email_confirmed":true`, `"is_email_confirmed":false`, 1)
			case "bot":
				wire.member = strings.Replace(eligibleMember, `"is_bot":false`, `"is_bot":true`, 1)
			case "guest":
				wire.member = strings.Replace(eligibleMember, `"is_restricted":false`, `"is_restricted":true`, 1)
			case "wrong member":
				wire.member = strings.Replace(eligibleMember, "U123", "U456", 1)
			case "wrong email":
				wire.member = strings.Replace(eligibleMember, "pat@example.com", "other@example.com", 1)
			case "missing field":
				wire.member = strings.Replace(eligibleMember, `,"deleted":false`, "", 1)
			case "workspace":
				wire.member = strings.Replace(eligibleMember, "T123", "T456", 1)
			case "receipt user":
				click.User.ID = "U456"
			case "receipt channel":
				click.Container.Channel = "D456"
			case "receipt time":
				click.Container.TS = "123.0002"
			case "receipt team":
				click.Team.ID = "T456"
			case "malformed":
				click.Actions[0].Value = ask.FlagID + ":01"
			case "unmapped":
				f.config.Auth.ActorDomain = "other.example.com"
			case "nonboard":
				cfg := f.engine.Config()
				cfg.Operators = nil
				var err error
				f.engine, err = flow.NewEngine(t.Context(), cfg, f.storage, func() time.Time { return f.now })
				if err != nil {
					t.Fatal(err)
				}
			}
			before := f.engine.LastSeq()
			durable, _ := f.storage.Load(t.Context())
			got := wire.bot.decide(t.Context(), f.engine, f.config, click)
			if change == "success" {
				if got != "" {
					t.Fatal(got)
				}
				after := f.engine.LastSeq()
				if reply := wire.bot.decide(t.Context(), f.engine, f.config, click); reply != replayReply || f.engine.LastSeq() != after {
					t.Fatal("verified replay failed", reply)
				}
				f.restart()
				if reply := wire.bot.decide(t.Context(), f.engine, f.config, click); reply != replayReply || f.engine.LastSeq() != after {
					t.Fatal("restart replay failed", reply)
				}
				wire.member = strings.Replace(eligibleMember, `"is_email_confirmed":true`, `"is_email_confirmed":false`, 1)
				if reply := wire.bot.decide(t.Context(), f.engine, f.config, click); reply != refusedReply || f.engine.LastSeq() != after {
					t.Fatal("replay skipped fresh identity check", reply)
				}
			} else {
				stored, _ := f.storage.Load(t.Context())
				if got != refusedReply || f.engine.LastSeq() != before || !reflect.DeepEqual(durable, stored) {
					t.Fatalf("unsafe click reply=%q", got)
				}
			}
		})
	}
}

type askApprovalStore struct {
	flow.Store
	before func(context.Context)
	lost   bool
}

func (s *askApprovalStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if strings.HasPrefix(events[0].ID, "slack-ask:approve:") {
		if s.before != nil {
			s.before(ctx)
		}
		stored, err := s.Store.Append(ctx, events)
		if err != nil {
			return nil, err
		}
		if s.lost {
			return nil, errors.New("commit acknowledgement lost")
		}
		return stored, nil
	}
	return s.Store.Append(ctx, events)
}

func TestAskApprovalCommitUncertainty(t *testing.T) {
	f, ask := newAskApprovalFixture(t)
	recordApproval(f, ask, true)
	wrapped := &askApprovalStore{Store: f.storage, lost: true}
	var err error
	f.engine, err = flow.NewEngine(t.Context(), f.engine.Config(), wrapped, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	wire := newSocketWire(t, f)
	click := approvalClick(t, ask)
	if got := wire.bot.decide(t.Context(), f.engine, f.config, click); got != uncertainReply || got == refusedReply {
		t.Fatal(got)
	}
	before, _ := f.storage.Load(t.Context())
	if got := wire.bot.decide(t.Context(), f.engine, f.config, click); got != replayReply {
		t.Fatal(got)
	}
	after, _ := f.storage.Load(t.Context())
	if !reflect.DeepEqual(before, after) {
		t.Fatal("retry wrote a second batch")
	}
}

func TestAskApprovalWorkerDeadline(t *testing.T) {
	for _, phase := range []string{"auth.test", "users.info", "append"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, ask := newAskApprovalFixture(t)
				recordApproval(f, ask, true)
				// Use an in-process transport so synctest controls the identity and append waits.
				client := NewWithTransport("test", askTransport(func(req *http.Request) (*http.Response, error) {
					method := strings.TrimPrefix(req.URL.Path, "/api/")
					if phase == method {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					text := `{"ok":true,"team_id":"T123"}`
					if method == "users.info" {
						text = `{"ok":true,"user":` + eligibleMember + `}`
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(text))}, nil
				}))
				wrapped := &askApprovalStore{Store: f.storage}
				if phase == "append" {
					wrapped.before = func(ctx context.Context) {
						time.Sleep(11 * time.Second)
						if ctx.Err() != nil {
							t.Error("worker deadline reached append")
						}
					}
				}
				var err error
				f.engine, err = flow.NewEngine(t.Context(), f.engine.Config(), wrapped, func() time.Time { return f.now })
				if err != nil {
					t.Fatal(err)
				}
				before := f.engine.LastSeq()
				got := client.decide(t.Context(), f.engine, f.config, approvalClick(t, ask))
				if phase == "append" {
					if got != "" || f.engine.LastSeq() == before {
						t.Fatal("append did not complete", got)
					}
				} else if got != refusedReply || f.engine.LastSeq() != before {
					t.Fatal("expired identity admitted", got)
				}
			})
		})
	}
}

func TestSocketAskApprovalACKBusyAndReplay(t *testing.T) {
	f, ask := newAskApprovalFixture(t)
	recordApproval(f, ask, true)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	wrapped := &askApprovalStore{Store: f.storage, before: func(context.Context) { entered <- struct{}{}; <-release }}
	var err error
	f.engine, err = flow.NewEngine(t.Context(), f.engine.Config(), wrapped, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	wire := newSocketWire(t, f)
	conn := wire.start()
	before := f.engine.LastSeq()
	value := fmt.Sprintf("%s:%d", ask.FlagID, ask.OwnedSeq)
	wire.send(conn, clickJSON("first", value, "U123", "T123", "D123", "123.0001", askApproveButton), "first")
	receive(t, wire.ctx, entered) // ACK returned while append is still blocked.
	for i := 1; i < decisionSlots; i++ {
		key := fmt.Sprintf("queued%d", i)
		wire.send(conn, clickJSON(key, value, "U123", "T123", "D123", "123.0001", askApproveButton), key)
	}
	wire.send(conn, clickJSON("busy", value, "U123", "T123", "D123", "123.0001", askApproveButton), "busy")
	wire.reply(busyReply)
	close(release)
	for range decisionSlots - 1 {
		wire.reply(replayReply)
	}
	approvals := 0
	for _, ev := range f.engine.EventsAfter(before, 0) {
		if ev.Type == flow.EvPlanApproved {
			approvals++
		}
	}
	if approvals != 1 {
		t.Fatal("incorrect durable approval count", approvals)
	}
}

func TestAskAmendApproval(t *testing.T) {
	f, ask := newAskApprovalFixture(t)
	f.ok(f.engine.ApprovePlanDecisions(t.Context(), "pat", "", "I1", nil, &ask.PlanRevision, nil))
	var revision int64
	f.engine.View(func(s *flow.State) { revision = s.Items["I1"].DecisionRevision })
	f.ok(f.engine.DecidePlan(t.Context(), "pat", "", "I1", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
	result := f.ok(f.engine.ClaimPlan(flow.WithAuth(t.Context(), "https://issuer.example.com", "planner"), "planner", "", "planner", "", "I1"))
	claim, ok := flow.PlanClaimFrom(result)
	if !ok {
		t.Fatal(result)
	}
	grant, err := f.engine.RunGrant(result.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	f.ok(f.engine.ProposePlanForRun(flow.WithRunGrant(t.Context(), grant), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}}))
	ask = flow.SlackAsk{}
	for _, candidate := range f.engine.SlackAsks() {
		if candidate.Action == "approve" {
			ask = candidate
		}
	}
	if ask.AmendRevision == 0 || ask.PlanRevision != 0 {
		t.Fatal("amend action missing", ask)
	}
	recordApproval(f, ask, true)
	wire := newSocketWire(t, f)
	if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != "" {
		t.Fatal(got)
	}
	f.engine.View(func(s *flow.State) {
		if s.Items["I1"].Amend != nil || s.Slices["I1.1"].Title != "Export JSON" {
			t.Fatal("amend did not apply")
		}
	})
	if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != replayReply {
		t.Fatal(got)
	}
}

func TestAskApprovalDisclosureEscapedURLAndNoDecisions(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/?query=" + strings.Repeat("&", 440))
	for _, affected := range []bool{false, true} {
		t.Run(fmt.Sprint(affected), func(t *testing.T) {
			ask := flow.SlackAsk{Action: "approve", Op: flow.SlackAskPost, ItemID: "I1", PlanRevision: 42, Tier: 2, SliceCount: 3}
			if affected {
				ask.AmendRevision, ask.PlanRevision = 51, 0
				ask.Affected = make([]int, 2000)
			}
			text := askMessage(board, ask)
			if len(text) >= 2800 || strings.Contains(text, "0 assumed decisions") {
				t.Fatal(text)
			}
			if strings.Contains(text, "affected positions") != affected {
				t.Fatal("irrelevant affected-position warning", text)
			}
			if strings.Contains(text, "&amp;") {
				t.Fatal("oversized escaped link retained", text)
			}
		})
	}
	// Escaped URL growth must not displace assumptions that fit without that URL.
	ask := flow.SlackAsk{Action: "approve", Op: flow.SlackAskPost, ItemID: "I1", PlanRevision: 42, Decisions: []flow.PlanDecision{{Question: "Format?", Assumed: strings.Repeat("x", 1000)}}}
	text := askMessage(board, ask)
	if len(text) >= 2800 || strings.Contains(text, "Approving accepts") || !strings.Contains(text, ask.Decisions[0].Assumed) {
		t.Fatal("URL expansion hid fitting decisions", text)
	}
}

func reloadAskFixtureTier(f *deliveryFixture, tier int) {
	f.t.Helper()
	events, err := f.storage.Load(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range events {
		if events[i].Type != flow.EvItemAdded {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(events[i].Data, &data); err != nil {
			f.t.Fatal(err)
		}
		data["predicted_tier"] = tier
		events[i].Data, err = json.Marshal(data)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	f.storage = store.NewMemory()
	if _, err := f.storage.Append(f.t.Context(), events); err != nil {
		f.t.Fatal(err)
	}
	f.restart()
}

func TestAskApprovalTierDriftAndButtonRemoval(t *testing.T) {
	for _, tier := range []int{1, 3} {
		t.Run(fmt.Sprint(tier), func(t *testing.T) {
			f, ask := newAskApprovalFixture(t)
			wire := newSocketWire(t, f)
			wire.bot.buttons.Store(true)
			sender := NewAskSender(wire.bot)
			counts := sender.Deliver(t.Context(), f.engine, f.config)
			if counts.Posted != 2 {
				t.Fatal(counts)
			}
			for range counts.Posted {
				receive(t, wire.ctx, wire.messages)
			}
			receipt, ok := f.engine.SlackAskReceipt(ask.FlagID, ask.OwnedSeq)
			if !ok || receipt.Tier == nil || *receipt.Tier != 0 {
				t.Fatal("tier zero missing from receipt", receipt)
			}
			// Intake does not currently edit existing tiers; replay the drift fixture.
			reloadAskFixtureTier(f, tier)
			checked := make(chan struct{}, 1)
			wire.info = func(context.Context) { checked <- struct{}{} }
			before := f.engine.LastSeq()
			if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != refusedReply || f.engine.LastSeq() != before {
				t.Fatal("tier drift accepted", got)
			}
			select {
			case <-checked:
			default:
				t.Fatal("drift refusal skipped fresh identity")
			}
			wire.info = nil
			counts = sender.Deliver(t.Context(), f.engine, f.config)
			wantUpdates := 1
			if tier == 3 {
				wantUpdates = 2
			} // The answer notice also loses eligibility.
			if counts.Updated != wantUpdates || counts.Posted != 0 {
				t.Fatal("stale button not edited", counts)
			}
			for range counts.Updated {
				msg := receive(t, wire.ctx, wire.messages)
				if string(msg["blocks"]) != "[]" {
					t.Fatal("stale actions retained", msg)
				}
			}
			f.restart()
			counts = sender.Deliver(t.Context(), f.engine, f.config)
			if counts.Updated != 0 || counts.Posted != 0 {
				t.Fatal("disable repeated after restart", counts)
			}
			reloadAskFixtureTier(f, 0)
			counts = sender.Deliver(t.Context(), f.engine, f.config)
			if counts.Updated != 0 || counts.Posted != 0 {
				t.Fatal("button reenabled", counts)
			}
			before = f.engine.LastSeq()
			if got := wire.bot.decide(t.Context(), f.engine, f.config, approvalClick(t, ask)); got != refusedReply || f.engine.LastSeq() != before {
				t.Fatal("disabled button accepted", got)
			}
			f.ok(f.engine.ApprovePlanAtRevision(t.Context(), "pat", "board", "I1", nil, &ask.PlanRevision))
			counts = sender.Deliver(t.Context(), f.engine, f.config)
			if counts.Updated != 2 {
				t.Fatal("disable swallowed close edit", counts)
			}
			for range counts.Updated {
				msg := receive(t, wire.ctx, wire.messages)
				if string(msg["blocks"]) != "[]" {
					t.Fatal(msg)
				}
			}
		})
	}
}

func TestAskApprovalRedactsPersistedDecisionCredentials(t *testing.T) {
	runToken := "mrt_R123_" + strings.Repeat("a", 43)
	githubToken := "ghs_" + strings.Repeat("b", 36)
	f, _ := newAskApprovalFixture(t)
	f.ok(f.engine.ProposePlanWithDecisions(t.Context(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, []flow.PlanDecision{{Question: "Use " + runToken + " or " + githubToken + " <!channel>?", Assumed: "Keep " + githubToken + " and " + runToken, Affects: []int{1}}}, "pat"))
	// Output redaction protects decisions already stored by older runners.
	f.restart()
	wire := newSocketWire(t, f)
	wire.bot.buttons.Store(true)
	counts := NewAskSender(wire.bot).Deliver(t.Context(), f.engine, f.config)
	if counts.Posted != 2 {
		t.Fatal(counts)
	}
	found := false
	for range counts.Posted {
		msg := receive(t, wire.ctx, wire.messages)
		for _, field := range []string{"text", "blocks"} {
			raw := string(msg[field])
			if strings.Contains(raw, runToken) || strings.Contains(raw, githubToken) || strings.Contains(raw, "<!channel>") {
				t.Fatal("credential or mention reached Slack")
			}
		}
		if strings.Contains(string(msg["text"]), "plan revision") {
			found = true
			if !strings.Contains(string(msg["text"]), "[redacted]") {
				t.Fatal("decision redaction missing")
			}
		}
	}
	if !found {
		t.Fatal("no decision disclosure")
	}
	for _, token := range []string{runToken, githubToken} {
		for _, padding := range []int{0, 225, 239} {
			text := askText(strings.Repeat("x", padding)+token+" <!channel>", 240)
			if strings.Contains(text, token) || strings.Contains(text, token[:8]) || strings.Contains(text, "<!channel>") {
				t.Fatal("redaction happened after truncation")
			}
		}
	}
}
