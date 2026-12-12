package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	requiredChecksPrefix = `query($owner:String!,$name:String!,$number:Int!,$endCursor:String){repository(owner:$owner,name:$name){pullRequest(number:$number){headRefOid commits(last:1){nodes{commit{oid statusCheckRollup{contexts(first:100,after:$endCursor){pageInfo{hasNextPage endCursor} nodes{__typename ... on CheckRun{name status conclusion startedAt completedAt isRequired(pullRequestNumber:$number) checkSuite{`
	requiredChecksSuffix = `workflowRun{databaseId workflow{name}}}} ... on StatusContext{context state createdAt isRequired(pullRequestNumber:$number)}}}}}}}}}}`
	requiredChecksQuery  = requiredChecksPrefix + requiredChecksSuffix
	mergeChecksQuery     = requiredChecksPrefix + `app{databaseId} ` + requiredChecksSuffix
)

type RequiredCheckReader interface {
	RequiredChecks(ctx context.Context, snap *Snapshot) error
}

type RerunScope struct {
	Scoped bool
	Runs   []int64
}

type checkObs struct {
	typename, workflow, name, context, status, conclusion, state string
	started, completed                                           time.Time
	required                                                     bool
	runID, appID                                                 int64
}

func (check checkObs) result() Checks {
	return checkResult(check.typename, check.status, check.conclusion, check.state)
}

func (check checkObs) label() string {
	if check.typename == "StatusContext" {
		return check.context
	}
	return check.name
}

func latestChecks(obs []checkObs) map[[4]string]checkObs {
	latest := make(map[[4]string]checkObs)
	for _, check := range obs {
		key := [4]string{check.typename, check.workflow, check.name, check.context}
		if prev, ok := latest[key]; !ok || !check.started.Before(prev.started) {
			latest[key] = check
		}
	}
	return latest
}

func checksCompletion(latest map[[4]string]checkObs) time.Time {
	var completion time.Time
	for _, check := range latest {
		if check.completed.IsZero() {
			return time.Time{}
		}
		if check.completed.After(completion) {
			completion = check.completed
		}
	}
	return completion
}

func foldChecks(latest map[[4]string]checkObs, include func(checkObs) bool) (state Checks, failedAt time.Time, unrerunnable []string, runs []int64) {
	state = ChecksNone
	for _, check := range latest {
		if include != nil && !include(check) {
			continue
		}
		result := check.result()
		state = worse(state, result)
		if result != ChecksFailure {
			continue
		}
		if check.started.After(failedAt) {
			failedAt = check.started
		}
		if label := check.label(); label != "" && (check.typename == "StatusContext" || check.workflow == "") {
			unrerunnable = append(unrerunnable, label)
		}
		if check.typename == "CheckRun" && check.runID != 0 {
			runs = append(runs, check.runID)
		}
	}
	slices.Sort(unrerunnable)
	slices.Sort(runs)
	return state, failedAt, unrerunnable, slices.Compact(runs)
}

func (snap *Snapshot) rerunBaseline() time.Time {
	if snap.FailedAt.After(snap.RerunBaseline) {
		return snap.FailedAt
	}
	return snap.RerunBaseline
}

func (snap *Snapshot) requiredOnlyUnstable() bool {
	return snap.ChecksRead && snap.AnyRequired && snap.HeadChecks == ChecksSuccess &&
		(len(snap.NonRequiredFailing) > 0 || len(snap.NonRequiredPending) > 0)
}

func (g GH) RequiredChecks(ctx context.Context, snap *Snapshot) error {
	obs, err := g.readRequiredChecks(ctx, "", snap, requiredChecksQuery)
	if err != nil {
		return err
	}
	snap.applyRequiredChecks(obs)
	return nil
}

func (g GH) readRequiredChecks(ctx context.Context, host string, snap *Snapshot, query string) ([]checkObs, error) {
	owner, name, _ := strings.Cut(snap.Repo, "/")
	args := []string{"api", "graphql"}
	if host != "" {
		args = append(args, "--hostname", host)
	}
	data, err := g.call(ctx, snap.Repo, append(args, "--paginate", "-f", "query="+query,
		"-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(snap.Number))...)
	if err != nil {
		return nil, err
	}
	return parseRequiredChecks(data, snap.HeadSHA)
}

func (snap *Snapshot) setAsideApprovalChecks(latest map[[4]string]checkObs) (waiting []string, setAside bool) {
	if len(snap.ApprovalChecks) == 0 {
		return nil, false
	}
	anyRequired := false
	for _, check := range latest {
		anyRequired = anyRequired || check.required
	}
	for key, check := range latest {
		if !slices.Contains(snap.ApprovalChecks, check.label()) {
			continue
		}
		delete(latest, key)
		setAside = true
		if (check.required || !anyRequired) && check.result() != ChecksSuccess {
			waiting = append(waiting, check.label())
		}
	}
	slices.Sort(waiting)
	return slices.Compact(waiting), setAside
}

func (snap *Snapshot) applyRequiredChecks(obs []checkObs) {
	latest := latestChecks(obs)
	waiting, setAside := snap.setAsideApprovalChecks(latest)
	state, failedAt, unrerunnable, _ := foldChecks(latest, nil)
	if setAside && len(latest) == 0 {
		state = ChecksSuccess
	}
	baseline := snap.rerunBaseline()
	if failedAt.After(baseline) {
		baseline = failedAt
	}
	var anyRequired bool
	var failing, pending []string
	for _, check := range latest {
		if check.required {
			anyRequired = true
			continue
		}
		switch check.result() {
		case ChecksFailure:
			failing = append(failing, check.label())
		case ChecksPending:
			pending = append(pending, check.label())
		}
	}
	var scope RerunScope
	if anyRequired {
		scope.Scoped = true
		state, failedAt, unrerunnable, scope.Runs = foldChecks(latest, func(check checkObs) bool { return check.required })
		slices.Sort(failing)
		slices.Sort(pending)
		maps.DeleteFunc(latest, func(_ [4]string, check checkObs) bool { return !check.required })
	} else {
		failing, pending = nil, nil
	}
	if setAside && state == ChecksSuccess {
		snap.ChecksGreenAt = checksCompletion(latest)
	}
	snap.HeadChecks, snap.FailedAt, snap.Unrerunnable = state, failedAt, unrerunnable
	snap.ChecksRead, snap.AnyRequired, snap.RerunScope, snap.RerunBaseline = true, anyRequired, scope, baseline
	snap.NonRequiredFailing, snap.NonRequiredPending = slices.Compact(failing), slices.Compact(pending)
	snap.ApprovalWaiting = waiting
}

type requiredCheckNode struct {
	Typename                                 string `json:"__typename"`
	Name, Context, Status, Conclusion, State string
	StartedAt, CompletedAt, CreatedAt        time.Time
	IsRequired                               *bool
	CheckSuite                               struct {
		App         struct{ DatabaseID int64 }
		WorkflowRun struct {
			DatabaseID int64
			Workflow   struct{ Name string }
		}
	}
}

type requiredCheckPage struct {
	Errors []json.RawMessage
	Data   struct {
		Repository *struct {
			PullRequest *struct {
				HeadRefOid string
				Commits    struct {
					Nodes []struct {
						Commit *requiredCheckCommit
					}
				}
			}
		}
	}
}

type requiredCheckCommit struct {
	Oid               string
	StatusCheckRollup json.RawMessage
}

type requiredCheckRollup struct {
	Contexts *struct {
		PageInfo *struct {
			HasNextPage *bool
			EndCursor   string
		}
		Nodes []requiredCheckNode
	}
}

func parseRequiredChecks(data []byte, head string) ([]checkObs, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var obs []checkObs
	for pageNumber, more := 1, true; ; pageNumber++ {
		var page requiredCheckPage
		err := decoder.Decode(&page)
		if errors.Is(err, io.EOF) && !more {
			return obs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("required-check page %d: %w", pageNumber, err)
		}
		if !more {
			return nil, errors.New("unexpected extra required-check page")
		}
		if len(page.Errors) > 0 {
			return nil, fmt.Errorf("required-check page %d returned GraphQL errors", pageNumber)
		}
		repo := page.Data.Repository
		if repo == nil || repo.PullRequest == nil {
			return nil, errors.New("required-check response has no pull request")
		}
		pr := repo.PullRequest
		commits := pr.Commits.Nodes
		if head == "" || pr.HeadRefOid != head || len(commits) != 1 || commits[0].Commit == nil || commits[0].Commit.Oid != head {
			return nil, errors.New("required-check response does not match the PR head")
		}
		rawRollup := commits[0].Commit.StatusCheckRollup
		if string(rawRollup) == "null" && pageNumber == 1 {
			more = false
			continue
		}
		var rollup requiredCheckRollup
		if err := json.Unmarshal(rawRollup, &rollup); err != nil {
			return nil, fmt.Errorf("required-check rollup: %w", err)
		}
		if rollup.Contexts == nil || rollup.Contexts.PageInfo == nil || rollup.Contexts.PageInfo.HasNextPage == nil || rollup.Contexts.Nodes == nil {
			return nil, errors.New("required-check response has incomplete contexts")
		}
		contexts := rollup.Contexts
		more = *contexts.PageInfo.HasNextPage
		if more && contexts.PageInfo.EndCursor == "" {
			return nil, errors.New("required-check response has no cursor for the next page")
		}
		for _, node := range contexts.Nodes {
			if node.IsRequired == nil || (node.Typename != "CheckRun" && node.Typename != "StatusContext") {
				return nil, errors.New("required-check response has an unreadable check")
			}
			started, completed := node.StartedAt, node.CompletedAt
			if node.Typename == "StatusContext" {
				started, completed = node.CreatedAt, node.CreatedAt
			}
			run := node.CheckSuite.WorkflowRun
			obs = append(obs, checkObs{typename: node.Typename, name: node.Name, context: node.Context,
				status: node.Status, conclusion: node.Conclusion, state: node.State, started: started, completed: completed,
				required: *node.IsRequired, runID: run.DatabaseID, workflow: run.Workflow.Name, appID: node.CheckSuite.App.DatabaseID})
		}
	}
}
