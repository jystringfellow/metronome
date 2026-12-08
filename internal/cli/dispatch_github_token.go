package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/instance"
)

// Retain invocation secrets through output draining and artifact validation, even
// when the Source prunes expired tokens during a later status poll.
type dispatchSecrets struct {
	mu     sync.Mutex
	tokens []string
}

func (s *dispatchSecrets) remember(token string) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.tokens = append(s.tokens, token)
	}
}
func (s *dispatchSecrets) snapshot() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tokens)
}

type dispatchInvocationKey struct{}
type dispatchInvocation struct {
	brief brief
	token *instance.GitHubToken
}

func dispatchRepositories(b brief) []string {
	var repos []string
	switch {
	case b.Plan != nil:
		repos = append(repos, b.Plan.Workstream.Repos...)
		for _, s := range b.Plan.Item.Slices {
			repos = append(repos, s.Repo)
		}
		for _, pr := range b.Plan.Item.EarlierPRs {
			repo, _, _ := strings.Cut(pr.Ref, "#")
			repos = append(repos, repo)
		}
	case b.Release != nil:
		for _, pr := range b.Release.PRs {
			repos = append(repos, pr.Repo)
		}
	default:
		repos = append(repos, b.Slice.Repo)
		if b.Slice.PushRepo != "" {
			repos = append(repos, b.Slice.PushRepo)
		}
	}
	return repos
}

func cleanDispatchEnv(env []string, policy *instance.GitHubToken) []string {
	env = githubapp.WithoutDispatchTokens(env)
	if policy != nil {
		env = githubapp.WithoutCredentials(env)
		env = slices.DeleteFunc(env, func(e string) bool {
			name, _, _ := strings.Cut(e, "=")
			return strings.EqualFold(name, "METRONOME_GITHUB_API_URL")
		})
	}
	return env
}

func (a *app) dispatchTokenEnv(ctx context.Context, b brief, policy *instance.GitHubToken, base []string) []string {
	env := cleanDispatchEnv(base, policy)
	if policy == nil {
		return env
	}
	fail := func(err error) []string {
		return append(env, "METRONOME_GITHUB_TOKEN_ERROR="+oneLine(a.redact(err.Error())))
	}
	if err := githubapp.DispatchPermissions(policy.Permissions); err != nil {
		return fail(err)
	}
	groups, names, err := githubapp.DispatchGroups(dispatchRepositories(b))
	if err != nil {
		return fail(err)
	}
	if err = a.loadGitHubApp(); err != nil {
		return fail(err)
	}
	if a.auth == nil || a.auth.source == nil {
		return fail(fmt.Errorf("GitHub App is not configured"))
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owners := make([]string, 0, len(groups))
	for owner := range groups {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	var minted []string
	for _, owner := range owners {
		token, err := a.auth.source.ScopedToken(ctx, owner, groups[owner], policy.Permissions)
		if err != nil {
			return fail(err)
		}
		a.dispatchSecrets.remember(token)
		minted = append(minted, names[owner]+"="+token)
	}
	if api := a.auth.source.APIURL(); api != "" {
		minted = append(minted, "METRONOME_GITHUB_API_URL="+api)
	}
	return append(env, minted...)
}

func (a *app) invocationEnv(ctx context.Context, base []string) []string {
	invocation, ok := ctx.Value(dispatchInvocationKey{}).(dispatchInvocation)
	if !ok {
		return base
	}
	return a.dispatchTokenEnv(ctx, invocation.brief, invocation.token, base)
}

func (a *app) unsafeArtifact(value string) bool {
	return flow.HoldsRunToken(value) || a.holds([]byte(value)) || a.redact(value) != value
}

var errArtifactCredential = errors.New("artifact contained a credential")

// Check raw and decoded JSON strings so escapes cannot conceal a credential.
func checkArtifact(data []byte, checks ...func(string) bool) error {
	unsafe := func(value string) bool {
		for _, check := range checks {
			if check != nil && check(value) {
				return true
			}
		}
		return false
	}
	if unsafe(string(data)) {
		return errArtifactCredential
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		if value, ok := token.(string); ok && unsafe(value) {
			return errArtifactCredential
		}
	}
	return nil
}
