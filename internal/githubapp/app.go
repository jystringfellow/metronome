package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/validation"
)

const prefix = "METRONOME_GITHUB_APP_"
const notInstalledTTL = 5 * time.Minute

var ErrNotInstalled = errors.New("GitHub App is not installed")

type NotInstalledError struct{ Owner string }

func (e *NotInstalledError) Error() string        { return ErrNotInstalled.Error() + " for " + e.Owner }
func (e *NotInstalledError) Is(target error) bool { return target == ErrNotInstalled }

var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

func ValidOwner(owner string) bool { return ownerPattern.MatchString(owner) }

type Kind uint8

const (
	_ Kind = iota
	Full
	ReadOnly
)

func (kind Kind) String() string {
	switch kind {
	case Full:
		return "full"
	case ReadOnly:
		return "read-only"
	default:
		return "invalid"
	}
}

var readPermissions = []string{"actions", "checks", "contents", "issues", "metadata", "organization_projects", "pull_requests"}

type installationKey struct {
	id   string
	kind Kind
}

type installationState struct {
	lock                 chan struct{}
	token                string
	expiresAt, refreshAt time.Time
}

type ownerLookup struct {
	lock    chan struct{}
	id      string
	missing map[string]time.Time
	// repos caches per-repository coverage by EnvironForOwners, apart from missing so
	// that a successful owner lookup does not discard it.
	repos map[string]repoCoverage
}

type repoCoverage struct {
	covered bool
	expires time.Time
}

type Source struct {
	appID, installationID, apiURL string
	key                           *rsa.PrivateKey
	enterprise                    bool
	explicitAPIURL                bool
	limitOwner                    *ownerLookup
	mu                            sync.RWMutex
	logMu                         sync.Mutex
	issued                        map[string]time.Time
	installations                 map[installationKey]*installationState
	owners                        map[string]*ownerLookup
	Now                           func() time.Time
	Wait                          func(context.Context, time.Duration) error
	HTTP                          *http.Client
	Log                           io.Writer
}

func Load(getenv func(string) string, readFile func(string) ([]byte, error)) (*Source, error) {
	issues := &validation.Issues{}
	source := LoadWith(getenv, readFile, issues)
	return source, issues.First()
}

func LoadWith(getenv func(string) string, readFile func(string) ([]byte, error), issues *validation.Issues) *Source {
	id, installation := getenv(prefix+"ID"), getenv(prefix+"INSTALLATION_ID")
	key, path := getenv(prefix+"PRIVATE_KEY"), getenv(prefix+"PRIVATE_KEY_FILE")
	if id == "" && installation == "" && key == "" && path == "" {
		return nil
	}
	before := issues.Count()
	if id == "" || strings.ContainsFunc(id, unicode.IsSpace) {
		if issues.Add(prefix+"ID", fmt.Errorf("%sID must be nonempty and contain no whitespace", prefix)) {
			return nil
		}
	}
	number, err := strconv.ParseUint(installation, 10, 64)
	if installation != "" && (err != nil || number == 0 || strings.ContainsFunc(installation, func(r rune) bool { return r < '0' || r > '9' })) {
		if issues.Add(prefix+"INSTALLATION_ID", fmt.Errorf("%sINSTALLATION_ID must be a positive decimal integer", prefix)) {
			return nil
		}
	}
	var private *rsa.PrivateKey
	if (key == "") == (path == "") {
		if issues.Add(prefix+"PRIVATE_KEY", fmt.Errorf("give exactly one of %sPRIVATE_KEY or %sPRIVATE_KEY_FILE", prefix, prefix)) {
			return nil
		}
	} else {
		private = loadKey(key, path, readFile, issues)
		if issues.Stopped() {
			return nil
		}
	}
	base := getenv("METRONOME_GITHUB_API_URL")
	if base == "" {
		base = "https://api.github.com"
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Scheme != "https" && !(parsed.Scheme == "http" && loopback(parsed.Hostname()))) {
		issues.Add("METRONOME_GITHUB_API_URL", fmt.Errorf("METRONOME_GITHUB_API_URL must be an absolute HTTPS URL (HTTP only on loopback)"))
	}
	if issues.Count() != before {
		return nil
	}
	if installation != "" {
		installation = strconv.FormatUint(number, 10)
	}
	return &Source{appID: id, installationID: installation, apiURL: strings.TrimRight(base, "/"), key: private, enterprise: !strings.EqualFold(parsed.Hostname(), "api.github.com"), explicitAPIURL: getenv("METRONOME_GITHUB_API_URL") != "", installations: make(map[installationKey]*installationState), owners: make(map[string]*ownerLookup), issued: make(map[string]time.Time), Now: time.Now, Wait: wait, HTTP: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func loadKey(key, path string, readFile func(string) ([]byte, error), issues *validation.Issues) *rsa.PrivateKey {
	data := []byte(key)
	field := prefix + "PRIVATE_KEY"
	if path != "" {
		field += "_FILE"
		if readFile == nil {
			readFile = os.ReadFile
		}
		var err error
		data, err = readFile(path)
		if err != nil {
			issues.Add(field, fmt.Errorf("cannot read %sPRIVATE_KEY_FILE", prefix))
			return nil
		}
	}
	block, _ := pem.Decode(data)
	var private *rsa.PrivateKey
	if block != nil {
		private, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
		if private == nil {
			parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
			private, _ = parsed.(*rsa.PrivateKey)
		}
	}
	if private == nil || private.Validate() != nil {
		issues.Add(field, fmt.Errorf("%sPRIVATE_KEY is not a PEM RSA private key", prefix))
		return nil
	}
	return private
}

func loopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func (s *Source) WebURL() string {
	if s == nil || !s.enterprise {
		return "https://github.com"
	}
	u, _ := url.Parse(s.apiURL) // Load already validated the URL.
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(host, "api.") && strings.HasSuffix(host, ".ghe.com") && len(host) > len("api..ghe.com") {
		return u.Scheme + "://" + u.Host[len("api."):]
	}
	return u.Scheme + "://" + u.Host
}

func (s *Source) String() string {
	if s.Discovering() {
		return fmt.Sprintf("GitHub App %s, installations found per owner", Redact(s.appID))
	}
	return fmt.Sprintf("GitHub App %s installation %s", Redact(s.appID), s.installationID)
}
func (s *Source) Discovering() bool { return s.installationID == "" }
func (s *Source) GoString() string  { return s.String() }

func wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Source) jwt() (string, error) {
	now := s.Now()
	claims, err := json.Marshal(map[string]any{"iss": s.appID, "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix()})
	if err != nil {
		return "", fmt.Errorf("cannot encode App JWT")
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("cannot sign App JWT")
	}
	return unsigned + "." + encode(signature), nil
}

type statusError struct {
	operation string
	status    int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d", e.operation, e.status)
}
func hasStatus(err error, code int) bool {
	var status *statusError
	return errors.As(err, &status) && status.status == code
}

func is404(err error) bool { return hasStatus(err, http.StatusNotFound) }

// isRedirect reports a redirect the client did not follow, as GitHub answers for a
// renamed or transferred repository.
func isRedirect(err error) bool {
	return hasStatus(err, http.StatusMovedPermanently) || hasStatus(err, http.StatusFound) ||
		hasStatus(err, http.StatusTemporaryRedirect) || hasStatus(err, http.StatusPermanentRedirect)
}

func (s *Source) request(ctx context.Context, method, path, operation string, expected int, body any) ([]byte, bool, error) {
	jwt, err := s.jwt()
	if err != nil {
		return nil, false, err
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, false, fmt.Errorf("cannot encode %s request", operation)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.apiURL+path, reader)
	if err != nil {
		return nil, false, fmt.Errorf("cannot create %s request", operation)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "metronome")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("%s request failed", operation)
	}
	defer resp.Body.Close()
	if resp.StatusCode != expected {
		return nil, resp.StatusCode == 429 || resp.StatusCode >= 500, &statusError{operation, resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return nil, false, fmt.Errorf("invalid %s response", operation)
	}
	return data, false, nil
}

func (s *Source) mint(ctx context.Context, id string, kind Kind, body any) (string, time.Time, bool, error) {
	data, retry, err := s.request(ctx, http.MethodPost, "/app/installations/"+id+"/access_tokens", "installation token endpoint", http.StatusCreated, body)
	if err != nil {
		return "", time.Time{}, retry, err
	}
	var result struct {
		Token       string          `json:"token"`
		Expires     time.Time       `json:"expires_at"`
		Permissions json.RawMessage `json:"permissions"`
	}
	if json.Unmarshal(data, &result) != nil || result.Token == "" || !result.Expires.After(s.Now()) || strings.ContainsAny(result.Token, "\x00\r\n") {
		return "", time.Time{}, false, fmt.Errorf("invalid installation token response")
	}
	if kind == ReadOnly {
		var granted map[string]string
		if json.Unmarshal(result.Permissions, &granted) != nil || len(granted) == 0 {
			return "", time.Time{}, false, fmt.Errorf("invalid read-only installation token permissions")
		}
		for name, level := range granted {
			if level != "read" || !slices.Contains(readPermissions, name) {
				return "", time.Time{}, false, fmt.Errorf("invalid read-only installation token permissions")
			}
		}
	}
	return result.Token, result.Expires, false, nil
}

func (s *Source) installationPermissions(ctx context.Context, id string) (map[string]string, error) {
	var result struct {
		Target      string            `json:"target_type"`
		Permissions map[string]string `json:"permissions"`
	}
	err := s.withRetry(ctx, func() (bool, error) {
		data, retry, err := s.request(ctx, http.MethodGet, "/app/installations/"+id, "installation lookup", http.StatusOK, nil)
		if err != nil {
			return retry, err
		}
		if json.Unmarshal(data, &result) != nil {
			return false, fmt.Errorf("invalid installation response")
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if result.Target != "Organization" && result.Target != "User" {
		return nil, fmt.Errorf("installation account type cannot get read-only tokens; set github_permissions to write for this command")
	}
	want := make(map[string]string)
	for _, name := range readPermissions {
		if result.Permissions[name] != "" {
			want[name] = "read"
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("installation holds none of the read-only permissions")
	}
	return want, nil
}

func (s *Source) refresh(ctx context.Context, id string, kind Kind) (string, time.Time, error) {
	var body any
	if kind == ReadOnly {
		want, err := s.installationPermissions(ctx, id)
		if err != nil {
			return "", time.Time{}, err
		}
		body = map[string]any{"permissions": want}
	}
	var token string
	var expiry time.Time
	err := s.withRetry(ctx, func() (bool, error) {
		var retry bool
		var mintErr error
		token, expiry, retry, mintErr = s.mint(ctx, id, kind, body)
		return retry, mintErr
	})
	if kind == ReadOnly && hasStatus(err, http.StatusUnprocessableEntity) {
		want, err := s.installationPermissions(ctx, id)
		if err != nil {
			return "", time.Time{}, err
		}
		token, expiry, _, err := s.mint(ctx, id, kind, map[string]any{"permissions": want})
		return token, expiry, err
	}
	return token, expiry, err
}

func (s *Source) withRetry(ctx context.Context, attemptRequest func() (bool, error)) error {
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			if err := s.Wait(ctx, time.Second<<uint(attempt-1)); err != nil {
				return err
			}
		}
		retry, err := attemptRequest()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		last = err
		if err == nil || !retry {
			break
		}
	}
	return last
}

func (s *Source) lookup(ctx context.Context, path string) (string, error) {
	var result struct {
		ID uint64 `json:"id"`
	}
	err := s.withRetry(ctx, func() (bool, error) {
		data, retry, err := s.request(ctx, http.MethodGet, path, "installation lookup", http.StatusOK, nil)
		if err != nil {
			return retry, err
		}
		if json.Unmarshal(data, &result) != nil || result.ID == 0 {
			return false, fmt.Errorf("invalid installation response")
		}
		return false, nil
	})
	return strconv.FormatUint(result.ID, 10), err
}

func (s *Source) discover(ctx context.Context, target, owner string, entry *ownerLookup) (string, error) {
	if entry.id != "" {
		return entry.id, nil
	}
	key := strings.ToLower(target)
	if expiry := entry.missing[key]; s.Now().Before(expiry) {
		return "", &NotInstalledError{owner}
	}
	delete(entry.missing, key)
	var id string
	var err error
	if _, repo, found := strings.Cut(target, "/"); found {
		id, err = s.lookup(ctx, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/installation")
	} else {
		id, err = s.lookup(ctx, "/orgs/"+url.PathEscape(owner)+"/installation")
		if is404(err) {
			id, err = s.lookup(ctx, "/users/"+url.PathEscape(owner)+"/installation")
		}
	}
	if is404(err) {
		entry.missing[key] = s.Now().Add(notInstalledTTL)
		return "", &NotInstalledError{owner}
	}
	if err == nil {
		entry.id = id
		clear(entry.missing)
	}
	return id, err
}

func (s *Source) Token(ctx context.Context, target string, kind Kind) (string, error) {
	if kind != Full && kind != ReadOnly {
		return "", fmt.Errorf("invalid GitHub App token kind")
	}
	if !s.Discovering() {
		return s.installationToken(ctx, s.installationID, kind)
	}
	owner, _, _ := strings.Cut(target, "/")
	if !ValidOwner(owner) {
		return "", fmt.Errorf("invalid GitHub owner")
	}
	owner = strings.ToLower(owner)
	s.mu.Lock()
	entry := s.owners[owner]
	if entry == nil {
		entry = &ownerLookup{lock: make(chan struct{}, 1), missing: make(map[string]time.Time)}
		s.owners[owner] = entry
	}
	s.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		select {
		case entry.lock <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		id, err := s.discover(ctx, target, owner, entry)
		<-entry.lock
		if err != nil {
			return "", err
		}
		token, err := s.installationToken(ctx, id, kind)
		if !is404(err) {
			return token, err
		}
		select {
		case entry.lock <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if entry.id == id {
			entry.id = ""
		}
		<-entry.lock
		if attempt == 1 {
			return "", err
		}
	}
	return "", fmt.Errorf("installation unavailable")
}

func (s *Source) installationToken(ctx context.Context, id string, kind Kind) (string, error) {
	key := installationKey{id, kind}
	s.mu.Lock()
	state := s.installations[key]
	if state == nil {
		state = &installationState{lock: make(chan struct{}, 1)}
		s.installations[key] = state
	}
	s.mu.Unlock()
	select {
	case state.lock <- struct{}{}:
		defer func() { <-state.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.RLock()
	current := s.installations[key] == state
	fresh := s.Now().Before(state.refreshAt)
	s.mu.RUnlock()
	if !current {
		return "", &statusError{"installation cache invalidated", http.StatusNotFound}
	}
	if fresh {
		return state.token, nil
	}
	token, expiry, last := s.refresh(ctx, id, kind)
	if last == nil {
		now := s.Now()
		state.token, state.expiresAt = token, expiry
		state.refreshAt = expiry.Add(-min(10*time.Minute, max(0, expiry.Sub(now)/2)))
		s.mu.Lock()
		for previous, expiresAt := range s.issued {
			if !expiresAt.After(now) {
				delete(s.issued, previous)
			}
		}
		s.issued[token] = expiry
		s.mu.Unlock()
		return token, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if s.Discovering() && is404(last) {
		s.mu.Lock()
		if s.installations[key] == state {
			delete(s.installations, installationKey{id, Full})
			delete(s.installations, installationKey{id, ReadOnly})
		}
		s.mu.Unlock()
		return "", last
	}
	s.mu.RLock()
	current = s.installations[key] == state
	s.mu.RUnlock()
	if !current {
		return "", &statusError{"installation cache invalidated", http.StatusNotFound}
	}
	if state.token != "" && state.expiresAt.After(s.Now().Add(time.Minute)) {
		if s.Log != nil {
			message := s.Redact(last.Error())
			s.logMu.Lock()
			fmt.Fprintf(s.Log, "github app: installation %s %s token refresh failed; using the current token until %s: %s\n", id, kind, state.expiresAt.Format(time.RFC3339), message)
			s.logMu.Unlock()
		}
		return state.token, nil
	}
	return "", last
}

func WithoutAppSettings(base []string) []string {
	var env []string
	for _, entry := range base {
		if !strings.HasPrefix(entry, prefix) {
			env = append(env, entry)
		}
	}
	return env
}

func WithoutCredentials(base []string) []string {
	var env []string
	for _, entry := range WithoutAppSettings(base) {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			continue
		}
		env = append(env, entry)
	}
	return env
}

func WithoutDispatchTokens(base []string) []string {
	var env []string
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if name != "METRONOME_GITHUB_TOKEN" && !strings.HasPrefix(name, "METRONOME_GITHUB_TOKEN_") {
			env = append(env, entry)
		}
	}
	return env
}

func Environ(base []string, token string, enterprise bool) []string {
	env := append(WithoutCredentials(base), "GH_TOKEN="+token)
	if enterprise {
		env = append(env, "GH_ENTERPRISE_TOKEN="+token)
	}
	return env
}

func (s *Source) EnvironFor(ctx context.Context, target string, kind Kind, base []string) ([]string, error) {
	token, err := s.Token(ctx, target, kind)
	if err != nil {
		return nil, err
	}
	return Environ(base, token, s.enterprise), nil
}

var secretPattern = regexp.MustCompile(`gh[oprsu]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|eyJ[\w-]+\.[\w-]+\.[\w-]+|(?s:-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----)`)

func Redact(value string) string { return secretPattern.ReplaceAllString(value, "[redacted]") }

func (s *Source) Redact(value string) string {
	if s != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		for token := range s.issued {
			value = strings.ReplaceAll(value, token, "[redacted]")
		}
	}
	return Redact(value)
}

func (s *Source) Holds(data []byte) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for token := range s.issued {
		if bytes.Contains(data, []byte(token)) {
			return true
		}
	}
	return false
}

func (s *Source) APIURL() string {
	if s == nil || !s.explicitAPIURL {
		return ""
	}
	return s.apiURL
}
