package slack

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

const digestByteBudget = 3500

func digestMessage(board *url.URL, asks []flow.SlackAsk) (text string, listed int) {
	host := board.Hostname()
	ip, _ := netip.ParseAddr(host)
	if host == "" || board.User != nil || board.Fragment != "" || board.ForceQuery || board.RawQuery != "" ||
		(board.Scheme != "https" && !(board.Scheme == "http" && (strings.EqualFold(host, "localhost") || ip.IsLoopback()))) {
		return "", 0
	}
	const header = "Metronome asks waiting for you:\n"
	link := strings.NewReplacer("&", "&amp;", "|", "%7C", "<", "%3C", ">", "%3E").Replace(board.String())
	footer := "<" + link + "|Open on the board>"
	overflow := func(listed int) string {
		if more := len(asks) - listed; more > 0 {
			return fmt.Sprintf("and %d more\n", more)
		}
		return ""
	}
	var out strings.Builder
	out.WriteString(header)
	for _, ask := range asks[:min(len(asks), flow.SlackDigestMaxLines)] {
		item := ask.Ref
		if item == "" {
			item = ask.ItemID
		}
		subject := askText(item, 100)
		if ask.SliceID != "" {
			subject += " / " + askText(ask.SliceID, 80)
		}
		line := fmt.Sprintf("• %s — %s (%s)", subject, askText(ask.Title, 120), ask.Ask)
		preview := askText(ask.Question, askPreviewSize)
		available := digestByteBudget - out.Len() - 1 - len(overflow(listed+1)) - len(footer)
		if preview != "" && (listed != 0 || len(line)+2+len(preview) <= available) {
			line += ": " + preview
		}
		if len(line) > available {
			break
		}
		out.WriteString(line)
		out.WriteByte('\n')
		listed++
	}
	if listed == 0 {
		return "", 0
	}
	out.WriteString(overflow(listed))
	out.WriteString(footer)
	return out.String(), listed
}

func (sender *AskSender) deliverDigests(ctx, phaseCtx context.Context, eng *flow.Engine, cfg instance.Config, board *url.URL,
	workspace func(context.Context) string, lookup func(context.Context, string, string) askMapping, counts *AskCounts) {
	keys := eng.DueSlackDigests()
	slices.SortFunc(keys, func(left, right flow.SlackDigestKey) int { return cmp.Compare(left.Person, right.Person) })
	start, found := slices.BinarySearchFunc(keys, sender.digestAt, func(key flow.SlackDigestKey, person string) int {
		return cmp.Compare(key.Person, person)
	})
	if found {
		start++
	}
	pending := make(map[string]bool)
	for _, receipt := range sender.pending {
		if receipt.digest.Person != "" {
			pending[receipt.digest.Person] = true
		}
	}
	for step := 0; step < min(len(keys), askBatch) && phaseCtx.Err() == nil && len(sender.pending) < sender.capacity; step++ {
		key := keys[(start+step)%len(keys)]
		sender.digestAt = key.Person
		if pending[key.Person] {
			continue
		}
		sender.deliverDigest(ctx, phaseCtx, eng, cfg, board, key, workspace, lookup, counts)
	}
}

func (sender *AskSender) deliverDigest(ctx, phaseCtx context.Context, eng *flow.Engine, cfg instance.Config, board *url.URL, key flow.SlackDigestKey,
	workspace func(context.Context) string, lookup func(context.Context, string, string) askMapping, counts *AskCounts) {
	requestID := key.RequestID()
	email, reason := actorEmail(key.Person, cfg.Auth.ActorDomain, cfg.Slack.EmailDomains)
	if reason != "" || len(eng.SlackDigestInbox(key)) == 0 || workspace(phaseCtx) == "" || phaseCtx.Err() != nil {
		return
	}
	mapping := lookup(phaseCtx, key.Person, email)
	if mapping.recipient == "" || phaseCtx.Err() != nil || len(eng.SlackDigestInbox(key)) == 0 {
		return
	}
	channel, err := sender.client.openDM(phaseCtx, mapping.recipient)
	if err != nil {
		counts.Failed++
		return
	}
	asks := eng.SlackDigestInbox(key)
	if len(asks) == 0 || phaseCtx.Err() != nil {
		return
	}
	text, listed := digestMessage(board, asks)
	if listed == 0 {
		counts.Failed++
		return
	}
	if !slices.EqualFunc(asks, eng.SlackDigestInbox(key), flow.SlackAsk.Equal) || phaseCtx.Err() != nil {
		return
	}
	ts, err := sender.client.writeDM(ctx, channel, "", text, dmButtons{})
	if err != nil {
		counts.Failed++
		return
	}
	sender.pending[requestID] = askReceipt{digest: flow.SlackDigestSent{
		SlackDigestKey: key, Channel: channel, TS: ts, Listed: listed, More: len(asks) - listed,
	}}
	counts.Posted++
	recordCtx, cancel := context.WithTimeout(ctx, askPhaseTime)
	defer cancel()
	sender.record(recordCtx, eng, requestID, counts)
}
