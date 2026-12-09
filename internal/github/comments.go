package github

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

type ReviewSource interface {
	Activity(context.Context, string, int) (*Activity, error)
	CanWrite(context.Context, string, string) (bool, error)
	ReplyToThread(context.Context, string, int, string, string) (string, error)
	ResolveThread(context.Context, string, string) error
	CommentOnPR(context.Context, string, int, string) (string, error)
}

type Author struct {
	Login  string
	Bot    bool
	Person bool
}

func (author *Author) UnmarshalJSON(data []byte) error {
	var wire struct {
		Login string
		Type  string `json:"__typename"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*author = Author{Login: wire.Login, Bot: wire.Type == "Bot", Person: wire.Type == "User"}
	return nil
}

type Comment struct {
	ID, URL, Body string
	Author        Author
	CreatedAt     time.Time
}
type Thread struct {
	ID, Path           string
	Line               int
	Resolved, Outdated bool
	Comments           []Comment
}
type ReviewBody struct {
	Comment
	State     ReviewState
	CommitSHA string
}
type Activity struct {
	ReviewDecision        string
	ReviewDecisionUnknown bool
	Visibility, Viewer    string
	HeadSHA               string
	Author                Author
	Threads               []Thread
	Conversation          []Comment
	ReviewBodies          []ReviewBody
	Truncated             bool
	Gaps                  []Gap
}
type connection[T any] struct {
	Nodes      []T
	TotalCount int
	PageInfo   struct {
		HasNextPage, HasPreviousPage bool
		StartCursor, EndCursor       string
	}
}

func (c connection[T]) truncated() bool {
	return c.TotalCount > len(c.Nodes) || c.PageInfo.HasNextPage || c.PageInfo.HasPreviousPage
}

const commentFields = `id url body createdAt author { login __typename }`
const pageFields = `totalCount pageInfo { hasNextPage hasPreviousPage }`
const activityQuery = `query($owner:String!,$name:String!,$number:Int!){viewer{login} repository(owner:$owner,name:$name){visibility pullRequest(number:$number){reviewDecision headRefOid reviewThreads(first:100){` + pageFields + ` nodes{id path line originalLine isResolved isOutdated comments(first:100){` + pageFields + ` nodes{` + commentFields + `}}}} comments(last:100){` + pageFields + ` nodes{` + commentFields + `}} reviews(last:100){` + pageFields + ` nodes{id url body submittedAt state commit{oid} author{login __typename}}} author{login __typename}}}}`

func ParseActivity(data []byte) (*Activity, error) {
	wire, err := parseActivityPage(data)
	if err != nil {
		return nil, err
	}
	pr := wire.Data.Repository.PullRequest
	activity := &Activity{HeadSHA: pr.HeadRefOid, Author: pr.Author, Visibility: wire.Data.Repository.Visibility, Viewer: wire.Data.Viewer.Login, Conversation: pageNodes(pr.Comments)}
	activity.ReviewDecision, activity.ReviewDecisionUnknown = pr.ReviewDecision.Value, !pr.ReviewDecision.Present
	if activity.ReviewDecisionUnknown {
		activity.Gaps = append(activity.Gaps, Gap{"activity", 0, -1, "review decision omitted"})
	}
	activity.Gaps = appendInitialGap(activity.Gaps, "reviewThreads", pr.ReviewThreads)
	for _, thread := range pageNodes(pr.ReviewThreads) {
		activity.Threads = append(activity.Threads, thread.thread(pageNodes(thread.Comments)))
		activity.Gaps = appendInitialGap(activity.Gaps, threadPart(thread.ID), thread.Comments)
	}
	for _, review := range pageNodes(pr.Reviews) {
		activity.ReviewBodies = append(activity.ReviewBodies, review.body())
	}
	activity.Gaps = appendInitialGap(activity.Gaps, "comments", pr.Comments)
	activity.Gaps = appendInitialGap(activity.Gaps, "reviews", pr.Reviews)
	activity.Truncated = len(activity.Gaps) > 0
	return activity, nil
}
func (g GH) ActivityPage(ctx context.Context, repo string, number int) (*Activity, error) {
	data, err := g.reviewQuery(ctx, repo, number, activityQuery)
	if err != nil {
		return nil, err
	}
	return ParseActivity(data)
}
func (g GH) CanWrite(ctx context.Context, repo, login string) (bool, error) {
	data, err := g.call(ctx, repo, "api", "repos/"+repo+"/collaborators/"+login+"/permission")
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return false, nil
		}
		return false, fmt.Errorf("%w; check review.trust (fork instances can use logins)", err)
	}
	var permission struct {
		Permission string
		User       struct{ Permissions struct{ Push bool } }
	}
	if err := json.Unmarshal(data, &permission); err != nil {
		return false, err
	}
	return permission.User.Permissions.Push || permission.Permission == "admin" || permission.Permission == "maintain" || permission.Permission == "write", nil
}
func (g GH) ReplyToThread(ctx context.Context, repo string, number int, threadID, body string) (string, error) {
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=mutation($id:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){comment{id}}}`, "-f", "id="+threadID, "-f", "body="+body)
	if err != nil {
		return "", err
	}
	var result struct {
		Data struct {
			AddPullRequestReviewThreadReply struct{ Comment struct{ ID string } }
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	id := result.Data.AddPullRequestReviewThreadReply.Comment.ID
	if id == "" {
		return "", fmt.Errorf("missing reply ID")
	}
	return id, nil
}
func (g GH) ResolveThread(ctx context.Context, repo, threadID string) error {
	data, err := g.call(ctx, repo, "api", "graphql", "-f", `query=mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{isResolved}}}`, "-f", "id="+threadID)
	if err != nil {
		return err
	}
	var result struct {
		Data struct {
			ResolveReviewThread struct{ Thread struct{ IsResolved bool } }
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if !result.Data.ResolveReviewThread.Thread.IsResolved {
		return fmt.Errorf("GitHub did not confirm thread resolution")
	}
	return nil
}
func (g GH) CommentOnPR(ctx context.Context, repo string, number int, body string) (string, error) {
	data, err := g.call(ctx, repo, "api", fmt.Sprintf("repos/%s/issues/%d/comments", repo, number), "-f", "body="+body)
	if err != nil {
		return "", err
	}
	var result struct {
		ID string `json:"node_id"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", fmt.Errorf("missing comment ID")
	}
	return result.ID, nil
}

func includes(logins []string, login string) bool {
	for _, entry := range logins {
		if strings.EqualFold(entry, login) {
			return true
		}
	}
	return false
}

const replyMarker = "<!-- metronome:reply"

func (p Poller) postReplies(ctx context.Context, sl flow.Slice, snap *Snapshot, read *ActivityRead, res *PollResult) (changed bool) {
	if sl.PR == nil || sl.PR.Repo != snap.Repo || sl.PR.Number != snap.Number {
		return
	}
	read.pinHold(sl)
	p.readActivity(ctx, snap, read, readFull)
	activity := read.Activity
	if read.Truncated || activity == nil || activity.Viewer == "" {
		res.Notes = append(res.Notes, "incomplete GitHub activity; replies deferred")
		return
	}
	for _, pending := range sl.PendingReplies {
		var err error
		if pending.Head == "" {
			continue
		}
		if pending.Repo != snap.Repo || pending.Number != snap.Number {
			res.Notes = append(res.Notes, sl.ID+": submitted PR differs from the PR in the review brief; replies deferred")
			continue
		}
		checked := false
		guard := func() bool {
			checked = true
			current, ok := p.preflight(ctx, sl, res)
			return ok && slices.ContainsFunc(current.PendingReplies, func(entry flow.PendingReplies) bool { return reflect.DeepEqual(entry, pending) })
		}
		req := flow.ReviewRepliesRequest{SliceID: sl.ID, RunID: pending.RunID}
		var conversation []string
		var conversationMarkers []string
		resolved := 0
		find := func(comments []Comment, marker string) string {
			for _, comment := range comments {
				if isViewer(comment.Author, activity.Viewer) && strings.Contains(comment.Body, marker) {
					return comment.ID
				}
			}
			return ""
		}
		for index, comment := range pending.Comments {
			reply := flow.EffectiveReviewReply(pending.Replies[index], pending.Head == pending.StartHead)
			body := fmt.Sprintf("Not addressed by run %s: %s. Leaving this open for a person.", pending.RunID, reply.Reason)
			if reply.Addressed {
				body = fmt.Sprintf("Addressed in `%s` by run %s.", short(pending.Head), pending.RunID)
				if pending.Head == pending.StartHead {
					body = fmt.Sprintf("Answered by run %s (no code change):", pending.RunID)
				}
				if reply.Note != "" {
					body += "\n\n> " + reply.Note
				}
			}
			marker := fmt.Sprintf("%s %s %s -->", replyMarker, pending.RunID, comment.ID)
			if comment.Kind != "thread" {
				conversation = append(conversation, comment.URL+"\n\n"+body)
				conversationMarkers = append(conversationMarkers, marker)
				req.Replied = append(req.Replied, comment.ID)
				continue
			}
			body = signedReply(body, pending.Footer, marker)
			var thread *Thread
			for index := range activity.Threads {
				if activity.Threads[index].ID == comment.ID {
					thread = &activity.Threads[index]
					break
				}
			}
			if thread == nil {
				res.Notes = append(res.Notes, "review thread no longer available: "+comment.ID)
				req.Replied = append(req.Replied, comment.ID)
				continue
			}
			id := find(thread.Comments, marker)
			if id == "" {
				if !guard() {
					return
				}
				changed = true
				id, err = p.Reviews.ReplyToThread(ctx, snap.Repo, snap.Number, comment.ID, body)
				if err != nil {
					break
				}
			}
			if reply.Addressed && !thread.Resolved {
				if !guard() {
					return
				}
				changed = true
				err = p.Reviews.ResolveThread(ctx, snap.Repo, comment.ID)
				if err != nil {
					break
				}
				thread.Resolved = true
			}
			if reply.Addressed {
				resolved++
			}
			req.Replied = append(req.Replied, comment.ID)
			req.Posted = append(req.Posted, id)
		}
		if err != nil {
			res.repoError(snap.Repo, sl.ID, err)
			return
		}
		if len(conversation) > 0 {
			var remaining []int
			for index, marker := range conversationMarkers {
				id := find(activity.Conversation, marker)
				if id == "" {
					remaining = append(remaining, index)
				} else if !slices.Contains(req.Posted, id) {
					req.Posted = append(req.Posted, id)
				}
			}
			if len(remaining) > 0 {
				var bodies []string
				for position, index := range remaining {
					footer := ""
					if position == len(remaining)-1 {
						footer = pending.Footer
					}
					bodies = append(bodies, signedReply(conversation[index], footer, conversationMarkers[index]))
				}
				if !guard() {
					return
				}
				changed = true
				id, err := p.Reviews.CommentOnPR(ctx, snap.Repo, snap.Number, strings.Join(bodies, "\n\n"))
				if err != nil {
					res.repoError(snap.Repo, sl.ID, err)
					return
				}
				req.Posted = append(req.Posted, id)
			}
		}
		if !checked && !guard() {
			return
		}
		var out flow.Result
		err = p.trackerPost(ctx, "/v1/github/review-replies", fmt.Sprintf("github:%s:replies:%s", sl.ID, pending.RunID), req, &out, res)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			return
		}
		if !out.Duplicate {
			res.Recorded = append(res.Recorded, Action{Event: "review-replies", Request: api.GitHubRequest{SliceID: sl.ID}, ReplyText: fmt.Sprintf("%s replied to %d comments for run %s (%d resolved)", sl.ID, len(req.Replied), pending.RunID, resolved)})
		}
	}
	return changed
}

func signedReply(body, footer, marker string) string {
	if footer != "" {
		body += "\n\n" + footer
	}
	return escapeMarkers(body) + "\n\n" + marker
}

func isViewer(author Author, viewer string) bool {
	login := strings.ToLower(author.Login)
	viewer = strings.ToLower(viewer)
	if login == "" || viewer == "" {
		return false
	}
	if author.Bot || strings.HasSuffix(login, "[bot]") {
		return strings.TrimSuffix(login, "[bot]") == strings.TrimSuffix(viewer, "[bot]")
	}
	return login == viewer
}

func IsSelfComment(comment Comment, sl flow.Slice) bool {
	login := flow.NormalizeBotLogin(comment.Author.Login)
	for _, approver := range sl.Approvers {
		if login == flow.NormalizeBotLogin(approver) {
			return false
		}
	}
	for _, win := range sl.RunWindows {
		if win.Login != "" && login == flow.NormalizeBotLogin(win.Login) &&
			!comment.CreatedAt.Before(win.Start.Truncate(time.Second)) &&
			(win.End.IsZero() || !comment.CreatedAt.After(win.End)) {
			return true
		}
	}
	return false
}

func Counted(comment Comment, settings flow.ReviewSettings, sl flow.Slice, activity *Activity, canWrite func(string) (bool, error)) (bool, error) {
	if IsSelfComment(comment, sl) {
		return false, nil
	}
	author := comment.Author
	login := strings.ToLower(author.Login)
	if login == "" || login == "ghost" || slices.Contains(sl.ReviewReplies, comment.ID) || slices.Contains(sl.CriteriaSyncComments, comment.ID) || (isViewer(author, activity.Viewer) && strings.Contains(comment.Body, criteriaMarker)) || (isViewer(author, activity.Viewer) && strings.Contains(comment.Body, replyMarker)) {
		return false, nil
	}
	if author.Bot || strings.HasSuffix(login, "[bot]") {
		return includes(settings.TrustedBots, strings.TrimSuffix(login, "[bot]")), nil
	}
	if !author.Person {
		return false, nil
	}
	switch settings.Trust {
	case "all":
		return true, nil
	case "auto":
		if activity.Visibility == "PRIVATE" || activity.Visibility == "INTERNAL" {
			return true, nil
		}
	case "approvers":
		if len(sl.Approvers) > 0 {
			return includes(sl.Approvers, login), nil
		}
	case "logins":
		return includes(settings.Logins, login), nil
	}
	return canWrite(login)
}
func commandBody(body, command string) (bool, string) {
	if command == "" {
		return false, body
	}
	lines := strings.Split(body, "\n")
	for index, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.EqualFold(line, command) {
			return true, strings.TrimSpace(strings.Join(lines[index+1:], "\n"))
		}
		break
	}
	return false, body
}
func commandsToRecord(sl flow.Slice, settings flow.ReviewSettings, activity *Activity, includeResolved bool, canWrite func(string) (bool, error)) ([]flow.RecordedCommand, error) {
	tracking := sl.CommandTracking
	if tracking == nil || tracking.Since.IsZero() || activity == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, ids := range [][]string{tracking.Seen, sl.ReviewHandled} {
		for _, id := range ids {
			seen[id] = true
		}
	}
	var commands []flow.RecordedCommand
	add := func(comment Comment, kind, entryID, path string, line int) error {
		matched, text := commandBody(comment.Body, settings.Command)
		if !matched || seen[comment.ID] || !comment.CreatedAt.After(tracking.Since) || !comment.CreatedAt.After(sl.PR.FirstSeenAt) {
			return nil
		}
		ok, err := Counted(comment, settings, sl, activity, canWrite)
		if !ok || err != nil {
			return err
		}
		seen[comment.ID] = true
		commands = append(commands, flow.RecordedCommand{
			HistoryCommand: flow.HistoryCommand{CommandID: comment.ID, Kind: kind, EntryID: entryID, Author: comment.Author.Login, URL: comment.URL, CreatedAt: comment.CreatedAt, Text: flow.CapReviewText(text)},
			Repo:           tracking.Repo, Number: tracking.Number, Bare: text == "", Path: path, Line: line,
		})
		return nil
	}
	for _, thread := range activity.Threads {
		if thread.Resolved && !includeResolved {
			continue
		}
		for _, comment := range thread.Comments {
			if err := add(comment, "thread", thread.ID, thread.Path, thread.Line); err != nil {
				return nil, err
			}
		}
	}
	for _, comment := range activity.Conversation {
		if err := add(comment, "conversation", comment.ID, "", 0); err != nil {
			return nil, err
		}
	}
	for _, review := range activity.ReviewBodies {
		if err := add(review.Comment, "review", review.ID, "", 0); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(commands, flow.CompareReviewCommands)
	return commands, nil
}

type SkippedCommand struct {
	SliceID, Kind, ID, URL, Author string
	CreatedAt                      time.Time
	Cutoff                         string
	CutoffAt                       time.Time
}

type reviewEntry struct {
	comment flow.ReviewComment
	gap     bool
	latest  time.Time
	top     bool
	covered bool
}

func startedByRequiredAI(thread Thread, logins []string) bool {
	if len(thread.Comments) == 0 || len(logins) == 0 {
		return false
	}
	first := thread.Comments[0].CreatedAt
	for _, comment := range thread.Comments {
		if comment.CreatedAt.Before(first) {
			first = comment.CreatedAt
		}
	}
	for _, comment := range thread.Comments {
		if comment.CreatedAt.Equal(first) && slices.Contains(logins, flow.NormalizeBotLogin(comment.Author.Login)) {
			return true
		}
	}
	return false
}

func rankReviewEntries(entries []reviewEntry) {
	slices.SortStableFunc(entries, func(left, right reviewEntry) int {
		if left.covered != right.covered {
			if left.covered {
				return -1
			}
			return 1
		}
		if left.top != right.top {
			if left.top {
				return -1
			}
			return 1
		}
		if order := right.latest.Compare(left.latest); order != 0 {
			return order
		}
		return strings.Compare(left.comment.ID, right.comment.ID)
	})
}

func reviewBrief(entries []reviewEntry, includeGap bool, last *flow.ReviewComment) ([]flow.ReviewComment, []flow.ReviewComment, int) {
	var comments, overflow []flow.ReviewComment
	var unstored int
	limit := flow.ReviewPageLimit
	seen := map[string]bool{}
	if last != nil {
		limit--
		seen[last.ID] = true
	}
	for _, entry := range entries {
		if (entry.gap && !includeGap) || seen[entry.comment.ID] {
			continue
		}
		seen[entry.comment.ID] = true
		switch {
		case len(comments) < limit:
			comments = append(comments, entry.comment)
		case len(overflow) < flow.ReviewOverflowLimit:
			comment := entry.comment
			comment.Text = flow.CapOverflowText(comment.Text)
			overflow = append(overflow, comment)
		default:
			unstored++
		}
	}
	if last != nil {
		comments = append(comments, *last)
	}
	return comments, overflow, unstored
}

func reviewNotes(omitted int, notes []string) []string {
	if omitted == 0 {
		return notes
	}
	return append([]string{fmt.Sprintf("%d additional review comments omitted", omitted)}, notes...)
}

func reviewTriggerFloor(sl flow.Slice) (time.Time, time.Time, string) {
	anchor := sl.PR.HeadSeenAt
	if sl.ReworkAt.After(anchor) {
		anchor = sl.ReworkAt
	}
	if sl.PR.ApprovedAt.After(anchor) {
		anchor = sl.PR.ApprovedAt
	}
	if !sl.PR.TriageSince.IsZero() {
		anchor = sl.PR.TriageSince
	}
	if sl.PR.FeedbackAnyTime {
		// Trusted feedback counts whenever it was posted: thread state and command IDs decide, not time.
		return anchor, time.Time{}, ""
	}
	floor, cutoff := anchor, "head recording"
	if !sl.PR.CommandsFrom.IsZero() {
		submitFloor := sl.PR.CommandsFrom
		if sl.ReworkAt.After(submitFloor) {
			submitFloor = sl.ReworkAt
		}
		if submitFloor.Before(anchor) {
			floor, cutoff = submitFloor, "submit"
		}
	}
	return anchor, floor, cutoff
}

// commandFresh reports whether a fix command has not been acted on yet. Logs written before trusted
// feedback counted at any time compare against the last rework; newer logs remember the command IDs a
// rework carried, so a command counts once whenever it was posted.
func commandFresh(sl flow.Slice, id string, at time.Time) bool {
	if sl.PR != nil && sl.PR.FeedbackAnyTime {
		return !slices.Contains(sl.CarriedCommands, id)
	}
	return at.After(sl.ReworkAt)
}

func ReviewTrigger(sl flow.Slice, settings flow.ReviewSettings, activity *Activity, snap *Snapshot, now time.Time, canWrite func(string) (bool, error)) (*Action, []string, []SkippedCommand, error) {
	return reviewTrigger(sl, settings, activity, snap, now, canWrite, "")
}

func reviewTrigger(sl flow.Slice, settings flow.ReviewSettings, activity *Activity, snap *Snapshot, now time.Time, canWrite func(string) (bool, error), owner string) (*Action, []string, []SkippedCommand, error) {
	if activity == nil || activity.Truncated || snap.ReviewsIncomplete {
		return nil, []string{"incomplete GitHub review activity; no review trigger recorded"}, nil, nil
	}
	anchor, floor, cutoff := reviewTriggerFloor(sl)
	var skipped []SkippedCommand
	var newest, command Comment
	var count int
	owned, recorded := map[string]bool{}, map[string]bool{}
	var latest flow.RecordedCommand
	for _, cmd := range sl.ReviewCommands {
		if !sl.MatchesPR(cmd.Repo, cmd.Number) {
			continue
		}
		recorded[cmd.CommandID] = true
		if cmd.CarriedBy != "" {
			owned[cmd.CommandID] = true
			if cmd.Kind != "thread" {
				owned[cmd.EntryID] = true
			}
		} else if !slices.Contains(sl.ReviewHandled, cmd.CommandID) && !reviewAlreadyActedOn(sl, cmd.CommandID) && (latest.CommandID == "" || flow.CompareReviewCommands(cmd, latest) > 0) {
			latest = cmd
		}
	}
	var openThread func(Thread) bool
	if sl.PR != nil && sl.PR.FeedbackAnyTime {
		open := map[string]bool{}
		for _, thread := range activity.Threads {
			opener, err := unansweredOpener(thread, settings, sl, owner, snap, activity, canWrite)
			if err != nil {
				return nil, nil, nil, err
			}
			open[thread.ID] = opener != nil
		}
		openThread = func(thread Thread) bool { return open[thread.ID] }
	}
	consider := func(comment Comment, kind string, matched, quiet, early bool) bool {
		if matched && !owned[comment.ID] && (sl.CommandTracking == nil || !slices.Contains(sl.CommandTracking.Seen, comment.ID)) && commandFresh(sl, comment.ID, comment.CreatedAt) && !slices.Contains(sl.ReviewHandled, comment.ID) && !reviewAlreadyActedOn(sl, comment.ID) {
			if !comment.CreatedAt.After(floor) {
				if !recorded[comment.ID] {
					skipped = append(skipped, SkippedCommand{SliceID: sl.ID, Kind: kind, ID: comment.ID, URL: comment.URL, Author: comment.Author.Login, CreatedAt: comment.CreatedAt, Cutoff: cutoff, CutoffAt: floor})
				}
			} else if comment.CreatedAt.After(command.CreatedAt) {
				command = comment
			}
		}
		if quiet && (early || comment.CreatedAt.After(anchor)) {
			count++
			if comment.CreatedAt.After(newest.CreatedAt) {
				newest = comment
			}
		}
		return matched && comment.ID == command.ID
	}
	entries, bareCommand, err := collectReviewEntries(sl, settings, activity, canWrite, reviewEntryScope{
		owned: owned, head: snap.HeadSHA, floor: floor, consider: consider, openThread: openThread,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	commandAt, err := latestTopLevelFixCommand(settings, sl, snap, activity, canWrite)
	if err != nil {
		return nil, nil, nil, err
	}
	if !commandAt.IsZero() {
		covered := map[string]bool{}
		for _, thread := range activity.Threads {
			opener, err := unansweredOpener(thread, settings, sl, owner, snap, activity, canWrite)
			if err != nil {
				return nil, nil, nil, err
			}
			covered[thread.ID] = opener != nil && threadCovered(thread, commandAt)
		}
		for i := range entries {
			entries[i].covered = entries[i].comment.Kind == "thread" && covered[entries[i].comment.ID]
		}
	}
	rankReviewEntries(entries)
	var notes []string
	request := api.GitHubRequest{SliceID: sl.ID, HeadSHA: snap.HeadSHA, RunnerNotes: collectRunnerNotes(sl, activity)}
	setPages := func(includeGap bool, last *flow.ReviewComment) {
		request.Comments, request.Overflow, request.OverflowOmitted = reviewBrief(entries, includeGap, last)
	}
	omissionNotes := func() []string { return reviewNotes(len(request.Overflow)+request.OverflowOmitted, notes) }
	setPages(false, nil)
	for _, verdict := range latestVerdicts(snap.Reviews, sl.Approvers) {
		if verdict.State != ReviewChangesRequested || verdict.CommitSHA != snap.HeadSHA {
			continue
		}
		if !settings.ChangesRequested {
			notes = append(notes, "Request changes rework disabled; waiting for a person")
			continue
		}
		requestID := fmt.Sprintf("github:%s:%s#%d:review:%s", sl.ID, snap.Repo, snap.Number, verdict.ID)
		if reviewAlreadyActedOn(sl, verdict.ID) {
			notes = append(notes, "change request from "+verdict.Author+" was already acted on; waiting for another review")
			continue
		}
		for _, review := range activity.ReviewBodies {
			if review.ID != verdict.ID {
				continue
			}
			ok, err := Counted(review.Comment, settings, sl, activity, canWrite)
			if err != nil {
				return nil, nil, nil, err
			}
			if ok {
				if strings.TrimSpace(review.Body) != "" && !owned[review.ID] && !slices.Contains(sl.ReviewHandled, review.ID) {
					entry := flow.ReviewComment{Kind: "review", ID: review.ID, Author: review.Author.Login, URL: review.URL, CreatedAt: review.CreatedAt, Text: flow.CapReviewText(review.Body)}
					setPages(false, &entry)
				}
				request.By = verdict.Author
				skipped = slices.DeleteFunc(skipped, func(command SkippedCommand) bool { return command.ID == verdict.ID })
				return &Action{Event: "changes-requested", RequestID: requestID, Request: request}, omissionNotes(), skipped, nil
			}
		}
		notes = append(notes, "change request from "+verdict.Author+" did not pass review trust")
	}
	if command.ID != "" {
		setPages(true, nil)
		if len(request.Comments) == 0 && bareCommand.ID == command.ID {
			request.Comments = []flow.ReviewComment{bareCommand}
		}
		request.Trigger = "command"
		request.CommandID = command.ID
		request.By = command.Author.Login
		return &Action{Event: "review-rework", RequestID: fmt.Sprintf("github:%s:pr:command:%s:v%d", sl.ID, command.ID, sl.Version), Request: request, CommandText: settings.Command}, omissionNotes(), skipped, nil
	}
	if latest.CommandID != "" && settings.Command != "" {
		setPages(true, nil)
		if len(request.Comments) == 0 {
			request.Comments = []flow.ReviewComment{latest.Entry()}
		}
		request.Trigger, request.By, request.CommandID = "command", latest.Author, latest.CommandID
		return &Action{Event: "review-rework", RequestID: fmt.Sprintf("github:%s:pr:command:%s:v%d", sl.ID, latest.CommandID, sl.Version), Request: request, CommandText: settings.Command}, omissionNotes(), skipped, nil
	}
	if settings.QuietSeconds > 0 && count > 0 {
		deadline := newest.CreatedAt.Add(time.Duration(settings.QuietSeconds) * time.Second)
		if !now.Before(deadline) {
			request.Trigger = "comments"
			return &Action{Event: "review-rework", RequestID: fmt.Sprintf("github:%s:pr:comments:%s:v%d", sl.ID, newest.ID, sl.Version), Request: request}, omissionNotes(), skipped, nil
		}
		notes = append(notes, fmt.Sprintf("%d new comments; rework at %s unless more arrive", count, deadline.Format("15:04")))
	}
	return nil, omissionNotes(), skipped, nil
}

func collectRunnerNotes(sl flow.Slice, activity *Activity) []flow.ReviewComment {
	var notes []flow.ReviewComment
	seen := map[string]bool{}
	add := func(comment Comment, kind, path string, line int, outdated bool) {
		if comment.ID == "" || strings.TrimSpace(comment.Body) == "" || !IsSelfComment(comment, sl) || seen[comment.ID] {
			return
		}
		if slices.Contains(sl.ReviewReplies, comment.ID) || slices.Contains(sl.CriteriaSyncComments, comment.ID) ||
			(isViewer(comment.Author, activity.Viewer) && (strings.Contains(comment.Body, replyMarker) || strings.Contains(comment.Body, criteriaMarker))) {
			return
		}
		seen[comment.ID] = true
		notes = append(notes, flow.ReviewComment{Kind: kind, ID: comment.ID, Author: comment.Author.Login,
			URL: comment.URL, CreatedAt: comment.CreatedAt, Path: path, Line: line, Outdated: outdated, Text: flow.CapReviewText(comment.Body)})
	}
	for _, thread := range activity.Threads {
		for _, comment := range thread.Comments {
			add(comment, "thread", thread.Path, thread.Line, thread.Outdated)
		}
	}
	for _, comment := range activity.Conversation {
		add(comment, "conversation", "", 0, false)
	}
	for _, review := range activity.ReviewBodies {
		add(review.Comment, "review", "", 0, false)
	}
	slices.SortFunc(notes, func(a, b flow.ReviewComment) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return notes[:min(len(notes), flow.ReviewPageLimit)]
}

type reviewEntryScope struct {
	owned         map[string]bool
	head          string
	floor, cutoff time.Time
	consider      func(comment Comment, kind string, matched, quiet, early bool) bool
	// openThread reports an unresolved, unanswered thread, which counts whenever it was started.
	openThread func(Thread) bool
}

func collectReviewEntries(sl flow.Slice, settings flow.ReviewSettings, activity *Activity, canWrite func(string) (bool, error), scope reviewEntryScope) ([]reviewEntry, flow.ReviewComment, error) {
	var entries []reviewEntry
	var bareCommand flow.ReviewComment
	live := !scope.cutoff.IsZero()
	excluded := func(comment Comment) bool {
		return scope.owned[comment.ID] || (live && comment.CreatedAt.After(scope.cutoff))
	}
	for _, thread := range activity.Threads {
		if thread.Resolved {
			continue
		}
		var entry flow.ReviewComment
		var texts []string
		var latestActivity time.Time
		comments := slices.Clone(thread.Comments)
		slices.SortFunc(comments, func(a, b Comment) int {
			if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
		for _, comment := range comments {
			if excluded(comment) {
				continue
			}
			ok, err := Counted(comment, settings, sl, activity, canWrite)
			if err != nil {
				return nil, bareCommand, err
			}
			if !ok {
				continue
			}
			if scope.consider != nil {
				matched, _ := commandBody(comment.Body, settings.Command)
				scope.consider(comment, "thread", matched, true, scope.openThread != nil && scope.openThread(thread))
			}
			if entry.ID == "" {
				entry = flow.ReviewComment{Kind: "thread", ID: thread.ID, Author: comment.Author.Login, Path: thread.Path, Line: thread.Line, Outdated: thread.Outdated, URL: comment.URL, CreatedAt: comment.CreatedAt}
			}
			if len(texts) == 0 || comment.CreatedAt.After(latestActivity) {
				latestActivity = comment.CreatedAt
			}
			texts = append(texts, comment.Author.Login+": "+comment.Body)
		}
		if entry.ID != "" {
			entry.Text = flow.CapReviewText(strings.Join(texts, "\n"))
			entries = append(entries, reviewEntry{comment: entry, latest: latestActivity, top: !thread.Outdated || startedByRequiredAI(thread, settings.RequiredAIReviewers)})
		}
	}
	addComment := func(comment Comment, kind string, top bool) error {
		if excluded(comment) {
			return nil
		}
		ok, err := Counted(comment, settings, sl, activity, canWrite)
		if err != nil {
			return err
		}
		if !ok || slices.Contains(sl.ReviewHandled, comment.ID) {
			return nil
		}
		matched, text := commandBody(comment.Body, settings.Command)
		gap := !comment.CreatedAt.After(sl.PR.FirstSeenAt)
		hasText := strings.TrimSpace(text) != ""
		selectedCommand := scope.consider != nil && scope.consider(comment, kind, matched, !gap && hasText, false)
		if gap && (live || !matched || !comment.CreatedAt.After(scope.floor)) {
			return nil
		}
		entry := flow.ReviewComment{Kind: kind, ID: comment.ID, Author: comment.Author.Login, URL: comment.URL, CreatedAt: comment.CreatedAt, Text: flow.CapReviewText(text)}
		if hasText {
			entries = append(entries, reviewEntry{comment: entry, gap: gap, latest: comment.CreatedAt, top: top})
		} else if selectedCommand {
			bareCommand = entry
		}
		return nil
	}
	for _, comment := range activity.Conversation {
		if err := addComment(comment, "conversation", true); err != nil {
			return nil, bareCommand, err
		}
	}
	for _, review := range activity.ReviewBodies {
		if matched, _ := commandBody(review.Body, settings.Command); sl.Status == flow.SliceApproved && review.State == ReviewApproved && !matched {
			continue
		}
		if err := addComment(review.Comment, "review", review.CommitSHA == scope.head); err != nil {
			return nil, bareCommand, err
		}
	}
	return entries, bareCommand, nil
}

func reviewAlreadyActedOn(sl flow.Slice, reviewID string) bool {
	return slices.ContainsFunc(sl.ReviewRequestIDs, func(id string) bool {
		separator := strings.LastIndexByte(id, '/')
		if separator <= 0 {
			return false
		}
		if _, err := strconv.Atoi(id[separator+1:]); err != nil {
			return false
		}
		requestID := id[:separator]
		return strings.HasPrefix(requestID, "github:"+sl.ID+":") && strings.HasSuffix(requestID, ":review:"+reviewID)
	})
}
