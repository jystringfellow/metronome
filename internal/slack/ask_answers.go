package slack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

const (
	askAnswerButton   = "metronome_ask_answer"
	answerCallback    = "metronome_ask_answer_modal"
	answerBlock       = "answer"
	answerInput       = "text"
	choiceBlock       = "choice"
	choiceInput       = "release_choice"
	modalCapacity     = 128
	modalUserCapacity = 4
	modalLifetime     = 15 * time.Minute
)

type answerModal struct {
	Span flow.SlackAskSpan
	// Choices is set when the modal was opened with the failed-release choice menu.
	Choices bool
	flow.SlackDecision
	ExpiresAt time.Time
}

func (c *Client) allocateAnswerModal(modal answerModal) (string, bool) {
	c.modalMu.Lock()
	defer c.modalMu.Unlock()
	now := c.now()
	userHandles := 0
	for key, entry := range c.modals {
		if !now.Before(entry.ExpiresAt) {
			delete(c.modals, key)
		} else if entry.Team == modal.Team && entry.User == modal.User {
			userHandles++
		}
	}
	if len(c.modals) >= modalCapacity || userHandles >= modalUserCapacity {
		return "", false
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", false
	}
	handle := hex.EncodeToString(random[:])
	if c.modals == nil {
		c.modals = make(map[string]answerModal)
	}
	modal.ExpiresAt = now.Add(modalLifetime)
	c.modals[handle] = modal
	return handle, true
}

func (c *Client) lookupAnswerModal(handle string) (answerModal, bool) {
	c.modalMu.Lock()
	defer c.modalMu.Unlock()
	modal, ok := c.modals[handle]
	if ok && !c.now().Before(modal.ExpiresAt) {
		delete(c.modals, handle)
		return answerModal{}, false
	}
	return modal, ok
}

func (c *Client) openModal(ctx context.Context, trigger, handle, question string) error {
	return c.openChoiceModal(ctx, trigger, handle, question, false)
}

// openChoiceModal opens the answer modal; with choices it adds the failed-release menu above the text field.
func (c *Client) openChoiceModal(ctx context.Context, trigger, handle, question string, choices bool) error {
	preview := askText(question, askPreviewSize)
	if preview == "" {
		preview = "Answer ask."
	}
	plain := func(text string) map[string]string { return map[string]string{"type": "plain_text", "text": text} }
	blocks := []any{map[string]any{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": preview}}}
	if choices {
		options := make([]any, 0, len(flow.ReleaseChoices))
		for _, choice := range flow.ReleaseChoices {
			options = append(options, map[string]any{"text": plain(choice), "value": choice})
		}
		blocks = append(blocks, map[string]any{"type": "input", "block_id": choiceBlock, "label": plain("How to continue"), "element": map[string]any{
			"type": "static_select", "action_id": choiceInput, "options": options, "initial_option": options[0]}})
	}
	blocks = append(blocks, map[string]any{"type": "input", "block_id": answerBlock, "label": plain("Answer"), "element": map[string]any{"type": "plain_text_input", "action_id": answerInput, "multiline": true, "min_length": 1, "max_length": 3000}})
	body := map[string]any{"trigger_id": trigger, "view": map[string]any{
		"type": "modal", "callback_id": answerCallback, "private_metadata": handle,
		"title": plain("Answer ask"), "submit": plain("Answer"), "close": plain("Cancel"),
		"blocks": blocks,
	}}
	var result envelope
	_, err := c.call(ctx, "views.open", nil, body, &result)
	return err
}

// Both phases repeat identity verification; an ephemeral handle grants no authority.
func (c *Client) answerAsk(ctx context.Context, eng *flow.Engine, cfg instance.Config, click interaction) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if cfg.Auth == nil || cfg.Slack == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		return refusedReply
	}
	var modal answerModal
	var answer, choice string
	submission := click.Type == "view_submission"
	if submission {
		if click.View.CallbackID != answerCallback {
			return refusedReply
		}
		var ok bool
		modal, ok = c.lookupAnswerModal(click.View.Metadata)
		if !ok || !validSlackID(click.Team.ID) || !validSlackID(click.User.ID) || modal.Team != click.Team.ID || modal.User != click.User.ID || (click.User.Team != "" && click.User.Team != modal.Team) {
			return refusedReply
		}
		fields := click.View.State.Values[answerBlock]
		input, exists := fields[answerInput]
		wantBlocks := 1
		if modal.Choices {
			wantBlocks = 2
			picks := click.View.State.Values[choiceBlock]
			pick, picked := picks[choiceInput]
			if len(picks) != 1 || !picked || pick.Type != "static_select" || pick.SelectedOption == nil {
				return refusedReply
			}
			choice = pick.SelectedOption.Value
		}
		if len(click.View.State.Values) != wantBlocks || len(fields) != 1 || !exists || input.Type != "plain_text_input" || input.Value == nil {
			return refusedReply
		}
		answer = *input.Value
	} else {
		if len(click.Actions) != 1 || click.Actions[0].ID != askAnswerButton || click.TriggerID == "" {
			return refusedReply
		}
		principal, ok := click.principal()
		if !ok {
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
		modal = answerModal{Span: flow.SlackAskSpan{FlagID: parts[0], OwnedSeq: seq}, SlackDecision: principal}
	}
	receipt, ok := eng.SlackAskReceipt(modal.Span.FlagID, modal.Span.OwnedSeq)
	if !ok || receipt.Action != "answer" || receipt.Recipient != modal.User || receipt.Team != modal.Team || receipt.Channel != modal.Channel || receipt.TS != modal.TS {
		return refusedReply
	}
	modal.Span.Person = receipt.Person
	email, reason := actorEmail(receipt.Person, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
	if reason != "" {
		return refusedReply
	}
	team, err := c.workspace(ctx)
	if err != nil || team != modal.Team {
		return refusedReply
	}
	member, err := c.userInfo(ctx, modal.User)
	if err != nil || member == nil || member.ID != modal.User || checkUser(func(string) {}, member, email, team) != "" {
		return refusedReply
	}
	if submission {
		result, err := eng.AnswerSlackAskChoice(ctx, receipt.Person, receipt.FlagID, receipt.OwnedSeq, choice, answer, modal.SlackDecision)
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
	question, err := eng.CanAnswerSlackAsk(ctx, receipt.Person, receipt.FlagID, receipt.OwnedSeq, modal.SlackDecision)
	if err != nil {
		return refusedReply
	}

	// The choice menu is offered only on a failed-release ask; the engine refuses a choice anywhere else.
	modal.Choices = eng.IsReleaseFailureAsk(receipt.FlagID)
	handle, ok := c.allocateAnswerModal(modal)
	if !ok {
		return refusedReply
	}
	if err := c.openChoiceModal(ctx, click.TriggerID, handle, question, modal.Choices); err != nil {
		c.modalMu.Lock()
		delete(c.modals, handle)
		c.modalMu.Unlock()
		return refusedReply
	}
	return ""
}
