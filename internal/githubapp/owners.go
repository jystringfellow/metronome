package githubapp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// RepoOwner is the github_owner value selecting one token per repository owner.
const RepoOwner = "repo"

const OwnersVar = "METRONOME_GITHUB_OWNERS"

const ownerTokenPrefix = "GH_TOKEN_"

// maxRepoProbes bounds repository installation lookups per owner per call, since
// targets come from tracker data. Results are cached, so repositories left unchecked
// by the bound are checked in later calls.
const maxRepoProbes = 20

func IsRepoOwner(owner string) bool { return strings.EqualFold(owner, RepoOwner) }

func OwnerTokenVar(owner string) string {
	return ownerTokenPrefix + strings.ReplaceAll(strings.ToUpper(owner), "-", "_")
}

func WithoutOwnerTokens(base []string) []string {
	var env []string
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if name != OwnersVar && !strings.HasPrefix(strings.ToUpper(name), ownerTokenPrefix) {
			env = append(env, entry)
		}
	}
	return env
}

func OwnerTargets(targets []string) (map[string][]string, []string) {
	groups := map[string][]string{}
	var owners []string
	for _, target := range targets {
		owner, _, _ := strings.Cut(target, "/")
		if !ValidOwner(owner) {
			continue
		}
		owner = strings.ToLower(owner)
		if _, ok := groups[owner]; !ok {
			owners = append(owners, owner)
		}
		if !slices.ContainsFunc(groups[owner], func(seen string) bool { return strings.EqualFold(seen, target) }) {
			groups[owner] = append(groups[owner], target)
		}
	}
	slices.Sort(owners)
	return groups, owners
}

// EnvironForOwners mints one token per owner named by targets. An owner without an
// installation is returned in missing by name. For an owner with one, each of its
// repository targets (owner/name) is checked against the installation, and those it
// does not cover are returned in missing as the full target, so that covered
// repositories are not held because of uncovered ones. Targets without a repository
// part are not checked. Targets past the probe bound are also in missing for this
// call, and are named again in unchecked.
func (s *Source) EnvironForOwners(ctx context.Context, targets []string, kind Kind, base []string) (env, missing, unchecked []string, err error) {
	if !s.Discovering() {
		return nil, nil, nil, fmt.Errorf("github_owner %s requires GitHub App installation discovery; unset %sINSTALLATION_ID", RepoOwner, prefix)
	}
	groups, owners := OwnerTargets(targets)
	env = WithoutOwnerTokens(WithoutCredentials(base))
	var granted []string
	for _, owner := range owners {
		token, err := s.Token(ctx, owner, kind)
		if errors.Is(err, ErrNotInstalled) {
			missing = append(missing, owner)
			continue
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("owner %s: %w", owner, err)
		}
		probes := 0
		for _, target := range groups[owner] {
			covered, checked, err := s.covers(ctx, owner, target, &probes)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("owner %s: %w", owner, err)
			}
			if !covered {
				missing = append(missing, target)
			}
			if !checked {
				unchecked = append(unchecked, target)
			}
		}
		env = append(env, OwnerTokenVar(owner)+"="+token)
		granted = append(granted, owner)
	}
	return append(env, OwnersVar+"="+strings.Join(granted, ",")), missing, unchecked, nil
}

// covers reports whether the owner's installation covers target, and whether it was
// checked. A repository past the probe bound is reported uncovered and unchecked for
// this call and checked in a later one. A repository that is not found or redirects
// (renamed or transferred) is uncovered.
func (s *Source) covers(ctx context.Context, owner, target string, probes *int) (covered, checked bool, err error) {
	_, repo, ok := strings.Cut(target, "/")
	if !ok {
		return true, true, nil
	}
	s.mu.Lock()
	entry := s.owners[owner]
	if entry == nil {
		entry = &ownerLookup{lock: make(chan struct{}, 1), missing: make(map[string]time.Time)}
		s.owners[owner] = entry
	}
	s.mu.Unlock()
	select {
	case entry.lock <- struct{}{}:
		defer func() { <-entry.lock }()
	case <-ctx.Done():
		return false, true, ctx.Err()
	}
	now := s.Now()
	for key, cached := range entry.repos {
		if !now.Before(cached.expires) {
			delete(entry.repos, key)
		}
	}
	key := strings.ToLower(target)
	if cached, ok := entry.repos[key]; ok {
		return cached.covered, true, nil
	}
	if *probes >= maxRepoProbes {
		return false, false, nil
	}
	*probes++
	_, err = s.lookup(ctx, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/installation")
	if err != nil && !is404(err) && !isRedirect(err) {
		return false, true, err
	}
	if entry.repos == nil {
		entry.repos = map[string]repoCoverage{}
	}
	entry.repos[key] = repoCoverage{covered: err == nil, expires: now.Add(notInstalledTTL)}
	return err == nil, true, nil
}
