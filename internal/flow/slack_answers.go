package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// This shared predicate mirrors board answering and tick's invalidations without writes.
func (e *Engine) canAnswerSlackFlag(f *Flag, span SlackAskSpan, now time.Time) bool {
	if f == nil || f.Closed || f.Owner != span.Person || !e.boardActorLocked(span.Person) {
		return false
	}
	owners := e.state.slackAskOwners[f.ID]
	if len(owners) == 0 || owners[len(owners)-1].seq != span.OwnedSeq {
		return false
	}
	switch f.Ask {
	case AskDecide, AskAnswer, AskVerify:
	case AskApprove:
		if f.Subject.Kind != SubjectSlice {
			return false
		}
	default:
		return false
	}
	_, it := e.state.waitSubject(f.Subject)
	if it == nil || it.ReleaseSignoff == f.ID {
		return false
	}
	tier, known := e.state.slackFlagTier(f)
	return known && tier < 3 && !e.state.tickWouldCloseFlag(f, now, e.cfg)
}

func checkSlackAnswerContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if AuthFrom(ctx) != nil {
		return fail(CodeForbidden, "invalid Slack answer identity")
	}
	if _, scoped := ctx.Value(runGrantKey{}).(RunGrant); scoped {
		return fail(CodeForbidden, "run tokens cannot answer Slack asks")
	}
	return nil
}

func (e *Engine) slackAnswerReceipt(ctx context.Context, actor, flagID string, ownedSeq int64, principal SlackDecision) (SlackAskMessage, error) {
	if err := checkSlackAnswerContext(ctx); err != nil {
		return SlackAskMessage{}, err
	}
	receipt, ok := e.slackAskReceiptLocked(flagID, ownedSeq)
	if !ok || receipt.Person != actor || receipt.Action != "answer" || receipt.Recipient != principal.User || receipt.Team != principal.Team || receipt.Channel != principal.Channel || receipt.TS != principal.TS {
		return SlackAskMessage{}, fail(CodeForbidden, "invalid Slack answer receipt")
	}
	return receipt, nil
}

// CanAnswerSlackAsk checks a delivered button and returns its question in one snapshot.
// Delivery preferences do not revoke an existing button. This never ticks.
func (e *Engine) CanAnswerSlackAsk(ctx context.Context, actor, flagID string, ownedSeq int64, principal SlackDecision) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	receipt, err := e.slackAnswerReceipt(ctx, actor, flagID, ownedSeq, principal)
	if err != nil {
		return "", err
	}
	if e.uncertainSlackReceipt != nil || len(e.uncertainSlackApprovals) != 0 {
		return "", ErrSlackCommitUncertain
	}
	if err := e.checkSlackAnswer(receipt, e.clock()); err != nil {
		return "", err
	}
	return e.state.Flags[flagID].Question, nil
}

func (e *Engine) checkSlackAnswer(receipt SlackAskMessage, now time.Time) error {
	owners := e.state.slackAskOwners[receipt.FlagID]
	if !e.canAnswerSlackFlag(e.state.Flags[receipt.FlagID], receipt.SlackAskSpan, now) || len(owners) == 0 || owners[len(owners)-1].disabled {
		return fail(CodeConflict, "answer requires the board")
	}
	return nil
}

// IsReleaseFailureAsk reports whether flagID is the open failed-release decide ask of an item, the one ask that
// takes a release choice. Slack offers the choices on exactly these asks.
func (e *Engine) IsReleaseFailureAsk(flagID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state.isReleaseFailureAsk(flagID)
}

func (s *State) isReleaseFailureAsk(flagID string) bool {
	f := s.Flags[flagID]
	if f == nil || f.Closed || f.Ask != AskDecide || f.Subject.Kind != SubjectItem {
		return false
	}
	it := s.Items[f.Subject.ID]
	return it != nil && it.Status == ItemReleasing && it.ReleaseFailure == flagID
}

// AnswerSlackAsk stores text unchanged; no answer is returned to Slack for display.
func (e *Engine) AnswerSlackAsk(ctx context.Context, actor, flagID string, ownedSeq int64, answer string, principal SlackDecision) (Result, error) {
	return e.AnswerSlackAskChoice(ctx, actor, flagID, ownedSeq, "", answer, principal)
}

// AnswerSlackAskChoice answers a Slack ask with an optional release choice. An empty choice or run-again is a plain
// answer. fix-forward, release-done and drop are accepted only on a failed-release ask and act exactly like the
// same choice from the CLI or API (ResolveReleaseFailure), with the Slack decision audit on the answer.
func (e *Engine) AnswerSlackAskChoice(ctx context.Context, actor, flagID string, ownedSeq int64, choice, answer string, principal SlackDecision) (Result, error) {
	if choice == ReleaseChoiceRunAgain {
		choice = ""
	}
	if choice != "" && choice != ReleaseChoiceFixForward && choice != ReleaseChoiceReleaseDone && choice != ReleaseChoiceDrop {
		return Result{}, fail(CodeInvalid, "unknown release choice %q", choice)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := checkSlackAnswerContext(ctx); err != nil {
		return Result{}, err
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	receipt, err := e.slackAnswerReceipt(ctx, actor, flagID, ownedSeq, principal)
	if err != nil {
		return Result{}, err
	}
	requestID := fmt.Sprintf("slack-ask:answer:%s:%d", flagID, ownedSeq)
	audit := SlackDecisionAudit{Via: "slack", SlackTeam: principal.Team, SlackUser: principal.User}
	stored := answer
	if choice != "" {
		stored = releaseChoiceAnswer(choice, answer)
	}
	if start, exists := e.requestStart(requestID); exists {
		ev := e.events[start]
		var prior flagResolved
		if ev.Type == EvFlagResolved && ev.Auth == nil && ev.Actor == actor && json.Unmarshal(ev.Data, &prior) == nil && prior.FlagID == flagID && prior.Owner == actor && prior.Resolution == flagAnswered && prior.Answer == stored && prior.SlackDecisionAudit != nil && *prior.SlackDecisionAudit == audit {
			return Result{Events: []Event{ev}, Duplicate: true}, nil
		}
		return Result{}, fail(CodeConflict, "different Slack answer replay")
	}
	now := e.clock()
	if err := e.checkSlackAnswer(receipt, now); err != nil {
		return Result{}, err
	}
	if !validNoteText(answer) || strings.TrimSpace(answer) == "" {
		return Result{}, fail(CodeInvalid, "invalid Slack answer text")
	}
	d := e.newDecider(now, actor, requestID)
	if choice == "" {
		d.emit(EvFlagResolved, flagResolved{FlagID: flagID, Owner: actor, Answer: answer, Resolution: flagAnswered, SlackDecisionAudit: &audit})
	} else {
		if !d.s.isReleaseFailureAsk(flagID) {
			return Result{}, fail(CodeConflict, "flag %s is not a failed-release ask", flagID)
		}
		if err := checkReleaseChoiceText(choice, answer); err != nil {
			return Result{}, err
		}
		f := d.s.Flags[flagID]
		if err := d.applyReleaseChoice(d.s.Items[f.Subject.ID], f, choice, answer, actor, &audit); err != nil {
			return Result{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result, err := e.commit(context.WithoutCancel(ctx), d)
	if err != nil {
		if e.uncertainSlackApprovals == nil {
			e.uncertainSlackApprovals = make(map[string]bool)
		}
		e.uncertainSlackApprovals[requestID] = true
		if _, guarded := e.store.(*slackApprovalFence); !guarded {
			e.store = &slackApprovalFence{Store: e.store}
		}
		return Result{}, fmt.Errorf("%w: %w", ErrSlackCommitUncertain, err)
	}
	return result, nil
}
