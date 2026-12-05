package flow

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	SlackAskPost  = "post"
	SlackAskMove  = "move"
	SlackAskClose = "close"
)

type SlackAskSpan struct {
	FlagID   string `json:"flag_id"`
	Person   string `json:"person"`
	OwnedSeq int64  `json:"owned_seq"`
}

type SlackAskCoordinates struct {
	Team    string `json:"team_id"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

var slackAskSlackID = regexp.MustCompile(`^[A-Z0-9]+$`)
var slackAskTimestamp = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

type SlackAskMessage struct {
	SlackAskSpan
	Op string `json:"op"`
	SlackAskCoordinates
}

func (m SlackAskMessage) RequestID() string {
	return fmt.Sprintf("slack-ask:%s:%s:%d:%s", m.FlagID, m.Person, m.OwnedSeq, m.Op)
}

func ReservedSlackRequestID(value string) bool {
	for key := range strings.SplitSeq(value, ",") {
		key = strings.TrimSpace(key)
		if strings.HasPrefix(key, "slack:") || strings.HasPrefix(key, "slack-ask:") || strings.HasPrefix(key, "slack-digest:") {
			return true
		}
	}
	return false
}

type slackAskOwner struct {
	person string
	seq    int64
	post   SlackAskCoordinates
	edited bool
}

type SlackAsk struct {
	SlackAskSpan
	ItemID, Ref, Title, SliceID, Question string
	Ask                                   AskType
	Signoff, Off, Digest                  bool
	Op, NextOwner, Resolution, Resolver   string
	Post                                  SlackAskCoordinates
}

func (s *State) slackAskOwner(span SlackAskSpan) (int, bool) {
	owners := s.slackAskOwners[span.FlagID]
	index, ok := slices.BinarySearchFunc(owners, span.OwnedSeq, func(owner slackAskOwner, seq int64) int {
		return cmp.Compare(owner.seq, seq)
	})
	return index, ok && owners[index].person == span.Person
}

func (s *State) slackAskTerminal(f *Flag, index int) string {
	if index+1 < len(s.slackAskOwners[f.ID]) {
		return SlackAskMove
	}
	if f.Closed {
		return SlackAskClose
	}
	return ""
}

func (s *State) slackAsk(f *Flag, index int, now time.Time) (SlackAsk, bool) {
	owners := s.slackAskOwners[f.ID]
	owner := owners[index]
	view := SlackAsk{SlackAskSpan: SlackAskSpan{FlagID: f.ID, Person: owner.person, OwnedSeq: owner.seq}, Post: owner.post}
	switch view.Op = s.slackAskTerminal(f, index); view.Op {
	case SlackAskMove, SlackAskClose:
		if owner.post == (SlackAskCoordinates{}) || owner.edited {
			return SlackAsk{}, false
		}
		if view.Op == SlackAskMove {
			view.NextOwner = owners[index+1].person
		} else if f.Outcome == "timed_out" {
			view.Resolution = "Timed out"
		} else {
			view.Resolver = f.AnsweredBy
			switch f.resolution {
			case flagAnswered:
				view.Resolution = "Answered"
			case flagClosedWithoutAnswer:
				view.Resolution = "Closed without answer"
			default:
				view.Resolution = "Resolved"
			}
		}
	default:
		if f.answerTimedOut(now) || !(f.Ask.Valid() || f.Ask == AskAutoMergeHold || f.Ask == AskMerge || f.Ask == AskReview) {
			return SlackAsk{}, false
		}
		_, item := s.waitSubject(f.Subject)
		if item == nil {
			return SlackAsk{}, false
		}
		view.Op, view.Ask, view.Question = SlackAskPost, f.Ask, f.Question
		view.ItemID, view.Ref, view.Title = item.ID, item.Ref, item.Title
		if f.Subject.Kind == SubjectSlice {
			view.SliceID = f.Subject.ID
		}
		view.Signoff = item.ReleaseSignoff == f.ID
		mode := s.PersonSettings(owner.person).NotifySlack.Mode
		view.Off, view.Digest = mode == "off", mode == "digest"
	}
	return view, true
}

func (e *Engine) SlackAsks() []SlackAsk {
	var asks []SlackAsk
	e.View(func(s *State) {
		if e.uncertainSlackReceipt != nil {
			return
		}
		now := e.clock()
		for _, flag := range s.Flags {
			for index := range s.slackAskOwners[flag.ID] {
				if view, ok := s.slackAsk(flag, index, now); ok && !view.Digest {
					asks = append(asks, view)
				}
			}
		}
	})
	return asks
}

func (e *Engine) SlackAsk(span SlackAskSpan) (SlackAsk, bool) {
	var view SlackAsk
	var ok bool
	e.View(func(s *State) {
		if e.uncertainSlackReceipt != nil {
			return
		}
		if flag := s.Flags[span.FlagID]; flag != nil {
			if index, found := s.slackAskOwner(span); found {
				view, ok = s.slackAsk(flag, index, e.clock())
				ok = ok && !view.Digest
			}
		}
	})
	return view, ok
}

func (s *State) validateSlackAskMessage(m SlackAskMessage) (*slackAskOwner, error) {
	flag := s.Flags[m.FlagID]
	if flag != nil && m.Person != "" && m.OwnedSeq > 0 && m.OwnedSeq <= s.lastSeq &&
		slackAskSlackID.MatchString(m.Team) && slackAskSlackID.MatchString(m.Channel) && slackAskTimestamp.MatchString(m.TS) {
		if index, ok := s.slackAskOwner(m.SlackAskSpan); ok {
			owner := &s.slackAskOwners[m.FlagID][index]
			if m.Op == SlackAskPost && owner.post == (SlackAskCoordinates{}) ||
				(m.Op == SlackAskMove || m.Op == SlackAskClose) && !owner.edited &&
					owner.post == m.SlackAskCoordinates && m.Op == s.slackAskTerminal(flag, index) {
				return owner, nil
			}
		}
	}
	return nil, fail(CodeConflict, "Slack ask receipt does not match its ownership span")
}

func (s *State) applySlackAskMessage(event Event) error {
	m, err := decodeSlackReceipt[SlackAskMessage](event.Data)
	if err != nil {
		return err
	}
	if event.Actor != "metronome" || event.Auth != nil || event.ID != eventID(m.RequestID(), 0) ||
		m.OwnedSeq >= event.Seq {
		return fail(CodeConflict, "invalid Slack ask receipt")
	}
	owner, err := s.validateSlackAskMessage(m)
	if err != nil {
		return err
	}
	if m.Op == SlackAskPost {
		owner.post = m.SlackAskCoordinates
	} else {
		owner.edited = true
	}
	return nil
}

func (e *Engine) RecordSlackAskMessage(ctx context.Context, m SlackAskMessage) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.recordSlackReceipt(ctx, m.RequestID(), EvSlackAskMessage, m, func() error {
		_, err := e.state.validateSlackAskMessage(m)
		return err
	})
}
