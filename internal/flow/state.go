package flow

import (
	"cmp"
	"container/heap"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type ItemStatus string

const (
	ItemReady           ItemStatus = "ready"
	ItemShelved         ItemStatus = "shelved"
	ItemPlanning        ItemStatus = "planning"
	ItemExecuting       ItemStatus = "executing"
	ItemAwaitingRelease ItemStatus = "awaiting_release"
	ItemReleasing       ItemStatus = "releasing"
	ItemDone            ItemStatus = "done"
	ItemDropped         ItemStatus = "dropped"
)

type SliceStatus string

const (
	FeedbackRuleAnyTime   = "any_time"
	FeedbackRuleTimeFloor = "time_floor"
)

const (
	SliceQueued    SliceStatus = "queued"
	SliceRunning   SliceStatus = "running"
	SliceFlagged   SliceStatus = "flagged"
	SliceStalled   SliceStatus = "stalled"
	SliceSubmitted SliceStatus = "submitted"
	SlicePROpen    SliceStatus = "pr_open"
	SliceInReview  SliceStatus = "in_review"
	SliceApproved  SliceStatus = "approved"
	SliceMerged    SliceStatus = "merged"
	SliceDropped   SliceStatus = "dropped"
)

type AskType string

const (
	AskDecide        AskType = "decide"
	AskAnswer        AskType = "answer"
	AskApprove       AskType = "approve"
	AskVerify        AskType = "verify"
	AskMerge         AskType = "merge"
	AskAutoMergeHold AskType = "auto_merge_hold"
	AskReview        AskType = "review"
	AskReply         AskType = "reply"
)

func (a AskType) Valid() bool {
	switch a {
	case AskDecide, AskAnswer, AskApprove, AskVerify:
		return true
	}
	return false
}

type Assignment struct {
	Runner  string    `json:"runner"`
	By      string    `json:"by"`
	Issuer  string    `json:"issuer,omitempty"`
	Subject string    `json:"subject,omitempty"`
	At      time.Time `json:"at"`
}

type Item struct {
	ProposalSkill *SkillPin `json:"proposal_skill,omitempty"`
	DroppedSlices []string  `json:"dropped_slices,omitempty"`
	CriteriaMetadata
	RetiredCriteria     map[string]RetiredCriteria `json:"retired_criteria,omitempty"`
	PlanConfirmedTier   bool                       `json:"plan_confirmed_tier"`
	AutoApproval        *AutoApproval              `json:"auto_approval,omitempty"`
	PlanApprovedBy      string                     `json:"plan_approved_by,omitempty"`
	PlanSentBack        bool                       `json:"plan_sent_back,omitempty"`
	SendBackReason      string                     `json:"send_back_reason,omitempty"`
	SendBackReasonStale bool                       `json:"send_back_reason_stale,omitempty"`
	ReleaseRunID        string                     `json:"release_run,omitempty"`
	ReleaseAttempts     int                        `json:"release_attempts,omitempty"`
	FixForwards         int                        `json:"fix_forwards,omitempty"`
	ReleaseStalls       int                        `json:"release_stalls,omitempty"`
	LastRelease         *ReleaseOutcome            `json:"last_release,omitempty"`
	ReleaseSignoff      string                     `json:"release_signoff,omitempty"`
	ReleaseWait         *ReleaseWait               `json:"release_wait,omitempty"`
	ReleaseFailure      string                     `json:"release_failure,omitempty"`
	LastReleaseRun      string                     `json:"-"`
	ReleaseReporter     string                     `json:"-"`
	ReleaseVerified     bool                       `json:"-"`
	Source              string                     `json:"source,omitempty"`
	SourceTarget        string                     `json:"-"`
	SourceTargetID      string                     `json:"source_target_id,omitempty"`
	Assignment          *Assignment                `json:"assignment,omitempty"`
	HandoffID           string                     `json:"handoff_id,omitempty"`
	Criteria            []string                   `json:"criteria,omitempty"`
	PlanRunID           string                     `json:"plan_run_id,omitempty"`
	LastPlanRunID       string                     `json:"last_plan_run_id,omitempty"`
	PlanResume          string                     `json:"plan_resume,omitempty"`
	PlanStalledAt       time.Time                  `json:"plan_stalled_at,omitzero"`
	ProposalRun         string                     `json:"proposal_run,omitempty"`
	ProposalRunner      string                     `json:"proposal_runner,omitempty"`
	ProposedBy          string                     `json:"proposed_by,omitempty"`
	After               []string                   `json:"after,omitempty"`
	Dependencies        []ItemDependency           `json:"dependencies,omitempty"`
	PRs                 []string                   `json:"prs,omitempty"`
	PRsComplete         bool                       `json:"prs_complete,omitempty"`
	PRCheck             int64                      `json:"pr_check,omitempty"`
	PRObserved          []PRObservation            `json:"pr_observed,omitempty"`
	PRUnknown           bool                       `json:"pr_unknown,omitempty"`
	EarlierWork         bool                       `json:"earlier_work,omitempty"`
	ImportPending       bool                       `json:"import_pending,omitempty"`
	Started             string                     `json:"started,omitempty"`
	Takeover            *Takeover                  `json:"takeover,omitempty"`
	Workstream          string                     `json:"workstream"`
	ID                  string                     `json:"id"`
	Ref                 string                     `json:"ref"`
	Title               string                     `json:"title"`
	Intent              string                     `json:"intent"`
	Details             string                     `json:"details,omitempty"`
	Labels              []string                   `json:"labels"`
	Owner               string                     `json:"owner"`
	SourceOwner         string                     `json:"source_owner,omitempty"`
	OwnerFromSource     bool                       `json:"-"`
	OwnerDriven         bool                       `json:"-"`
	PreviousOwner       string                     `json:"previous_owner,omitempty"`
	Value               float64                    `json:"value"`
	PredictedTier       int                        `json:"predicted_tier"`
	TierDefaulted       bool                       `json:"tier_defaulted,omitempty"`
	PlannedSlices       []SliceSpec                `json:"planned_slices,omitempty"`
	ConfirmedTier       int                        `json:"confirmed_tier"`
	tierConfirmed       bool
	Rank                int         `json:"rank"`
	Status              ItemStatus  `json:"status"`
	ShelvedReason       string      `json:"shelved_reason,omitempty"`
	ClaimedBy           string      `json:"claimed_by,omitempty"`
	HoldsPlan           bool        `json:"holds_plan"`
	HoldsRelease        bool        `json:"holds_release"`
	SliceReleaseSlot    bool        `json:"slice_release_slot,omitempty"`
	Front               bool        `json:"front"`
	Proposal            []SliceSpec `json:"proposal,omitempty"`
	Approver            string      `json:"approver,omitempty"`
	Slices              []string    `json:"slices"`
	AddedAt             time.Time   `json:"added_at"`

	ProposalRevision int64 `json:"proposal_revision,omitempty"`
	ApprovedRevision int64 `json:"-"`

	ProposalDecisions  []PlanDecision     `json:"proposal_decisions,omitempty"`
	Decisions          []DecisionAnswer   `json:"decisions,omitempty"`
	DecisionRevision   int64              `json:"decision_revision,omitempty"`
	Amend              *PlanAmend         `json:"amend,omitempty"`
	ApprovalOverrides  []DecisionOverride `json:"-"`
	withdrawnDecisions []DecisionAnswer

	ProposalSource string `json:"-"`
	ProposalFlag   string `json:"-"`
	HandProposer   string `json:"-"`

	sourceAdoptedSeq int64
	takeoverSeq      int64
	planGen          int
	importOffered    []SliceSpec
}

func (it *Item) backlogAuthored() bool {
	return len(it.PlannedSlices) > 0 && it.Started == "" && !importedSpecs(it.PlannedSlices)
}

func ImportedSlices(specs []SliceSpec) bool { return importedSpecs(specs) }

func importedSpecs(specs []SliceSpec) bool {
	return len(specs) > 0 && !slices.ContainsFunc(specs, func(spec SliceSpec) bool { return spec.SourceRef == "" })
}

func (it *Item) pendingImport() bool {
	return it.Started == "" && importedSpecs(it.PlannedSlices) && !slices.EqualFunc(it.PlannedSlices, it.importOffered, equalSliceSpec)
}

func (it *Item) needsRelease() bool {
	return it.ConfirmedTier >= 2
}

type SliceSpec struct {
	Replaces   int      `json:"replaces,omitempty"`
	Notes      string   `json:"notes,omitempty"`
	AfterItems []string `json:"after_items,omitempty"`
	Title      string   `json:"title"`
	Repo       string   `json:"repo"`
	Criteria   []string `json:"criteria"`
	Approvers  []string `json:"approvers"`
	After      []int    `json:"after,omitempty"`
	SourceRef  string   `json:"source_ref,omitempty"`
	PRs        []string `json:"prs,omitempty"`
	Release    bool     `json:"release,omitempty"`
}

type PR struct {
	Approvals           []string  `json:"approvals,omitempty"`
	ReviewDecision      string    `json:"review_decision,omitempty"`
	ApprovalWithdrawnAt time.Time `json:"approval_withdrawn_at,omitzero"`
	MergeCommit         string    `json:"merge_commit,omitempty"`
	MergedAt            time.Time `json:"merged_at,omitzero"`
	HeadSeenAt          time.Time `json:"head_seen_at,omitzero"`
	ReadySince          time.Time `json:"ready_since,omitzero"`
	FirstSeenAt         time.Time `json:"first_seen_at,omitzero"`
	CommandsFrom        time.Time `json:"commands_from,omitzero"`
	Repo                string    `json:"repo"`
	Number              int       `json:"number"`
	HeadSHA             string    `json:"head_sha"`
	ApprovedSHA         string    `json:"approved_sha,omitempty"`
	ApprovedAt          time.Time `json:"approved_at,omitzero"`
	TriageSince         time.Time `json:"triage_since,omitzero"`
	inReviewSHA         string
	inReviewAt          time.Time
	ApprovedKind        string `json:"approved_kind,omitempty"`
	ApprovedBy          string `json:"approved_by,omitempty"`
	ChecksGreen         bool   `json:"checks_green"`
	ChecksRecorded      bool   `json:"checks_recorded"`
	FeedbackAnyTime     bool   `json:"feedback_any_time,omitempty"`
}

type keptApproval struct {
	Standing bool
	Kind     string
	Head     string
	By       string
}

type RunWindow struct {
	RunID        string    `json:"run_id"`
	Login        string    `json:"login"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end,omitempty"`
	AwaitingHead bool      `json:"awaiting_head,omitempty"`
}

type Slice struct {
	KeptApprovalHead     string                `json:"kept_approval_head,omitempty"`
	FeedbackRule         string                `json:"feedback_rule,omitempty"`
	TriageAsk            *TriageAsk            `json:"triage_ask,omitempty"`
	RunWindows           []RunWindow           `json:"run_windows,omitempty"`
	RunnerNotes          []ReviewComment       `json:"runner_notes,omitempty"`
	LastAutoMergeAttempt *AutoMergeAttempt     `json:"last_auto_merge_attempt,omitempty"`
	AutoMergeHold        *AutoMergeHold        `json:"auto_merge_hold,omitempty"`
	AutoMergeHoldGen     int                   `json:"auto_merge_hold_gen,omitempty"`
	AutoMergeHoldAsk     *Flag                 `json:"auto_merge_hold_ask,omitempty"`
	AutoMergeVeto        *AutoMergeVeto        `json:"auto_merge_veto,omitempty"`
	AutoMergeManualHead  string                `json:"auto_merge_manual_head,omitempty"`
	DroppedPRMerged      *DroppedPRObservation `json:"dropped_pr_merged,omitempty"`
	DroppedBy            string                `json:"dropped_by,omitempty"`
	DroppedAt            time.Time             `json:"dropped_at,omitzero"`
	DroppedReason        string                `json:"dropped_reason,omitempty"`
	PushRepo             string                `json:"push_repo,omitempty"`
	CriteriaMetadata
	CriteriaPRBodySyncedRev int64                 `json:"criteria_pr_body_synced_rev"`
	PendingCriteriaSync     []PendingCriteriaSync `json:"pending_criteria_sync,omitempty"`
	CriteriaSyncComments    []string              `json:"criteria_sync_comments,omitempty"`
	ReviewHold              *ReviewHold           `json:"review_hold,omitempty"`
	ReviewHoldGen           int                   `json:"review_hold_gen,omitempty"`
	AmendHold               bool                  `json:"amend_hold,omitempty"`
	Notes                   string                `json:"notes,omitempty"`
	SourceRef               string                `json:"source_ref,omitempty"`
	SourcePRs               []string              `json:"source_prs,omitempty"`
	AfterItems              []string              `json:"after_items,omitempty"`
	WaitsOnItems            []string              `json:"waits_on_items,omitempty"`
	ItemDependencies        []ItemDependency      `json:"item_dependencies,omitempty"`
	BranchUpdate            *HeadAttempt          `json:"branch_update,omitempty"`
	ChecksRerun             *HeadAttempt          `json:"checks_rerun,omitempty"`

	BranchUpdates         int      `json:"branch_updates,omitempty"`
	PermissionReworkBases []string `json:"permission_rework_bases,omitempty"`

	ReviewRequestIDs    []string         `json:"review_request_ids,omitempty"`
	PendingReplies      []PendingReplies `json:"pending_replies,omitempty"`
	ReviewHandled       []string         `json:"review_handled,omitempty"`
	CarriedCommands     []string         `json:"carried_commands,omitempty"`
	ReviewReplies       []string         `json:"review_replies,omitempty"`
	ReworkAt            time.Time        `json:"rework_at,omitzero"`
	ReviewTrigger       string           `json:"review_trigger,omitempty"`
	ReworkBy            string           `json:"rework_by,omitempty"`
	ReviewComments      []ReviewComment  `json:"review_comments,omitempty"`
	Adopted             *AdoptedPR       `json:"adopted,omitempty"`
	Workstream          string           `json:"workstream"`
	ID                  string           `json:"id"`
	ItemID              string           `json:"item_id"`
	Seq                 int              `json:"seq"`
	Title               string           `json:"title"`
	Repo                string           `json:"repo"`
	Criteria            []string         `json:"criteria"`
	Approvers           []string         `json:"approvers"`
	After               []string         `json:"after,omitempty"`
	WaitsOn             []string         `json:"waits_on,omitempty"`
	Release             bool             `json:"release,omitempty"`
	ReleasePending      bool             `json:"release_pending,omitempty"`
	Released            bool             `json:"released,omitempty"`
	ReleaseRunID        string           `json:"release_run,omitempty"`
	LastRelease         *ReleaseOutcome  `json:"last_release,omitempty"`
	WaitsFor            []string         `json:"waits_for,omitempty"`
	Status              SliceStatus      `json:"status"`
	HoldsExecute        bool             `json:"holds_execute"`
	HoldsReview         bool             `json:"holds_review"`
	Rework              bool             `json:"rework"`
	Resume              string           `json:"resume,omitempty"`
	ReworkReason        string           `json:"rework_reason,omitempty"`
	ReworkEvent         string           `json:"rework_event,omitempty"`
	FailedHead          string           `json:"failed_head,omitempty"`
	ChangesRequestedBy  string           `json:"changes_requested_by,omitempty"`
	LastRunID           string           `json:"last_run_id,omitempty"`
	Front               bool             `json:"front"`
	RunID               string           `json:"run_id,omitempty"`
	StalledAt           time.Time        `json:"stalled_at,omitzero"`
	SubmittedAt         time.Time        `json:"submitted_at,omitzero"`
	SubmittedHead       string           `json:"submitted_head,omitempty"`
	Branch              string           `json:"branch,omitempty"`
	Version             int              `json:"version"`
	PR                  *PR              `json:"pr,omitempty"`
	MergeAsk            *Flag            `json:"merge_ask,omitempty"`
	MergeHold           *MergeHold       `json:"merge_hold,omitempty"`
	MergeHoldRecheck    bool             `json:"merge_hold_recheck,omitempty"`
	MergeHoldBypassHead string           `json:"-"`
	mergeHoldHandoff    *MergeHold
	LastMergeAskID      string `json:"last_merge_ask_id,omitempty"`
	LastReviewAskID     string `json:"last_review_ask_id,omitempty"`
	ReviewAsks          []Flag `json:"review_asks,omitempty"`
	ReplyAsks           []Flag `json:"reply_asks,omitempty"`
	LastReplyAskID      string `json:"last_reply_ask_id,omitempty"`
	HoldAsks            []Flag `json:"hold_asks,omitempty"`
	ReviewAskHead       string `json:"review_ask_head,omitempty"`

	ReviewCommands  []RecordedCommand `json:"review_commands,omitempty"`
	CommandTracking *CommandTracking  `json:"command_tracking,omitempty"`
	CommandTrackGen int               `json:"command_track_gen,omitempty"`
	ReworkCycle     bool              `json:"rework_cycle,omitempty"`

	ReviewOverflow        []ReviewComment `json:"-"`
	ReviewOverflowOmitted int             `json:"-"`
	ReviewOverflowPR      *HistoryPR      `json:"-"`

	holdSavedReview   bool
	keptApproval      keptApproval
	withdrawnApproval keptApproval
	planGen           int
	createdSeq        int64
}

func (sl *Slice) clearKeptApproval() {
	sl.keptApproval, sl.ReworkEvent = keptApproval{}, ""
}

func (s *Slice) claimable() bool {
	return !s.AmendHold && (s.Status == SliceQueued || s.Status == SliceStalled) && len(s.WaitsOn) == 0
}

type Dependency struct {
	SliceID string      `json:"slice_id"`
	Title   string      `json:"title"`
	Status  SliceStatus `json:"status"`
}

func (s *State) Dependencies(sliceID string) []Dependency {
	var deps []Dependency
	if sl := s.Slices[sliceID]; sl != nil {
		for _, id := range sl.After {
			dep := s.Slices[id]
			deps = append(deps, Dependency{SliceID: id, Title: dep.Title, Status: dep.Status})
		}
	}
	return deps
}

func without(ids []string, id string) []string {
	var remaining []string
	for _, other := range ids {
		if other != id {
			remaining = append(remaining, other)
		}
	}
	return remaining
}

type Run struct {
	BundleHash                string                     `json:"bundle_hash,omitempty"`
	SkillPin                  *SkillPin                  `json:"skill_pin,omitempty"`
	DispatchTokensTracked     bool                       `json:"-"`
	DispatchTokenFingerprints []DispatchTokenFingerprint `json:"-"`
	RemoteURL                 string                     `json:"remote_url,omitempty"`
	GitHubLogin               string                     `json:"github_login,omitempty"`
	CriteriaRevision          int64                      `json:"criteria_revision"`
	Dispatcher                *DispatcherRef             `json:"-"`
	RemoteTask                string                     `json:"-"`
	RemoteStatus              []string                   `json:"-"`
	ReleaseOutcome            *ReleaseOutcome            `json:"-"`
	ReleaseFailure            string                     `json:"-"`
	ReleaseSlice              string                     `json:"release_slice,omitempty"`
	ClosedAt                  time.Time                  `json:"-"`

	TokenHash    string       `json:"-"`
	Claimant     string       `json:"-"`
	ClaimAuth    *EventAuth   `json:"-"`
	Stage        string       `json:"stage,omitempty"`
	ItemID       string       `json:"item_id,omitempty"`
	PlanHistory  PlanHistory  `json:"-"`
	RunAs        string       `json:"run_as,omitempty"`
	AssignedTo   string       `json:"assigned_to,omitempty"`
	AssignedBy   string       `json:"assigned_by,omitempty"`
	History      SliceHistory `json:"-"`
	ID           string       `json:"id"`
	SliceID      string       `json:"slice_id"`
	RunnerID     string       `json:"runner_id"`
	StartedAt    time.Time    `json:"started_at"`
	LeaseUntil   time.Time    `json:"lease_until"`
	Closed       bool         `json:"closed"`
	ClosedReason string       `json:"closed_reason,omitempty"`
	LastNote     string       `json:"last_note,omitempty"`
}

const (
	ResumeChecksFailed     = "checks_failed"
	ResumeChangesRequested = "changes_requested"
	ResumeLeaseExpired     = "lease_expired"
	ResumeDropped          = "dropped"
	ResumeAnswered         = "answered_ask"
	ResumeAskTimedOut      = "ask_timed_out"
)

type SliceHistory struct {
	RunnerNotes         []ReviewComment `json:"runner_notes"`
	AutoMergeVetoReason string          `json:"auto_merge_veto_reason,omitempty"`
	Handoff             *HistoryHandoff `json:"handoff"`
	ReviewTrigger       string          `json:"review_trigger"`
	ReworkBy            string          `json:"rework_by"`
	ReviewComments      []ReviewComment `json:"review_comments"`
	Reason              string          `json:"reason"`
	Rework              bool            `json:"rework"`
	ReworkReason        string          `json:"rework_reason"`
	FailedHead          string          `json:"failed_head"`
	ChangesRequestedBy  string          `json:"changes_requested_by"`
	PreviousRun         string          `json:"previous_run"`
	Branch              string          `json:"branch"`
	PR                  *HistoryPR      `json:"pr"`
	Asks                []HistoryAsk    `json:"asks"`

	Decisions []DecisionAnswer `json:"decisions,omitempty"`

	ReviewCommands        []HistoryCommand `json:"review_commands"`
	ReviewCommandsOmitted int              `json:"review_commands_omitted"`
	ReviewCommentsOmitted int              `json:"review_comments_omitted"`

	ReviewCommentsUnstored int             `json:"review_comments_unstored,omitempty"`
	ReviewPages            int             `json:"review_pages,omitempty"`
	Overflow               []ReviewComment `json:"-"`
	reviewScope            *ReviewScope
}

type HistoryPR struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
}

type HistoryAsk struct {
	ID         string    `json:"id"`
	Type       AskType   `json:"type"`
	Question   string    `json:"question"`
	Answer     string    `json:"answer"`
	AnsweredBy string    `json:"answered_by"`
	AnsweredAt time.Time `json:"answered_at"`
}

type Subject struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

const (
	SubjectItem  = "item"
	SubjectSlice = "slice"
)

type Flag struct {
	UnconfirmedRemote       *UnconfirmedRemoteHold `json:"unconfirmed_remote,omitempty"`
	itemID                  string
	CriteriaRevision        int64 `json:"criteria_revision"`
	CurrentCriteriaRevision int64 `json:"current_criteria_revision"`
	CriteriaOutOfDate       bool  `json:"criteria_out_of_date,omitempty"`
	closedRevision          int64
	resolution              flagResolution
	withdrawn               bool
	ID                      string                `json:"id"`
	Subject                 Subject               `json:"subject"`
	Ask                     AskType               `json:"ask"`
	Question                string                `json:"question"`
	Owner                   string                `json:"owner"`
	RaisedAt                time.Time             `json:"raised_at"`
	TimeoutAt               time.Time             `json:"timeout_at"`
	Closed                  bool                  `json:"closed"`
	Outcome                 string                `json:"outcome,omitempty"`
	Answer                  string                `json:"answer,omitempty"`
	AnsweredBy              string                `json:"answered_by,omitempty"`
	AnsweredAt              time.Time             `json:"answered_at,omitzero"`
	DroppedPR               *DroppedPRObservation `json:"dropped_pr,omitempty"`
}

func (f *Flag) answerTimedOut(now time.Time) bool {
	return !f.Closed && f.Ask == AskAnswer && !now.Before(f.TimeoutAt)
}

type State struct {
	SkillFailures     map[string]bool     `json:"-"`
	Skills            map[string]SkillPin `json:"skills,omitempty"`
	SkillsByReference map[string]bool     `json:"skills_by_reference,omitempty"`
	repoRenames       map[string]string
	repoTargets       map[string]string
	defaults          *settingDefaults
	byRef             map[string]string
	adoptedFrom       map[sourceProvenance]map[string]int64
	Publishers        map[string]PublisherCursor `json:"-"`
	accessRequests    map[string]*AccessRequest
	Workstreams       map[string]*Workstream `json:"workstreams"`
	Items             map[string]*Item       `json:"items"`
	Slices            map[string]*Slice      `json:"slices"`
	Runs              map[string]*Run        `json:"runs"`
	Flags             map[string]*Flag       `json:"flags"`
	Handoffs          map[string]*Handoff    `json:"handoffs"`
	Proposals         map[string]*Proposal   `json:"-"`

	personSettings  map[string]PersonSettings
	slackDigests    map[string]slackDigestBasis
	slackAskOwners  map[string][]slackAskOwner
	proposalEvents  map[string]string
	inReviewSeq     map[string]int64
	inReviewAt      map[string]time.Time
	waitWorkstream  map[string]string
	notified        map[string]time.Time
	rules           map[string]*Rule
	liveRules       map[ruleIndex][]string
	rulePending     map[string]RuleMatch
	ruleReleased    map[string]string
	nextRule        int
	prRegistry      map[string]RegisteredPR
	teamNoticeState string
	seen            map[string]struct{}
	lastSeq         int64
	lastEvent       Event
	counter         int
}

func NewState() *State {
	defaults := &settingDefaults{builtInLimits: DefaultConfig().Limits.Stages()}
	return &State{
		defaults:       defaults,
		repoRenames:    map[string]string{},
		repoTargets:    map[string]string{},
		byRef:          map[string]string{},
		adoptedFrom:    map[sourceProvenance]map[string]int64{},
		Publishers:     map[string]PublisherCursor{},
		Workstreams:    map[string]*Workstream{DefaultWorkstream: {Name: DefaultWorkstream, defaults: defaults}},
		Items:          map[string]*Item{},
		Slices:         map[string]*Slice{},
		Runs:           map[string]*Run{},
		Flags:          map[string]*Flag{},
		personSettings: map[string]PersonSettings{},
		slackDigests:   map[string]slackDigestBasis{},
		slackAskOwners: map[string][]slackAskOwner{},
		Handoffs:       map[string]*Handoff{},
		Proposals:      map[string]*Proposal{},
		proposalEvents: map[string]string{},
		inReviewSeq:    map[string]int64{},
		inReviewAt:     map[string]time.Time{},
		waitWorkstream: map[string]string{},
		notified:       map[string]time.Time{},
		rules:          map[string]*Rule{},
		liveRules:      map[ruleIndex][]string{},
		rulePending:    map[string]RuleMatch{},
		ruleReleased:   map[string]string{},
		prRegistry:     map[string]RegisteredPR{},
		seen:           map[string]struct{}{},
	}
}

func (sl *Slice) liveReviewEligible() bool {
	return sl.ReviewOverflowOmitted > 0 && sl.ReviewOverflowPR != nil && sl.MatchesPR(sl.ReviewOverflowPR.Repo, sl.ReviewOverflowPR.Number) && sl.PR != nil && !sl.ReworkAt.IsZero()
}

func (s *State) liveReviewSettings(sl *Slice) ReviewSettings {
	if ws := s.Workstreams[sl.Workstream]; ws != nil {
		return ws.ReviewSettings()
	}
	return DefaultReviewSettings()
}

func (s *State) sliceHistory(sl *Slice, recorded *ReviewSettings) SliceHistory {
	item := s.Items[sl.ItemID]
	history := SliceHistory{
		AutoMergeVetoReason: vetoReason(sl),
		RunnerNotes:         append([]ReviewComment{}, sl.RunnerNotes...),
		ReviewTrigger:       sl.ReviewTrigger, ReworkBy: sl.ReworkBy, ReviewComments: append([]ReviewComment{}, sl.ReviewComments...),
		Reason: sl.Resume, Rework: sl.Rework, ReworkReason: sl.ReworkReason,
		FailedHead: sl.FailedHead, ChangesRequestedBy: sl.ChangesRequestedBy,
		PreviousRun: sl.LastRunID, Branch: sl.Branch, Asks: []HistoryAsk{},
		Handoff:   s.historyHandoff(item),
		Decisions: slices.Clone(item.Decisions),
	}
	for index := range history.Decisions {
		history.Decisions[index].Affects = slices.Clone(history.Decisions[index].Affects)
	}
	if sl.PR != nil {
		history.PR = &HistoryPR{Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA}
	}
	if pr := sl.ReviewOverflowPR; pr != nil && sl.MatchesPR(pr.Repo, pr.Number) {
		history.Overflow = slices.Clone(sl.ReviewOverflow)
		history.ReviewCommentsUnstored = sl.ReviewOverflowOmitted
	}
	sl.addCommandHistory(&history)
	if sl.liveReviewEligible() {
		scope := ReviewScope{
			RunWindows: slices.Clone(sl.RunWindows),
			Repo:       sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, FirstSeenAt: sl.PR.FirstSeenAt,
			Cutoff: sl.ReworkAt, SliceID: sl.ID, Approvers: slices.Clone(sl.Approvers),
			Handled: slices.Clone(sl.ReviewHandled), Replies: slices.Clone(sl.ReviewReplies), Live: true,
			Settings: s.liveReviewSettings(sl),
		}
		if recorded != nil {
			scope.Settings = recorded.clone()
			if scope.Settings.TrustedBots == nil {
				scope.Settings.TrustedBots = []string{}
			}
			if scope.Settings.RequiredAIReviewers == nil {
				scope.Settings.RequiredAIReviewers = []string{}
			}
			if scope.Settings.FallbackApprovers == nil {
				scope.Settings.FallbackApprovers = []string{}
			}
		}
		for _, cmd := range sl.ReviewCommands {
			if cmd.CarriedBy != "" && sl.MatchesPR(cmd.Repo, cmd.Number) {
				scope.Owned = append(scope.Owned, cmd.CommandID)
				if cmd.Kind != "thread" {
					scope.Owned = append(scope.Owned, cmd.EntryID)
				}
			}
		}
		for _, page := range [][]ReviewComment{history.ReviewComments, history.Overflow} {
			for _, entry := range page {
				scope.Stored = append(scope.Stored, entry.ID)
			}
		}
		history.reviewScope = &scope
	}
	history.ReviewCommentsOmitted += len(history.Overflow) + history.ReviewCommentsUnstored
	if len(history.Overflow) > 0 {
		history.ReviewPages = 2
	}
	var flags []*Flag
	for _, flag := range s.Flags {
		if flag.resolution != flagClosedWithoutAnswer && !flag.withdrawn && flag.Subject.Kind == SubjectSlice && flag.Subject.ID == sl.ID && flag.Outcome == "resolved" && flag.Ask != AskAutoMergeHold && flag.Ask != AskMerge && flag.Ask != AskReview && flag.Ask != AskReply {
			flags = append(flags, flag)
		}
	}
	sort.Slice(flags, func(i, j int) bool {
		left, right := flags[i], flags[j]
		if !left.RaisedAt.Equal(right.RaisedAt) {
			return left.RaisedAt.Before(right.RaisedAt)
		}
		if len(left.ID) != len(right.ID) {
			return len(left.ID) < len(right.ID)
		}
		return left.ID < right.ID
	})
	for _, flag := range flags {
		history.Asks = append(history.Asks, HistoryAsk{ID: flag.ID, Type: flag.Ask, Question: flag.Question,
			Answer: flag.Answer, AnsweredBy: flag.AnsweredBy, AnsweredAt: flag.AnsweredAt.UTC()})
	}
	return history
}

type HistoryCommand struct {
	CommandID string    `json:"command_id"`
	Kind      string    `json:"kind"`
	EntryID   string    `json:"entry_id"`
	Author    string    `json:"author"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	Text      string    `json:"text"`
}

type RecordedCommand struct {
	HistoryCommand
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Bare      bool   `json:"bare"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	CarriedBy string `json:"carried_by,omitempty"`
	ForRework bool   `json:"for_rework,omitempty"`
}

type CommandTracking struct {
	Repo   string    `json:"repo"`
	Number int       `json:"number"`
	Since  time.Time `json:"since,omitzero"`
	Seen   []string  `json:"seen,omitempty"`
	Held   bool      `json:"held,omitempty"`
}

func (sl Slice) MatchesPR(repo string, number int) bool {
	return sl.PR != nil && sl.PR.Repo == repo && sl.PR.Number == number
}

func (sl *Slice) clearReviewOverflow() {
	sl.ReviewOverflow, sl.ReviewOverflowOmitted, sl.ReviewOverflowPR = nil, 0, nil
}

func (sl *Slice) setReviewOverflow(entries []ReviewComment, omitted int) {
	sl.clearReviewOverflow()
	if sl.PR != nil && (len(entries) > 0 || omitted > 0) {
		sl.ReviewOverflow, sl.ReviewOverflowOmitted = entries, omitted
		sl.ReviewOverflowPR = &HistoryPR{Repo: sl.PR.Repo, Number: sl.PR.Number}
	}
}

func (sl Slice) TracksReviewCommands(repo string, number int) bool {
	tracking := sl.CommandTracking
	return sl.MatchesPR(repo, number) && (sl.Status == SliceInReview || sl.ReworkCycle ||
		(sl.Status == SlicePROpen && tracking != nil && tracking.Held && tracking.Repo == repo && tracking.Number == number))
}

func CompareReviewCommands(left, right RecordedCommand) int {
	if order := left.CreatedAt.Compare(right.CreatedAt); order != 0 {
		return order
	}
	return strings.Compare(left.CommandID, right.CommandID)
}

func (cmd RecordedCommand) Entry() ReviewComment {
	return ReviewComment{ID: cmd.EntryID, Kind: cmd.Kind, Author: cmd.Author, URL: cmd.URL,
		CreatedAt: cmd.CreatedAt, Text: cmd.Text, Path: cmd.Path, Line: cmd.Line}
}

func (sl *Slice) addCommandHistory(history *SliceHistory) {
	const limit = ReviewPageLimit
	history.ReviewCommands = []HistoryCommand{}
	var candidates []RecordedCommand
	excluded := map[string]bool{}
	for _, cmd := range sl.ReviewCommands {
		if !sl.MatchesPR(cmd.Repo, cmd.Number) {
			continue
		}
		if cmd.CarriedBy == "" {
			candidates = append(candidates, cmd)
		} else if cmd.Kind != "thread" {
			excluded[cmd.EntryID] = true
		}
	}
	if len(candidates) == 0 && len(excluded) == 0 {
		return
	}
	existing := map[string]ReviewComment{}
	for _, entry := range history.ReviewComments {
		existing[entry.ID] = entry
	}
	body := sl.changesRequestedBody(existing)
	budget := limit
	if body.ID != "" {
		budget--
		excluded[body.ID] = true
	}
	slices.SortFunc(candidates, CompareReviewCommands)
	selected := make([]RecordedCommand, 0, min(len(candidates), limit))
	commandEntries := map[string]bool{}
	for _, cmd := range slices.Backward(candidates) {
		_, exists := existing[cmd.EntryID]
		needsEntry := cmd.EntryID != body.ID && !commandEntries[cmd.EntryID] && (exists || !cmd.Bare || cmd.Kind == "thread")
		if len(selected) == limit || (needsEntry && len(commandEntries) == budget) {
			if cmd.Kind != "thread" {
				excluded[cmd.EntryID] = true
			}
			continue
		}
		selected = append(selected, cmd)
		if needsEntry {
			commandEntries[cmd.EntryID] = true
		}
	}
	history.ReviewCommandsOmitted = len(candidates) - len(selected)
	slices.Reverse(selected)
	threadText := map[string][]string{}
	for _, cmd := range selected {
		if cmd.Kind == "thread" {
			threadText[cmd.EntryID] = append(threadText[cmd.EntryID], cmd.Author+": "+cmd.Text)
		}
	}
	entries := []ReviewComment{}
	for _, cmd := range selected {
		history.ReviewCommands = append(history.ReviewCommands, cmd.HistoryCommand)
		if !commandEntries[cmd.EntryID] {
			continue
		}
		entry, exists := existing[cmd.EntryID]
		if !exists {
			if cmd.Bare && cmd.Kind != "thread" {
				continue
			}
			entry = cmd.Entry()
			if cmd.Kind == "thread" {
				entry.Text = CapReviewText(strings.Join(threadText[cmd.EntryID], "\n"))
			}
		}
		entries = append(entries, entry)
		delete(commandEntries, cmd.EntryID)
		excluded[cmd.EntryID] = true
	}
	for _, entry := range history.ReviewComments {
		if !excluded[entry.ID] {
			entries = append(entries, entry)
		}
	}
	isBareFallback := func(entry ReviewComment) bool { return entry.Kind != "thread" && strings.TrimSpace(entry.Text) == "" }
	if body.ID != "" || slices.ContainsFunc(entries, func(entry ReviewComment) bool { return !isBareFallback(entry) }) {
		entries = slices.DeleteFunc(entries, isBareFallback)
	}
	history.ReviewCommentsOmitted = max(0, len(entries)-budget)
	entries = entries[:min(len(entries), budget)]
	if body.ID != "" {
		entries = append(entries, body)
	}
	history.ReviewComments = entries
	if len(history.Overflow) > 0 {
		pageOne := map[string]bool{}
		for _, entry := range entries {
			pageOne[entry.ID] = true
		}
		history.Overflow = slices.DeleteFunc(history.Overflow, func(entry ReviewComment) bool { return pageOne[entry.ID] })
	}
}

func (sl *Slice) changesRequestedBody(entries map[string]ReviewComment) ReviewComment {
	if sl.ReviewTrigger == "changes_requested" && len(sl.ReviewRequestIDs) > 0 {
		requestID := eventRequestPrefix(sl.ReviewRequestIDs[len(sl.ReviewRequestIDs)-1])
		if marker := strings.LastIndex(requestID, ":review:"); marker >= 0 {
			id := requestID[marker+len(":review:"):]
			if entry := entries[id]; entry.Kind == "review" {
				return entry
			}
		}
	}
	return ReviewComment{}
}

func CapReviewText(text string) string {
	const suffix = "[truncated]"
	if len(text) <= 8192 {
		return text
	}
	text = text[:8192-len(suffix)]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text + suffix
}

type Usage struct {
	Ready       int            `json:"ready"`
	Plan        int            `json:"plan"`
	Execute     int            `json:"execute"`
	Review      int            `json:"review"`
	Release     int            `json:"release"`
	PerApprover map[string]int `json:"per_approver"`
}

func (s *State) Usage() Usage {
	return s.usage("")
}

func (s *State) usage(ws string) Usage {
	u := Usage{PerApprover: map[string]int{}}
	for _, it := range s.Items {
		if ws != "" && it.Workstream != ws {
			continue
		}
		if it.Status == ItemReady {
			u.Ready++
		}
		if it.HoldsPlan {
			u.Plan++
		}
		if it.HoldsRelease {
			u.Release++
		}
	}
	for _, sl := range s.Slices {
		if ws != "" && sl.Workstream != ws {
			continue
		}
		if sl.HoldsExecute {
			u.Execute++
		}
		if sl.HoldsReview {
			u.Review++
		}
		if sl.Status == SliceInReview {
			for _, a := range sl.Approvers {
				u.PerApprover[a]++
			}
		}
	}
	return u
}

func (s *State) itemSlices(itemID string) []*Slice {
	it := s.Items[itemID]
	if it == nil {
		return nil
	}
	out := make([]*Slice, 0, len(it.Slices))
	for _, id := range it.Slices {
		out = append(out, s.Slices[id])
	}
	return out
}

func (s *State) canRefreshInPlanning(it *Item) bool {
	return it.Status == ItemPlanning && len(it.Proposal) == 0 && it.PlanRunID == "" && len(it.Slices) == 0 && it.PlanApprovedBy == "" && it.AutoApproval == nil && len(s.openFlagsFor(Subject{Kind: SubjectItem, ID: it.ID})) == 0
}

func (s *State) openFlagsFor(sub Subject) []*Flag {
	var out []*Flag
	for _, f := range s.Flags {
		if !f.Closed && f.Subject == sub {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func flagIDLess(left, right string) bool {
	return len(left) < len(right) || len(left) == len(right) && left < right
}

func (s *State) lastAsk(sliceID string, ask AskType) *Flag {
	sub := Subject{Kind: SubjectSlice, ID: sliceID}
	var latest *Flag
	for _, f := range s.Flags {
		if f.Subject == sub && f.Ask == ask && (latest == nil || flagIDLess(latest.ID, f.ID)) {
			latest = f
		}
	}
	return latest
}

func (s *State) Inbox(owner string) []*Flag {
	var out []*Flag
	for _, f := range s.Flags {
		if !f.Closed && f.Owner == owner {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RaisedAt.Equal(out[j].RaisedAt) {
			return out[i].RaisedAt.Before(out[j].RaisedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *State) readyItemsByPriority() []*Item {
	var out []*Item
	for _, it := range s.Items {
		if it.Status == ItemReady {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Workstream != out[j].Workstream {
			return out[i].Workstream < out[j].Workstream
		}
		if out[i].Front != out[j].Front {
			return out[i].Front
		}
		if out[i].Rank != out[j].Rank {
			return out[i].Rank < out[j].Rank
		}
		return out[i].ID < out[j].ID
	})
	positions := map[string]int{}
	indices := map[string]int{}
	for _, it := range out {
		indices[it.ID] = positions[it.Workstream]
		positions[it.Workstream]++
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := out[i], out[j]
		if left.Front != right.Front {
			return left.Front
		}
		return crossLess(indices[left.ID], indices[right.ID], left, right, left.ID, right.ID)
	})
	return out
}

func (s *State) claimableByPriority(runner string, assigned bool) []*Slice {
	queues := map[string][]*Slice{}
	count := 0
	for _, sl := range s.Slices {
		if sl.claimable() && assignmentBlock(s.Items[sl.ItemID], runner, assigned) == "" &&
			len(s.waitsOnItems(sl)) == 0 && len(s.holdAsks(sl)) == 0 {
			queues[sl.Workstream] = append(queues[sl.Workstream], sl)
			count++
		}
	}
	if count == 0 {
		return nil
	}
	held := func(sl *Slice) bool { return sl.HoldsExecute || sl.HoldsReview }
	priority := func(left, right *Slice) int {
		if left.Rework != right.Rework {
			return prefer(left.Rework)
		}
		if held(left) != held(right) {
			return prefer(held(left))
		}
		if left.Front != right.Front {
			return prefer(left.Front)
		}
		return 0
	}
	heads := claimHeads{less: func(left, right claimQueue) bool {
		first, second := left.slices[left.position], right.slices[right.position]
		if order := priority(first, second); order != 0 {
			return order < 0
		}
		return crossLess(left.position, right.position, s.Items[first.ItemID], s.Items[second.ItemID], first.ID, second.ID)
	}}
	for workstream, queue := range queues {
		olderFirst := s.Workstreams[workstream].MergeSettings().LandOlderFirst
		slices.SortFunc(queue, func(left, right *Slice) int {
			if olderFirst {
				leftConflict := left.Rework && left.ReworkReason == ResumeConflictsWithBase
				rightConflict := right.Rework && right.ReworkReason == ResumeConflictsWithBase
				if leftConflict != rightConflict {
					return prefer(leftConflict)
				}
				if leftConflict {
					if order := comparePRAge(left.PR, right.PR); order != 0 {
						return order
					}
				}
			}
			if order := priority(left, right); order != 0 {
				return order
			}
			if order := cmp.Compare(s.Items[left.ItemID].Rank, s.Items[right.ItemID].Rank); order != 0 {
				return order
			}
			if order := cmp.Compare(left.ItemID, right.ItemID); order != 0 {
				return order
			}
			return cmp.Compare(left.Seq, right.Seq)
		})
		heads.queues = append(heads.queues, claimQueue{slices: queue})
	}
	heap.Init(&heads)
	out := make([]*Slice, 0, count)
	for heads.Len() != 0 {
		winner := &heads.queues[0]
		out = append(out, winner.slices[winner.position])
		winner.position++
		if winner.position == len(winner.slices) {
			heap.Pop(&heads)
		} else {
			heap.Fix(&heads, 0)
		}
	}
	return out
}

func prefer(first bool) int {
	if first {
		return -1
	}
	return 1
}

func comparePRAge(left, right *PR) int {
	age := func(pr *PR) (time.Time, int) {
		if pr == nil {
			return time.Time{}, 0
		}
		return pr.FirstSeenAt, max(pr.Number, 0)
	}
	leftTime, leftNumber := age(left)
	rightTime, rightNumber := age(right)
	if leftTime.IsZero() != rightTime.IsZero() {
		return prefer(!leftTime.IsZero())
	}
	if order := leftTime.Compare(rightTime); order != 0 {
		return order
	}
	if (leftNumber > 0) != (rightNumber > 0) {
		return prefer(leftNumber > 0)
	}
	return cmp.Compare(leftNumber, rightNumber)
}

type claimQueue struct {
	slices   []*Slice
	position int
}

type claimHeads struct {
	queues []claimQueue
	less   func(left, right claimQueue) bool
}

func (h claimHeads) Len() int           { return len(h.queues) }
func (h claimHeads) Less(i, j int) bool { return h.less(h.queues[i], h.queues[j]) }
func (h claimHeads) Swap(i, j int)      { h.queues[i], h.queues[j] = h.queues[j], h.queues[i] }
func (h *claimHeads) Push(value any)    { h.queues = append(h.queues, value.(claimQueue)) }
func (h *claimHeads) Pop() any {
	last := len(h.queues) - 1
	queue := h.queues[last]
	h.queues[last] = claimQueue{}
	h.queues = h.queues[:last]
	return queue
}

func crossLess(leftPosition, rightPosition int, left, right *Item, leftID, rightID string) bool {
	if leftPosition != rightPosition {
		return leftPosition < rightPosition
	}
	if !left.AddedAt.Equal(right.AddedAt) {
		return left.AddedAt.Before(right.AddedAt)
	}
	if left.Workstream != right.Workstream {
		return left.Workstream < right.Workstream
	}
	return leftID < rightID
}

const DefaultWorkstream = "default"

type Workstream struct {
	Collaborators       []string  `json:"-"`
	CollaboratorsSeeded bool      `json:"-"`
	Archived            bool      `json:"archived,omitempty"`
	ArchivedAt          time.Time `json:"archived_at,omitzero"`
	defaults            *settingDefaults
	stored              storedSettings
	OwnPlanGate         *PlanGate                    `json:"-"`
	OwnRelease          PartialReleaseSettings       `json:"-"`
	OwnMerge            PartialMergeSettings         `json:"-"`
	OwnReview           PartialReviewSettings        `json:"-"`
	OwnLimits           PartialLimits                `json:"-"`
	Owners              []string                     `json:"owners,omitempty"`
	OwnersSeeded        bool                         `json:"-"`
	RuntimeMembers      []string                     `json:"-"`
	Sources             map[string]*StoredSource     `json:"sources,omitempty"`
	Dispatchers         map[string]*StoredDispatcher `json:"dispatchers,omitempty"`
	Publishers          map[string]*StoredPublisher  `json:"publishers,omitempty"`
	Paused              map[string]bool              `json:"-"`
	Repos               []string                     `json:"repos,omitempty"`
	Groups              []string                     `json:"groups,omitempty"`
	RunAs               string                       `json:"run_as,omitempty"`
	OwnerOnClaim        string                       `json:"owner_on_claim,omitempty"`
	AdoptLabel          string                       `json:"adopt_label,omitempty"`
	Name                string                       `json:"name"`
	CreatedAt           time.Time                    `json:"created_at,omitzero"`
}

func (ws Workstream) Limits() StageLimits {
	return resolveSettings(limitFields, ws.settingDefaults().inheritedLimits(), ws.OwnLimits)
}

type StageUsage = StageLimits

func (s *State) StageUsage(ws string) StageUsage {
	u := s.usage(ws)
	return StageUsage{Ready: u.Ready, Plan: u.Plan, Execute: u.Execute, Review: u.Review, Release: u.Release}
}

type WorkstreamView struct {
	Collaborators    []string          `json:"collaborators"`
	Archived         bool              `json:"archived,omitempty"`
	ArchivedAt       time.Time         `json:"archived_at,omitzero"`
	Sources          map[string]string `json:"sources"`
	PlanGate         PlanGate          `json:"plan_gate"`
	Owners           []string          `json:"owners,omitempty"`
	Members          []MemberView      `json:"members"`
	AccessRequesters []string          `json:"access_requesters,omitempty"`
	AccessPending    int               `json:"access_pending,omitempty"`
	Release          ReleaseSettings   `json:"release"`
	Repos            []string          `json:"repos,omitempty"`
	Groups           []string          `json:"groups,omitempty"`
	Merge            MergeSettings     `json:"merge"`
	Review           ReviewSettings    `json:"review"`
	RunAs            string            `json:"run_as,omitempty"`
	OwnerOnClaim     string            `json:"owner_on_claim"`
	AdoptLabel       string            `json:"adopt_label,omitempty"`
	Name             string            `json:"name"`
	Limits           StageLimits       `json:"limits"`
	Usage            StageUsage        `json:"usage"`
}

func (s *State) WorkstreamViews() []WorkstreamView {
	out := make([]WorkstreamView, 0, len(s.Workstreams))
	for name, ws := range s.Workstreams {
		out = append(out, WorkstreamView{Archived: ws.Archived, ArchivedAt: ws.ArchivedAt, Owners: ws.Owners, Repos: ws.Repos, Groups: slices.Clone(ws.Groups), Name: name, Limits: ws.Limits(), Usage: s.StageUsage(name), AdoptLabel: ws.AdoptLabel, RunAs: ws.RunAs, OwnerOnClaim: ws.OwnerOnClaimSetting(), Review: ws.ReviewSettings(), Merge: ws.MergeSettings(), Release: ws.ReleaseSettings(), PlanGate: ws.PlanGateSetting(), Sources: ws.SourcesForSettings()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s Slice) ClaimedAt() time.Time {
	if len(s.RunWindows) == 0 {
		return time.Time{}
	}
	return s.RunWindows[len(s.RunWindows)-1].Start
}
