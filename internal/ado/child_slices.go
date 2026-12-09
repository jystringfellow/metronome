package ado

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

// sliceMarkerOwner returns the instance named by a slice marker tag and whether the marker is active rather than retired.
func sliceMarkerOwner(tag string) (string, bool, bool) {
	lower := strings.ToLower(strings.TrimSpace(tag))
	for _, kind := range []struct {
		prefix string
		active bool
	}{{"metronome:slice:", true}, {"metronome:slice-retired:", false}} {
		if rest, ok := strings.CutPrefix(lower, kind.prefix); ok {
			owner, _, _ := strings.Cut(rest, ":")
			return owner, kind.active, owner != ""
		}
	}
	return "", false, false
}

const maxSliceNotes = 8192

type childImport struct {
	kids    []string
	specs   []flow.SliceSpec
	hold    string
	refused bool
}

// ImportChildSlices reads each offered item's open children of sliceType as its pre-planned slices.
// items are the query's work items and children the work items their Hierarchy-Forward links name.
func ImportChildSlices(result Result, items, children []WorkItem, sliceType, instance string) Result {
	instance = strings.ToLower(instance)
	byID := map[int]WorkItem{}
	for _, work := range children {
		byID[work.ID] = work
	}
	for _, work := range items {
		byID[work.ID] = work
	}
	imported := map[string]string{}
	for index := range result.Items {
		bi := &result.Items[index]
		parent, ok := byID[workItemID(bi.Ref)]
		if !ok {
			continue
		}
		got := readChildren(parent, byID, sliceType, instance, bi, &result.Notes)
		if len(got.kids) == 0 && got.hold == "" {
			continue
		}
		for _, kid := range got.kids {
			imported[kid] = bi.Ref
		}
		if got.hold == "" && len(bi.PRs) > 0 {
			got.hold = fmt.Sprintf("it names PRs %s and has open %s children; move the PR links to the children or close the children", strings.Join(bi.PRs, ", "), sliceType)
		}
		if got.hold != "" {
			result.Notes = append(result.Notes, fmt.Sprintf("%s is held: %s", bi.Ref, got.hold))
			bi.Slices = nil
			if bi.ClaimedBy == "" {
				bi.ClaimedBy = "child work items"
				if got.refused {
					bi.ClaimedBy = "child claimed by another instance"
				}
			}
			continue
		}
		if len(bi.Slices) > 0 {
			result.Notes = append(result.Notes, fmt.Sprintf("%s: its open %s children replace the slice its own Repo: line describes", bi.Ref, sliceType))
		}
		bi.Slices = got.specs
		result.Notes = append(result.Notes, fmt.Sprintf("%s: read %d open %s children as its pre-planned slices", bi.Ref, len(got.specs), sliceType))
	}
	if len(imported) == 0 {
		return result
	}
	kept := result.Items[:0]
	for _, bi := range result.Items {
		if parent := imported[bi.Ref]; parent != "" {
			result.Ignored = append(result.Ignored, bi.Ref)
			delete(result.Predecessors, bi.Ref)
			result.Notes = append(result.Notes, fmt.Sprintf("%s is an open child of %s and belongs to its slices; not offered as an item", bi.Ref, parent))
			continue
		}
		kept = append(kept, bi)
	}
	result.Items = kept
	return result
}

func readChildren(parent WorkItem, byID map[int]WorkItem, sliceType, instance string, bi *flow.BacklogItem, notes *[]string) childImport {
	var kids []WorkItem
	for _, id := range parent.Children {
		child, ok := byID[id]
		if !ok {
			return childImport{hold: fmt.Sprintf("child work item %s could not be read", ref(id))}
		}
		if !strings.EqualFold(child.Type, sliceType) || finished(child.State) || !strings.EqualFold(child.Project, parent.Project) {
			continue
		}
		kids = append(kids, child)
	}
	if len(kids) == 0 {
		return childImport{}
	}
	refs := make([]string, len(kids))
	for index, child := range kids {
		refs[index] = ref(child.ID)
	}
	slices.SortFunc(kids, func(left, right WorkItem) int {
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
	for _, child := range kids {
		for _, tag := range child.Tags {
			if owner, active, ok := sliceMarkerOwner(tag); ok && active && owner != instance {
				return childImport{kids: refs, refused: true, hold: fmt.Sprintf("child work item %s carries another instance's slice marker (%s); that instance owns it", ref(child.ID), owner)}
			}
		}
	}
	fallback := ""
	if len(bi.Slices) == 1 {
		fallback = bi.Slices[0].Repo
	}
	positions := map[int]int{}
	for index, child := range kids {
		positions[child.ID] = index + 1
	}
	specs := make([]flow.SliceSpec, 0, len(kids))
	for _, child := range kids {
		spec, err := childSpec(child, fallback, notes)
		if err != nil {
			return childImport{kids: refs, hold: fmt.Sprintf("child work item %s: %v", ref(child.ID), err)}
		}
		for _, predecessor := range child.Predecessors {
			if position := positions[predecessor]; position != 0 {
				if position != positions[child.ID] && !slices.Contains(spec.After, position) {
					spec.After = append(spec.After, position)
				}
			} else {
				*notes = append(*notes, fmt.Sprintf("%s waits on %s, which is not an open %s sibling; that dependency is not carried", ref(child.ID), ref(predecessor), sliceType))
			}
		}
		slices.Sort(spec.After)
		specs = append(specs, spec)
	}
	return childImport{kids: refs, specs: specs}
}

func childSpec(child WorkItem, fallback string, notes *[]string) (flow.SliceSpec, error) {
	id := ref(child.ID)
	spec := flow.SliceSpec{Title: strings.TrimSpace(child.Title), SourceRef: id, Approvers: []string{}, Criteria: []string{}}
	if spec.Title == "" {
		return flow.SliceSpec{}, fmt.Errorf("needs a title")
	}
	var repo string
	description, err := repoBlocks(htmlBlocks(child.Description), &repo)
	if err != nil {
		return flow.SliceSpec{}, err
	}
	criteria, err := repoBlocks(htmlBlocks(child.AcceptanceCriteria), &repo)
	if err != nil {
		return flow.SliceSpec{}, err
	}
	var prs []string
	if description, err = prBlocks(description, &prs); err != nil {
		return flow.SliceSpec{}, err
	}
	if criteria, err = prBlocks(criteria, &prs); err != nil {
		return flow.SliceSpec{}, err
	}
	for _, link := range child.Hyperlinks {
		if strings.HasPrefix(link.Comment, "Metronome slice ") {
			continue
		}
		if pr, ok := github.PRURLRef(link.URL); ok {
			prs = append(prs, pr)
		} else if looksLikePRLink(link.URL) {
			*notes = append(*notes, fmt.Sprintf("%s has a Hyperlink that looks like a pull request but Metronome cannot read it; add a PR: OWNER/NAME#N line or a canonical GitHub pull request URL", id))
		}
	}
	if spec.PRs, err = flow.NormalisePRs(prs); err != nil {
		return flow.SliceSpec{}, err
	}
	if len(spec.PRs) == 0 {
		spec.PRs = nil
	}
	if repo == "" && len(spec.PRs) > 0 {
		repo, _, _ = github.ParsePRRef(spec.PRs[0])
	}
	if repo == "" {
		repo = fallback
	}
	if repo == "" {
		return flow.SliceSpec{}, fmt.Errorf("needs a Repo: OWNER/NAME line")
	}
	spec.Repo = repo
	kind := paragraph
	if slices.ContainsFunc(criteria, func(entry block) bool { return entry.kind == item }) {
		kind = item
	}
	for _, entry := range criteria {
		if entry.kind == kind {
			spec.Criteria = append(spec.Criteria, entry.text)
		}
	}
	spec.Notes = descriptionDetails(description)
	for len(spec.Notes) > maxSliceNotes {
		_, size := utf8.DecodeLastRuneInString(spec.Notes)
		spec.Notes = spec.Notes[:len(spec.Notes)-size]
	}
	return spec, nil
}
