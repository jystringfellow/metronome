package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

type mergeRunner interface {
	MergePreview(context.Context, github.MergeTarget) (github.MergePreview, error)
	MergePR(context.Context, github.MergeTarget, github.MergePreview) (github.MergeOutcome, error)
}

type mergeInput struct {
	AskID   string `json:"ask_id"`
	HeadSHA string `json:"head_sha,omitempty"`
}

type mergePin struct {
	Flag    flow.Flag
	Target  github.MergeTarget
	Preview github.MergePreview
}

func (s *mcpSession) configureMerge() {
	s.mergeHost = s.app.credentials.getenv("GH_HOST")
	if s.mergeHost == "" {
		s.mergeHost = "github.com"
	}
	s.mergeGitHub = github.GH{Environ: func(_ context.Context, _ string, base []string) ([]string, error) {
		env := githubapp.WithoutCredentials(withoutMetronomeCredentials(slices.Clone(base)))
		env = slices.DeleteFunc(env, func(entry string) bool {
			return strings.HasPrefix(entry, "METRONOME_") || strings.HasPrefix(entry, "GH_HOST=")
		})
		return append(env, "GH_HOST="+s.mergeHost), nil
	}}
}

func (s *mcpSession) mergeTarget(ctx context.Context, client api.Client, actor string, input mergeInput) (flow.Flag, github.MergeTarget, error) {
	board, flag, err := boardAndFlag(ctx, client, actor, input.AskID)
	if err != nil {
		return flag, github.MergeTarget{}, err
	}
	if flag.Ask != flow.AskMerge || flag.Subject.Kind != flow.SubjectSlice {
		return flag, github.MergeTarget{}, fmt.Errorf("ask %s is not a PR merge ask", flag.ID)
	}
	slice := inboxSlice(board, flag.Subject.ID)
	if slice == nil || slice.PR == nil || slice.MergeAsk == nil || slice.MergeAsk.ID != flag.ID {
		return flag, github.MergeTarget{}, fmt.Errorf("ask %s is not the current merge ask for a recorded PR", flag.ID)
	}
	if slice.MergeHold != nil {
		return flag, github.MergeTarget{}, fmt.Errorf("%s", slice.MergeHold.Status())
	}
	pr := slice.PR
	if slice.Status != flow.SliceApproved || pr.HeadSHA == "" || pr.HeadSHA != pr.ApprovedSHA {
		return flag, github.MergeTarget{}, &flow.Error{Code: flow.CodeConflict, Message: "the current recorded PR head is not approved"}
	}
	if input.HeadSHA != "" && input.HeadSHA != pr.HeadSHA {
		return flag, github.MergeTarget{}, &flow.Error{Code: flow.CodeConflict, Message: "requested head does not match the recorded PR head"}
	}
	for _, ws := range board.Workstreams {
		if ws.Name == slice.Workstream {
			return flag, github.MergeTarget{Host: s.mergeHost, Repo: pr.Repo, Number: pr.Number, Head: pr.HeadSHA, Approvers: slice.Approvers, RequiredAI: ws.Review.RequiredAIReviewers}, nil
		}
	}
	return flag, github.MergeTarget{}, &flow.Error{Code: flow.CodeConflict, Message: "workstream review policy is unavailable"}
}

func (s *mcpSession) prepareMerge(ctx context.Context, client api.Client, actor string, input mergeInput) (confirmation[mergePin], error) {
	flag, target, err := s.mergeTarget(ctx, client, actor, input)
	if err != nil {
		return confirmation[mergePin]{}, err
	}
	preview, err := s.mergeGitHub.MergePreview(ctx, target)
	if err != nil {
		return confirmation[mergePin]{}, err
	}
	message := fmt.Sprintf("Merge %s#%d (ask %s)?\nTitle: %q\nBase: %q\nHead: %s\nMethod: %s",
		preview.Repo, preview.Number, flag.ID, preview.Title, preview.Base, preview.Head, preview.Method)
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil {
		return confirmation[mergePin]{}, err
	}
	if sl := inboxSlice(board, flag.Subject.ID); sl != nil {
		if sl.CriteriaRevision != flag.CurrentCriteriaRevision {
			return confirmation[mergePin]{}, &flow.Error{Code: flow.CodeConflict, Message: "criteria changed during merge preparation"}
		}
		message += fmt.Sprintf("\nCurrent criteria: %q", sl.Criteria)
	}
	message += fmt.Sprintf("\nCriteria revision: raised %d, current %d; out of date: %t", flag.CriteriaRevision, flag.CurrentCriteriaRevision, flag.CriteriaOutOfDate)
	return confirmation[mergePin]{pin: mergePin{Flag: flag, Target: target, Preview: preview}, message: message}, nil
}

func (s *mcpSession) commitMerge(ctx context.Context, client api.Client, actor string, pin mergePin, _, _ string) (any, error) {
	flag, target, err := s.mergeTarget(ctx, client, actor, mergeInput{AskID: pin.Flag.ID, HeadSHA: pin.Target.Head})
	if err != nil {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: err.Error()}
	}
	if flag != pin.Flag || target.Host != pin.Target.Host || target.Repo != pin.Target.Repo || target.Number != pin.Target.Number ||
		!slices.Equal(target.Approvers, pin.Target.Approvers) || !slices.Equal(target.RequiredAI, pin.Target.RequiredAI) {
		return nil, &flow.Error{Code: flow.CodeConflict, Message: "the confirmed merge ask or PR changed"}
	}
	result, err := s.mergeGitHub.MergePR(ctx, pin.Target, pin.Preview)
	if err != nil {
		return nil, err
	}
	if result.Unknown {
		return nil, errors.New("merge outcome unknown; check the PR before trying again")
	}
	if !result.Merged {
		return nil, fmt.Errorf("GitHub did not merge the PR: %s", result.Message)
	}
	return map[string]any{"changed": true, "status": "merged", "sha": result.SHA, "events": []mcpEvent{}}, nil
}
