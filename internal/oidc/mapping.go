package oidc

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/identity"
)

type Identity struct {
	Actor   string `json:"actor"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type Mapping struct {
	Claim, Domain        string
	RequireEmailVerified bool
}

func (m Mapping) Identity(c Claims) (Identity, error) {
	if m.RequireEmailVerified && !bytes.Equal(bytes.TrimSpace(c["email_verified"]), []byte("true")) {
		return Identity{}, errors.New("email is not verified")
	}
	actor := identity.NormaliseEmailOwner(c.text(m.Claim))
	if m.Domain != "" {
		at := strings.LastIndexByte(actor, '@')
		if at < 0 || !strings.EqualFold(actor[at+1:], m.Domain) {
			return Identity{}, errors.New("actor domain mismatch")
		}
		actor = actor[:at]
	}
	if actor == "" || len(actor) > 256 || !utf8.ValidString(actor) || strings.TrimSpace(actor) != actor || strings.ContainsFunc(actor, unicode.IsControl) {
		return Identity{}, errors.New("invalid actor claim")
	}
	sub := c.text("sub")
	if sub == "" {
		return Identity{}, errors.New("missing subject")
	}
	return Identity{Actor: actor, Issuer: c.text("iss"), Subject: sub}, nil
}

type Authenticator interface {
	Authenticate(context.Context, string) (Identity, error)
}

type Issuers map[string]Verifier

func (i Issuers) Authenticate(ctx context.Context, raw string) (Identity, error) {
	parts, claims, err := parse(raw)
	if err != nil {
		return Identity{}, err
	}
	v, ok := i[claims.text("iss")]
	if !ok {
		return Identity{}, errors.New("wrong issuer")
	}
	verified, err := v.verify(ctx, parts, claims)
	if err != nil {
		return Identity{}, err
	}
	return v.Mapping.Identity(verified)
}
