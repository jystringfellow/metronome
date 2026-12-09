package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	mu           sync.Mutex
	tokens       []string
	fingerprints map[int]map[[sha256.Size]byte]bool
	tracked      bool
}

func (s *dispatchSecrets) isTracked() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tracked
}

func (s *dispatchSecrets) markTracked() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tracked = true
}

func (s *dispatchSecrets) remember(token string) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.tokens = append(s.tokens, token)
		s.addFingerprint(dispatchFingerprint(token))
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

func dispatchFingerprint(token string) flow.DispatchTokenFingerprint {
	sum := sha256.Sum256([]byte(token))
	return flow.DispatchTokenFingerprint{SHA256: hex.EncodeToString(sum[:]), Length: len(token)}
}

// Caller holds s.mu, or is restoring state before starting any child/goroutine.
func (s *dispatchSecrets) addFingerprint(f flow.DispatchTokenFingerprint) {
	if s.fingerprints == nil {
		s.fingerprints = map[int]map[[sha256.Size]byte]bool{}
	}
	if s.fingerprints[f.Length] == nil {
		s.fingerprints[f.Length] = map[[sha256.Size]byte]bool{}
	}
	decoded, _ := hex.DecodeString(f.SHA256)
	var sum [sha256.Size]byte
	copy(sum[:], decoded)
	s.fingerprints[f.Length][sum] = true
}

func (s *dispatchSecrets) maxLength() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	size := 0
	for length := range s.fingerprints {
		size = max(size, length)
	}
	return size
}

// Pull a stream cut back before any straddling match, preserving the holdback
// for incomplete overlapping credentials. Hashes cannot identify token prefixes.
func (s *dispatchSecrets) safeBoundary(value string, end int) int {
	if s == nil {
		return end
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		before := end
		for start := 0; start < end; start++ {
			for length, hashes := range s.fingerprints {
				if start+length > end && start+length <= len(value) && hashes[sha256.Sum256([]byte(value[start:start+length]))] {
					end = min(end, start)
				}
			}
		}
		if before == end {
			return end
		}
	}
}

func (s *dispatchSecrets) holds(value string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for length, hashes := range s.fingerprints {
		for start := 0; start+length <= len(value); start++ {
			if hashes[sha256.Sum256([]byte(value[start:start+length]))] {
				return true
			}
		}
	}
	return false
}

func (s *dispatchSecrets) redact(value string) string {
	if s == nil {
		return value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.fingerprints) == 0 {
		return value
	}
	// Collect all matches before replacing, including overlapping credentials.
	ends := make([]int, len(value))
	for length, hashes := range s.fingerprints {
		for start := 0; start+length <= len(value); start++ {
			if hashes[sha256.Sum256([]byte(value[start:start+length]))] {
				ends[start] = max(ends[start], start+length)
			}
		}
	}
	var out strings.Builder
	cursor := 0
	for start := 0; start < len(ends); start++ {
		if ends[start] == 0 {
			continue
		}
		end := ends[start]
		for next := start + 1; next < end; next++ {
			end = max(end, ends[next])
		}
		out.WriteString(value[cursor:start])
		out.WriteString("[redacted]")
		cursor, start = end, end-1
	}
	if cursor == 0 {
		return value
	}
	out.WriteString(value[cursor:])
	return out.String()
}

func (a *app) persistDispatchTokens(ctx context.Context, b brief, fingerprints []flow.DispatchTokenFingerprint) error {
	if flow.DispatcherFrom(ctx) == nil {
		return nil
	}
	if err := a.client.Post(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/dispatch-tokens", "", struct {
		Fingerprints []flow.DispatchTokenFingerprint `json:"fingerprints"`
	}{fingerprints}, nil); err != nil {
		return fmt.Errorf("could not retain dispatch token protection")
	}
	a.dispatchSecrets.markTracked()
	return nil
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
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !a.dispatchSecrets.isTracked() {
		if err := a.persistDispatchTokens(ctx, b, nil); err != nil {
			return fail(err)
		}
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
		if err := a.persistDispatchTokens(ctx, b, []flow.DispatchTokenFingerprint{dispatchFingerprint(token)}); err != nil {
			return fail(err)
		}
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
