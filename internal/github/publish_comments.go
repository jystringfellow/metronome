package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

// ClaimAuthorError means a posted command could not be attributed to the expected
// identity. Automatic publishers must stop: retrying may post the command again.
type ClaimAuthorError struct{ Message string }

func (e *ClaimAuthorError) Error() string { return e.Message }

// commentIssueResolver holds one complete legacy-ref snapshot per publisher invocation.
type commentIssueResolver struct {
	loaded bool
	issues []*projectIssue
}

// Resolve legacy body refs against labelled issues, including closed issues needed for release.
func (g GH) resolveCommentIssue(ctx context.Context, options PublishOptions, ref string) (*projectIssue, error) {
	return g.resolveCommentIssueCached(ctx, options, ref, &commentIssueResolver{})
}

func (g GH) resolveCommentIssueCached(ctx context.Context, options PublishOptions, ref string, cache *commentIssueResolver) (*projectIssue, error) {
	if match := issueReference.FindStringSubmatch(ref); match != nil {
		issue, err := g.resolveIssue(ctx, &projectBoard{}, ref, options.Repo)
		if err != nil {
			return nil, err
		}
		if issue == nil {
			return nil, fmt.Errorf("%s: not a source issue in the configured repository", ref)
		}
		return issue, nil
	}
	if !cache.loaded {
		var issues []*projectIssue
		if options.Repo != "" {
			label := options.Label
			if label == "" {
				label = "metronome"
			}
			data, err := g.call(ctx, options.Repo, "api", "--paginate", "repos/"+options.Repo+"/issues?state=all&per_page=100&labels="+url.QueryEscape(label))
			if err != nil {
				return nil, err
			}
			entries, err := ParseIssues(data)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				if !includesFold(entry.Labels, label) {
					continue
				}
				if entry.Number <= 0 {
					return nil, fmt.Errorf("invalid source issue number")
				}
				issues = append(issues, &projectIssue{Repo: options.Repo, Number: entry.Number, Body: entry.Body, State: entry.State})
			}
		} else if options.Project.Owner != "" {
			var err error
			issues, err = g.commentProjectIssues(ctx, options.Project)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, fmt.Errorf("%s: legacy ref requires a project or a repository-scoped stored pair", ref)
		}
		cache.issues, cache.loaded = issues, true
	}
	var matches, open []*projectIssue
	for _, issue := range cache.issues {
		if bodyRef(issue.Body) != ref {
			continue
		}
		if issue.Number <= 0 {
			return nil, fmt.Errorf("%s: invalid source issue number", ref)
		}
		matches = append(matches, issue)
		if strings.EqualFold(issue.State, "open") {
			open = append(open, issue)
		}
	}
	if len(open) > 0 {
		matches = open
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return nil, nil
}

const commentProjectQuery = `query($owner: String!, $number: Int!, $endCursor: String) {
 repositoryOwner(login: $owner) { ... on ProjectV2Owner { projectV2(number: $number) {
 items(first: 100, after: $endCursor) { pageInfo { hasNextPage endCursor }
 nodes { content { __typename ... on Issue { number state body repository { nameWithOwner } } } } }
 } } }
}`

func (g GH) commentProjectIssues(ctx context.Context, project Project) ([]*projectIssue, error) {
	data, err := g.call(ctx, project.Owner, "api", "graphql", "--paginate", "-f", "query="+commentProjectQuery, "-f", "owner="+project.Owner, "-F", fmt.Sprintf("number=%d", project.Number))
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var issues []*projectIssue
	for more := true; more; {
		var response struct {
			Errors []struct{ Message string }
			Data   struct {
				RepositoryOwner *struct {
					ProjectV2 *struct {
						Items *struct {
							PageInfo struct {
								HasNextPage *bool
								EndCursor   string
							}
							Nodes []struct {
								Content *struct {
									Typename   string `json:"__typename"`
									Number     int
									Body       string
									State      string
									Repository struct{ NameWithOwner string }
								}
							}
						}
					}
				}
			}
		}
		if err := decoder.Decode(&response); err != nil {
			return nil, err
		}
		if len(response.Errors) > 0 {
			return nil, fmt.Errorf("project: %s", response.Errors[0].Message)
		}
		owner := response.Data.RepositoryOwner
		if owner == nil || owner.ProjectV2 == nil || owner.ProjectV2.Items == nil {
			return nil, fmt.Errorf("missing project items")
		}
		page := owner.ProjectV2.Items
		if page.PageInfo.HasNextPage == nil || page.Nodes == nil {
			return nil, fmt.Errorf("missing project page information")
		}
		more = *page.PageInfo.HasNextPage
		if more && page.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("missing project cursor")
		}
		for _, node := range page.Nodes {
			c := node.Content
			if c != nil && c.Typename == "Issue" {
				if c.Number <= 0 || !ValidRepo(c.Repository.NameWithOwner) {
					return nil, fmt.Errorf("invalid project issue")
				}
				issues = append(issues, &projectIssue{Repo: c.Repository.NameWithOwner, Number: c.Number, Body: c.Body, State: c.State})
			}
		}
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("unexpected project data")
	}
	return issues, nil
}

func (g GH) publishClaimComment(ctx context.Context, options PublishOptions, issue *projectIssue, record flow.Transition, out io.Writer) error {
	var command string
	switch record.Transition {
	case "claimed", "adopted":
		command = "claim"
	case "done", "dropped", flow.TransitionClaimReleased:
		command = "unclaim"
	default:
		return nil
	}
	login := options.ClaimLogin
	if login == "" {
		login = options.Assignee
	}
	if login == "" {
		owner, _, _ := strings.Cut(issue.Repo, "/")
		var err error
		login = options.claimLogins[strings.ToLower(owner)]
		if login == "" {
			login, err = g.Login(ctx, owner)
		}
		if err == nil {
			options.claimLogins[strings.ToLower(owner)] = login
		}
		if err != nil {
			return fmt.Errorf("could not read claim login (give --claim-login matching the comment author; required with a GitHub App): %w", err)
		}
	}
	key := strings.ToLower(issue.ref())
	claims, ok := options.commentClaims[key]
	if !ok {
		var err error
		claims, err = g.CommentClaims(ctx, issue.Repo, issue.Number)
		if err != nil {
			return err
		}
		options.commentClaims[key] = claims
	}
	held := false
	for _, claim := range claims {
		if claim.Instance == options.Instance && strings.EqualFold(claim.Author, login) {
			held = true
		}
	}
	if held == (command == "claim") {
		return nil
	}
	body := "/metronome " + command + " " + options.Instance
	data, err := g.call(ctx, issue.Repo, "api", issue.endpoint()+"/comments", "-f", "body="+body)
	if err != nil {
		return err
	}
	var posted struct{ User struct{ Login string } }
	if err := json.Unmarshal(data, &posted); err != nil || strings.TrimSpace(posted.User.Login) == "" {
		return &ClaimAuthorError{Message: fmt.Sprintf("claim comment author could not be verified (expected %q); publishing credentials must match --claim-login/--assignee; correct credentials and any wrongly authored held claim before restarting the publisher", login)}
	}
	if !strings.EqualFold(posted.User.Login, login) {
		return &ClaimAuthorError{Message: fmt.Sprintf("claim comment author %q differs from expected %q; publishing credentials must match --claim-login/--assignee; correct credentials and any wrongly authored held claim before restarting the publisher", posted.User.Login, login)}
	}
	updated := make([]CommentClaim, 0, len(claims)+1)
	for _, claim := range claims {
		if claim.Instance != options.Instance || !strings.EqualFold(claim.Author, login) {
			updated = append(updated, claim)
		}
	}
	if command == "claim" {
		updated = append(updated, CommentClaim{Instance: options.Instance, Author: login})
	}
	options.commentClaims[key] = updated
	fmt.Fprintf(out, "%s %s\n", command, issue.ref())
	return nil
}
