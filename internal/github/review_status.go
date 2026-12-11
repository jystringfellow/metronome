package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

const statusMarker = "<!-- metronome:review-status -->"

const reviewStatusLineLimit = 100

const clearedReviewStatus = "Metronome review status: nothing to explain."

type ReviewStatusWriter interface {
	EditPRComment(ctx context.Context, repo, commentID, body string) error
}

func (g GH) EditPRComment(ctx context.Context, repo, commentID, body string) error {
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=mutation($id:ID!,$body:String!){updateIssueComment(input:{id:$id,body:$body}){clientMutationId}}`, "-f", "id="+commentID, "-f", "body="+body)
	if err != nil {
		return err
	}
	var result struct {
		Errors []struct{ Message string }
		Data   struct {
			UpdateIssueComment json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if len(result.Errors) > 0 {
		return fmt.Errorf("GitHub refused the comment edit: %s", result.Errors[0].Message)
	}
	if len(result.Data.UpdateIssueComment) == 0 || string(result.Data.UpdateIssueComment) == "null" {
		return fmt.Errorf("GitHub did not confirm the comment edit")
	}
	return nil
}

func hasStatusMarker(body string) bool {
	body = strings.TrimRight(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	return strings.HasSuffix(body, "\n\n"+statusMarker) || body == statusMarker
}

type statusLine struct {
	acting          bool
	label, url, why string
	at              time.Time
	id              string
}

type reviewStatus struct {
	head  string
	lines []statusLine
}

type statusClassifier struct {
	sl        flow.Slice
	settings  flow.ReviewSettings
	snap      *Snapshot
	activity  *Activity
	canWrite  func(string) (bool, error)
	cover     approvalCover
	carriedBy map[string]string
	recorded  map[string]bool
	eligible  map[string]bool
	queued    map[string]bool
	deadline  time.Time
	reworking bool
	lines     []statusLine
}

func explainReview(sl flow.Slice, settings flow.ReviewSettings, owner string, snap *Snapshot, read *ActivityRead, now time.Time, canWrite func(string) (bool, error), cover approvalCover) (reviewStatus, error) {
	c := statusClassifier{sl: sl, settings: settings, snap: snap, activity: read.Activity, canWrite: canWrite, cover: cover,
		carriedBy: map[string]string{}, recorded: map[string]bool{}, eligible: map[string]bool{}, queued: map[string]bool{}}
	for _, cmd := range sl.ReviewCommands {
		if !sl.MatchesPR(cmd.Repo, cmd.Number) {
			continue
		}
		if cmd.CarriedBy != "" {
			c.carriedBy[cmd.CommandID] = cmd.CarriedBy
		} else {
			c.recorded[cmd.CommandID] = true
		}
	}
	quiet := time.Duration(settings.QuietSeconds) * time.Second
	switch {
	case sl.Status == flow.SliceInReview:
		newest, err := c.quietEntries(owner)
		if err != nil {
			return reviewStatus{}, err
		}
		if quiet > 0 && !newest.IsZero() {
			c.deadline = newest.Add(quiet)
		}
	case sl.Status == flow.SliceApproved:
		f, err := assessFeedback(sl, settings, owner, snap, read, now, canWrite, cover)
		if err != nil {
			return reviewStatus{}, err
		}
		for _, id := range f.IDs {
			c.eligible[id] = true
		}
		if quiet > 0 && len(f.IDs) > 0 {
			c.deadline = f.LatestAt.Add(quiet)
		}
	case sl.Status == flow.SliceQueued && sl.Rework:
		c.reworking = true
		for _, entry := range sl.ReviewComments {
			c.queued[entry.ID] = true
		}
	}
	if err := c.classify(); err != nil {
		return reviewStatus{}, err
	}
	slices.SortStableFunc(c.lines, func(a, b statusLine) int {
		if a.acting != b.acting {
			if a.acting {
				return -1
			}
			return 1
		}
		if order := a.at.Compare(b.at); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})
	return reviewStatus{head: snap.HeadSHA, lines: c.lines}, nil
}

// quietEntries mirrors the quiet-period count in reviewTrigger.
func (c *statusClassifier) quietEntries(owner string) (time.Time, error) {
	anchor, floor, _ := reviewTriggerFloor(c.sl)
	owned := map[string]bool{}
	for _, cmd := range c.sl.ReviewCommands {
		if c.sl.MatchesPR(cmd.Repo, cmd.Number) && cmd.CarriedBy != "" {
			owned[cmd.CommandID] = true
			if cmd.Kind != "thread" {
				owned[cmd.EntryID] = true
			}
		}
	}
	threadOf := map[string]string{}
	for _, thread := range c.activity.Threads {
		for _, comment := range thread.Comments {
			threadOf[comment.ID] = thread.ID
		}
	}
	var openThread func(Thread) bool
	if c.sl.PR != nil && c.sl.PR.FeedbackAnyTime {
		open := map[string]bool{}
		for _, thread := range c.activity.Threads {
			opener, err := unansweredOpener(thread, c.settings, c.sl, owner, c.snap, c.activity, c.canWrite)
			if err != nil {
				return time.Time{}, err
			}
			open[thread.ID] = opener != nil
		}
		openThread = func(thread Thread) bool { return open[thread.ID] }
	}
	var newest time.Time
	consider := func(comment Comment, kind string, _, quiet, early bool) bool {
		if quiet && (early || comment.CreatedAt.After(anchor)) {
			id := comment.ID
			if kind == "thread" {
				id = threadOf[comment.ID]
			}
			c.eligible[id] = true
			if comment.CreatedAt.After(newest) {
				newest = comment.CreatedAt
			}
		}
		return false
	}
	_, _, err := collectReviewEntries(c.sl, c.settings, c.activity, c.canWrite, reviewEntryScope{
		owned: owned, head: c.snap.HeadSHA, floor: floor, consider: consider, openThread: openThread, cover: c.cover,
	})
	return newest, err
}

func (c *statusClassifier) metronomeComment(comment Comment) bool {
	return slices.Contains(c.sl.ReviewReplies, comment.ID) || slices.Contains(c.sl.CriteriaSyncComments, comment.ID) ||
		(isViewer(comment.Author, c.activity.Viewer) && (strings.Contains(comment.Body, replyMarker) ||
			strings.Contains(comment.Body, criteriaMarker) || strings.Contains(comment.Body, statusMarker)))
}

func (c *statusClassifier) add(acting bool, label, url, why string, at time.Time, id string) {
	c.lines = append(c.lines, statusLine{acting: acting, label: label, url: url, why: why, at: at, id: id})
}

func (c *statusClassifier) person(comment Comment) (skip, own, trusted bool, err error) {
	login := strings.ToLower(comment.Author.Login)
	if login == "" || login == "ghost" || strings.TrimSpace(comment.Body) == "" || c.metronomeComment(comment) {
		return true, false, false, nil
	}
	if IsSelfComment(comment, c.sl) {
		return false, true, false, nil
	}
	trusted, err = Counted(comment, c.settings, c.sl, c.activity, c.canWrite)
	return false, false, trusted, err
}

func (c *statusClassifier) command(comment Comment, label string) {
	id := comment.ID
	seen := c.sl.CommandTracking != nil && slices.Contains(c.sl.CommandTracking.Seen, id)
	var floor time.Time
	var cutoff string
	belowFloor := false
	if c.sl.PR != nil && !c.sl.PR.FeedbackAnyTime {
		_, floor, cutoff = reviewTriggerFloor(c.sl)
		belowFloor = !comment.CreatedAt.After(floor)
	}
	switch {
	case c.carriedBy[id] != "":
		c.add(false, label, comment.URL, "already carried into rework by run "+c.carriedBy[id], comment.CreatedAt, id)
	case c.reworking && c.recorded[id]:
		c.add(true, label, comment.URL, "the queued rework carries it", comment.CreatedAt, id)
	case slices.Contains(c.sl.ReviewHandled, id) || reviewAlreadyActedOn(c.sl, id) || !commandFresh(c.sl, id, comment.CreatedAt) || (seen && !c.recorded[id]):
		c.add(false, label, comment.URL, "already acted on; the same command does not start rework twice", comment.CreatedAt, id)
	case !c.recorded[id] && belowFloor:
		c.add(false, label, comment.URL, "posted at or before the "+cutoff+" cutoff ("+floor.UTC().Format("15:04 UTC")+"); commands from before then do not start rework", comment.CreatedAt, id)
	case c.reworking:
		c.add(true, label, comment.URL, "the queued rework carries it", comment.CreatedAt, id)
	default:
		c.add(true, label, comment.URL, "starts a rework", comment.CreatedAt, id)
	}
}

func (c *statusClassifier) feedback(label, url string, at time.Time, id string, topLevel bool) {
	switch {
	case c.queued[id]:
		c.add(true, label, url, "queued for rework", at, id)
	case c.reworking:
	case c.eligible[id] && !c.deadline.IsZero():
		c.add(false, label, url, "waiting for the quiet period, which ends at "+c.deadline.UTC().Format("15:04 UTC"), at, id)
	case c.eligible[id] || (topLevel && at.After(c.sl.PR.FirstSeenAt)):
		c.add(false, label, url, c.needsCommand(), at, id)
	}
}

func (c *statusClassifier) needsCommand() string {
	if c.settings.Command == "" {
		return "plain comments do not start rework on this workstream"
	}
	return "needs a `" + statusText(c.settings.Command) + "` command to start rework"
}

const untrustedReason = "author is not a trusted reviewer on this workstream"
const ownRunReason = "comment by a run on this slice: a run's own notes never start rework"

func (c *statusClassifier) classify() error {
	head := c.snap.HeadSHA
	for _, thread := range c.activity.Threads {
		if thread.Resolved || len(thread.Comments) == 0 {
			continue
		}
		comments := slices.Clone(thread.Comments)
		slices.SortStableFunc(comments, func(a, b Comment) int { return a.CreatedAt.Compare(b.CreatedAt) })
		label := "thread on `" + statusText(thread.Path) + "`"
		if thread.Path == "" {
			label = "review thread"
		}
		if thread.Outdated {
			label += " (outdated)"
		}
		var opener *Comment
		var trusted, own, untrusted bool
		for index, comment := range comments {
			skip, self, counted, err := c.person(comment)
			if err != nil {
				return err
			}
			if skip {
				continue
			}
			if opener == nil {
				opener = &comments[index]
				own = self
			}
			if matched, _ := commandBody(comment.Body, c.settings.Command); matched && counted {
				c.command(comment, "`"+statusText(c.settings.Command)+"` in "+label)
				continue
			}
			trusted = trusted || counted
			untrusted = untrusted || (!counted && !self)
		}
		switch {
		case opener == nil:
		case trusted:
			c.feedback(label, opener.URL, opener.CreatedAt, thread.ID, false)
		case own:
			c.add(false, label, opener.URL, ownRunReason, opener.CreatedAt, thread.ID)
		case untrusted:
			c.add(false, label, opener.URL, untrustedReason, opener.CreatedAt, thread.ID)
		}
	}
	topLevel := func(comment Comment, kind string, covered bool) error {
		skip, own, trusted, err := c.person(comment)
		if err != nil || skip {
			return err
		}
		matched, _ := commandBody(comment.Body, c.settings.Command)
		label := kind + " from `" + statusText(comment.Author.Login) + "`"
		if matched {
			label = "`" + statusText(c.settings.Command) + "` from `" + statusText(comment.Author.Login) + "`"
		}
		switch {
		case own:
			c.add(false, label, comment.URL, ownRunReason, comment.CreatedAt, comment.ID)
		case !trusted:
			c.add(false, label, comment.URL, untrustedReason, comment.CreatedAt, comment.ID)
		case matched:
			c.command(comment, label)
		case covered:
			c.add(false, label, comment.URL, "covered by an approval at this head (`"+short(head)+"`)", comment.CreatedAt, comment.ID)
		case slices.Contains(c.sl.ReviewHandled, comment.ID):
		default:
			c.feedback(label, comment.URL, comment.CreatedAt, comment.ID, true)
		}
		return nil
	}
	for _, comment := range c.activity.Conversation {
		if err := topLevel(comment, "comment", c.cover.coversConversation(comment, c.settings)); err != nil {
			return err
		}
	}
	for _, review := range c.activity.ReviewBodies {
		matched, _ := commandBody(review.Body, c.settings.Command)
		if review.State == ReviewApproved && !matched && c.sl.Status == flow.SliceApproved {
			continue
		}
		if err := topLevel(review.Comment, "review", c.cover.coversApprovedBody(review, c.settings, head)); err != nil {
			return err
		}
	}
	return nil
}

func statusText(text string) string {
	text = strings.Map(func(r rune) rune {
		switch r {
		case '`', '<', '>', '\n', '\r', '\t':
			return -1
		}
		return r
	}, text)
	runes := []rune(text)
	if len(runes) > 100 {
		return string(runes[:99]) + "…"
	}
	return text
}

func statusLink(label, url string) string {
	if !strings.HasPrefix(url, "https://") || strings.ContainsAny(url, " \t\r\n()<>[]`\"'") {
		return label
	}
	return "[" + label + "](" + url + ")"
}

func renderReviewStatus(status reviewStatus, command string) string {
	if len(status.lines) == 0 {
		return clearedReviewStatus + "\n\n" + statusMarker
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Metronome review status · head `%s`\n", short(status.head))
	shown := status.lines[:min(len(status.lines), reviewStatusLineLimit)]
	for _, section := range []struct {
		acting bool
		title  string
	}{{true, "Acting on"}, {false, "Not acting on, and why"}} {
		first := true
		for _, line := range shown {
			if line.acting != section.acting {
				continue
			}
			if first {
				fmt.Fprintf(&b, "\n**%s**\n", section.title)
				first = false
			}
			fmt.Fprintf(&b, "- %s: %s\n", statusLink(line.label, line.url), line.why)
		}
	}
	if omitted := len(status.lines) - len(shown); omitted > 0 {
		fmt.Fprintf(&b, "- and %d more\n", omitted)
	}
	if command != "" {
		fmt.Fprintf(&b, "\nTo make Metronome act on a comment, put `%s` on the first line of a reply in its thread or of a new comment.\n", statusText(command))
	}
	b.WriteString("\n" + statusMarker)
	return b.String()
}

func sameStatusBody(a, b string) bool {
	normalize := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return normalize(a) == normalize(b)
}

func (p Poller) syncReviewStatus(ctx context.Context, sliceID string, snap *Snapshot, read *ActivityRead, res *PollResult) {
	writer, ok := p.Reviews.(ReviewStatusWriter)
	if !p.ReviewStatus || !ok || snap == nil || snap.State != PROpen || snap.Draft || snap.ReviewsIncomplete || read.stage != readFull {
		return
	}
	if complete, _ := ReviewActivityComplete(snap, read); complete.Readiness != ReadinessReady {
		return
	}
	sl, board, err := p.cachedSliceBoard(ctx, res, sliceID)
	if err != nil || !sl.MatchesPR(snap.Repo, snap.Number) || sl.PR.HeadSHA != snap.HeadSHA {
		return
	}
	if sl.Status != flow.SliceInReview && sl.Status != flow.SliceApproved && !(sl.Status == flow.SliceQueued && sl.Rework) {
		return
	}
	settings, exists := res.settings[sl.Workstream]
	if !exists {
		settings = flow.DefaultReviewSettings()
	}
	canWrite := p.canWrite(ctx, snap.Repo, res)
	cover := feedbackCover(sl, snap, read, res.items[sl.ItemID], res.mergeSettings[sl.Workstream], settings, canWrite)
	status, err := explainReview(sl, settings, board.ItemOwner(sl.ItemID), snap, read, p.now(), canWrite, cover)
	if err != nil {
		return
	}
	var existing []Comment
	for _, comment := range read.Activity.Conversation {
		if isViewer(comment.Author, read.Activity.Viewer) && hasStatusMarker(comment.Body) {
			existing = append(existing, comment)
		}
	}
	if len(existing) == 0 && len(status.lines) == 0 {
		return
	}
	body := renderReviewStatus(status, settings.Command)
	ref := FormatPRRef(snap.Repo, snap.Number)
	if len(existing) == 0 {
		_, err = p.Reviews.CommentOnPR(ctx, snap.Repo, snap.Number, body)
	}
	for index, comment := range existing {
		want := body
		if index > 0 {
			want = clearedReviewStatus + "\n\n" + statusMarker
		}
		if sameStatusBody(comment.Body, want) {
			continue
		}
		if err = writer.EditPRComment(ctx, snap.Repo, comment.ID, want); err != nil {
			break
		}
	}
	if err != nil {
		if p.ReviewCache.statusFailed(ref) {
			message := fmt.Sprintf("%s: review status comment not written on %s: %s", sliceID, ref, mergeDetail(err.Error()))
			res.Notes = append(res.Notes, message)
			res.ReviewStatusFailures = append(res.ReviewStatusFailures, ref)
		}
		return
	}
	p.ReviewCache.statusWritten(ref)
}

func (cache *ReviewCache) statusFailed(ref string) bool {
	if cache == nil {
		return true
	}
	_, reported := cache.statusFailures.LoadOrStore(ref, true)
	return !reported
}

func (cache *ReviewCache) statusWritten(ref string) {
	if cache != nil {
		cache.statusFailures.Delete(ref)
	}
}
