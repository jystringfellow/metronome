package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

const (
	askApproveButton = "metronome_ask_approve"
	uncertainReply   = "Metronome could not confirm the result. Check the board before trying again."
	confirmButton    = "metronome_confirm"
	declineButton    = "metronome_decline"
	refusedReply     = "Metronome could not record this decision. Try again or use the board."
	busyReply        = "Metronome is busy. Try again or use the board."
	replayReply      = "Metronome already recorded this decision."
	decisionSlots    = 4
)

var (
	envelopeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	askFlagID  = regexp.MustCompile(`^F[1-9][0-9]{0,18}$`)
	proposalID = regexp.MustCompile(`^P[1-9][0-9]{0,18}$`)
	messageTS  = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{1,12}$`)
)

type socketEnvelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"envelope_id,omitempty"`
	Payload json.RawMessage `json:"payload"`
}

func (c *Client) socket(ctx context.Context) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var opened struct {
		URL string `json:"url"`
	}
	if _, err := c.call(ctx, "apps.connections.open", nil, nil, &opened); err != nil {
		return nil, err
	}
	address, err := url.Parse(opened.URL)
	if err != nil || address.Scheme != "wss" || address.Hostname() == "" || address.User != nil || strings.Contains(opened.URL, "#") {
		return nil, fmt.Errorf("Slack apps.connections.open: invalid socket URL")
	}
	upgrade := c.http
	upgrade.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	upgrade.Jar = nil
	conn, _, err := websocket.Dial(ctx, address.String(), &websocket.DialOptions{HTTPClient: &upgrade})
	if err != nil {
		return nil, fmt.Errorf("Slack socket upgrade failed")
	}
	conn.SetReadLimit(maxResponse)
	hello, err := readSocket(ctx, conn)
	if err != nil || hello.Type != "hello" {
		conn.CloseNow()
		return nil, fmt.Errorf("Slack socket did not receive hello")
	}
	return conn, nil
}

func (c *Client) CheckSocket(ctx context.Context) error {
	conn, err := c.socket(ctx)
	if err != nil {
		return err
	}
	conn.CloseNow()
	return nil
}

func readSocket(ctx context.Context, conn *websocket.Conn) (socketEnvelope, error) {
	var env socketEnvelope
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return env, fmt.Errorf("Slack socket read failed")
		}
		if kind == websocket.MessageText && json.Unmarshal(data, &env) == nil {
			return env, nil
		}
		env = socketEnvelope{}
	}
}

type interaction struct {
	Type      string `json:"type"`
	TriggerID string `json:"trigger_id"`
	View      struct {
		CallbackID string `json:"callback_id"`
		Metadata   string `json:"private_metadata"`
		State      struct {
			Values map[string]map[string]struct {
				Type           string  `json:"type"`
				Value          *string `json:"value"`
				SelectedOption *struct {
					Value string `json:"value"`
				} `json:"selected_option"`
			} `json:"values"`
		} `json:"state"`
	} `json:"view"`
	Team struct {
		ID string `json:"id"`
	} `json:"team"`
	User struct {
		ID   string `json:"id"`
		Team string `json:"team_id"`
	} `json:"user"`
	Channel struct {
		ID string `json:"id"`
	} `json:"channel"`
	Message struct {
		TS string `json:"ts"`
	} `json:"message"`
	Container struct {
		Type      string `json:"type"`
		Channel   string `json:"channel_id"`
		TS        string `json:"message_ts"`
		Ephemeral bool   `json:"is_ephemeral"`
	} `json:"container"`
	Actions []struct {
		Type  string `json:"type"`
		ID    string `json:"action_id"`
		Value string `json:"value"`
	} `json:"actions"`
}

func (i interaction) principal() (flow.SlackDecision, bool) {
	if len(i.Actions) != 1 || i.Actions[0].Type != "button" ||
		!validSlackID(i.Team.ID) || !validSlackID(i.User.ID) || !validSlackID(i.Container.Channel) ||
		!messageTS.MatchString(i.Container.TS) || i.Container.Type != "message" || i.Container.Ephemeral ||
		(i.User.Team != "" && i.User.Team != i.Team.ID) || (i.Channel.ID != "" && i.Channel.ID != i.Container.Channel) ||
		(i.Message.TS != "" && i.Message.TS != i.Container.TS) {
		return flow.SlackDecision{}, false
	}
	return flow.SlackDecision{Team: i.Team.ID, User: i.User.ID, Channel: i.Container.Channel, TS: i.Container.TS}, true
}

func (i interaction) decision() (id, verb string, principal flow.SlackDecision) {
	principal, ok := i.principal()
	if !ok || !proposalID.MatchString(i.Actions[0].Value) {
		return "", "", principal
	}
	switch i.Actions[0].ID {
	case confirmButton:
		verb = "confirm"
	case declineButton:
		verb = "decline"
	default:
		return "", "", principal
	}
	return i.Actions[0].Value, verb, principal
}

func (c *Client) decide(ctx context.Context, eng *flow.Engine, cfg instance.Config, click interaction) string {
	if click.Type == "view_submission" || (len(click.Actions) == 1 && click.Actions[0].ID == askAnswerButton) {
		return c.answerAsk(ctx, eng, cfg, click)
	}
	if len(click.Actions) == 1 && click.Actions[0].ID == askApproveButton {
		return c.approveAsk(ctx, eng, cfg, click)
	}
	id, verb, principal := click.decision()
	if id == "" {
		return refusedReply
	}
	proposal, ok := eng.SlackProposal(id)
	receipt := proposal.Receipt
	if !ok || !receipt.Buttons || receipt.Team != principal.Team || receipt.Recipient != principal.User ||
		receipt.Channel != principal.Channel || receipt.TS != principal.TS {
		return refusedReply
	}
	email, reason := actorEmail(proposal.Addressee, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
	if reason != "" {
		return refusedReply
	}
	team, err := c.workspace(ctx)
	if err != nil || team != principal.Team {
		return refusedReply
	}
	member, err := c.userInfo(ctx, principal.User)
	if err != nil || member == nil || member.ID != principal.User || checkUser(func(string) {}, member, email, team) != "" {
		return refusedReply
	}
	ctx = flow.WithSlackDecision(ctx, principal)
	key := "slack:" + id + ":" + verb
	var result flow.Result
	if verb == "confirm" {
		result, err = eng.ConfirmAction(ctx, proposal.Addressee, key, id)
	} else {
		result, err = eng.DeclineAction(ctx, proposal.Addressee, key, id, "")
	}
	if err != nil {
		return refusedReply
	}
	if result.Duplicate {
		return replayReply
	}
	return ""
}

func (c *Client) ephemeral(ctx context.Context, click interaction, text string) bool {
	if click.Type == "view_submission" {
		modal, ok := c.lookupAnswerModal(click.View.Metadata)
		if !ok || modal.User != click.User.ID || modal.Team != click.Team.ID || (click.User.Team != "" && click.User.Team != modal.Team) {
			return false
		}
		click.Container.Channel = modal.Channel
	}
	channel := click.Container.Channel
	if channel == "" {
		channel = click.Channel.ID
	}
	if !validSlackID(channel) || !validSlackID(click.User.ID) {
		return false
	}
	var result envelope
	_, err := c.call(ctx, "chat.postEphemeral", nil, map[string]string{"channel": channel, "user": click.User.ID, "text": text}, &result)
	return err == nil
}

func (c *Client) readClicks(ctx context.Context, conn *websocket.Conn, admit func(interaction)) error {
	for {
		env, err := readSocket(ctx, conn)
		if err != nil || env.Type == "disconnect" {
			return err
		}
		if !envelopeID.MatchString(env.ID) {
			continue
		}
		ack, _ := json.Marshal(struct {
			ID string `json:"envelope_id"`
		}{env.ID})
		ackCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = conn.Write(ackCtx, websocket.MessageText, ack)
		cancel()
		if err != nil {
			return fmt.Errorf("Slack socket ACK failed")
		}
		var click interaction
		if env.Type == "interactive" && json.Unmarshal(env.Payload, &click) == nil && (click.Type == "block_actions" || click.Type == "view_submission") {
			admit(click)
		}
	}
}

func (c *Client) RunSocket(ctx context.Context, app *Client, eng *flow.Engine, cfg instance.Config, report, log func(string)) {
	if cfg.Slack == nil || cfg.Auth == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		return
	}
	var busy, failed atomic.Uint64
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	report("busy=0 ephemeral_failed=0")
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		var lastFailed uint64
		for range changed {
			failures := failed.Load()
			report(fmt.Sprintf("busy=%d ephemeral_failed=%d", busy.Load(), failures))
			if failures != lastFailed {
				log("Slack ephemeral reply failed")
				lastFailed = failures
			}
		}
	}()
	failReply := func() {
		failed.Add(1)
		notify()
	}
	reply := func(click interaction, text string) {
		if text != "" && !c.ephemeral(ctx, click, text) {
			failReply()
		}
	}
	decisions, overflow := make(chan struct{}, decisionSlots), make(chan struct{}, 2)
	var workers sync.WaitGroup
	defer func() {
		workers.Wait()
		close(changed)
		<-reported
	}()
	start := func(slots chan struct{}, work func()) bool {
		select {
		case slots <- struct{}{}:
			workers.Go(func() { defer func() { <-slots }(); work() })
			return true
		default:
			return false
		}
	}
	admit := func(click interaction) {
		decisionCtx := ctx
		cancel := func() {}
		if click.Type == "view_submission" || (len(click.Actions) == 1 && (click.Actions[0].ID == askApproveButton || click.Actions[0].ID == askAnswerButton)) {
			decisionCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		}
		if !start(decisions, func() { defer cancel(); reply(click, c.decide(decisionCtx, eng, cfg, click)) }) {
			cancel()
			busy.Add(1)
			notify()
			if !start(overflow, func() { reply(click, busyReply) }) {
				failReply()
			}
		}
	}
	delay := time.Second
	for ctx.Err() == nil {
		conn, err := app.socket(ctx)
		if err == nil {
			c.buttons.Store(true)
			delay = time.Second
			err = c.readClicks(ctx, conn, admit)
			conn.CloseNow()
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log(err.Error())
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, 30*time.Second)
	}
}

func (c *Client) approveAsk(ctx context.Context, eng *flow.Engine, cfg instance.Config, click interaction) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if cfg.Auth == nil || cfg.Slack == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		return refusedReply
	}
	parts := strings.Split(click.Actions[0].Value, ":")
	if len(parts) != 2 || !askFlagID.MatchString(parts[0]) {
		return refusedReply
	}
	seq, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || seq <= 0 || strconv.FormatInt(seq, 10) != parts[1] {
		return refusedReply
	}
	principal, valid := click.principal()
	if !valid {
		return refusedReply
	}
	receipt, ok := eng.SlackAskReceipt(parts[0], seq)
	if !ok || receipt.Action != "approve" || receipt.Recipient != principal.User || receipt.Team != principal.Team || receipt.Channel != principal.Channel || receipt.TS != principal.TS {
		return refusedReply
	}
	email, reason := actorEmail(receipt.Person, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
	if reason != "" {
		return refusedReply
	}
	team, err := c.workspace(ctx)
	if err != nil || team != principal.Team {
		return refusedReply
	}
	member, err := c.userInfo(ctx, principal.User)
	if err != nil || member == nil || member.ID != principal.User || checkUser(func(string) {}, member, email, team) != "" {
		return refusedReply
	}
	result, err := eng.ApproveSlackPlan(ctx, receipt.Person, parts[0], seq, principal)
	if errors.Is(err, flow.ErrSlackCommitUncertain) {
		return uncertainReply
	}
	if err != nil {
		return refusedReply
	}
	if result.Duplicate {
		return replayReply
	}
	return ""
}
