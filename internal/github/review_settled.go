package github

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

var errThreadTimestamp = errors.New("review thread comment timestamp unavailable")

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

func ReviewSettled(settings flow.ReviewSettings, sl flow.Slice, owner string, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error)) (HumanReviewResult, error) {
	return reviewSettled(settings, sl, owner, snap, read, canWrite, false)
}

// ReviewEntrySettled allows pending top-level command rework to answer older threads.
// Merge readiness must continue to use ReviewSettled.
func ReviewEntrySettled(settings flow.ReviewSettings, sl flow.Slice, owner string, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error)) (HumanReviewResult, error) {
	return reviewSettled(settings, sl, owner, snap, read, canWrite, true)
}

func reviewSettled(settings flow.ReviewSettings, sl flow.Slice, owner string, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error), allowTopLevelFix bool) (HumanReviewResult, error) {
	if complete, err := ReviewActivityComplete(snap, read); complete.Readiness != ReadinessReady {
		return complete, err
	}
	if read.capturedStage != readNone && !read.captured {
		return unknown("command capture failed"), nil
	}
	for _, pending := range sl.PendingReplies {
		if pending.Head != "" && pending.Repo == snap.Repo && pending.Number == snap.Number {
			return reviewNotReady(flow.ReviewPendingReason), nil
		}
	}
	var command time.Time
	var checked bool
	var remaining []flow.HeldThread
	for _, thread := range read.Activity.Threads {
		opener, err := unansweredOpener(thread, settings, sl, owner, snap, read.Activity, canWrite)
		if err != nil {
			if errors.Is(err, errThreadTimestamp) {
				return unknown("review activity incomplete"), err
			}
			return unknown("review permission unavailable"), err
		}
		if opener != nil {
			if !allowTopLevelFix {
				return reviewNotReady(flow.ReviewThreadsReason), nil
			}
			if !checked {
				command, err = latestTopLevelFixCommand(settings, sl, snap, read.Activity, canWrite)
				if err != nil {
					return unknown("review permission unavailable"), err
				}
				checked = true
			}
			if command.IsZero() {
				return reviewNotReady(flow.ReviewThreadsReason), nil
			}
			if !threadCovered(thread, command) {
				remaining = append(remaining, heldThread(thread, opener))
			}
		}
	}
	if len(remaining) > 0 {
		return reviewNotReady(flow.ReviewThreadsAfterCommandReason(remaining)), nil
	}
	return HumanReviewResult{Readiness: ReadinessReady, Reason: "review activity settled"}, nil
}

func UnansweredThreads(settings flow.ReviewSettings, sl flow.Slice, owner string, snap *Snapshot, read *ActivityRead, canWrite func(string) (bool, error)) ([]flow.HeldThread, error) {
	var threads []flow.HeldThread
	var command time.Time
	var checked bool
	for _, thread := range read.Activity.Threads {
		opener, err := unansweredOpener(thread, settings, sl, owner, snap, read.Activity, canWrite)
		if err != nil {
			return nil, err
		}
		if opener != nil {
			if !checked {
				command, err = latestTopLevelFixCommand(settings, sl, snap, read.Activity, canWrite)
				if err != nil {
					return nil, err
				}
				checked = true
			}
			if !threadCovered(thread, command) {
				threads = append(threads, heldThread(thread, opener))
			}
		}
	}
	return threads, nil
}

func unansweredOpener(thread Thread, settings flow.ReviewSettings, sl flow.Slice, owner string, snap *Snapshot, activity *Activity, canWrite func(string) (bool, error)) (*Comment, error) {
	if thread.Resolved || len(thread.Comments) == 0 {
		return nil, nil
	}
	author := flow.NormalizeBotLogin(activity.Author.Login)
	canAnswer := func(comment Comment) bool {
		return isViewer(comment.Author, activity.Viewer) ||
			(author != "" && author != "ghost" && author == flow.NormalizeBotLogin(comment.Author.Login))
	}
	isOwner := func(author Author) bool {
		login := strings.ToLower(author.Login)
		return author.Person && !author.Bot && login != "" && login != "ghost" &&
			!strings.HasSuffix(login, "[bot]") && strings.EqualFold(login, owner)
	}
	// Missing times cannot establish the opener or whether a later reply answers it.
	// Validate before ordering or trust checks so an untrusted reply cannot hide it.
	for _, comment := range thread.Comments {
		if comment.CreatedAt.IsZero() {
			return nil, errThreadTimestamp
		}
	}
	first := thread.Comments[0].CreatedAt
	for _, comment := range thread.Comments {
		if comment.CreatedAt.Before(first) {
			first = comment.CreatedAt
		}
	}
	for _, comment := range thread.Comments {
		if comment.CreatedAt.After(first) && canAnswer(comment) {
			return nil, nil
		}
	}
	for _, opener := range thread.Comments {
		if !opener.CreatedAt.Equal(first) || canAnswer(opener) {
			continue
		}
		counted, err := Counted(opener, settings, sl, activity, canWrite)
		if err != nil {
			return nil, err
		}
		if !counted {
			continue
		}
		hasCommand, err := holdsFixCommand(thread, settings, sl, snap, activity, canWrite, canAnswer)
		if hasCommand || err != nil {
			return nil, err
		}
		for _, reply := range thread.Comments {
			if !reply.CreatedAt.After(first) || !isOwner(reply.Author) {
				continue
			}
			counted, err := Counted(reply, settings, sl, activity, canWrite)
			if counted || err != nil {
				return nil, err
			}
		}
		return &opener, nil
	}
	return nil, nil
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

func heldThread(thread Thread, opener *Comment) flow.HeldThread {
	return flow.HeldThread{ID: thread.ID, URL: opener.URL, Path: thread.Path, Line: thread.Line}
}

func threadCovered(thread Thread, command time.Time) bool {
	if command.IsZero() || len(thread.Comments) == 0 {
		return false
	}
	for _, comment := range thread.Comments {
		if comment.CreatedAt.IsZero() || !comment.CreatedAt.Before(command) {
			return false
		}
	}
	return true
}

func latestTopLevelFixCommand(settings flow.ReviewSettings, sl flow.Slice, snap *Snapshot, activity *Activity, canWrite func(string) (bool, error)) (time.Time, error) {
	if settings.Command == "" {
		return time.Time{}, nil
	}
	var latest time.Time
	excluded := map[string]bool{}
	for _, command := range sl.ReviewCommands {
		if command.Repo != snap.Repo || command.Number != snap.Number {
			continue
		}
		excluded[command.CommandID] = true
		if command.CarriedBy != "" {
			excluded[command.EntryID] = true
			continue
		}
		// Capture established eligibility. Pending records survive later lifecycle floors.
		if (command.Kind == "conversation" || command.Kind == "review") &&
			!slices.Contains(sl.ReviewHandled, command.CommandID) && !slices.Contains(sl.ReviewHandled, command.EntryID) &&
			!reviewAlreadyActedOn(sl, command.CommandID) && command.CreatedAt.After(latest) {
			latest = command.CreatedAt
		}
	}
	floor := sl.ReworkAt
	if sl.MatchesPR(snap.Repo, snap.Number) {
		_, floor, _ = reviewTriggerFloor(sl)
	}
	consider := func(comment Comment) error {
		matched, _ := commandBody(comment.Body, settings.Command)
		if !matched || excluded[comment.ID] || slices.Contains(sl.ReviewHandled, comment.ID) ||
			reviewAlreadyActedOn(sl, comment.ID) || (sl.CommandTracking != nil && slices.Contains(sl.CommandTracking.Seen, comment.ID)) ||
			!comment.CreatedAt.After(sl.ReworkAt) || !comment.CreatedAt.After(floor) {
			return nil
		}
		counted, err := Counted(comment, settings, sl, activity, canWrite)
		if err != nil {
			return err
		}
		if counted && comment.CreatedAt.After(latest) {
			latest = comment.CreatedAt
		}
		return nil
	}
	for _, comment := range activity.Conversation {
		if err := consider(comment); err != nil {
			return time.Time{}, err
		}
	}
	for _, review := range activity.ReviewBodies {
		if err := consider(review.Comment); err != nil {
			return time.Time{}, err
		}
	}
	return latest, nil
}
