package github

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

type PublishOptions struct {
	commentClaims                        map[string][]CommentClaim
	claimLogins                          map[string]string
	Claim, ClaimLogin, Label             string
	Project                              Project
	Repo                                 string
	Field, Instance, Assignee, StateFile string
	Mapping                              map[string]string
}

type ProjectBoard interface {
	Publish(ctx context.Context, options PublishOptions, input io.Reader, out, notes io.Writer) error
}

func DefaultMapping() map[string]string {
	return map[string]string{"planning": "Ready", "ready": "Ready", "claimed": "In progress", "adopted": "In progress", "submitted": "In progress", "pr_open": "In progress", "rework": "In progress", "in_review": "In review", "approved": "In review", "done": "Done"}
}

func KnownTransition(name string) bool {
	switch name {
	case "planning", "ready", "executing", "awaiting_release", "releasing", "done", "dropped", "claimed", "adopted", "submitted", "pr_open", "in_review", "approved", "merged", "rework", "stalled", "parked", "flagged", "asked", "answered", "ask_timed_out", flow.TransitionClaimReleased, flow.TransitionHumanReviewNeeded, flow.TransitionSliceDropped:
		return true
	}
	return false
}

func SliceDropTransition(record flow.Transition) bool {
	return record.Transition == flow.TransitionSliceDropped || record.Transition == "dropped" && record.SliceID != ""
}

type publishedIssue struct {
	AdoptedSeq int64    `json:"adopted_seq,omitempty"`
	Status     string   `json:"status,omitempty"`
	Assigned   string   `json:"assigned,omitempty"`
	Linked     []string `json:"linked,omitempty"`
}

type publishState struct {
	Issues    map[string]*publishedIssue `json:"issues"`
	Seq       int64                      `json:"seq,omitempty"`
	Completed []string                   `json:"completed,omitempty"`
}

func loadPublishState(path string) (publishState, error) {
	var state publishState
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return state, err
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return state, err
		}
	}
	if state.Issues == nil {
		state.Issues = map[string]*publishedIssue{}
	}
	return state, nil
}

func savePublishState(path string, state publishState) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > flow.MaxPublisherState {
		return fmt.Errorf("publisher state too large")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

var issueReference = regexp.MustCompile(`^([A-Za-z0-9-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)

func (g GH) resolveIssue(ctx context.Context, board *projectBoard, ref, repo string) (*projectIssue, error) {
	if match := issueReference.FindStringSubmatch(ref); match != nil && (repo == "" || strings.EqualFold(repo, match[1])) && !strings.HasSuffix(match[1], "/.") && !strings.HasSuffix(match[1], "/..") {
		for _, issue := range board.Issues {
			if strings.EqualFold(issue.ref(), ref) {
				return issue, nil
			}
		}
		number, err := strconv.Atoi(match[2])
		if err != nil {
			return nil, err
		}
		issue, err := g.getIssue(ctx, match[1], number)
		if err != nil {
			return nil, err
		}
		board.Issues = append(board.Issues, issue)
		return issue, nil
	}
	var found *projectIssue
	for _, issue := range board.Issues {
		if issue.ID != "" && (repo == "" || strings.EqualFold(repo, issue.Repo)) && bodyRef(issue.Body) == ref {
			if found != nil {
				return nil, nil
			}
			found = issue
		}
	}
	return found, nil
}

func includesFold(values []string, value string) bool {
	for _, entry := range values {
		if strings.EqualFold(entry, value) {
			return true
		}
	}
	return false
}

func (g GH) Publish(ctx context.Context, options PublishOptions, input io.Reader, out, notes io.Writer) error {
	if options.Claim == "" {
		options.Claim = "label"
	}
	if options.Claim != "label" && options.Claim != "comment" {
		return fmt.Errorf("claim must be label or comment")
	}
	if options.Claim == "label" && (options.Project.Owner == "" || options.Project.Number <= 0) {
		return fmt.Errorf("label claims require a project")
	}
	if options.Claim == "comment" {
		if options.Label == "" {
			options.Label = "metronome"
		}
		if strings.TrimSpace(options.Label) == "" || strings.Contains(options.Label, ",") {
			return fmt.Errorf("label must be one nonempty label")
		}
	}
	options.commentClaims = map[string][]CommentClaim{}
	options.claimLogins = map[string]string{}
	state, err := loadPublishState(options.StateFile)
	if err != nil {
		return err
	}
	if options.StateFile == "" {
		fmt.Fprintln(notes, "publisher state is not persisted; use metronome publish")
	}
	if options.Mapping == nil {
		options.Mapping = DefaultMapping()
	}
	var board projectBoard
	if options.Claim == "label" {
		board, err = g.scanProject(ctx, options.Project, options.Field)
		if err != nil {
			return err
		}
		for _, target := range options.Mapping {
			if target != "" && board.Options[target] == "" {
				return fmt.Errorf("project field lacks option %q", target)
			}
		}
		if options.Assignee == "" {
			login, err := g.Login(ctx, options.Project.Owner)
			if err != nil {
				return fmt.Errorf("could not read the signed-in login (give --assignee LOGIN; required with a GitHub App): %w", err)
			}
			options.Assignee = login
		}
	}
	resolver := &commentIssueResolver{}
	created := map[string]bool{}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	save := func() error { return savePublishState(options.StateFile, state) }
	for scanner.Scan() {
		var record flow.Transition
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("transition: %w", err)
		}
		if record.Ref == "" || record.Transition == "" || record.ItemID == "" || record.Seq <= 0 {
			return fmt.Errorf("transition needs seq, item_id, ref and transition")
		}
		if !KnownTransition(record.Transition) {
			continue
		}
		key := record.ItemID + "/" + record.SliceID + "/" + record.Transition
		if record.Seq > 0 && (record.Seq < state.Seq || record.Seq == state.Seq && slices.Contains(state.Completed, key)) {
			continue
		}
		actionable := true
		var issue *projectIssue
		var err error
		if SliceDropTransition(record) {
			actionable = false
		} else if options.Claim == "comment" {
			actionable = record.Transition == "claimed" || record.Transition == "adopted" || record.Transition == "done" || record.Transition == "dropped" || record.Transition == flow.TransitionClaimReleased || record.PR != nil && record.PR.Number > 0
			if actionable {
				issue, err = g.resolveCommentIssueCached(ctx, options, record.Ref, resolver)
			}
		} else {
			issue, err = g.resolveIssue(ctx, &board, record.Ref, options.Repo)
		}
		if err != nil {
			return err
		}
		if SliceDropTransition(record) {
		} else if issue == nil {
			if options.Claim != "comment" {
				fmt.Fprintf(notes, "%s: no unique project issue; skipped\n", record.Ref)
			} else if actionable {
				fmt.Fprintf(notes, "%s: no unique source issue; skipped\n", record.Ref)
			}
		} else if issue.IsPullRequest {
			fmt.Fprintf(notes, "%s: pull request, not a source issue; skipped\n", record.Ref)
		} else {
			ref := strings.ToLower(issue.ref())
			entry := state.Issues[ref]
			if entry == nil || record.AdoptedSeq > 0 && record.AdoptedSeq != entry.AdoptedSeq {
				entry = &publishedIssue{AdoptedSeq: record.AdoptedSeq}
				state.Issues[ref] = entry
			}
			if err := g.publishRecord(ctx, options, board, issue, entry, record, created, save, out, notes); err != nil {
				return err
			}
			if record.Transition == "done" || record.Transition == "dropped" {
				delete(state.Issues, ref)
			}
		}
		if record.Seq > state.Seq {
			state.Seq, state.Completed = record.Seq, nil
		}
		state.Completed = append(state.Completed, key)
		if err := save(); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (g GH) publishRecord(ctx context.Context, options PublishOptions, board projectBoard, issue *projectIssue, entry *publishedIssue, record flow.Transition, created map[string]bool, save func() error, out, notes io.Writer) error {
	endpoint := issue.endpoint()
	label := claimPrefix + options.Instance
	if options.Claim != "comment" && (record.Transition == "claimed" || record.Transition == "adopted") {
		if !includesFold(issue.Labels, label) {
			if !created[issue.Repo] {
				if _, err := g.call(ctx, issue.Repo, "label", "create", label, "--repo", issue.Repo, "--force", "--color", "BFDADC", "--description", "Claimed by Metronome instance "+options.Instance); err != nil {
					return err
				}
				created[issue.Repo] = true
			}
			if _, err := g.call(ctx, issue.Repo, "api", "-X", "POST", endpoint+"/labels", "-f", "labels[]="+label); err != nil {
				return err
			}
			issue.Labels = append(issue.Labels, label)
			fmt.Fprintf(out, "claimed %s\n", issue.ref())
		}
		if record.Transition == "claimed" && !includesFold(issue.Assignees, options.Assignee) {
			if _, err := g.call(ctx, issue.Repo, "api", "-X", "POST", endpoint+"/assignees", "-f", "assignees[]="+options.Assignee); err != nil {
				return err
			}
			issue.Assignees = append(issue.Assignees, options.Assignee)
			entry.Assigned = options.Assignee
			if err := save(); err != nil {
				return err
			}
		}
	}
	if options.Claim == "comment" {
		if err := g.publishClaimComment(ctx, options, issue, record, out); err != nil {
			return err
		}
	}
	if record.PR != nil && record.PR.Number > 0 {
		pr := fmt.Sprintf("%s#%d", record.PR.Repo, record.PR.Number)
		if !slices.Contains(entry.Linked, pr) {
			marker := "<!-- metronome:pr " + pr + " -->"
			linked, err := g.hasComment(ctx, issue.Repo, endpoint, marker)
			if err != nil {
				return err
			}
			if !linked {
				body := fmt.Sprintf("Metronome slice %s: https://github.com/%s/pull/%d\n\n%s", record.SliceID, record.PR.Repo, record.PR.Number, marker)
				if _, err := g.call(ctx, issue.Repo, "api", endpoint+"/comments", "-f", "body="+body); err != nil {
					return err
				}
				fmt.Fprintf(out, "commented %s %s\n", issue.ref(), pr)
			}
			entry.Linked = append(entry.Linked, pr)
			if err := save(); err != nil {
				return err
			}
		}
	}
	if options.Claim == "comment" {
		return nil
	}
	if target := options.Mapping[record.Transition]; target != "" {
		switch {
		case issue.ID == "":
			fmt.Fprintf(notes, "%s: not on project; Status skipped\n", issue.ref())
		case entry.Status != "" && issue.Status != entry.Status:
			fmt.Fprintf(notes, "%s: Status is %s, changed since Metronome set %s; left alone\n", issue.ref(), issue.Status, entry.Status)
		case issue.Status == target:
			entry.Status = target
		default:
			if err := g.setStatus(ctx, board, issue, target); err != nil {
				return err
			}
			entry.Status, issue.Status = target, target
			fmt.Fprintf(out, "set %s %s\n", issue.ref(), target)
		}
		if err := save(); err != nil {
			return err
		}
	}
	if record.Transition == "done" && !strings.EqualFold(issue.State, "closed") {
		if _, err := g.call(ctx, issue.Repo, "api", "-X", "PATCH", endpoint, "-f", "state=closed", "-f", "state_reason=completed"); err != nil {
			return err
		}
		issue.State = "closed"
		fmt.Fprintf(out, "closed %s\n", issue.ref())
	}
	if record.Transition == "done" || record.Transition == "dropped" || record.Transition == flow.TransitionClaimReleased {
		if includesFold(issue.Labels, label) {
			if _, err := g.call(ctx, issue.Repo, "api", "-X", "DELETE", endpoint+"/labels/"+url.PathEscape(label)); err != nil {
				return err
			}
			issue.Labels = slices.DeleteFunc(issue.Labels, func(value string) bool { return strings.EqualFold(value, label) })
		}
		if entry.Assigned != "" && includesFold(issue.Assignees, entry.Assigned) {
			if _, err := g.call(ctx, issue.Repo, "api", "-X", "DELETE", endpoint+"/assignees", "-f", "assignees[]="+entry.Assigned); err != nil {
				return err
			}
			issue.Assignees = slices.DeleteFunc(issue.Assignees, func(value string) bool { return strings.EqualFold(value, entry.Assigned) })
		}
		entry.Assigned = ""
	}
	return nil
}

func (g GH) hasComment(ctx context.Context, repo, endpoint, marker string) (bool, error) {
	data, err := g.call(ctx, repo, "api", "--paginate", endpoint+"/comments")
	if err != nil {
		return false, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for page := 0; ; page++ {
		var comments []struct{ Body string }
		if err := dec.Decode(&comments); err == io.EOF && page > 0 {
			return false, nil
		} else if err != nil {
			return false, err
		}
		for _, comment := range comments {
			if strings.Contains(comment.Body, marker) {
				return true, nil
			}
		}
	}
}
