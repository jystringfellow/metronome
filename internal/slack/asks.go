package slack

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
)

const (
	askBatch       = 24
	askPhaseTime   = 2 * time.Second
	askPendingSize = 32
	askPreviewSize = 240
)

type AskSender struct {
	client                 *Client
	capacity               int
	pending                map[string]askReceipt
	mapping                map[string]askMapping
	team                   string
	scanAt, postAt, editAt flow.SlackAskSpan
	digestAt               string
}

type askMapping struct{ recipient, reason string }

type askReceipt struct {
	ask    flow.SlackAskMessage
	digest flow.SlackDigestSent
}

func NewAskSender(client *Client) *AskSender {
	return &AskSender{client: client, capacity: askPendingSize, pending: make(map[string]askReceipt), mapping: make(map[string]askMapping)}
}

type AskCounts struct {
	Posted, Updated, Failed, Pending int
	Skipped                          map[string]int
}

func (counts AskCounts) String() string {
	return fmt.Sprintf("ask_posted=%d ask_updated=%d ask_failed=%d ask_pending=%d", counts.Posted, counts.Updated, counts.Failed, counts.Pending)
}

var askEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "｀", "*", "＊", "_", "＿", "~", "～")

func askCleanText(text string, limit int) string {
	text = flow.RedactRunTokens(githubapp.Redact(text))
	text = strings.Join(strings.Fields(strings.Map(func(char rune) rune {
		if unicode.IsControl(char) || unicode.Is(unicode.Cf, char) {
			return ' '
		}
		return char
	}, text)), " ")
	runes := []rune(text)
	if len(runes) > limit {
		text = string(runes[:limit-1]) + "…"
	}
	return text
}

func askText(text string, limit int) string { return askEscaper.Replace(askCleanText(text, limit)) }

func askMessage(board *url.URL, ask flow.SlackAsk) string {
	if ask.Action == "approve" && ask.Op == flow.SlackAskPost {
		return approvalMessage(board, ask)
	}
	flag := askText(ask.FlagID, 80)
	status := ""
	if ask.Op == flow.SlackAskMove {
		if ask.NextOwner == "" {
			status = "No longer assigned"
		} else {
			status = "Moved to " + askText(ask.NextOwner, 160)
		}
	}
	if ask.Op == flow.SlackAskClose {
		status = ask.Resolution
		if ask.Resolver != "" {
			status += " by " + askText(ask.Resolver, 160)
		}
	}
	if status != "" {
		status += "."
	}
	if ask.Op == flow.SlackAskDisable && (ask.PlanRevision > 0 || ask.AmendRevision > 0) {
		status = "Buttons disabled — review on the board."
	}
	if status != "" && ask.ItemID == "" {
		return "Metronome ask " + flag + ": " + status
	}
	link := *board
	link.Path = strings.TrimRight(link.Path, "/") + "/items/" + ask.ItemID
	link.RawPath = strings.TrimRight(board.EscapedPath(), "/") + "/items/" + url.PathEscape(ask.ItemID)
	escapedLink := strings.NewReplacer("&", "&amp;", "<", "%3C", ">", "%3E", "|", "%7C").Replace(link.String())
	if status != "" && (ask.PlanRevision > 0 || ask.AmendRevision > 0) {
		kind, revision := "Plan", ask.PlanRevision
		if ask.AmendRevision > 0 {
			kind, revision = "Amend", ask.AmendRevision
		}
		suffix := "Review on the board."
		if len(escapedLink) < 500 {
			suffix = "<" + escapedLink + "|Open on the board>"
		}
		return fmt.Sprintf("%s\nMetronome: %s — %s\n%s revision %d.\n%s", status, askText(ask.Ref, 60), askText(ask.Title, 60), kind, revision, suffix)
	}
	hint := "Answer with `metronome answer " + flag + ` "your answer"` + "`."
	switch {
	case ask.Signoff:
		hint = "Sign off with `metronome answer " + flag + ` "Signed off"` + "`."
	case ask.Ask == flow.AskApprove && ask.SliceID == "":
		hint = "Approve the plan with `metronome plan approve " + askText(ask.ItemID, 80) + "`."
	case ask.Ask == flow.AskAutoMergeHold:
		hint = "Veto with `metronome merge veto " + askText(ask.SliceID, 80) + " --reason TEXT`."
	case ask.Ask == flow.AskMerge:
		hint = "Merge in GitHub."
	case ask.Ask == flow.AskReview:
		hint = "Review on GitHub."
	}
	subject := "item-level"
	if ask.SliceID != "" {
		subject = "slice " + askText(ask.SliceID, 80)
	}
	if status != "" {
		return fmt.Sprintf("%s\nMetronome: %s — %s (%s, %s ask %s)\n%s\n<%s|Open on the board>", status, askText(ask.Ref, 160), askText(ask.Title, 160), subject, ask.Ask, flag, askText(ask.Question, askPreviewSize), escapedLink)
	}
	return fmt.Sprintf("Metronome: %s — %s (%s, %s ask %s)\n%s\n%s <%s|Open on the board>",
		askText(ask.Ref, 160), askText(ask.Title, 160), subject, ask.Ask, flag,
		askText(ask.Question, askPreviewSize), hint, strings.ReplaceAll(link.String(), "&", "&amp;"))
}

func askKey(ask flow.SlackAsk) string {
	return (flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: ask.Op}).RequestID()
}

func compareAskSpans(left, right flow.SlackAskSpan) int {
	if order := cmp.Compare(left.FlagID, right.FlagID); order != 0 {
		return order
	}
	return cmp.Compare(left.OwnedSeq, right.OwnedSeq)
}

func visitAsks(ctx context.Context, asks []flow.SlackAsk, cursor *flow.SlackAskSpan, visit func(flow.SlackAsk)) {
	slices.SortFunc(asks, func(left, right flow.SlackAsk) int { return compareAskSpans(left.SlackAskSpan, right.SlackAskSpan) })
	start, found := slices.BinarySearchFunc(asks, *cursor, func(ask flow.SlackAsk, key flow.SlackAskSpan) int {
		return compareAskSpans(ask.SlackAskSpan, key)
	})
	if found {
		start++
	}
	for step := 0; step < min(len(asks), askBatch) && ctx.Err() == nil; step++ {
		ask := asks[(start+step)%len(asks)]
		*cursor = ask.SlackAskSpan
		visit(ask)
	}
}

func (sender *AskSender) record(ctx context.Context, eng *flow.Engine, key string, counts *AskCounts) {
	receipt := sender.pending[key]
	var err error
	if receipt.digest.Person != "" {
		_, err = eng.RecordSlackDigestSent(ctx, receipt.digest)
	} else {
		_, err = eng.RecordSlackAskMessage(ctx, receipt.ask)
	}
	if err != nil {
		counts.Failed++
		return
	}
	delete(sender.pending, key)
}

func (sender *AskSender) canWrite(key string) bool {
	_, pending := sender.pending[key]
	return !pending && len(sender.pending) < sender.capacity
}

func (sender *AskSender) awaitingPost(ask flow.SlackAsk) bool {
	if ask.Op != flow.SlackAskPost || ask.Post != (flow.SlackAskCoordinates{}) {
		return false
	}
	_, pending := sender.pending[askKey(ask)]
	return !pending
}

func (sender *AskSender) write(ctx, phaseCtx context.Context, eng *flow.Engine, board *url.URL, ask flow.SlackAsk, coords flow.SlackAskCoordinates, recipient string, counts *AskCounts) {
	key := askKey(ask)
	if !sender.canWrite(key) {
		return
	}
	if latest, ok := eng.SlackAsk(ask.SlackAskSpan); !ok || !latest.Equal(ask) || phaseCtx.Err() != nil {
		return
	}
	buttons := dmButtons{}
	message := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: ask.Op, SlackAskCoordinates: coords}
	if ask.Op == flow.SlackAskPost {
		limit := 160
		if ask.Action == "approve" {
			limit = 60
			message.PlanRevision, message.AmendRevision = ask.PlanRevision, ask.AmendRevision
		}
		ref, title := askCleanText(ask.Ref, limit), askCleanText(ask.Title, limit)
		message.PostedRef, message.PostedTitle = &ref, &title
	}
	if ask.Op == flow.SlackAskPost && (ask.Action == "approve" || ask.Action == "answer") && sender.client.buttons.Load() {
		buttons = dmButtons{value: fmt.Sprintf("%s:%d", ask.FlagID, ask.OwnedSeq), askApproval: ask.Action == "approve", askAnswer: ask.Action == "answer"}
		tier := ask.Tier
		if ask.Action == "approve" {
			message.Tier = &tier
		}
		message.Recipient, message.Action, message.PlanRevision, message.AmendRevision = recipient, ask.Action, ask.PlanRevision, ask.AmendRevision
	}
	ts, err := sender.client.writeDM(ctx, coords.Channel, coords.TS, askMessage(board, ask), buttons)
	if err != nil {
		counts.Failed++
		return
	}
	coords.TS = ts
	message.SlackAskCoordinates = coords
	sender.pending[key] = askReceipt{ask: message}
	if ask.Op == flow.SlackAskPost {
		counts.Posted++
	} else {
		counts.Updated++
	}
	recordCtx, cancel := context.WithTimeout(ctx, askPhaseTime)
	defer cancel()
	sender.record(recordCtx, eng, key, counts)
}

func askActor(ask flow.SlackAsk, cfg instance.Config) (string, string) {
	if ask.Person == "" {
		return "", "no_owner"
	}
	return actorEmail(ask.Person, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
}

func (sender *AskSender) Deliver(ctx context.Context, eng *flow.Engine, cfg instance.Config) AskCounts {
	counts := AskCounts{Skipped: map[string]int{}}
	if cfg.Slack == nil || cfg.Auth == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		return counts
	}
	board, err := url.Parse(cfg.BoardURL)
	if err != nil || board.Host == "" {
		counts.Failed++
		return counts
	}
	roundCtx, cancel := context.WithTimeout(ctx, 5*askPhaseTime)
	defer cancel()
	recordCtx, endRecord := context.WithTimeout(roundCtx, askPhaseTime)
	for _, key := range slices.Sorted(maps.Keys(sender.pending)) {
		if recordCtx.Err() != nil {
			break
		}
		sender.record(recordCtx, eng, key, &counts)
	}
	endRecord()
	var open, edits []flow.SlackAsk
	for _, ask := range eng.SlackAsks() {
		if sender.awaitingPost(ask) {
			open = append(open, ask)
		} else if ask.Op != flow.SlackAskPost {
			edits = append(edits, ask)
		}
	}
	var team string
	var attempted bool
	workspace := func(ctx context.Context) string {
		if !attempted {
			attempted = true
			var err error
			team, err = sender.client.workspace(ctx)
			if err != nil {
				clear(sender.mapping)
				counts.Failed++
			} else if sender.team != team {
				clear(sender.mapping)
				sender.team = team
			}
		}
		return team
	}
	editCtx, endEdit := context.WithTimeout(roundCtx, askPhaseTime)
	visitAsks(editCtx, edits, &sender.editAt, func(ask flow.SlackAsk) {
		if latest, ok := eng.SlackAsk(ask.SlackAskSpan); !ok || !latest.Equal(ask) || !sender.canWrite(askKey(ask)) {
			return
		}
		if workspace(editCtx) == ask.Post.Team {
			sender.write(ctx, editCtx, eng, board, ask, ask.Post, "", &counts)
		}
	})
	endEdit()
	if team == "" {
		attempted = false
	}
	checked := make(map[string]askMapping)
	current := func(ctx context.Context, ask flow.SlackAsk) bool {
		latest, ok := eng.SlackAsk(ask.SlackAskSpan)
		return ok && latest.Equal(ask) && ctx.Err() == nil
	}
	lookupPerson := func(ctx context.Context, person, email string) askMapping {
		mapping, ok := checked[email]
		if !ok {
			member, err := sender.client.lookup(ctx, email)
			if err != nil {
				delete(sender.mapping, person)
				counts.Failed++
			} else {
				mapping.reason = checkUser(func(string) {}, member, email, team)
				if mapping.reason == "" {
					mapping.recipient = member.ID
				}
				sender.mapping[person] = mapping
			}
			checked[email] = mapping
		}
		return mapping
	}
	lookup := func(ctx context.Context, ask flow.SlackAsk) askMapping {
		email, reason := askActor(ask, cfg)
		if reason != "" || !current(ctx, ask) || workspace(ctx) == "" || !current(ctx, ask) {
			return askMapping{}
		}
		return lookupPerson(ctx, ask.Person, email)
	}
	scanCtx, endScan := context.WithTimeout(roundCtx, askPhaseTime)
	visitAsks(scanCtx, open, &sender.scanAt, func(ask flow.SlackAsk) { lookup(scanCtx, ask) })
	endScan()
	if team == "" {
		attempted = false
	}
	var posts []flow.SlackAsk
	for _, ask := range open {
		if !ask.Off && len(sender.pending) < sender.capacity {
			if _, reason := askActor(ask, cfg); reason == "" {
				posts = append(posts, ask)
			}
		}
	}
	postCtx, endPost := context.WithTimeout(roundCtx, askPhaseTime)
	visitAsks(postCtx, posts, &sender.postAt, func(ask flow.SlackAsk) {
		if !sender.canWrite(askKey(ask)) {
			return
		}
		mapping := lookup(postCtx, ask)
		if mapping.recipient == "" || !current(postCtx, ask) {
			return
		}
		channel, err := sender.client.openDM(postCtx, mapping.recipient)
		if err != nil {
			counts.Failed++
			return
		}
		sender.write(ctx, postCtx, eng, board, ask, flow.SlackAskCoordinates{Team: team, Channel: channel}, mapping.recipient, &counts)
	})
	endPost()
	if team == "" {
		attempted = false
	}
	digestCtx, endDigest := context.WithTimeout(roundCtx, askPhaseTime)
	sender.deliverDigests(ctx, digestCtx, eng, cfg, board, workspace, lookupPerson, &counts)
	endDigest()
	active := make(map[string]bool)
	for _, ask := range eng.SlackAsks() {
		if !sender.awaitingPost(ask) {
			continue
		}
		_, reason := askActor(ask, cfg)
		if reason == "" {
			active[ask.Person] = true
			mapping := sender.mapping[ask.Person]
			reason = mapping.reason
			if reason == "" && mapping.recipient != "" && ask.Off {
				reason = "off"
			}
		}
		if reason != "" {
			counts.Skipped[reason]++
		}
	}
	maps.DeleteFunc(sender.mapping, func(person string, _ askMapping) bool { return !active[person] })
	counts.Pending = len(sender.pending)
	return counts
}

// Approval disclosures include whole assumptions or an explicit count fallback.
func approvalMessage(board *url.URL, ask flow.SlackAsk) string {
	kind, revision := "plan", ask.PlanRevision
	if ask.AmendRevision > 0 {
		kind, revision = "amend", ask.AmendRevision
	}
	text := fmt.Sprintf("Metronome: %s — %s\nApprove %s revision %d, tier %d, %d slices.", askText(ask.Ref, 60), askText(ask.Title, 60), kind, revision, ask.Tier, ask.SliceCount)
	if len(ask.Affected) > 0 {
		text += fmt.Sprintf(" Affected positions: %v.", ask.Affected)
	}
	link := *board
	link.Path = strings.TrimRight(link.Path, "/") + "/items/" + ask.ItemID
	link.RawPath = strings.TrimRight(board.EscapedPath(), "/") + "/items/" + url.PathEscape(ask.ItemID)
	suffix := "\nReview on the board."
	escapedLink := strings.NewReplacer("&", "&amp;", "<", "%3C", ">", "%3E", "|", "%7C").Replace(link.String())
	if len(escapedLink) < 500 {
		suffix = "\n<" + escapedLink + "|Open on the board>"
	}
	decisions := ""
	if ask.AmendRevision == 0 {
		for _, decision := range ask.Decisions {
			decisions += "\n" + askText(decision.Question, 10000) + ": " + askText(decision.Assumed, 10000)
		}
		if len(ask.Decisions) > 0 && len(text)+len(decisions)+len(suffix) > 2799 {
			decisions = fmt.Sprintf("\nApproving accepts %d assumed decisions — review on the board", len(ask.Decisions))
		}
	}
	// Affected positions are bounded by plan validation, but historical data may be larger.
	if len(text)+len(decisions)+len(suffix) > 2799 {
		text = fmt.Sprintf("Approve %s revision %d, tier %d, %d slices.", kind, revision, ask.Tier, ask.SliceCount)
		if len(ask.Affected) > 0 {
			text += " Review affected positions on the board."
		}
	}
	return text + decisions + suffix
}
