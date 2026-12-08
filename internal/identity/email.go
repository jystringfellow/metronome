// Package identity provides shared identity spelling helpers.
package identity

import (
	"net/mail"
	"strings"
)

// IsBareEmail reports whether value is an unadorned email address, without rewriting it.
func IsBareEmail(value string) bool {
	if strings.Count(value, "@") != 1 || strings.ContainsAny(value, "\"\\") {
		return false
	}
	parsed, err := mail.ParseAddress(value)
	return err == nil && parsed.Name == "" && parsed.Address == value
}

// ASCIILower lowercases only ASCII letters, preserving all other bytes.
func ASCIILower(value string) string {
	lower := []byte(value)
	for i, c := range lower {
		if c >= 'A' && c <= 'Z' {
			lower[i] = c + ('a' - 'A')
		}
	}
	return string(lower)
}

// EqualASCIICase compares spellings without folding non-ASCII characters.
// It does not validate email syntax.
func EqualASCIICase(a, b string) bool {
	return ASCIILower(a) == ASCIILower(b)
}

// NormaliseEmailOwner lowercases ASCII letters in bare email-shaped owners only.
func NormaliseEmailOwner(owner string) string {
	if IsBareEmail(owner) {
		return ASCIILower(owner)
	}
	return owner
}
