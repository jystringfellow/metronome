package cli

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/validation"
)

var validBoardSessionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), api.BoardSessionKeySize))

const malformedBoardSessionKey = "example-malformed-session-key-material"

func durableBoardConfig(durable bool) string {
	fields := ""
	if durable {
		fields = `,"board_durable_sessions":true`
	}
	return checkFixture(`"operators":["example"],"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email",` +
		`"client_id":"board","board_origin":"https://board.example.com"` + fields + `}`)
}

func clearBoardSessionKeyEnv(t *testing.T) {
	t.Helper()
	clearCheckApp(t)
	clearSecretTestEnv(t)
	unsetSecretTestEnv(t, boardSessionKeyEnv)
	unsetSecretTestEnv(t, boardSessionKeyEnv+"_FILE")
	t.Setenv("USER", "example")
}

func boardSessionKeyFile(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session-key-fixture")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBoardSessionKeyStartup(t *testing.T) {
	for _, test := range []struct {
		name    string
		durable bool
		key     string
		file    string
		flags   []string
		refusal string
	}{
		{name: "missing", durable: true, refusal: "auth.board_durable_sessions requires METRONOME_BOARD_SESSION_KEY or METRONOME_BOARD_SESSION_KEY_FILE"},
		{name: "blank", durable: true, key: " \n", refusal: "auth.board_durable_sessions requires"},
		{name: "malformed direct", durable: true, key: malformedBoardSessionKey, refusal: "METRONOME_BOARD_SESSION_KEY must be 32 bytes encoded as standard base64"},
		{name: "short direct", durable: true, key: base64.StdEncoding.EncodeToString(make([]byte, 16)), refusal: "must be 32 bytes"},
		{name: "malformed file", durable: true, file: malformedBoardSessionKey + "\n", refusal: "METRONOME_BOARD_SESSION_KEY must be 32 bytes encoded as standard base64"},
		{name: "unreadable file", durable: true, file: "missing", refusal: "cannot read METRONOME_BOARD_SESSION_KEY_FILE"},
		{name: "both", durable: true, key: validBoardSessionKey, file: validBoardSessionKey, refusal: "give exactly one of METRONOME_BOARD_SESSION_KEY or METRONOME_BOARD_SESSION_KEY_FILE"},
		{name: "both while off", key: validBoardSessionKey, file: validBoardSessionKey, refusal: "give exactly one of"},
		{name: "files only refuses direct", durable: true, key: validBoardSessionKey, flags: []string{"--secret-files-only"}, refusal: "--secret-files-only refuses environment variable METRONOME_BOARD_SESSION_KEY"},
		{name: "secret file malformed", durable: true, file: malformedBoardSessionKey, flags: []string{"--secret-file", boardSessionKeyEnv}, refusal: "must be 32 bytes"},
		{name: "secret file with direct", durable: true, key: validBoardSessionKey, file: validBoardSessionKey, flags: []string{"--secret-file", boardSessionKeyEnv}, refusal: "also set directly"},
		{name: "direct", durable: true, key: validBoardSessionKey},
		{name: "native file", durable: true, file: validBoardSessionKey + "\n"},
		{name: "native file, files only", durable: true, file: validBoardSessionKey, flags: []string{"--secret-files-only"}},
		{name: "secret file", durable: true, file: validBoardSessionKey, flags: []string{"--secret-file", boardSessionKeyEnv}},
		{name: "secret file, files only", durable: true, file: validBoardSessionKey, flags: []string{"--secret-files-only", "--secret-file", boardSessionKeyEnv}},
		{name: "off", key: malformedBoardSessionKey},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearBoardSessionKeyEnv(t)
			path := writeCheckFile(t, durableBoardConfig(test.durable))
			secrets := []string{}
			if test.key != "" {
				t.Setenv(boardSessionKeyEnv, test.key)
				secrets = append(secrets, strings.TrimSpace(test.key))
			}
			if test.file != "" {
				keyPath := filepath.Join(t.TempDir(), "missing-session-key-fixture")
				if test.file != "missing" {
					keyPath = boardSessionKeyFile(t, test.file)
					secrets = append(secrets, strings.TrimSpace(test.file))
				}
				t.Setenv(boardSessionKeyEnv+"_FILE", keyPath)
				secrets = append(secrets, keyPath)
			}
			code, stdout, diagnostic := checkRun(t, path, test.flags...)
			if test.refusal == "" {
				if code != 0 || stdout != "configuration ok\n" {
					t.Fatalf("config check = %d: %s%s", code, stdout, diagnostic)
				}
			} else if code != 3 || !strings.Contains(diagnostic, test.refusal) {
				t.Fatalf("config check = %d, want %q: %s", code, test.refusal, diagnostic)
			}
			if test.refusal == "" {
				return
			}
			dir := t.TempDir()
			database := filepath.Join(dir, "metronome.db")
			var output bytes.Buffer
			args := append(append([]string{"serve"}, test.flags...), "--config", path, "--db", database, "--addr", "127.0.0.1:invalid")
			code = Run(t.Context(), args, &output, &output)
			if code != 2 || !strings.Contains(output.String(), test.refusal) {
				t.Fatalf("serve = %d, want %q: %s", code, test.refusal, &output)
			}
			if _, err := os.Stat(database); !os.IsNotExist(err) {
				t.Fatalf("serve reached the database: %v", err)
			}
			for _, secret := range secrets {
				if secret == "" || secret == validBoardSessionKey {
					continue
				}
				if strings.Contains(diagnostic, secret) || strings.Contains(output.String(), secret) {
					t.Fatalf("diagnostics leaked %q:\n%s\n%s", secret, diagnostic, &output)
				}
			}
		})
	}
}

func TestBoardSessionKeyRedactedBeforeValidation(t *testing.T) {
	clearBoardSessionKeyEnv(t)
	keyPath := boardSessionKeyFile(t, malformedBoardSessionKey)
	t.Setenv(boardSessionKeyEnv+"_FILE", keyPath)
	a := &app{}
	startup := &serveStartup{}
	key := a.loadBoardSessionKey(startup, &instance.Auth{BoardDurableSessions: true}, &validation.Issues{})
	if key != nil {
		t.Fatal("accepted a malformed key")
	}
	for _, secret := range []string{keyPath, malformedBoardSessionKey} {
		if !slices.Contains(startup.diagnosticSecrets, secret) || !slices.Contains(a.envSecrets, secret) {
			t.Fatalf("%q was not registered for redaction", secret)
		}
	}
	if got := a.redactWithSecrets("failed "+keyPath+" "+malformedBoardSessionKey, a.envSecrets); strings.Contains(got, keyPath) || strings.Contains(got, malformedBoardSessionKey) {
		t.Fatalf("redaction kept the key: %s", got)
	}
}

func TestBoardSessionKeyLeavesChildEnvironments(t *testing.T) {
	base := []string{"PATH=/usr/bin", boardSessionKeyEnv + "=" + validBoardSessionKey, boardSessionKeyEnv + "_FILE=/run/secrets/session-key", "EXAMPLE=kept"}
	for name, a := range map[string]*app{
		"no secret files": {},
		"secret files":    {fileSecrets: map[string]string{boardSessionKeyEnv: validBoardSessionKey, "EXAMPLE_FEED": "example-feed"}},
	} {
		t.Run(name, func(t *testing.T) {
			for label, env := range map[string][]string{"secretFileEnv": a.secretFileEnv(base), "withoutMetronomeCredentials": withoutMetronomeCredentials(slices.Clone(base))} {
				for _, entry := range env {
					if strings.HasPrefix(entry, boardSessionKeyEnv) || strings.Contains(entry, validBoardSessionKey) {
						t.Fatalf("%s kept %q", label, entry)
					}
				}
				if !slices.Contains(env, "EXAMPLE=kept") {
					t.Fatalf("%s dropped unrelated entries: %v", label, env)
				}
			}
		})
	}
}

func TestAttachBoardSessions(t *testing.T) {
	memory := store.NewMemory()
	row := store.BoardSession{Actor: "example", Expires: time.Now().Add(time.Hour), Envelope: []byte{1}}
	row.KeyHash[0] = 1
	if err := memory.InstallBoardSession(t.Context(), row, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	durable := &instance.Auth{BoardDurableSessions: true}
	if sessions, err := attachBoardSessions(t.Context(), api.NewService(), memory, durable, bytes.Repeat([]byte{1}, 32)); err != nil || sessions == nil {
		t.Fatalf("durable attach, which serve must run before svc.Ready so the first board request already uses the store: %v", err)
	}
	if _, found, _ := memory.GetBoardSession(t.Context(), row.KeyHash); !found {
		t.Fatal("durable attach deleted stored sessions")
	}
	for _, auth := range []*instance.Auth{nil, {}} {
		if sessions, err := attachBoardSessions(t.Context(), api.NewService(), memory, auth, nil); err != nil || sessions != nil {
			t.Fatalf("attach with durable sessions off: %v", err)
		}
		if _, found, _ := memory.GetBoardSession(t.Context(), row.KeyHash); found {
			t.Fatal("durable sessions off kept stored sessions")
		}
	}
}
