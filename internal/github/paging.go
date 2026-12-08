package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/githubapp"
)

const DefaultReviewPageBudget = 50

type Gap struct {
	Part        string
	Read, Total int
	Reason      string
}

func (gap Gap) String() string {
	total := "?"
	if gap.Total >= 0 {
		total = fmt.Sprint(gap.Total)
	}
	return fmt.Sprintf("%s %d/%s (%s)", gap.Part, gap.Read, total, gap.Reason)
}

type ActivityPager interface {
	ActivityPage(context.Context, string, int) (*Activity, error)
	ActivityRest(context.Context, string, int, string, *Activity) (*Activity, error)
}

type ReviewList struct {
	Reviews               []Review
	ReviewDecision        string
	ReviewDecisionUnknown bool
}

type ReviewLister interface {
	Reviews(context.Context, string, int, string) (ReviewList, []Gap, error)
}

// A value decoder distinguishes omitted GraphQL evidence from an explicit null.
type reviewDecision struct {
	Value   string
	Present bool
}

func (d *reviewDecision) UnmarshalJSON(data []byte) error {
	d.Value = ""
	if string(data) != "null" {
		if err := json.Unmarshal(data, &d.Value); err != nil {
			return err
		}
	}
	d.Present = true
	return nil
}

const cursorFields = `totalCount pageInfo{hasNextPage hasPreviousPage startCursor endCursor}`
const commentConnection = cursorFields + ` nodes{` + commentFields + `}`
const reviewFields = `id url body submittedAt state commit{oid} author{login __typename}`
const activityPagedQuery = `query($owner:String!,$name:String!,$number:Int!,$threads:String,$comments:String,$reviews:String,$withThreads:Boolean!,$withComments:Boolean!,$withReviews:Boolean!){repository(owner:$owner,name:$name){pullRequest(number:$number){reviewDecision headRefOid reviewThreads(first:100,after:$threads) @include(if:$withThreads){` + cursorFields + ` nodes{id path line originalLine isResolved isOutdated comments(first:100){` + commentConnection + `}}} comments(last:100,before:$comments) @include(if:$withComments){` + commentConnection + `} reviews(last:100,before:$reviews) @include(if:$withReviews){` + cursorFields + ` nodes{` + reviewFields + `}}}}}`
const threadCommentsQuery = `query($owner:String!,$name:String!,$number:Int!,$id:ID!,$after:String){node(id:$id){... on PullRequestReviewThread{comments(first:100,after:$after){` + commentConnection + `}}} repository(owner:$owner,name:$name){pullRequest(number:$number){reviewDecision headRefOid}}}`
const reviewsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){repository(owner:$owner,name:$name){pullRequest(number:$number){reviewDecision headRefOid reviews(first:100,after:$after){` + cursorFields + ` nodes{id state submittedAt commit{oid} author{login __typename}}}}}}`

type wireThread struct {
	ID, Path               string
	Line, OriginalLine     int
	IsResolved, IsOutdated bool
	Comments               *connection[Comment]
}

func (wire wireThread) thread(comments []Comment) Thread {
	line := wire.Line
	if line == 0 {
		line = wire.OriginalLine
	}
	return Thread{wire.ID, wire.Path, line, wire.IsResolved, wire.IsOutdated, comments}
}

type wireReview struct {
	ID, URL, Body string
	Author        Author
	SubmittedAt   time.Time
	State         ReviewState
	Commit        struct{ Oid string }
}

func (wire wireReview) body() ReviewBody {
	return ReviewBody{Comment: Comment{wire.ID, wire.URL, wire.Body, wire.Author, wire.SubmittedAt}, State: wire.State, CommitSHA: wire.Commit.Oid}
}

func (body ReviewBody) verdict() Review {
	return Review{AuthorPerson: body.Author.Person, AuthorBot: body.Author.Bot, ID: body.ID, Author: body.Author.Login, State: body.State, CommitSHA: body.CommitSHA, SubmittedAt: body.CreatedAt}
}

type activityPage struct {
	Data struct {
		Viewer     struct{ Login string }
		Node       *struct{ Comments *connection[Comment] }
		Repository struct {
			Visibility  string
			PullRequest *struct {
				ReviewDecision reviewDecision
				HeadRefOid     string
				Author         Author
				ReviewThreads  *connection[wireThread]
				Comments       *connection[Comment]
				Reviews        *connection[wireReview]
			}
		}
	}
	Errors []json.RawMessage
}

func parseActivityPage(data []byte) (activityPage, error) {
	var wire activityPage
	if err := json.Unmarshal(data, &wire); err != nil {
		return wire, err
	}
	if len(wire.Errors) > 0 || wire.Data.Repository.PullRequest == nil {
		return wire, fmt.Errorf("incomplete GitHub review activity")
	}
	return wire, nil
}

func threadPart(id string) string { return "thread " + id + " comments" }

func pageNodes[T any](conn *connection[T]) []T {
	if conn == nil {
		return nil
	}
	return conn.Nodes
}

func appendInitialGap[T any](gaps []Gap, part string, conn *connection[T]) []Gap {
	if conn == nil {
		return append(gaps, Gap{part, 0, -1, "not reached"})
	}
	if !conn.truncated() {
		return gaps
	}
	reason := "not reached"
	switch {
	case !conn.PageInfo.HasNextPage && !conn.PageInfo.HasPreviousPage:
		reason = "count mismatch"
	case len(conn.Nodes) == 0:
		reason = "empty page reports more"
	}
	return append(gaps, Gap{part, len(conn.Nodes), conn.TotalCount, reason})
}

func (g GH) pageBudget() int {
	if g.ReviewPageBudget > 0 {
		return g.ReviewPageBudget
	}
	return DefaultReviewPageBudget
}

func (g GH) reviewQuery(ctx context.Context, repo string, number int, query string, extra ...string) ([]byte, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, fmt.Errorf("invalid repository")
	}
	args := []string{"api", "graphql"}
	if g.reviewHost != "" {
		args = append(args, "--hostname", g.reviewHost)
	}
	args = append(args, "-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name, "-F", fmt.Sprintf("number=%d", number))
	return g.call(ctx, repo, append(args, extra...)...)
}

func (g GH) reviewPage(ctx context.Context, repo string, number int, query string, extra ...string) (activityPage, error) {
	data, err := g.reviewQuery(ctx, repo, number, query, extra...)
	if err != nil {
		return activityPage{}, err
	}
	return parseActivityPage(data)
}

func (g GH) reviewError(err error) string {
	text := githubapp.Redact(err.Error())
	if g.Redact != nil {
		text = g.Redact(text)
	}
	return "error: " + text
}

type pageSeries[T any] struct {
	nodes   []T
	seen    map[string]bool
	cursors map[string]bool
	cursor  string
	total   int
	started bool
	done    bool
	reason  string
}

func (series *pageSeries[T]) pending() bool { return !series.done && series.reason == "" }

func (series *pageSeries[T]) add(conn *connection[T], backwards bool, id func(T) string) {
	if conn == nil {
		series.reason = "error: missing connection"
		return
	}
	if !series.started {
		series.seen = map[string]bool{}
		series.cursors = map[string]bool{}
	}
	series.started, series.total = true, conn.TotalCount
	var nodes []T
	for _, node := range conn.Nodes {
		key := id(node)
		if key != "" && series.seen[key] {
			continue
		}
		series.seen[key] = true
		nodes = append(nodes, node)
	}
	more, cursor := conn.PageInfo.HasNextPage, conn.PageInfo.EndCursor
	if backwards {
		series.nodes = append(nodes, series.nodes...)
		more, cursor = conn.PageInfo.HasPreviousPage, conn.PageInfo.StartCursor
	} else {
		series.nodes = append(series.nodes, nodes...)
	}
	switch {
	case !more && len(series.nodes) < series.total:
		series.reason = "count mismatch"
	case !more:
		series.done = true
	case len(conn.Nodes) == 0:
		series.reason = "empty page reports more"
	case cursor == "":
		series.reason = "missing cursor"
	case series.cursors[cursor]:
		series.reason = "repeated cursor"
	default:
		series.cursor, series.cursors[cursor] = cursor, true
	}
}

func (series *pageSeries[T]) gaps(gaps []Gap, part, otherwise string) []Gap {
	if series.done {
		return gaps
	}
	total := -1
	if series.started {
		total = series.total
	}
	reason := series.reason
	if reason == "" {
		reason = otherwise
	}
	return append(gaps, Gap{part, len(series.nodes), total, reason})
}

func cursorArg(args []string, name, cursor string) []string {
	if cursor != "" {
		return append(args, "-f", name+"="+cursor)
	}
	return args
}

func activityGaps(activity *Activity, reason string) []Gap {
	if activity == nil {
		return []Gap{{"reviewThreads", 0, -1, reason}, {"thread comments", 0, -1, reason}, {"comments", 0, -1, reason}, {"reviews", 0, -1, reason}}
	}
	known := map[string]int{}
	for _, gap := range activity.Gaps {
		known[gap.Part] = gap.Total
	}
	var gaps []Gap
	add := func(part string, count int) {
		total, ok := known[part]
		if !ok {
			total = count
		}
		gaps = append(gaps, Gap{part, count, total, reason})
	}
	add("reviewThreads", len(activity.Threads))
	for _, thread := range activity.Threads {
		add(threadPart(thread.ID), len(thread.Comments))
	}
	if len(activity.Threads) == 0 {
		add("thread comments", 0)
	}
	add("comments", len(activity.Conversation))
	add("reviews", len(activity.ReviewBodies))
	return gaps
}

func (g GH) Activity(ctx context.Context, repo string, number int) (*Activity, error) {
	first, err := g.ActivityPage(ctx, repo, number)
	if err != nil || !first.Truncated {
		return first, err
	}
	return g.ActivityRest(ctx, repo, number, first.HeadSHA, first)
}

func (g GH) ActivityRest(ctx context.Context, repo string, number int, head string, first *Activity) (*Activity, error) {
	result := *first
	result.Gaps = slices.Clone(first.Gaps)
	if first.ReviewDecisionUnknown {
		result.Truncated = true
		result.Gaps = activityGaps(first, "review decision omitted")
		return &result, nil
	}
	if first.HeadSHA != head {
		result.Gaps = activityGaps(first, fmt.Sprintf("head %s differs from snapshot %s", short(first.HeadSHA), short(head)))
		result.Truncated = true
		return &result, nil
	}
	if !first.Truncated {
		return &result, nil
	}
	for _, gap := range first.Gaps {
		if gap.Reason != "not reached" {
			return &result, nil
		}
	}
	remaining := g.pageBudget() - 1
	var threads pageSeries[wireThread]
	var comments pageSeries[Comment]
	var reviews pageSeries[wireReview]
	threadPages := map[string]*pageSeries[Comment]{}
	commentID := func(node Comment) string { return node.ID }
	reviewID := func(node wireReview) string { return node.ID }
	threadID := func(node wireThread) string { return node.ID }
	stop := ""
	var readErr error
	for remaining > 0 && (threads.pending() || comments.pending() || reviews.pending()) {
		args := []string{"-F", fmt.Sprintf("withThreads=%t", threads.pending()), "-F", fmt.Sprintf("withComments=%t", comments.pending()), "-F", fmt.Sprintf("withReviews=%t", reviews.pending())}
		if threads.pending() {
			args = cursorArg(args, "threads", threads.cursor)
		}
		if comments.pending() {
			args = cursorArg(args, "comments", comments.cursor)
		}
		if reviews.pending() {
			args = cursorArg(args, "reviews", reviews.cursor)
		}
		remaining--
		wire, err := g.reviewPage(ctx, repo, number, activityPagedQuery, args...)
		if err != nil {
			readErr = err
			for _, reason := range []*string{&threads.reason, &comments.reason, &reviews.reason} {
				if *reason == "" {
					*reason = g.reviewError(err)
				}
			}
			break
		}
		pr := wire.Data.Repository.PullRequest
		if pr.HeadRefOid != head {
			stop = "head changed to " + short(pr.HeadRefOid)
			break
		}
		if !pr.ReviewDecision.Present || pr.ReviewDecision.Value != first.ReviewDecision {
			result.ReviewDecisionUnknown = true
			stop = "review decision omitted or changed"
			break
		}
		if threads.pending() {
			previous := len(threads.nodes)
			threads.add(pr.ReviewThreads, false, threadID)
			for _, thread := range threads.nodes[previous:] {
				series := &pageSeries[Comment]{}
				series.add(thread.Comments, false, commentID)
				threadPages[thread.ID] = series
			}
		}
		if comments.pending() {
			comments.add(pr.Comments, true, commentID)
		}
		if reviews.pending() {
			reviews.add(pr.Reviews, true, reviewID)
		}
	}
	var reachedThread string
	for _, thread := range threads.nodes {
		series := threadPages[thread.ID]
		for remaining > 0 && stop == "" && readErr == nil && series.pending() {
			reachedThread = thread.ID
			remaining--
			wire, err := g.reviewPage(ctx, repo, number, threadCommentsQuery, "-f", "id="+thread.ID, "-f", "after="+series.cursor)
			if err != nil {
				series.reason, readErr = g.reviewError(err), err
				break
			}
			if actual := wire.Data.Repository.PullRequest.HeadRefOid; actual != head {
				stop = "head changed to " + short(actual)
				break
			}
			decision := wire.Data.Repository.PullRequest.ReviewDecision
			if !decision.Present || decision.Value != first.ReviewDecision {
				result.ReviewDecisionUnknown = true
				stop = "review decision omitted or changed"
				break
			}
			if wire.Data.Node == nil {
				series.reason = "error: missing thread"
				break
			}
			series.add(wire.Data.Node.Comments, false, commentID)
		}
	}
	if !threads.started && !comments.started && !reviews.started {
		for index, gap := range result.Gaps {
			switch {
			case readErr != nil && !strings.HasPrefix(gap.Part, "thread "):
				result.Gaps[index].Reason = g.reviewError(readErr)
			case remaining == 0 && !strings.HasPrefix(gap.Part, "thread "):
				result.Gaps[index].Reason = "budget exhausted"
			}
		}
		if readErr != nil {
			for _, gap := range activityGaps(first, g.reviewError(readErr)) {
				if !strings.HasPrefix(gap.Part, "thread ") && !slices.ContainsFunc(result.Gaps, func(old Gap) bool { return old.Part == gap.Part }) {
					result.Gaps = append(result.Gaps, gap)
				}
			}
		}
	} else {
		result.Threads, result.Conversation, result.ReviewBodies, result.Gaps = nil, comments.nodes, nil, nil
		unfinished := "not reached"
		if remaining == 0 && readErr == nil && stop == "" {
			unfinished = "budget exhausted"
		}
		result.Gaps = threads.gaps(result.Gaps, "reviewThreads", unfinished)
		for _, thread := range threads.nodes {
			series := threadPages[thread.ID]
			result.Threads = append(result.Threads, thread.thread(series.nodes))
			reason := "not reached"
			if thread.ID == reachedThread {
				reason = unfinished
			}
			result.Gaps = series.gaps(result.Gaps, threadPart(thread.ID), reason)
		}
		result.Gaps = comments.gaps(result.Gaps, "comments", unfinished)
		result.Gaps = reviews.gaps(result.Gaps, "reviews", unfinished)
		for _, review := range reviews.nodes {
			result.ReviewBodies = append(result.ReviewBodies, review.body())
		}
	}
	if stop != "" {
		result.Gaps = activityGaps(&result, stop)
	}
	result.Truncated = len(result.Gaps) > 0
	return &result, readErr
}

func (g GH) Reviews(ctx context.Context, repo string, number int, head string) (ReviewList, []Gap, error) {
	result := ReviewList{ReviewDecisionUnknown: true}
	const part = "snapshot.reviews"
	var series pageSeries[wireReview]
	var readErr error
	for calls := 0; calls < g.pageBudget() && series.pending(); calls++ {
		wire, err := g.reviewPage(ctx, repo, number, reviewsQuery, cursorArg(nil, "after", series.cursor)...)
		if err != nil {
			series.reason, readErr = g.reviewError(err), err
			break
		}
		pr := wire.Data.Repository.PullRequest
		if pr.HeadRefOid != head {
			series.reason = "head changed to " + short(pr.HeadRefOid)
			if calls == 0 {
				series.reason = fmt.Sprintf("head %s differs from snapshot %s", short(pr.HeadRefOid), short(head))
				if pr.Reviews != nil {
					series.started, series.total = true, pr.Reviews.TotalCount
				}
			}
			break
		}
		if !pr.ReviewDecision.Present || (calls > 0 && pr.ReviewDecision.Value != result.ReviewDecision) {
			result.ReviewDecisionUnknown = true
			series.reason = "review decision omitted or changed"
			break
		}
		result.ReviewDecision, result.ReviewDecisionUnknown = pr.ReviewDecision.Value, false
		series.add(pr.Reviews, false, func(node wireReview) string { return node.ID })
	}
	var reviews []Review
	for _, node := range series.nodes {
		reviews = append(reviews, node.body().verdict())
	}
	result.Reviews = reviews
	return result, series.gaps(nil, part, "budget exhausted"), readErr
}
