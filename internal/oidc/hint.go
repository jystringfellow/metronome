package oidc

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
)

// IsKeycloakIssuer recognizes the realm suffix used by Keycloak issuer URLs.
func IsKeycloakIssuer(issuer string) bool {
	u, err := url.Parse(issuer)
	if err != nil || !ValidIssuer(issuer) {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(u.Path, "/"), "/")
	return len(parts) >= 3 && parts[len(parts)-2] == "realms" && parts[len(parts)-1] != ""
}

// ResolveIDPHintParam validates optional hint configuration and resolves the issuer default.
// Diagnostics deliberately omit configuration values.
func ResolveIDPHintParam(issuer, hint, param string) (string, error) {
	if hint == "" {
		if param != "" {
			return "", errors.New("auth idp_hint_param requires idp_hint")
		}
		return "", nil
	}
	if strings.TrimSpace(hint) == "" || strings.ContainsFunc(hint, unicode.IsControl) {
		return "", errors.New("auth idp_hint must not be blank or contain control characters")
	}
	if param == "" && IsKeycloakIssuer(issuer) {
		param = "kc_idp_hint"
	}
	if param == "" {
		return "", errors.New("auth idp_hint requires idp_hint_param for this issuer")
	}
	if strings.ContainsFunc(param, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.')
	}) {
		return "", errors.New("auth idp_hint_param must be a query parameter name")
	}
	switch strings.ToLower(param) {
	case "response_type", "response_mode", "client_id", "redirect_uri", "scope", "state", "nonce", "code_challenge", "code_challenge_method", "prompt", "code_verifier", "client_secret":
		return "", errors.New("auth idp_hint_param must not be a reserved OAuth parameter")
	}
	return param, nil
}
