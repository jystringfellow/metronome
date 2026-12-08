package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func inboxActor(ctx context.Context, client api.Client) (string, error) {
	var who api.Identity
	if err := client.Get(ctx, "/v1/whoami", &who); err != nil {
		return "", err
	}
	if who.Actor == "" {
		return "", errors.New("actor is unknown; sign in or set --as for a local tracker")
	}
	return who.Actor, nil
}

func inboxPath(actor string) string {
	if actor == "." || actor == ".." {
		return "/v1/inbox/" + strings.Repeat("%2E", len(actor))
	}
	return "/v1/inbox/" + url.PathEscape(actor)
}

func boardItem(board api.Board, id string) *flow.Item {
	index := slices.IndexFunc(board.Items, func(item flow.Item) bool { return item.ID == id })
	if index < 0 {
		return nil
	}
	return &board.Items[index]
}

func inboxSlice(board api.Board, id string) *flow.Slice {
	index := slices.IndexFunc(board.Slices, func(slice flow.Slice) bool { return slice.ID == id })
	if index < 0 {
		return nil
	}
	return &board.Slices[index]
}

func inboxTools(board api.Board, flag flow.Flag, item *flow.Item) (string, []string, int64) {
	switch {
	case flag.Ask == flow.AskAutoMergeHold || flag.Ask == flow.AskReview || flag.Ask == flow.AskReply:
		return "", nil, 0
	case flag.Ask == flow.AskMerge:
		return "merge_pr", nil, 0
	case flag.Subject.Kind == flow.SubjectItem && item != nil:
		switch {
		case item.ReleaseSignoff == flag.ID:
			return "sign_off_release", nil, 0
		case flag.Ask == flow.AskApprove:
			if item.AmendPending() {
				var tool string
				var alternatives []string
				if item.AmendApprovalRefusal(flag.Owner) == nil {
					tool = "approve_plan"
				}
				if item.CanDeclineAmend(flag.Owner) {
					if tool == "" {
						tool = "send_back_plan"
					} else {
						alternatives = []string{"send_back_plan"}
					}
				}
				return tool, alternatives, item.Amend.Revision
			}
			if err := pendingSendBackRefusal(board.Proposals[item.ID], item, flag.Owner); err != nil {
				return "approve_plan", nil, item.ProposalRevision
			}
			return "approve_plan", []string{"send_back_plan"}, item.ProposalRevision
		case item.AutoApproval != nil && item.AutoApproval.NoticeID == flag.ID:
			if _, err := autoPlanSendBackSlices(board, item, flag.Owner); err != nil {
				return "answer_ask", nil, item.ProposalRevision
			}
			return "answer_ask", []string{"send_back_plan"}, item.ProposalRevision
		}
	}
	return "answer_ask", nil, 0
}

func inboxQuestion(flag flow.Flag, item *flow.Item, otherTools []string) string {
	if item != nil && flag.Subject.Kind == flow.SubjectItem && item.AutoApproval != nil &&
		item.AutoApproval.NoticeID == flag.ID && !slices.Contains(otherTools, "send_back_plan") {
		return strings.Replace(flag.Question, fmt.Sprintf("Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back %s --reason TEXT.", item.ID), "Answer to acknowledge.", 1)
	}
	return flag.Question
}

type inboxAsk struct {
	CriteriaRevision        int64           `json:"criteria_revision"`
	CurrentCriteriaRevision int64           `json:"current_criteria_revision"`
	CriteriaOutOfDate       bool            `json:"criteria_out_of_date"`
	ID                      string          `json:"id"`
	Type                    flow.AskType    `json:"type"`
	Subject                 flow.Subject    `json:"subject"`
	Question                string          `json:"question"`
	RaisedAt                time.Time       `json:"raised_at"`
	ItemID                  string          `json:"item_id"`
	SliceID                 string          `json:"slice_id"`
	Tool                    string          `json:"tool,omitempty"`
	OtherTools              []string        `json:"other_tools,omitempty"`
	ProposalRevision        int64           `json:"proposal_revision,omitempty"`
	Decisions               []inboxDecision `json:"decisions,omitempty"`
	Amend                   *flow.PlanAmend `json:"amend,omitempty"`
}

type inboxDecision struct {
	Decision   int    `json:"decision"`
	Question   string `json:"question"`
	Assumed    string `json:"assumed"`
	Answer     string `json:"answer,omitempty"`
	AnsweredBy string `json:"answered_by,omitempty"`
	Affects    []int  `json:"affects,omitempty"`
}

func (s *mcpSession) myInbox(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	client := *s.app.client
	actor, err := inboxActor(ctx, client)
	if err != nil {
		return s.fail(err)
	}
	var flags []flow.Flag
	if err := client.Get(ctx, inboxPath(actor), &flags); err != nil {
		return s.fail(err)
	}
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return s.fail(err)
	}
	asks := make([]inboxAsk, 0, len(flags))
	for _, flag := range flags {
		if flag.Closed || flag.Owner != actor {
			continue
		}
		ask := inboxAsk{CriteriaRevision: flag.CriteriaRevision, CurrentCriteriaRevision: flag.CurrentCriteriaRevision, CriteriaOutOfDate: flag.CriteriaOutOfDate, ID: flag.ID, Type: flag.Ask, Subject: flag.Subject, Question: flag.Question, RaisedAt: flag.RaisedAt}
		switch flag.Subject.Kind {
		case flow.SubjectItem:
			ask.ItemID = flag.Subject.ID
		case flow.SubjectSlice:
			ask.SliceID = flag.Subject.ID
			if slice := inboxSlice(board, ask.SliceID); slice != nil {
				ask.ItemID = slice.ItemID
			}
		}
		item := boardItem(board, ask.ItemID)
		ask.Tool, ask.OtherTools, ask.ProposalRevision = inboxTools(board, flag, item)
		ask.Question = inboxQuestion(flag, item, ask.OtherTools)
		if item != nil && flag.Subject.Kind == flow.SubjectItem {
			switch {
			case flag.Ask == flow.AskApprove && item.AmendPending():
				ask.Amend = item.Amend
				for index, decision := range item.Decisions {
					ask.Decisions = append(ask.Decisions, inboxDecision{Decision: index + 1, Question: decision.Question, Assumed: decision.Assumed, Answer: decision.Answer, AnsweredBy: decision.AnsweredBy, Affects: decision.Affects})
				}
			case flag.Ask == flow.AskApprove:
				for index, decision := range item.ProposalDecisions {
					ask.Decisions = append(ask.Decisions, inboxDecision{Decision: index + 1, Question: decision.Question, Assumed: decision.Assumed, Affects: decision.Affects})
				}
			case item.AutoApproval != nil && item.AutoApproval.NoticeID == flag.ID:
				for index, decision := range item.Decisions {
					ask.Decisions = append(ask.Decisions, inboxDecision{Decision: index + 1, Question: decision.Question, Assumed: decision.Assumed,
						Answer: decision.Answer, AnsweredBy: decision.AnsweredBy, Affects: decision.Affects})
				}
			}
		}
		asks = append(asks, ask)
	}
	notice := "Inbox actions require your confirmation in this MCP client."
	if !s.write {
		notice = "To use the suggested inbox tools, start metronome mcp --write without a runner or run token."
	}
	return s.reply(map[string]any{"actor": actor, "asks": asks, "notice": notice})
}
