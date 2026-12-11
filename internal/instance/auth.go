package instance

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/validation"
)

type Auth struct {
	BoardSignIn             string          `json:"board_sign_in,omitempty"`
	CLISignIn               string          `json:"cli_sign_in,omitempty"`
	CLICodeClientID         string          `json:"cli_code_client_id,omitempty"`
	IDPHint                 string          `json:"idp_hint,omitempty"`
	IDPHintParam            string          `json:"idp_hint_param,omitempty"`
	Issuer                  string          `json:"issuer"`
	Audience                string          `json:"audience"`
	ActorClaim              string          `json:"actor_claim"`
	ActorDomain             string          `json:"actor_domain"`
	ClientID                string          `json:"client_id"`
	CLIToken                string          `json:"cli_token"`
	Scopes                  []string        `json:"scopes"`
	AnonymousReads          bool            `json:"anonymous_reads"`
	BoardOrigin             string          `json:"board_origin,omitempty"`
	BoardClientID           string          `json:"board_client_id,omitempty"`
	BoardAutoSignIn         bool            `json:"board_auto_sign_in,omitempty"`
	RequireEmailVerified    bool            `json:"require_email_verified,omitempty"`
	BoardSignInTimeout      json.RawMessage `json:"board_sign_in_timeout,omitempty"`
	TrustedProxies          []string        `json:"trusted_proxies,omitempty"`
	BoardDurableSessions    bool            `json:"board_durable_sessions,omitempty"`
	BoardSessionMaxLifetime json.RawMessage `json:"board_session_max_lifetime,omitempty"`
	boardSignInDuration     time.Duration
	boardSessionLifetime    time.Duration
	trustedProxyPrefixes    []netip.Prefix
}

func (a *Auth) BoardSignInDuration() time.Duration { return a.boardSignInDuration }

func (a *Auth) TrustedProxyPrefixes() []netip.Prefix { return a.trustedProxyPrefixes }

func (a *Auth) BoardSessionLifetime() time.Duration { return a.boardSessionLifetime }

func (a *Auth) Validate() error {
	issues := &validation.Issues{}
	a.Check(issues)
	return issues.First()
}

func (a *Auth) Check(issues *validation.Issues) {
	add := func(field string, err error, safe ...string) bool {
		return issues.Add("auth."+field, err, safe...)
	}
	if !oidc.ValidIssuer(a.Issuer) {
		if add("issuer", fmt.Errorf("auth requires a valid HTTPS issuer (HTTP allowed on loopback)")) {
			return
		}
	}
	for _, field := range []struct{ name, value string }{{"audience", a.Audience}, {"actor_claim", a.ActorClaim}} {
		if strings.TrimSpace(field.value) == "" && add(field.name, fmt.Errorf("auth requires audience and actor_claim"), "must not be blank") {
			return
		}
	}
	if a.BoardSignIn != "" && a.BoardSignIn != "anyone" && a.BoardSignIn != "roles" && add("board_sign_in", fmt.Errorf("auth board_sign_in must be anyone or roles")) {
		return
	}
	if a.BoardSignIn != "" && a.BoardOrigin == "" && add("board_sign_in", fmt.Errorf("auth board_sign_in requires board_origin")) {
		return
	}
	if a.BoardOrigin != "" {
		if strings.TrimSpace(a.ClientID) == "" && a.BoardClientID == "" && add("client_id", fmt.Errorf("auth board_origin requires client_id")) {
			return
		}
		if add("board_origin", validateBoardOrigin(a.BoardOrigin)) {
			return
		}
	}
	a.boardSignInDuration = 15 * time.Minute
	if a.BoardSignInTimeout != nil {
		if a.BoardOrigin == "" && add("board_sign_in_timeout", fmt.Errorf("auth board_sign_in_timeout requires board_origin")) {
			return
		}
		var text string
		decodeErr := json.Unmarshal(a.BoardSignInTimeout, &text)
		duration, err := time.ParseDuration(text)
		if decodeErr != nil || err != nil || duration < time.Minute || duration > time.Hour || duration%time.Second != 0 {
			if add("board_sign_in_timeout", fmt.Errorf("auth board_sign_in_timeout must be a whole-second duration from 1m to 1h")) {
				return
			}
		} else {
			a.boardSignInDuration = duration
		}
	}
	a.boardSessionLifetime = 0
	if a.BoardDurableSessions {
		if a.BoardOrigin == "" && add("board_durable_sessions", fmt.Errorf("auth board_durable_sessions requires board_origin")) {
			return
		}
		a.boardSessionLifetime = 24 * time.Hour
	}
	if a.BoardSessionMaxLifetime != nil {
		if !a.BoardDurableSessions && add("board_session_max_lifetime", fmt.Errorf("auth board_session_max_lifetime requires board_durable_sessions: true")) {
			return
		}
		var text string
		decodeErr := json.Unmarshal(a.BoardSessionMaxLifetime, &text)
		duration, err := time.ParseDuration(text)
		if decodeErr != nil || err != nil || duration < time.Minute || duration > 720*time.Hour || duration%time.Second != 0 {
			if add("board_session_max_lifetime", fmt.Errorf("auth board_session_max_lifetime must be a whole-second duration from 1m to 720h")) {
				return
			}
		} else if a.BoardDurableSessions {
			a.boardSessionLifetime = duration
		}
	}
	if len(a.TrustedProxies) > 0 && a.BoardOrigin == "" && add("trusted_proxies", fmt.Errorf("auth trusted_proxies requires board_origin")) {
		return
	}
	var prefixes []netip.Prefix
	seen := make(map[netip.Prefix]bool)
	for index, value := range a.TrustedProxies {
		field := validation.Path("trusted_proxies", index)
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			if add(field, fmt.Errorf("auth trusted_proxies entry %q must be a CIDR network without host bits or IPv4-mapped IPv6", value), "must be a CIDR network without host bits or IPv4-mapped IPv6") {
				return
			}
			continue
		}
		if seen[prefix] && add(field, fmt.Errorf("auth trusted_proxies contains duplicate network %q", value), "duplicate network") {
			return
		}
		seen[prefix] = true
		prefixes = append(prefixes, prefix)
	}
	a.trustedProxyPrefixes = prefixes
	if strings.ContainsAny(a.ActorDomain, "@/\\:?#") || strings.ContainsFunc(a.ActorDomain, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		if add("actor_domain", fmt.Errorf("auth actor_domain must be a bare domain")) {
			return
		}
	}
	if a.CLIToken == "" {
		a.CLIToken = "access_token"
	}
	if a.CLIToken != "access_token" && a.CLIToken != "id_token" && add("cli_token", fmt.Errorf("auth cli_token must be access_token or id_token")) {
		return
	}
	if a.Scopes == nil {
		a.Scopes = []string{"openid", "profile", "email", "offline_access"}
	}
	if len(a.Scopes) == 0 && add("scopes", fmt.Errorf("auth scopes cannot be empty")) {
		return
	}
	for index, scope := range a.Scopes {
		if scope == "" || strings.ContainsFunc(scope, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) {
			if add(validation.Path("scopes", index), fmt.Errorf("invalid auth scope")) {
				return
			}
		}
	}
	if a.CLISignIn != "" && a.CLISignIn != "device" && a.CLISignIn != "code" && add("cli_sign_in", fmt.Errorf("auth cli_sign_in must be device or code")) {
		return
	}
	if (a.CLISignIn != "" || a.CLICodeClientID != "") && strings.TrimSpace(a.ClientID) == "" && add("client_id", fmt.Errorf("auth CLI sign-in settings require client_id")) {
		return
	}
	if a.CLISignIn == "device" && a.CLICodeClientID != "" && add("cli_code_client_id", fmt.Errorf("auth cli_code_client_id cannot be used with cli_sign_in device")) {
		return
	}
	if (a.CLISignIn == "code" || a.CLICodeClientID != "") && !slices.Contains(a.Scopes, "openid") && add("scopes", fmt.Errorf("auth CLI code sign-in requires the openid scope")) {
		return
	}
	if a.CLICodeClientID != "" {
		if strings.ContainsFunc(a.CLICodeClientID, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) && add("cli_code_client_id", fmt.Errorf("auth cli_code_client_id must not contain spaces or control characters")) {
			return
		}
		if a.CLICodeClientID == a.BoardClientID && add("cli_code_client_id", fmt.Errorf("auth cli_code_client_id must differ from board_client_id")) {
			return
		}
	}
	if _, err := oidc.ResolveIDPHintParam(a.Issuer, a.IDPHint, a.IDPHintParam); err != nil {
		field := "idp_hint_param"
		if strings.TrimSpace(a.IDPHint) == "" && a.IDPHint != "" || strings.ContainsFunc(a.IDPHint, unicode.IsControl) {
			field = "idp_hint"
		}
		if add(field, err) {
			return
		}
	}
	if a.BoardClientID != "" {
		switch {
		case strings.TrimSpace(a.BoardClientID) != a.BoardClientID || strings.ContainsFunc(a.BoardClientID, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
			if add("board_client_id", fmt.Errorf("auth board_client_id must not contain spaces or control characters")) {
				return
			}
		case a.BoardOrigin == "":
			if add("board_client_id", fmt.Errorf("auth board_client_id requires board_origin")) {
				return
			}
		case !slices.Contains(a.Scopes, "openid"):
			if add("board_client_id", fmt.Errorf("auth board_client_id requires the openid scope")) {
				return
			}
		case a.BoardClientID == a.Audience:
			if add("board_client_id", fmt.Errorf("auth board_client_id must differ from audience")) {
				return
			}
		case a.BoardClientID == a.ClientID:
			if add("board_client_id", fmt.Errorf("auth board_client_id must differ from client_id")) {
				return
			}
		}
	}
	if a.BoardAutoSignIn && a.BoardClientID == "" && add("board_auto_sign_in", fmt.Errorf("auth board_auto_sign_in requires board_client_id")) {
		return
	}
}

func validateBoardOrigin(value string) error {
	origin, err := url.Parse(value)
	if err != nil || !oidc.SecureURL(value) || value != origin.Scheme+"://"+origin.Host {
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
	return nil
}
