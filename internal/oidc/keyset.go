package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"math/big"
	"sync"
	"time"
)

type KeySet struct {
	Issuer            string
	Now               func() time.Time
	mu                sync.Mutex
	uri               string
	keys              []key
	loaded, attempted time.Time
	unknownRefresh    time.Time
}

type key struct {
	id, alg string
	public  any
}

func (s *KeySet) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *KeySet) Warm(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refresh(ctx, s.now())
}

func (s *KeySet) refresh(ctx context.Context, now time.Time) error {
	s.attempted = now
	if s.uri == "" {
		d, err := Discover(ctx, s.Issuer)
		if err != nil {
			return err
		}
		s.uri = d.JWKS
	}
	var result struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := exchange(ctx, s.uri, nil, &result); err != nil {
		return err
	}
	var keys []key
	for _, raw := range result.Keys {
		var k struct {
			Kid string `json:"kid"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		}
		if json.Unmarshal(raw, &k) != nil || k.Use != "" && k.Use != "sig" {
			continue
		}
		switch {
		case k.Kty == "RSA" && (k.Alg == "" || k.Alg == "RS256"):
			n, ne := encoding.DecodeString(k.N)
			e, ee := encoding.DecodeString(k.E)
			mod, exp := new(big.Int).SetBytes(n), new(big.Int).SetBytes(e)
			if ne == nil && ee == nil && mod.BitLen() >= 2048 && mod.BitLen() <= 8192 && mod.Bit(0) == 1 && exp.BitLen() <= 31 && exp.Int64() >= 3 && exp.Bit(0) == 1 {
				keys = append(keys, key{k.Kid, "RS256", &rsa.PublicKey{N: mod, E: int(exp.Int64())}})
			}
		case k.Kty == "EC" && k.Crv == "P-256" && (k.Alg == "" || k.Alg == "ES256"):
			x, xe := encoding.DecodeString(k.X)
			y, ye := encoding.DecodeString(k.Y)
			px, py := new(big.Int).SetBytes(x), new(big.Int).SetBytes(y)
			curve := elliptic.P256()
			if xe == nil && ye == nil && len(x) == 32 && len(y) == 32 && curve.IsOnCurve(px, py) {
				keys = append(keys, key{k.Kid, "ES256", &ecdsa.PublicKey{Curve: curve, X: px, Y: py}})
			}
		}
	}
	if len(keys) == 0 {
		return errors.New("issuer has no usable signing keys")
	}
	s.keys, s.loaded = keys, now
	return nil
}

func (s *KeySet) find(id, alg string) (any, bool) {
	var found any
	for _, k := range s.keys {
		if id != "" && id != k.id || alg != k.alg {
			continue
		}
		if found != nil {
			return nil, false
		}
		found = k.public
	}
	return found, found != nil
}

func (s *KeySet) lookup(ctx context.Context, id, alg string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	refreshed := false
	if s.loaded.IsZero() || now.Sub(s.loaded) >= time.Hour {
		if !s.attempted.IsZero() && now.Sub(s.attempted) < 10*time.Second || s.refresh(ctx, now) != nil {
			return nil, ErrUnavailable
		}
		refreshed = true
	}
	if k, ok := s.find(id, alg); ok {
		return k, nil
	}
	if id != "" && (s.unknownRefresh.IsZero() || now.Sub(s.unknownRefresh) >= 30*time.Second) {
		s.unknownRefresh = now
		if refreshed {
			return nil, errors.New("unknown key")
		}
		if s.refresh(ctx, now) != nil {
			return nil, ErrUnavailable
		}
		if k, ok := s.find(id, alg); ok {
			return k, nil
		}
	}
	return nil, errors.New("unknown key")
}
