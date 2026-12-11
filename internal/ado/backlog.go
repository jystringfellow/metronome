package ado

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/identity"
)

type Result struct {
	Ignored      []string
	Items        []flow.BacklogItem
	Notes        []string
	Predecessors map[string][]string
}

const DefaultReadyStates = "New,Approved,To Do,Proposed"

var repoName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func looksLikePRLink(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return true
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if strings.EqualFold(segment, "pull") || strings.EqualFold(segment, "pulls") {
			return true
		}
	}
	return false
}

func finished(state string) bool {
	return slices.ContainsFunc([]string{"Done", "Closed", "Removed"}, func(value string) bool { return strings.EqualFold(value, state) })
}

func ref(id int) string { return fmt.Sprintf("AB#%d", id) }

const maxItemCriteria = 50

func criteriaTexts(criteria []block) []string {
	checks := []string{}
	kind := paragraph
	if slices.ContainsFunc(criteria, func(entry block) bool { return entry.kind == item }) {
		kind = item
	}
	for _, entry := range criteria {
		if entry.kind == kind {
			checks = append(checks, entry.text)
		}
	}
	return checks
}

func repoBlocks(blocks []block, repo *string) ([]block, error) {
	var result []block
	for _, entry := range blocks {
		key, value, ok := strings.Cut(entry.text, ":")
		if !ok || !strings.EqualFold(key, "Repo") {
			result = append(result, entry)
			continue
		}
		value = strings.TrimSpace(value)
		if !repoName.MatchString(value) || strings.HasSuffix(value, "/.") || strings.HasSuffix(value, "/..") {
			return nil, fmt.Errorf("invalid Repo: %q; want OWNER/NAME", value)
		}
		if *repo != "" && *repo != value {
			return nil, fmt.Errorf("conflicting Repo: lines")
		}
		*repo = value
	}
	return result, nil
}

func prBlocks(blocks []block, refs *[]string) ([]block, error) {
	var out []block
	for _, entry := range blocks {
		key, value, ok := strings.Cut(entry.text, ":")
		if !ok || !strings.EqualFold(key, "PR") {
			out = append(out, entry)
			continue
		}
		repo, number, err := github.ParsePRRef(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		*refs = append(*refs, github.FormatPRRef(repo, number))
	}
	return out, nil
}

func descriptionDetails(blocks []block) string {
	var parts []string
	for _, entry := range blocks {
		switch entry.kind {
		case heading, paragraph:
			parts = append(parts, entry.text)
		case item:
			parts = append(parts, "- "+entry.text)
		}
	}
	return github.CapDetails(strings.Join(parts, "\n\n"))
}

const maxLabels = 20

const claimPrefix = "metronome:claimed:"

func sliceMarked(tags []string) bool {
	for _, tag := range tags {
		for _, prefix := range []string{"metronome:slice:", "metronome:slice-retired:"} {
			if suffix, ok := strings.CutPrefix(strings.ToLower(tag), prefix); ok && suffix != "" {
				return true
			}
		}
	}
	return false
}

func takeoverText(value string) string {
	clean := strings.Map(func(char rune) rune {
		if unicode.IsControl(char) {
			return -1
		}
		return char
	}, value)
	clean = strings.TrimSpace(clean)
	count := 0
	for index := range clean {
		if count == 200 {
			return strings.TrimSpace(clean[:index])
		}
		count++
	}
	return clean
}

func Backlog(items []WorkItem, owner string, ready []string, instance, assignee string, takeAssigned ...string) (Result, error) {
	items = slices.Clone(items)
	slices.SortFunc(items, func(left, right WorkItem) int {
		if left.Rank != nil && right.Rank == nil {
			return -1
		}
		if left.Rank == nil && right.Rank != nil {
			return 1
		}
		if left.Rank != nil && right.Rank != nil {
			if order := cmp.Compare(*left.Rank, *right.Rank); order != 0 {
				return order
			}
		}
		return cmp.Compare(left.ID, right.ID)
	})
	result := Result{Items: make([]flow.BacklogItem, 0, len(items)), Predecessors: map[string][]string{}}
	unmarked := items[:0]
	for _, work := range items {
		if sliceMarked(work.Tags) {
			result.Ignored = append(result.Ignored, ref(work.ID))
			result.Notes = append(result.Notes, fmt.Sprintf("%s carries a slice marker; ignored", ref(work.ID)))
		} else {
			unmarked = append(unmarked, work)
		}
	}
	items = unmarked
	states := map[int]string{}
	for _, work := range items {
		states[work.ID] = work.State
	}
	var problems []error
	matched := false
	for _, work := range items {
		id := ref(work.ID)
		taken := work.AssignedTo != "" && includesFold(takeAssigned, work.AssignedTo)
		if finished(work.State) {
			result.Notes = append(result.Notes, fmt.Sprintf("%s is %s; finished, not offered", id, work.State))
			continue
		}
		matched = matched || taken
		backlog := flow.BacklogItem{Ref: id, Title: work.Title, Owner: work.AssignedTo, ClaimedBy: work.AssignedTo}
		if taken {
			person, state := takeoverText(work.AssignedTo), takeoverText(work.State)
			if person == "" || state == "" {
				taken = false
				result.Notes = append(result.Notes, fmt.Sprintf("%s has an empty takeover assignee or State after cleaning; not taken", id))
			} else {
				backlog.Takeover = &flow.Takeover{Assignee: person, State: state}
				backlog.ClaimedBy = ""
			}
		}
		if strings.TrimSpace(work.Title) == "" {
			problems = append(problems, fmt.Errorf("%s needs a title", id))
		}
		isReady := includesFold(ready, work.State)
		if !taken && backlog.ClaimedBy == "" && !isReady {
			backlog.ClaimedBy = "state " + work.State
		}
		var foreign []string
		own := false
		for _, tag := range work.Tags {
			if claimant, ok := strings.CutPrefix(strings.ToLower(tag), claimPrefix); ok && claimant != "" {
				if instance != "" && claimant == instance {
					own = true
				} else {
					foreign = append(foreign, claimant)
				}
			}
		}
		if !taken && own && backlog.Owner != "" {
			if assignee == "" {
				problems = append(problems, fmt.Errorf("%s has this instance's claim and an Assigned To; pass --assignee with the publisher's assignee", id))
			} else if strings.EqualFold(backlog.Owner, assignee) {
				backlog.Owner = ""
			}
		}
		backlog.Owner = identity.NormaliseEmailOwner(backlog.Owner)
		if backlog.Owner == "" {
			backlog.Owner, backlog.OwnerDefaulted = owner, true
		}
		if backlog.Owner == "" {
			problems = append(problems, fmt.Errorf("%s has no Assigned To; pass --owner", id))
		}
		if len(foreign) > 0 {
			slices.Sort(foreign)
			backlog.ClaimedBy = strings.Join(slices.Compact(foreign), ",")
		} else if own {
			backlog.ClaimedBy = ""
		}
		tier, err := github.TierLabel(work.Tags)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		backlog.PredictedTier = tier
		for _, tag := range work.Tags {
			if strings.HasPrefix(strings.ToLower(tag), claimPrefix) {
				continue
			}
			key, _, ok := strings.Cut(tag, ":")
			if ok && strings.EqualFold(key, "tier") {
				continue
			}
			label, err := flow.NormaliseLabel(tag)
			if err != nil || slices.Contains(backlog.Labels, label) || len(backlog.Labels) == maxLabels {
				continue
			}
			backlog.Labels = append(backlog.Labels, label)
		}
		var repo string
		description, err := repoBlocks(htmlBlocks(work.Description), &repo)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		criteria, err := repoBlocks(htmlBlocks(work.AcceptanceCriteria), &repo)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		description, err = prBlocks(description, &backlog.PRs)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		criteria, err = prBlocks(criteria, &backlog.PRs)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		backlog.PRs, err = flow.NormalisePRs(backlog.PRs)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		} else if taken {
			merged := slices.Clone(backlog.PRs)
			unresolved := artifactCount(work)
			complete := true
			for _, link := range work.Hyperlinks {
				if strings.HasPrefix(link.Comment, "Metronome slice ") {
					continue
				}
				if pr, ok := github.PRURLRef(link.URL); ok {
					merged = append(merged, pr)
				} else if looksLikePRLink(link.URL) {
					complete = false
					result.Notes = append(result.Notes, fmt.Sprintf("%s has a Hyperlink that looks like a pull request but Metronome cannot read it; add a PR: OWNER/NAME#N line or a canonical GitHub pull request URL", id))
				}
			}
			baseline, baselineErr := flow.NormalisePRs(merged)
			if baselineErr == nil && work.ArtifactPRs != nil {
				resolution := admitArtifactPRs(baseline, *work.ArtifactPRs)
				work.ArtifactPRs = &resolution
				merged = append(baseline, resolution.Refs...)
				unresolved = resolution.Unresolved
			}
			complete = complete && unresolved == 0
			if refs, err := flow.NormalisePRs(merged); err == nil {
				backlog.PRs = refs
				backlog.PRsComplete = complete && len(refs) > 0
			} else {
				if backlog.ClaimedBy == "" {
					backlog.ClaimedBy = "too many linked pull requests"
				}
				note := fmt.Sprintf("%s has more than 10 linked pull requests; only PR: lines are kept and the item is held; remove PR: lines or pull request Hyperlinks until at most 10 remain", id)
				result.Notes = append(result.Notes, note)
			}
		}
		if repo == "" && len(backlog.PRs) > 0 {
			repo, _, _ = github.ParsePRRef(backlog.PRs[0])
		}
		unresolved := work.LinkedPRs
		if taken {
			unresolved = artifactCount(work)
			if work.ArtifactPRs != nil {
				unresolved = work.ArtifactPRs.Unresolved
			}
		}
		noteCount := unresolved
		if taken {
			noteCount = min(noteCount, 11)
		}
		for count := 0; count < noteCount; count++ {
			note := fmt.Sprintf("%s has a linked pull request that Metronome cannot resolve to a repository; add a PR: OWNER/NAME#N line", id)
			if taken {
				note += " or a Hyperlink to the GitHub pull request URL; optional links may be unavailable, untrusted, over budget, or add ambiguity"
			}
			result.Notes = append(result.Notes, note)
		}
		if unresolved > 0 && len(backlog.PRs) == 0 && backlog.ClaimedBy == "" {
			backlog.ClaimedBy = "linked pull request"
		}
		if taken && !isReady && len(backlog.PRs) == 0 && backlog.ClaimedBy == "" {
			backlog.Started = backlog.Takeover.State
		}
		for _, entry := range description {
			if entry.kind == paragraph {
				backlog.Intent = github.CapIntent(entry.text)
				break
			}
		}
		backlog.Details = descriptionDetails(description)
		checks := criteriaTexts(criteria)
		// Over the item cap, omit item criteria rather than fail the whole read; the slice keeps them all, as it always has.
		if len(checks) > maxItemCriteria {
			result.Notes = append(result.Notes, fmt.Sprintf("%s has %d acceptance criteria; an item allows at most %d, so the item carries none", id, len(checks), maxItemCriteria))
			backlog.CriteriaWithheld = true
		} else if len(checks) > 0 {
			backlog.Criteria = slices.Clone(checks)
		}
		if repo != "" {
			backlog.Slices = []flow.SliceSpec{{Title: work.Title, Repo: repo, Criteria: checks, Approvers: []string{}}}
		}
		seenAfter := map[string]bool{}
		for _, predecessor := range work.Predecessors {
			pred := ref(predecessor)
			result.Predecessors[id] = append(result.Predecessors[id], pred)
			if _, ok := states[predecessor]; !ok {
				result.Notes = append(result.Notes, fmt.Sprintf("%s waits on %s, which is outside the query result", id, pred))
			} else if !seenAfter[pred] {
				seenAfter[pred] = true
				if len(backlog.PRs) > 0 {
					result.Notes = append(result.Notes, fmt.Sprintf("%s names PRs; after %s is not carried", id, pred))
				} else {
					backlog.After = append(backlog.After, pred)
				}
			}
		}
		result.Items = append(result.Items, backlog)
	}
	if len(takeAssigned) > 0 && !matched {
		result.Notes = append(result.Notes, "take_assigned matches no Assigned To in the query result")
	}
	if err := errors.Join(problems...); err != nil {
		return Result{}, err
	}
	return result, nil
}
