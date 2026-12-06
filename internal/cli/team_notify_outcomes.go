package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const teamGapTTL = 24 * time.Hour
const (
	teamRepoGap     = "repo_route"
	teamPRGap       = "pr_route"
	teamDeliveryGap = "delivery"
)

type teamGapKey struct{ kind, target string }
type teamActiveGap struct {
	supervise.LoopGap
	pr string
}
type teamRetry struct {
	attempts         int
	reason, pr, head string
	since            time.Time
	// A resolved repo retry drains separately from fresh discovery.
	draining bool
	cursor   *flow.PRCursor
}
type teamOutcomes struct {
	gaps    map[teamGapKey]teamActiveGap
	retries map[teamGapKey]teamRetry
	summary string
}

func newTeamOutcomes() *teamOutcomes {
	return &teamOutcomes{gaps: map[teamGapKey]teamActiveGap{}, retries: map[teamGapKey]teamRetry{}}
}

// stage keeps live-read expiry transactional with validation of a path report.
func (s *teamOutcomes) stage() *teamOutcomes {
	return &teamOutcomes{gaps: maps.Clone(s.gaps), retries: maps.Clone(s.retries), summary: s.summary}
}

func (s *teamOutcomes) prune(now time.Time) {
	for key, gap := range s.gaps {
		if !now.Before(gap.ExpiresAt) {
			delete(s.gaps, key)
		}
	}
	for key, retry := range s.retries {
		if !now.Before(retry.since.Add(teamGapTTL)) {
			delete(s.retries, key)
		}
	}
}
func (s *teamOutcomes) begin(now time.Time) { s.prune(now); s.summary = "" }
func (s *teamOutcomes) finish(ctx context.Context, now time.Time) {
	s.prune(now)
	gaps := make([]supervise.LoopGap, 0, len(s.gaps))
	for _, gap := range s.gaps {
		gaps = append(gaps, gap.LoopGap)
	}
	slices.SortFunc(gaps, func(a, b supervise.LoopGap) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		return strings.Compare(a.Target, b.Target)
	})
	reporter := supervise.ReporterFrom(ctx)
	reporter.SetGaps(gaps)
	if s.summary != "" {
		if len(gaps) > 0 {
			s.summary += fmt.Sprintf("; %d gap(s): %s: %s", len(gaps), gaps[0].Target, gaps[0].Reason)
		}
		reporter.Summarize(s.summary)
	}
}
func (s *teamOutcomes) blocked(kind, target string) bool {
	_, ok := s.gaps[teamGapKey{kind, target}]
	return ok
}
func (s *teamOutcomes) gap(now time.Time, kind, target, pr, head, reason string) {
	if !flow.ValidTeamNoticeHead(head) {
		head = ""
	}
	key := teamGapKey{kind, target}
	s.gaps[key] = teamActiveGap{supervise.LoopGap{Kind: kind, Target: target, Reason: reason, Head: head, RecordedAt: now, ExpiresAt: now.Add(teamGapTTL)}, pr}
	delete(s.retries, key)
}
func (s *teamOutcomes) retry(now time.Time, kind, target, pr, head, reason string) {
	key := teamGapKey{kind, target}
	retry := s.retries[key]
	if retry.since.IsZero() {
		retry.since = now
	}
	retry.attempts++
	retry.reason, retry.pr, retry.head = reason, pr, head
	if retry.attempts > maxTeamCarryRounds {
		s.gap(now, kind, target, pr, head, reason)
		return
	}
	s.retries[key] = retry
}

// Only a valid live read can clear a head-scoped gap. Repo gaps have no head.
func (s *teamOutcomes) live(candidate flow.TeamCandidate, pr *github.PullRequest) {
	if pr == nil || pr.Number != candidate.Number || !strings.EqualFold(pr.Repo, candidate.Repo) || !flow.ValidTeamNoticeHead(pr.HeadSHA) ||
		(pr.State != github.PROpen && pr.State != github.PRClosed && pr.State != github.PRMerged) {
		return
	}
	for key, gap := range s.gaps {
		if gap.pr == candidate.PR && gap.Head != "" && gap.Head != pr.HeadSHA {
			delete(s.gaps, key)
		}
	}
}
func (s *teamOutcomes) delivery(report teamDeliveryReport, batch teamNoticeBatch, now time.Time) []string {
	var carry []string
	for _, notice := range batch.Notices {
		key := teamGapKey{teamDeliveryGap, notice.ID}
		switch {
		case report.gaps[notice.ID] != "":
			s.gap(now, teamDeliveryGap, notice.ID, notice.PR, notice.liveHead, report.gaps[notice.ID])
		case report.retries[notice.ID] != "":
			s.retry(now, teamDeliveryGap, notice.ID, notice.PR, notice.liveHead, report.retries[notice.ID])
			if !s.blocked(teamDeliveryGap, notice.ID) {
				carry = append(carry, notice.PR)
			}
		default:
			delete(s.retries, key)
		}
	}
	return mergeTeamCarry(carry)
}
func (s *teamOutcomes) deliveryCarry() []string {
	var keys []string
	for key, retry := range s.retries {
		if key.kind == teamDeliveryGap {
			keys = append(keys, retry.pr)
		}
	}
	return mergeTeamCarry(keys)
}

// pathCarry also retains explicit route retries across transient read skips.
func (s *teamOutcomes) pathCarry() []string {
	var keys []string
	for key, retry := range s.retries {
		if key.kind == teamDeliveryGap || key.kind == teamPRGap {
			keys = append(keys, retry.pr)
		}
	}
	return mergeTeamCarry(keys)
}

func teamCarryConsumed(page flow.TeamCandidates, pr string) bool {
	if page.Exhausted || page.Next != nil {
		return true
	}
	return len(page.Candidates) > 0 && compareTeamPRs(pr, page.Candidates[len(page.Candidates)-1].PR) <= 0
}

func mergeTeamCarry(groups ...[]string) []string {
	var keys []string
	for _, group := range groups {
		keys = append(keys, group...)
	}
	slices.SortFunc(keys, compareTeamPRs)
	return slices.Compact(keys)
}
func boundedTeamCarry(keys []string) []string {
	if len(keys) > 100 {
		return keys[:100]
	}
	return keys
}
