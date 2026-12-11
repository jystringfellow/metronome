package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/githubapp"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/processenv"
)

type credentials struct {
	getenv  func(string) string
	dir     func() (string, error)
	now     func() time.Time
	mu      sync.Mutex
	secrets []string
}

type cachedToken struct {
	oidc.Tokens
	Server    string    `json:"server"`
	Issuer    string    `json:"issuer"`
	Client    string    `json:"client_id"`
	Endpoint  string    `json:"token_endpoint"`
	Kind      string    `json:"cli_token"`
	Expiry    time.Time `json:"expiry"`
	Attempted time.Time `json:"renewal_attempted_at"`
}

const tokenRenewAfter = time.Hour

func (c *credentials) needsRefresh(token cachedToken) bool {
	if token.Expiry.Sub(c.now()) < time.Minute {
		return true
	}
	return token.Refresh != "" && c.now().Sub(token.Attempted) >= tokenRenewAfter
}

func (c *credentials) remember(values ...string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, value := range values {
		if value != "" && !slices.Contains(c.secrets, value) {
			c.secrets = append(c.secrets, value)
		}
	}
	if len(c.secrets) > 24 {
		c.secrets = append([]string(nil), c.secrets[len(c.secrets)-24:]...)
	}
}

func (c *credentials) rememberTokens(t oidc.Tokens) { c.remember(t.Access, t.ID, t.Refresh) }

func (c *credentials) redact(value string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	secrets := slices.Clone(c.secrets)
	secrets = append(secrets, c.getenv("METRONOME_TOKEN"), c.getenv("METRONOME_RUN_TOKEN"))
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, secret := range secrets {
		if secret != "" {
			pairs = append(pairs, secret, "[REDACTED]")
		}
	}
	return strings.NewReplacer(pairs...).Replace(value)
}

func serverKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}

func (c *credentials) path(server string) (string, error) {
	dir, err := c.dir()
	if err != nil {
		return "", fmt.Errorf("locate credentials directory: %w", err)
	}
	return filepath.Join(dir, "metronome", "credentials", fmt.Sprintf("%x.json", sha256.Sum256([]byte(serverKey(server))))), nil
}

func readToken(path, server string) (cachedToken, error) {
	var token cachedToken
	file, err := os.Open(path)
	if err != nil {
		return token, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return token, err
	}
	private := info.Mode().IsRegular()
	if private {
		if private, err = ownerOnly(file, info); err != nil {
			return token, err
		}
	}
	if !private {
		return token, errors.New("unsafe credential file permissions; log out and sign in again")
	}
	const max = 128 << 10
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return token, err
	}
	if len(data) > max || json.Unmarshal(data, &token) != nil || token.Server != serverKey(server) || !oidc.ValidIssuer(token.Issuer) || !oidc.SecureURL(token.Endpoint) ||
		(token.Kind != "access_token" && token.Kind != "id_token") || token.Selected(token.Kind) == "" || token.Expiry.IsZero() {
		return cachedToken{}, errors.New("invalid credentials; log out and sign in again")
	}
	return token, nil
}

func writeToken(path string, token cachedToken) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".credentials-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = restrictToOwner(file.Name())
	if err == nil {
		err = json.NewEncoder(file).Encode(token)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func lockToken(ctx context.Context, path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		var locked bool
		locked, err = tryLockFile(file)
		if locked {
			info, statErr := file.Stat()
			current, pathErr := os.Stat(path + ".lock")
			if statErr == nil && pathErr == nil && os.SameFile(info, current) {
				return file, nil
			}
			file.Close()
			if statErr != nil {
				return nil, statErr
			}
			if pathErr != nil && !errors.Is(pathErr, os.ErrNotExist) {
				return nil, pathErr
			}
			return lockToken(ctx, path)
		}
		if err != nil {
			break
		}
		if err = waitDelay(ctx, 50*time.Millisecond); err != nil {
			break
		}
	}
	file.Close()
	return nil, err
}

func (c *credentials) update(token cachedToken, t oidc.Tokens) (cachedToken, error) {
	c.rememberTokens(t)
	raw := t.Selected(token.Kind)
	if raw == "" {
		return cachedToken{}, fmt.Errorf("issuer returned no %s", token.Kind)
	}
	token.Tokens = t
	token.Attempted = c.now()
	token.Expiry = oidc.Expiry(raw)
	if t.Expires > 0 {
		token.Expiry = c.now().Add(time.Duration(t.Expires) * time.Second)
	}
	if token.Expiry.IsZero() {
		return cachedToken{}, errors.New("issuer returned no token expiry")
	}
	return token, nil
}

func (c *credentials) refresh(ctx context.Context, token cachedToken) (cachedToken, error) {
	if token.Refresh == "" {
		return cachedToken{}, errors.New("no refresh token")
	}
	c.rememberTokens(token.Tokens)
	t, err := oidc.Refresh(ctx, token.Endpoint, token.Client, token.Refresh)
	if err != nil {
		return cachedToken{}, err
	}
	return c.update(token, t)
}

func (c *credentials) token(ctx context.Context, server string) (string, error) {
	if token := c.getenv("METRONOME_TOKEN"); token != "" {
		return token, nil
	}
	if c.getenv("METRONOME_CREDENTIALS") == "none" {
		return "", nil
	}
	path, err := c.path(server)
	if err != nil {
		return "", err
	}
	token, err := readToken(path, server)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !oidc.SecureURL(server) {
		return "", fmt.Errorf("refusing to send credentials to %s without HTTPS", server)
	}
	if c.needsRefresh(token) {
		prior := token
		lock, err := lockToken(ctx, path)
		if err != nil {
			return "", err
		}
		defer lock.Close()
		token, err = readToken(path, server)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if token == prior && c.needsRefresh(token) {
			refreshed, err := c.refresh(ctx, token)
			if err != nil && token.Expiry.Sub(c.now()) >= time.Minute {
				token.Attempted = c.now()
				if err := writeToken(path, token); err != nil {
					return "", err
				}
				c.rememberTokens(token.Tokens)
				return token.Selected(token.Kind), nil
			}
			token = refreshed
			if err != nil {
				return "", fmt.Errorf("sign-in for %s expired; run: metronome login --server %s", server, server)
			}
			if err := writeToken(path, token); err != nil {
				return "", err
			}
		}
	}
	c.rememberTokens(token.Tokens)
	return token.Selected(token.Kind), nil
}

func (a *app) signIn(ctx context.Context, args []string, logout bool) error {
	ctx, stop := loginSignalContext(ctx)
	defer stop()
	if !logout && (slices.Contains(args, "--help") || slices.Contains(args, "-h") || slices.Contains(args, "-help")) {
		fmt.Fprint(a.out, loginHelp)
		return nil
	}
	fs := newFlags("login")
	var noBrowser bool
	if logout {
		fs = newFlags("logout")
	} else {
		fs.BoolVar(&noBrowser, "no-browser", false, "use device flow directly with a printed link and code; skip browser PKCE and automatic launch")
	}
	server := fs.String("server", a.client.BaseURL, "")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	c := a.credentials
	path, err := c.path(*server)
	if err != nil {
		return err
	}
	if logout {
		if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(a.out, "not signed in to %s\n", *server)
			return nil
		}
		lock, err := lockToken(ctx, path)
		if err != nil {
			return err
		}
		defer lock.Close()
		err = os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if lockErr := removeLockFile(path + ".lock"); lockErr != nil {
			return lockErr
		}
		if err != nil {
			fmt.Fprintf(a.out, "not signed in to %s\n", *server)
		} else {
			fmt.Fprintf(a.out, "signed out of %s\n", *server)
		}
		return nil
	}
	if !oidc.SecureURL(*server) {
		return errors.New("login requires HTTPS (HTTP allowed on loopback)")
	}
	client := *a.client
	client.BaseURL, client.Token = *server, nil
	hc := *client.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.HTTP = &hc
	var cfg api.AuthConfig
	if err := client.Get(ctx, "/v1/auth/config", &cfg); err != nil {
		var status *api.StatusError
		if errors.As(err, &status) && status.Code == http.StatusNotFound {
			return fmt.Errorf("server %s does not require sign-in", *server)
		}
		return err
	}
	if cfg.ClientID == "" {
		return errors.New("server has no client ID for CLI sign-in")
	}
	if cfg.CLIToken != "access_token" && cfg.CLIToken != "id_token" {
		return errors.New("server has an invalid CLI token kind")
	}
	d, err := oidc.Discover(ctx, cfg.Issuer)
	if err != nil {
		return err
	}
	lock, err := lockToken(ctx, path)
	if err != nil {
		return err
	}
	defer lock.Close()
	existing, err := readToken(path, *server)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	activeClient := cfg.ClientID
	if !noBrowser && cfg.CLISignIn == "code" && cfg.CLICodeClientID != "" {
		activeClient = cfg.CLICodeClientID
	}
	token := cachedToken{Server: serverKey(*server), Issuer: cfg.Issuer, Client: activeClient, Endpoint: d.Token, Kind: cfg.CLIToken}
	if err == nil && existing.Issuer == token.Issuer && (existing.Client == cfg.ClientID || cfg.CLICodeClientID != "" && existing.Client == cfg.CLICodeClientID) && existing.Refresh != "" && d.Token != "" {
		candidate := token
		candidate.Client, candidate.Refresh = existing.Client, existing.Refresh
		refreshed, refreshErr := c.refresh(ctx, candidate)
		if refreshErr == nil {
			token = refreshed
		} else {
			fmt.Fprintf(a.errOut, "refresh failed (%s); starting a new sign-in\n", a.redact(refreshErr.Error()))
		}
	}
	if token.Selected(token.Kind) == "" {
		skipLaunch := noBrowser
		if !noBrowser {
			reason := "server does not advertise browser code sign-in"
			if cfg.CLISignIn == "code" && cfg.CLICodeClientID != "" {
				var t oidc.Tokens
				t, reason, skipLaunch, err = a.loopbackLogin(ctx, cfg, d)
				if err != nil {
					return err
				}
				if reason == "" {
					token, err = c.update(token, t)
					if err != nil {
						return err
					}
				}
			}
			if reason != "" {
				fmt.Fprintf(a.errOut, "Using device sign-in: %s.\n", reason)
			}
		}
		if token.Selected(token.Kind) == "" {
			token.Client = cfg.ClientID
			t, err := oidc.DeviceFlow(ctx, d, cfg.ClientID, cfg.Scopes, func(device oidc.Device) {
				c.remember(device.Code)
				clean := func(s string) string {
					return a.redact(strings.Map(func(r rune) rune {
						if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
							return -1
						}
						return r
					}, s))
				}
				fmt.Fprintf(a.errOut, "To sign in, open %s and enter code %s\n", clean(device.URI), clean(device.UserCode))
				if oidc.SecureURL(device.Complete) {
					fmt.Fprintf(a.errOut, "Or open %s\n", clean(device.Complete))
				}
				if !skipLaunch && clean(device.URI) == device.URI && opensInBrowser(device.URI, cfg.Issuer) {
					if err := a.openBrowser(device.URI); err != nil {
						fmt.Fprintln(a.errOut, "Could not open a browser; open the link above to continue.")
					}
				}
			}, a.wait)
			if err != nil {
				return err
			}
			token, err = c.update(token, t)
			if err != nil {
				return err
			}
		}
	}
	client.Token = func(context.Context) (string, error) { return token.Selected(token.Kind), nil }
	var who api.Identity
	if err := client.Get(ctx, "/v1/whoami", &who); err != nil {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(err, rmErr)
		}
		return err
	}
	if !who.Authenticated || who.Actor == "" {
		return errors.New("server did not confirm the signed-in actor")
	}
	if err := writeToken(path, token); err != nil {
		return err
	}
	if a.serverExplicit || serverFlagSet(fs) {
		if err := writeDefaultServer(a.configDir, *server); err != nil {
			return fmt.Errorf("signed in, but could not save %s as the default server: %w", *server, err)
		}
	}
	fmt.Fprintf(a.out, "signed in to %s as %s\n", *server, a.redact(who.Actor))
	return nil
}

func serverFlagSet(fs *flag.FlagSet) bool {
	var set bool
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "server" })
	return set
}

func (a *app) resolveRunnerActor(ctx context.Context) error {
	if a.client.Token == nil || a.client.ExplicitActor {
		return nil
	}
	token, err := a.client.Token(ctx)
	if err != nil || token == "" {
		return err
	}
	var who api.Identity
	if err := a.client.Get(ctx, "/v1/whoami", &who); err != nil {
		return err
	}
	if who.Authenticated {
		a.client.Actor = who.Actor
	}
	return nil
}

func withoutMetronomeCredentials(env []string) []string {
	return append(slices.DeleteFunc(withoutBoardSessionKey(processenv.WithoutSlackToken(githubapp.WithoutDispatchTokens(env))), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "METRONOME_TOKEN" || key == "METRONOME_CREDENTIALS" || key == "METRONOME_RUN_TOKEN"
	}), "METRONOME_CREDENTIALS=none")
}

type runTokenKey struct{}

func useRunToken(ctx context.Context) context.Context {
	return context.WithValue(ctx, runTokenKey{}, true)
}

type heldRunTokenKey struct{}

// withHeldRunToken sends token, a run token this process holds in memory, instead of the CLI credentials.
func withHeldRunToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, heldRunTokenKey{}, token)
}
