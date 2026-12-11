package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/processenv"
)

type PRState string

const (
	PROpen   PRState = "OPEN"
	PRMerged PRState = "MERGED"
	PRClosed PRState = "CLOSED"
)

type Checks string

const (
	ChecksNone    Checks = "none"
	ChecksPending Checks = "pending"
	ChecksSuccess Checks = "success"
	ChecksFailure Checks = "failure"
)

type ReviewState string

const (
	ReviewApproved         ReviewState = "APPROVED"
	ReviewChangesRequested ReviewState = "CHANGES_REQUESTED"
	ReviewCommented        ReviewState = "COMMENTED"
	ReviewDismissed        ReviewState = "DISMISSED"
)

type Review struct {
	AuthorPerson bool
	AuthorBot    bool
	ID           string
	Author       string
	State        ReviewState
	CommitSHA    string
	SubmittedAt  time.Time
}

type Snapshot struct {
	ChecksRead         bool
	AnyRequired        bool
	NonRequiredFailing []string
	NonRequiredPending []string
	RerunScope         RerunScope
	RerunBaseline      time.Time
	ApprovalChecks     []string
	ApprovalWaiting    []string

	Mergeable             string
	MergeState            string
	ReviewDecision        string
	ReviewDecisionUnknown bool
	FailedAt              time.Time
	Unrerunnable          []string
	Repo                  string
	Number                int
	WebURL                string
	HeadSHA               string
	BaseSHA               string
	ChangedFiles          *int
	HeadAuthor            string
	Draft                 bool
	State                 PRState
	HeadChecks            Checks
	ChecksGreenAt         time.Time
	Reviews               []Review
	ReviewsIncomplete     bool
	ReviewsGap            Gap
	MergedBy              string
	MergeCommit           string
	MergedAt              time.Time
	ClosedAt              time.Time
	UpdatedAt             time.Time
}

type Source interface {
	PRForBranch(ctx context.Context, repo, branch string) (*Snapshot, error)
}

type GH struct {
	reviewHost       string
	ReviewPageBudget int
	Run              func(ctx context.Context, args ...string) ([]byte, error)
	Environ          func(context.Context, string, []string) ([]string, error)
	Redact           func(string) string
	Holds            func([]byte) bool
}

const prFields = "number,url,headRefOid,isDraft,state,updatedAt,mergedBy,mergeCommit,mergedAt,closedAt,reviews,statusCheckRollup,commits,mergeable,mergeStateStatus,reviewDecision,changedFiles"

func (g GH) PRForBranch(ctx context.Context, repo, branch string) (*Snapshot, error) {
	out, err := g.call(ctx, repo, "pr", "list", "--repo", repo, "--head", branch, "--state", "all", "--limit", "10", "--json", prFields)
	if err != nil {
		return nil, err
	}
	return ParsePRList(repo, out)
}

func runGH(ctx context.Context, environ func(context.Context, string, []string) ([]string, error), target string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = processenv.WithoutSlackToken(os.Environ())
	var token string
	if environ != nil {
		var err error
		cmd.Env, err = environ(ctx, target, cmd.Env)
		if err != nil {
			if errors.Is(err, githubapp.ErrNotInstalled) {
				return nil, err
			}
			return nil, fmt.Errorf("github app token: %s", githubapp.Redact(err.Error()))
		}
		cmd.Env = processenv.WithoutSlackToken(cmd.Environ())
		for _, entry := range cmd.Env {
			if value, ok := strings.CutPrefix(entry, "GH_TOKEN="); ok {
				token = value
			}
		}
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		message := fmt.Sprintf("gh %s: %v: %s", strings.Join(args[:2], " "), err, strings.TrimSpace(stderr.String()))
		if token != "" {
			message = strings.ReplaceAll(message, token, "[redacted]")
		}
		return nil, fmt.Errorf("%s", githubapp.Redact(message))
	}
	if token != "" && strings.Contains(string(out), token) {
		return nil, fmt.Errorf("gh output contains the GitHub App token")
	}
	return out, nil
}

type ghPR struct {
	MergeCommit *struct{ OID string } `json:"mergeCommit"`
	MergedAt    time.Time             `json:"mergedAt"`
	ClosedAt    time.Time             `json:"closedAt"`

	Mergeable      string                  `json:"mergeable"`
	MergeState     string                  `json:"mergeStateStatus"`
	ReviewDecision *string                 `json:"reviewDecision"`
	Number         int                     `json:"number"`
	URL            string                  `json:"url"`
	HeadRefOid     string                  `json:"headRefOid"`
	BaseRefOid     string                  `json:"baseRefOid"`
	ChangedFiles   *int                    `json:"changedFiles"`
	IsDraft        bool                    `json:"isDraft"`
	State          PRState                 `json:"state"`
	UpdatedAt      time.Time               `json:"updatedAt"`
	MergedBy       *struct{ Login string } `json:"mergedBy"`
	Commits        []struct {
		Oid     string `json:"oid"`
		Authors []struct {
			Login string `json:"login"`
		} `json:"authors"`
	} `json:"commits"`
	Reviews []struct {
		ID          string                 `json:"id"`
		Author      struct{ Login string } `json:"author"`
		State       ReviewState            `json:"state"`
		SubmittedAt time.Time              `json:"submittedAt"`
		Commit      struct{ Oid string }   `json:"commit"`
	} `json:"reviews"`
	StatusCheckRollup []struct {
		Typename     string    `json:"__typename"`
		Name         string    `json:"name"`
		WorkflowName string    `json:"workflowName"`
		Context      string    `json:"context"`
		Status       string    `json:"status"`
		Conclusion   string    `json:"conclusion"`
		State        string    `json:"state"`
		StartedAt    time.Time `json:"startedAt"`
		CompletedAt  time.Time `json:"completedAt"`
	} `json:"statusCheckRollup"`
}

func ParsePRList(repo string, data []byte) (*Snapshot, error) {
	var prs []ghPR
	if err := json.Unmarshal(data, &prs); err != nil {
		return nil, fmt.Errorf("gh pr list output: %w", err)
	}
	if len(prs) == 0 {
		return nil, nil
	}
	sort.SliceStable(prs, func(i, j int) bool {
		if (prs[i].State == PROpen) != (prs[j].State == PROpen) {
			return prs[i].State == PROpen
		}
		return prs[i].UpdatedAt.After(prs[j].UpdatedAt)
	})
	snap := snapshotOf(repo, prs[0])
	if len(snap.Reviews) >= 100 {
		snap.ReviewsIncomplete = true
		snap.ReviewsGap = Gap{"snapshot.reviews", len(snap.Reviews), -1, "gh pr list returns at most 100"}
	}
	return snap, nil
}

func snapshotOf(repo string, p ghPR) *Snapshot {
	snap := &Snapshot{Repo: repo, Number: p.Number, WebURL: p.URL, HeadSHA: p.HeadRefOid, Draft: p.IsDraft, State: p.State, HeadChecks: ChecksNone, Mergeable: p.Mergeable, MergeState: p.MergeState, UpdatedAt: p.UpdatedAt}
	if p.ReviewDecision == nil {
		snap.ReviewDecisionUnknown = true
	} else {
		snap.ReviewDecision = *p.ReviewDecision
	}
	snap.BaseSHA, snap.ChangedFiles = p.BaseRefOid, p.ChangedFiles
	if p.MergedBy != nil {
		snap.MergedBy = p.MergedBy.Login
	}
	snap.MergedAt, snap.ClosedAt = p.MergedAt, p.ClosedAt
	if p.MergeCommit != nil {
		snap.MergeCommit = p.MergeCommit.OID
	}
	for _, commit := range p.Commits {
		if commit.Oid != p.HeadRefOid {
			continue
		}
		for _, author := range commit.Authors {
			if author.Login != "" {
				snap.HeadAuthor = author.Login
				break
			}
		}
		break
	}
	for _, r := range p.Reviews {
		id := r.ID
		if id == "" {
			id = r.Author.Login + "@" + r.Commit.Oid + "@" + r.SubmittedAt.Format(time.RFC3339)
		}
		snap.Reviews = append(snap.Reviews, Review{ID: id, Author: r.Author.Login, State: r.State, CommitSHA: r.Commit.Oid, SubmittedAt: r.SubmittedAt})
	}
	obs := make([]checkObs, 0, len(p.StatusCheckRollup))
	for _, c := range p.StatusCheckRollup {
		completed := c.CompletedAt
		if c.Typename == "StatusContext" {
			completed = c.StartedAt
		}
		obs = append(obs, checkObs{typename: c.Typename, workflow: c.WorkflowName, name: c.Name, context: c.Context,
			status: c.Status, conclusion: c.Conclusion, state: c.State, started: c.StartedAt, completed: completed})
	}
	latest := latestChecks(obs)
	snap.HeadChecks, snap.FailedAt, snap.Unrerunnable, _ = foldChecks(latest, nil)
	if snap.HeadChecks == ChecksSuccess {
		snap.ChecksGreenAt = checksCompletion(latest)
	}
	snap.RerunBaseline = snap.FailedAt
	return snap
}

func checkResult(typename, status, conclusion, state string) Checks {
	if typename == "StatusContext" {
		switch state {
		case "SUCCESS":
			return ChecksSuccess
		case "PENDING", "EXPECTED":
			return ChecksPending
		}
		return ChecksFailure
	}
	if status != "COMPLETED" {
		return ChecksPending
	}
	switch conclusion {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return ChecksSuccess
	}
	return ChecksFailure
}

func worse(a, b Checks) Checks {
	rank := map[Checks]int{ChecksNone: 0, ChecksSuccess: 1, ChecksPending: 2, ChecksFailure: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}
