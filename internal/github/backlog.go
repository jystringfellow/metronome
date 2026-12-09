package github

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

var InstanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

const claimPrefix = "metronome:claimed:"

type IssueOptions struct {
	Instance   string
	ClaimLogin string
	Assignee   string
	Linked     map[int][]string
	Plan       bool
	// ReadyStatuses, when non-nil, leaves out unclaimed issues whose Statuses entry matches none of them,
	// unless their ref is in Held.
	ReadyStatuses []string
	Statuses      map[int]string
	Held          map[string]bool
}

func issueRef(repo string, issue Issue) string {
	body := issue.Body
	if filedFollowUpIntent(body) != "" || filedFlakeIntent(body) != "" {
		body = ""
	}
	if ref := bodyRef(body); ref != "" {
		return ref
	}
	return fmt.Sprintf("%s#%d", repo, issue.Number)
}

func (issue Issue) claimed() bool {
	return len(issue.CommentClaims) > 0 || slices.ContainsFunc(issue.Labels, func(label string) bool {
		return strings.HasPrefix(strings.ToLower(label), claimPrefix) && len(label) > len(claimPrefix)
	})
}

func readyStatus(ready []string, status string) bool {
	return slices.ContainsFunc(ready, func(value string) bool { return strings.EqualFold(value, strings.TrimSpace(status)) })
}

func IssueBacklog(repo, fallbackOwner string, issues []Issue, ranks map[int]float64, instance string, linked map[int][]string) ([]flow.BacklogItem, error) {
	items, _, err := IssueBacklogWithNotes(repo, fallbackOwner, issues, ranks, IssueOptions{Instance: instance, Linked: linked})
	return items, err
}

func (issue Issue) HasClaim(instance string) bool {
	return instance != "" && slices.ContainsFunc(issue.Labels, func(label string) bool {
		return strings.EqualFold(label, claimPrefix+instance)
	})
}

func IssueBacklogWithNotes(repo, fallbackOwner string, issues []Issue, ranks map[int]float64, options IssueOptions) ([]flow.BacklogItem, []string, error) {
	if options.ClaimLogin == "" {
		options.ClaimLogin = options.Assignee
	}
	issues = slices.Clone(issues)
	slices.SortStableFunc(issues, func(left, right Issue) int {
		leftRank, leftRanked := ranks[left.Number]
		rightRank, rightRanked := ranks[right.Number]
		if leftRanked != rightRanked {
			if leftRanked {
				return -1
			}
			return 1
		}
		if order := cmp.Compare(leftRank, rightRank); order != 0 {
			return order
		}
		if order := left.CreatedAt.Compare(right.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(left.Number, right.Number)
	})
	var notes []string
	refs := map[string]string{}
	issueRefs := map[string]string{}
	if options.ReadyStatuses != nil {
		kept := issues[:0]
		for _, issue := range issues {
			id := fmt.Sprintf("%s#%d", repo, issue.Number)
			ref := issueRef(repo, issue)
			status := options.Statuses[issue.Number]
			if readyStatus(options.ReadyStatuses, status) || issue.claimed() || options.Held[ref] {
				kept = append(kept, issue)
				continue
			}
			issueRefs[fmt.Sprintf("#%d", issue.Number)] = ref
			issueRefs[fmt.Sprintf("%s#%d", strings.ToLower(repo), issue.Number)] = ref
			refs[ref] = ref
			if status == "" {
				notes = append(notes, fmt.Sprintf("%s has no project Status; not a ready status, left out", id))
			} else {
				notes = append(notes, fmt.Sprintf("%s has project Status %q; not a ready status, left out", id, status))
			}
		}
		issues = kept
	}
	items := make([]flow.BacklogItem, 0, len(issues))
	after := make([][]string, len(issues))
	seen := map[string]string{}
	var problems []error
	for index, issue := range issues {
		id := fmt.Sprintf("%s#%d", repo, issue.Number)
		body := issue.Body
		intent := filedFollowUpIntent(body)
		if intent == "" {
			intent = filedFlakeIntent(body)
		}
		if intent != "" {
			// A filed bullet is prose, even if removing HTML comments would expose a directive.
			body = ""
		} else {
			intent = bodyIntent(body)
		}
		after[index] = bodyAfter(body)
		ref := bodyRef(body)
		if ref == "" {
			ref = id
		}
		if previous, exists := seen[ref]; exists {
			problems = append(problems, fmt.Errorf("%s is the ref of %s and %s", ref, previous, id))
		}
		seen[ref] = id
		own := issue.HasClaim(options.Instance)
		if own && len(issue.Assignees) > 0 && options.Assignee == "" {
			problems = append(problems, fmt.Errorf("%s has this instance's claim and an assignee; pass --assignee", id))
		}
		var owner string
		for _, login := range issue.Assignees {
			if login != "" && !(own && strings.EqualFold(login, options.Assignee)) {
				owner = login
				break
			}
		}
		defaulted := owner == ""
		if defaulted {
			owner = fallbackOwner
		}
		if owner == "" {
			problems = append(problems, fmt.Errorf("%s has no assignee; pass --owner", id))
		}
		if issue.Number <= 0 || strings.TrimSpace(issue.Title) == "" {
			problems = append(problems, fmt.Errorf("%s needs a positive issue number and title", id))
		}
		tier, err := TierLabel(issue.Labels)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		var claims []string
		for _, label := range issue.Labels {
			if strings.HasPrefix(strings.ToLower(label), claimPrefix) {
				claimant := label[len(claimPrefix):]
				if claimant != "" && !strings.EqualFold(claimant, options.Instance) {
					claims = append(claims, claimant)
				}
			}
		}
		for _, claim := range issue.CommentClaims {
			if claim.Instance != options.Instance {
				claims = append(claims, claim.Instance)
			} else if !strings.EqualFold(claim.Author, options.ClaimLogin) {
				claims = append(claims, claim.Instance+"@"+claim.Author)
			}
		}
		slices.Sort(claims)
		if len(issue.CommentClaims) > 0 {
			claims = slices.Compact(claims)
		}
		var claimedBy string
		if len(issue.CommentClaims) > 0 {
			claimedBy = commentClaimSummary(claims)
		} else {
			claimedBy = strings.Join(claims, ",")
		}
		prs, err := bodyPRs(body)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		prs = append(prs, options.Linked[issue.Number]...)
		prs, err = flow.NormalisePRs(prs)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", id, err))
		}
		item := flow.BacklogItem{Ref: ref, Title: issue.Title, Intent: intent, Details: bodyDetails(body), Owner: owner, OwnerDefaulted: defaulted, PredictedTier: tier, ClaimedBy: claimedBy, PRs: prs}
		criteria := bodyCriteria(body)
		if options.Plan {
			if len(criteria) > 50 {
				problems = append(problems, fmt.Errorf("%s has %d acceptance criteria; --plan allows at most 50", id, len(criteria)))
			}
			if len(criteria) > 0 {
				item.Criteria = criteria
			}
		} else {
			item.Slices = []flow.SliceSpec{{Title: issue.Title, Repo: repo, Criteria: criteria, Approvers: []string{}}}
		}
		items = append(items, item)
	}
	for index, issue := range issues {
		ref := items[index].Ref
		issueRefs[fmt.Sprintf("#%d", issue.Number)] = ref
		issueRefs[fmt.Sprintf("%s#%d", strings.ToLower(repo), issue.Number)] = ref
		refs[ref] = ref
	}
	for index, issue := range issues {
		id := fmt.Sprintf("%s#%d", repo, issue.Number)
		seenAfter := map[string]bool{}
		for _, token := range after[index] {
			ref, ok := issueRefs[strings.ToLower(token)]
			if !ok {
				ref, ok = refs[token]
			}
			if !ok {
				if hash := strings.LastIndex(token, "#"); hash >= 0 && (hash == 0 || strings.EqualFold(token[:hash], repo)) {
					if number, err := strconv.Atoi(token[hash+1:]); err == nil && number > 0 {
						ref, ok = fmt.Sprintf("%s#%d", repo, number), true
					}
				}
			}
			if ok {
				if ref == items[index].Ref {
					notes = append(notes, fmt.Sprintf("%s: After: %s names this issue; not carried", id, token))
					continue
				}
				if seenAfter[ref] {
					continue
				}
				seenAfter[ref] = true
				if len(items[index].PRs) > 0 {
					notes = append(notes, fmt.Sprintf("%s names PRs; after %s is not carried", items[index].Ref, ref))
				} else {
					items[index].After = append(items[index].After, ref)
				}
			} else {
				notes = append(notes, fmt.Sprintf("%s: After: %s is not an open labelled issue here; not carried", id, token))
			}
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, nil, err
	}
	return items, notes, nil
}

func TierLabel(labels []string) (*int, error) {
	var tier *int
	for _, label := range labels {
		key, value, ok := strings.Cut(label, ":")
		if !ok || !strings.EqualFold(key, "tier") {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || number < 0 || number > 3 {
			return nil, fmt.Errorf("invalid tier label %q; want 0 to 3", label)
		}
		if tier != nil && *tier != number {
			return nil, fmt.Errorf("conflicting tier labels")
		}
		tier = &number
	}
	return tier, nil
}

// commentClaimSummary bounds presentation only; callers evaluate every held claim first.
func commentClaimSummary(claims []string) string {
	const budget = 512
	count := min(len(claims), 5)
	names := make([]string, count)
	suffix := ""
	if len(claims) > count {
		suffix = fmt.Sprintf(",+%d more", len(claims)-count)
	}
	if count == 0 {
		return ""
	}
	perName := (budget - len(suffix) - (count - 1)) / count
	for i, name := range claims[:count] {
		if len(name) > perName {
			end := perName - len("…")
			for end > 0 && !utf8.RuneStart(name[end]) {
				end--
			}
			name = name[:end] + "…"
		}
		names[i] = name
	}
	return strings.Join(names, ",") + suffix
}
