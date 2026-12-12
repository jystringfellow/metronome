package flow

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Event struct {
	Seq   int64           `json:"seq"`
	ID    string          `json:"id"`
	Type  string          `json:"type"`
	At    time.Time       `json:"at"`
	Actor string          `json:"actor"`
	Data  json.RawMessage `json:"data"`
	Auth  *EventAuth      `json:"auth,omitempty"`
}

type EventAuth struct {
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
	RunToken string `json:"run_token,omitempty"`
	Request  string `json:"request,omitempty"`
}

const (
	EvPRAdopted                 = "pr_adopted"
	EvWorkstreamAdoptLabelSet   = "workstream_adopt_label_set"
	EvWorkstreamRunAsSet        = "workstream_run_as_set"
	EvWorkstreamCreated         = "workstream_created"
	EvWorkstreamLimitsSet       = "workstream_limits_set"
	EvItemAdded                 = "item_added"
	EvItemUpdated               = "item_updated"
	EvItemPRsObserved           = "item_prs_observed"
	EvItemOwnerChanged          = "item_owner_changed"
	EvItemSourceOwnerNormalised = "item_source_owner_normalised"
	EvItemAssigned              = "item_assigned"
	EvItemUnassigned            = "item_unassigned"
	EvItemHandedOff             = "item_handed_off"
	EvItemHandoffTakenBack      = "item_handoff_taken_back"
	EvItemShelved               = "item_shelved"
	EvItemUnlisted              = "item_unlisted"
	EvItemRestored              = "item_restored"
	EvItemSourceAdopted         = "item_source_adopted"
	EvPlanStarted               = "plan_started"
	EvPlanClaimed               = "plan_claimed"
	EvWorkstreamReposSet        = "workstream_repos_set"
	EvWorkstreamGroupsSet       = "workstream_groups_set"
	EvPlanProposed              = "plan_proposed"
	EvPlanApproved              = "plan_approved"
	EvPlanDropped               = "plan_dropped"
	EvItemParked                = "item_parked"
	EvFlagRaised                = "flag_raised"
	EvActionProposed            = "action_proposed"
	EvActionConfirmed           = "action_confirmed"
	EvActionClosed              = "action_closed"
	EvSlackDelivery             = "slack_delivery"
	EvSlackAskMessage           = "slack_ask_message"
	EvSlackDigestSent           = "slack_digest_sent"
	EvPersonSettingSet          = "person_setting_set"
	EvFlagResolved              = "flag_resolved"
	EvFlagTimedOut              = "flag_timed_out"
	EvSliceClaimed              = "slice_claimed"
	EvRunTokenIssued            = "run_token_issued"
	EvHeartbeat                 = "heartbeat"
	EvTickRequestBound          = "tick_request_bound"
	EvRunClosed                 = "run_closed"
	EvRemoteTaskRecorded        = "remote_task_recorded"
	EvDispatchTokensRecorded    = "dispatch_tokens_recorded"
	EvSliceParked               = "slice_parked"
	EvPROpened                  = "pr_opened"
	EvChecksCompleted           = "checks_completed"
	EvPRReadyForReview          = "pr_ready_for_review"
	EvPRApproved                = "pr_approved"
	EvPRApprovalsRecorded       = "pr_approvals_recorded"
	EvApprovalWithdrawn         = "approval_withdrawn"
	EvPRChangesRequested        = "pr_changes_requested"
	EvReworkFixed               = "rework_fixed"
	EvReworkCleared             = "rework_cleared"
	EvReworkMerged              = "rework_merged"
	EvWaitsNotified             = "waits_notified"
	EvRuleAdded                 = "rule_added"
	EvRuleRemoved               = "rule_removed"
	EvRuleShared                = "rule_shared"
	EvRuleUnshared              = "rule_unshared"
	EvRuleMatchesNotified       = "rule_matches_notified"
	EvPREnded                   = "pr_ended"
	EvPRNoticesRecorded         = "pr_notices_recorded"
	EvPRStageNoticesRecorded    = "pr_stage_notices_recorded"
	EvTeamNoticeStateUpdated    = "team_notice_state_updated"
	EvPRReopened                = "pr_reopened"
	EvPRRouted                  = "pr_routed"
	EvItemAwaitsRelease         = "item_awaits_release"
	EvReleaseSlotTaken          = "release_slot_taken"
	EvReleaseSlotHeld           = "release_slot_held"
	EvReleaseSlotFreed          = "release_slot_freed"
	EvSliceReleasePending       = "slice_release_pending"
	EvPRMerged                  = "pr_merged"
	EvItemDone                  = "item_done"
	EvSliceDropped              = "slice_dropped"
	EvItemDropped               = "item_dropped"
	EvReleaseDone               = "release_done"
)

const (
	CloseFlagged      = "flagged"
	CloseSubmitted    = "submitted"
	CloseReleased     = "released"
	CloseLeaseExpired = "lease_expired"
	CloseProposed     = "proposed"
	CloseSuperseded   = "superseded"
	CloseSliceDropped = "slice_dropped"
)

type itemAdded struct {
	Source         string      `json:"source,omitempty"`
	SourceTarget   string      `json:"source_target,omitempty"`
	Criteria       []string    `json:"criteria,omitempty"`
	After          []string    `json:"after,omitempty"`
	PRs            []string    `json:"prs,omitempty"`
	PRsComplete    bool        `json:"prs_complete,omitempty"`
	Workstream     string      `json:"workstream,omitempty"`
	ItemID         string      `json:"item_id"`
	Ref            string      `json:"ref"`
	Title          string      `json:"title"`
	Intent         string      `json:"intent"`
	Details        string      `json:"details,omitempty"`
	Labels         []string    `json:"labels,omitempty"`
	Owner          string      `json:"owner"`
	OwnerDefaulted bool        `json:"owner_defaulted,omitempty"`
	Value          float64     `json:"value"`
	PredictedTier  int         `json:"predicted_tier"`
	Rank           int         `json:"rank"`
	Slices         []SliceSpec `json:"slices,omitempty"`
	TierDefaulted  bool        `json:"tier_defaulted,omitempty"`
	Started        string      `json:"started,omitempty"`
	Takeover       *Takeover   `json:"takeover,omitempty"`
}

type itemRef struct {
	ItemID string `json:"item_id"`
}

type planStarted struct {
	ItemID     string `json:"item_id"`
	Workstream string `json:"workstream"`
	PlanPreconditions
	ExpectedAuthored *PlanStartAuthored `json:"expected_authored,omitempty"`
}

type planDropped struct {
	ItemID string `json:"item_id"`
	PlanPreconditions
}

type itemAssigned struct {
	ItemID string `json:"item_id"`
	Runner string `json:"runner"`
}

type itemSourceOwnerNormalised struct {
	ItemID   string `json:"item_id"`
	Previous string `json:"previous"`
	Owner    string `json:"owner"`
}

type itemOwnerChanged struct {
	Flags    []string `json:"flags,omitempty"`
	ItemID   string   `json:"item_id"`
	Owner    string   `json:"owner"`
	Previous string   `json:"previous"`
	Source   bool     `json:"source,omitempty"`
	Driver   bool     `json:"driver,omitempty"`
	Approver bool     `json:"approver,omitempty"`
}

type itemSourceAdopted struct {
	Workstream   string `json:"workstream"`
	ItemID       string `json:"item_id"`
	Ref          string `json:"ref"`
	FromSource   string `json:"from_source"`
	FromTarget   string `json:"from_target"`
	Source       string `json:"source"`
	SourceTarget string `json:"source_target"`
}

type itemUpdated struct {
	Criteria       []string     `json:"criteria,omitempty"`
	After          []string     `json:"after,omitempty"`
	PRs            []string     `json:"prs,omitempty"`
	PRsComplete    bool         `json:"prs_complete,omitempty"`
	ItemID         string       `json:"item_id"`
	Rank           int          `json:"rank,omitempty"`
	Title          string       `json:"title"`
	Intent         string       `json:"intent"`
	Details        string       `json:"details,omitempty"`
	Labels         []string     `json:"labels,omitempty"`
	Started        string       `json:"started,omitempty"`
	Takeover       *Takeover    `json:"takeover,omitempty"`
	ImportedSlices *[]SliceSpec `json:"imported_slices,omitempty"`
}

type itemShelved struct {
	ItemID    string `json:"item_id"`
	Reason    string `json:"reason"`
	ClaimedBy string `json:"claimed_by,omitempty"`
}

const (
	proposalRun      = "run"
	proposalHand     = "hand"
	proposalBacklog  = "backlog"
	proposalClaimant = "claimant"
	proposalImported = "imported"
)

type planProposed struct {
	Skill     *SkillPin      `json:"skill_pin,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	RunnerID  string         `json:"runner_id,omitempty"`
	ItemID    string         `json:"item_id"`
	Slices    []SliceSpec    `json:"slices"`
	Decisions []PlanDecision `json:"decisions,omitempty"`
	Approver  string         `json:"approver"`
	Source    string         `json:"source,omitempty"`
}

type planApproved struct {
	*SlackDecisionAudit `json:",omitempty"`
	Revision            int64              `json:"revision,omitempty"`
	ItemID              string             `json:"item_id"`
	ConfirmedTier       int                `json:"confirmed_tier"`
	SliceIDs            []string           `json:"slice_ids"`
	Overrides           []DecisionOverride `json:"overrides,omitempty"`
	RequestedTier       *int               `json:"requested_tier,omitempty"`
}

type flagRaised struct {
	UnconfirmedRemote *UnconfirmedRemoteHold `json:"unconfirmed_remote,omitempty"`
	DroppedPR         *DroppedPRObservation  `json:"dropped_pr,omitempty"`
	CriteriaRevision  int64                  `json:"criteria_revision,omitempty"`
	FlagID            string                 `json:"flag_id"`
	Subject           Subject                `json:"subject"`
	Ask               AskType                `json:"ask"`
	Question          string                 `json:"question"`
	Owner             string                 `json:"owner"`
	TimeoutAt         time.Time              `json:"timeout_at"`
}

type flagResolution string

const (
	flagAnswered            flagResolution = "answered"
	flagClosedWithoutAnswer flagResolution = "closed_without_answer"
	itemParkedAnswer                       = "item parked"
)

type flagResolved struct {
	*SlackDecisionAudit `json:",omitempty"`
	Owner               string         `json:"owner,omitempty"`
	FlagID              string         `json:"flag_id"`
	Answer              string         `json:"answer"`
	Resolution          flagResolution `json:"resolution,omitempty"`
}

type flagRef struct {
	FlagID string `json:"flag_id"`
}

type sliceClaimed struct {
	BundleHash     string          `json:"bundle_hash,omitempty"`
	SkillPin       *SkillPin       `json:"skill_pin,omitempty"`
	GitHubLogin    string          `json:"github_login,omitempty"`
	ReviewSettings *ReviewSettings `json:"review_settings,omitempty"`
	PushRepo       string          `json:"push_repo,omitempty"`
	Dispatcher     *DispatcherRef  `json:"dispatcher,omitempty"`
	TokenHash      string          `json:"token_hash,omitempty"`
	RunAs          string          `json:"run_as,omitempty"`
	AssignedTo     string          `json:"assigned_to,omitempty"`
	AssignedBy     string          `json:"assigned_by,omitempty"`
	Workstream     string          `json:"workstream,omitempty"`
	RunID          string          `json:"run_id"`
	SliceID        string          `json:"slice_id"`
	RunnerID       string          `json:"runner_id"`
	LeaseUntil     time.Time       `json:"lease_until"`
	TakesExecute   bool            `json:"takes_execute"`
	TakesReview    bool            `json:"takes_review"`
}

type heartbeat struct {
	RunID      string    `json:"run_id"`
	LeaseUntil time.Time `json:"lease_until"`
	Note       string    `json:"note"`
}

type runClosed struct {
	RemoteTerminated bool               `json:"remote_terminated,omitempty"`
	Request          *handoffRequestRef `json:"request,omitempty"`
	Note             string             `json:"note,omitempty"`
	RunID            string             `json:"run_id"`
	Reason           string             `json:"reason"`
	Branch           string             `json:"branch,omitempty"`
	Via              string             `json:"via,omitempty"`
	ItemID           string             `json:"item_id,omitempty"`
	HandoffID        string             `json:"handoff_id,omitempty"`
	Head             string             `json:"head_sha,omitempty"`
}

type sliceRef struct {
	SliceID string `json:"slice_id"`
}

type prReadyForReview struct {
	SliceID   string `json:"slice_id"`
	AfterHold bool   `json:"after_hold,omitempty"`
}

type prOpened struct {
	SliceID      string    `json:"slice_id"`
	Repo         string    `json:"repo"`
	Number       int       `json:"number"`
	HeadSHA      string    `json:"head_sha"`
	CommandsFrom time.Time `json:"commands_from,omitzero"`
	AnyTime      bool      `json:"feedback_any_time,omitempty"`
}

type checksCompleted struct {
	SliceID string `json:"slice_id"`
	HeadSHA string `json:"head_sha"`
	Success bool   `json:"success"`
	Ready   bool   `json:"ready,omitempty"`
}

type prApproved struct {
	Kind        string `json:"approved_kind,omitempty"`
	SliceID     string `json:"slice_id"`
	HeadSHA     string `json:"head_sha"`
	By          string `json:"by"`
	KeepsReview bool   `json:"keeps_review"`
}

type prChangesRequested struct {
	RunnerNotes     []ReviewComment `json:"runner_notes,omitempty"`
	Comments        []ReviewComment `json:"comments,omitempty"`
	SliceID         string          `json:"slice_id"`
	By              string          `json:"by"`
	Overflow        []ReviewComment `json:"overflow,omitempty"`
	OverflowOmitted int             `json:"overflow_omitted,omitempty"`
}

type reworkFixed struct {
	SliceID string `json:"slice_id"`
	HeadSHA string `json:"head_sha"`
	By      string `json:"by,omitempty"`
	AnyTime bool   `json:"feedback_any_time,omitempty"`
}

type reworkMerged = reworkFixed

type prMerged struct {
	SliceID     string `json:"slice_id"`
	FreesReview bool   `json:"frees_review,omitempty"`
	MergeDetails
}

type approvalWithdrawn struct {
	ClearApproved bool   `json:"clear_approved,omitempty"`
	SliceID       string `json:"slice_id"`
	WithdrawnSHA  string `json:"withdrawn_sha"`
	HeadSHA       string `json:"head_sha"`
}

func (s *State) Apply(e Event) error {
	if err := s.apply(e); err != nil {
		return fmt.Errorf("apply %s %s: %w", e.Type, e.ID, err)
	}
	for _, sl := range s.Slices {
		if hold := sl.ReviewHold; hold != nil && !sl.onReviewHoldHead(hold.Repo, hold.Number, hold.Head) {
			sl.ReviewHold = nil
			sl.ReviewHoldGen++
		}
	}
	s.seen[e.ID] = struct{}{}
	s.lastEvent = e
	if e.Seq > s.lastSeq {
		s.lastSeq = e.Seq
	}
	return nil
}

var errUnknownEventType = errors.New("unknown event type")

// KnownEventType reports whether replay recognizes the type, independent of payload validity.
func KnownEventType(eventType string) bool {
	return !errors.Is(NewState().apply(Event{Type: eventType}), errUnknownEventType)
}

func (s *State) apply(e Event) error {
	switch e.Type {
	case EvSkillFetchFailed:
		var p skillFetchFailed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		if s.SkillFailures == nil {
			s.SkillFailures = map[string]bool{}
		}
		s.SkillFailures[p.Pin.Digest] = true
	case EvSkillRegistered, EvSkillUpdated, EvSkillRemoved:
		var p skillChange
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		if s.Skills == nil {
			s.Skills = map[string]SkillPin{}
		}
		if e.Type == EvSkillRemoved {
			delete(s.Skills, p.Name)
		} else {
			s.Skills[p.Name] = p.Pin
		}
		if e.Type != EvSkillRemoved && p.ByReference {
			if s.SkillsByReference == nil {
				s.SkillsByReference = map[string]bool{}
			}
			s.SkillsByReference[p.Name] = true
		} else {
			delete(s.SkillsByReference, p.Name)
		}
	case EvCriteriaRevised, EvCriteriaPRSynced:
		return s.applyCriteria(e)
	case EvTriageAskRecorded, EvTriageAskCleared:
		return s.applyTriageAsk(e)
	case EvReviewHoldRecorded, EvReviewHoldCleared:
		return s.applyReviewHold(e)
	case EvTickRequestBound:
		return nil
	case EvPlanDecided, EvAmendQueued, EvAmendStarted, EvAmendProposed, EvAmendApproved, EvAmendDeclined, EvAmendParked, EvAmendCancelled:
		return s.applyAmend(e)
	case EvActionProposed, EvActionConfirmed, EvActionClosed:
		return s.applyProposal(e)
	case EvSlackDelivery:
		return s.applySlackDelivery(e)
	case EvSlackAskMessage:
		return s.applySlackAskMessage(e)
	case EvSlackDigestSent:
		return s.applySlackDigestSent(e)
	case EvPersonSettingSet:
		return s.applyPersonSetting(e)
	case EvAccessRequested, EvAccessApproved, EvAccessDeclined, EvAccessWithdrawn:
		return s.applyAccess(e)
	case EvOwnerAdded, EvOwnerRemoved, EvOwnersSeeded, EvMemberAdded, EvMemberRemoved, EvCollaboratorAdded, EvCollaboratorRemoved, EvCollaboratorsSeeded, EvSourceSet, EvSourceRemoved, EvDispatcherSet, EvDispatcherTuned, EvDispatcherUpdatePending, EvDispatcherCancelRecorded, EvDispatcherRemoved,
		EvDispatcherPaused, EvDispatcherResumed, EvPublisherSet, EvPublisherRemoved, EvPublisherPaused, EvPublisherResumed:
		return s.applyManagement(e)
	case EvWorkstreamRunAsSet:
		var p runAsSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		ws.RunAs = p.RunAs
	case EvWorkstreamOwnerOnClaimSet:
		var p ownerOnClaimSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if err := ValidateOwnerOnClaim(p.OwnerOnClaim); err != nil {
			return err
		}
		ws.OwnerOnClaim = p.OwnerOnClaim
	case EvWorkstreamAdoptLabelSet:
		var p adoptLabelSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		ws.AdoptLabel = p.Label
	case EvPRAdopted:
		var p prAdopted
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			it = &Item{ID: p.ItemID, Workstream: p.Workstream, Ref: p.Ref, Title: p.Title, Intent: p.Intent, Owner: p.Owner, SourceOwner: p.Owner, Rank: p.Rank, TierDefaulted: p.TierDefaulted, AddedAt: e.At, Labels: []string{}, Slices: []string{}}
			s.Items[it.ID] = it
			s.byRef[it.Ref] = it.ID
		} else if it.Status != ItemReady {
			return fail(CodeConflict, "item %s is not ready", it.ID)
		}
		it.Status, it.ConfirmedTier, it.PredictedTier, it.Front = ItemExecuting, p.ConfirmedTier, p.ConfirmedTier, false
		it.tierConfirmed = !it.TierDefaulted && !p.TierDefaulted
		it.PlanConfirmedTier = false
		it.PlanApprovedBy = ""
		it.planGen++
		s.Slices[p.SliceID] = &Slice{ID: p.SliceID, ItemID: it.ID, Workstream: it.Workstream, Seq: 1, Title: p.SliceTitle, Repo: p.Repo, Criteria: p.Criteria, Approvers: p.Approvers, Status: SlicePROpen, HoldsReview: true, Branch: p.Branch, Version: 1, PR: &PR{Repo: p.Repo, Number: p.Number, HeadSHA: p.HeadSHA, FirstSeenAt: e.At, HeadSeenAt: e.At, FeedbackAnyTime: p.AnyTime}, Adopted: &AdoptedPR{Repo: p.Repo, Number: p.Number, Branch: p.Branch, Author: p.Author}}
		s.Slices[p.SliceID].planGen, s.Slices[p.SliceID].createdSeq = it.planGen, e.Seq
		it.Slices = append(it.Slices, p.SliceID)
		s.Slices[p.SliceID].PushRepo = p.HeadRepo
		if p.HeadRepo == "" {
			s.Slices[p.SliceID].PushRepo = p.Repo
		}
		s.registerPR(s.Slices[p.SliceID], e.At)
	case EvPublisherAdvanced:
		var p publisherAdvanced
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		key := publisherKey(p.Workstream, p.Publisher, p.PublishTarget)
		cursor := s.Publishers[key]
		cursor.Seq = p.Seq
		if p.State != nil {
			cursor.State = p.State
		}
		s.Publishers[key] = cursor
	case EvWorkstreamReleaseSet:
		var p releaseSettingsSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if err := p.Settings.Validate(); err != nil {
			return err
		}
		return replaySettings(releaseFields, &ws.OwnRelease, &ws.stored.release, defaultReleaseSettings, p.Settings, p.Own)
	case EvWorkstreamMergeSet:
		var p mergeSettingsSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		return replaySettings(mergeFields, &ws.OwnMerge, &ws.stored.merge, DefaultMergeSettings(), p.Settings.Normalized(), p.Own)
	case EvWorkstreamPlanGateSet:
		var p planGateSet
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if err := p.Gate.Validate(); err != nil {
			return err
		}
		return replaySettings(planGateFields, &ws.OwnPlanGate, &ws.stored.planGate, DefaultPlanGate(), p.Gate, p.Own)
	case EvWorkstreamReviewSet:
		p := reviewSettingsSet{Settings: ReviewSettings{HoldAskAfterSeconds: DefaultReviewSettings().HoldAskAfterSeconds}}
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if p.Settings.ReadyRequires == "" {
			p.Settings.ReadyRequires = ReadyRequiresChecks
		}
		if p.Settings.PromoteDrafts == "" {
			p.Settings.PromoteDrafts = PromoteDraftsOff
		}
		if p.Settings.RequiredAIReviewers == nil {
			p.Settings.RequiredAIReviewers = []string{}
		}
		if p.Settings.FallbackApprovers == nil {
			p.Settings.FallbackApprovers = []string{}
		}
		if p.Settings.TrustedBots == nil {
			p.Settings.TrustedBots = []string{}
		}
		return replaySettings(reviewFields, &ws.OwnReview, &ws.stored.review, DefaultReviewSettings(), p.Settings, p.Own)
	case EvRepoRenamed:
		return s.applyRepoRenamed(e)
	case EvWorkstreamArchived, EvWorkstreamUnarchived:
		return s.applyArchive(e)
	case EvWorkstreamCreated, EvWorkstreamLimitsSet:
		var p workstreamLimits
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if e.Type == EvWorkstreamCreated {
			if ws != nil {
				return fail(CodeConflict, "workstream %s exists", p.Workstream)
			}
			ws = &Workstream{Name: p.Workstream, defaults: s.defaults, CreatedAt: e.At}
		} else if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		if err := replaySettings(limitFields, &ws.OwnLimits, &ws.stored.limits, ws.settingDefaults().builtInLimits, p.Limits, p.Own); err != nil {
			return err
		}
		s.Workstreams[p.Workstream] = ws
	case EvWorkstreamSettingsInherited:
		var p settingsInherited
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		return ws.inheritSettings(p.Fields)
	case EvItemAdded:
		var p itemAdded
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		if p.Workstream == "" {
			p.Workstream = DefaultWorkstream
		}
		if s.Workstreams[p.Workstream] == nil {
			return errUnknown("workstream", p.Workstream)
		}
		var sourceOwner string
		if !p.OwnerDefaulted {
			sourceOwner = p.Owner
		}
		s.Items[p.ItemID] = &Item{
			Source:       p.Source,
			SourceTarget: intakeTargetFromLegacy(p.SourceTarget),
			Criteria:     slices.Clone(p.Criteria),
			After:        slices.Clone(p.After),
			Workstream:   p.Workstream,
			ID:           p.ItemID, Ref: p.Ref, Title: p.Title, Intent: p.Intent, Owner: p.Owner,
			Details:     p.Details,
			SourceOwner: sourceOwner,
			Labels:      append([]string{}, p.Labels...),
			PRs:         slices.Clone(p.PRs),
			PRsComplete: p.PRsComplete,
			Started:     p.Started,
			Takeover:    p.Takeover,
			Value:       p.Value, PredictedTier: p.PredictedTier, Rank: p.Rank,
			PlannedSlices: p.Slices, TierDefaulted: p.TierDefaulted,
			Status: ItemReady, AddedAt: e.At, Slices: []string{},
			OwnerFromSource: true,
		}
		s.Items[p.ItemID].resetPRCheck()
		if p.Takeover != nil {
			s.Items[p.ItemID].takeoverSeq = e.Seq
		}
		s.byRef[p.Ref] = p.ItemID
	case EvItemSourceAdopted:
		var p itemSourceAdopted
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if p.FromSource != "" {
			key := sourceProvenance{p.Workstream, p.FromSource, intakeTargetFromLegacy(p.FromTarget)}
			if s.adoptedFrom[key] == nil {
				s.adoptedFrom[key] = map[string]int64{}
			}
			s.adoptedFrom[key][p.Ref] = e.Seq
		}
		it.Source, it.SourceTarget, it.sourceAdoptedSeq = p.Source, intakeTargetFromLegacy(p.SourceTarget), e.Seq
	case EvItemSourceOwnerNormalised:
		var p itemSourceOwnerNormalised
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		return s.applySourceOwnerNormalisation(p)
	case EvItemOwnerChanged:
		var p itemOwnerChanged
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		return s.applyOwnerChange(p, e.Seq)
	case EvItemAssigned:
		var p itemAssigned
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		a := &Assignment{Runner: p.Runner, By: e.Actor, At: e.At}
		if e.Auth != nil && e.Auth.RunToken == "" {
			a.Issuer, a.Subject = e.Auth.Issuer, e.Auth.Subject
		}
		it.Assignment, it.HandoffID = a, ""
	case EvItemUnassigned:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Assignment, it.HandoffID = nil, ""
	case EvItemHandedOff:
		var p itemHandedOff
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		h := s.Handoffs[p.HandoffID]
		if h == nil {
			h = &Handoff{ID: p.HandoffID, By: e.Actor, From: p.From, To: p.Runner, Note: p.Note,
				At: e.At, Workstream: p.Workstream, Previous: map[string]*Assignment{}}
			s.Handoffs[h.ID] = h
		}
		h.Items = append(h.Items, it.ID)
		h.Previous[it.ID] = p.PreviousAssignment
		a := &Assignment{Runner: p.Runner, By: e.Actor, At: e.At}
		if e.Auth != nil && e.Auth.RunToken == "" {
			a.Issuer, a.Subject = e.Auth.Issuer, e.Auth.Subject
		}
		it.Assignment, it.HandoffID = a, h.ID
	case EvItemHandoffTakenBack:
		var p itemHandoffTakenBack
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if it.HandoffID != p.HandoffID {
			return fail(CodeConflict, "item %s no longer has handoff %s", it.ID, p.HandoffID)
		}
		it.Assignment, it.HandoffID = p.Restored, ""
	case EvItemUpdated, EvItemRestored:
		var p itemUpdated
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		want := ItemReady
		if e.Type == EvItemRestored {
			want = ItemShelved
		}
		planningRefresh := e.Type == EvItemUpdated && s.canRefreshInPlanning(it)
		if it.Status != want && !planningRefresh {
			return fail(CodeConflict, "item %s is %s, not %s", it.ID, it.Status, want)
		}
		if it.SendBackReason != "" && (it.Intent != p.Intent || it.CriteriaRevision == 0 && !slices.Equal(it.Criteria, p.Criteria)) {
			it.SendBackReasonStale = true
		}
		it.Title, it.Intent = p.Title, p.Intent
		it.Details = p.Details
		if it.CriteriaRevision == 0 {
			it.Criteria = slices.Clone(p.Criteria)
		}
		it.Labels = append([]string{}, p.Labels...)
		if planningRefresh {
			break
		}
		it.Rank = p.Rank
		if e.Type == EvItemRestored || !slices.Equal(it.PRs, p.PRs) || it.PRsComplete != p.PRsComplete {
			it.resetPRCheck()
		}
		it.PRs = slices.Clone(p.PRs)
		it.PRsComplete = p.PRsComplete
		it.After = slices.Clone(p.After)
		it.Started = p.Started
		if p.ImportedSlices != nil {
			it.PlannedSlices = slices.Clone(*p.ImportedSlices)
		}
		if e.Type == EvItemRestored || it.Takeover == nil {
			it.Takeover = p.Takeover
			it.takeoverSeq = 0
			if p.Takeover != nil {
				it.takeoverSeq = e.Seq
			}
		}
		it.Status, it.ShelvedReason, it.ClaimedBy = ItemReady, "", ""
	case EvItemPRsObserved:
		var p prsObserved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if err := it.checkPRObservation(p.ItemID, p.Check); err != nil {
			return err
		}
		if p.Unknown {
			it.resetPRCheck()
			it.PRUnknown = true
		} else {
			it.PRObserved, it.PRUnknown = slices.Clone(p.Observed), false
		}
	case EvItemShelved:
		var p itemShelved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if it.Status != ItemReady {
			return fail(CodeConflict, "item %s is %s, not ready", it.ID, it.Status)
		}
		it.Status, it.ShelvedReason, it.ClaimedBy = ItemShelved, p.Reason, p.ClaimedBy
		it.resetPRCheck()
	case EvItemUnlisted:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		if it.Status != ItemShelved {
			return fail(CodeConflict, "item %s is %s, not shelved", it.ID, it.Status)
		}
		it.ShelvedReason, it.ClaimedBy = "missing", ""
	case EvPlanStarted:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsPlan, it.Front = ItemPlanning, true, false
	case EvPlanProposed:
		var p planProposed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		it.ProposalSkill = p.Skill
		it.Proposal, it.Approver = p.Slices, p.Approver
		it.ProposalDecisions = p.Decisions
		if p.Source == proposalImported {
			it.importOffered = slices.Clone(p.Slices)
		}
		it.ProposalRevision = e.Seq
		it.ApprovedRevision = 0
		it.ApprovalOverrides = nil
		it.ProposalFlag = ""
		it.PlanStalledAt = time.Time{}
		it.ProposalRun, it.ProposedBy = p.RunID, ""
		it.ProposalRunner = ""
		it.ProposalSource, it.HandProposer = p.Source, ""
		if p.RunID != "" {
			it.ProposedBy = e.Actor
			switch p.Source {
			case proposalRun, "":
				it.ProposalSource = proposalRun
				it.ProposalRunner = p.RunnerID
			default:
				it.ProposalSource = proposalClaimant
			}
		} else {
			if it.ProposalSource == "" {
				it.ProposalSource = proposalHand
				if legacyBacklogProposal(s.lastEvent, e, it, p.Slices) {
					it.ProposalSource = proposalBacklog
				}
			}
			if it.ProposalSource == proposalHand {
				it.HandProposer = e.Actor
			}
		}
	case EvPlanApproved:
		var p planApproved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		it.Status, it.HoldsPlan, it.PredictedTier = ItemExecuting, false, p.ConfirmedTier
		it.planGen++
		it.PlanApprovedBy = e.Actor
		it.PlanConfirmedTier = true
		it.ApprovedRevision = it.ProposalRevision
		it.ApprovalOverrides = p.Overrides
		it.Decisions = answerDecisions(it.ProposalDecisions, p.Overrides, e.Actor, e.At)
		it.withdrawnDecisions = nil
		it.DecisionRevision = 0
		if len(it.Decisions) > 0 {
			it.DecisionRevision = it.ApprovedRevision
		}
		it.PlanResume, it.PlanStalledAt = "", time.Time{}
		it.ConfirmedTier = p.ConfirmedTier
		it.tierConfirmed = true
		for i, spec := range it.Proposal {
			if i >= len(p.SliceIDs) {
				return fmt.Errorf("plan approval for %s is missing slice %d", it.ID, i+1)
			}
			id := p.SliceIDs[i]
			var after []string
			for _, position := range spec.After {
				if position < 1 || position > len(p.SliceIDs) || position > len(it.Proposal) {
					return fmt.Errorf("slice %s lists invalid after position %d", id, position)
				}
				after = append(after, p.SliceIDs[position-1])
			}
			s.Slices[id] = &Slice{
				planGen: it.planGen, createdSeq: e.Seq,
				Notes:     spec.Notes,
				SourceRef: spec.SourceRef, SourcePRs: slices.Clone(spec.PRs),
				Workstream: it.Workstream,
				ID:         id, ItemID: it.ID, Seq: i + 1, Title: spec.Title, Repo: spec.Repo,
				Criteria: spec.Criteria, Approvers: spec.Approvers, Status: SliceQueued,
				After: after, WaitsOn: slices.Clone(after), AfterItems: slices.Clone(spec.AfterItems),
				Release: spec.Release,
			}
			s.restoreCriteriaGeneration(it, s.Slices[id], e)
			it.Slices = append(it.Slices, id)
		}
		it.Proposal = nil
		it.ProposalDecisions = nil
		it.ProposalSkill = nil
		it.ProposalSource, it.HandProposer, it.ProposalRunner = "", "", ""
	case EvPlanAutoApproved:
		var p planAutoApproved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if it.Status != ItemExecuting {
			return fmt.Errorf("automatic plan approval for %s requires an executing item", it.ID)
		}
		it.AutoApproval = &AutoApproval{RunID: p.RunID, Gate: p.Gate, Tier: p.Tier, NoticeID: p.NoticeID, At: e.At}
		it.PlanApprovedBy = ""
	case EvPlanDeclined:
		var p planDeclined
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if it.Status != ItemPlanning || len(it.Proposal) == 0 {
			return fmt.Errorf("decline for %s requires a pending plan", it.ID)
		}
		it.Proposal = nil
		it.ProposalDecisions = nil
		it.ProposalSkill = nil
		it.ApprovedRevision = 0
		it.ApprovalOverrides = nil
		it.ProposalSource, it.HandProposer, it.ProposalRunner = "", "", ""
		it.ProposedBy, it.ProposalRun = "", ""
		it.PlanSentBack, it.SendBackReason = true, p.Reason
		it.SendBackReasonStale = false
		it.PlanResume, it.PlanStalledAt = ResumeSentBack, e.At
	case EvPlanSentBack:
		var p planSentBack
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		if (it.AutoApproval == nil && it.PlanApprovedBy == "") || !slices.Equal(it.Slices, p.SliceIDs) {
			return fmt.Errorf("send-back for %s does not match a withdrawable plan", it.ID)
		}
		if err := s.checkPlanSendBack(it); err != nil {
			return err
		}
		if it.AutoApproval == nil {
			if err := s.checkNoSlicePR(it); err != nil {
				return err
			}
		}
		var withdrawn []*Flag
		for _, flag := range s.Flags {
			if flag.Subject.Kind != SubjectSlice || !slices.Contains(p.SliceIDs, flag.Subject.ID) {
				continue
			}
			if !flag.Closed {
				return fmt.Errorf("send-back for %s leaves slice ask %s open", it.ID, flag.ID)
			}
			withdrawn = append(withdrawn, flag)
		}
		for _, flag := range withdrawn {
			flag.withdrawn = true
		}
		for _, id := range p.SliceIDs {
			if it.RetiredCriteria == nil {
				it.RetiredCriteria = map[string]RetiredCriteria{}
			}
			sl := s.Slices[id]
			if sl == nil {
				continue
			}
			it.RetiredCriteria[id] = RetiredCriteria{Criteria: slices.Clone(sl.Criteria), CriteriaMetadata: sl.CriteriaMetadata.Clone()}
			delete(s.Slices, id)
		}
		it.Slices = []string{}
		it.Status, it.HoldsPlan, it.ConfirmedTier = ItemPlanning, true, 0
		it.tierConfirmed = false
		it.PlanConfirmedTier = false
		it.AutoApproval, it.PlanApprovedBy = nil, ""
		it.ApprovedRevision, it.DecisionRevision = 0, 0
		it.ApprovalOverrides = nil
		it.Decisions = nil
		it.PlanSentBack, it.SendBackReason = true, p.Reason
		it.SendBackReasonStale = false
		it.PlanResume, it.PlanStalledAt = ResumeSentBack, e.At
		if p.Queued {
			it.Status, it.HoldsPlan, it.Front, it.PlanStalledAt = ItemReady, false, true, time.Time{}
			it.resetPRCheck()
		}
	case EvPlanDropped:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		for _, sl := range s.itemSlices(it.ID) {
			sl.PendingCriteriaSync = nil
		}
		it.Status, it.HoldsPlan, it.Proposal = ItemDropped, false, nil
		it.ProposalDecisions = nil
		it.ProposalSkill = nil
		it.withdrawnDecisions = nil
		it.PlanApprovedBy = ""
		it.ApprovedRevision = 0
		it.ProposalSource, it.HandProposer, it.ProposalRunner = "", "", ""
		it.PlanStalledAt = time.Time{}
	case EvItemParked:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsPlan, it.Front, it.Proposal = ItemReady, false, true, nil
		it.ProposalDecisions = nil
		it.ProposalSkill = nil
		it.ApprovedRevision = 0
		it.ApprovalOverrides = nil
		it.resetPRCheck()
		if run := s.Runs[it.LastPlanRunID]; run != nil && run.ClosedReason == CloseFlagged && it.PlanStalledAt.IsZero() {
			it.PlanResume = ResumeAskTimedOut
		}
		it.PlanRunID, it.ProposalRun, it.ProposedBy, it.PlanStalledAt = "", "", "", time.Time{}
		it.ProposalSource, it.HandProposer, it.ProposalRunner = "", "", ""
		subject := Subject{Kind: SubjectItem, ID: it.ID}
		for _, flag := range s.Flags {
			if flag.Subject == subject && flag.Outcome == "resolved" && flag.resolution == "" && flag.Answer == itemParkedAnswer &&
				flag.AnsweredBy == e.Actor && flag.AnsweredAt.Equal(e.At) {
				flag.resolution = flagClosedWithoutAnswer
			}
		}
	case EvFlagRaised:
		var p flagRaised
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		if p.DroppedPR != nil {
			sl := s.Slices[p.DroppedPR.SliceID]
			if sl != nil && sl.Status == SliceDropped && sl.PR != nil && sl.PR.Repo == p.DroppedPR.Repo && sl.PR.Number == p.DroppedPR.Number && p.Subject == (Subject{Kind: SubjectItem, ID: sl.ItemID}) {
				sl.DroppedPRMerged = p.DroppedPR
			}
		}
		s.Flags[p.FlagID] = &Flag{
			UnconfirmedRemote: p.UnconfirmedRemote,
			ID:                p.FlagID, Subject: p.Subject, Ask: p.Ask, Question: p.Question,
			Owner: p.Owner, RaisedAt: e.At, TimeoutAt: p.TimeoutAt, CriteriaRevision: p.CriteriaRevision,
		}
		if _, item := s.waitSubject(p.Subject); item != nil {
			s.Flags[p.FlagID].itemID = item.ID
		}
		if p.DroppedPR != nil {
			observation := *p.DroppedPR
			s.Flags[p.FlagID].DroppedPR = &observation
		}
		s.slackAskOwners[p.FlagID] = []slackAskOwner{{person: p.Owner, seq: e.Seq}}
		if p.Subject.Kind == SubjectItem && p.Ask == AskApprove && s.lastEvent.Type == EvPlanProposed {
			var plan planProposed
			if err := json.Unmarshal(s.lastEvent.Data, &plan); err != nil {
				return err
			}
			if plan.ItemID == p.Subject.ID {
				s.Items[plan.ItemID].ProposalFlag = p.FlagID
			}
		}
		if p.Subject.Kind == SubjectItem && p.Ask == AskApprove && s.lastEvent.Type == EvAmendProposed {
			var plan planProposed
			if err := json.Unmarshal(s.lastEvent.Data, &plan); err != nil {
				return err
			}
			if plan.ItemID == p.Subject.ID {
				s.Items[plan.ItemID].Amend.Flag = p.FlagID
			}
		}
		if ws, _ := s.waitSubject(p.Subject); ws != "" {
			s.waitWorkstream["ask:"+p.FlagID] = ws
		}
	case EvFlagResolved:
		var p flagResolved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		f := s.Flags[p.FlagID]
		if f == nil {
			return errUnknown("flag", p.FlagID)
		}
		f.Closed, f.Outcome, f.Answer = true, "resolved", p.Answer
		f.closedRevision = e.Seq
		f.AnsweredBy, f.AnsweredAt = e.Actor, e.At
		f.resolution = p.Resolution
		if p.Resolution == flagAnswered && f.Subject.Kind == SubjectSlice {
			if sl := s.Slices[f.Subject.ID]; sl != nil && sl.TriageAsk != nil && sl.TriageAsk.FlagID == f.ID && !sl.TriageAsk.HasThreads {
				sl.ReviewHandled = append(sl.ReviewHandled, sl.TriageAsk.CommentIDs...)
				sl.TriageAsk.Closed = true
			}
		}
		if f.Subject.Kind == SubjectSlice {
			if sl := s.Slices[f.Subject.ID]; sl != nil && sl.Status == SliceFlagged && len(s.openFlagsFor(f.Subject)) == 0 {
				sl.Status, sl.StalledAt = SliceStalled, e.At
				sl.Resume = ResumeAnswered
			}
		}
		if f.Subject.Kind == SubjectItem {
			it := s.Items[f.Subject.ID]
			if it != nil && it.ReleaseFailure == f.ID {
				it.ReleaseFailure = ""
			}
			if it != nil && it.Status == ItemPlanning && f.Ask != AskApprove && it.PlanRunID == "" && len(it.Proposal) == 0 && len(s.openFlagsFor(f.Subject)) == 0 {
				if it.PlanResume == ResumeSentBack {
					it.PlanStalledAt = e.At
				} else if run := s.Runs[it.LastPlanRunID]; run != nil && run.ClosedReason == CloseFlagged {
					it.PlanResume, it.PlanStalledAt = ResumeAnswered, e.At
				}
			}
			if it != nil && it.Amend != nil && it.Amend.Phase == "queued" && it.HoldsPlan && f.Ask != AskApprove &&
				(it.AutoApproval == nil || f.ID != it.AutoApproval.NoticeID) && len(s.amendAsks(it)) == 0 {
				it.PlanStalledAt = e.At
			}
		}
	case EvFlagTimedOut:
		var p flagRef
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		f := s.Flags[p.FlagID]
		if f == nil {
			return errUnknown("flag", p.FlagID)
		}
		f.Closed, f.Outcome = true, "timed_out"
		f.closedRevision = e.Seq
	case EvWorkstreamReposSet:
		var p workstreamRepos
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		ws.Repos = p.Repos
	case EvWorkstreamGroupsSet:
		var p workstreamGroups
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		ws := s.Workstreams[p.Workstream]
		if ws == nil {
			return errUnknown("workstream", p.Workstream)
		}
		normal, err := NormaliseGroups(p.Groups)
		if err != nil {
			return err
		}
		ws.Groups = normal
	case EvPlanClaimed, EvReleaseClaimed:
		var p itemClaimed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		it := s.Items[p.ItemID]
		if it == nil {
			return errUnknown("item", p.ItemID)
		}
		r := &Run{ID: p.RunID, ItemID: p.ItemID, RunnerID: p.RunnerID, RunAs: p.RunAs, AssignedTo: p.AssignedTo, AssignedBy: p.AssignedBy, StartedAt: e.At, LeaseUntil: p.LeaseUntil, TokenHash: p.TokenHash, Claimant: e.Actor, ClaimAuth: e.Auth, Dispatcher: p.Dispatcher, SkillPin: p.SkillPin, BundleHash: p.BundleHash}
		s.Runs[p.RunID] = r
		if e.Type == EvReleaseClaimed && p.SliceID != "" {
			sl := s.Slices[p.SliceID]
			if sl == nil {
				return errUnknown("slice", p.SliceID)
			}
			r.Stage, r.ReleaseSlice = "release", sl.ID
			r.CriteriaRevision = it.CriteriaRevision
			sl.ReleaseRunID = r.ID
			break
		}
		if e.Type == EvReleaseClaimed {
			r.Stage = "release"
			r.CriteriaRevision = it.CriteriaRevision
			it.ReleaseRunID = r.ID
			it.ReleaseAttempts++
			break
		}
		r.Stage, r.PlanHistory = "plan", s.planHistory(it)
		it.PlanRunID, it.LastPlanRunID = p.RunID, p.RunID
		it.PlanResume, it.PlanStalledAt = "", time.Time{}
	case EvSliceClaimed:
		var p sliceClaimed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		if p.PushRepo != "" {
			sl.PushRepo = p.PushRepo
		} else if sl.PushRepo == "" {
			sl.PushRepo = sl.Repo
		}
		login, _ := NormalizeGitHubLogin(p.GitHubLogin)
		if p.GitHubLogin == "" && p.AssignedBy == "" {
			login, _ = NormalizeGitHubLogin(p.RunAs)
		}
		sl.RunWindows = append(sl.RunWindows, RunWindow{RunID: p.RunID, Login: login, Start: e.At})
		s.Runs[p.RunID] = &Run{GitHubLogin: login, ID: p.RunID, SliceID: p.SliceID, RunnerID: p.RunnerID, RunAs: p.RunAs, AssignedTo: p.AssignedTo, AssignedBy: p.AssignedBy, StartedAt: e.At, LeaseUntil: p.LeaseUntil, History: s.sliceHistory(sl, p.ReviewSettings), CriteriaRevision: sl.CriteriaRevision, TokenHash: p.TokenHash, Claimant: e.Actor, ClaimAuth: e.Auth, Dispatcher: p.Dispatcher, SkillPin: p.SkillPin, BundleHash: p.BundleHash}
		carried := map[string]bool{}
		for _, cmd := range s.Runs[p.RunID].History.ReviewCommands {
			carried[cmd.CommandID] = true
		}
		for index, cmd := range sl.ReviewCommands {
			if cmd.CarriedBy == "" && sl.MatchesPR(cmd.Repo, cmd.Number) && carried[cmd.CommandID] {
				sl.ReviewCommands[index].CarriedBy = p.RunID
			}
		}
		sl.LastRunID = p.RunID
		sl.Status, sl.RunID, sl.Front, sl.StalledAt = SliceRunning, p.RunID, false, time.Time{}
		sl.Version++
		sl.HoldsExecute = sl.HoldsExecute || p.TakesExecute
		sl.HoldsReview = sl.HoldsReview || p.TakesReview
	case EvRunTokenIssued:
		var p runTokenIssued
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		r := s.Runs[p.RunID]
		if r == nil {
			return errUnknown("run", p.RunID)
		}
		r.TokenHash = p.TokenHash
	case EvHeartbeat:
		var p heartbeat
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		r := s.Runs[p.RunID]
		if r == nil {
			return errUnknown("run", p.RunID)
		}
		r.LeaseUntil, r.LastNote = p.LeaseUntil, p.Note
	case EvDispatchTokensRecorded:
		var p dispatchTokensRecorded
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		r := s.Runs[p.RunID]
		if r == nil {
			return errUnknown("run", p.RunID)
		}
		r.DispatchTokensTracked = true
		r.DispatchTokenFingerprints = append(r.DispatchTokenFingerprints, p.Fingerprints...)
	case EvRemoteTaskRecorded:
		var p remoteTaskRecorded
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		r := s.Runs[p.RunID]
		if r == nil {
			return errUnknown("run", p.RunID)
		}
		r.RemoteTask, r.RemoteStatus = p.Task, p.Status
	case EvRunClosed:
		var p runClosed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		r := s.Runs[p.RunID]
		if r == nil {
			return errUnknown("run", p.RunID)
		}
		r.Closed, r.ClosedReason = true, p.Reason
		r.ClosedAt = e.At
		if p.Note != "" {
			r.LastNote = p.Note
		}
		if r.Stage == "release" && r.ReleaseSlice != "" {
			sl := s.Slices[r.ReleaseSlice]
			switch p.Reason {
			case CloseReported, CloseReleased, CloseLeaseExpired, CloseFlagged, CloseSuperseded:
				sl.ReleaseRunID = ""
			default:
				return fmt.Errorf("unknown release close reason %q", p.Reason)
			}
			if p.Reason != CloseReported {
				r.ReleaseOutcome = &ReleaseOutcome{ReleaseReport: ReleaseReport{Outcome: "dropped"}, At: e.At}
				sl.LastRelease = r.ReleaseOutcome
			}
			break
		}
		if r.Stage == "release" {
			it := s.Items[r.ItemID]
			switch p.Reason {
			case CloseReported, CloseReleased, CloseLeaseExpired, CloseFlagged, CloseSuperseded:
				it.ReleaseRunID = ""
			default:
				return fmt.Errorf("unknown release close reason %q", p.Reason)
			}
			if p.Reason == CloseReleased || p.Reason == CloseLeaseExpired {
				it.ReleaseStalls++
			}
			if p.Reason != CloseReported {
				outcome := p.Reason
				if outcome == CloseReleased || outcome == CloseFlagged {
					outcome = "dropped"
				}
				r.ReleaseOutcome = &ReleaseOutcome{ReleaseReport: ReleaseReport{Outcome: outcome}, At: e.At}
				it.LastRelease = r.ReleaseOutcome
			}
			break
		}
		if r.Stage == "plan" {
			it := s.Items[r.ItemID]
			it.PlanRunID = ""
			if it.Amend != nil {
				it.Amend.Phase = "queued"
			}
			switch p.Reason {
			case CloseReleased:
				it.PlanResume, it.PlanStalledAt = ResumeDropped, e.At
			case CloseLeaseExpired:
				it.PlanResume, it.PlanStalledAt = ResumeLeaseExpired, r.LeaseUntil
			case CloseFlagged, CloseProposed:
				it.PlanStalledAt = time.Time{}
			case CloseSuperseded:
				it.PlanResume, it.PlanStalledAt = CloseSuperseded, time.Time{}
			default:
				return fmt.Errorf("unknown planning close reason %q", p.Reason)
			}
			break
		}
		sl := s.Slices[r.SliceID]
		for i := range sl.RunWindows {
			if sl.RunWindows[i].RunID == r.ID {
				if p.Reason == CloseSubmitted {
					sl.RunWindows[i].AwaitingHead = true
				} else {
					sl.RunWindows[i].End = e.At
				}
			}
		}
		sl.RunID = ""
		sl.Version++
		if p.Reason == CloseSubmitted {
			sl.ReviewCommands = slices.DeleteFunc(sl.ReviewCommands, func(cmd RecordedCommand) bool {
				return cmd.CarriedBy == r.ID && !slices.ContainsFunc(r.History.ReviewComments, func(entry ReviewComment) bool { return entry.ID == cmd.EntryID })
			})
		} else {
			for index, cmd := range sl.ReviewCommands {
				if cmd.CarriedBy == r.ID {
					sl.ReviewCommands[index].CarriedBy = ""
				}
			}
		}
		switch p.Reason {
		case CloseFlagged:
			sl.Status = SliceFlagged
		case CloseSubmitted:
			if !sl.keptApproval.Standing {
				sl.clearKeptApproval()
			}
			sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = nil, "", ""
			sl.RunnerNotes = nil
			sl.clearReviewOverflow()
			sl.Status, sl.Branch, sl.Rework = SliceSubmitted, p.Branch, false
			sl.SubmittedAt, sl.SubmittedHead = e.At, p.Head
			sl.Resume, sl.ReworkReason, sl.FailedHead, sl.ChangesRequestedBy = "", "", "", ""
		case CloseReleased:
			sl.Status, sl.StalledAt = SliceStalled, e.At
			sl.Resume = ResumeDropped
		case CloseLeaseExpired:
			sl.Status, sl.StalledAt = SliceStalled, r.LeaseUntil
			sl.Resume = ResumeLeaseExpired
		case CloseSuperseded, CloseSliceDropped:
		default:
			return fmt.Errorf("unknown close reason %q", p.Reason)
		}
	case EvSliceParked:
		sl, err := s.sliceFor(e.Data)
		if err != nil {
			return err
		}
		if sl.Status == SliceFlagged {
			sl.Resume = ResumeAskTimedOut
		}
		sl.Status, sl.HoldsExecute, sl.HoldsReview, sl.Front, sl.StalledAt = SliceQueued, false, false, true, time.Time{}
		sl.holdSavedReview = false
		sl.MergeHold, sl.mergeHoldHandoff, sl.MergeHoldBypassHead = nil, nil, ""
		sl.Version++
	case EvMergeHoldSet:
		var fact mergeHoldSet
		if err := json.Unmarshal(e.Data, &fact); err != nil {
			return err
		}
		sl := s.Slices[fact.SliceID]
		if sl == nil {
			return errUnknown("slice", fact.SliceID)
		}
		sl.MergeHold, sl.mergeHoldHandoff = &fact.Hold, nil
		sl.Version++
	case EvMergeHoldLifted:
		var fact mergeHoldLifted
		if err := json.Unmarshal(e.Data, &fact); err != nil {
			return err
		}
		sl := s.Slices[fact.SliceID]
		if sl == nil {
			return errUnknown("slice", fact.SliceID)
		}
		if !fact.KeepLifetime {
			sl.mergeHoldHandoff = nil
		} else if sl.MergeHold != nil {
			sl.mergeHoldHandoff = sl.MergeHold
		}
		if fact.ExpiresAt != nil && sl.mergeHoldHandoff != nil {
			hold := *sl.mergeHoldHandoff
			hold.ExpiresAt = *fact.ExpiresAt
			sl.mergeHoldHandoff = &hold
		}
		sl.MergeHold, sl.MergeHoldBypassHead = nil, fact.BypassHead
		sl.Version++
	case EvAutoMergeAttempted, EvAutoMergeSucceeded, EvAutoMergeFailed, EvAutoMergeUnknown, EvAutoMergeHoldStarted, EvAutoMergeHoldCancelled, EvAutoMergeHoldExpired, EvAutoMergeVetoed, EvAutoMergeVetoCleared:
		return s.applyAutoMerge(e)
	case EvPROpened:
		var p prOpened
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		for i := range sl.RunWindows {
			if sl.RunWindows[i].AwaitingHead {
				sl.RunWindows[i].End, sl.RunWindows[i].AwaitingHead = e.At, false
			}
		}
		first, head := e.At, e.At
		triageSince := time.Time{}
		withdrawnAt := time.Time{}
		if sl.PR != nil && sl.MatchesPR(p.Repo, p.Number) {
			triageSince = sl.PR.TriageSince
			if sl.PR.HeadSHA == p.HeadSHA {
				withdrawnAt = sl.PR.ApprovalWithdrawnAt
			}
			if triageSince.IsZero() && sl.PR.HeadSHA != p.HeadSHA && (sl.Status == SliceApproved || sl.keptApproval.Standing) {
				triageSince = sl.PR.HeadSeenAt
				for _, at := range []time.Time{sl.ReworkAt, sl.PR.ApprovedAt} {
					if at.After(triageSince) {
						triageSince = at
					}
				}
			}
		}
		if sl.PR == nil || sl.PR.Repo != p.Repo || sl.PR.Number != p.Number || sl.PR.HeadSHA != p.HeadSHA {
			sl.AutoMergeHold = nil
			sl.AutoMergeManualHead = ""
			sl.clearKeptApproval()
			if sl.PR == nil || sl.PR.Repo != p.Repo || sl.PR.Number != p.Number {
				sl.mergeHoldHandoff = nil
			} else if sl.MergeHold != nil {
				sl.mergeHoldHandoff = sl.MergeHold
			}
			sl.MergeHold, sl.MergeHoldBypassHead = nil, ""
		}
		if sl.PR != nil && sl.PR.Repo == p.Repo && sl.PR.Number == p.Number {
			first = sl.PR.FirstSeenAt
			if sl.PR.HeadSHA == p.HeadSHA {
				head = sl.PR.HeadSeenAt
			}
		} else {
			sl.CommandTracking = nil
			sl.clearReviewOverflow()
			oldEntries := map[string]bool{}
			sl.ReviewCommands = slices.DeleteFunc(sl.ReviewCommands, func(cmd RecordedCommand) bool {
				if cmd.CarriedBy == "" && (cmd.Repo != p.Repo || cmd.Number != p.Number) {
					oldEntries[cmd.EntryID] = true
					return true
				}
				return false
			})
			if len(oldEntries) > 0 {
				sl.ReviewComments = slices.DeleteFunc(slices.Clone(sl.ReviewComments), func(entry ReviewComment) bool { return oldEntries[entry.ID] })
			}
		}
		newCriteriaPR := sl.PR == nil || sl.PR.Repo != p.Repo || sl.PR.Number != p.Number
		sl.PR = &PR{Repo: p.Repo, Number: p.Number, HeadSHA: p.HeadSHA, FirstSeenAt: first, HeadSeenAt: head, CommandsFrom: p.CommandsFrom, FeedbackAnyTime: p.AnyTime, TriageSince: triageSince, ApprovalWithdrawnAt: withdrawnAt}
		if newCriteriaPR {
			sl.PendingCriteriaSync = nil
			sl.CriteriaPRBodySyncedRev = 0
			sl.CriteriaSyncComments = nil
			sl.queueCriteriaForFirstPR()
		}
		s.registerPR(sl, e.At)
		sl.PendingReplies = pendingRepliesAtHead(sl.PendingReplies, p.Repo, p.Number, p.HeadSHA)
		sl.Version++
		if sl.Status == SliceSubmitted {
			sl.Status = SlicePROpen
		}
	case EvChecksCompleted:
		var p checksCompleted
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		sl.PR.HeadSHA, sl.PR.ChecksGreen, sl.PR.ChecksRecorded = p.HeadSHA, p.Success, true
		if p.Success && p.Ready && sl.Status == SlicePROpen && sl.PR.ReadySince.IsZero() {
			sl.PR.ReadySince = e.At
		}
		sl.Version++
		if !p.Success {
			sl.PR.TriageSince = time.Time{}
		}
		if !p.Success && (sl.Status == SlicePROpen || sl.Status == SliceSubmitted || sl.Status == SliceInReview) {
			sl.clearKeptApproval()
			sl.startReworkCycle()
			sl.ReworkAt = e.At
			sl.Status, sl.Rework, sl.StalledAt = SliceStalled, true, e.At
			sl.Resume, sl.ReworkReason = ResumeChecksFailed, ResumeChecksFailed
			sl.FailedHead, sl.ChangesRequestedBy = p.HeadSHA, ""
		}
	case EvReworkCleared:
		var p reworkFixed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		sl.clearKeptApproval()
		sl.PR.TriageSince = time.Time{}
		sl.Status, sl.HoldsReview = SlicePROpen, true
		sl.Rework, sl.Front, sl.StalledAt = false, false, time.Time{}
		sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = nil, "", ""
		sl.RunnerNotes = nil
		sl.clearReviewOverflow()
		sl.Resume, sl.ReworkReason, sl.FailedHead, sl.ChangesRequestedBy = "", "", "", ""
		sl.Version++
	case EvReworkFixed, EvReworkMerged:
		var p reworkFixed
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		sl.clearKeptApproval()
		sl.PR.TriageSince = time.Time{}
		sl.PR.FeedbackAnyTime = sl.PR.FeedbackAnyTime || p.AnyTime
		s.startReviewWait(sl, e)
		if sl.ReworkReason == ResumeReviewCommand {
			sl.endReworkCycle(true)
		} else {
			sl.resetReworkMarks()
		}
		if sl.CommandTracking != nil {
			sl.CommandTracking.Held = false
		}
		sl.Status, sl.HoldsExecute, sl.HoldsReview = SliceInReview, false, true
		sl.Rework, sl.Front, sl.StalledAt = false, false, time.Time{}
		sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = nil, "", ""
		sl.RunnerNotes = nil
		sl.clearReviewOverflow()
		sl.Resume, sl.ReworkReason, sl.FailedHead, sl.ChangesRequestedBy = "", "", "", ""
		sl.Version++
	case EvPRReadyForReview:
		var p prReadyForReview
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl, err := s.sliceFor(e.Data)
		if err != nil {
			return err
		}
		if sl.PR != nil {
			if p.AfterHold {
				sl.PR.inReviewSHA, sl.PR.inReviewAt = sl.PR.HeadSHA, e.At
			} else {
				sl.PR.inReviewSHA, sl.PR.inReviewAt = "", time.Time{}
			}
		}
		s.startReviewWait(sl, e)
		sl.resetReworkMarks()
		sl.Status, sl.HoldsExecute = SliceInReview, false
		if sl.CommandTracking != nil {
			sl.CommandTracking.Held = false
		}
		sl.Version++
	case EvPRApprovalsRecorded:
		var p PRApprovals
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		sl.PR.Approvals, sl.PR.ReviewDecision = slices.Clone(p.Approvals), p.ReviewDecision
		sl.Version++
	case EvPRApproved:
		var p prApproved
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		triageSince := time.Time{}
		if sl.keptApproval.Standing && sl.keptApproval.Head == p.HeadSHA {
			triageSince = sl.ReworkAt
		}
		sl.clearKeptApproval()
		sl.withdrawnApproval = keptApproval{}
		sl.Status, sl.PR.ApprovedSHA, sl.PR.ApprovedBy, sl.HoldsReview = SliceApproved, p.HeadSHA, p.By, p.KeepsReview
		sl.PR.ApprovedKind = p.Kind
		sl.holdSavedReview = false
		sl.PR.ApprovedAt = e.At
		sl.PR.TriageSince = triageSince
		sl.PR.ApprovalWithdrawnAt = time.Time{}
		sl.endReworkCycle(false)
		if sl.CommandTracking != nil {
			sl.CommandTracking.Since = time.Time{}
			sl.CommandTracking.Held = false
		}
		sl.Version++
	case EvApprovalWithdrawn:
		var p approvalWithdrawn
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		if sl.Status == SliceApproved {
			sl.Status, sl.HoldsReview = SlicePROpen, true
		}
		sl.withdrawnApproval = keptApproval{}
		if sl.keptApproval.Standing {
			sl.PR.ApprovalWithdrawnAt = e.At
		} else if !p.ClearApproved {
			sl.withdrawnApproval = keptApproval{Head: sl.PR.ApprovedSHA, By: sl.PR.ApprovedBy, Kind: sl.PR.ApprovedKind}
		}
		if p.ClearApproved || sl.keptApproval.Standing {
			sl.PR.ApprovedSHA, sl.PR.ApprovedBy, sl.PR.ApprovedKind = "", "", ""
			sl.PR.ApprovedAt = time.Time{}
		}
		sl.clearKeptApproval()
		sl.holdSavedReview = false
		sl.Version++
		it := s.Items[sl.ItemID]
		keeps := s.keepsReleaseSlot(it, sl.ID)
		if it.Status == ItemReleasing || it.Status == ItemAwaitingRelease {
			it.Status, it.HoldsRelease = ItemExecuting, keeps
		} else if it.SliceReleaseSlot && !keeps {
			it.HoldsRelease = false
		}
		it.SliceReleaseSlot = keeps
		for _, sib := range s.itemSlices(it.ID) {
			if sib.Status == SliceApproved || sib.Status == SliceMerged {
				sib.HoldsReview = false
				sib.holdSavedReview = false
			}
		}
	case EvBranchUpdateRequested, EvBranchUpdateRefused, EvChecksRerunRequested, EvPRReworkRequested:
		var p mergeRequest
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		switch e.Type {
		case EvBranchUpdateRequested:
			sl.BranchUpdate = &HeadAttempt{HeadSHA: p.HeadSHA, BaseSHA: p.BaseSHA, Seq: p.Attempt, At: e.At}
			if p.Attempt > 0 {
				sl.BranchUpdates = p.Attempt
			}
		case EvBranchUpdateRefused:
			if attempt := sl.BranchUpdate; attempt != nil && attempt.Seq == p.Attempt && attempt.HeadSHA == p.HeadSHA {
				refused := *attempt
				refused.Refused, refused.Detail = true, p.Detail
				sl.BranchUpdate = &refused
			}
		case EvChecksRerunRequested:
			sl.ChecksRerun = &HeadAttempt{HeadSHA: p.HeadSHA, At: e.At, FailedAt: p.FailedAt}
		case EvPRReworkRequested:
			if sl.PR != nil {
				sl.PR.Approvals, sl.PR.ReviewDecision = nil, ""
			}
			if sl.PR == nil {
				return errUnknown("slice PR", p.SliceID)
			}
			if p.Permission && p.BaseSHA != "" {
				sl.PermissionReworkBases = append(sl.PermissionReworkBases, p.BaseSHA)
				sl.BranchUpdate = nil
			} else if attempt := sl.BranchUpdate; p.Reason == ResumeBranchUpdateFailed && attempt != nil &&
				attempt.Seq == p.Attempt && attempt.HeadSHA == p.HeadSHA && attempt.BaseSHA == p.BaseSHA {
				resolved := *attempt
				resolved.Resolved = true
				sl.BranchUpdate = &resolved
			}
			sl.clearKeptApproval()
			if p.Reason == ResumeChecksFailedAfterApproval && sl.PR.ApprovedSHA == "" && sl.withdrawnApproval.Head != "" {
				sl.keptApproval = sl.withdrawnApproval
				sl.ReworkEvent = e.ID
			}
			sl.withdrawnApproval = keptApproval{}
			if p.Reason == ResumeChecksFailedAfterApproval && sl.PR.ApprovedSHA != "" {
				sl.keptApproval = keptApproval{Head: sl.PR.ApprovedSHA, By: sl.PR.ApprovedBy, Kind: sl.PR.ApprovedKind}
				sl.ReworkEvent = e.ID
			}
			sl.PR.ApprovedSHA, sl.PR.ApprovedBy, sl.PR.ApprovedKind = "", "", ""
			sl.PR.ApprovedAt = time.Time{}
			sl.PR.TriageSince = time.Time{}
			sl.startReworkCycle()
			sl.Status, sl.Rework = SliceQueued, true
			sl.Resume, sl.ReworkReason = p.Reason, p.Reason
			sl.FailedHead, sl.ChangesRequestedBy = p.HeadSHA, ""
			sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = nil, "", ""
			sl.RunnerNotes = nil
			sl.clearReviewOverflow()
			sl.ReworkAt = e.At
			sl.Version++
		}
	case EvPRChangesRequested:
		var p prChangesRequested
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.clearKeptApproval()
		if sl.PR != nil {
			sl.PR.Approvals, sl.PR.ReviewDecision = nil, ""
			sl.PR.ApprovedSHA, sl.PR.ApprovedBy, sl.PR.ApprovedKind = "", "", ""
			sl.PR.ApprovedAt = time.Time{}
			sl.PR.TriageSince = time.Time{}
		}
		sl.Status, sl.Rework = SliceQueued, true
		sl.Resume, sl.ReworkReason = ResumeChangesRequested, ResumeChangesRequested
		sl.startReworkCycle()
		sl.ChangesRequestedBy, sl.FailedHead = p.By, ""
		sl.ReworkAt = e.At
		sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = p.Comments, "changes_requested", p.By
		sl.RunnerNotes = slices.Clone(p.RunnerNotes)
		sl.setReviewOverflow(p.Overflow, p.OverflowOmitted)
		sl.ReviewRequestIDs = append(sl.ReviewRequestIDs, e.ID)
		sl.Version++
	case EvFeedbackAnyTimeEnabled:
		var p feedbackAnyTimeEnabled
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.PR == nil {
			return errUnknown("slice PR", p.SliceID)
		}
		if sl.PR.Repo == p.Repo && sl.PR.Number == p.Number {
			sl.PR.FeedbackAnyTime = true
		}
	case EvReviewCommandsTracked:
		var p reviewCommandsTracked
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		if previous := sl.CommandTracking; previous != nil && previous.Repo == p.Repo && previous.Number == p.Number {
			p.Seen = previous.Seen
		}
		sl.CommandTracking = &p.CommandTracking
		sl.CommandTrackGen++
	case EvReviewCommandRecorded:
		var p reviewCommandRecorded
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil || sl.CommandTracking == nil {
			return errUnknown("slice command tracking", p.SliceID)
		}
		sl.ReviewCommands = append(sl.ReviewCommands, p.RecordedCommand)
		sl.CommandTracking.Seen = append(sl.CommandTracking.Seen, p.CommandID)
	case EvReviewReworkRequested:
		var p ReviewReworkRequest
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		if sl.Status == SliceApproved {
			sl.keptApproval = keptApproval{Head: sl.PR.ApprovedSHA, By: sl.PR.ApprovedBy, Kind: sl.PR.ApprovedKind, Standing: true}
		} else if !sl.keptApproval.Standing {
			sl.clearKeptApproval()
		}
		if sl.PR != nil {
			sl.PR.TriageSince = time.Time{}
			sl.PR.Approvals, sl.PR.ReviewDecision = nil, ""
		}
		sl.Status, sl.Rework = SliceQueued, true
		sl.Resume, sl.ReworkReason = ResumeReviewComments, ResumeReviewComments
		if p.Trigger == "triage" {
			sl.Resume, sl.ReworkReason = ResumeReviewTriage, ResumeReviewTriage
		}
		sl.startReworkCycle()
		if p.Trigger == "command" {
			sl.Resume, sl.ReworkReason = ResumeReviewCommand, ResumeReviewCommand
		}
		sl.FailedHead, sl.ChangesRequestedBy = "", ""
		sl.ReworkAt = e.At
		sl.ReviewComments, sl.ReviewTrigger, sl.ReworkBy = p.Comments, p.Trigger, p.By
		if p.CommandID != "" && !slices.Contains(sl.CarriedCommands, p.CommandID) {
			sl.CarriedCommands = append(sl.CarriedCommands, p.CommandID)
		}
		sl.RunnerNotes = slices.Clone(p.RunnerNotes)
		sl.setReviewOverflow(p.Overflow, p.OverflowOmitted)
		sl.Version++
	case EvReviewRepliesSubmitted:
		var p reviewRepliesSubmitted
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.PendingReplies = append(sl.PendingReplies, p.PendingReplies)
	case EvReviewRepliesPosted:
		var p ReviewRepliesRequest
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		for index, pending := range sl.PendingReplies {
			if pending.RunID != p.RunID {
				continue
			}
			for _, comment := range pending.Comments {
				if comment.Kind != "thread" {
					sl.ReviewHandled = append(sl.ReviewHandled, comment.ID)
				}
			}
			sl.ReviewCommands = slices.DeleteFunc(sl.ReviewCommands, func(cmd RecordedCommand) bool {
				return cmd.CarriedBy == p.RunID && slices.ContainsFunc(pending.Comments, func(entry ReviewComment) bool { return entry.ID == cmd.EntryID })
			})
			sl.ReviewReplies = append(sl.ReviewReplies, p.Posted...)
			sl.PendingReplies = slices.Delete(sl.PendingReplies, index, index+1)
			break
		}
	case EvItemAwaitsRelease:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status = ItemAwaitingRelease
	case EvReleaseSlotTaken:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsRelease = ItemReleasing, true
		for _, sl := range s.itemSlices(it.ID) {
			sl.HoldsReview = false
			sl.holdSavedReview = false
		}
	case EvReleaseSlotHeld:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.HoldsRelease, it.SliceReleaseSlot = true, true
	case EvReleaseSlotFreed:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.HoldsRelease, it.SliceReleaseSlot = false, false
	case EvSliceReleasePending:
		sl, err := s.sliceFor(e.Data)
		if err != nil {
			return err
		}
		sl.ReleasePending = true
	case EvPRMerged:
		var p prMerged
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.PendingCriteriaSync = nil
		sl.Status = SliceMerged
		sl.HoldsExecute = false
		sl.holdSavedReview = false
		sl.endReworkCycle(false)
		if sl.PR != nil {
			pr := *sl.PR
			pr.MergeCommit, pr.MergedAt = p.MergeCommit, p.MergedAt
			if p.AutoMerge != nil {
				pr.ApprovedBy, pr.ApprovedKind = p.AutoMerge.ApprovedBy, p.AutoMerge.ApprovedKind
				pr.ApprovedSHA = pr.HeadSHA
			}
			if pr.MergedAt.IsZero() {
				pr.MergedAt = e.At
			}
			sl.PR = &pr
			s.recordRegisteredPRMerge(prKey(pr.Repo, pr.Number), e.At, p.MergedAt)
		}
		if !sl.ReleasePending {
			s.clearWaitsOn(sl)
		}
		if p.FreesReview {
			sl.HoldsReview = false
		}
		sl.Version++
	case EvSliceDropped:
		var p sliceDropped
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		sl := s.Slices[p.SliceID]
		if sl == nil {
			return errUnknown("slice", p.SliceID)
		}
		sl.Status, sl.DroppedBy, sl.DroppedAt, sl.DroppedReason = SliceDropped, e.Actor, e.At, p.Reason
		sl.HoldsExecute, sl.HoldsReview, sl.Front, sl.Rework = false, false, false, false
		sl.holdSavedReview = false
		sl.StalledAt, sl.ReworkAt = time.Time{}, time.Time{}
		sl.Resume, sl.ReworkReason, sl.ReworkEvent, sl.FailedHead, sl.ChangesRequestedBy = "", "", "", "", ""
		sl.ReviewTrigger, sl.ReworkBy, sl.ReviewComments = "", "", nil
		sl.RunnerNotes = nil
		sl.clearKeptApproval()
		sl.clearReviewOverflow()
		sl.resetReworkMarks()
		sl.PendingReplies, sl.ReviewHold, sl.PendingCriteriaSync = nil, nil, nil
		sl.MergeHold, sl.mergeHoldHandoff, sl.MergeHoldBypassHead, sl.MergeHoldRecheck = nil, nil, "", false
		sl.Version++
	case EvItemDropped:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsPlan, it.HoldsRelease, it.SliceReleaseSlot = ItemDropped, false, false, false
		it.ReleaseSignoff, it.ReleaseFailure = "", ""
		it.ReleaseVerified = false
		it.PlanResume, it.PlanStalledAt = "", time.Time{}
		it.Amend = nil
	case EvItemDone:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsRelease, it.SliceReleaseSlot = ItemDone, false, false
		for _, sl := range s.itemSlices(it.ID) {
			sl.HoldsReview, sl.HoldsExecute = false, false
			sl.holdSavedReview = false
		}
	case EvReleaseReported:
		return s.applyReleaseReported(e)
	case EvReleaseFixForward:
		return s.applyReleaseFixForward(e)
	case EvReleaseDone:
		it, err := s.itemFor(e.Data)
		if err != nil {
			return err
		}
		it.Status, it.HoldsRelease, it.SliceReleaseSlot = ItemDone, false, false
		it.ReleaseSignoff, it.ReleaseFailure = "", ""
		it.ReleaseVerified = false
	case EvWaitsNotified:
		return s.applyWaitsNotified(e)
	case EvRuleAdded, EvRuleRemoved, EvRuleShared, EvRuleUnshared, EvRuleMatchesNotified:
		return s.applyRuleEvent(e)
	case EvPREnded:
		return s.applyPREnded(e)
	case EvPRNoticesRecorded:
		return s.applyPRNoticesRecorded(e)
	case EvPRStageNoticesRecorded:
		return s.applyPRStageNoticesRecorded(e)
	case EvTeamNoticeStateUpdated:
		return s.applyTeamNoticeStateUpdated(e)
	case EvPRReopened:
		return s.applyPRReopened(e)
	case EvPRRouted:
		return s.applyPRRouted(e)
	default:
		return fmt.Errorf("%w %q", errUnknownEventType, e.Type)
	}
	s.matchRules(e)
	return nil
}

func legacyBacklogProposal(previous, proposed Event, item *Item, specs []SliceSpec) bool {
	if previous.Type != EvPlanStarted || previous.Actor != proposed.Actor || !previous.At.Equal(proposed.At) ||
		len(item.PlannedSlices) == 0 || !reflect.DeepEqual(item.PlannedSlices, specs) {
		return false
	}
	var started itemRef
	if json.Unmarshal(previous.Data, &started) != nil || started.ItemID != item.ID {
		return false
	}
	startRequest, proposalRequest := eventRequestPrefix(previous.ID), eventRequestPrefix(proposed.ID)
	return startRequest == "" || proposalRequest == "" || startRequest == proposalRequest
}

func eventRequestPrefix(id string) string {
	if separator := strings.LastIndexByte(id, '/'); separator > 0 {
		if _, err := strconv.Atoi(id[separator+1:]); err == nil {
			return id[:separator]
		}
	}
	return ""
}

func (s *State) itemFor(data json.RawMessage) (*Item, error) {
	var p itemRef
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	it := s.Items[p.ItemID]
	if it == nil {
		return nil, errUnknown("item", p.ItemID)
	}
	return it, nil
}

func (s *State) sliceFor(data json.RawMessage) (*Slice, error) {
	var p sliceRef
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	sl := s.Slices[p.SliceID]
	if sl == nil {
		return nil, errUnknown("slice", p.SliceID)
	}
	return sl, nil
}
