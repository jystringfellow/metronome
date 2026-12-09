package githubapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// DispatchPermissions validates the deliberately smaller dispatch grant.
func DispatchPermissions(permissions map[string]string) error {
	if len(permissions) == 0 {
		return fmt.Errorf("github_token.permissions must be nonempty")
	}
	for name, level := range permissions {
		switch name {
		case "actions", "contents", "checks", "deployments", "statuses", "metadata":
		default:
			return fmt.Errorf("unsupported github_token permission")
		}
		if level != "read" {
			return fmt.Errorf("github_token permissions must be read")
		}
	}
	return nil
}

var dispatchRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// DispatchGroups validates all repositories and environment names before minting.
func DispatchGroups(repos []string) (map[string][]string, map[string]string, error) {
	groups := map[string][]string{}
	seen := map[string]bool{}
	for _, full := range repos {
		owner, name, ok := strings.Cut(full, "/")
		if !ok || !ValidOwner(owner) || !dispatchRepo.MatchString(name) || name == "." || name == ".." {
			return nil, nil, fmt.Errorf("invalid dispatch repository")
		}
		owner = strings.ToLower(owner)
		key := strings.ToLower(full)
		if !seen[key] {
			groups[owner] = append(groups[owner], owner+"/"+name)
			seen[key] = true
		}
	}
	if len(groups) == 0 {
		return nil, nil, fmt.Errorf("dispatch run has no repositories")
	}
	names := map[string]string{}
	used := map[string]bool{"METRONOME_GITHUB_TOKEN_ERROR": true}
	for owner := range groups {
		name := "METRONOME_GITHUB_TOKEN"
		if len(groups) > 1 {
			name += "_" + strings.Map(func(r rune) rune {
				if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
					return r
				}
				return '_'
			}, strings.ToUpper(owner))
		}
		if used[name] {
			return nil, nil, fmt.Errorf("dispatch GitHub token environment names collide")
		}
		used[name] = true
		names[owner] = name
		sort.Strings(groups[owner])
	}
	return groups, names, nil
}

func (s *Source) scopedInstallation(ctx context.Context, owner, repo string, reset string) (string, error) {
	s.mu.Lock()
	var entry *ownerLookup
	if s.installationID != "" {
		if s.limitOwner == nil {
			s.limitOwner = &ownerLookup{lock: make(chan struct{}, 1)}
		}
		entry = s.limitOwner
	} else {
		entry = s.owners[owner]
		if entry == nil {
			entry = &ownerLookup{lock: make(chan struct{}, 1), missing: map[string]time.Time{}}
			s.owners[owner] = entry
		}
	}
	s.mu.Unlock()
	select {
	case entry.lock <- struct{}{}:
		defer func() { <-entry.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if s.installationID != "" {
		if entry.id == "" {
			data, _, err := s.request(ctx, http.MethodGet, "/app/installations/"+s.installationID, "dispatch installation lookup", http.StatusOK, nil)
			if err != nil {
				return "", err
			}
			var result struct {
				Account struct {
					Login string `json:"login"`
				} `json:"account"`
			}
			if !uniqueScopedJSON(data) || json.Unmarshal(data, &result) != nil || !ValidOwner(result.Account.Login) {
				return "", fmt.Errorf("invalid dispatch installation owner")
			}
			entry.id = result.Account.Login
		}
		if !strings.EqualFold(entry.id, owner) {
			return "", fmt.Errorf("dispatch installation owner mismatch")
		}
		return s.installationID, nil
	}
	if reset != "" && entry.id == reset {
		entry.id = ""
	}
	return s.discover(ctx, repo, owner, entry)
}

// ScopedToken mints a fresh dispatch token, independent of the installation token cache.
func (s *Source) ScopedToken(ctx context.Context, owner string, repos []string, permissions map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if s == nil {
		return "", fmt.Errorf("GitHub App is not configured")
	}
	if err := DispatchPermissions(permissions); err != nil {
		return "", err
	}
	if !ValidOwner(owner) {
		return "", fmt.Errorf("invalid dispatch repository owner")
	}
	groups, _, err := DispatchGroups(repos)
	if err != nil {
		return "", err
	}
	owner = strings.ToLower(owner)
	if len(groups) != 1 || len(groups[owner]) == 0 {
		return "", fmt.Errorf("dispatch repository owner mismatch")
	}
	full := groups[owner]
	bare := make([]string, len(full))
	for i, repo := range full {
		_, bare[i], _ = strings.Cut(repo, "/")
	}
	id, err := s.scopedInstallation(ctx, owner, full[0], "")
	if err != nil {
		return "", err
	}
	var data []byte
	rediscovered := false
	for attempt := 0; attempt < 2; attempt++ {
		var retry bool
		data, retry, err = s.request(ctx, http.MethodPost, "/app/installations/"+id+"/access_tokens", "dispatch token endpoint", http.StatusCreated, map[string]any{"repositories": bare, "permissions": permissions})
		if err == nil {
			break
		}
		if is404(err) && s.installationID == "" && !rediscovered && attempt == 0 {
			rediscovered = true
			id, err = s.scopedInstallation(ctx, owner, full[0], id)
			if err != nil {
				return "", err
			}
			continue
		}
		if !retry || attempt == 1 {
			return "", err
		}
		if err = s.Wait(ctx, time.Second); err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	var result struct {
		Token        string            `json:"token"`
		Expires      time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Selection    string            `json:"repository_selection"`
		Repositories []struct {
			FullName string          `json:"full_name"`
			Name     json.RawMessage `json:"name"`
			Owner    json.RawMessage `json:"owner"`
		} `json:"repositories"`
	}
	invalid := func() (string, error) { return "", fmt.Errorf("invalid scoped dispatch token response") }
	if !uniqueScopedJSON(data) || json.Unmarshal(data, &result) != nil || result.Token == "" || strings.ContainsAny(result.Token, "\x00\r\n") || !result.Expires.After(s.Now()) {
		return invalid()
	}
	if DispatchPermissions(result.Permissions) != nil {
		return invalid()
	}
	for name, level := range permissions {
		if result.Permissions[name] != level {
			return invalid()
		}
	}
	for name := range result.Permissions {
		if name != "metadata" && permissions[name] != "read" {
			return invalid()
		}
	}
	if result.Selection != "selected" || len(result.Repositories) != len(full) {
		return invalid()
	}
	expected := map[string]bool{}
	for _, repo := range full {
		expected[strings.ToLower(repo)] = true
	}
	for _, repo := range result.Repositories {
		o, n, found := strings.Cut(repo.FullName, "/")
		if !found || !ValidOwner(o) || !dispatchRepo.MatchString(n) || n == "." || n == ".." {
			return invalid()
		}
		key := strings.ToLower(repo.FullName)
		if !expected[key] {
			return invalid()
		}
		delete(expected, key)
		if len(repo.Name) > 0 {
			var name string
			if json.Unmarshal(repo.Name, &name) != nil || !dispatchRepo.MatchString(name) || !strings.EqualFold(name, n) {
				return invalid()
			}
		}
		if len(repo.Owner) > 0 {
			var account struct {
				Login string `json:"login"`
			}
			if json.Unmarshal(repo.Owner, &account) != nil || !ValidOwner(account.Login) || !strings.EqualFold(account.Login, o) {
				return invalid()
			}
		}
	}
	if len(expected) != 0 {
		return invalid()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	now := s.Now()
	for token, expiry := range s.issued {
		if !expiry.After(now) {
			delete(s.issued, token)
		}
	}
	s.issued[result.Token] = result.Expires
	s.mu.Unlock()
	return result.Token, nil
}

// Ambiguous JSON cannot confirm a grant, even if its last duplicate looks safe.
func uniqueScopedJSON(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var value func() bool
	value = func() bool {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		switch token {
		case json.Delim('{'):
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return false
				}
				name, ok := key.(string)
				name = strings.ToLower(name)
				if !ok || seen[name] {
					return false
				}
				seen[name] = true
				if !value() {
					return false
				}
			}
			token, err = decoder.Token()
			return err == nil && token == json.Delim('}')
		case json.Delim('['):
			for decoder.More() {
				if !value() {
					return false
				}
			}
			token, err = decoder.Token()
			return err == nil && token == json.Delim(']')
		}
		return true
	}
	if !value() {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}
