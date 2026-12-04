package instance

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/oidc"
)

type Auth struct {
	Issuer               string          `json:"issuer"`
	Audience             string          `json:"audience"`
	ActorClaim           string          `json:"actor_claim"`
	ActorDomain          string          `json:"actor_domain"`
	ClientID             string          `json:"client_id"`
	CLIToken             string          `json:"cli_token"`
	Scopes               []string        `json:"scopes"`
	AnonymousReads       bool            `json:"anonymous_reads"`
	BoardOrigin          string          `json:"board_origin,omitempty"`
	RequireEmailVerified bool            `json:"require_email_verified,omitempty"`
	BoardSignInTimeout   json.RawMessage `json:"board_sign_in_timeout,omitempty"`
	TrustedProxies       []string        `json:"trusted_proxies,omitempty"`
	boardSignInDuration  time.Duration
	trustedProxyPrefixes []netip.Prefix
}

func (a *Auth) BoardSignInDuration() time.Duration { return a.boardSignInDuration }

func (a *Auth) TrustedProxyPrefixes() []netip.Prefix { return a.trustedProxyPrefixes }

func (a *Auth) Validate() error {
	if !oidc.ValidIssuer(a.Issuer) {
		return fmt.Errorf("auth requires a valid HTTPS issuer (HTTP allowed on loopback)")
	}
	if strings.TrimSpace(a.Audience) == "" || strings.TrimSpace(a.ActorClaim) == "" {
		return fmt.Errorf("auth requires audience and actor_claim")
	}
	if a.BoardOrigin != "" {
		if strings.TrimSpace(a.ClientID) == "" {
			return fmt.Errorf("auth board_origin requires client_id")
		}
		origin, err := url.Parse(a.BoardOrigin)
		if err != nil || !oidc.SecureURL(a.BoardOrigin) || a.BoardOrigin != origin.Scheme+"://"+origin.Host {
			return fmt.Errorf("auth board_origin must be an HTTPS origin without a path (HTTP allowed on loopback)")
		}
		if host := origin.Hostname(); host != strings.ToLower(host) {
			return fmt.Errorf("auth board_origin must use a lowercase host")
		}
		if strings.HasSuffix(origin.Host, ":") {
			return fmt.Errorf("auth board_origin has an empty port; remove the trailing colon")
		}
		if port := origin.Port(); port != "" {
			number, err := strconv.ParseUint(port, 10, 16)
			if err != nil || number == 0 {
				return fmt.Errorf("auth board_origin must use a port in 1–65535")
			}
			if number == 443 && origin.Scheme == "https" || number == 80 && origin.Scheme == "http" {
				return fmt.Errorf("auth board_origin must omit the scheme's default port")
			}
			if port != strconv.FormatUint(number, 10) {
				return fmt.Errorf("auth board_origin must use a decimal port without leading zeros")
			}
		}
	}
	a.boardSignInDuration = 15 * time.Minute
	if a.BoardSignInTimeout != nil {
		if a.BoardOrigin == "" {
			return fmt.Errorf("auth board_sign_in_timeout requires board_origin")
		}
		var text string
		decodeErr := json.Unmarshal(a.BoardSignInTimeout, &text)
		duration, err := time.ParseDuration(text)
		if decodeErr != nil || err != nil || duration < time.Minute || duration > time.Hour || duration%time.Second != 0 {
			return fmt.Errorf("auth board_sign_in_timeout must be a whole-second duration from 1m to 1h")
		}
		a.boardSignInDuration = duration
	}
	if len(a.TrustedProxies) > 0 && a.BoardOrigin == "" {
		return fmt.Errorf("auth trusted_proxies requires board_origin")
	}
	var prefixes []netip.Prefix
	seen := make(map[netip.Prefix]bool)
	for _, value := range a.TrustedProxies {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return fmt.Errorf("auth trusted_proxies entry %q must be a CIDR network without host bits or IPv4-mapped IPv6", value)
		}
		if seen[prefix] {
			return fmt.Errorf("auth trusted_proxies contains duplicate network %q", value)
		}
		seen[prefix] = true
		prefixes = append(prefixes, prefix)
	}
	a.trustedProxyPrefixes = prefixes
	if strings.ContainsAny(a.ActorDomain, "@/\\:?#") || strings.ContainsFunc(a.ActorDomain, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("auth actor_domain must be a bare domain")
	}
	if a.CLIToken == "" {
		a.CLIToken = "access_token"
	}
	if a.CLIToken != "access_token" && a.CLIToken != "id_token" {
		return fmt.Errorf("auth cli_token must be access_token or id_token")
	}
	if a.Scopes == nil {
		a.Scopes = []string{"openid", "profile", "email", "offline_access"}
	}
	if len(a.Scopes) == 0 {
		return fmt.Errorf("auth scopes cannot be empty")
	}
	for _, scope := range a.Scopes {
		if scope == "" || strings.ContainsFunc(scope, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) {
			return fmt.Errorf("invalid auth scope")
		}
	}
	return nil
}
