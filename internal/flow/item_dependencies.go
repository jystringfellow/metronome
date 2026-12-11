package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

type ItemDependency struct {
	Ref        string     `json:"ref"`
	ItemID     string     `json:"item_id"`
	Workstream string     `json:"workstream"`
	Status     ItemStatus `json:"status"`
	Waiting    bool       `json:"waiting"`
	Reason     string     `json:"reason,omitempty"`
}

func (s *State) itemByRef(ref string) *Item { return s.Items[s.byRef[s.canonicalRef(ref)]] }

func (s *State) resolveItems(it *Item, refs []string) []ItemDependency {
	var deps []ItemDependency
	seen := map[string]bool{}
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		dep := ItemDependency{Ref: ref}
		if target := s.itemByRef(ref); target == nil {
			dep.Reason = "not in Metronome"
		} else {
			dep.ItemID, dep.Workstream, dep.Status = target.ID, target.Workstream, target.Status
			switch {
			case target.Workstream != it.Workstream:
				dep.Reason = "in workstream " + target.Workstream
			case target.Status == ItemDone:
			case target.Status == ItemDropped:
				dep.Reason = "dropped"
			case target.Status == ItemShelved && target.ShelvedReason == "missing":
				dep.Reason = "left the source"
			case target.Status == ItemShelved:
				dep.Waiting, dep.Reason = true, "claimed by "+target.ClaimedBy+" in the source"
			default:
				dep.Waiting = true
			}
		}
		deps = append(deps, dep)
	}
	return deps
}

func (s *State) ItemDependenciesOf(id string) []ItemDependency {
	if it := s.Items[id]; it != nil {
		return s.resolveItems(it, it.After)
	}
	return nil
}

func (s *State) ItemDependencies(id string) []ItemDependency {
	if sl := s.Slices[id]; sl != nil {
		it := s.Items[sl.ItemID]
		return s.resolveItems(it, append(slices.Clone(it.After), sl.AfterItems...))
	}
	return nil
}

func (s *State) waitsOnItems(sl *Slice) []string {
	var refs []string
	for _, dep := range s.ItemDependencies(sl.ID) {
		if dep.Waiting {
			refs = append(refs, dep.Ref)
		}
	}
	return refs
}

func (s *State) holdAsks(sl *Slice) []Flag {
	if sl.Status != SliceQueued && sl.Status != SliceStalled {
		return nil
	}
	subject := Subject{Kind: SubjectSlice, ID: sl.ID}
	var asks []Flag
	for _, flag := range s.Flags {
		parentHold := flag.UnconfirmedRemote != nil && flag.Subject == (Subject{Kind: SubjectItem, ID: sl.ItemID})
		if flag.Closed || flag.withdrawn || (flag.Subject != subject && !parentHold) {
			continue
		}
		switch flag.Ask {
		case AskDecide, AskAnswer, AskApprove, AskVerify:
			asks = append(asks, *flag)
		}
	}
	sort.Slice(asks, func(left, right int) bool { return flagIDLess(asks[left].ID, asks[right].ID) })
	return asks
}

func HoldMessage(asks []Flag) string {
	if len(asks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(asks))
	for _, ask := range asks {
		part := ask.ID
		if ask.Owner != "" {
			part += " waiting on " + ask.Owner
		}
		parts = append(parts, part)
	}
	return "held: " + strings.Join(parts, ", ")
}

func (s *State) blockMessage(sl *Slice, detailed bool) string {
	if sl.AmendHold {
		return "held for a plan amend"
	}
	wait, hold := s.waitMessage(sl, detailed), HoldMessage(s.holdAsks(sl))
	if wait != "" && hold != "" {
		return wait + ", " + hold
	}
	return wait + hold
}

func SourceTargetID(target string) string {
	if target == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(target))
	return hex.EncodeToString(digest[:8])
}

func (s *State) ItemView(id string) Item {
	it := *s.Items[id]
	it.DroppedSlices = s.droppedSlices(&it, "")
	it.Criteria = slices.Clone(it.Criteria)
	it.CriteriaMetadata = it.CriteriaMetadata.Clone()
	it.RetiredCriteria = cloneRetiredCriteria(it.RetiredCriteria)
	if it.Amend != nil {
		amend := *it.Amend
		it.Amend = &amend
	}
	it.SourceTargetID = SourceTargetID(it.SourceTarget)
	if it.Assignment != nil {
		assignment := *it.Assignment
		it.Assignment = &assignment
	}
	it.Dependencies = s.ItemDependenciesOf(id)
	it.ReleaseWait = s.releaseWait(&it)
	it.EarlierWork = it.hasEarlierWork()
	it.ImportPending = it.pendingImport()
	return it
}
func (s *State) SliceView(id string) Slice {
	sl := *s.Slices[id]
	sl.WaitsFor = s.sliceWaitsFor(&sl)
	if sl.keptApproval.Standing {
		sl.KeptApprovalHead = sl.keptApproval.Head
	}
	if sl.TriageAsk != nil {
		ask := *sl.TriageAsk
		ask.CommentIDs = slices.Clone(ask.CommentIDs)
		sl.TriageAsk = &ask
	}
	if sl.LastAutoMergeAttempt != nil {
		a := *sl.LastAutoMergeAttempt
		a.Record.Policy = a.Record.Policy.clone()
		a.Record.Approvals = slices.Clone(a.Record.Approvals)
		sl.LastAutoMergeAttempt = &a
	}
	if sl.AutoMergeHold != nil {
		hold := *sl.AutoMergeHold
		hold.Approvals = slices.Clone(hold.Approvals)
		hold.Policy = hold.Policy.clone()
		sl.AutoMergeHold = &hold
	}
	if sl.AutoMergeVeto != nil {
		veto := *sl.AutoMergeVeto
		sl.AutoMergeVeto = &veto
	}
	if f := s.lastAsk(id, AskAutoMergeHold); f != nil && !f.Closed {
		copy := *f
		sl.AutoMergeHoldAsk = &copy
	}
	if sl.DroppedPRMerged != nil {
		observed := *sl.DroppedPRMerged
		sl.DroppedPRMerged = &observed
	}
	sl.Criteria = slices.Clone(sl.Criteria)
	sl.CriteriaMetadata = sl.CriteriaMetadata.Clone()
	sl.PendingCriteriaSync = clonePendingCriteria(sl.PendingCriteriaSync)
	sl.CriteriaSyncComments = slices.Clone(sl.CriteriaSyncComments)
	if sl.PR != nil {
		pr := *sl.PR
		pr.Approvals = slices.Clone(pr.Approvals)
		sl.PR = &pr
		sl.FeedbackRule = FeedbackRuleTimeFloor
		if pr.FeedbackAnyTime {
			sl.FeedbackRule = FeedbackRuleAnyTime
		}
	}
	if sl.ReviewHold != nil {
		hold := *sl.ReviewHold
		hold.Threads = slices.Clone(hold.Threads)
		sl.ReviewHold = &hold
	}
	if sl.BranchUpdate != nil {
		attempt := *sl.BranchUpdate
		sl.BranchUpdate = &attempt
	}
	sl.PermissionReworkBases = slices.Clone(sl.PermissionReworkBases)
	sl.ReviewCommands = slices.Clone(sl.ReviewCommands)
	sl.PendingReplies = slices.Clone(sl.PendingReplies)
	sl.RunWindows = slices.Clone(sl.RunWindows)
	sl.RunnerNotes = slices.Clone(sl.RunnerNotes)
	if sl.CommandTracking != nil {
		tracking := *sl.CommandTracking
		tracking.Seen = slices.Clone(tracking.Seen)
		sl.CommandTracking = &tracking
	}
	sl.ItemDependencies = s.ItemDependencies(id)
	if sl.MergeHold != nil {
		hold := *sl.MergeHold
		sl.MergeHold = &hold
	}
	sl.MergeHoldRecheck = sl.mergeHoldPending()
	sl.mergeHoldHandoff = nil
	if f := s.lastAsk(id, AskMerge); f != nil {
		sl.LastMergeAskID = f.ID
		if !f.Closed {
			copy := s.FlagView(f)
			sl.MergeAsk = &copy
		}
	}
	if f := s.lastAsk(id, AskReview); f != nil {
		sl.LastReviewAskID = f.ID
		for _, open := range s.openFlagsFor(f.Subject) {
			if open.Ask == AskReview {
				sl.ReviewAsks = append(sl.ReviewAsks, *open)
			}
		}
		sort.Slice(sl.ReviewAsks, func(left, right int) bool { return flagIDLess(sl.ReviewAsks[left].ID, sl.ReviewAsks[right].ID) })
		if len(sl.ReviewAsks) > 0 && sl.PR != nil {
			sl.ReviewAskHead = sl.PR.HeadSHA
		}
	}
	if flag := s.lastAsk(id, AskReply); flag != nil {
		sl.LastReplyAskID = flag.ID
		if !flag.Closed {
			sl.ReplyAsks = []Flag{*flag}
		}
	}
	if sl.Status == SliceQueued || sl.Status == SliceStalled {
		sl.WaitsOnItems = s.waitsOnItems(&sl)
		sl.HoldAsks = s.holdAsks(&sl)
	}
	return sl
}

func (s *State) waitMessage(sl *Slice, detailed bool) string {
	var parts, names []string
	for _, dep := range s.Dependencies(sl.ID) {
		if dep.Status == SliceMerged {
			if s.Slices[dep.SliceID].ReleasePending {
				parts = append(parts, "on the release of slice "+dep.SliceID)
			}
			continue
		}
		if dep.Status == SliceDropped {
			parts = append(parts, "on "+dep.SliceID+" (prerequisite was dropped; a person must decide)")
			continue
		}
		name := dep.SliceID
		if detailed {
			name += fmt.Sprintf(" (%s)", dep.Status)
		}
		names = append(names, name)
	}
	if len(names) > 0 {
		parts = append(parts, "on "+joinedNames(names)+" to merge")
	}
	names = nil
	for _, dep := range s.ItemDependencies(sl.ID) {
		if !dep.Waiting {
			continue
		}
		name := "item " + dep.Ref
		if detailed {
			status := string(dep.Status)
			if dep.Reason != "" {
				status += ": " + dep.Reason
			}
			name += fmt.Sprintf(" (%s, %s)", dep.ItemID, status)
		}
		names = append(names, name)
	}
	if len(names) > 0 {
		parts = append(parts, "on "+joinedNames(names)+" to be done")
	}
	if len(parts) == 0 {
		return ""
	}
	return "waits " + strings.Join(parts, " and ")
}

func validateItemRefs(ref string, refs []string) error {
	if len(refs) > 20 {
		return fail(CodeInvalid, "item %s lists more than 20 dependencies; want at most 20", ref)
	}
	seen := map[string]bool{}
	for _, target := range refs {
		switch {
		case target == "" || strings.TrimSpace(target) != target:
			return fail(CodeInvalid, "item %s lists invalid after ref %q; refs must be nonempty without surrounding whitespace", ref, target)
		case target == ref:
			return fail(CodeInvalid, "item %s lists itself in after", ref)
		case seen[target]:
			return fail(CodeInvalid, "item %s lists %s in after more than once", ref, target)
		}
		seen[target] = true
	}
	return nil
}

func allItemRefs(bi BacklogItem) []string {
	refs := slices.Clone(bi.After)
	for _, spec := range bi.Slices {
		refs = append(refs, spec.AfterItems...)
	}
	return refs
}

func (s *State) itemGraph(ws string) map[string][]string {
	graph := map[string][]string{}
	for _, it := range s.Items {
		if it.Workstream != ws || it.Status == ItemDone || it.Status == ItemDropped {
			continue
		}
		if it.Status == ItemShelved {
			graph[it.Ref] = allItemRefs(BacklogItem{Slices: it.PlannedSlices})
		} else {
			graph[it.Ref] = s.allStoredItemRefs(it)
		}
	}
	return graph
}

func (s *State) allStoredItemRefs(it *Item) []string {
	if len(it.Slices) > 0 {
		refs := slices.Clone(it.After)
		for _, id := range it.Slices {
			refs = append(refs, s.Slices[id].AfterItems...)
		}
		return refs
	}
	specs := it.PlannedSlices
	if len(it.Proposal) > 0 {
		specs = it.Proposal
	}
	return allItemRefs(BacklogItem{After: it.After, Slices: specs})
}

func validateItemGraph(graph map[string][]string) error {
	active, visited := map[string]bool{}, map[string]bool{}
	var path []string
	var visit func(string) error
	visit = func(ref string) error {
		if active[ref] {
			return fail(CodeInvalid, "items %s wait on each other in a cycle; after must not loop", joinedNames(path[slices.Index(path, ref):]))
		}
		if visited[ref] {
			return nil
		}
		active[ref] = true
		path = append(path, ref)
		for _, target := range graph[ref] {
			if err := visit(target); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		active[ref] = false
		visited[ref] = true
		return nil
	}
	var keys []string
	for ref := range graph {
		keys = append(keys, ref)
	}
	sort.Strings(keys)
	for _, ref := range keys {
		if err := visit(ref); err != nil {
			return err
		}
	}
	return nil
}

func (d *decider) prepareDependencies(ws, sourceName string, items []BacklogItem, update bool, ignored map[string]bool) ([]BacklogItem, error) {
	target := d.s.sourceTarget(ws, sourceName)
	graph := d.s.itemGraph(ws)
	source := map[string]bool{}
	claimed := map[string]bool{}
	for _, bi := range items {
		source[bi.Ref] = true
		claimed[bi.Ref] = bi.ClaimedBy != ""
	}
	if update {
		for _, it := range d.s.Items {
			if it.Workstream == ws && it.Source == sourceName && it.SourceTarget == target && it.Status == ItemReady && !ignored[it.Ref] && (!source[it.Ref] || claimed[it.Ref]) {
				graph[it.Ref] = allItemRefs(BacklogItem{Slices: it.PlannedSlices})
			}
		}
	}
	for index, bi := range items {
		known := d.s.itemByRef(bi.Ref)
		if known != nil && (!update || known.Workstream != ws || known.Source != sourceName || known.SourceTarget != target ||
			bi.ClaimedBy != "" || (known.Status != ItemReady && known.Status != ItemShelved)) {
			continue
		}
		noted := map[string]bool{}
		filter := func(refs []string) []string {
			var kept []string
			for _, ref := range refs {
				target := d.s.itemByRef(ref)
				switch {
				case target != nil && target.Workstream != ws:
					if !noted[ref] {
						d.note("%s lists after %s, which is in workstream %s; not waited on", bi.Ref, ref, target.Workstream)
					}
				case target == nil && !source[ref]:
					if !noted[ref] {
						d.note("%s lists after %s, which is not in the source or Metronome; not waited on", bi.Ref, ref)
					}
				case target == nil && known != nil && known.Status == ItemReady:
					if !noted[ref] {
						d.note("%s lists after %s, which is not in Metronome yet; not waited on", bi.Ref, ref)
					}
				default:
					kept = append(kept, ref)
				}
				noted[ref] = true
			}
			return kept
		}
		bi.After = filter(bi.After)
		if known == nil {
			bi.Slices = slices.Clone(bi.Slices)
			for i := range bi.Slices {
				bi.Slices[i].AfterItems = filter(bi.Slices[i].AfterItems)
			}
			graph[bi.Ref] = append(graph[bi.Ref], allItemRefs(bi)...)
		} else {
			for _, dep := range d.s.ItemDependenciesOf(known.ID) {
				if !dep.Waiting || source[dep.Ref] || slices.Contains(bi.After, dep.Ref) {
					continue
				}
				switch dep.Status {
				case ItemPlanning, ItemExecuting, ItemAwaitingRelease, ItemReleasing:
					if len(bi.PRs) > 0 {
						d.note("%s names PRs; after %s is not kept", bi.Ref, dep.Ref)
					} else {
						bi.After = append(bi.After, dep.Ref)
					}
				}
			}
			if err := validateItemRefs(bi.Ref, bi.After); err != nil {
				return nil, err
			}
			graph[bi.Ref] = allItemRefs(BacklogItem{After: bi.After, Slices: known.PlannedSlices})
			if len(bi.PRs) > 0 && len(graph[bi.Ref]) > 0 {
				return nil, fail(CodeInvalid, "backlog item %q names PRs and must have at most one slice without dependencies", bi.Ref)
			}
		}
		items[index] = bi
	}
	return items, validateItemGraph(graph)
}

func (s *State) heldDependenciesChanged(it *Item, after []string, positions map[string]int) bool {
	for _, ref := range it.After {
		if positions[ref] != 0 && !slices.Contains(after, ref) {
			return true
		}
	}
	for _, ref := range after {
		if target := s.itemByRef(ref); target != nil && target.Workstream == it.Workstream && !slices.Contains(it.After, ref) {
			return true
		}
	}
	return false
}

func (d *decider) refillItems(ws, source string, items []BacklogItem, ready, limit int, refill, restore bool) (int, int) {
	sourceTarget := d.s.sourceTarget(ws, source)
	added := map[string]bool{}
	claimed := map[string]string{}
	listed := map[string]bool{}
	for _, bi := range items {
		listed[bi.Ref] = true
		if bi.ClaimedBy != "" {
			claimed[bi.Ref] = bi.ClaimedBy
		}
	}
	eligible := func(bi BacklogItem) bool {
		it := d.s.itemByRef(bi.Ref)
		return !added[bi.Ref] && claimed[bi.Ref] == "" && (it == nil || (restore && it.Workstream == ws && it.Source == source && it.SourceTarget == sourceTarget && it.Status == ItemShelved))
	}
	missing := func(bi BacklogItem) string {
		if it := d.s.itemByRef(bi.Ref); it != nil {
			bi.Slices = it.PlannedSlices
		}
		for _, ref := range allItemRefs(bi) {
			if added[ref] {
				continue
			}
			target := d.s.itemByRef(ref)
			if target == nil || (restore && target.Workstream == ws && target.Source == source && target.SourceTarget == sourceTarget && target.Status == ItemShelved && target.ShelvedReason == "missing" && listed[ref] && claimed[ref] == "") {
				return ref
			}
		}
		return ""
	}
	for refill && ready < limit {
		progress := false
		for index, bi := range items {
			if ready >= limit {
				break
			}
			if !eligible(bi) || missing(bi) != "" {
				continue
			}
			if it := d.s.itemByRef(bi.Ref); it != nil {
				if bi.CriteriaWithheld {
					bi.Criteria = slices.Clone(it.Criteria)
				}
				d.emit(EvItemRestored, itemUpdated{Criteria: bi.Criteria, ItemID: it.ID, Rank: index + 1, Title: bi.Title, Intent: bi.Intent, Details: bi.Details, Labels: bi.Labels, PRs: bi.PRs, PRsComplete: bi.PRsComplete, After: bi.After, Started: bi.Started, Takeover: bi.Takeover})
				d.noteBacklogDifferences(it, bi)
			} else {
				d.addBacklogItem(ws, source, bi, index+1)
			}
			added[bi.Ref] = true
			ready++
			progress = true
		}
		if !progress {
			break
		}
	}
	waiting := 0
	for _, bi := range items {
		if !eligible(bi) {
			continue
		}
		if ref := missing(bi); ref != "" {
			note := fmt.Sprintf("%s waits for %s to enter Metronome first", bi.Ref, ref)
			if claimed[ref] != "" {
				note += ", claimed by " + claimed[ref] + " in the source"
			}
			d.note("%s", note)
		} else {
			waiting++
		}
	}
	return ready, waiting
}

func (d *decider) noteReleasedDependencies(ws string) error {
	projected := *d.s
	projected.Items = make(map[string]*Item, len(d.s.Items))
	projected.byRef = maps.Clone(d.s.byRef)
	for id, it := range d.s.Items {
		copy := *it
		projected.Items[id] = &copy
	}
	for _, event := range d.events {
		// Owner changes do not affect dependencies, and this projection shares flags with live state.
		if event.Type == EvItemOwnerChanged || event.Type == EvActionClosed {
			continue
		}
		if err := projected.apply(event); err != nil {
			return err
		}
	}
	var ids []string
	for id, it := range projected.Items {
		if it.Workstream == ws && it.Status != ItemDone && it.Status != ItemDropped && it.Status != ItemShelved {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		it := projected.Items[id]
		for _, dep := range projected.resolveItems(it, projected.allStoredItemRefs(it)) {
			if !dep.Waiting && dep.Reason != "" {
				d.note("%s (%s) does not wait on %s: %s", it.Ref, it.ID, dep.Ref, dep.Reason)
			}
		}
	}
	return nil
}

// ValidateIgnoredRefs checks the request-scoped exclusions in a source snapshot.
func ValidateIgnoredRefs(items []BacklogItem, refs []string) error {
	seen := map[string]bool{}
	for _, item := range items {
		seen[strings.TrimSpace(item.Ref)] = true
	}
	for _, ref := range refs {
		if !validAdoptionRef(ref) || seen[ref] {
			return fail(CodeInvalid, "ignored refs must be valid, distinct and absent from items")
		}
		seen[ref] = true
	}
	return nil
}
