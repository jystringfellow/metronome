package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const (
	HeaderActor     = "X-Metronome-Actor"
	HeaderRequestID = "Idempotency-Key"
)

type Board struct {
	Forks        map[string]string          `json:"forks,omitempty"`
	ReleaseRuns  []flow.Run                 `json:"release_runs,omitempty"`
	PlanRuns     []flow.Run                 `json:"plan_runs,omitempty"`
	LeaseSeconds int64                      `json:"lease_seconds"`
	Workstreams  []flow.WorkstreamView      `json:"workstreams"`
	Limits       flow.Limits                `json:"limits"`
	Usage        flow.Usage                 `json:"usage"`
	Items        []flow.Item                `json:"items"`
	Slices       []flow.Slice               `json:"slices"`
	Runs         []flow.Run                 `json:"runs"`
	Flags        []flow.Flag                `json:"flags"`
	Loops        []supervise.LoopStatus     `json:"loops"`
	LoopsSince   *time.Time                 `json:"loops_since,omitempty"`
	Proposals    map[string]BoardProposal   `json:"proposals,omitempty"`
	ReviewReads  map[string]BoardReviewRead `json:"review_reads"`
}

func (b Board) ItemOwner(itemID string) string {
	for _, item := range b.Items {
		if item.ID == itemID {
			return item.Owner
		}
	}
	return ""
}

type BoardProposal struct {
	Source       string `json:"source"`
	HandProposer string `json:"hand_proposer,omitempty"`
	Revision     int64  `json:"revision"`
	FlagID       string `json:"flag_id,omitempty"`
}

type BacklogRequest struct {
	Workstream string             `json:"workstream"`
	Items      []flow.BacklogItem `json:"items"`
}

type IntakeRequest struct {
	Ignored    []string            `json:"ignored,omitempty"`
	Source     string              `json:"source,omitempty"`
	Workstream string              `json:"workstream"`
	Items      *[]flow.BacklogItem `json:"items"`
}

type PublishBatch = flow.PublishBatch

type PublisherAdvanceRequest struct {
	After int64           `json:"after"`
	Seq   int64           `json:"seq"`
	State json.RawMessage `json:"state,omitempty"`
}

type PlanStartRequest struct {
	Workstream       string                  `json:"workstream"`
	ItemID           string                  `json:"item_id"`
	ExpectedAuthored *flow.PlanStartAuthored `json:"expected_authored,omitempty"`
	flow.PlanPreconditions
}

type PlanDropRequest struct {
	flow.PlanPreconditions
}

type PlanClaimRequest struct {
	Assigned   bool   `json:"assigned,omitempty"`
	RunnerID   string `json:"runner_id"`
	Workstream string `json:"workstream"`
	ItemID     string `json:"item_id"`
}

type ReleaseClaimRequest = flow.ReleaseClaimRequest

type ReleaseReportRequest struct {
	flow.ReleaseReport
	RemoteTerminated bool `json:"remote_terminated,omitempty"`
}

func (req *ReleaseReportRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("release report must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	type wire ReleaseReportRequest
	return dec.Decode((*wire)(req))
}

// Check the original JSON bytes before encoding/json can replace malformed UTF-8.
type reviseCriteriaRequest flow.ReviseCriteriaRequest

func (req *reviseCriteriaRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("criteria revision must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*flow.ReviseCriteriaRequest)(req))
}

type RunProposeRequest struct {
	RemoteTerminated bool                `json:"remote_terminated,omitempty"`
	ItemID           string              `json:"item_id"`
	Slices           []flow.SliceSpec    `json:"slices"`
	Decisions        []flow.PlanDecision `json:"decisions,omitempty"`
}

type ReposRequest struct {
	Repos []string `json:"repos"`
}

type GroupsRequest struct {
	Groups []string `json:"groups"`
}

type ProposeRequest struct {
	Slices    []flow.SliceSpec    `json:"slices"`
	Decisions []flow.PlanDecision `json:"decisions,omitempty"`
	Approver  string              `json:"approver"`
}

type ApproveRequest struct {
	Tier             *int                    `json:"tier"`
	Revision         *int64                  `json:"revision,omitempty"`
	ProposalRevision *int64                  `json:"proposal_revision,omitempty"`
	Decisions        []flow.DecisionOverride `json:"decisions,omitempty"`
}

func (req ApproveRequest) effectiveRevision() (*int64, error) {
	if req.ProposalRevision != nil {
		if req.Revision != nil && *req.Revision != *req.ProposalRevision {
			return nil, &flow.Error{Code: flow.CodeInvalid, Message: "revision and proposal_revision must agree"}
		}
		return req.ProposalRevision, nil
	}
	return req.Revision, nil
}

type SendBackRequest struct {
	Reason   string `json:"reason"`
	Revision *int64 `json:"revision,omitempty"`
}

type DecideRequest struct {
	Revision  *int64                  `json:"revision"`
	Decisions []flow.DecisionOverride `json:"decisions"`
}

type FlagRequest struct {
	Subject  flow.Subject `json:"subject"`
	Ask      flow.AskType `json:"ask"`
	Question string       `json:"question"`
	Owner    string       `json:"owner"`
}

type AnswerRequest struct {
	Answer string `json:"answer"`
	Choice string `json:"choice,omitempty"`
	Owner  string `json:"owner,omitempty"`
}

type ClaimRequest struct {
	GitHubLogin string `json:"github_login,omitempty"`
	Assigned    bool   `json:"assigned,omitempty"`
	Workstream  string `json:"workstream"`
	RunnerID    string `json:"runner_id"`
	SliceID     string `json:"slice_id"`
}

type AssignRequest struct {
	Runner string `json:"runner"`
}

type HandoffRequest struct {
	From           string                `json:"from"`
	To             string                `json:"to"`
	Workstream     string                `json:"workstream,omitempty"`
	Note           string                `json:"note,omitempty"`
	ReleaseRunning bool                  `json:"release_running,omitempty"`
	Expected       *flow.HandoffExpected `json:"expected,omitempty"`
}

type TakeBackRequest struct {
	Expected *flow.TakeBackExpected `json:"expected,omitempty"`
}

func (req *HandoffRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("handoff must be valid UTF-8")
	}
	type wire HandoffRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*wire)(req))
}

type ItemOwnerRequest struct {
	Owner         string  `json:"owner"`
	ExpectedOwner *string `json:"expected_owner,omitempty"`
}

type FixForwardRequest struct {
	Reason string `json:"reason"`
}

type ReleaseDoneRequest struct {
	ExpectedWait *flow.ReleaseWaitRef `json:"expected_wait,omitempty"`
}

func (req *ItemOwnerRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("owner must be valid UTF-8")
	}
	type wire ItemOwnerRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*wire)(req))
}

func (req *AssignRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("assignment must be valid UTF-8")
	}
	type wire AssignRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*wire)(req))
}

type InheritRequest struct {
	Fields []string `json:"fields"`
}

type WorkstreamCreateRequest struct {
	Name string `json:"name"`
	flow.PartialLimits
}

type ReportRequest struct {
	Note string `json:"note"`
}

type SubmitRequest struct {
	RemoteTerminated bool               `json:"remote_terminated,omitempty"`
	Replies          []flow.ReviewReply `json:"replies,omitempty"`
	Branch           string             `json:"branch"`
	Head             string             `json:"head_sha,omitempty"`
}

type AutoMergeVetoRequest struct {
	Reason string `json:"reason"`
}

type GitHubRequest struct {
	ChangesRequested bool                 `json:"changes_requested,omitempty"`
	ReviewDecision   *string              `json:"review_decision,omitempty"`
	Approvals        []string             `json:"approvals,omitempty"`
	RunnerNotes      []flow.ReviewComment `json:"runner_notes,omitempty"`
	AutoMergeHoldGen int                  `json:"auto_merge_hold_gen,omitempty"`
	AuthorType       string               `json:"author_type,omitempty"`
	AuthorCanWrite   bool                 `json:"author_can_write,omitempty"`
	WaitsOnPR        int                  `json:"waits_on_pr,omitempty"`
	WaitsOnSlice     string               `json:"waits_on_slice,omitempty"`
	SliceVersion     int                  `json:"slice_version,omitempty"`
	ReviewHoldGen    *int                 `json:"review_hold_gen,omitempty"`
	CommandID        string               `json:"command_id,omitempty"`
	BaseSHA          string               `json:"base_sha,omitempty"`
	Attempt          int                  `json:"attempt,omitempty"`
	Permission       bool                 `json:"permission,omitempty"`
	TimedOut         bool                 `json:"timed_out,omitempty"`
	Reviewers        []string             `json:"reviewers,omitempty"`
	AfterAskID       string               `json:"after_ask_id,omitempty"`
	AskIDs           []string             `json:"ask_ids,omitempty"`
	TargetRepo       string               `json:"target_repo,omitempty"`
	TargetNumber     int                  `json:"target_number,omitempty"`
	TargetHead       string               `json:"target_head,omitempty"`
	ObservedState    string               `json:"observed_state,omitempty"`
	ActivityHead     string               `json:"activity_head,omitempty"`
	PollID           string               `json:"poll_id,omitempty"`
	PushedBy         string               `json:"pushed_by,omitempty"`
	ChecksGreen      bool                 `json:"checks_green,omitempty"`
	MergeCommit      string               `json:"merge_commit,omitempty"`
	MergedAt         time.Time            `json:"merged_at,omitzero"`
	Reason           string               `json:"reason,omitempty"`
	ReworkEvent      string               `json:"rework_event,omitempty"`
	Detail           string               `json:"detail,omitempty"`
	FailedAt         time.Time            `json:"failed_at,omitzero"`
	Trigger          string               `json:"trigger,omitempty"`
	Comments         []flow.ReviewComment `json:"comments,omitempty"`
	SliceID          string               `json:"slice_id"`
	Repo             string               `json:"repo"`
	Number           int                  `json:"number"`
	HeadSHA          string               `json:"head_sha"`
	URL              string               `json:"url,omitempty"`
	Success          bool                 `json:"success"`
	Ready            bool                 `json:"ready,omitempty"`
	Held             bool                 `json:"held,omitempty"`
	By               string               `json:"by"`

	ExpectedHeadSHA string `json:"expected_head_sha,omitempty"`

	Command *flow.RecordedCommand `json:"command,omitempty"`

	Overflow        []flow.ReviewComment `json:"overflow,omitempty"`
	OverflowOmitted int                  `json:"overflow_omitted,omitempty"`
}

type AdoptRequest = flow.Adoption
type PRObservationRequest = flow.PRObservationRequest
type ReviewSettingsRequest = flow.PartialReviewSettings
type ReviewReworkRequest = flow.ReviewReworkRequest
type ReviewRepliesRequest = flow.ReviewRepliesRequest

type AdoptLabelRequest struct {
	Label string `json:"label"`
}

type RunAsRequest struct {
	RunAs string `json:"run_as"`
}

type OwnerOnClaimRequest struct {
	OwnerOnClaim string `json:"owner_on_claim"`
}

type PlanAutoStartRequest struct {
	PlanAutoStart bool `json:"plan_auto_start"`
}

type SliceDropRequest struct {
	Reason string `json:"reason,omitempty"`
	flow.SliceDropPreconditions
}

type server struct {
	eng           *flow.Engine
	health        *supervise.Health
	reviews       ReviewReader
	sources       SourceReader
	service       *Service
	reviewReads   *reviewReadStore
	boardCache    *boardCache
	authEnabled   bool
	boardSessions bool
}

func Handler(eng *flow.Engine) http.Handler {
	return handler(eng, nil, nil, nil, newReviewReadStore(), nil)
}

func handler(eng *flow.Engine, health *supervise.Health, branding *brand.Assets, reviews ReviewReader, reviewReads *reviewReadStore, sources SourceReader, services ...*Service) http.Handler {
	s := &server{eng: eng, health: health, reviews: reviews, reviewReads: reviewReads, sources: sources, boardCache: newBoardCache()}
	mux := &routeMux{ServeMux: http.NewServeMux(), boardCache: s.boardCache}
	registerBoard(mux, branding)
	mux.HandleFunc("GET /favicon.svg", asset("favicon.svg", "image/svg+xml"))
	mux.HandleFunc("GET /v1/whoami", s.whoami)
	mux.HandleFunc("GET /v1/board", s.board)
	mux.HandleFunc("POST /v1/slices/{id}/drop", command(func(r *http.Request, c call, req SliceDropRequest) (flow.Result, error) {
		if flow.HoldsRunToken(req.Reason) || githubapp.Redact(req.Reason) != req.Reason {
			return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "drop reason must not contain credentials"}
		}
		return eng.DropSliceExpected(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Reason, req.SliceDropPreconditions)
	}))
	mux.HandleFunc("POST /v1/release/claims", command(func(r *http.Request, c call, req ReleaseClaimRequest) (flow.Result, error) {
		return eng.ClaimRelease(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/release-report", command(func(r *http.Request, c call, req ReleaseReportRequest) (flow.Result, error) {
		return eng.ReportReleaseWithConfirmation(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.ReleaseReport, req.RemoteTerminated)
	}))
	mux.HandleFunc("GET /v1/items/{id}/release-history", s.releaseHistory)
	mux.HandleFunc("POST /v1/plan/claims", command(func(r *http.Request, c call, req PlanClaimRequest) (flow.Result, error) {
		if req.Assigned {
			return eng.ClaimPlanAssigned(r.Context(), c.actor, c.requestID, req.RunnerID, req.Workstream, req.ItemID)
		}
		return eng.ClaimPlan(r.Context(), c.actor, c.requestID, req.RunnerID, req.Workstream, req.ItemID)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/propose", command(func(r *http.Request, c call, req RunProposeRequest) (flow.Result, error) {
		return eng.ProposeRunPlanWithConfirmation(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.ItemID, req.Slices, req.Decisions, req.RemoteTerminated)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/repos", command(func(r *http.Request, c call, req ReposRequest) (flow.Result, error) {
		return eng.SetWorkstreamRepos(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Repos)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/groups", command(func(r *http.Request, c call, req GroupsRequest) (flow.Result, error) {
		return eng.SetWorkstreamGroups(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Groups)
	}))
	mux.HandleFunc("GET /v1/runs/{id}/plan-history", s.planHistory)
	mux.HandleFunc("GET /v1/workstreams", func(w http.ResponseWriter, r *http.Request) {
		archived, err := parseArchivedQuery(r)
		if err != nil {
			writeError(w, err)
			return
		}
		group, err := parseGroupQuery(r)
		if err != nil {
			writeError(w, err)
			return
		}
		eng.View(func(st *flow.State) {
			views := slices.DeleteFunc(st.WorkstreamViews(), func(ws flow.WorkstreamView) bool { return ws.Archived && !archived })
			for index := range views {
				views[index].Members = st.WorkstreamMembers(eng.Config(), views[index].Name)
				views[index].Collaborators = st.ActiveCollaborators(eng.Config(), views[index].Name)
			}
			if group == "" {
				writeJSON(w, http.StatusOK, views)
				return
			}
			filtered := []flow.WorkstreamView{}
			for _, view := range views {
				if slices.Contains(view.Groups, group) {
					filtered = append(filtered, view)
				}
			}
			writeJSON(w, http.StatusOK, filtered)
		})
	})
	s.registerManagement(mux)
	s.registerRules(mux)
	publisherBatch := func(paired bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if paired && r.Context().Value(localRequest{}) != true {
				writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "source publishers require an in-process loop"})
				return
			}
			limit := 100
			if value := r.URL.Query().Get("limit"); value != "" {
				parsed, err := strconv.Atoi(value)
				if err != nil {
					writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "invalid batch limit"})
					return
				}
				limit = max(1, min(1000, parsed))
			}
			var batch flow.PublishBatch
			var err error
			lifecycle := r.URL.Query().Get("slice_lifecycle")
			if lifecycle != "" && lifecycle != "1" {
				writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "invalid slice_lifecycle"})
				return
			}
			options := flow.BatchOptions{SliceLifecycle: lifecycle == "1"}
			if paired {
				batch, err = eng.SourcePublisherBatchWithOptions(r.Context(), r.PathValue("name"), r.PathValue("loop"), limit, options)
			} else {
				batch, err = eng.PublisherBatchWithOptions(r.PathValue("name"), r.PathValue("publisher"), limit, options)
			}
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, batch)
		}
	}
	mux.HandleFunc("GET /v1/workstreams/{name}/publishers/{publisher}/batch", publisherBatch(false))
	mux.HandleFunc("GET /v1/workstreams/{name}/sources/{loop}/publisher/batch", publisherBatch(true))
	mux.HandleFunc("POST /v1/workstreams/{name}/publishers/{publisher}/advance", command(func(r *http.Request, c call, req PublisherAdvanceRequest) (flow.Result, error) {
		return eng.AdvancePublisher(r.Context(), c.actor, r.PathValue("name"), r.PathValue("publisher"), req.After, req.Seq, req.State)
	}))
	advanceSource := command(func(r *http.Request, c call, req PublisherAdvanceRequest) (flow.Result, error) {
		return eng.AdvanceSourcePublisher(r.Context(), c.actor, r.PathValue("name"), r.PathValue("loop"), req.After, req.Seq, req.State)
	})
	mux.HandleFunc("POST /v1/workstreams/{name}/sources/{loop}/publisher/advance", func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(localRequest{}) != true {
			writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "source publishers require an in-process loop"})
			return
		}
		advanceSource(w, r)
	})
	var service *Service
	if len(services) > 0 {
		service = services[0]
	} else {
		service = NewService()
		service.Health(health)
	}
	s.service = service
	registerNotify(mux, eng, service)
	s.authEnabled = service.auth.Authenticator != nil
	s.boardSessions = s.authEnabled && service.auth.BoardOrigin != ""
	mux.HandleFunc("POST /v1/workstreams", command(func(r *http.Request, c call, req WorkstreamCreateRequest) (flow.Result, error) {
		return eng.CreateWorkstream(r.Context(), c.actor, c.requestID, req.Name, req.PartialLimits)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/limits", command(func(r *http.Request, c call, req flow.PartialLimits) (flow.Result, error) {
		return eng.SetWorkstreamLimits(r.Context(), c.actor, c.requestID, r.PathValue("name"), req)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/inherit", command(func(r *http.Request, c call, req InheritRequest) (flow.Result, error) {
		return eng.InheritWorkstreamSettings(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Fields)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/adopt-label", command(func(r *http.Request, c call, req AdoptLabelRequest) (flow.Result, error) {
		return eng.SetAdoptLabel(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.Label)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/run-as", command(func(r *http.Request, c call, req RunAsRequest) (flow.Result, error) {
		return eng.SetRunAs(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.RunAs)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/owner-on-claim", command(func(r *http.Request, c call, req OwnerOnClaimRequest) (flow.Result, error) {
		return eng.SetOwnerOnClaim(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.OwnerOnClaim)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/plan-auto-start", command(func(r *http.Request, c call, req PlanAutoStartRequest) (flow.Result, error) {
		return eng.SetPlanAutoStart(r.Context(), c.actor, c.requestID, r.PathValue("name"), req.PlanAutoStart)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/merge", command(func(r *http.Request, c call, req flow.PartialMergeSettings) (flow.Result, error) {
		return eng.SetMergeSettings(r.Context(), c.actor, c.requestID, r.PathValue("name"), req)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/plan-gate", command(func(r *http.Request, c call, req flow.PlanGate) (flow.Result, error) {
		return eng.SetPlanGate(r.Context(), c.actor, c.requestID, r.PathValue("name"), req)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/release", command(func(r *http.Request, c call, req flow.PartialReleaseSettings) (flow.Result, error) {
		return eng.SetReleaseSettings(r.Context(), c.actor, c.requestID, r.PathValue("name"), req)
	}))
	mux.HandleFunc("POST /v1/workstreams/{name}/review", command(func(r *http.Request, c call, req flow.PartialReviewSettings) (flow.Result, error) {
		return eng.SetReviewSettings(r.Context(), c.actor, c.requestID, r.PathValue("name"), req)
	}))
	mux.HandleFunc("GET /v1/inbox/{owner}", s.inbox)
	mux.HandleFunc("GET /v1/events", s.events)
	s.registerProposals(mux)
	s.registerPersonSettings(mux)
	mux.HandleFunc("GET /v1/runs/{id}", s.run)
	mux.HandleFunc("GET /v1/runs/{id}/history", s.history)
	mux.HandleFunc("GET /v1/runs/{id}/brief", s.brief)
	mux.HandleFunc("GET /v1/runs/{id}/skill", s.runSkill)
	s.registerSkills(mux, service)
	s.registerRemoteTaskRoutes(mux)
	mux.HandleFunc("POST /v1/tick", s.tick)
	mux.HandleFunc("POST /v1/backlog/sync", command(func(r *http.Request, c call, req BacklogRequest) (flow.Result, error) {
		return eng.SyncBacklog(r.Context(), c.actor, c.requestID, req.Workstream, req.Items)
	}))
	mux.HandleFunc("POST /v1/backlog/intake", command(func(r *http.Request, c call, req IntakeRequest) (flow.Result, error) {
		if req.Source != "" && r.Context().Value(localRequest{}) != true {
			return flow.Result{}, &flow.Error{Code: flow.CodeForbidden, Message: "only an in-process source can sync named intake"}
		}
		if req.Items == nil {
			return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "intake needs an items array"}
		}
		return eng.IntakeSourceWithIgnored(r.Context(), c.actor, c.requestID, req.Workstream, req.Source, *req.Items, req.Ignored)
	}))
	mux.HandleFunc("POST /v1/plan/start", command(func(r *http.Request, c call, req PlanStartRequest) (flow.Result, error) {
		return eng.StartPlanExpected(r.Context(), c.actor, c.requestID, req.Workstream, req.ItemID, req.PlanPreconditions, req.ExpectedAuthored)
	}))
	mux.HandleFunc("POST /v1/items/{id}/assign", command(func(r *http.Request, c call, req AssignRequest) (flow.Result, error) {
		return eng.Assign(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Runner)
	}))
	mux.HandleFunc("GET /v1/handoffs/preview", s.handoffPreview)
	mux.HandleFunc("GET /v1/handoffs/{id}/take-back/preview", s.takeBackPreview)
	mux.HandleFunc("POST /v1/handoffs", command(func(r *http.Request, c call, req HandoffRequest) (flow.Result, error) {
		if flow.HoldsRunToken(req.Note) || githubapp.Redact(req.Note) != req.Note {
			return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "handoff note must not contain credentials"}
		}
		return eng.HandOffExpected(r.Context(), c.actor, c.requestID, req.From, req.To, req.Workstream, req.Note, req.ReleaseRunning, req.Expected)
	}))
	mux.HandleFunc("POST /v1/handoffs/{id}/take-back", command(func(r *http.Request, c call, req TakeBackRequest) (flow.Result, error) {
		return eng.TakeBackExpected(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Expected)
	}))
	mux.HandleFunc("POST /v1/items/{id}/owner", command(func(r *http.Request, c call, req ItemOwnerRequest) (flow.Result, error) {
		return eng.SetOwnerIf(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Owner, req.ExpectedOwner)
	}))
	mux.HandleFunc("POST /v1/items/{id}/unassign", command(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return eng.Unassign(r.Context(), c.actor, c.requestID, r.PathValue("id"))
	}))
	mux.HandleFunc("POST /v1/items/{id}/plan/propose", command(func(r *http.Request, c call, req ProposeRequest) (flow.Result, error) {
		return eng.ProposePlanWithDecisions(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Slices, req.Decisions, req.Approver)
	}))
	mux.HandleFunc("POST /v1/items/{id}/plan/approve", command(func(r *http.Request, c call, req ApproveRequest) (flow.Result, error) {
		revision, err := req.effectiveRevision()
		if err != nil {
			return flow.Result{}, err
		}
		if _, session := r.Context().Value(boardSessionKey{}).(boardSession); session && revision == nil {
			return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "proposal_revision is required for board sessions"}
		}
		return eng.ApprovePlanDecisions(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Tier, revision, req.Decisions)
	}))
	mux.HandleFunc("POST /v1/items/{id}/plan/send-back", command(func(r *http.Request, c call, req SendBackRequest) (flow.Result, error) {
		return eng.SendBackPlanAtRevision(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Reason, req.Revision)
	}))
	mux.HandleFunc("POST /v1/items/{id}/plan/decide", command(func(r *http.Request, c call, req DecideRequest) (flow.Result, error) {
		return eng.DecidePlan(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Revision, req.Decisions)
	}))
	mux.HandleFunc("POST /v1/items/{id}/plan/drop", command(func(r *http.Request, c call, req PlanDropRequest) (flow.Result, error) {
		return eng.DropPlanExpected(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.PlanPreconditions)
	}))
	mux.HandleFunc("POST /v1/items/{id}/release-done", command(func(r *http.Request, c call, req ReleaseDoneRequest) (flow.Result, error) {
		return eng.ReleaseDoneIf(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.ExpectedWait)
	}))
	mux.HandleFunc("POST /v1/items/{id}/release-fix", command(func(r *http.Request, c call, req FixForwardRequest) (flow.Result, error) {
		return eng.FixForward(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Reason)
	}))
	mux.HandleFunc("POST /v1/flags", command(func(r *http.Request, c call, req FlagRequest) (flow.Result, error) {
		return eng.RaiseFlag(r.Context(), c.actor, c.requestID, req.Subject, req.Ask, req.Question, req.Owner)
	}))
	mux.HandleFunc("POST /v1/flags/{id}/resolve", command(func(r *http.Request, c call, req AnswerRequest) (flow.Result, error) {
		if req.Choice != "" {
			return eng.ResolveReleaseFailure(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Choice, req.Answer)
		}
		return eng.ResolveFlagAsOwner(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Answer, req.Owner)
	}))
	mux.HandleFunc("POST /v1/claims", command(func(r *http.Request, c call, req ClaimRequest) (flow.Result, error) {
		if req.Assigned {
			return eng.ClaimAssigned(r.Context(), c.actor, c.requestID, req.RunnerID, req.Workstream, req.SliceID, req.GitHubLogin)
		}
		return eng.Claim(r.Context(), c.actor, c.requestID, req.RunnerID, req.Workstream, req.SliceID, req.GitHubLogin)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/heartbeat", command(func(r *http.Request, c call, req ReportRequest) (flow.Result, error) {
		return eng.Heartbeat(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Note)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/flag", command(func(r *http.Request, c call, req FlagRequest) (flow.Result, error) {
		return eng.FlagRun(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Ask, req.Question, req.Owner)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/submit", command(func(r *http.Request, c call, req SubmitRequest) (flow.Result, error) {
		if flow.HoldsRunToken(req.Branch) || githubapp.Redact(req.Branch) != req.Branch {
			return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "submit branch must not contain a credential such as a run token or GitHub token"}
		}
		return s.submit(r, c, req)
	}))
	mux.HandleFunc("POST /v1/runs/{id}/release", command(func(r *http.Request, c call, req ReleaseRequest) (flow.Result, error) {
		return eng.ReleaseRunWith(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.RemoteTerminated, req.SkillFetchError)
	}))
	mux.HandleFunc("POST /v1/github/adopt", command(func(r *http.Request, c call, req AdoptRequest) (flow.Result, error) {
		return eng.AdoptPR(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/slices/{id}/auto-merge/veto", command(func(r *http.Request, c call, req AutoMergeVetoRequest) (flow.Result, error) {
		return eng.VetoAutoMerge(r.Context(), c.actor, c.requestID, r.PathValue("id"), req.Reason)
	}))
	mux.HandleFunc("POST /v1/slices/{id}/auto-merge/veto/clear", command(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return eng.ClearAutoMergeVeto(r.Context(), c.actor, c.requestID, r.PathValue("id"))
	}))
	mux.HandleFunc("POST /v1/github/auto-merge-start", command(func(r *http.Request, c call, req flow.AutoMergeStart) (flow.Result, error) {
		return eng.StartAutoMerge(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/auto-merge-result", command(func(r *http.Request, c call, req flow.AutoMergeResult) (flow.Result, error) {
		return eng.RecordAutoMergeResult(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/auto-merge-hold-expire", command(func(r *http.Request, c call, req GitHubRequest) (flow.Result, error) {
		return eng.ExpireAutoMergeHold(r.Context(), c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.AutoMergeHoldGen)
	}))
	mux.HandleFunc("POST /v1/slices/{id}/merge-hold/release", command(func(r *http.Request, c call, _ struct{}) (flow.Result, error) {
		return eng.ReleaseMergeHold(r.Context(), c.actor, c.requestID, r.PathValue("id"))
	}))
	mux.HandleFunc("POST /v1/github/observe-prs", command(func(r *http.Request, c call, req PRObservationRequest) (flow.Result, error) {
		return eng.ObservePRs(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/criteria/revise", command(func(r *http.Request, c call, req reviseCriteriaRequest) (flow.Result, error) {
		return eng.ReviseCriteria(r.Context(), c.actor, c.requestID, flow.ReviseCriteriaRequest(req))
	}))
	mux.HandleFunc("POST /v1/github/criteria-synced", command(func(r *http.Request, c call, req flow.CriteriaPRSyncedRequest) (flow.Result, error) {
		return eng.CriteriaPRSynced(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/review-replies", command(func(r *http.Request, c call, req flow.ReviewRepliesRequest) (flow.Result, error) {
		return eng.ReviewRepliesPosted(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/review-hold", command(func(r *http.Request, c call, req flow.RecordReviewHoldRequest) (flow.Result, error) {
		return eng.RecordReviewHold(r.Context(), c.actor, req.RequestID(), req)
	}))
	mux.HandleFunc("POST /v1/github/review-hold-cleared", command(func(r *http.Request, c call, req flow.ClearReviewHoldRequest) (flow.Result, error) {
		return eng.ClearReviewHold(r.Context(), c.actor, req.RequestID(), req)
	}))
	mux.HandleFunc("POST /v1/github/hold-ask", command(func(r *http.Request, c call, req flow.HoldAskRequest) (flow.Result, error) {
		return eng.HoldAskNeeded(r.Context(), c.actor, req.RequestID(), req)
	}))
	mux.HandleFunc("POST /v1/github/triage-ask", command(func(r *http.Request, c call, req flow.TriageAskRequest) (flow.Result, error) {
		return eng.TriageAskNeeded(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/triage-ask-cleared", command(func(r *http.Request, c call, req flow.TriageAskRequest) (flow.Result, error) {
		return eng.TriageAskCleared(r.Context(), c.actor, c.requestID, req)
	}))
	mux.HandleFunc("POST /v1/github/review-read", command(s.reviewRead))
	mux.HandleFunc("POST /v1/github/{event}", command(func(r *http.Request, c call, req GitHubRequest) (flow.Result, error) {
		ctx := r.Context()
		if err := eng.CheckGitHubWrite(ctx, c.actor); err != nil {
			return flow.Result{}, err
		}
		switch r.PathValue("event") {
		case "human-review":
			if req.AfterAskID == "none" || slices.ContainsFunc(req.Reviewers, func(login string) bool { return strings.Contains(login, ",") }) ||
				c.requestID != flow.HumanReviewRaiseID(req.SliceID, req.Repo, req.Number, req.HeadSHA, req.Reviewers, req.AfterAskID) {
				return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "request ID does not match the human review request"}
			}
			return eng.HumanReviewNeeded(ctx, c.actor, c.requestID, flow.HumanReviewRaise{
				SliceID: req.SliceID, Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA, URL: req.URL, Reviewers: req.Reviewers, AfterAskID: req.AfterAskID,
			})
		case "human-review-unready":
			switch req.ObservedState {
			case "missing", "closed", "merged", "open":
			default:
				return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "invalid observed PR state"}
			}
			if c.requestID != flow.HumanReviewWithdrawID(req.SliceID, req.AskIDs, req.TargetRepo, req.TargetNumber, req.TargetHead, req.ObservedState, req.Repo, req.Number, req.HeadSHA, req.ActivityHead, req.PollID) {
				return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "request ID does not match the human review withdrawal"}
			}
			return eng.HumanReviewUnready(ctx, c.actor, c.requestID, flow.HumanReviewWithdraw{
				SliceID: req.SliceID, AskIDs: req.AskIDs, TargetRepo: req.TargetRepo, TargetNumber: req.TargetNumber, TargetHead: req.TargetHead, Reason: req.Reason,
			})
		case "merge-ready":
			if !req.Success && req.AfterAskID != "" {
				return eng.WithdrawMergeAsk(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.AfterAskID, req.Reason)
			}
			return eng.MergeReadiness(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.URL, req.Success, req.Reason)
		case "merge-hold":
			return eng.SetMergeHold(ctx, c.actor, c.requestID, req.SliceID, flow.MergeHold{
				Repo: req.Repo, PRNumber: req.Number, HeadSHA: req.HeadSHA, WaitsOnPR: req.WaitsOnPR, WaitsOnSlice: req.WaitsOnSlice, Reason: req.Reason,
			})
		case "merge-hold-lifted":
			return eng.LiftMergeHold(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.SliceVersion, req.Reason)
		case "branch-update":
			return eng.BranchUpdateRequested(ctx, c.actor, c.requestID, req.SliceID, req.HeadSHA, req.BaseSHA, req.Attempt)
		case "checks-rerun":
			return eng.ChecksRerunRequested(ctx, c.actor, c.requestID, req.SliceID, req.HeadSHA, req.FailedAt)
		case "pr-rework":
			return eng.PRRework(ctx, c.actor, c.requestID, req.SliceID, req.HeadSHA, req.Reason, req.Detail, flow.ReworkOutcome{
				BaseSHA: req.BaseSHA, Attempt: req.Attempt, Permission: req.Permission, TimedOut: req.TimedOut,
			})
		case "pr-opened":
			return eng.PROpened(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA)
		case "checks":
			return eng.ChecksCompletedWith(ctx, c.actor, c.requestID, req.SliceID, req.HeadSHA, req.Success, req.Ready)
		case "ready-for-review":
			return eng.ReadyForReviewWithDecision(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.ReviewHoldGen, req.ReviewDecision, req.ChangesRequested)
		case "review-approvals":
			if req.ReviewDecision == nil {
				return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "missing review decision"}
			}
			return eng.PRApprovalsRecorded(ctx, c.actor, c.requestID, flow.PRApprovals{SliceID: req.SliceID, Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA, Approvals: req.Approvals, ReviewDecision: *req.ReviewDecision})
		case "approval-withdrawn":
			return eng.PRApprovalWithdrawn(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.SliceVersion, req.ReviewDecision)
		case "approved":
			return eng.PRApprovedWith(ctx, c.actor, c.requestID, req.SliceID, req.HeadSHA, req.By, req.AuthorType, req.AuthorCanWrite, req.ReviewDecision)
		case "changes-requested":
			return eng.PRChangesRequestedWith(ctx, c.actor, c.requestID, req.SliceID, req.By, req.Comments,
				flow.ReviewOverflow{Entries: req.Overflow, Omitted: req.OverflowOmitted}, req.RunnerNotes)
		case "review-rework":
			return eng.ReviewReworkFenced(ctx, c.actor, c.requestID, flow.ReviewReworkRequest{Repo: req.Repo, Number: req.Number, SliceID: req.SliceID, HeadSHA: req.HeadSHA, Trigger: req.Trigger, By: req.By, Comments: req.Comments, Overflow: req.Overflow, OverflowOmitted: req.OverflowOmitted, RunnerNotes: req.RunnerNotes, ReviewHoldGen: req.ReviewHoldGen, CommandID: req.CommandID})
		case "review-commands-tracked":
			if req.Held {
				return eng.HoldReviewCommands(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number)
			}
			return eng.ReviewCommandsTracked(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number)
		case "review-command":
			if req.Command == nil {
				return flow.Result{}, &flow.Error{Code: flow.CodeInvalid, Message: "missing review command"}
			}
			cmd := *req.Command
			cmd.Repo, cmd.Number = req.Repo, req.Number
			return eng.ReviewCommandRecorded(ctx, c.actor, c.requestID, req.SliceID, cmd)
		case "rework-cleared":
			return eng.ClearConflictRework(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.ExpectedHeadSHA, req.HeadSHA, req.By)
		case "rework-fixed":
			return eng.ReworkFixedWith(ctx, c.actor, c.requestID, req.SliceID, req.Repo, req.Number, req.HeadSHA, req.By, req.ReworkEvent, req.ReviewDecision)
		case "dropped-pr-merged":
			return eng.DroppedPRMerged(ctx, c.actor, c.requestID, flow.DroppedPRObservation{SliceID: req.SliceID, Repo: req.Repo, Number: req.Number})
		case "merged":
			return eng.PRMergedWith(ctx, c.actor, c.requestID, req.SliceID, req.By,
				flow.MergedPR{Repo: req.Repo, Number: req.Number, HeadSHA: req.HeadSHA, PushedBy: req.PushedBy, ChecksGreen: req.ChecksGreen},
				flow.MergeDetails{MergeCommit: req.MergeCommit, MergedAt: req.MergedAt})
		}
		return flow.Result{}, &flow.Error{Code: flow.CodeNotFound, Message: "unknown GitHub event " + r.PathValue("event")}
	}))
	return mux
}

func rejectReservedRequestID(w http.ResponseWriter, r *http.Request) bool {
	for _, value := range r.Header.Values(HeaderRequestID) {
		if flow.ReservedSlackRequestID(value) {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "reserved idempotency key"})
			return true
		}
	}
	return false
}

type call struct {
	actor     string
	requestID string
}

func command[T any](fn func(r *http.Request, c call, req T) (flow.Result, error)) http.HandlerFunc {
	return decodeCommand(fn, nil)
}

func decodeCommand[T any](fn func(r *http.Request, c call, req T) (flow.Result, error), decode func(http.ResponseWriter, *http.Request, *T) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, board := r.Context().Value(boardSessionKey{}).(boardSession)
		var runToken string
		if auth := flow.AuthFrom(r.Context()); auth != nil && auth.RunToken != "" {
			if fields := strings.Fields(r.Header.Get("Authorization")); len(fields) == 2 {
				runToken = fields[1]
			}
		}
		var req T
		if r.ContentLength != 0 {
			var err error
			if decode != nil {
				err = decode(w, r, &req)
			} else {
				if board {
					r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
				}
				dec := json.NewDecoder(r.Body)
				dec.DisallowUnknownFields()
				err = dec.Decode(&req)
				if board && err == nil && dec.Decode(new(json.RawMessage)) != io.EOF {
					err = errors.New("expected one JSON value")
				}
			}
			if err != nil {
				message := err.Error()
				if runToken != "" {
					message = strings.ReplaceAll(message, runToken, "[REDACTED]")
				}
				writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "request body: " + message})
				return
			}
		}
		c := call{actor: r.Header.Get(HeaderActor), requestID: r.Header.Get(HeaderRequestID)}
		if runToken != "" {
			payload, err := json.Marshal(req)
			if err != nil {
				writeError(w, err)
				return
			}
			if strings.Contains(c.requestID, runToken) || bytes.Contains(payload, []byte(runToken)) {
				writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "do not include the run token in command data"})
				return
			}
		}
		if c.actor == "" {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "missing " + HeaderActor + " header"})
			return
		}
		if board {
			fingerprint, err := boardFingerprint(r, req)
			if err != nil {
				writeError(w, err)
				return
			}
			r = r.WithContext(flow.WithSessionAuth(r.Context(), session.Issuer, session.Subject, fingerprint))
		}
		res, err := fn(r, c, req)
		if err != nil {
			if flow.CodeOf(err) == flow.CodeUnauthenticated {
				invalidRunToken(w, err)
				return
			}
			writeError(w, err)
			return
		}
		if res.RunToken != "" {
			w.Header().Set("Cache-Control", "no-store")
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *server) handoffPreview(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "invalid handoff preview query"})
		return
	}
	var releaseRunning bool
	if query.Has("release_running") {
		releaseRunning, err = strconv.ParseBool(query.Get("release_running"))
		if err != nil || len(query["release_running"]) != 1 {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "release_running must be a boolean"})
			return
		}
	}
	preview, err := s.eng.PreviewHandoff(r.Context(), r.Header.Get(HeaderActor), query.Get("from"), query.Get("to"), query.Get("workstream"), releaseRunning)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *server) takeBackPreview(w http.ResponseWriter, r *http.Request) {
	preview, err := s.eng.PreviewTakeBack(r.Context(), r.Header.Get(HeaderActor), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func parseGroupQuery(r *http.Request) (string, error) {
	values, ok := r.URL.Query()["group"]
	if !ok {
		return "", nil
	}
	if len(values) > 1 {
		return "", &flow.Error{Code: flow.CodeInvalid, Message: "group may only be given once"}
	}
	return flow.NormaliseGroup(values[0])
}

func (s *server) board(w http.ResponseWriter, r *http.Request) {
	archived, err := parseArchivedQuery(r)
	if err != nil {
		writeError(w, err)
		return
	}
	ws := r.URL.Query().Get("workstream")
	group, err := parseGroupQuery(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var label string
	if r.URL.Query().Has("label") {
		var err error
		label, err = flow.NormaliseLabel(r.URL.Query().Get("label"))
		if err != nil {
			writeError(w, err)
			return
		}
	}
	query := boardQueryKey{archived: archived, workstream: ws, group: group, label: label}
	for attempt := 0; ; attempt++ {
		version, found := s.boardVersion(query)
		if !found {
			writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream " + ws})
			return
		}
		entry, err := s.boardCache.get(query, version, func() (*boardEntry, error) { return s.buildBoard(query) })
		if errors.Is(err, errBoardResample) {
			if attempt == 0 && r.Context().Err() == nil {
				continue
			}
			entry, err = s.buildBoard(query)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		s.serveBoard(w, r, query, entry)
		return
	}
}

func (s *server) buildBoard(query boardQueryKey) (*boardEntry, error) {
	s.boardCache.builds.Add(1)
	archived, ws, group, label := query.archived, query.workstream, query.group, query.label
	var version boardVersion
	var tip string
	found := false
	keptWorkstreams := map[string]bool{}
	b := Board{LeaseSeconds: int64(s.eng.Config().Lease / time.Second), Limits: s.eng.Config().Limits, Workstreams: []flow.WorkstreamView{}, Items: []flow.Item{}, Slices: []flow.Slice{}, Runs: []flow.Run{}, Flags: []flow.Flag{}}
	b.Forks = s.eng.Config().Forks
	b.ReviewReads = make(map[string]BoardReviewRead)
	s.eng.ViewSeq(func(seq int64, lastEventID string, st *flow.State) {
		version.seq, tip = seq, lastEventID
		version.reviewReads = s.reviewReads.version()
		if ws != "" && st.Workstreams[ws] == nil {
			return
		}
		found = true
		for _, view := range st.WorkstreamViews() {
			if (!view.Archived || archived) && (ws == "" || view.Name == ws) && (group == "" || slices.Contains(view.Groups, group)) {
				view.Members = st.WorkstreamMembers(s.eng.Config(), view.Name)
				view.Collaborators = st.ActiveCollaborators(s.eng.Config(), view.Name)
				view.AccessRequesters, view.AccessPending = st.AccessSummary(view.Name)
				b.Workstreams = append(b.Workstreams, view)
				keptWorkstreams[view.Name] = true
			}
		}
		b.Usage = st.Usage()
		keptItems, keptSlices := map[string]bool{}, map[string]bool{}
		for _, it := range st.Items {
			if !keptWorkstreams[it.Workstream] || (label != "" && !slices.Contains(it.Labels, label)) {
				continue
			}
			keptItems[it.ID] = true
			b.Items = append(b.Items, st.ItemView(it.ID))
			if len(it.Proposal) > 0 {
				if b.Proposals == nil {
					b.Proposals = make(map[string]BoardProposal)
				}
				proposal := BoardProposal{Source: it.ProposalSource, HandProposer: it.HandProposer, Revision: it.ProposalRevision}
				if flag := st.Flags[it.ProposalFlag]; flag != nil && !flag.Closed {
					proposal.FlagID = flag.ID
				}
				b.Proposals[it.ID] = proposal
			}
		}
		for _, sl := range st.Slices {
			if !keptItems[sl.ItemID] {
				continue
			}
			keptSlices[sl.ID] = true
			b.Slices = append(b.Slices, st.SliceView(sl.ID))
			if note, ok := s.reviewReads.view(sl, st.Items[sl.ItemID]); ok {
				b.ReviewReads[sl.ID] = note
			}
		}
		for _, r := range st.Runs {
			if r.Stage == "release" {
				if keptItems[r.ItemID] && !r.Closed {
					copy := *r
					copy.RemoteURL = st.RemoteRunURL(s.eng.Config(), r)
					b.ReleaseRuns = append(b.ReleaseRuns, copy)
				}
				continue
			}
			if r.Stage == "plan" {
				if keptItems[r.ItemID] && !r.Closed {
					copy := *r
					copy.RemoteURL = st.RemoteRunURL(s.eng.Config(), r)
					b.PlanRuns = append(b.PlanRuns, copy)
				}
				continue
			}
			if !keptSlices[r.SliceID] {
				continue
			}
			if !r.Closed {
				copy := *r
				copy.RemoteURL = st.RemoteRunURL(s.eng.Config(), r)
				b.Runs = append(b.Runs, copy)
			}
		}
		for _, f := range st.Flags {
			if f.Subject.Kind == flow.SubjectItem && !keptItems[f.Subject.ID] {
				continue
			}
			if f.Subject.Kind == flow.SubjectSlice && !keptSlices[f.Subject.ID] {
				continue
			}
			if !f.Closed {
				b.Flags = append(b.Flags, st.FlagView(f))
			}
		}
	})
	if !found {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: "unknown workstream " + ws}
	}
	b.Loops = []supervise.LoopStatus{}
	if s.health != nil {
		var report supervise.Report
		version.health, report = s.health.SnapshotWithVersion()
		b.LoopsSince = &report.Since
		for _, loop := range report.Loops {
			if loop.Workstream == "" || keptWorkstreams[loop.Workstream] {
				b.Loops = append(b.Loops, loop)
			}
		}
	}
	sort.Slice(b.Items, func(i, j int) bool { return idLess(b.Items[i].ID, b.Items[j].ID) })
	sort.Slice(b.Slices, func(i, j int) bool { return idLess(b.Slices[i].ID, b.Slices[j].ID) })
	sort.Slice(b.Runs, func(i, j int) bool { return idLess(b.Runs[i].ID, b.Runs[j].ID) })
	sort.Slice(b.PlanRuns, func(i, j int) bool { return idLess(b.PlanRuns[i].ID, b.PlanRuns[j].ID) })
	sort.Slice(b.ReleaseRuns, func(i, j int) bool { return idLess(b.ReleaseRuns[i].ID, b.ReleaseRuns[j].ID) })
	sort.Slice(b.Flags, func(i, j int) bool { return idLess(b.Flags[i].ID, b.Flags[j].ID) })
	entry, err := encodeBoard(version, tip, b)
	if err == nil {
		s.boardCache.serializations.Add(1)
	}
	return entry, err
}

func (s *server) run(w http.ResponseWriter, r *http.Request) {
	var snapshot *flow.Run
	s.eng.View(func(st *flow.State) {
		if run := st.Runs[r.PathValue("id")]; run != nil {
			copy := *run
			snapshot = &copy
		}
	})
	if snapshot == nil {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown run " + strconv.Quote(r.PathValue("id"))})
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *server) history(w http.ResponseWriter, r *http.Request) {
	var history *flow.SliceHistory
	s.eng.View(func(st *flow.State) {
		if run := st.Runs[r.PathValue("id")]; run != nil && run.Stage == "" {
			snapshot := run.History
			history = &snapshot
		}
	})
	if history == nil {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown run " + strconv.Quote(r.PathValue("id"))})
		return
	}
	writeJSON(w, http.StatusOK, history)
}

func (s *server) releaseHistory(w http.ResponseWriter, r *http.Request) {
	var history *flow.ReleaseHistory
	s.eng.View(func(st *flow.State) {
		if snapshot, ok := st.ReleaseHistoryOf(r.PathValue("id")); ok {
			history = &snapshot
		}
	})
	if history == nil {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown release item"})
		return
	}
	writeJSON(w, http.StatusOK, history)
}

func (s *server) planHistory(w http.ResponseWriter, r *http.Request) {
	var history *flow.PlanHistory
	s.eng.View(func(st *flow.State) {
		if snapshot, ok := st.PlanHistoryOf(r.PathValue("id")); ok {
			history = &snapshot
		}
	})
	if history == nil {
		writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "unknown planning run"})
		return
	}
	writeJSON(w, http.StatusOK, history)
}

// brief serves the run's brief in the shape `next --json` prints, built from the same projection.
func (s *server) brief(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	query := r.URL.Query()
	page := 1
	if query.Has("review_page") {
		var err error
		page, err = strconv.Atoi(query.Get("review_page"))
		if err != nil || page < 1 {
			writeError(w, &flow.Error{Code: flow.CodeInvalid, Message: "review_page must be a positive integer"})
			return
		}
	}
	var b *Brief
	var err error
	var scope flow.ReviewScope
	s.eng.View(func(st *flow.State) {
		run := st.Runs[id]
		if run == nil {
			err = &flow.Error{Code: flow.CodeNotFound, Message: "unknown run " + strconv.Quote(id)}
			return
		}
		if query.Has("review_page") && (run.Stage == "plan" || run.Stage == "release") {
			err = &flow.Error{Code: flow.CodeInvalid, Message: "review_page applies to execution briefs only"}
			return
		}
		if page >= 3 {
			scope, _ = run.History.ReviewScope()
		}
		if page > max(1, run.History.ReviewPages) && !scope.Live {
			err = &flow.Error{Code: flow.CodeInvalid, Message: fmt.Sprintf("review page %d is not stored; %d review comment entries are not stored (review_comments_unstored)", page, run.History.ReviewCommentsUnstored)}
			return
		}
		if scope.Live && !matchesReviewPR(st, run, scope) {
			err = reviewPRConflict()
			return
		}
		switch run.Stage {
		case "plan":
			b, err = planBrief(st, run)
		case "release":
			b, err = releaseRunBrief(st, run)
		default:
			b, err = executionBrief(st, run)
			if err == nil && page == 2 {
				b.History.ReviewComments = slices.Clone(run.History.Overflow)
				b.History.ReviewCommands = []flow.HistoryCommand{}
				b.History.ReviewPage = page
				b.History.ReviewCommentsNotice = ReviewCommentsNotice
			}
		}
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if scope.Live {
		if err := s.fillLiveReviewPage(r.Context(), id, scope, &b.History, page); err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, b)
}

func executionBrief(st *flow.State, run *flow.Run) (*Brief, error) {
	sl := st.Slices[run.SliceID]
	if sl == nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: "slice " + run.SliceID + " missing from board"}
	}
	if st.Items[sl.ItemID] == nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: "item " + sl.ItemID + " missing from board"}
	}
	var after []flow.Slice
	for _, dep := range sl.After {
		if other := st.Slices[dep]; other != nil {
			after = append(after, *other)
		}
	}
	claim := flow.Claim{SkillPin: run.SkillPin, BundleHash: run.BundleHash, RunID: run.ID, SliceID: run.SliceID, Workstream: sl.Workstream, RunAs: run.RunAs, AssignedTo: run.AssignedTo, AssignedBy: run.AssignedBy, LeaseUntil: run.LeaseUntil, StartedAt: run.StartedAt}
	if claim.Workstream == "" {
		claim.Workstream = flow.DefaultWorkstream
	}
	b := ExecutionBrief(claim, st.SliceView(sl.ID), after, st.ItemView(sl.ItemID), run.History)
	return &b, nil
}

func planBrief(st *flow.State, run *flow.Run) (*Brief, error) {
	it := st.Items[run.ItemID]
	if it == nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: "item " + run.ItemID + " missing from board"}
	}
	claim := flow.PlanClaim{SkillPin: run.SkillPin, BundleHash: run.BundleHash, Stage: "plan", RunID: run.ID, ItemID: run.ItemID, Workstream: it.Workstream, RunAs: run.RunAs, AssignedTo: run.AssignedTo, AssignedBy: run.AssignedBy, LeaseUntil: run.LeaseUntil.UTC()}
	if claim.Workstream == "" {
		claim.Workstream = flow.DefaultWorkstream
	}
	items := make([]flow.Item, 0, len(st.Items))
	for _, other := range st.Items {
		if other.ID == it.ID {
			items = append(items, st.ItemView(it.ID))
		} else {
			items = append(items, *other)
		}
	}
	slices := make([]flow.Slice, 0, len(st.Slices))
	for _, sl := range st.Slices {
		slices = append(slices, *sl)
	}
	p, err := PlanningContext(claim, items, slices, st.WorkstreamViews())
	if err != nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: err.Error()}
	}
	p.History = run.PlanHistory
	b := PlanBriefClaim(claim).WithPlan(p)
	return &b, nil
}

func releaseRunBrief(st *flow.State, run *flow.Run) (*Brief, error) {
	if st.Items[run.ItemID] == nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: "item " + run.ItemID + " missing from board"}
	}
	it := st.ItemView(run.ItemID)
	claim := flow.ReleaseClaim{SkillPin: run.SkillPin, BundleHash: run.BundleHash, Stage: "release", RunID: run.ID, ItemID: run.ItemID, Workstream: it.Workstream, RunAs: run.RunAs, AssignedTo: run.AssignedTo, AssignedBy: run.AssignedBy, LeaseUntil: run.LeaseUntil.UTC()}
	if claim.Workstream == "" {
		claim.Workstream = flow.DefaultWorkstream
	}
	slices := make([]flow.Slice, 0, len(it.Slices))
	for _, id := range it.Slices {
		if st.Slices[id] != nil {
			slices = append(slices, st.SliceView(id))
		}
	}
	history, _ := st.ReleaseHistoryOf(it.ID)
	p, err := ReleaseContext(claim, []flow.Item{it}, slices, history)
	if err != nil {
		return nil, &flow.Error{Code: flow.CodeNotFound, Message: err.Error()}
	}
	b := ReleaseBriefClaim(claim).WithRelease(p)
	return &b, nil
}

func (s *server) inbox(w http.ResponseWriter, r *http.Request) {
	out := []flow.Flag{}
	s.eng.View(func(st *flow.State) {
		for _, f := range st.Inbox(r.PathValue("owner")) {
			out = append(out, st.FlagView(f))
		}
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	out := s.eng.EventsAfter(after, limit)
	if out == nil {
		out = []flow.Event{}
	}
	if err := s.redactProposalEvents(r, out); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) tick(w http.ResponseWriter, r *http.Request) {
	res, err := s.eng.TickRequestAs(r.Context(), r.Header.Get(HeaderActor), r.Header.Get(HeaderRequestID))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	switch value := v.(type) {
	case flow.Result:
		value.Events = redactTeamThreads(redactRemoteEvents(value.Events))
		v = value
	case []flow.Event:
		v = redactTeamThreads(redactRemoteEvents(value))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var fe *flow.Error
	if !errors.As(err, &fe) {
		writeJSON(w, http.StatusInternalServerError, flow.Error{Code: "internal", Message: err.Error()})
		return
	}
	status := map[flow.ErrorCode]int{
		flow.CodeUnauthenticated: http.StatusUnauthorized,
		flow.CodeForbidden:       http.StatusForbidden,
		"unavailable":            http.StatusServiceUnavailable,
		flow.CodeInvalid:         http.StatusBadRequest,
		flow.CodeNotFound:        http.StatusNotFound,
		flow.CodeConflict:        http.StatusConflict,
		flow.CodeNoCapacity:      http.StatusConflict,
		flow.CodeNoWork:          http.StatusConflict,
	}[fe.Code]
	if status == 0 {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, fe)
}

func idLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func parseArchivedQuery(r *http.Request) (bool, error) {
	values, ok := r.URL.Query()["archived"]
	if !ok {
		return false, nil
	}
	if len(values) != 1 {
		return false, &flow.Error{Code: flow.CodeInvalid, Message: "archived may only be given once"}
	}
	value, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, &flow.Error{Code: flow.CodeInvalid, Message: "archived must be a boolean"}
	}
	return value, nil
}

func (s *server) runSkill(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	grant, scoped := flow.RunGrantFrom(r.Context())
	auth := flow.VerifiedAuth(r.Context())
	operator := r.Context().Value(boardSessionKey{}) == nil && auth != nil && auth.Request == "" && slices.Contains(s.eng.Config().Operators, r.Header.Get(HeaderActor))
	if scoped && grant.RunID != id || s.authEnabled && !scoped && r.Context().Value(localRequest{}) != true && !operator {
		writeError(w, &flow.Error{Code: flow.CodeForbidden, Message: "skill archive access denied"})
		return
	}
	data, err := s.eng.RunSkillArchive(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, bytes.NewReader(data))
	}
}

type ReleaseRequest struct {
	RemoteTerminated bool   `json:"remote_terminated,omitempty"`
	SkillFetchError  string `json:"skill_fetch_error,omitempty"`
}

func (req *ReleaseRequest) UnmarshalJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid release request")
	}
	type plain ReleaseRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(req))
}
