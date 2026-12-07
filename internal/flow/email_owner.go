package flow

import (
	"net/mail"
	"strings"
)

func NormaliseEmailOwner(owner string) string {
	if strings.Count(owner, "@") != 1 || strings.ContainsAny(owner, "\"\\") {
		return owner
	}
	parsed, err := mail.ParseAddress(owner)
	if err != nil || parsed.Name != "" || parsed.Address != owner {
		return owner
	}
	lower := []byte(owner)
	for i, c := range lower {
		if c >= 'A' && c <= 'Z' {
			lower[i] = c + ('a' - 'A')
		}
	}
	return string(lower)
}
