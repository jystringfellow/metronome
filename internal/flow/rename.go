package flow

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const EvRepoRenamed = "repo_renamed"

type repoRenamed struct {
	From string `json:"from"`
	To   string `json:"to"`
}
type repoRenameOpKey struct{}

var renameRepoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func validRenameRepo(repo string) bool {
	return renameRepoPattern.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

func (e *Engine) RenameRepo(ctx context.Context, actor, requestID, from, to string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ctx.Value(runGrantKey{}) != nil || !e.cfg.isOperator(actor) {
		return Result{}, fail(CodeForbidden, "repository rename requires an instance operator without a run token")
	}
	if !validRenameRepo(from) || !validRenameRepo(to) || strings.EqualFold(from, to) {
		return Result{}, fail(CodeInvalid, "invalid repository rename")
	}
	ctx = context.WithValue(ctx, repoRenameOpKey{}, true)
	res, err := e.executeScoped(ctx, actor, requestID, "", false, proposalOp{}, nil, func(d *decider) error {
		if _, ok := d.s.repoRenames[strings.ToLower(from)]; ok {
			return fail(CodeConflict, "repository was already renamed")
		}
		if d.s.repoFollowed(to) {
			return fail(CodeConflict, "destination repository is already followed")
		}
		if !d.s.repoFollowed(from) {
			return fail(CodeConflict, "source repository is not followed")
		}
		if d.s.repoRenameCollides(from, to) {
			return fail(CodeConflict, "repository rename would collide item references")
		}
		d.emit(EvRepoRenamed, repoRenamed{from, to})
		return nil
	})
	return checkConditionReplay(res, err, actor, requestID, []string{EvRepoRenamed}, func(p repoRenamed) bool { return p.From == from && p.To == to })
}

func (s *State) CanonicalRepo(repo string) string {
	key := strings.ToLower(repo)
	if to, ok := s.repoRenames[key]; ok {
		return to
	}
	if to, ok := s.repoTargets[key]; ok {
		return to
	}
	return repo
}

func (s *State) canonicalRef(ref string) string {
	repo, number, ok := strings.Cut(ref, "#")
	if !ok || !prPattern.MatchString(ref) {
		return ref
	}
	return s.CanonicalRepo(repo) + "#" + number
}
func (s *State) canonicalLowerRef(ref string) string { return strings.ToLower(s.canonicalRef(ref)) }
func (s *State) canonicalRefs(refs []string) []string {
	out := slices.Clone(refs)
	for i := range out {
		out[i] = s.canonicalRef(out[i])
	}
	return out
}
func (s *State) canonicalSpecs(specs []SliceSpec) []SliceSpec {
	out := slices.Clone(specs)
	for i := range out {
		out[i].Repo = s.CanonicalRepo(out[i].Repo)
		out[i].AfterItems = s.canonicalRefs(out[i].AfterItems)
	}
	return out
}
func (s *State) canonicalBacklog(items []BacklogItem) []BacklogItem {
	out := slices.Clone(items)
	for i := range out {
		out[i].Ref = s.canonicalRef(out[i].Ref)
		out[i].After = s.canonicalRefs(out[i].After)
		out[i].PRs = s.canonicalRefs(out[i].PRs)
		out[i].Slices = s.canonicalSpecs(out[i].Slices)
	}
	return out
}

func rewriteGitHubTarget(target string, repo func(string) string) string {
	if !strings.HasPrefix(target, "github ") {
		return target
	}
	token, rest, space := strings.Cut(strings.TrimPrefix(target, "github "), " ")
	if !validRenameRepo(token) {
		return target
	}
	rewritten := repo(token)
	if rewritten == token {
		return target
	}
	next := "github " + strings.ToLower(rewritten)
	if space {
		next += " " + rest
	}
	return next
}

func (s *State) applyRepoRenamed(ev Event) error {
	var p repoRenamed
	if err := json.Unmarshal(ev.Data, &p); err != nil {
		return err
	}
	repo := func(value string) string {
		if strings.EqualFold(value, p.From) {
			return p.To
		}
		return value
	}
	s.visitRepoFields(func(value *string, kind repoFieldKind) {
		switch kind {
		case repoIdentity:
			*value = repo(*value)
		case repoLower:
			if strings.EqualFold(*value, p.From) {
				*value = strings.ToLower(p.To)
			}
		case repoRef, repoLowerRef:
			r, n, ok := strings.Cut(*value, "#")
			if ok && prPattern.MatchString(*value) && strings.EqualFold(r, p.From) {
				*value = p.To + "#" + n
				if kind == repoLowerRef {
					*value = strings.ToLower(*value)
				}
			}
		case repoTarget:
			*value = rewriteGitHubTarget(*value, repo)
		}
	}, ev.Seq)
	for _, it := range s.Items {
		slices.Sort(it.PRs)
		it.PRs = slices.Compact(it.PRs)
		slices.SortFunc(it.PRObserved, func(a, b PRObservation) int { return strings.Compare(a.Ref, b.Ref) })
	}
	for _, ws := range s.Workstreams {
		slices.Sort(ws.Repos)
		ws.Repos = slices.Compact(ws.Repos)
	}
	for alias, to := range s.repoRenames {
		if strings.EqualFold(to, p.From) {
			s.repoRenames[alias] = p.To
		}
	}
	s.repoRenames[strings.ToLower(p.From)] = p.To
	delete(s.repoTargets, strings.ToLower(p.From))
	s.repoTargets[strings.ToLower(p.To)] = p.To
	return nil
}

type repoFieldKind int

const (
	repoIdentity repoFieldKind = iota
	repoLower
	repoRef
	repoLowerRef
	repoTarget
)

func (s *State) visitRepoFields(visit func(*string, repoFieldKind), seq int64) {
	refs := func(values []string, kind repoFieldKind) {
		for i := range values {
			visit(&values[i], kind)
		}
	}
	deps := func(values []ItemDependency) {
		for i := range values {
			visit(&values[i].Ref, repoRef)
		}
	}
	specs := func(values []SliceSpec) {
		for i := range values {
			visit(&values[i].Repo, repoIdentity)
			refs(values[i].AfterItems, repoRef)
			visit(&values[i].SourceRef, repoRef)
			refs(values[i].PRs, repoLowerRef)
		}
	}
	for key, id := range s.byRef {
		next := key
		visit(&next, repoRef)
		if next != key {
			delete(s.byRef, key)
			s.byRef[next] = id
		}
	}
	for _, it := range s.Items {
		visit(&it.Ref, repoRef)
		refs(it.PRs, repoLowerRef)
		for i := range it.PRObserved {
			visit(&it.PRObserved[i].Ref, repoLowerRef)
		}
		refs(it.After, repoRef)
		deps(it.Dependencies)
		specs(it.PlannedSlices)
		specs(it.Proposal)
		specs(it.importOffered)
		if it.Amend != nil {
			specs(it.Amend.Patch)
		}
		prior := it.SourceTarget
		visit(&it.SourceTarget, repoTarget)
		if prior != it.SourceTarget {
			it.SourceTargetID = SourceTargetID(it.SourceTarget)
		}
	}
	for _, sl := range s.Slices {
		visit(&sl.Repo, repoIdentity)
		visit(&sl.PushRepo, repoIdentity)
		if sl.PR != nil {
			visit(&sl.PR.Repo, repoIdentity)
		}
		if sl.DroppedPRMerged != nil {
			visit(&sl.DroppedPRMerged.Repo, repoIdentity)
		}
		if sl.Adopted != nil {
			visit(&sl.Adopted.Repo, repoIdentity)
		}
		refs(sl.AfterItems, repoRef)
		refs(sl.WaitsOnItems, repoRef)
		visit(&sl.SourceRef, repoRef)
		refs(sl.SourcePRs, repoLowerRef)
		deps(sl.ItemDependencies)
		if sl.CommandTracking != nil {
			visit(&sl.CommandTracking.Repo, repoIdentity)
		}
		for i := range sl.ReviewCommands {
			visit(&sl.ReviewCommands[i].Repo, repoIdentity)
		}
		if sl.ReviewOverflowPR != nil {
			visit(&sl.ReviewOverflowPR.Repo, repoIdentity)
		}
		for i := range sl.PendingReplies {
			visit(&sl.PendingReplies[i].Repo, repoIdentity)
		}
		for i := range sl.PendingCriteriaSync {
			visit(&sl.PendingCriteriaSync[i].Repo, repoIdentity)
		}
		if sl.TriageAsk != nil {
			visit(&sl.TriageAsk.Repo, repoIdentity)
		}
		if sl.ReviewHold != nil {
			visit(&sl.ReviewHold.Repo, repoIdentity)
		}
		if sl.MergeHold != nil {
			visit(&sl.MergeHold.Repo, repoIdentity)
		}
		if sl.LastAutoMergeAttempt != nil {
			visit(&sl.LastAutoMergeAttempt.Repo, repoIdentity)
		}
		if sl.AutoMergeHold != nil {
			visit(&sl.AutoMergeHold.Repo, repoIdentity)
		}
		if sl.AutoMergeVeto != nil {
			visit(&sl.AutoMergeVeto.Repo, repoIdentity)
		}
		if sl.mergeHoldHandoff != nil {
			visit(&sl.mergeHoldHandoff.Repo, repoIdentity)
		}
	}
	for _, f := range s.Flags {
		if f.DroppedPR != nil {
			visit(&f.DroppedPR.Repo, repoIdentity)
		}
	}
	for _, run := range s.Runs {
		if run.History.PR != nil {
			visit(&run.History.PR.Repo, repoIdentity)
		}
		if run.History.reviewScope != nil {
			visit(&run.History.reviewScope.Repo, repoIdentity)
		}
		for i := range run.PlanHistory.Baseline {
			b := &run.PlanHistory.Baseline[i]
			visit(&b.Repo, repoIdentity)
			refs(b.AfterItems, repoRef)
		}
	}
	for _, ws := range s.Workstreams {
		refs(ws.Repos, repoLower)
		for _, src := range ws.Sources {
			target, publish, param := src.Target, src.PublishTarget, src.Params["repo"]
			visit(&target, repoTarget)
			visit(&publish, repoTarget)
			if strings.HasPrefix(src.Target, "github ") {
				visit(&param, repoIdentity)
			}
			if target != src.Target || publish != src.PublishTarget || param != src.Params["repo"] {
				src.Params = maps.Clone(src.Params)
				if param != src.Params["repo"] {
					src.Params["repo"] = param
				}
				src.Target, src.PublishTarget, src.Revision = target, publish, seq
			}
		}
	}
	for key, pr := range s.prRegistry {
		priorRepo, priorRoute := pr.Repo, pr.routed
		next := key
		visit(&next, repoLowerRef)
		visit(&pr.Repo, repoLower)
		if pr.routed != nil {
			route := *pr.routed
			visit(&route.PR, repoLowerRef)
			if route.PR != pr.routed.PR {
				pr.routed = &route
			}
		}
		if next != key {
			delete(s.prRegistry, key)
		}
		if next != key || priorRepo != pr.Repo || priorRoute != pr.routed {
			s.prRegistry[next] = pr
		}
	}
	for key, pending := range s.rulePending {
		prior := pending.Ref
		visit(&pending.Ref, repoRef)
		if prior != pending.Ref {
			s.rulePending[key] = pending
		}
	}
	adopted := make(map[sourceProvenance]map[string]int64, len(s.adoptedFrom))
	adoptedChanged := false
	for key, values := range s.adoptedFrom {
		next := key
		visit(&next.target, repoTarget)
		adoptedChanged = adoptedChanged || next != key
		if _, ok := adopted[next]; !ok {
			adopted[next] = make(map[string]int64, len(values))
		}
		for ref, seq := range values {
			prior := ref
			visit(&ref, repoRef)
			adoptedChanged = adoptedChanged || prior != ref
			if previous, ok := adopted[next][ref]; !ok || seq > previous {
				adopted[next][ref] = seq
			}
		}
	}
	if adoptedChanged {
		s.adoptedFrom = adopted
	}
	for key, cursor := range s.Publishers {
		prefix, target, ok := strings.Cut(key, "@")
		if !ok {
			continue
		}
		visit(&target, repoTarget)
		next := prefix + "@" + target
		if next != key {
			delete(s.Publishers, key)
			s.Publishers[next] = cursor
		}
	}
}

func (s *State) repoFollowed(repo string) bool {
	found := false
	s.visitRepoFields(func(value *string, kind repoFieldKind) {
		token := *value
		switch kind {
		case repoRef, repoLowerRef:
			if !prPattern.MatchString(*value) {
				return
			}
			var ok bool
			token, _, ok = strings.Cut(token, "#")
			if !ok {
				return
			}
		case repoTarget:
			if !strings.HasPrefix(token, "github ") {
				return
			}
			token, _, _ = strings.Cut(strings.TrimPrefix(token, "github "), " ")
		}
		if strings.EqualFold(token, repo) {
			found = true
		}
	}, 0)
	if _, ok := s.repoTargets[strings.ToLower(repo)]; ok {
		found = true
	}
	if _, ok := s.repoRenames[strings.ToLower(repo)]; ok {
		found = true
	}
	return found
}

func (s *State) repoRenameCollides(from, to string) bool {
	refs := map[string]string{}
	add := func(ref, id string) bool {
		repo, number, ok := strings.Cut(ref, "#")
		if !ok || !prPattern.MatchString(ref) || !strings.EqualFold(repo, from) {
			return false
		}
		ref = to + "#" + number
		if prior, exists := refs[ref]; exists && prior != id {
			return true
		}
		refs[ref] = id
		return false
	}
	for ref, id := range s.byRef {
		if add(ref, id) {
			return true
		}
	}
	return false
}
