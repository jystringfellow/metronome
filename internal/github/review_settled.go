package github

import "github.com/jystringfellow/metronome/internal/flow"

func ReviewSettled(settings flow.ReviewSettings, sl flow.Slice, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error)) (HumanReviewResult, error) {
	unknown := func(reason string) HumanReviewResult {
		return HumanReviewResult{Readiness: ReadinessUnknown, Reason: reason}
	}
	switch {
	case snap == nil || snap.State != PROpen:
		return unknown("PR is not open"), nil
	case read == nil:
		return unknown("review activity unavailable"), nil
	case read.Err != nil:
		return unknown("review activity unavailable"), read.Err
	case read.Activity == nil:
		return unknown("review activity unavailable"), nil
	case read.Truncated || read.Activity.Truncated:
		return unknown("review activity incomplete"), nil
	case read.captureAttempted && !read.captured:
		return unknown("command capture failed"), nil
	case read.Activity.Viewer == "":
		return unknown("viewer unknown"), nil
	case read.Activity.HeadSHA == "" || read.Activity.HeadSHA != snap.HeadSHA:
		return unknown("review activity is not for the current head"), nil
	}
	for _, pending := range sl.PendingReplies {
		if pending.Head != "" && pending.Repo == snap.Repo && pending.Number == snap.Number {
			return reviewNotReady("review replies are pending"), nil
		}
	}
	activity := read.Activity
	author := flow.NormalizeBotLogin(activity.Author.Login)
	canAnswer := func(comment Comment) bool {
		return isViewer(comment.Author, activity.Viewer) ||
			(author != "" && author != "ghost" && author == flow.NormalizeBotLogin(comment.Author.Login))
	}
	for _, thread := range activity.Threads {
		if thread.Resolved || len(thread.Comments) == 0 {
			continue
		}
		first := thread.Comments[0].CreatedAt
		for _, comment := range thread.Comments {
			if comment.CreatedAt.Before(first) {
				first = comment.CreatedAt
			}
		}
		answered := false
		for _, comment := range thread.Comments {
			if comment.CreatedAt.After(first) && canAnswer(comment) {
				answered = true
				break
			}
		}
		if answered {
			continue
		}
		for _, opener := range thread.Comments {
			if !opener.CreatedAt.Equal(first) || canAnswer(opener) {
				continue
			}
			counted, err := Counted(opener, settings, sl, activity, canWrite)
			if err != nil {
				return unknown("review permission unavailable"), err
			}
			if counted {
				return reviewNotReady("a trusted review thread is unanswered"), nil
			}
		}
	}
	return HumanReviewResult{Readiness: ReadinessReady, Reason: "review activity settled"}, nil
}
