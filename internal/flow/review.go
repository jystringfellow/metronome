package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	EvReviewRepliesSubmitted = "review_replies_submitted"
	EvReviewRepliesPosted    = "review_replies_posted"
	EvWorkstreamReviewSet    = "workstream_review_set"
	EvReviewReworkRequested  = "review_rework_requested"
	EvReviewCommandsTracked  = "review_commands_tracked"
	EvReviewCommandRecorded  = "review_command_recorded"
	EvFeedbackAnyTimeEnabled = "feedback_any_time_enabled"
	ResumeReviewCommand      = "review_command"
	ResumeReviewComments     = "review_comments"
	ResumeReviewTriage       = "review_triage"
	ReviewPageLimit          = 100
	ReviewOverflowLimit      = 100
	ReviewOverflowTextRunes  = 1000
)

const (
	UnreportedReplyReason = "the run did not report on this comment"
	MissingReplyReason    = "the run did not give a reason"
)

func EffectiveReviewReply(reply ReviewReply, sameHead bool) ReviewReply {
	if !sameHead {
		return reply
	}
	if reply.Addressed && strings.TrimSpace(reply.Note) != "" {
		return reply
	}
	reason := strings.TrimSpace(reply.Reason)
	if reply.Addressed || reason == "" || reason == UnreportedReplyReason || reason == MissingReplyReason {
		reply.Reason = "run pushed no new commit"
	}
	reply.Addressed = false
	return reply
}

func (pending PendingReplies) AllEffectivelyAddressed() bool {
	for _, reply := range pending.Replies {
		if !EffectiveReviewReply(reply, pending.Head == pending.StartHead).Addressed {
			return false
		}
	}
	return true
}

func NormalizeGitHubLogin(login string) (string, error) {
	if login == "" {
		return "", nil
	}
	normalized := NormalizeBotLogin(login)
	if len(normalized) > 39 || !loginPattern.MatchString(normalized) {
		return "", fail(CodeInvalid, "github_login must be a GitHub login")
	}
	return normalized, nil
}

func (sl *Slice) hasReviewerLogin(login string) bool {
	matches := func(author string) bool { return login == NormalizeBotLogin(author) }
	for _, author := range append(slices.Clone(sl.Approvers), sl.ReworkBy, sl.ChangesRequestedBy) {
		if matches(author) {
			return true
		}
	}
	commentsMatch := func(comments []ReviewComment) bool {
		for _, comment := range comments {
			if matches(comment.Author) {
				return true
			}
		}
		return false
	}
	if commentsMatch(sl.ReviewComments) || commentsMatch(sl.ReviewOverflow) {
		return true
	}
	for _, pending := range sl.PendingReplies {
		if commentsMatch(pending.Comments) {
			return true
		}
	}
	for _, command := range sl.ReviewCommands {
		if matches(command.Author) {
			return true
		}
	}
	return false
}

type ReviewReply struct {
	Comment   string `json:"comment"`
	Addressed bool   `json:"addressed"`
	Note      string `json:"note,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type ReviewScope struct {
	RunWindows                  []RunWindow
	Repo, HeadSHA, SliceID      string
	Number                      int
	Cutoff, FirstSeenAt         time.Time
	Approvers, Handled, Replies []string
	Owned, Stored               []string
	Settings                    ReviewSettings
	Live                        bool
}

func (h SliceHistory) ReviewScope() (ReviewScope, bool) {
	if h.reviewScope == nil {
		return ReviewScope{}, false
	}
	scope := *h.reviewScope
	scope.RunWindows = slices.Clone(scope.RunWindows)
	scope.Approvers = slices.Clone(scope.Approvers)
	scope.Handled = slices.Clone(scope.Handled)
	scope.Replies = slices.Clone(scope.Replies)
	scope.Owned = slices.Clone(scope.Owned)
	scope.Stored = slices.Clone(scope.Stored)
	scope.Settings = scope.Settings.clone()
	return scope, true
}

type LiveReplies struct {
	Repo    string
	Number  int
	Entries []ReviewComment
}

type PendingReplies struct {
	RunID     string          `json:"run_id"`
	Repo      string          `json:"repo,omitempty"`
	Number    int             `json:"number,omitempty"`
	StartHead string          `json:"start_head"`
	Head      string          `json:"head"`
	Replies   []ReviewReply   `json:"replies"`
	Comments  []ReviewComment `json:"comments"`
	Footer    string          `json:"footer,omitempty"`
}
type reviewRepliesSubmitted struct {
	SliceID string `json:"slice_id"`
	PendingReplies
}
type ReviewRepliesRequest struct {
	SliceID string   `json:"slice_id"`
	RunID   string   `json:"run_id"`
	Replied []string `json:"replied"`
	Posted  []string `json:"posted"`
}

func ValidateReplyShape(replies []ReviewReply) error {
	seen := map[string]bool{}
	for _, reply := range replies {
		if reply.Comment == "" || seen[reply.Comment] {
			return fail(CodeInvalid, "missing or duplicate reply comment ID")
		}
		seen[reply.Comment] = true
	}
	return nil
}

func ValidateReplyIDs(replies []ReviewReply, pages ...[]ReviewComment) error {
	if err := ValidateReplyShape(replies); err != nil {
		return err
	}
	known := map[string]bool{}
	for _, page := range pages {
		for _, comment := range page {
			known[comment.ID] = true
		}
	}
	var unknown []string
	count := 0
	for _, reply := range replies {
		if !known[reply.Comment] {
			count++
			if len(unknown) < 20 {
				end := 0
				for end < len(reply.Comment) {
					_, size := utf8.DecodeRuneInString(reply.Comment[end:])
					if len(strconv.Quote(reply.Comment[:end+size])) > 100 {
						break
					}
					end += size
				}
				unknown = append(unknown, strconv.Quote(reply.Comment[:end]))
			}
		}
	}
	if count != 0 {
		message := strings.Join(unknown, ", ")
		if count > len(unknown) {
			message += " and " + strconv.Itoa(count-len(unknown)) + " more"
		}
		return fail(CodeInvalid, "reply does not name a brief comment: %s", message)
	}
	return nil
}

func ValidateReplyNotes(replies []ReviewReply) error {
	for _, reply := range replies {
		for _, text := range []string{reply.Note, reply.Reason} {
			if len(text) > 500 || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
				return fail(CodeInvalid, "reply note and reason must be single-line text of at most 500 bytes")
			}
		}
	}
	return nil
}
func (e *Engine) ReviewRepliesPosted(ctx context.Context, actor, requestID string, req ReviewRepliesRequest) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl := d.s.Slices[req.SliceID]
		if sl == nil {
			return errUnknown("slice", req.SliceID)
		}
		for _, pending := range sl.PendingReplies {
			if pending.RunID != req.RunID {
				continue
			}
			if pending.Head == "" {
				return fail(CodeConflict, "no recorded submitted head")
			}
			if len(req.Replied) != len(pending.Comments) {
				return fail(CodeInvalid, "replies must cover all brief comments")
			}
			posted := map[string]bool{}
			for _, id := range req.Posted {
				if id == "" || posted[id] {
					return fail(CodeInvalid, "missing or duplicate posted reply ID")
				}
				posted[id] = true
			}
			for _, comment := range pending.Comments {
				if !slices.Contains(req.Replied, comment.ID) {
					return fail(CodeInvalid, "missing reply for %s", comment.ID)
				}
			}
			if sl.keptApproval.Standing && !pending.AllEffectivelyAddressed() {
				d.withdrawApproval(sl, sl.PR.HeadSHA)
			}
			d.emit(EvReviewRepliesPosted, req)
			return nil
		}
		return fail(CodeConflict, "no pending replies for run %s", req.RunID)
	})
}

const (
	ReadyRequiresChecks           = "checks"
	ReadyRequiresCompleteActivity = "complete_activity"
	ReadyRequiresNoOpenThreads    = "no_open_threads"
)

const (
	PromoteDraftsOff         = "off"
	PromoteDraftsChecksGreen = "checks_green"
)

type ReviewSettings struct {
	ReadyRequires              string   `json:"ready_requires,omitempty"`
	PromoteDrafts              string   `json:"promote_drafts"`
	ChangesRequested           bool     `json:"changes_requested"`
	ApprovalCoversBotSummaries bool     `json:"approval_covers_bot_summaries,omitempty"`
	Command                    string   `json:"command"`
	QuietSeconds               int      `json:"quiet_seconds"`
	HoldAskAfterSeconds        int      `json:"hold_ask_after_seconds"`
	Trust                      string   `json:"trust"`
	Logins                     []string `json:"logins,omitempty"`
	TrustedBots                []string `json:"trusted_bots"`
	RequiredAIReviewers        []string `json:"required_ai_reviewers"`
	FallbackApprovers          []string `json:"fallback_approvers"`
	ApprovalChecks             []string `json:"approval_checks,omitempty"`
	ReplyFooter                string   `json:"reply_footer"`
	PRFooter                   string   `json:"pr_footer"`

	AIReviewerAliases map[string][]string `json:"ai_reviewer_aliases,omitempty"`
}

func DefaultReviewSettings() ReviewSettings {
	return ReviewSettings{ReadyRequires: ReadyRequiresChecks, PromoteDrafts: PromoteDraftsOff, ChangesRequested: true, Command: "/metronome fix", QuietSeconds: 600, HoldAskAfterSeconds: 1800, Trust: "auto", TrustedBots: []string{}, RequiredAIReviewers: []string{}, FallbackApprovers: []string{}}
}

func NormalizeBotLogin(login string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(login)), "[bot]")
}

func (s ReviewSettings) CanApprove(login string) bool {
	_, required := s.RequiredAIReviewerFor(login)
	return !required && !slices.Contains(s.TrustedBots, NormalizeBotLogin(login))
}

func (s ReviewSettings) RequiredAIReviewerFor(login string) (string, bool) {
	login = NormalizeBotLogin(login)
	if slices.Contains(s.RequiredAIReviewers, login) {
		return login, true
	}
	for _, reviewer := range s.RequiredAIReviewers {
		if slices.Contains(s.AIReviewerAliases[reviewer], login) {
			return reviewer, true
		}
	}
	return "", false
}

func (s ReviewSettings) RequiredAIReviewerLogins(reviewer string) []string {
	reviewer = NormalizeBotLogin(reviewer)
	logins := []string{reviewer}
	for _, alias := range s.AIReviewerAliases[reviewer] {
		if !slices.Contains(s.RequiredAIReviewers, alias) {
			logins = append(logins, alias)
		}
	}
	return logins
}

func AIReviewerAliasesEqual(a, b map[string][]string) bool {
	return maps.EqualFunc(a, b, slices.Equal[[]string])
}

func cloneAIReviewerAliases(aliases map[string][]string) map[string][]string {
	result := maps.Clone(aliases)
	for reviewer, logins := range result {
		result[reviewer] = slices.Clone(logins)
	}
	return result
}

func (ws Workstream) ReviewSettings() ReviewSettings {
	return resolveSettings(reviewFields, DefaultReviewSettings(), ws.settingDefaults().Review, ws.OwnReview).clone()
}

func (settings ReviewSettings) clone() ReviewSettings {
	settings.Logins = slices.Clone(settings.Logins)
	settings.TrustedBots = slices.Clone(settings.TrustedBots)
	settings.RequiredAIReviewers = slices.Clone(settings.RequiredAIReviewers)
	settings.AIReviewerAliases = cloneAIReviewerAliases(settings.AIReviewerAliases)
	settings.FallbackApprovers = slices.Clone(settings.FallbackApprovers)
	settings.ApprovalChecks = slices.Clone(settings.ApprovalChecks)
	return settings
}

type ReplyFooter string

func (footer *ReplyFooter) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return fail(CodeInvalid, "invalid reply footer")
	}
	return json.Unmarshal(data, (*string)(footer))
}

type PartialReviewSettings struct {
	ReadyRequires              *string      `json:"ready_requires,omitempty"`
	PromoteDrafts              *string      `json:"promote_drafts,omitempty"`
	ChangesRequested           *bool        `json:"changes_requested,omitempty"`
	ApprovalCoversBotSummaries *bool        `json:"approval_covers_bot_summaries,omitempty"`
	Command                    *string      `json:"command,omitempty"`
	QuietSeconds               *int         `json:"quiet_seconds,omitempty"`
	HoldAskAfterSeconds        *int         `json:"hold_ask_after_seconds,omitempty"`
	Trust                      *string      `json:"trust,omitempty"`
	Logins                     *[]string    `json:"logins,omitempty"`
	TrustedBots                *[]string    `json:"trusted_bots,omitempty"`
	RequiredAIReviewers        *[]string    `json:"required_ai_reviewers,omitempty"`
	FallbackApprovers          *[]string    `json:"fallback_approvers,omitempty"`
	ApprovalChecks             *[]string    `json:"approval_checks,omitempty"`
	ReplyFooter                *ReplyFooter `json:"reply_footer,omitempty"`
	PRFooter                   *ReplyFooter `json:"pr_footer,omitempty"`

	AIReviewerAliases *map[string][]string `json:"ai_reviewer_aliases,omitempty"`
}

func validFooter(footer string) bool {
	invalidFooterCharacter := func(char rune) bool {
		return (unicode.IsControl(char) && char != '\n') || unicode.Is(unicode.Cf, char)
	}
	if len(footer) > 1000 || !utf8.ValidString(footer) || strings.TrimSpace(footer) != footer || strings.ContainsFunc(footer, invalidFooterCharacter) || strings.Contains(footer, "<!--") || strings.Contains(footer, "-->") {
		return false
	}
	for _, line := range strings.Split(footer, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			return false
		}
	}
	return true
}

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)

func normalizeLogins(values []string, bots bool, issues *validation.Issues, indexed bool) []string {
	result := []string{}
	for index, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if bots {
			value = strings.TrimSuffix(value, "[bot]")
		}
		if len(value) > 39 || !loginPattern.MatchString(value) {
			field := ""
			if indexed {
				field = validation.Path("", index)
			}
			if issues.Add(field, fail(CodeInvalid, "invalid GitHub login %q", value), "invalid GitHub login") {
				return nil
			}
			continue
		}
		result = append(result, value)
	}
	slices.Sort(result)
	return slices.Compact(result)
}

func normalizeAIReviewerAliases(values map[string][]string, issues *validation.Issues) map[string][]string {
	result, owner := map[string][]string{}, map[string]string{}
	invalid := func(path, format string, args ...any) bool {
		return issues.Add(path, fail(CodeInvalid, format, args...), "invalid AI reviewer alias")
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		reviewer := normalizeLogins([]string{key}, true, issues.Scope(key, ""), false)
		aliases := normalizeLogins(values[key], true, issues.Scope(key, ""), true)
		if issues.Stopped() || len(reviewer) == 0 {
			continue
		}
		key = reviewer[0]
		if _, ok := result[key]; ok && invalid(key, "AI reviewer %q is listed twice", key) {
			return nil
		}
		if len(aliases) == 0 && invalid(key, "AI reviewer %q has no alias logins", key) {
			return nil
		}
		for _, alias := range aliases {
			if alias == key && invalid(key, "alias %q equals its AI reviewer login", alias) {
				return nil
			}
			if previous, ok := owner[alias]; ok && invalid(key, "alias %q is listed under AI reviewers %q and %q", alias, previous, key) {
				return nil
			}
			owner[alias] = key
		}
		result[key] = aliases
	}
	for _, alias := range slices.Sorted(maps.Keys(owner)) {
		if _, ok := result[alias]; ok && invalid(owner[alias], "alias %q of AI reviewer %q is itself an AI reviewer", alias, owner[alias]) {
			return nil
		}
	}
	if issues.Stopped() || len(result) == 0 {
		return nil
	}
	return result
}

func normalizeIdentities(values []string, issues *validation.Issues) []string {
	result := []string{}
	for index, value := range values {
		if !ValidActor(value) || !ValidIdentity(value) {
			if issues.Add(validation.Path("", index), fail(CodeInvalid, "invalid fallback approver %q", value), "invalid fallback approver") {
				return nil
			}
			continue
		}
		result = append(result, value)
	}
	slices.Sort(result)
	return slices.Compact(result)
}

const (
	MaxApprovalChecks      = 20
	MaxApprovalCheckLength = 255
)

func normalizeApprovalChecks(values []string, issues *validation.Issues) []string {
	if len(values) > MaxApprovalChecks {
		issues.Add("", fail(CodeInvalid, "at most %d approval checks", MaxApprovalChecks))
		return nil
	}
	invalidCharacter := func(char rune) bool { return unicode.IsControl(char) || unicode.Is(unicode.Cf, char) }
	result := []string{}
	for index, value := range values {
		var err error
		switch {
		case strings.TrimSpace(value) == "":
			err = fail(CodeInvalid, "approval check must not be empty")
		case len(value) > MaxApprovalCheckLength:
			err = fail(CodeInvalid, "approval check is longer than %d bytes", MaxApprovalCheckLength)
		case !utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.ContainsFunc(value, invalidCharacter):
			err = fail(CodeInvalid, "invalid approval check %q", value)
		case slices.Contains(result, value):
			err = fail(CodeInvalid, "approval check %q is listed twice", value)
		}
		if err != nil {
			if issues.Add(validation.Path("", index), err, "invalid approval check") {
				return nil
			}
			continue
		}
		result = append(result, value)
	}
	return result
}

func (p PartialReviewSettings) Merge(settings ReviewSettings) (ReviewSettings, error) {
	issues := &validation.Issues{}
	result := p.MergeWith(settings, issues, "")
	return result, issues.First()
}

func (p PartialReviewSettings) MergeWith(settings ReviewSettings, issues *validation.Issues, path string) ReviewSettings {
	if p.ReadyRequires != nil {
		switch *p.ReadyRequires {
		case ReadyRequiresChecks, ReadyRequiresCompleteActivity, ReadyRequiresNoOpenThreads:
			settings.ReadyRequires = *p.ReadyRequires
		default:
			if issues.Add(validation.Path(path, "ready_requires"), fail(CodeInvalid, "review ready_requires must be checks, complete_activity or no_open_threads")) {
				return settings
			}
		}
	}
	if p.PromoteDrafts != nil {
		switch *p.PromoteDrafts {
		case PromoteDraftsOff, PromoteDraftsChecksGreen:
			settings.PromoteDrafts = *p.PromoteDrafts
		default:
			if issues.Add(validation.Path(path, "promote_drafts"), fail(CodeInvalid, "review promote_drafts must be off or checks_green")) {
				return settings
			}
		}
	}
	if p.ChangesRequested != nil {
		settings.ChangesRequested = *p.ChangesRequested
	}
	if p.ApprovalCoversBotSummaries != nil {
		settings.ApprovalCoversBotSummaries = *p.ApprovalCoversBotSummaries
	}
	if p.Command != nil {
		settings.Command = *p.Command
	}
	if p.QuietSeconds != nil {
		settings.QuietSeconds = *p.QuietSeconds
	}
	if p.HoldAskAfterSeconds != nil {
		settings.HoldAskAfterSeconds = *p.HoldAskAfterSeconds
	}
	if p.Trust != nil {
		settings.Trust = *p.Trust
		settings.Logins = nil
		switch settings.Trust {
		case "auto", "all", "write", "approvers":
		case "logins":
			if p.Logins == nil {
				if issues.Add(validation.Path(path, "trust"), fail(CodeInvalid, "trust logins requires a login list")) {
					return settings
				}
			}
		default:
			logins := normalizeLogins(strings.Split(settings.Trust, ","), false, issues.Scope(validation.Path(path, "trust"), ""), false)
			if issues.Stopped() {
				return settings
			}
			settings.Trust = "logins"
			settings.Logins = logins
		}
	}
	if p.Logins != nil {
		if p.Trust != nil && *p.Trust != "logins" {
			if issues.Add(validation.Path(path, "trust"), fail(CodeInvalid, "login list cannot be combined with a trust mode")) {
				return settings
			}
		}
		logins := normalizeLogins(*p.Logins, false, issues.Scope(validation.Path(path, "trust"), ""), true)
		if issues.Stopped() {
			return settings
		}
		if len(*p.Logins) == 0 {
			if issues.Add(validation.Path(path, "trust"), fail(CodeInvalid, "empty trust login list")) {
				return settings
			}
		}
		settings.Trust, settings.Logins = "logins", logins
	}
	if p.TrustedBots != nil {
		bots := normalizeLogins(*p.TrustedBots, true, issues.Scope(validation.Path(path, "trusted_bots"), ""), true)
		if issues.Stopped() {
			return settings
		}
		settings.TrustedBots = bots
	}
	if p.RequiredAIReviewers != nil {
		reviewers := normalizeLogins(*p.RequiredAIReviewers, true, issues.Scope(validation.Path(path, "required_ai_reviewers"), ""), true)
		if issues.Stopped() {
			return settings
		}
		settings.RequiredAIReviewers = reviewers
	}
	if p.AIReviewerAliases != nil {
		aliases := normalizeAIReviewerAliases(*p.AIReviewerAliases, issues.Scope(validation.Path(path, "ai_reviewer_aliases"), ""))
		if issues.Stopped() {
			return settings
		}
		settings.AIReviewerAliases = aliases
	}
	if p.FallbackApprovers != nil {
		approvers := normalizeIdentities(*p.FallbackApprovers, issues.Scope(validation.Path(path, "fallback_approvers"), ""))
		if issues.Stopped() {
			return settings
		}
		settings.FallbackApprovers = approvers
	}
	if p.ApprovalChecks != nil {
		checks := normalizeApprovalChecks(*p.ApprovalChecks, issues.Scope(validation.Path(path, "approval_checks"), ""))
		if issues.Stopped() {
			return settings
		}
		settings.ApprovalChecks = checks
	}
	if p.ReplyFooter != nil {
		settings.ReplyFooter = string(*p.ReplyFooter)
	}
	if !validFooter(settings.ReplyFooter) {
		if issues.Add(validation.Path(path, "reply_footer"), fail(CodeInvalid, "invalid reply footer")) {
			return settings
		}
	}
	if p.PRFooter != nil {
		settings.PRFooter = string(*p.PRFooter)
	}
	if !validFooter(settings.PRFooter) {
		if issues.Add(validation.Path(path, "pr_footer"), fail(CodeInvalid, "invalid PR footer")) {
			return settings
		}
	}
	if settings.QuietSeconds < 0 || settings.QuietSeconds > 7*24*3600 {
		if issues.Add(validation.Path(path, "quiet_period"), fail(CodeInvalid, "quiet period must be between zero and seven days")) {
			return settings
		}
	}
	if settings.HoldAskAfterSeconds < 0 || settings.HoldAskAfterSeconds > 7*24*3600 {
		if issues.Add(validation.Path(path, "hold_ask_after"), fail(CodeInvalid, "hold_ask_after must be between zero and seven days")) {
			return settings
		}
	}
	cmd := settings.Command
	invalidCommandCharacter := func(char rune) bool {
		return unicode.IsControl(char) || unicode.Is(unicode.Cf, char) || (unicode.IsSpace(char) && char != ' ')
	}
	if cmd != "" && (!strings.HasPrefix(cmd, "/") || len(cmd) > 100 || strings.TrimSpace(cmd) != cmd || strings.ContainsFunc(cmd, invalidCommandCharacter) || !utf8.ValidString(cmd)) {
		if issues.Add(validation.Path(path, "fix_command"), fail(CodeInvalid, "invalid review command")) {
			return settings
		}
	}
	return settings
}

type reviewSettingsSet struct {
	Own        *[]string      `json:"own,omitempty"`
	Workstream string         `json:"workstream"`
	Settings   ReviewSettings `json:"settings"`
}

func (e *Engine) SetReviewSettings(ctx context.Context, actor, requestID, workstream string, partial PartialReviewSettings) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		before := ws.ReviewSettings()
		settings, err := partial.Merge(before)
		if err != nil {
			return err
		}
		if own, changed := settingsUpdate(reviewFields, ws.OwnReview, partial, before, settings); changed {
			d.emit(EvWorkstreamReviewSet, reviewSettingsSet{Workstream: workstream, Settings: settings, Own: own})
			d.cancelWorkstreamAutoHolds(workstream, "review settings changed")
			if settings.HoldAskAfterSeconds == 0 {
				d.closeWorkstreamReplyAsks(workstream)
			}
			if reviewAskSettingsChanged(before, settings) {
				d.closeWorkstreamReviewAsks(workstream, "review settings changed")
			}
		}
		return nil
	})
}

type ReviewComment struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Author    string    `json:"author"`
	Path      string    `json:"path"`
	Line      int       `json:"line"`
	Outdated  bool      `json:"outdated"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	Text      string    `json:"text"`
}

type ReviewReworkRequest struct {
	Repo            string          `json:"repo,omitempty"`
	Number          int             `json:"number,omitempty"`
	ReviewHoldGen   *int            `json:"review_hold_gen,omitempty"`
	RunnerNotes     []ReviewComment `json:"runner_notes,omitempty"`
	SliceID         string          `json:"slice_id"`
	HeadSHA         string          `json:"head_sha"`
	Trigger         string          `json:"trigger"`
	By              string          `json:"by"`
	Comments        []ReviewComment `json:"comments"`
	Overflow        []ReviewComment `json:"overflow,omitempty"`
	OverflowOmitted int             `json:"overflow_omitted,omitempty"`
	CommandID       string          `json:"command_id,omitempty"`
}

func notesFrom(pages [][]ReviewComment) []ReviewComment {
	if len(pages) == 0 {
		return nil
	}
	return pages[0]
}

type ReviewOverflow struct {
	Entries []ReviewComment
	Omitted int
}

type reviewCommandsTracked struct {
	SliceID string `json:"slice_id"`
	CommandTracking
}

type reviewCommandRecorded struct {
	SliceID string `json:"slice_id"`
	RecordedCommand
}

func (e *Engine) ReviewCommandsTracked(ctx context.Context, actor, requestID, sliceID, repo string, number int) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		if repo == "" || number <= 0 || !utf8.ValidString(repo) {
			return fail(CodeInvalid, "invalid review command PR")
		}
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if !sl.TracksReviewCommands(repo, number) || (sl.CommandTracking != nil && !sl.CommandTracking.Since.IsZero()) {
			return fail(CodeConflict, "review commands cannot start tracking on this slice PR")
		}
		since := sl.PR.HeadSeenAt
		for _, at := range []time.Time{sl.ReworkAt, d.s.inReviewAt[sliceID]} {
			if at.After(since) {
				since = at
			}
		}
		d.emit(EvReviewCommandsTracked, reviewCommandsTracked{sliceID, CommandTracking{Repo: repo, Number: number, Since: since}})
		return nil
	})
}

func (e *Engine) HoldReviewCommands(ctx context.Context, actor, requestID, sliceID, repo string, number int) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		repo = d.s.CanonicalRepo(repo)

		if repo == "" || number <= 0 || !utf8.ValidString(repo) {
			return fail(CodeInvalid, "invalid review command PR")
		}
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		tracking := sl.CommandTracking
		if sl.Status != SlicePROpen || sl.Rework || sl.ReworkCycle || !sl.MatchesPR(repo, number) ||
			!sl.PR.ChecksRecorded || !sl.PR.ChecksGreen ||
			(tracking != nil && tracking.Repo == repo && tracking.Number == number && !tracking.Since.IsZero()) {
			return fail(CodeConflict, "review commands cannot start a hold on this slice PR")
		}
		since := sl.PR.ReadySince
		if since.IsZero() {
			since = d.now
		}
		d.emit(EvReviewCommandsTracked, reviewCommandsTracked{sliceID, CommandTracking{Repo: repo, Number: number, Since: since, Held: true}})
		return nil
	})
}

func (e *Engine) ReviewCommandRecorded(ctx context.Context, actor, requestID, sliceID string, cmd RecordedCommand) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		cmd.Repo = d.s.CanonicalRepo(cmd.Repo)

		if cmd.Repo == "" || cmd.Number <= 0 || cmd.CommandID == "" || !utf8.ValidString(cmd.Repo) || !utf8.ValidString(cmd.CommandID) || cmd.Bare != (strings.TrimSpace(cmd.Text) == "") {
			return fail(CodeInvalid, "invalid review command")
		}
		if err := validateComments([]ReviewComment{cmd.Entry()}); err != nil {
			return err
		}
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		tracking := sl.CommandTracking
		if !sl.TracksReviewCommands(cmd.Repo, cmd.Number) || tracking == nil || tracking.Repo != cmd.Repo || tracking.Number != cmd.Number || tracking.Since.IsZero() || !cmd.CreatedAt.After(tracking.Since) || !cmd.CreatedAt.After(sl.PR.FirstSeenAt) || slices.Contains(tracking.Seen, cmd.CommandID) || slices.Contains(sl.ReviewHandled, cmd.CommandID) {
			return fail(CodeConflict, "review command is outside the tracking window or already seen")
		}
		cmd.CarriedBy, cmd.ForRework = "", false
		d.emit(EvReviewCommandRecorded, reviewCommandRecorded{sliceID, cmd})
		return nil
	})
}

func (sl Slice) recordedCommandPending(commandID string) bool {
	if commandID == "" || slices.Contains(sl.CarriedCommands, commandID) || slices.Contains(sl.ReviewHandled, commandID) {
		return false
	}
	return slices.ContainsFunc(sl.ReviewCommands, func(cmd RecordedCommand) bool {
		return cmd.CommandID == commandID && cmd.CarriedBy == "" && sl.MatchesPR(cmd.Repo, cmd.Number)
	})
}

func (sl *Slice) startReworkCycle() {
	sl.ReworkCycle = true
	for index := range sl.ReviewCommands {
		if sl.ReviewCommands[index].CarriedBy == "" {
			sl.ReviewCommands[index].ForRework = true
		}
	}
}

func (sl *Slice) endReworkCycle(onlyMarked bool) {
	sl.ReviewCommands = slices.DeleteFunc(sl.ReviewCommands, func(cmd RecordedCommand) bool {
		return cmd.CarriedBy == "" && (!onlyMarked || cmd.ForRework)
	})
	sl.resetReworkMarks()
}

func (sl *Slice) resetReworkMarks() {
	sl.ReworkCycle = false
	for index := range sl.ReviewCommands {
		sl.ReviewCommands[index].ForRework = false
	}
}

func validateComments(comments []ReviewComment) error {
	if len(comments) > ReviewPageLimit {
		return fail(CodeInvalid, "too many review comments")
	}
	ids := map[string]bool{}
	for _, comment := range comments {
		if comment.ID == "" || ids[comment.ID] || len(comment.Text) > 8192 {
			return fail(CodeInvalid, "invalid review comment")
		}
		for _, value := range []string{comment.ID, comment.Author, comment.Path, comment.URL, comment.Text} {
			if !utf8.ValidString(value) {
				return fail(CodeInvalid, "review comment fields must be UTF-8")
			}
		}
		ids[comment.ID] = true
		switch comment.Kind {
		case "thread", "conversation", "review":
		default:
			return fail(CodeInvalid, "invalid review comment kind")
		}
	}
	return nil
}

func validateOverflow(comments, overflow []ReviewComment, omitted int) error {
	if len(overflow) > ReviewOverflowLimit || omitted < 0 {
		return fail(CodeInvalid, "invalid review overflow count")
	}
	if err := validateComments(overflow); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, comment := range comments {
		ids[comment.ID] = true
	}
	for _, entry := range overflow {
		if ids[entry.ID] || utf8.RuneCountInString(entry.Text) > ReviewOverflowTextRunes {
			return fail(CodeInvalid, "invalid review overflow entry")
		}
	}
	return nil
}

func CapOverflowText(text string) string {
	const suffix = "[truncated]"
	if utf8.RuneCountInString(text) <= ReviewOverflowTextRunes {
		return text
	}
	return string([]rune(text)[:ReviewOverflowTextRunes-len(suffix)]) + suffix
}

func (e *Engine) ReviewRework(ctx context.Context, actor, requestID, sliceID, headSHA, trigger, by string, comments []ReviewComment) (Result, error) {
	return e.ReviewReworkWith(ctx, actor, requestID, sliceID, headSHA, trigger, by, comments, ReviewOverflow{})
}

func (e *Engine) ReviewReworkWith(ctx context.Context, actor, requestID, sliceID, headSHA, trigger, by string, comments []ReviewComment, overflow ReviewOverflow, runnerNotes ...[]ReviewComment) (Result, error) {
	return e.reviewReworkFenced(ctx, actor, requestID, sliceID, headSHA, trigger, by, comments, overflow, notesFrom(runnerNotes), nil, "")
}

func (e *Engine) ReviewReworkFenced(ctx context.Context, actor, requestID string, req ReviewReworkRequest) (Result, error) {
	return e.reviewReworkFenced(ctx, actor, requestID, req.SliceID, req.HeadSHA, req.Trigger, req.By, req.Comments, ReviewOverflow{Entries: req.Overflow, Omitted: req.OverflowOmitted}, req.RunnerNotes, req.ReviewHoldGen, req.CommandID, HistoryPR{Repo: req.Repo, Number: req.Number})
}

func (e *Engine) reviewReworkFenced(ctx context.Context, actor, requestID, sliceID, headSHA, trigger, by string, comments []ReviewComment, overflow ReviewOverflow, notes []ReviewComment, gen *int, commandID string, targets ...HistoryPR) (Result, error) {
	ctx = e.requirePermission(ctx, "github", Subject{}, "")
	runnerNotes := [][]ReviewComment{notes}
	return e.execute(ctx, actor, requestID, func(d *decider) error {
		sl, err := d.sliceWithPR(sliceID)
		if err != nil {
			return err
		}
		if len(targets) > 0 && ((targets[0].Repo != "" && d.s.CanonicalRepo(targets[0].Repo) != sl.PR.Repo) || (targets[0].Number != 0 && targets[0].Number != sl.PR.Number)) {
			return fail(CodeConflict, "review rework PR changed")
		}
		held := sl.Status == SlicePROpen && sl.ReviewHold != nil && sl.ReviewHold.Kind == ReviewHoldThreads && sl.ReviewHold.ThreadsCurrent && gen != nil && *gen == sl.ReviewHoldGen
		eligible := sl.Status == SliceInReview || ((trigger == "triage" || trigger == "command") && (sl.Status == SliceApproved || held)) ||
			(trigger == "command" && sl.Status == SlicePROpen && sl.recordedCommandPending(commandID))
		if !eligible || sl.PR.HeadSHA != headSHA {
			return fail(CodeConflict, "review rework requires the current head in review")
		}
		if (trigger != "command" && trigger != "comments" && trigger != "triage") || len(comments) == 0 {
			return fail(CodeInvalid, "invalid review rework trigger or empty comments")
		}
		if err := validateComments(notesFrom(runnerNotes)); err != nil {
			return err
		}
		if err := validateComments(comments); err != nil {
			return err
		}
		if err := validateOverflow(comments, overflow.Entries, overflow.Omitted); err != nil {
			return err
		}
		d.closeTriageAsk(sl, "review rework requested")
		d.closeReplyAsks(sl.ID, "review rework requested")
		d.closeOpenFlags(Subject{Kind: SubjectSlice, ID: sl.ID}, AskMerge, "review triage requested")
		d.cancelAutoMergeHold(sl, "review triage requested")
		d.closeReviewAsks(sl.ID, "review rework requested")
		d.emit(EvReviewReworkRequested, ReviewReworkRequest{SliceID: sliceID, HeadSHA: headSHA, Trigger: trigger, By: by,
			RunnerNotes: notesFrom(runnerNotes), Comments: comments, Overflow: overflow.Entries, OverflowOmitted: overflow.Omitted, CommandID: commandID})
		return nil
	})
}

func pendingRepliesAtHead(pending []PendingReplies, repo string, number int, head string) []PendingReplies {
	projected := slices.Clone(pending)
	for i := range projected {
		if projected[i].Head == "" && projected[i].Repo == repo && projected[i].Number == number {
			projected[i].Head = head
		}
	}
	return projected
}

func (sl Slice) OnLegacyFeedbackFloor() bool {
	if sl.PR == nil || sl.PR.FeedbackAnyTime {
		return false
	}
	switch sl.Status {
	case SliceSubmitted, SlicePROpen, SliceInReview, SliceApproved:
		return true
	}
	return false
}

type feedbackAnyTimeEnabled struct {
	SliceID string `json:"slice_id"`
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
}

func (e *Engine) MigrateFeedbackAnyTime(ctx context.Context, actor string) ([]string, error) {
	if actor == "" {
		actor = SystemActor
	}
	type target struct {
		id, repo string
		number   int
	}
	var targets []target
	e.View(func(s *State) {
		for _, sl := range s.Slices {
			if sl.OnLegacyFeedbackFloor() {
				targets = append(targets, target{sl.ID, sl.PR.Repo, sl.PR.Number})
			}
		}
	})
	slices.SortFunc(targets, func(a, b target) int { return strings.Compare(a.id, b.id) })
	var moved []string
	for _, t := range targets {
		var emitted bool
		_, err := e.execute(ctx, actor, fmt.Sprintf("feedback-any-time:%s:%s#%d", t.id, t.repo, t.number), func(d *decider) error {
			sl := d.s.Slices[t.id]
			if sl == nil || !sl.OnLegacyFeedbackFloor() || !sl.MatchesPR(t.repo, t.number) {
				return nil
			}
			d.emit(EvFeedbackAnyTimeEnabled, feedbackAnyTimeEnabled{SliceID: t.id, Repo: t.repo, Number: t.number})
			emitted = true
			return nil
		})
		if err != nil {
			return moved, fmt.Errorf("move %s onto the any-time feedback rule: %w", t.id, err)
		}
		if emitted {
			moved = append(moved, t.id)
		}
	}
	return moved, nil
}
