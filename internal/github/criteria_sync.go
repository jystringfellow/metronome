package github

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

const criteriaMarker = "<!-- metronome:criteria-revision"

func criteriaRevisionMarker(slice string, revision int64) string {
	return fmt.Sprintf("%s %s %d -->", criteriaMarker, slice, revision)
}
func escapeMarkers(text string) string {
	return strings.NewReplacer(replyMarker, "&lt;!-- metronome:reply", criteriaMarker, "&lt;!-- metronome:criteria-revision", statusMarker, "&lt;!-- metronome:review-status -->").Replace(text)
}
func hasCriteriaMarker(body, marker string) bool {
	return strings.HasSuffix(body, "\n\n"+marker) && strings.Count(body, criteriaMarker) == 1
}

// Bound escaped source text before adding dynamic fences. Together with the bounded
// CriteriaSection this keeps even legacy events below GitHub's comment limit.
func criteriaRevisionComment(sliceID string, entry flow.PendingCriteriaSync) string {
	body := fmt.Sprintf("Acceptance criteria revised to revision %d.\n\nActor (quoted):\n%sReason (quoted):\n%s%s",
		entry.Revision, QuotePRText(capCriteriaText(CleanPRText(entry.Actor), 256)),
		QuotePRText(capCriteriaText(CleanPRText(entry.Reason), 4000)), CriteriaSection(entry.Criteria, entry.Revision))
	return signedReply(body, "", criteriaRevisionMarker(sliceID, entry.Revision))
}

func (p Poller) syncCriteria(ctx context.Context, sl flow.Slice, snap *Snapshot, read *ActivityRead, res *PollResult) flow.Slice {
	if len(sl.PendingCriteriaSync) == 0 || snap == nil || snap.State != PROpen || !sl.MatchesPR(snap.Repo, snap.Number) {
		return sl
	}
	deferError := func(err error) { res.Errors = append(res.Errors, fmt.Sprintf("%s criteria sync: %v", sl.ID, err)) }
	if p.Reviews == nil {
		deferError(fmt.Errorf("review activity unavailable"))
		return sl
	}
	read.pinHold(sl)
	p.readActivity(ctx, snap, read, readFull)
	if read.Truncated || read.Err != nil || read.Activity == nil || read.Activity.Viewer == "" {
		res.Notes = append(res.Notes, sl.ID+": incomplete GitHub activity; criteria sync deferred")
		return sl
	}
	current, _, err := p.freshSlice(ctx, res, sl.ID)
	if err != nil {
		deferError(err)
		return sl
	}
	if !current.MatchesPR(snap.Repo, snap.Number) || current.Status == flow.SliceMerged || len(current.PendingCriteriaSync) == 0 {
		return sl
	}
	sl = current
	pending := slices.Clone(sl.PendingCriteriaSync)
	latest := pending[len(pending)-1]
	if latest.Repo != snap.Repo || latest.Number != snap.Number {
		return sl
	}
	editor := p.BodyEditor
	if editor == nil {
		editor, _ = p.Source.(PRBodyEditor)
	}
	bodySynced := false
	bodyFailed := false
	staleBody := false
	if sl.Adopted == nil {
		// A body failure must not suppress the revision notice. Keep it pending
		// until the body phase succeeds, reusing the comment on each retry.
		bodyReady := func() bool {
			if editor == nil {
				deferError(fmt.Errorf("PR body editor unavailable"))
				return false
			}
			body, err := editor.PRBody(ctx, snap.Repo, snap.Number)
			if err != nil {
				deferError(err)
				return false
			}
			updated, recognized := body, false
			// Match any known generated revision, including a body written before a failed acknowledgement.
			for _, h := range sl.CriteriaHistory {
				if updated, recognized = RewriteCriteria(body, sl.ID, h.PreviousCriteria, h.PreviousRevision, latest.Criteria, latest.Revision); recognized {
					break
				}
				if updated, recognized = RewriteCriteria(body, sl.ID, h.Criteria, h.Revision, latest.Criteria, latest.Revision); recognized {
					break
				}
			}
			if recognized {
				fresh, _, err := p.freshSlice(ctx, res, sl.ID)
				if err != nil {
					deferError(err)
					return false
				}
				if !fresh.MatchesPR(snap.Repo, snap.Number) || fresh.CriteriaRevision != sl.CriteriaRevision || fresh.Status == flow.SliceMerged {
					staleBody = true
					return false
				}
				if updated != body {
					if err := editor.UpdatePRBody(ctx, snap.Repo, snap.Number, updated); err != nil {
						deferError(err)
						return false
					}
				}
				bodySynced = true
			}
			return true
		}
		bodyFailed = !bodyReady()
	}
	if staleBody {
		return sl
	}
	for _, entry := range pending {
		if entry.Repo != snap.Repo || entry.Number != snap.Number {
			continue
		}
		marker := criteriaRevisionMarker(sl.ID, entry.Revision)
		commentID := ""
		for _, c := range read.Activity.Conversation {
			if isViewer(c.Author, read.Activity.Viewer) && hasCriteriaMarker(c.Body, marker) {
				commentID = c.ID
				break
			}
		}
		if commentID == "" {
			fresh, _, err := p.freshSlice(ctx, res, sl.ID)
			if err != nil {
				deferError(err)
				return sl
			}
			if !fresh.MatchesPR(entry.Repo, entry.Number) || !slices.ContainsFunc(fresh.PendingCriteriaSync, func(v flow.PendingCriteriaSync) bool { return v.Revision == entry.Revision }) {
				return sl
			}
			commentID, err = p.Reviews.CommentOnPR(ctx, entry.Repo, entry.Number, criteriaRevisionComment(sl.ID, entry))
			if err != nil || commentID == "" {
				if err == nil {
					err = fmt.Errorf("missing criteria comment ID")
				}
				deferError(err)
				return sl
			}
			read.Activity.Conversation = append(read.Activity.Conversation, Comment{ID: commentID, Author: Author{Login: read.Activity.Viewer}, Body: "\n\n" + marker})
		}
		sl.CriteriaSyncComments = append(sl.CriteriaSyncComments, commentID)
		if bodyFailed {
			continue
		}
		req := flow.CriteriaPRSyncedRequest{SliceID: sl.ID, Repo: entry.Repo, Number: entry.Number, Revision: entry.Revision, CommentID: commentID, BodySynced: bodySynced && entry.Revision == latest.Revision}
		var out flow.Result
		if err := p.trackerPost(ctx, "/v1/github/criteria-synced", "", req, &out, res); err != nil {
			deferError(err)
			return sl
		}
	}
	fresh, _, err := p.freshSlice(ctx, res, sl.ID)
	if err != nil {
		deferError(err)
		return sl
	}
	return fresh
}
