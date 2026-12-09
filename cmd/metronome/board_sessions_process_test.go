//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

const boardProcessOrigin = "http://127.0.0.1:9"

var (
	boardProcessKey     = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	boardProcessRotated = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
)

// boardIssuer is a fake OIDC issuer that completes every device sign-in for the owner after one poll.
func boardIssuer(t *testing.T) *oidctest.Issuer {
	t.Helper()
	issuer := oidctest.New(t)
	issuer.Device = func(url.Values) map[string]any {
		return map[string]any{"device_code": "example-device", "user_code": "EXAMPLE", "verification_uri": issuer.URL + "/verify",
			"expires_in": 600, "interval": 1}
	}
	issuer.Token = func(url.Values) map[string]any {
		return map[string]any{"access_token": oidctest.Sign(t, "RS256", "first", map[string]any{"iss": issuer.URL, "aud": "metronome",
			"sub": "owner-sub", "preferred_username": "owner", "exp": time.Now().Add(time.Hour).Unix()}), "refresh_token": "example-refresh-never-kept"}
	}
	return issuer
}

func writeBoardConfig(t *testing.T, path, issuer string, durable bool, intake string) {
	t.Helper()
	stream := map[string]any{"name": "default", "owners": []string{"owner"}}
	var commands []map[string]any
	if intake != "" {
		commands = append(commands, map[string]any{"name": "probe", "kind": "intake", "command": probeCommand("intake", intake)})
	}
	auth := map[string]any{"issuer": issuer, "audience": "metronome", "actor_claim": "preferred_username", "client_id": "board",
		"board_origin": boardProcessOrigin}
	if durable {
		auth["board_durable_sessions"] = true
	}
	data, err := json.Marshal(map[string]any{"version": 1, "actor": "owner", "operators": []string{"owner"}, "auth": auth,
		"commands": commands, "workstreams": []map[string]any{stream}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// probeChildEnvironment starts the registered intake probe and checks that neither it nor the scrubbed
// serve process holds the board session key.
func (child *boardChild) probeChildEnvironment(t *testing.T, path string, secrets ...string) {
	t.Helper()
	bearer := oidctest.Sign(t, "RS256", "first", map[string]any{"iss": child.issuer, "aud": "metronome", "sub": "owner-sub",
		"preferred_username": "owner", "exp": time.Now().Add(time.Hour).Unix()})
	client := api.Client{BaseURL: child.url, Actor: "owner", HTTP: &http.Client{Timeout: 5 * time.Second},
		Token: func(context.Context) (string, error) { return bearer, nil }}
	postServeFixture(t, client, "/v1/workstreams/default/sources", flow.SourceSpec{Name: "registered", Command: "probe", Every: "1h"})
	probe := child.probe(t, path)
	for label, environ := range map[string]string{"intake child": strings.Join(probe.Own, "\x00"), "serve process": probe.Parent} {
		// On macOS the serve process's environment is read with ps, which also prints its arguments.
		if strings.Contains(environ, "METRONOME_BOARD_SESSION_KEY=") || strings.Contains(environ, "METRONOME_BOARD_SESSION_KEY_FILE=") {
			t.Fatalf("%s environment sets a board session key variable", label)
		}
		for _, secret := range secrets {
			if strings.Contains(environ, secret) {
				t.Fatalf("%s environment holds the board session key or its path", label)
			}
		}
	}
}

type boardChild struct {
	*secretsProcess
	url, issuer string
}

func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func startBoardChild(t *testing.T, bin, dir, issuer string, env []string, args ...string) *boardChild {
	t.Helper()
	addr := freeAddress(t)
	cmd := exec.Command(bin, append([]string{"serve", "--addr", addr, "--tick", "1h"}, args...)...)
	cmd.Dir, cmd.Env = dir, append(serveTestEnv(dir), env...)
	return &boardChild{startSecretsProcess(t, cmd), "http://" + addr, issuer}
}

func (child *boardChild) waitState(t *testing.T, state string) {
	t.Helper()
	child.until(t, "readiness "+state, func(context.Context) bool {
		_, got := probeState(child.url)
		return got == state
	})
}

func (child *boardChild) post(t *testing.T, path string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, child.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", boardProcessOrigin)
	request.Header.Set("X-Metronome-Board", "1")
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response
}

func namedCookie(response *http.Response, name string) *http.Cookie {
	for _, cookie := range response.Cookies() {
		if cookie.Name == name && cookie.Value != "" {
			return cookie
		}
	}
	return nil
}

func (child *boardChild) signIn(t *testing.T) *http.Cookie {
	t.Helper()
	started := child.post(t, "/v1/session/start")
	pending := namedCookie(started, "metronome-pending")
	if started.StatusCode != http.StatusOK || pending == nil {
		t.Fatalf("device start: %d", started.StatusCode)
	}
	var session *http.Cookie
	child.until(t, "device sign-in", func(context.Context) bool {
		polled := child.post(t, "/v1/session/poll", pending)
		if polled.StatusCode == http.StatusAccepted {
			return false
		}
		if polled.StatusCode != http.StatusOK {
			t.Fatalf("device poll: %d", polled.StatusCode)
		}
		session = namedCookie(polled, "metronome-session")
		return true
	})
	if session == nil {
		t.Fatal("device sign-in set no session cookie")
	}
	return session
}

func (child *boardChild) whoami(t *testing.T, cookie *http.Cookie) (int, bool) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, child.url+"/v1/whoami", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(cookie)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var who struct {
		Actor   string `json:"actor"`
		Session bool   `json:"session"`
	}
	_ = json.NewDecoder(response.Body).Decode(&who)
	cleared := false
	for _, set := range response.Cookies() {
		cleared = cleared || set.Name == "metronome-session" && set.MaxAge < 0
	}
	if response.StatusCode == http.StatusOK && (who.Actor != "owner" || !who.Session) {
		t.Fatalf("whoami: %+v", who)
	}
	return response.StatusCode, cleared
}

func (child *boardChild) assertSession(t *testing.T, cookie *http.Cookie) {
	t.Helper()
	if status, _ := child.whoami(t, cookie); status != http.StatusOK {
		t.Fatalf("session refused: %d\n%s", status, &child.notes)
	}
}

func (child *boardChild) assertRevoked(t *testing.T, cookie *http.Cookie) {
	t.Helper()
	if status, cleared := child.whoami(t, cookie); status != http.StatusUnauthorized || !cleared {
		t.Fatalf("session not ended: %d, cleared=%t", status, cleared)
	}
}

func (child *boardChild) stopBoard(t *testing.T) {
	t.Helper()
	child.stop(t, false)
	for _, leak := range []string{boardProcessKey, boardProcessRotated, "example-refresh-never-kept"} {
		if strings.Contains(child.out.String()+child.notes.String(), leak) {
			t.Fatal("serve output contains a session secret")
		}
	}
}

func boardKeyFile(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "board-session-key")
	if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sqliteBoardRow(t *testing.T, db string, cookie *http.Cookie) bool {
	t.Helper()
	sqlite, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	_, found, err := sqlite.GetBoardSession(t.Context(), sha256.Sum256([]byte(cookie.Value)))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestServeDurableBoardSessionsSQLite(t *testing.T) {
	bin := buildSecretsTestBinary(t)
	issuer := boardIssuer(t)
	dir := t.TempDir()
	db, config, probe := filepath.Join(dir, "metronome.db"), filepath.Join(dir, "instance.json"), filepath.Join(dir, "intake.json")
	writeBoardConfig(t, config, issuer.URL, true, probe)
	keyFile := boardKeyFile(t, boardProcessKey)
	args := []string{"--config", config, "--db", db}

	first := startBoardChild(t, bin, dir, issuer.URL, []string{"METRONOME_BOARD_SESSION_KEY_FILE=" + keyFile}, args...)
	first.ready(t)
	cookie := first.signIn(t)
	first.assertSession(t, cookie)
	first.probeChildEnvironment(t, probe, boardProcessKey, keyFile)
	first.stopBoard(t)
	if !sqliteBoardRow(t, db, cookie) {
		t.Fatal("durable session was not stored")
	}

	restarted := startBoardChild(t, bin, dir, issuer.URL, []string{"METRONOME_BOARD_SESSION_KEY=" + boardProcessKey}, args...)
	restarted.ready(t)
	restarted.assertSession(t, cookie)
	restarted.stopBoard(t)

	rotated := startBoardChild(t, bin, dir, issuer.URL, []string{"METRONOME_BOARD_SESSION_KEY=" + boardProcessRotated}, args...)
	rotated.ready(t)
	rotated.assertRevoked(t, cookie)
	fresh := rotated.signIn(t)
	rotated.stopBoard(t)
	if sqliteBoardRow(t, db, cookie) || !sqliteBoardRow(t, db, fresh) {
		t.Fatal("key rotation kept the old row or lost the new one")
	}

	writeBoardConfig(t, config, issuer.URL, false, "")
	off := startBoardChild(t, bin, dir, issuer.URL, []string{"METRONOME_BOARD_SESSION_KEY=" + boardProcessRotated}, args...)
	off.ready(t)
	off.assertRevoked(t, fresh)
	off.stopBoard(t)
	if sqliteBoardRow(t, db, fresh) {
		t.Fatal("turning durable sessions off kept stored rows")
	}
}

func TestServeBoardSessionKeyDelivery(t *testing.T) {
	bin := buildSecretsTestBinary(t)
	issuer := boardIssuer(t)
	t.Run("malformed key file", func(t *testing.T) {
		dir := t.TempDir()
		config := filepath.Join(dir, "instance.json")
		writeBoardConfig(t, config, issuer.URL, true, "")
		const malformed = "example-malformed-board-session-key"
		keyFile := boardKeyFile(t, malformed)
		for _, command := range [][]string{
			{"serve", "--config", config, "--db", filepath.Join(dir, "metronome.db"), "--addr", freeAddress(t)},
			{"config", "check", config},
		} {
			cmd := exec.Command(bin, command...)
			cmd.Dir, cmd.Env = dir, append(serveTestEnv(dir), "METRONOME_BOARD_SESSION_KEY_FILE="+keyFile)
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "METRONOME_BOARD_SESSION_KEY must be 32 bytes") {
				t.Fatalf("%s accepted a malformed key: %v %s", command[0], err, output)
			}
			if strings.Contains(string(output), malformed) || strings.Contains(string(output), keyFile) {
				t.Fatalf("%s printed the key file or its path: %s", command[0], output)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "metronome.db")); !os.IsNotExist(err) {
			t.Fatalf("serve reached the database: %v", err)
		}
	})
	t.Run("secret file skips the native key file", func(t *testing.T) {
		dir := t.TempDir()
		config, probe := filepath.Join(dir, "instance.json"), filepath.Join(dir, "intake.json")
		writeBoardConfig(t, config, issuer.URL, true, probe)
		keyFile := boardKeyFile(t, boardProcessKey)
		child := startBoardChild(t, bin, dir, issuer.URL, []string{"METRONOME_BOARD_SESSION_KEY_FILE=" + keyFile},
			"--config", config, "--db", filepath.Join(dir, "metronome.db"), "--secret-files-only", "--secret-file", "METRONOME_BOARD_SESSION_KEY")
		child.ready(t)
		cookie := child.signIn(t)
		child.assertSession(t, cookie)
		child.probeChildEnvironment(t, probe, boardProcessKey, keyFile)
		child.stopBoard(t)
	})
}

func postgresBoardRows(t *testing.T, dsn string) int {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal("connect PostgreSQL observer")
	}
	defer conn.Close(context.Background())
	var count int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM board_sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestServeDurableBoardSessionsPostgres(t *testing.T) {
	_ = pgtest.URL(t)
	bin := buildSecretsTestBinary(t)
	issuer := boardIssuer(t)
	dsn := pgtest.URL(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "instance.json")
	writeBoardConfig(t, config, issuer.URL, true, "")
	env := []string{"METRONOME_DB=" + dsn, "METRONOME_BOARD_SESSION_KEY=" + boardProcessKey}
	args := []string{"--config", config, "--db-env", "METRONOME_DB", "--drain-delay", "100ms"}

	first := startBoardChild(t, bin, dir, issuer.URL, env, args...)
	first.ready(t)
	cookie := first.signIn(t)
	first.stopBoard(t)
	if postgresBoardRows(t, dsn) != 1 {
		t.Fatal("durable session was not stored")
	}

	restarted := startBoardChild(t, bin, dir, issuer.URL, env, args...)
	restarted.ready(t)
	restarted.assertSession(t, cookie)
	standby := startBoardChild(t, bin, dir, issuer.URL, env, append(args, "--standby")...)
	standby.waitState(t, "standby")
	handed := restarted.signIn(t)
	restarted.stopBoard(t)
	standby.waitState(t, "ready")
	standby.assertSession(t, cookie)
	standby.assertSession(t, handed)
	standby.stopBoard(t)

	writeBoardConfig(t, config, issuer.URL, false, "")
	off := startBoardChild(t, bin, dir, issuer.URL, env, args...)
	off.ready(t)
	off.assertRevoked(t, cookie)
	off.stopBoard(t)
	if rows := postgresBoardRows(t, dsn); rows != 0 {
		t.Fatalf("turning durable sessions off kept %d rows", rows)
	}
}
