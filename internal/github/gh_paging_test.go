package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type pageObject = map[string]any

type reviewPages struct {
	t                          *testing.T
	threads, nested, comments  int
	reviews                    int
	head, snapshotHead, state  string
	mergeable, mergeState      string
	calls                      [][]string
	activityCalls, reviewCalls int
	requiredCalls              int
	beforePage                 func(string)
	editPage                   func(string, pageObject) error
	threadComment              func(int, int) pageObject
	conversationComment        func(int) pageObject
	review                     func(int) pageObject
	snapshotReviews            *int
	viewError                  error
	reactions                  map[string]int
}

func newReviewPages(t *testing.T) *reviewPages {
	return &reviewPages{t: t, threads: 183, nested: 250, comments: 250, reviews: 308, head: "head-a", state: "OPEN", mergeable: "MERGEABLE", mergeState: "CLEAN"}
}

func pageJSON(t *testing.T, data any) []byte {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func pageConnection(part, cursor string, total int, backwards bool, node func(int) pageObject) pageObject {
	start, end := 0, min(total, 100)
	boundary := 0
	if cursor != "" {
		prefix, number, ok := strings.Cut(cursor, ":")
		value, err := strconv.Atoi(number)
		if !ok || prefix != part || err != nil || value <= 0 || value >= total {
			panic("invalid cursor: " + cursor + " for " + part)
		}
		boundary = value
	}
	if backwards {
		end = total
		if boundary > 0 {
			end = boundary
		}
		start = max(0, end-100)
	} else {
		start, end = boundary, min(boundary+100, total)
	}
	nodes := make([]pageObject, 0, end-start)
	for index := start; index < end; index++ {
		nodes = append(nodes, node(index))
	}
	return pageObject{"totalCount": total, "nodes": nodes, "pageInfo": pageObject{
		"hasNextPage": end < total, "hasPreviousPage": start > 0,
		"startCursor": fmt.Sprintf("%s:%d", part, start), "endCursor": fmt.Sprintf("%s:%d", part, end),
	}}
}

func pagedComment(prefix string, index int) pageObject {
	return pageObject{"id": fmt.Sprintf("%s%d", prefix, index), "createdAt": time.Unix(int64(index+1), 0), "author": pageObject{"login": "pat", "__typename": "User"}}
}

func (pages *reviewPages) comment(thread, index int) pageObject {
	if pages.threadComment != nil {
		if node := pages.threadComment(thread, index); node != nil {
			return node
		}
	}
	return pagedComment(fmt.Sprintf("TC%d-", thread), index)
}

func (pages *reviewPages) verdict(index int) pageObject {
	if pages.review != nil {
		if node := pages.review(index); node != nil {
			return node
		}
	}
	return pageObject{"id": fmt.Sprintf("R%d", index), "submittedAt": time.Unix(int64(index+1), 0), "state": "COMMENTED", "author": pageObject{"login": "rev"}, "commit": pageObject{"oid": pages.head}}
}

func (pages *reviewPages) reviewsThrough(limit int) []pageObject {
	var reviews []pageObject
	for index := range min(pages.reviews, limit) {
		reviews = append(reviews, pages.verdict(index))
	}
	return reviews
}

func (pages *reviewPages) thread(index int) pageObject {
	total := 1
	if index == 0 {
		total = pages.nested
	}
	return pageObject{"id": fmt.Sprintf("T%d", index), "comments": pageConnection("after", "", total, false, func(comment int) pageObject { return pages.comment(index, comment) })}
}

func (pages *reviewPages) run(_ context.Context, args ...string) ([]byte, error) {
	if strings.Contains(strings.Join(args, " "), "isRequired") {
		pages.requiredCalls++
		head := pages.snapshotHead
		if head == "" {
			head = pages.head
		}
		return requiredNodesPage(head, `{"__typename":"StatusContext","context":"CI","state":"SUCCESS","isRequired":true}`), nil
	}
	pages.calls = append(pages.calls, slices.Clone(args))
	switch args[0] + " " + args[1] {
	case "pr list", "pr view":
		limit := pages.reviews
		if args[1] == "list" {
			limit = 100
		}
		if pages.snapshotReviews != nil {
			limit = *pages.snapshotReviews
		}
		head := pages.head
		if pages.snapshotHead != "" {
			head = pages.snapshotHead
		}
		pr := pageObject{"reviewDecision": "", "number": 7, "headRefOid": head, "state": pages.state, "mergeable": pages.mergeable, "mergeStateStatus": pages.mergeState,
			"title": "Example", "author": pageObject{"login": "pat"}, "headRefName": "metronome/I1.1", "headRepository": pageObject{"name": "app"}, "headRepositoryOwner": pageObject{"login": "acme"},
			"statusCheckRollup": []pageObject{{"__typename": "StatusContext", "state": "SUCCESS"}}, "mergedBy": pageObject{"login": "pat"}, "mergeCommit": pageObject{"oid": strings.Repeat("a", 40)}}
		if slices.Contains(strings.Split(args[len(args)-1], ","), "reviews") {
			if args[1] == "view" && pages.viewError != nil {
				return nil, pages.viewError
			}
			pr["reviews"] = pages.reviewsThrough(limit)
		}
		if args[1] == "list" {
			return pageJSON(pages.t, []pageObject{pr}), nil
		}
		return pageJSON(pages.t, pr), nil
	case "api --paginate":
		return []byte(`[{"number":7,"state":"open","head":{"ref":"metronome/I1.1","repo":{"full_name":"acme/app"}}}]`), nil
	case "api graphql":
	default:
		pages.t.Fatalf("unexpected gh call: %v", args)
	}
	fields := map[string]string{}
	for index := 2; index < len(args); index += 2 {
		key, value, ok := strings.Cut(args[index+1], "=")
		if !ok || (args[index] != "-f" && args[index] != "-F") {
			pages.t.Fatalf("unexpected GraphQL option: %v", args[index:index+2])
		}
		fields[key] = value
	}
	query := fields["query"]
	if strings.Contains(query, "addReaction(input:{subjectId:$id,content:EYES})") {
		if pages.reactions == nil {
			pages.reactions = map[string]int{}
		}
		pages.reactions[fields["id"]]++
		return pageJSON(pages.t, pageObject{"data": pageObject{"addReaction": pageObject{"reaction": pageObject{"content": "EYES"}}}}), nil
	}
	pr := pageObject{"reviewDecision": "", "headRefOid": pages.head, "author": pageObject{"login": "pat", "__typename": "User"}}
	data := pageObject{"viewer": pageObject{"login": "viewer"}, "repository": pageObject{"visibility": "PRIVATE", "pullRequest": pr}}
	var kind string
	switch {
	case strings.Contains(query, "node(id:$id)"):
		kind = "thread"
		if fields["id"] != "T0" || fields["after"] == "" || !strings.Contains(query, "comments(first:100,after:$after)") {
			pages.t.Fatal(fields)
		}
		data["node"] = pageObject{"comments": pageConnection("after", fields["after"], pages.nested, false, func(index int) pageObject { return pages.comment(0, index) })}
	case strings.Contains(query, "reviews(first:100,after:$after)"):
		kind = "snapshot"
		pr["reviews"] = pageConnection("after", fields["after"], pages.reviews, false, pages.verdict)
	case strings.Contains(query, "reviewThreads(first:100)"):
		kind = "first"
		pr["reviewThreads"] = pageConnection("threads", "", pages.threads, false, pages.thread)
		pr["comments"] = pageConnection("comments", "", pages.comments, true, pages.conversation)
		pr["reviews"] = pageConnection("reviews", "", pages.reviews, true, pages.verdict)
	case strings.Contains(query, "reviewThreads(first:100,after:$threads)") && strings.Contains(query, "comments(last:100,before:$comments)") && strings.Contains(query, "reviews(last:100,before:$reviews)"):
		kind = "root"
		if fields["withThreads"] == "true" {
			pr["reviewThreads"] = pageConnection("threads", fields["threads"], pages.threads, false, pages.thread)
		}
		if fields["withComments"] == "true" {
			pr["comments"] = pageConnection("comments", fields["comments"], pages.comments, true, pages.conversation)
		}
		if fields["withReviews"] == "true" {
			pr["reviews"] = pageConnection("reviews", fields["reviews"], pages.reviews, true, pages.verdict)
		}
	default:
		pages.t.Fatalf("unexpected query: %s", query)
	}
	if kind == "snapshot" {
		pages.reviewCalls++
	} else {
		pages.activityCalls++
	}
	if pages.beforePage != nil {
		pages.beforePage(kind)
	}
	if pages.editPage != nil {
		if err := pages.editPage(kind, pr); err != nil {
			return nil, err
		}
	}
	return pageJSON(pages.t, pageObject{"data": data}), nil
}

func (pages *reviewPages) conversation(index int) pageObject {
	if pages.conversationComment != nil {
		if node := pages.conversationComment(index); node != nil {
			return node
		}
	}
	return pagedComment("C", index)
}

func TestActivityPagingReadsEveryConnection(t *testing.T) {
	pages := newReviewPages(t)
	gh := github.GH{Run: pages.run}
	activity, err := gh.Activity(t.Context(), "acme/app", 7)
	if err != nil || activity.Truncated || len(activity.Gaps) != 0 || activity.HeadSHA != "head-a" || activity.Viewer != "viewer" || activity.Visibility != "PRIVATE" {
		t.Fatal(activity, err)
	}
	if len(activity.Threads) != 183 || len(activity.Threads[0].Comments) != 250 || len(activity.Conversation) != 250 || len(activity.ReviewBodies) != 308 {
		t.Fatal("missing or duplicate nodes")
	}
	for index, thread := range activity.Threads {
		if thread.ID != fmt.Sprintf("T%d", index) || len(thread.Comments) != map[bool]int{true: 250, false: 1}[index == 0] {
			t.Fatal(index, thread)
		}
		for offset, comment := range thread.Comments {
			if comment.ID != fmt.Sprintf("TC%d-%d", index, offset) {
				t.Fatal(index, offset, comment)
			}
		}
	}
	for index, comment := range activity.Conversation {
		if comment.ID != fmt.Sprintf("C%d", index) || !comment.CreatedAt.Equal(time.Unix(int64(index+1), 0)) {
			t.Fatal(index, comment)
		}
	}
	for index, review := range activity.ReviewBodies {
		if review.ID != fmt.Sprintf("R%d", index) || !review.CreatedAt.Equal(time.Unix(int64(index+1), 0)) {
			t.Fatal(index, review)
		}
	}
	want := [][]string{{}, {"withThreads=true", "withComments=true", "withReviews=true"},
		{"threads=threads:100", "comments=comments:150", "reviews=reviews:208"},
		{"withThreads=false", "comments=comments:50", "reviews=reviews:108"},
		{"withThreads=false", "withComments=false", "reviews=reviews:8"},
		{"id=T0", "after=after:100"}, {"id=T0", "after=after:200"}}
	if len(pages.calls) != len(want) {
		t.Fatalf("calls=%d, want %d", len(pages.calls), len(want))
	}
	for index, args := range want {
		for _, arg := range args {
			if !slices.Contains(pages.calls[index], arg) {
				t.Fatal(index, arg, pages.calls[index])
			}
		}
	}
}

func TestActivityPagingBudget(t *testing.T) {
	for _, size := range []int{4801, 4901} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			pages := newReviewPages(t)
			pages.threads, pages.nested = 1, 101
			pages.reviews, pages.comments = size-100, size-100
			gh := github.GH{Run: pages.run, ReviewPageBudget: 50}
			activity, err := gh.Activity(t.Context(), "acme/app", 7)
			if err != nil || pages.activityCalls != 50 || activity.Truncated != (size == 4901) {
				t.Fatal(pages.activityCalls, activity.Gaps, err)
			}
			if size == 4901 && !slices.Equal(activity.Gaps, []github.Gap{{Part: "thread T0 comments", Read: 100, Total: 101, Reason: "not reached"}}) {
				t.Fatal(activity.Gaps)
			}
		})
	}
	pages := newReviewPages(t)
	pages.reviews, pages.comments = 5001, 5001
	activity, err := (github.GH{Run: pages.run}).Activity(t.Context(), "acme/app", 7)
	if err != nil || pages.activityCalls != 50 || !slices.Equal(activity.Gaps, []github.Gap{
		{Part: "thread T0 comments", Read: 100, Total: 250, Reason: "not reached"},
		{Part: "comments", Read: 4900, Total: 5001, Reason: "budget exhausted"},
		{Part: "reviews", Read: 4900, Total: 5001, Reason: "budget exhausted"},
	}) {
		t.Fatal(pages.activityCalls, activity.Gaps, err)
	}
}

func TestActivityPagingGuardsHoldVerdicts(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		change       func(*reviewPages, string, pageObject) error
	}{
		{"repeat", "repeated cursor", func(pages *reviewPages, kind string, pr pageObject) error {
			if kind == "root" && pages.activityCalls == 3 {
				pr["reviews"].(pageObject)["pageInfo"].(pageObject)["startCursor"] = "reviews:208"
			}
			return nil
		}},
		{"empty", "empty page reports more", func(pages *reviewPages, kind string, pr pageObject) error {
			if kind == "root" && pages.activityCalls == 2 {
				pr["reviews"].(pageObject)["nodes"] = nil
			}
			return nil
		}},
		{"count", "count mismatch", func(pages *reviewPages, kind string, pr pageObject) error {
			if kind == "root" && pages.activityCalls == 5 {
				pr["reviews"].(pageObject)["totalCount"] = 309
			}
			return nil
		}},
		{"follow-up error", "error: unavailable", func(pages *reviewPages, kind string, pr pageObject) error {
			if kind == "thread" {
				return errors.New("unavailable")
			}
			return nil
		}},
		{"head moved", "head changed to head-b", func(pages *reviewPages, kind string, pr pageObject) error {
			if kind == "thread" {
				pr["headRefOid"] = "head-b"
			}
			return nil
		}},
		{"first head mismatch", "head head-b differs from snapshot head-a", func(pages *reviewPages, kind string, pr pageObject) error {
			pr["headRefOid"] = "head-b"
			return nil
		}},
		{"single complete head mismatch", "head head-b differs from snapshot head-a", func(pages *reviewPages, kind string, pr pageObject) error {
			pr["headRefOid"] = "head-b"
			return nil
		}},
		{"first-page failure", "error: unavailable", func(pages *reviewPages, kind string, pr pageObject) error {
			return errors.New("unavailable")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			poll := newCommandPoll(t, true)
			pages := newReviewPages(t)
			single := test.name == "single complete head mismatch"
			if single {
				pages.threads, pages.nested, pages.comments, pages.reviews = 1, 1, 1, 1
			}
			pages.review = func(index int) pageObject {
				if index == pages.reviews-1 {
					return pagedVerdict(pages, poll.clock, "APPROVED")
				}
				return nil
			}
			pages.editPage = func(kind string, pr pageObject) error { return test.change(pages, kind, pr) }
			gh := github.GH{Run: pages.run}
			poll.poller.Source, poll.poller.Reviews = gh, gh
			result, err := poll.poller.Once(t.Context())
			wantRecorded(t, result)
			if err != nil || pages.reviewCalls != 0 || slice(t, poll.engine).Status != flow.SliceInReview || len(result.Errors) != 1 || len(result.Coverage) != 1 ||
				!strings.Contains(result.Errors[0], "I1.1: acme/app#7: incomplete GitHub review data:") || !strings.Contains(result.Errors[0], test.reason) {
				t.Fatal(result, err, pages.reviewCalls)
			}
			coverage := result.Coverage[0]
			hasSnapshotGap := slices.ContainsFunc(coverage.Gaps, func(gap github.Gap) bool { return gap.Part == "snapshot.reviews" })
			if coverage.HeadSHA != "head-a" || hasSnapshotGap == single {
				t.Fatal(coverage)
			}
			if test.name == "first-page failure" {
				var parts []string
				for _, gap := range coverage.Gaps[:len(coverage.Gaps)-1] {
					parts = append(parts, gap.Part)
					if gap.Reason != test.reason || gap.Total != -1 {
						t.Fatal(gap)
					}
				}
				if !slices.Equal(parts, []string{"reviewThreads", "thread comments", "comments", "reviews"}) {
					t.Fatal(parts)
				}
			}
			pages.editPage = nil
			poll.poll("approved", "merge-ready")
		})
	}
}

func pagedVerdict(pages *reviewPages, submitted time.Time, state string) pageObject {
	return pageObject{"id": "decisive-review", "submittedAt": submitted, "state": state, "author": pageObject{"login": "rev", "__typename": "User"}, "commit": pageObject{"oid": pages.head}}
}

func TestPollLargeReviewVerdictsAfterLifecycle(t *testing.T) {
	for _, mode := range []string{"thread", "changes", "command", "approval", "snapshot approval"} {
		t.Run(mode, func(t *testing.T) {
			poll := newCommandPoll(t, mode != "approval")
			if mode == "approval" {
				poll.poll("pr-opened")
			}
			pages := newReviewPages(t)
			poll.clock = poll.clock.Add(20 * time.Minute)
			comment := func(id, body string) pageObject {
				return pageObject{"id": id, "body": body, "createdAt": poll.clock.Add(-15 * time.Minute), "author": pageObject{"login": "pat", "__typename": "User"}}
			}
			pages.threadComment = func(thread, index int) pageObject {
				if mode == "thread" && thread == 150 {
					return comment("late-thread-comment", "Must fix before merging")
				}
				return nil
			}
			pages.conversationComment = func(index int) pageObject {
				if mode == "command" && index == 60 {
					return comment("older-command", "/metronome fix\nPlease fix this")
				}
				return nil
			}
			pages.review = func(index int) pageObject {
				if index != 145 || (mode != "approval" && mode != "changes" && mode != "snapshot approval") {
					return nil
				}
				state := "APPROVED"
				if mode == "changes" {
					state = "CHANGES_REQUESTED"
				}
				return pagedVerdict(pages, poll.clock, state)
			}
			gh := github.GH{Run: pages.run}
			poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
			if mode == "snapshot approval" {
				poll.poller.Reviews = nil
				poll.poll("approved")
				if pages.activityCalls != 0 || pages.reviewCalls != 4 {
					t.Fatal(pages.activityCalls, pages.reviewCalls)
				}
				poll.poll()
				return
			}
			pages.beforePage = func(kind string) {
				if kind == "first" {
					return
				}
				sl := slice(t, poll.engine)
				if mode == "approval" {
					if sl.PR == nil || sl.PR.HeadSHA != pages.head || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
						t.Fatal("follow-up started before PR and green checks were recorded", sl)
					}
				} else if sl.Status != flow.SliceInReview {
					t.Fatal("follow-up started outside review", sl)
				}
			}
			switch mode {
			case "approval":
				poll.poll("checks", "ready-for-review", "approved", "merge-ready")
			case "command":
				poll.poll("review-command", "review-rework")
			case "changes":
				poll.poll("changes-requested")
			default:
				poll.poll("review-rework")
			}
			if pages.activityCalls != 7 || pages.reviewCalls != 0 {
				t.Fatal(pages.activityCalls, pages.reviewCalls)
			}
		})
	}
}

type branchSnapshot struct{ gh github.GH }

func (source branchSnapshot) PRForBranch(ctx context.Context, repo, branch string) (*github.Snapshot, error) {
	return source.gh.PRForBranch(ctx, repo, branch)
}

func (source branchSnapshot) Reviews(ctx context.Context, repo string, number int, head string) (github.ReviewList, []github.Gap, error) {
	return source.gh.Reviews(ctx, repo, number, head)
}

func TestPollLaterThreadCommandSurvivesHeadRecording(t *testing.T) {
	poll := newCommandPoll(t, true)
	poll.conflict()
	run := poll.claim()
	poll.submit(run)
	first := poll.comment("first-command", "pat", "First page")
	later := poll.comment("later-command", "pat", "Later page")
	pages := newReviewPages(t)
	pages.head = "head-b"
	pages.threadComment = func(thread, index int) pageObject {
		var comment github.Comment
		switch {
		case thread == 1:
			comment = first
		case thread == 150:
			comment = later
		default:
			return nil
		}
		return pageObject{"id": comment.ID, "body": comment.Body, "createdAt": comment.CreatedAt, "author": pageObject{"login": "pat", "__typename": "User"}}
	}
	gh := github.GH{Run: pages.run}
	poll.poller.Source, poll.poller.Reviews = gh, gh
	result := poll.poll("review-command", "pr-opened", "checks", "review-command", "ready-for-review", "review-rework")
	if result.Recorded[0].Request.Command.CommandID != first.ID || result.Recorded[3].Request.Command.CommandID != later.ID {
		t.Fatal(result.Recorded)
	}
	poll.poll()
	poll.brief(poll.claim(), first.ID, later.ID)
}

func adoptPagePR(t *testing.T, gh github.GH) (*flow.Engine, github.Poller) {
	t.Helper()
	engine, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.AdoptPR(t.Context(), "pat", "", flow.Adoption{Repo: "acme/app", HeadRepo: "acme/app", Number: 7, Title: "Example", Author: "pat", HeadSHA: "head-a", Branch: "metronome/I1.1"})
	must(t, result, err)
	return engine, github.Poller{Source: gh, Adopt: gh, Reviews: gh, Client: mergePollClient(engine)}
}

func TestPollOnePageCost(t *testing.T) {
	const fields = "number,url,headRefOid,isDraft,state,updatedAt,mergedBy,mergeCommit,mergedAt,closedAt,reviews,statusCheckRollup,commits,mergeable,mergeStateStatus,reviewDecision,changedFiles"
	const viewFields = fields + ",baseRefOid,baseRefName,title,body,author,headRefName,headRepository,headRepositoryOwner,isCrossRepository,labels"
	const comment = `id url body createdAt author { login __typename }`
	const page = `totalCount pageInfo { hasNextPage hasPreviousPage }`
	const query = `query($owner:String!,$name:String!,$number:Int!){viewer{login} repository(owner:$owner,name:$name){visibility pullRequest(number:$number){reviewDecision headRefOid reviewThreads(first:100){` + page + ` nodes{id path line originalLine isResolved isOutdated comments(first:100){` + page + ` nodes{` + comment + `}}}} comments(last:100){` + page + ` nodes{` + comment + `}} reviews(last:100){` + page + ` nodes{id url body submittedAt state commit{oid} author{login __typename}}} author{login __typename}}}}`
	for _, adopted := range []bool{false, true} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("adopted=%t approved=%t", adopted, approved), func(t *testing.T) {
				pages := newReviewPages(t)
				pages.threads, pages.nested, pages.comments, pages.reviews = 1, 1, 1, 1
				gh := github.GH{Run: pages.run}
				var engine *flow.Engine
				var poller github.Poller
				var snapshot []string
				if adopted {
					engine, poller = adoptPagePR(t, gh)
					snapshot = []string{"pr", "view", "7", "--repo", "acme/app", "--json", viewFields}
					wantRecorded(t, pollMerge(t, poller), "checks", "ready-for-review")
				} else {
					poll := newCommandPoll(t, true)
					engine, poller = poll.engine, poll.poller
					poller.Source, poller.Reviews = gh, gh
					snapshot = []string{"pr", "list", "--repo", "acme/app", "--head", "metronome/I1.1", "--state", "all", "--limit", "10", "--json", fields}
				}
				if approved {
					pages.review = func(int) pageObject {
						return pageObject{"id": "R1", "state": "APPROVED", "author": pageObject{"login": "rev"}, "commit": pageObject{"oid": "head-a"}}
					}
					result, err := engine.PRApproved(t.Context(), "github", "approved", "I1.1", "head-a", "rev")
					must(t, result, err)
				}
				pages.calls, pages.activityCalls, pages.requiredCalls = nil, 0, 0
				pollMerge(t, poller)
				want := [][]string{snapshot, {"api", "graphql", "-f", "query=" + query, "-f", "owner=acme", "-f", "name=app", "-F", "number=7"}}
				if pages.reviewCalls != 0 || !slices.EqualFunc(pages.calls, want, slices.Equal[[]string]) {
					t.Fatal(pages.calls, want)
				}
				if pages.requiredCalls != 1 {
					t.Fatalf("got %d required-check reads, want 1", pages.requiredCalls)
				}
			})
		}
	}
}

func TestPollLifecycleBeforeReviewFollowUps(t *testing.T) {
	for _, source := range []string{"branch", "adopted", "discovered"} {
		for _, mode := range []string{"ready", "conflict", "behind", "snapshot pages"} {
			t.Run(source+"/"+mode, func(t *testing.T) {
				pages := newReviewPages(t)
				gh := github.GH{Run: pages.run}
				var engine *flow.Engine
				var poller github.Poller
				if source == "adopted" {
					engine, poller = adoptPagePR(t, gh)
				} else {
					engine = discoveryEngineWithConfig(t, operatedConfig(), nil, flow.SliceSpec{Title: "Example", Repo: "acme/app"})
					poller = github.Poller{Source: gh, Reviews: gh, Client: mergePollClient(engine)}
					if source == "branch" {
						poller.Source = branchSnapshot{gh}
					}
				}
				if mode == "conflict" {
					pages.mergeable, pages.mergeState = "CONFLICTING", "DIRTY"
				}
				if mode == "behind" {
					pages.mergeState = "BEHIND"
					policy := "rework"
					result, err := engine.SetMergeSettings(t.Context(), "operator", "", "default", flow.PartialMergeSettings{OnBehind: &policy})
					must(t, result, err)
				}
				retry := mode == "snapshot pages" && source != "branch"
				if mode == "snapshot pages" {
					if source != "discovered" {
						initial, err := poller.Once(t.Context())
						if err != nil || len(initial.Errors) != 0 {
							t.Fatal(initial, err)
						}
						assertPagedLifecycle(t, engine, mode, pages.head)
						pages.head = "head-b"
						pages.calls, pages.activityCalls, pages.reviewCalls = nil, 0, 0
					}
					poller.Reviews = nil
				}
				var result github.PollResult
				var err error
				if retry {
					pages.viewError = errors.New("review preload failed")
					result, err = poller.Once(t.Context())
					lifecycleMode := mode
					if source == "discovered" {
						lifecycleMode = "ready"
					}
					assertPagedLifecycle(t, engine, lifecycleMode, pages.head)
					var viewFields [][]string
					for _, args := range pages.calls {
						if args[0] == "pr" && args[1] == "view" {
							viewFields = append(viewFields, strings.Split(args[len(args)-1], ","))
						}
					}
					if len(viewFields) != 2 || !slices.Contains(viewFields[0], "reviews") || !slices.Equal(slices.DeleteFunc(viewFields[0], func(field string) bool { return field == "reviews" }), viewFields[1]) {
						t.Fatal("expected one view retry omitting only reviews", viewFields)
					}
				} else {
					result, err = pollWithBlockedReviewPage(t, poller, pages, func() {
						assertPagedLifecycle(t, engine, mode, pages.head)
					})
				}
				if err != nil {
					t.Fatal(result, err)
				}
				switch mode {
				case "conflict", "behind":
					if len(result.Recorded) == 0 || result.Recorded[len(result.Recorded)-1].Event != "pr-rework" || pages.activityCalls <= 1 || pages.reviewCalls != 0 || len(result.Errors) != 0 || len(result.Coverage) != 0 {
						t.Fatal(result, pages.activityCalls, pages.reviewCalls)
					}
				case "snapshot pages":
					wantRecorded(t, result, "pr-opened", "checks")
					if pages.activityCalls != 0 {
						t.Fatal("snapshot-only poll read activity", pages.activityCalls)
					}
					if source == "branch" {
						if len(result.Errors) != 0 || pages.reviewCalls != 4 {
							t.Fatal(result, pages.reviewCalls)
						}
					} else if source == "discovered" {
						if len(result.Errors) != 0 || len(result.Coverage) != 0 || pages.reviewCalls != 0 {
							t.Fatal(result, pages.reviewCalls)
						}
					} else if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "snapshot.reviews 0/? (unread: review preload failed)") || pages.reviewCalls != 0 {
						t.Fatal(result, pages.reviewCalls)
					}
				case "ready":
					if len(result.Errors) != 0 || pages.activityCalls != 7 || !slices.ContainsFunc(result.Recorded, func(action github.Action) bool { return action.Event == "ready-for-review" }) {
						t.Fatal(result, pages.activityCalls)
					}
				}
			})
		}
	}
}

func pollWithBlockedReviewPage(t *testing.T, poller github.Poller, pages *reviewPages, whileBlocked func()) (github.PollResult, error) {
	t.Helper()
	blocked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	reached := false
	pages.beforePage = func(kind string) {
		if kind != "first" && !reached {
			reached = true
			close(blocked)
			<-release
		}
	}
	var result github.PollResult
	var err error
	go func() {
		defer close(done)
		result, err = poller.Once(t.Context())
	}()
	func() {
		defer func() {
			close(release)
			<-done
		}()
		select {
		case <-blocked:
			whileBlocked()
		case <-done:
			t.Fatal("poll finished without a review follow-up", result, err)
		}
	}()
	return result, err
}

func assertPagedLifecycle(t *testing.T, engine *flow.Engine, mode, head string) {
	t.Helper()
	sl := slice(t, engine)
	if sl.PR == nil || sl.PR.Number != 7 || sl.PR.HeadSHA != head {
		t.Fatal("follow-up before pr-opened", sl)
	}
	switch mode {
	case "conflict", "behind":
		want := flow.ResumeConflictsWithBase
		if mode == "behind" {
			want = flow.ResumeBehindBase
		}
		if sl.Status != flow.SliceQueued || sl.ReworkReason != want {
			t.Fatal("follow-up before rework", sl)
		}
	case "ready":
		if sl.Status != flow.SlicePROpen || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
			t.Fatal("follow-up did not wait for checks while holding review entry", sl)
		}
	default:
		if sl.Status != flow.SliceInReview || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
			t.Fatal("follow-up before checks and ready-for-review", sl)
		}
	}
}

func TestPollPagedReviewHoldReportsBudgetOnce(t *testing.T) {
	poll := newCommandPoll(t, false)
	pages := newReviewPages(t)
	gh := github.GH{Run: pages.run, ReviewPageBudget: 5}
	poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
	result, err := poll.poller.Once(t.Context())
	wantRecorded(t, result, "pr-opened", "checks")
	if err != nil || pages.activityCalls != 5 || pages.reviewCalls != 0 || len(result.Errors) != 1 || len(result.Coverage) != 1 {
		t.Fatal(result, err, pages.activityCalls, pages.reviewCalls)
	}
	if !strings.Contains(result.Errors[0], "I1.1: acme/app#7: incomplete GitHub review data:") ||
		!strings.Contains(result.Errors[0], "thread T0 comments 100/250 (not reached)") || strings.Contains(result.Errors[0], "snapshot.reviews") ||
		!strings.Contains(strings.Join(result.Notes, "\n"), "ready for review held: review activity incomplete") ||
		slice(t, poll.engine).Status != flow.SlicePROpen {
		t.Fatal(result)
	}
}

func TestPollPagedRepliesRefreshVerdicts(t *testing.T) {
	poll := newCommandPoll(t, true)
	poll.conflict()
	thread := poll.comment("thread-command", "pat", "Thread")
	conversation := poll.comment("conversation-command", "pat", "Conversation")
	poll.reviews.activity.Threads = []github.Thread{{ID: "T150", Comments: []github.Comment{thread}}}
	poll.reviews.activity.Conversation = []github.Comment{conversation}
	poll.poll("review-command", "review-command")
	run := poll.claim()
	poll.brief(run, thread.ID, conversation.ID)
	poll.submit(run, flow.ReviewReply{Comment: "T150", Addressed: true}, flow.ReviewReply{Comment: conversation.ID, Addressed: true})
	pages := newReviewPages(t)
	pages.head = "head-b"
	pages.conversationComment = func(index int) pageObject {
		if index != 8 {
			return nil
		}
		return pageObject{"id": "existing-marker", "body": "<!-- metronome:reply " + run.RunID + " " + conversation.ID + " -->", "author": pageObject{"login": "viewer", "__typename": "User"}}
	}
	var posted, resolved bool
	gh := github.GH{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		switch {
		case len(args) > 3 && strings.Contains(args[3], "addPullRequestReviewThreadReply"):
			if pages.activityCalls != 7 || posted || !slices.Contains(args, "id=T150") {
				t.Fatal(pages.activityCalls, posted, args)
			}
			posted = true
			return []byte(`{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"posted"}}}}`), nil
		case len(args) > 3 && strings.Contains(args[3], "resolveReviewThread"):
			if !posted || resolved || !slices.Contains(args, "id=T150") {
				t.Fatal(posted, resolved, args)
			}
			resolved = true
			return []byte(`{"data":{"resolveReviewThread":{"thread":{"isResolved":true}}}}`), nil
		default:
			return pages.run(ctx, args...)
		}
	}}
	pages.review = func(index int) pageObject {
		if resolved && index == 145 {
			return pageObject{"id": "fresh-approval", "state": "APPROVED", "author": pageObject{"login": "rev"}, "commit": pageObject{"oid": pages.head}}
		}
		return nil
	}
	poll.poller.Source, poll.poller.Reviews = gh, gh
	poll.before = func(req *http.Request) {
		if req.URL.Path == "/v1/github/approved" && (!resolved || pages.activityCalls != 14) {
			t.Fatal("approval used activity from before the reply", resolved, pages.activityCalls)
		}
	}
	poll.poll("pr-opened", "checks", "review-replies", "ready-for-review", "approved", "merge-ready")
	if !resolved || pages.activityCalls != 14 || pages.reviewCalls != 0 || len(slice(t, poll.engine).PendingReplies) != 0 {
		t.Fatal(resolved, pages.activityCalls, pages.reviewCalls)
	}
}

func TestPollPostsRepliesOnTerminalPR(t *testing.T) {
	for _, state := range []github.PRState{github.PRMerged, github.PRClosed} {
		t.Run(strings.ToLower(string(state)), func(t *testing.T) {
			poll := newCommandPoll(t, true)
			poll.conflict()
			thread := poll.comment("thread-command", "pat", "Thread")
			conversation := poll.comment("conversation-command", "pat", "Conversation")
			poll.reviews.activity.Threads = []github.Thread{{ID: "T150", Comments: []github.Comment{thread}}}
			poll.reviews.activity.Conversation = []github.Comment{conversation}
			poll.poll("review-command", "review-command")
			run := poll.claim()
			poll.brief(run, thread.ID, conversation.ID)
			poll.submit(run, flow.ReviewReply{Comment: "T150", Addressed: true}, flow.ReviewReply{Comment: conversation.ID, Addressed: true})
			pages := newReviewPages(t)
			pages.head, pages.state = "head-b", string(state)
			if state == github.PRClosed {
				result, err := poll.engine.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, pages.head)
				must(t, result, err)
			}
			pages.conversationComment = func(index int) pageObject {
				if index != 8 {
					return nil
				}
				return pageObject{"id": "existing-marker", "body": "<!-- metronome:reply " + run.RunID + " " + conversation.ID + " -->", "author": pageObject{"login": "viewer", "__typename": "User"}}
			}
			var threadPosts, resolves int
			gh := github.GH{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				switch {
				case len(args) > 3 && strings.Contains(args[3], "addPullRequestReviewThreadReply"):
					if !slices.Contains(args, "id=T150") || !strings.Contains(strings.Join(args, " "), "Addressed in `head-b` by run "+run.RunID) {
						t.Fatal(args)
					}
					threadPosts++
					return []byte(`{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"posted"}}}}`), nil
				case len(args) > 3 && strings.Contains(args[3], "resolveReviewThread"):
					if threadPosts != 1 || !slices.Contains(args, "id=T150") {
						t.Fatal(threadPosts, args)
					}
					resolves++
					return []byte(`{"data":{"resolveReviewThread":{"thread":{"isResolved":true}}}}`), nil
				default:
					return pages.run(ctx, args...)
				}
			}}
			poll.poller.Source, poll.poller.Reviews = gh, gh
			if state == github.PRMerged {
				poll.poll("pr-opened", "merged", "review-replies")
			} else {
				result := poll.poll("review-replies")
				if !strings.Contains(strings.Join(result.Notes, "\n"), "closed without merging") {
					t.Fatal(result)
				}
			}
			if threadPosts != 1 || resolves != 1 || pages.activityCalls != 7 || pages.reviewCalls != 0 || len(slice(t, poll.engine).PendingReplies) != 0 {
				t.Fatal(threadPosts, resolves, pages.activityCalls, pages.reviewCalls, slice(t, poll.engine).PendingReplies)
			}
		})
	}
}

func TestPollTerminalPRsSkipReviewReads(t *testing.T) {
	for _, mode := range []string{"closed", "merged", "adopted merged", "merged fallback"} {
		t.Run(mode, func(t *testing.T) {
			pages := newReviewPages(t)
			gh := github.GH{Run: pages.run}
			var poller github.Poller
			var engine *flow.Engine
			if mode == "adopted merged" {
				engine, poller = adoptPagePR(t, gh)
				pollMerge(t, poller)
			} else {
				poll := newCommandPoll(t, true)
				engine, poller = poll.engine, poll.poller
				poller.Source, poller.Reviews, poller.Adopt = gh, gh, gh
				if mode == "merged fallback" {
					poll.conflict()
					poller.Source = fakeGitHub{}
				}
			}
			// TestPollPostsRepliesOnTerminalPR covers the pending-replies case.
			if pending := slice(t, engine).PendingReplies; len(pending) != 0 {
				t.Fatal(pending)
			}
			pages.activityCalls, pages.reviewCalls = 0, 0
			pages.state = "MERGED"
			if mode == "closed" {
				pages.state = "CLOSED"
			}
			result := pollMerge(t, poller)
			if mode == "closed" {
				wantRecorded(t, result)
				if !strings.Contains(strings.Join(result.Notes, "\n"), "closed without merging") {
					t.Fatal(result)
				}
			} else {
				wantRecorded(t, result, "merged")
			}
			if pages.activityCalls != 0 || pages.reviewCalls != 0 || len(result.Coverage) != 0 {
				t.Fatal(pages.activityCalls, pages.reviewCalls, result.Coverage)
			}
		})
	}
}

func TestPollVerdictNotesWithReviewSource(t *testing.T) {
	t.Run("stale approval", func(t *testing.T) {
		poll := newCommandPoll(t, true)
		poll.snap.Reviews = []github.Review{{ID: "stale", Author: "rev", State: github.ReviewApproved, CommitSHA: "old", SubmittedAt: poll.clock}}
		result := poll.poll()
		if !slices.Contains(result.Notes, "I1.1 acme/app#7: approval by rev is for old, not the head head-a") {
			t.Fatal(result.Notes)
		}
	})
	t.Run("incomplete review list", func(t *testing.T) {
		poll := newCommandPoll(t, true)
		poll.snap.Reviews = []github.Review{{ID: "approval", Author: "rev", State: github.ReviewApproved, CommitSHA: poll.snap.HeadSHA, SubmittedAt: poll.clock}}
		poll.snap.ReviewsIncomplete = true
		poll.reviews.head = nil
		poll.reviews.activity.HeadSHA = ""
		result, err := poll.poller.Once(t.Context())
		if err != nil || len(result.Errors) != 1 || len(result.Coverage) != 1 {
			t.Fatal(result, err)
		}
		wantRecorded(t, result)
		if strings.Count(strings.Join(result.Notes, "\n"), "I1.1 acme/app#7: review list incomplete; approval and change requests held") != 1 {
			t.Fatal(result.Notes)
		}
	})
}

func TestPollSameHeadRecoveryHoldsIncompleteReviews(t *testing.T) {
	for _, mode := range []string{"snapshot", "activity", "activity with recorded command"} {
		t.Run(mode, func(t *testing.T) {
			poll := newCommandPoll(t, true)
			ctx := t.Context()
			result, err := poll.engine.PRApproved(ctx, "github", "approved", "I1.1", "head-a", "rev")
			must(t, result, err)
			result, err = poll.engine.ChecksCompleted(ctx, "github", "red", "I1.1", "head-a", false)
			must(t, result, err)
			result, err = poll.engine.PRRework(ctx, "github", "rework", "I1.1", "head-a", flow.ResumeChecksFailedAfterApproval, "", flow.ReworkOutcome{})
			must(t, result, err)
			pages := newReviewPages(t)
			pages.review = func(index int) pageObject {
				if index == 0 {
					return pageObject{"id": "approval", "state": "APPROVED", "author": pageObject{"login": "rev"}, "commit": pageObject{"oid": pages.head}}
				}
				return nil
			}
			if mode == "activity with recorded command" {
				cmd := poll.comment("while-waiting", "pat", "Fix before restoring approval")
				pages.conversationComment = func(index int) pageObject {
					if index == 249 {
						return pageObject{"id": cmd.ID, "body": cmd.Body, "createdAt": cmd.CreatedAt, "author": pageObject{"login": "pat", "__typename": "User"}}
					}
					return nil
				}
			}
			setBudget := func(budget int) {
				gh := github.GH{Run: pages.run, ReviewPageBudget: budget}
				poll.poller.Source = gh
				if mode == "snapshot" {
					poll.poller.Reviews = nil
				} else {
					poll.poller.Reviews = gh
				}
			}
			if mode != "snapshot" {
				pages.reviews = 1
			}
			setBudget(1)
			held, err := poll.poller.Once(ctx)
			if err != nil || len(held.Errors) != 1 || !strings.Contains(strings.Join(held.Notes, "\n"), "approval restore held") {
				t.Fatal(held, err)
			}
			if mode == "activity with recorded command" {
				wantRecorded(t, held, "review-command")
			} else {
				wantRecorded(t, held)
			}
			if waiting := slice(t, poll.engine); waiting.ReworkReason != flow.ResumeChecksFailedAfterApproval || waiting.PR.ChecksGreen {
				t.Fatal(waiting)
			}
			setBudget(50)
			if mode == "activity with recorded command" {
				poll.poll("rework-fixed")
				if waiting := slice(t, poll.engine); waiting.ReworkReason != flow.ResumeReviewCommand || !waiting.PR.ChecksGreen {
					t.Fatal(waiting)
				}
			} else {
				if mode == "snapshot" {
					poll.poll("rework-fixed")
				} else {
					poll.poll("rework-fixed", "merge-ready")
				}
				if restored := slice(t, poll.engine); restored.Status != flow.SliceApproved || !restored.PR.ChecksGreen {
					t.Fatal(restored)
				}
			}
		})
	}
}

func TestPollMergeAskWithIncompleteSnapshotAndUnansweredThread(t *testing.T) {
	for _, test := range []struct {
		name    string
		threads int
	}{
		{name: "complete activity closes ask", threads: 1},
		{name: "incomplete activity holds ask", threads: 101},
	} {
		t.Run(test.name, func(t *testing.T) {
			poll := newCommandPoll(t, true)
			ctx := t.Context()
			result, err := poll.engine.PRApproved(ctx, "github", "approved", "I1.1", "head-a", "rev")
			must(t, result, err)
			pages := newReviewPages(t)
			pages.threads, pages.nested, pages.comments, pages.reviews = 0, 1, 0, 1
			pages.review = func(index int) pageObject {
				if index == 0 {
					return pagedVerdict(pages, poll.clock, "APPROVED")
				}
				return nil
			}
			gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
			poll.poller.Source, poll.poller.Reviews = gh, gh
			poll.poll("merge-ready")
			before := openMergeAsk(poll.engine)
			if before == nil {
				t.Fatal("missing initial merge ask")
			}

			pages.threads, pages.reviews = test.threads, 100
			pages.beforePage = func(kind string) {
				if kind == "root" {
					pages.reviews = 100
				}
			}
			pages.threadComment = func(thread, index int) pageObject {
				if thread == 0 && index == 0 {
					comment := pagedComment("unanswered", 0)
					comment["createdAt"] = poll.clock
					comment["author"] = pageObject{"login": "rev", "__typename": "User"}
					return comment
				}
				return nil
			}
			pages.activityCalls, pages.reviewCalls = 0, 0
			round, err := poll.poller.Once(ctx)
			if err != nil || len(round.Errors) != map[bool]int{true: 1, false: 0}[test.threads > 100] || len(round.Coverage) != map[bool]int{true: 1, false: 0}[test.threads > 100] || pages.activityCalls != 1 || pages.reviewCalls != 0 {
				t.Fatal(round, err, pages.activityCalls, pages.reviewCalls)
			}
			if test.threads > 100 {
				wantRecorded(t, round)
				if after := openMergeAsk(poll.engine); after == nil || after.ID != before.ID {
					t.Fatalf("incomplete activity changed the ask: %+v", after)
				}
				return
			}
			wantRecorded(t, round, "merge-ready")
			poll.engine.View(func(state *flow.State) {
				flag := state.Flags[before.ID]
				sl := state.SliceView("I1.1")
				if sl.MergeAsk != nil || sl.Status != flow.SliceApproved || flag == nil || !flag.Closed || flag.Answer != "no longer ready: a trusted review thread is unanswered" {
					t.Fatalf("expected ask to close without withdrawing approval: %+v", flag)
				}
			})
		})
	}
}

func TestPollSnapshotIncompleteWithholdsMergeAsks(t *testing.T) {
	poll := newCommandPoll(t, true)
	ctx := t.Context()
	result, err := poll.engine.PRApproved(ctx, "github", "approved", "I1.1", "head-a", "rev")
	must(t, result, err)
	pages := newReviewPages(t)
	pages.review = func(index int) pageObject {
		if index == 0 {
			return pageObject{"id": "approval", "state": "APPROVED", "author": pageObject{"login": "rev"}, "commit": pageObject{"oid": pages.head}}
		}
		return nil
	}
	setBudget := func(budget int) {
		gh := github.GH{Run: pages.run, ReviewPageBudget: budget}
		poll.poller.Source, poll.poller.Reviews = gh, gh
	}
	setBudget(1)
	current := func() flow.Slice {
		var sl flow.Slice
		poll.engine.View(func(state *flow.State) { sl = state.SliceView("I1.1") })
		return sl
	}
	unknown, err := poll.poller.Once(ctx)
	if err != nil || len(unknown.Coverage) != 1 || len(unknown.Errors) != 1 || current().MergeAsk != nil {
		t.Fatal(unknown, err)
	}
	wantRecorded(t, unknown)
	setBudget(50)
	poll.poll("merge-ready")
	ask := current().MergeAsk
	setBudget(1)
	unknown, err = poll.poller.Once(ctx)
	wantRecorded(t, unknown)
	if got := current().MergeAsk; err != nil || len(unknown.Errors) != 1 || got == nil || got.ID != ask.ID {
		t.Fatal(unknown, err)
	}
	pages.mergeState = "BLOCKED"
	blocked, err := poll.poller.Once(ctx)
	if err != nil || len(blocked.Recorded) != 1 || blocked.Recorded[0].Request.Success || current().MergeAsk != nil {
		t.Fatal(blocked, err)
	}
}

func TestPollIncompleteSnapshotKeepsVisibleCommandsWithoutReviewRework(t *testing.T) {
	poll := newCommandPoll(t, true)
	pages := newReviewPages(t)
	pages.threads, pages.nested, pages.comments, pages.reviews = 1, 1, 1, 100
	cmd := poll.comment("visible", "pat", "Must fix")
	pages.conversationComment = func(int) pageObject {
		return pageObject{"id": cmd.ID, "body": cmd.Body, "createdAt": cmd.CreatedAt, "author": pageObject{"login": "pat", "__typename": "User"}}
	}
	pages.review = func(index int) pageObject {
		if index == 0 {
			return pageObject{"id": "changes", "state": "CHANGES_REQUESTED", "author": pageObject{"login": "rev", "__typename": "User"}, "commit": pageObject{"oid": pages.head}}
		}
		return nil
	}
	pages.snapshotHead = "head-a"
	pages.editPage = func(_ string, pr pageObject) error {
		pr["headRefOid"] = "head-b"
		return nil
	}
	gh := github.GH{Run: pages.run}
	poll.poller.Source, poll.poller.Reviews = gh, gh
	result, err := poll.poller.Once(t.Context())
	wantRecorded(t, result, "review-command")
	if err != nil || len(result.Errors) != 1 || pages.reviewCalls != 0 || slice(t, poll.engine).Status != flow.SliceInReview {
		t.Fatal(result, err)
	}
	var board api.Board
	if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil || len(board.Slices[0].ReviewCommands) != 1 {
		t.Fatal(board, err)
	}
}

func TestPollTruncatedActivityHoldsQuietCommentRework(t *testing.T) {
	poll := newCommandPoll(t, true)
	pages := newReviewPages(t)
	pages.reviews = 1
	created := poll.clock.Add(time.Minute)
	poll.clock = created.Add(time.Hour)
	pages.conversationComment = func(index int) pageObject {
		if index != pages.comments-1 {
			return nil
		}
		return pageObject{"id": "visible-must-fix", "body": "Must fix before merging", "createdAt": created, "author": pageObject{"login": "pat", "__typename": "User"}}
	}
	gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
	poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
	result, err := poll.poller.Once(t.Context())
	wantRecorded(t, result)
	if err != nil || len(result.Errors) != 1 || pages.activityCalls != 1 || pages.reviewCalls != 0 || slice(t, poll.engine).Status != flow.SliceInReview {
		t.Fatal(result, err, pages.activityCalls, pages.reviewCalls)
	}
	gh.ReviewPageBudget = github.DefaultReviewPageBudget
	poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, gh
	poll.poll("review-rework")
}

func TestPollIncompleteSnapshotHoldsVisibleVerdictsWithoutActivity(t *testing.T) {
	for _, test := range []struct{ state, event string }{
		{"APPROVED", "approved"},
		{"CHANGES_REQUESTED", "changes-requested"},
	} {
		t.Run(test.state, func(t *testing.T) {
			poll := newCommandPoll(t, true)
			pages := newReviewPages(t)
			pages.review = func(index int) pageObject {
				if index == 0 {
					return pagedVerdict(pages, poll.clock, test.state)
				}
				return nil
			}
			gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
			poll.poller.Source, poll.poller.Reviews = branchSnapshot{gh}, nil
			result, err := poll.poller.Once(t.Context())
			wantRecorded(t, result)
			wantGap := github.Gap{Part: "snapshot.reviews", Read: 100, Total: 308, Reason: "budget exhausted"}
			if err != nil || len(result.Errors) != 1 || len(result.Coverage) != 1 || !slices.Equal(result.Coverage[0].Gaps, []github.Gap{wantGap}) || pages.activityCalls != 0 || pages.reviewCalls != 1 || slice(t, poll.engine).Status != flow.SliceInReview {
				t.Fatal(result, err, pages.activityCalls, pages.reviewCalls)
			}
			gh.ReviewPageBudget = github.DefaultReviewPageBudget
			poll.poller.Source = branchSnapshot{gh}
			poll.poll(test.event)
		})
	}
}

func TestPollReportsCoverageFromRepliesAndHumanReviewWithdrawal(t *testing.T) {
	for _, consumer := range []string{"replies", "withdrawal"} {
		t.Run(consumer, func(t *testing.T) {
			pages := newReviewPages(t)
			gh := github.GH{Run: pages.run, ReviewPageBudget: 1}
			snap := &github.Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head-a", State: github.PROpen, HeadChecks: github.ChecksPending, Mergeable: "MERGEABLE", MergeState: "CLEAN"}
			sl := flow.Slice{ID: "I1.1", Repo: snap.Repo, Branch: "metronome/I1.1", Workstream: "default", Status: flow.SlicePROpen,
				PR: &flow.PR{Repo: snap.Repo, Number: snap.Number, HeadSHA: snap.HeadSHA}}
			review := flow.DefaultReviewSettings()
			if consumer == "replies" {
				sl.PendingReplies = []flow.PendingReplies{{RunID: "run", Repo: snap.Repo, Number: snap.Number, StartHead: "head-before", Head: snap.HeadSHA,
					Comments: []flow.ReviewComment{{ID: "T0", Kind: "thread"}}, Replies: []flow.ReviewReply{{Comment: "T0", Addressed: true, Note: "Fixed"}}}}
			} else {
				review.RequiredAIReviewers = []string{"review-bot"}
				snap.HeadChecks = github.ChecksSuccess
				sl.Status = flow.SliceApproved
				sl.PR.ChecksRecorded, sl.PR.ChecksGreen = true, true
				sl.ReviewAskHead = snap.HeadSHA
				sl.ReviewAsks = []flow.Flag{{ID: "review-ask"}}
			}
			board := api.Board{Slices: []flow.Slice{sl}, Workstreams: []flow.WorkstreamView{{Name: sl.Workstream, Review: review}}}
			transport := &countingTransport{handlerTransport: handlerTransport{http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/board" {
					t.Errorf("unexpected tracker call: %s %s", req.Method, req.URL.Path)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = writer.Write(pageJSON(t, board))
			})}}
			poller := github.Poller{Source: fakeGitHub{snap.Repo + " " + sl.Branch: snap}, Reviews: gh,
				Client: &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: transport}}}
			result, err := poller.Once(t.Context())
			wantRecorded(t, result)
			const wantError = "I1.1: acme/app#7: incomplete GitHub review data: reviewThreads 100/183 (budget exhausted); thread T0 comments 100/250 (not reached); comments 100/250 (budget exhausted); reviews 100/308 (budget exhausted)"
			wantGaps := []github.Gap{
				{Part: "reviewThreads", Read: 100, Total: 183, Reason: "budget exhausted"},
				{Part: "thread T0 comments", Read: 100, Total: 250, Reason: "not reached"},
				{Part: "comments", Read: 100, Total: 250, Reason: "budget exhausted"},
				{Part: "reviews", Read: 100, Total: 308, Reason: "budget exhausted"},
			}
			if err != nil || !slices.Equal(result.Errors, []string{wantError}) || len(result.Coverage) != 1 || pages.activityCalls != 1 || len(pages.calls) != 1 || transport.posts != 0 {
				t.Fatal(result, err, pages.calls, transport.posts)
			}
			coverage := result.Coverage[0]
			if coverage.SliceID != sl.ID || coverage.Repo != snap.Repo || coverage.Number != snap.Number || coverage.HeadSHA != snap.HeadSHA || !slices.Equal(coverage.Gaps, wantGaps) {
				t.Fatal(coverage)
			}
		})
	}
}

func TestPagedReviewDecisionCoverage(t *testing.T) {
	for _, mode := range []string{"omitted first", "omitted root", "drift root", "omitted nested", "drift nested", "null", "empty"} {
		t.Run(mode, func(t *testing.T) {
			pages := newReviewPages(t)
			pages.editPage = func(kind string, pr pageObject) error {
				if (mode == "omitted first" && kind == "first") || (mode == "omitted root" && kind == "root") || (mode == "omitted nested" && kind == "thread") {
					delete(pr, "reviewDecision")
				}
				if (mode == "drift root" && kind == "root") || (mode == "drift nested" && kind == "thread") {
					pr["reviewDecision"] = "REVIEW_REQUIRED"
				}
				if mode == "null" {
					pr["reviewDecision"] = nil
				}
				return nil
			}
			activity, err := (github.GH{Run: pages.run}).Activity(context.Background(), "acme/app", 7)
			if err != nil {
				t.Fatal(err)
			}
			wantIncomplete := mode != "null" && mode != "empty"
			if activity.Truncated != wantIncomplete || activity.ReviewDecisionUnknown != wantIncomplete || (wantIncomplete && len(activity.Gaps) == 0) {
				t.Fatalf("mode %s: %+v", mode, activity)
			}
		})
	}
}

func TestReviewListerDecisionCoverage(t *testing.T) {
	for _, mode := range []string{"omitted first", "omitted later", "drift", "null", "empty"} {
		t.Run(mode, func(t *testing.T) {
			pages := newReviewPages(t)
			pages.editPage = func(kind string, pr pageObject) error {
				if kind != "snapshot" {
					return nil
				}
				if mode == "omitted first" || (mode == "omitted later" && pages.reviewCalls > 1) {
					delete(pr, "reviewDecision")
				}
				if mode == "drift" && pages.reviewCalls > 1 {
					pr["reviewDecision"] = "REVIEW_REQUIRED"
				}
				if mode == "null" {
					pr["reviewDecision"] = nil
				}
				return nil
			}
			list, gaps, err := (github.GH{Run: pages.run}).Reviews(context.Background(), "acme/app", 7, pages.head)
			if err != nil {
				t.Fatal(err)
			}
			wantIncomplete := mode != "null" && mode != "empty"
			if (len(gaps) > 0) != wantIncomplete || list.ReviewDecisionUnknown != wantIncomplete {
				t.Fatal(list, gaps)
			}
			if mode == "omitted first" && pages.reviewCalls != 1 {
				t.Fatal("kept paging after missing decision")
			}
			if !wantIncomplete && len(list.Reviews) != pages.reviews {
				t.Fatal("lost reviews")
			}
		})
	}
}
