package github

import "github.com/jystringfellow/metronome/internal/flow"

func ReviewActivityComplete(snap *Snapshot, read *ActivityRead) (HumanReviewResult, error) {
	switch {
	case snap == nil || snap.State != PROpen:
		return unknown("PR is not open"), nil
	case read == nil:
		return unknown("review activity unavailable"), nil
	case read.Err != nil:
		return unknown("review activity unavailable"), read.Err
	case read.Activity == nil:
		return unknown("review activity unavailable"), nil
	case read.Activity.HeadSHA != "" && read.Activity.HeadSHA != snap.HeadSHA:
		return unknown("review activity is not for the current head"), nil
	case read.stage == readFirst || read.Truncated || read.Activity.Truncated || len(read.Activity.Gaps) > 0:
		return unknown("review activity incomplete"), nil
	case read.Activity.Viewer == "":
		return unknown("viewer unknown"), nil
	case read.Activity.HeadSHA == "" || snap.HeadSHA == "":
		return unknown("review activity is not for the current head"), nil
	}
	return HumanReviewResult{Readiness: ReadinessReady}, nil
}

func ReviewSettled(settings flow.ReviewSettings, sl flow.Slice, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error)) (HumanReviewResult, error) {
	if complete, err := ReviewActivityComplete(snap, read); complete.Readiness != ReadinessReady {
		return complete, err
	}
	if read.capturedStage != readNone && !read.captured {
		return unknown("command capture failed"), nil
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
				hasCommand, err := holdsFixCommand(thread, settings, sl, snap, activity, canWrite, canAnswer)
				if err != nil {
					return unknown("review permission unavailable"), err
				}
				if hasCommand {
					break
				}
				return reviewNotReady("a trusted review thread is unanswered"), nil
			}
		}
	}
	return HumanReviewResult{Readiness: ReadinessReady, Reason: "review activity settled"}, nil
}

func holdsFixCommand(thread Thread, settings flow.ReviewSettings, sl flow.Slice, snap *Snapshot, activity *Activity, canWrite func(string) (bool, error), canAnswer func(Comment) bool) (bool, error) {
	for _, command := range sl.ReviewCommands {
		if command.Kind == "thread" && command.EntryID == thread.ID && command.CarriedBy == "" &&
			command.Repo == snap.Repo && command.Number == snap.Number {
			return true, nil
		}
	}
	for _, comment := range thread.Comments {
		matched, _ := commandBody(comment.Body, settings.Command)
		if !matched || canAnswer(comment) {
			continue
		}
		counted, err := Counted(comment, settings, sl, activity, canWrite)
		if counted || err != nil {
			return counted, err
		}
	}
	return false, nil
}
