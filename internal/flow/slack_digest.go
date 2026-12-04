package flow

import (
	"context"
	"fmt"
	"time"
)

const SlackDigestMaxLines = 20

type SlackDigestKey struct {
	Person   string `json:"person"`
	BasisSeq int64  `json:"basis_seq"`
}

func (key SlackDigestKey) RequestID() string {
	return fmt.Sprintf("slack-digest:%s:%d", key.Person, key.BasisSeq)
}

type SlackDigestSent struct {
	SlackDigestKey
	Channel string `json:"channel"`
	TS      string `json:"ts"`
	Listed  int    `json:"listed"`
	More    int    `json:"more"`
}

type slackDigestBasis struct {
	seq   int64
	at    time.Time
	every time.Duration
}

func (basis slackDigestBasis) due(now time.Time) bool {
	return basis.seq > 0 && !now.Before(basis.at.Add(basis.every))
}

func (s *State) applySlackDigestPreference(event Event, person string, pref SlackPreference) {
	if pref.Mode != "digest" {
		delete(s.slackDigests, person)
		return
	}
	if s.PersonSettings(person).NotifySlack != pref {
		every, _ := time.ParseDuration(pref.Every)
		s.slackDigests[person] = slackDigestBasis{seq: event.Seq, at: event.At, every: every}
	}
}

func (e *Engine) DueSlackDigests() []SlackDigestKey {
	var keys []SlackDigestKey
	e.View(func(s *State) {
		if e.uncertainSlackReceipt != nil {
			return
		}
		now := e.clock()
		for person, basis := range s.slackDigests {
			if basis.due(now) {
				keys = append(keys, SlackDigestKey{Person: person, BasisSeq: basis.seq})
			}
		}
	})
	return keys
}

func (e *Engine) SlackDigestInbox(key SlackDigestKey) []SlackAsk {
	var asks []SlackAsk
	e.View(func(s *State) {
		basis := s.slackDigests[key.Person]
		now := e.clock()
		if e.uncertainSlackReceipt != nil || basis.seq != key.BasisSeq || !basis.due(now) {
			return
		}
		for _, flag := range s.Inbox(key.Person) {
			if last := len(s.slackAskOwners[flag.ID]) - 1; last >= 0 {
				if ask, ok := s.slackAsk(flag, last, now); ok && ask.Op == SlackAskPost {
					asks = append(asks, ask)
				}
			}
		}
	})
	return asks
}

func (s *State) validateSlackDigestSent(receipt SlackDigestSent) error {
	if receipt.Person == "" || receipt.BasisSeq <= 0 || receipt.BasisSeq > s.lastSeq ||
		!slackAskSlackID.MatchString(receipt.Channel) || !slackAskTimestamp.MatchString(receipt.TS) ||
		receipt.Listed < 1 || receipt.Listed > SlackDigestMaxLines || receipt.More < 0 {
		return fail(CodeConflict, "invalid Slack digest receipt")
	}
	return nil
}

func (s *State) applySlackDigestSent(event Event) error {
	receipt, err := decodeSlackReceipt[SlackDigestSent](event.Data)
	if err != nil {
		return err
	}
	if event.Actor != "metronome" || event.Auth != nil || event.ID != eventID(receipt.RequestID(), 0) || event.Seq != s.lastSeq+1 {
		return fail(CodeConflict, "invalid Slack digest receipt event")
	}
	if _, exists := s.seen[event.ID]; exists {
		return fail(CodeConflict, "duplicate Slack digest receipt event")
	}
	if err := s.validateSlackDigestSent(receipt); err != nil {
		return err
	}
	if basis := s.slackDigests[receipt.Person]; basis.seq == receipt.BasisSeq {
		basis.seq, basis.at = event.Seq, event.At
		s.slackDigests[receipt.Person] = basis
	}
	return nil
}

func (e *Engine) RecordSlackDigestSent(ctx context.Context, receipt SlackDigestSent) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.recordSlackReceipt(ctx, receipt.RequestID(), EvSlackDigestSent, receipt, func() error {
		return e.state.validateSlackDigestSent(receipt)
	})
}
