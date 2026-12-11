package githubapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RepoOwner is the github_owner value selecting one token per repository owner.
const RepoOwner = "repo"

const OwnersVar = "METRONOME_GITHUB_OWNERS"

const ownerTokenPrefix = "GH_TOKEN_"

// maxOwnerProbes bounds repository installation lookups per owner per call, since
// targets come from tracker data.
const maxOwnerProbes = 3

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

// EnvironForOwners mints one token per owner named by targets. Owners without an
// installation for any of their first maxOwnerProbes targets are returned as missing
// rather than failing.
func (s *Source) EnvironForOwners(ctx context.Context, targets []string, kind Kind, base []string) ([]string, []string, error) {
	if !s.Discovering() {
		return nil, nil, fmt.Errorf("github_owner %s requires GitHub App installation discovery; unset %sINSTALLATION_ID", RepoOwner, prefix)
	}
	groups, owners := OwnerTargets(targets)
	env := WithoutOwnerTokens(WithoutCredentials(base))
	var granted, missing []string
	for _, owner := range owners {
		var token string
		var err error
		for _, target := range groups[owner][:min(len(groups[owner]), maxOwnerProbes)] {
			token, err = s.Token(ctx, target, kind)
			if !errors.Is(err, ErrNotInstalled) {
				break
			}
		}
		if errors.Is(err, ErrNotInstalled) {
			missing = append(missing, owner)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("owner %s: %w", owner, err)
		}
		env = append(env, OwnerTokenVar(owner)+"="+token)
		granted = append(granted, owner)
	}
	return append(env, OwnersVar+"="+strings.Join(granted, ",")), missing, nil
}
