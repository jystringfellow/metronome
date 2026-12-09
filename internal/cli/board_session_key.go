package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/validation"
)

const boardSessionKeyEnv = "METRONOME_BOARD_SESSION_KEY"

// loadBoardSessionKey reads the durable board session key from --secret-file METRONOME_BOARD_SESSION_KEY,
// METRONOME_BOARD_SESSION_KEY_FILE or METRONOME_BOARD_SESSION_KEY, in that order. A --secret-file key
// skips METRONOME_BOARD_SESSION_KEY_FILE, which then names the mounted file. Every raw value and file path
// is registered for redaction before the key is validated.
func (a *app) loadBoardSessionKey(startup *serveStartup, auth *instance.Auth, issues *validation.Issues) []byte {
	durable := auth != nil && auth.BoardDurableSessions
	record := func(value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		startup.diagnosticSecrets = append(startup.diagnosticSecrets, value)
		for _, form := range diagnosticSecretForms(value) {
			if !slices.Contains(a.envSecrets, form) {
				a.envSecrets = append(a.envSecrets, form)
			}
		}
		sortSecrets(a.envSecrets)
	}
	raw, field := "", boardSessionKeyEnv
	if delivered, ok := a.fileSecrets[boardSessionKeyEnv]; ok {
		raw, field = delivered, "--secret-file."+boardSessionKeyEnv
		record(raw)
	} else {
		direct, path := a.serveGetenv(boardSessionKeyEnv), a.serveGetenv(boardSessionKeyEnv+"_FILE")
		record(direct)
		record(path)
		if direct != "" && path != "" {
			issues.Add(boardSessionKeyEnv, fmt.Errorf("give exactly one of %s or %s_FILE", boardSessionKeyEnv, boardSessionKeyEnv))
			return nil
		}
		raw = direct
		if path != "" && durable {
			field = boardSessionKeyEnv + "_FILE"
			data, err := readBoardSessionKeyFile(path)
			if err != nil {
				issues.Add(field, fmt.Errorf("cannot read %s_FILE", boardSessionKeyEnv))
				return nil
			}
			raw = string(data)
			record(raw)
		}
	}
	if !durable {
		return nil
	}
	if strings.TrimSpace(raw) == "" {
		issues.Add(field, fmt.Errorf("auth.board_durable_sessions requires %s or %s_FILE", boardSessionKeyEnv, boardSessionKeyEnv))
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(key) != api.BoardSessionKeySize {
		issues.Add(field, fmt.Errorf("%s must be %d bytes encoded as standard base64", boardSessionKeyEnv, api.BoardSessionKeySize))
		return nil
	}
	return key
}

func readBoardSessionKeyFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSecretFile || bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("invalid key file")
	}
	return data, nil
}

// attachBoardSessions keeps board sessions in the store when durable sessions are on, and otherwise
// deletes any rows a durable run left behind.
func attachBoardSessions(ctx context.Context, svc *api.Service, st flow.Store, auth *instance.Auth, key []byte) (store.BoardSessionStore, error) {
	sessions, ok := st.(store.BoardSessionStore)
	durable := auth != nil && auth.BoardDurableSessions
	if !ok {
		if durable {
			return nil, fmt.Errorf("board sessions: store does not support durable sessions")
		}
		return nil, nil
	}
	if durable {
		if err := svc.DurableBoardSessions(sessions, key, auth.BoardSessionLifetime()); err != nil {
			return nil, fmt.Errorf("board sessions: %w", err)
		}
		return sessions, nil
	}
	if err := sessions.ClearBoardSessions(ctx); err != nil {
		return nil, fmt.Errorf("board sessions: %w", err)
	}
	return nil, nil
}
