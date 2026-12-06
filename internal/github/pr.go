package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type NewPR struct {
	HeadRepo                string
	Title, Head, Base, Body string
	Draft                   bool
}

type PROpener interface {
	DefaultBranch(context.Context, string) (string, error)
	CreatePR(context.Context, string, NewPR) (int, string, error)
}

var ErrPRRejected = errors.New("pull request creation rejected")

func (g GH) DefaultBranch(ctx context.Context, repo string) (string, error) {
	data, err := g.call(ctx, repo, "api", "repos/"+repo)
	if err != nil {
		return "", err
	}
	var info struct {
		Branch string `json:"default_branch"`
	}
	if err = json.Unmarshal(data, &info); err != nil {
		return "", err
	}
	if info.Branch == "" {
		return "", fmt.Errorf("repository has no default branch")
	}
	return info.Branch, nil
}

func (g GH) CreatePR(ctx context.Context, repo string, pr NewPR) (int, string, error) {
	args := []string{"api", "-X", "POST", "repos/" + repo + "/pulls", "-f", "title=" + pr.Title, "-f", "head=" + pr.Head, "-f", "base=" + pr.Base, "-f", "body=" + pr.Body, "-F", "draft=" + strconv.FormatBool(pr.Draft)}
	if pr.HeadRepo != "" {
		if !ValidRepo(pr.HeadRepo) {
			return 0, "", fmt.Errorf("invalid head repository %q", pr.HeadRepo)
		}
		args = append(args, "-f", "head_repo="+pr.HeadRepo)
	}
	data, err := g.call(ctx, repo, args...)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 422") {
			err = fmt.Errorf("%w: %v", ErrPRRejected, err)
		}
		return 0, "", err
	}
	var created struct {
		Number int
		URL    string `json:"html_url"`
	}
	if err = json.Unmarshal(data, &created); err != nil {
		return 0, "", err
	}
	if created.Number <= 0 || created.URL == "" {
		return 0, "", fmt.Errorf("GitHub returned incomplete PR information")
	}
	return created.Number, created.URL, nil
}

// PRBodyEditor is optional: polling can read and update a recorded PR's body.
type PRBodyEditor interface {
	PRBody(context.Context, string, int) (string, error)
	UpdatePRBody(context.Context, string, int, string) error
}

func (g GH) PRBody(ctx context.Context, repo string, number int) (string, error) {
	data, err := g.call(ctx, repo, "api", fmt.Sprintf("repos/%s/pulls/%d", repo, number))
	if err != nil {
		return "", err
	}
	var pr struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return "", err
	}
	return pr.Body, nil
}
func (g GH) UpdatePRBody(ctx context.Context, repo string, number int, body string) error {
	_, err := g.call(ctx, repo, "api", "-X", "PATCH", fmt.Sprintf("repos/%s/pulls/%d", repo, number), "-f", "body="+body)
	return err
}
