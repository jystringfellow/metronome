package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	checkBase          = `{"version":1,"actor":"example"}`
	checkSlack         = `"auth":{"issuer":"https://example.com","audience":"board","actor_claim":"email","require_email_verified":true},"board_url":"https://example.com/board","slack":{"email_domains":["example.com"]}`
	checkNotion        = `"connectors":[{"name":"notion","kind":"notion","databases":["aabbccddeeff00112233445566778899"],"token_env":"EXAMPLE_CREDENTIAL"}]`
	checkNeutralNotion = `"connectors":[{"name":"notion","kind":"notion","databases":["aabbccddeeff00112233445566778899"],"token_env":"EXAMPLE_NOTION"}]`
	checkGitHub        = `"connectors":[{"name":"github","kind":"github","instance":"example","repos":["acme/app"],"projects":["acme/1"]}]`
)

func writeCheckFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkFixture(fields string) string { return `{"version":1,"actor":"example",` + fields + `}` }

func clearCheckApp(t *testing.T) {
	t.Helper()
	for _, name := range []string{"METRONOME_GITHUB_APP_ID", "METRONOME_GITHUB_APP_INSTALLATION_ID", appKeyEnv, appKeyEnv + "_FILE", "METRONOME_GITHUB_API_URL"} {
		unsetSecretTestEnv(t, name)
	}
}

func setCheckApp(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_GITHUB_APP_ID", "12345")
	t.Setenv(appKeyEnv, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
}

func checkRun(t *testing.T, path string, flags ...string) (int, string, string) {
	t.Helper()
	before := slices.Sorted(slices.Values(os.Environ()))
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), append(append([]string{"config", "check"}, flags...), path), &stdout, &stderr)
	if !slices.Equal(before, slices.Sorted(slices.Values(os.Environ()))) {
		t.Fatal("config check mutated the environment")
	}
	return code, stdout.String(), stderr.String()
}

func TestConfigCheckParity(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	t.Setenv("USER", "")
	t.Setenv("METRONOME_ACTOR", "")
	var outer, inner int
	oldStore, oldSQLite := serveOpenStore, openSQLite
	t.Cleanup(func() { serveOpenStore, openSQLite = oldStore, oldSQLite })
	serveOpenStore = func(ctx context.Context, db string) (eventStore, string, error) {
		outer++
		return oldStore(ctx, db)
	}
	openSQLite = func(context.Context, string) (*store.SQLite, error) {
		inner++
		return nil, errors.New("unexpected SQLite open")
	}
	for _, test := range []struct {
		name, body, serveMessage, checkPath string
		flags                               []string
		setup                               func(*testing.T)
		checkCode, storeCalls               int
		hidden                              string
		configPrefix                        bool
	}{
		{name: "dispatch token no App", body: checkFixture(`"commands":[{"name":"build","kind":"dispatch","command":["example"],"github_token":{"permissions":{"actions":"read"}}}]`), serveMessage: "github_token requires a GitHub App", checkPath: "commands.0.github_token"},
		{name: "file dispatch token no App", body: checkFixture(`"workstreams":[{"name":"example","dispatch":[{"name":"build","runner":"example","command":["example"],"github_token":{"permissions":{"contents":"read"}}}]}]`), serveMessage: "github_token requires a GitHub App", checkPath: "workstreams.0.dispatch.0.github_token"},
		{name: "dispatch token malformed App", body: checkFixture(`"commands":[{"name":"build","kind":"dispatch","command":["example"],"github_token":{"permissions":{"actions":"read"}}}]`), setup: func(t *testing.T) { t.Setenv("METRONOME_GITHUB_APP_ID", "123") }, serveMessage: "give exactly one", checkPath: "METRONOME_GITHUB_APP_PRIVATE_KEY"},
		{name: "db conflict", body: checkBase, flags: []string{"--db", "example.db", "--db-env", "METRONOME_DB"}, serveMessage: "mutually exclusive", checkPath: "--db-env"},
		{name: "db unset", body: checkBase, flags: []string{"--db-env", "METRONOME_DB"}, serveMessage: "unset or empty", checkPath: "--db-env"},
		{name: "db reserved Slack", body: checkBase, flags: []string{"--db-env", "METRONOME_SLACK_BOT_TOKEN"}, setup: func(t *testing.T) { t.Setenv("METRONOME_SLACK_BOT_TOKEN", "example-bot-token") }, serveMessage: "reserved --db-env", checkPath: "--db-env"},
		{name: "link template UTF-8", body: checkFixture(`"workstreams":[{"name":"team"},{"name":"default","dispatch":[{"name":"first","runner":"runner","command":["true"]},{"name":"build","runner":"runner","command":["true"],"link_template":"https://example.com/private-marker/` + "\xff" + `/{task}"}]}]`), serveMessage: "link_template must be valid UTF-8", checkPath: "workstreams.1.dispatch.1.link_template", hidden: "private-marker"},
		{name: "decode", body: `{"version":]`, serveMessage: "invalid character", checkPath: "<root>"},
		{name: "semantic", body: `{"version":9}`, serveMessage: "version must be 1", checkPath: "version"},
		{name: "actor", body: `{"version":1}`, serveMessage: "actor must not be empty", checkPath: "actor"},
		{name: "branding", body: checkFixture(`"branding":{"logo":"missing.svg"}`), serveMessage: `branding logo "missing.svg"`, checkPath: "branding.logo"},
		{name: "wiql", body: checkFixture(`"connectors":[{"name":"ado","kind":"ado","instance":"example","org":"https://example.com/acme","assignee":"example","projects":["app"],"wiql":{"ready":"/not-present/example.wiql"}}]`), serveMessage: "WIQL entry", checkPath: "connectors.0.wiql.ready"},
		{name: "app assignee", body: checkFixture(checkGitHub), setup: setCheckApp, serveMessage: "publishing requires assignee", checkPath: "connectors.0.assignee"},
		{name: "policy veto", body: checkFixture(`"connectors":[{"name":"fixture-value","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_AUTH"]}]`), setup: func(t *testing.T) { t.Setenv("EXAMPLE_AUTH", "fixture-value") }, serveMessage: "invalid or duplicate connector name", checkPath: "connectors.0.name"},
		{name: "policy veto with short Notion token", body: checkFixture(strings.TrimSuffix(checkNeutralNotion, "]") + `,{"name":"tiny","kind":"http","allowed_prefixes":["https://example.com/"]}]`), setup: func(t *testing.T) { t.Setenv("EXAMPLE_NOTION", "tiny") }, serveMessage: "invalid or duplicate connector name", checkPath: "connectors.1.name", hidden: "tiny"},
		{name: "policy veto with mounted Notion token", body: checkFixture(strings.TrimSuffix(checkNeutralNotion, "]") + `,{"name":"feed-opaque-key","kind":"http","allowed_prefixes":["https://example.com/"]}]`), flags: []string{"--secret-file", "EXAMPLE_NOTION"}, setup: func(t *testing.T) { writeSecretTestFile(t, "EXAMPLE_NOTION", "opaque-key") }, serveMessage: "invalid or duplicate connector name", checkPath: "connectors.1.name", hidden: "opaque-key"},
		{name: "merge approver defaults trailing hyphen", body: checkFixture(`"workstream_defaults":{"merge":{"approvers":["bad-"]}}`), serveMessage: "invalid GitHub login", checkPath: "workstream_defaults.merge.approvers.0"},
		{name: "merge approver workstream trailing hyphen", body: checkFixture(`"workstreams":[{"name":"team","merge":{"approvers":["bad-"]}}]`), serveMessage: "invalid GitHub login", checkPath: "workstreams.0.merge.approvers.0"},
		{name: "defaults", body: checkFixture(`"workstream_defaults":{"review":{"fix_command":"invalid"}}`), serveMessage: "workstream_defaults: invalid", checkPath: "workstream_defaults.review.fix_command"},
		{name: "folded workstreams", body: checkFixture(`"workſtreams":[{"name":"example","review":{"quiet_period":"bad"}}]`), serveMessage: "invalid review quiet_period", checkPath: "workstreams.0.review.quiet_period"},
		{name: "folded defaults", body: checkFixture(`"workſtream_defaults":{"review":{"trust":[]}}`), serveMessage: "empty review trust list", checkPath: "workstream_defaults.review.trust"},
		{name: "board admission invalid", body: checkFixture(`"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":"board","board_origin":"https://board.example.com","board_sign_in":"Anyone"}`), serveMessage: "board_sign_in must be anyone or roles", checkPath: "auth.board_sign_in"},
		{name: "board admission without origin", body: checkFixture(`"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","board_sign_in":"roles"}`), serveMessage: "board_sign_in requires board_origin", checkPath: "auth.board_sign_in"},
		{name: "creation policy", body: checkFixture(`"workstream_creation":"unknown"`), serveMessage: "workstream_creation must be anyone or operators", checkPath: "workstream_creation"},
		{name: "invalid collaborator", body: checkFixture(`"workstreams":[{"name":"default","collaborators":[" bad "]}]`), serveMessage: "invalid, duplicate or reserved collaborator identity", checkPath: "workstreams.0.collaborators.0", hidden: " bad "},
		{name: "fallback actor collaborator collision", body: `{"version":1,"workstreams":[{"name":"default","collaborators":["fallback-person"]}]}`, setup: func(t *testing.T) { t.Setenv("METRONOME_ACTOR", "fallback-person") }, serveMessage: "invalid, duplicate or reserved collaborator identity", checkPath: "workstreams.0.collaborators.0", hidden: "fallback-person", configPrefix: true},
		{name: "duplicate collaborator", body: checkFixture(`"workstreams":[{"name":"default","collaborators":["sam","sam"]}]`), serveMessage: "invalid, duplicate or reserved collaborator identity", checkPath: "workstreams.0.collaborators.1"},
		{name: "collaborator with HTTP token", body: checkFixture(`"workstreams":[{"name":"default","collaborators":["person-opaque-example"]}],"connectors":[{"name":"http","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_VALUE"]}]`), setup: func(t *testing.T) { t.Setenv("EXAMPLE_VALUE", "opaque-example") }, serveMessage: "collaborators: invalid collaborator identity", checkPath: "workstreams.0.collaborators.0", hidden: "opaque-example"},
		{name: "invalid member", body: checkFixture(`"workstreams":[{"name":"default","members":[" example-member "]}]`), serveMessage: "workstream 1 members: invalid or duplicate member identity", checkPath: "workstreams.0.members.0", hidden: "example-member"},
		{name: "duplicate member", body: checkFixture(`"workstreams":[{"name":"default","members":["example-member","example-member"]}]`), serveMessage: "workstream 1 members: invalid or duplicate member identity", checkPath: "workstreams.0.members.1", hidden: "example-member"},
		{name: "member with HTTP token", body: checkFixture(`"workstreams":[{"name":"default","members":["person-opaque-example"]}],"connectors":[{"name":"http","kind":"http","allowed_prefixes":["https://example.com/"],"token_envs":["EXAMPLE_VALUE"]}]`), setup: func(t *testing.T) { t.Setenv("EXAMPLE_VALUE", "opaque-example") }, serveMessage: "workstream 1 members: invalid member identity", checkPath: "workstreams.0.members.0", hidden: "opaque-example"},
		{name: "member with mounted Notion token", body: checkFixture(`"workstreams":[{"name":"default","members":["[redacted]"]}],` + checkNotion), flags: []string{"--secret-file", "EXAMPLE_CREDENTIAL"}, setup: func(t *testing.T) { writeSecretTestFile(t, "EXAMPLE_CREDENTIAL", "[redacted]") }, serveMessage: "workstream 1 members: invalid member identity", checkPath: "workstreams.0.members.0", hidden: "[redacted]"},
		{name: "Slack", body: checkFixture(checkSlack), serveMessage: "slack requires METRONOME_SLACK_BOT_TOKEN", checkPath: "slack.METRONOME_SLACK_BOT_TOKEN"},
		{name: "Notion DB collision", body: checkFixture(checkNotion), flags: []string{"--db-env", "EXAMPLE_CREDENTIAL"}, setup: func(t *testing.T) { t.Setenv("EXAMPLE_CREDENTIAL", "example-neutral-value") }, serveMessage: "cannot also be used by --db-env", checkPath: "--db-env"},
		{name: "secret file", body: checkBase, flags: []string{"--secret-file", "PATH"}, serveMessage: "invalid --secret-file name", checkPath: "--secret-file.0"},
		{name: "files-only", body: checkBase, flags: []string{"--secret-files-only"}, setup: func(t *testing.T) { t.Setenv("EXAMPLE_TOKEN", "example-private-value") }, serveMessage: "--secret-files-only refuses", checkPath: "--secret-files-only.EXAMPLE_TOKEN"},
		{name: "board client without origin", body: checkFixture(`"auth":{"issuer":"https://example.com","audience":"metronome","actor_claim":"email","client_id":"cli","board_client_id":"board-web"}`), serveMessage: "board_client_id requires board_origin", checkPath: "auth.board_client_id"},
		{name: "board client without openid", body: checkFixture(`"auth":{"issuer":"https://example.com","audience":"metronome","actor_claim":"email","board_client_id":"board-web","board_origin":"https://board.example.com","scopes":["email"]}`), serveMessage: "requires the openid scope", checkPath: "auth.board_client_id"},
		{name: "board client equals audience", body: checkFixture(`"auth":{"issuer":"https://example.com","audience":"metronome","actor_claim":"email","board_client_id":"metronome","board_origin":"https://board.example.com"}`), serveMessage: "must differ from audience", checkPath: "auth.board_client_id"},
		{name: "board client equals client_id", body: checkFixture(`"auth":{"issuer":"https://example.com","audience":"metronome","actor_claim":"email","client_id":"board-web","board_client_id":"board-web","board_origin":"https://board.example.com"}`), serveMessage: "must differ from client_id", checkPath: "auth.board_client_id"},
		{name: "board auto sign-in without client", body: checkFixture(`"auth":{"issuer":"https://example.com","audience":"metronome","actor_claim":"email","client_id":"cli","board_origin":"https://board.example.com","board_auto_sign_in":true}`), serveMessage: "board_auto_sign_in requires board_client_id", checkPath: "auth.board_auto_sign_in"},
		{name: "auth override", body: checkBase, flags: []string{"--auth-issuer", "invalid"}, serveMessage: "valid HTTPS issuer", checkPath: "auth.issuer"},
		{name: "missing target", serveMessage: "no such file", checkPath: "<root>", checkCode: 1},
		{name: "sqlite flag", body: checkBase, flags: []string{"--db", "host=example.com"}, serveMessage: "expected an SQLite file path", checkPath: "--db", storeCalls: 1},
		{name: "sqlite env", body: checkBase, flags: []string{"--db-env", "METRONOME_DB"}, setup: func(t *testing.T) { t.Setenv("METRONOME_DB", "host=example.com") }, serveMessage: "expected an SQLite file path", checkPath: "--db-env", storeCalls: 1},
		{name: "mixed", body: checkFixture(`"branding":{"logo":"missing.svg"}`), flags: []string{"--db", "host=example.com"}, serveMessage: `branding logo "missing.svg"`, checkPath: "--db"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.setup != nil {
				test.setup(t)
			}
			path := filepath.Join(t.TempDir(), "missing.json")
			if test.body != "" {
				path = writeCheckFile(t, test.body)
			}
			outer, inner = 0, 0
			var out, stderr bytes.Buffer
			args := append([]string{"serve", "--config", path}, test.flags...)
			if code := Run(t.Context(), args, &out, &stderr); code != 2 || !strings.Contains(stderr.String(), test.serveMessage) || (test.configPrefix && !strings.Contains(stderr.String(), "config "+path+":")) || outer != test.storeCalls || inner != 0 {
				t.Fatalf("serve exit=%d, store=%d, sqlite=%d, stderr=%s", code, outer, inner, stderr.String())
			}
			outer, inner = 0, 0
			want := test.checkCode
			if want == 0 {
				want = 3
			}
			code, stdout, diagnostic := checkRun(t, path, test.flags...)
			if code != want || stdout != "" || !strings.Contains(diagnostic, test.checkPath+":") || outer != 0 || inner != 0 {
				t.Fatalf("check exit=%d, store=%d, sqlite=%d, stdout=%q, stderr=%s", code, outer, inner, stdout, diagnostic)
			}
			if test.hidden != "" && strings.Contains(out.String()+stderr.String()+stdout+diagnostic, test.hidden) {
				t.Fatal("diagnostics included the rejected identity or credential")
			}
		})
	}
}

func TestConfigCheckDecodeBoundary(t *testing.T) {
	clearCheckApp(t)
	const secret = `fixture"key\example`
	t.Setenv("EXAMPLE_CREDENTIAL", secret)
	encodedSecret, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, body, diagnostic string }{
		{"syntax", `{"version":]`, "<root>: invalid JSON at byte"},
		{"truncated", `{"version":`, "<root>: incomplete JSON at byte"},
		{"trailing", `{"version":9} {}`, "<root>: expected exactly one JSON value"},
		{"unknown", `{"version":9,"workstream_defaults":{"review":{"unexpected":true}}}`, "workstream_defaults.review.unexpected: unknown field"},
		{"type", `{"version":9,"connectors":[{"kind":"http","allowed_prefixes":[false]}]}`, "connectors.0.allowed_prefixes.0: incorrect JSON type"},
		{"WIQL map type", `{"version":9,"connectors":[{"kind":"ado","wiql":{"ready":5}}]}`, "connectors.0.wiql.ready: incorrect JSON type"},
		{"Notion map type", `{"version":9,"connectors":[{"kind":"notion","status_map":{"claimed":5}}]}`, "connectors.0.status_map.claimed: incorrect JSON type"},
		{"secret map key", fmt.Sprintf(`{"version":9,"connectors":[{"kind":"notion","token_env":"EXAMPLE_CREDENTIAL","status_map":{%s:5}}]}`, encodedSecret), "connectors.0.status_map.[redacted]: incorrect JSON type"},
		{"collaborator type", `{"version":9,"workstreams":[{"Collaborators":[false]}]}`, "workstreams.0.collaborators: invalid configuration: expected a list of identities"},
		{"collaborator UTF-8", "{\"version\":9,\"workstreams\":[{\"collaborators\":[\"\xff\"]}]}", "workstreams.0.collaborators: invalid configuration: identities must be valid UTF-8"},
		{"member type", `{"version":9,"workstreams":[{"Members":[false]}]}`, "workstreams.0.members: invalid configuration: expected a list of identities"},
		{"member UTF-8", "{\"version\":9,\"workstreams\":[{\"members\":[\"\xff\"]}]}", "workstreams.0.members: invalid configuration: identities must be valid UTF-8"},
		{"trust type", `{"version":9,"workstream_defaults":{"review":{"trust":false}}}`, "workstream_defaults.review.trust: incorrect JSON type"},
		{"hold ask duration type", `{"version":9,"workstreams":[{"review":{"hold_ask_after":0}}]}`, "workstreams.0.review.hold_ask_after: incorrect JSON type"},
		{"duplicates", `{"version":9,"teams":[],"Teams":[]}`, "teams: invalid configuration"},
		{"link template UTF-8", checkFixture(`"workstreams":[{"name":"default","dispatch":[{"name":"build","runner":"runner","command":["true"],"link_template":"https://example.com/` + "\xff" + `/{task}"}]}]`), "workstreams.0.dispatch.0.link_template: invalid configuration: link_template must be valid UTF-8"},
		{"utf8 footer", "{\"version\":9,\"workstreams\":[{\"review\":{\"reply_footer\":\"\xff\"}}]}", "workstreams.0.review.reply_footer: invalid configuration"},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, stdout, diagnostic := checkRun(t, writeCheckFile(t, test.body), "--secret-file", "invalid.mount")
			if code != 3 || stdout != "" || !strings.HasPrefix(diagnostic, test.diagnostic) || strings.Count(diagnostic, "\n") != 1 {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, diagnostic)
			}
			if strings.Contains(diagnostic, secret) || strings.Contains(diagnostic, strings.Trim(strconv.Quote(secret), `"`)) || strings.Contains(diagnostic, string(encodedSecret[1:len(encodedSecret)-1])) {
				t.Fatal("decode diagnostic leaked a credential")
			}
		})
	}
	code, stdout, diagnostic := checkRun(t, writeCheckFile(t, "{\"version\":9,\"version\":1,\"actor\":\"\xff\"}"))
	if code != 0 || stdout != "configuration ok\n" || diagnostic != "" {
		t.Fatalf("accepted schema changed: %d %q %q", code, stdout, diagnostic)
	}
	code, _, diagnostic = checkRun(t, writeCheckFile(t, checkFixture(`"workstreams":[{"name":"example","review":{"fix_command":"invalid"},"review":null}]`)))
	if code != 3 || !strings.Contains(diagnostic, "workstreams.0.review.fix_command:") {
		t.Fatalf("overwritten invalid review was accepted: %d %q", code, diagnostic)
	}
	for _, args := range [][]string{{"config"}, {"config", "oops"}, {"config", "check"}, {"config", "check", "first", "second"}, {"config", "check", "--invalid", "file"}, {"config", "check", "--secret-files-only=oops", "file"}, {"config", "check", "--db"}} {
		if code := Run(t.Context(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit=%d", args, code)
		}
	}
}

func TestConfigCheckHoldAskAfter(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	body := checkFixture(`"workstream_defaults":{"review":{"hold_ask_after":"500ms"}},"workstreams":[{"name":"example","review":{"hold_ask_after":"169h","fix_command":"invalid"}}]`)
	code, stdout, diagnostic := checkRun(t, writeCheckFile(t, body))
	if code != 3 || stdout != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, diagnostic)
	}
	for _, field := range []string{"workstream_defaults.review.hold_ask_after", "workstreams.0.review.hold_ask_after", "workstreams.0.review.fix_command"} {
		if !strings.Contains(diagnostic, field+":") {
			t.Errorf("missing %s in %q", field, diagnostic)
		}
	}
}

func TestConfigCheckCollectsMemberAndLoopErrors(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	t.Setenv("EXAMPLE_CREDENTIAL", "tiny")
	body := checkFixture(checkSlack + `,"workstreams":[{"name":"default","members":[" invalid-member ","duplicate-member","duplicate-member","tiny-member"]}],` + strings.Replace(checkNotion, `"databases":["aabbccddeeff00112233445566778899"]`, `"databases":["invalid"]`, 1))
	path := writeCheckFile(t, body)
	code, out, diagnostic := checkRun(t, path, "--secret-files-only")
	if code != 3 || out != "" || strings.Count(diagnostic, "\nslack:") != 1 || strings.Contains(diagnostic, "slack.METRONOME_SLACK_BOT_TOKEN:") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, out, diagnostic)
	}
	for _, field := range []string{"connectors.0.databases.0", "workstreams.0.members.0", "workstreams.0.members.2", "workstreams.0.members.3"} {
		if !strings.Contains(diagnostic, field+":") {
			t.Errorf("missing path %s", field)
		}
	}
	for _, value := range []string{"invalid-member", "duplicate-member", "tiny"} {
		if strings.Contains(diagnostic, value) {
			t.Error("diagnostic included a rejected identity or credential")
		}
	}
}

func TestConfigCheckActorFallback(t *testing.T) {
	clearCheckApp(t)
	path := writeCheckFile(t, `{"version":1}`)
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("USER", "")
	if code, _, diagnostic := checkRun(t, path); code != 3 || !strings.HasPrefix(diagnostic, "actor:") {
		t.Fatalf("missing actor: %d %q", code, diagnostic)
	}
	for _, name := range []string{"USER", "METRONOME_ACTOR"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "example")
			if code, _, diagnostic := checkRun(t, path); code != 0 {
				t.Fatalf("fallback: %d %q", code, diagnostic)
			}
		})
	}
	if code := Run(t.Context(), []string{"--as", "example", "config", "check", path}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("--as: exit=%d", code)
	}
}

func TestConfigCheckMissingAndBlankCredentials(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	unsetSecretTestEnv(t, "EXAMPLE_CREDENTIAL")
	path := writeCheckFile(t, checkFixture(checkNotion+","+checkSlack))
	blankMount := writeSecretTestFile(t, "EXAMPLE_MOUNT", " \n")
	t.Setenv("METRONOME_DB", " \t")
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "  ")
	code, stdout, diagnostic := checkRun(t, path, "--db-env", "METRONOME_DB", "--secret-file", "EXAMPLE_MOUNT")
	if code != 3 || stdout != "" || strings.Contains(diagnostic, blankMount) {
		t.Fatalf("exit=%d stdout=%q", code, stdout)
	}
	for _, field := range []string{"--db-env", "--secret-file.0", "connectors.0.token_env", "slack.METRONOME_SLACK_BOT_TOKEN"} {
		if !strings.Contains(diagnostic, field+":") {
			t.Errorf("missing %s", field)
		}
	}
}

func TestConfigCheckCollectsAndRedacts(t *testing.T) {
	clearCheckApp(t)
	const mounted = `mounted"quote\example`
	const neutral = `neutral"quote\example`
	const dbPassword = `database"quote\example`
	const slack = "slack-fixture-credential"
	const app = "bad-fixture-app-key"
	mount := writeSecretTestFile(t, "EXAMPLE_MOUNT", mounted)
	t.Setenv("EXAMPLE_AUTH", neutral)
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", slack)
	t.Setenv("METRONOME_DB", "postgres://example:"+strings.NewReplacer(`\`, "%5C", `"`, "%22").Replace(dbPassword)+"@example.com/board")
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "not-a-number")
	t.Setenv(appKeyEnv, app)
	t.Setenv("METRONOME_GITHUB_API_URL", "not-a-url")
	t.Setenv("USER", "")
	t.Setenv("METRONOME_ACTOR", "")
	t.Setenv("EXAMPLE_BLANK", "  ")
	unsetSecretTestEnv(t, "EXAMPLE_MISSING")
	body := fmt.Sprintf(`{"version":9,
        "branding":{"name":"","logo":%q,"favicon":%q,"theme":%q},
        "auth":{"issuer":"invalid","audience":"","actor_claim":"email","require_email_verified":true,"trusted_proxies":[%q],"actor_domain":"invalid/path"},
        "slack":{"email_domains":[],"every":"0s"},"board_url":"https://example.com/",
        "workstream_defaults":{"review":{"ready_requires":"invalid","fix_command":"invalid","quiet_period":"-1s","trust":[]},"merge":{"on_conflict":"invalid","on_behind":"invalid"},"limits":{"release":-1,"ready":-1}},
        "connectors":[{"name":"notion","kind":"notion","databases":["invalid"],"token_env":"EXAMPLE_AUTH","publish":true,"status_map":{"z":%q,%q:"fixture","a":"fixture"}},
            {"name":"github","kind":"github","instance":"invalid space","repos":["invalid"],"projects":["acme/1"]},
            {"name":"http","kind":"http","allowed_prefixes":["invalid"],"token_envs":["EXAMPLE_BLANK","EXAMPLE_MISSING"]}],
        "github_poll":{"every":"0s","review_page_budget":0}}`, mounted, slack, dbPassword, neutral, app, neutral)
	path := writeCheckFile(t, body)
	flags := []string{"--secret-file", "EXAMPLE_MOUNT", "--secret-file", "bad.mount", "--db-env", "METRONOME_DB"}
	code, stdout, diagnostic := checkRun(t, path, flags...)
	if code != 3 || stdout != "" {
		t.Fatalf("exit=%d; stdout=%q", code, stdout)
	}
	for _, field := range []string{
		"version", "actor", "branding.name", "branding.logo", "branding.favicon", "branding.theme", "auth.issuer", "auth.audience", "auth.trusted_proxies.0", "auth.actor_domain", "slack.every", "slack.email_domains",
		"workstream_defaults.review.ready_requires", "workstream_defaults.review.fix_command", "workstream_defaults.review.quiet_period", "workstream_defaults.review.trust", "workstream_defaults.merge.on_conflict", "workstream_defaults.merge.on_behind", "workstream_defaults.limits.ready", "workstream_defaults.limits.release",
		"connectors.0.databases.0", "connectors.0.status_map.a", "connectors.0.status_map.[redacted]", "connectors.0.status_map.z", "connectors.1.instance", "connectors.1.repos.0", "connectors.2.allowed_prefixes.0", "connectors.2.token_envs.0", "connectors.2.token_envs.1",
		"github_poll.every", "github_poll.review_page_budget", "METRONOME_GITHUB_APP_ID", "METRONOME_GITHUB_APP_INSTALLATION_ID", appKeyEnv, "METRONOME_GITHUB_API_URL", "--secret-file.1",
	} {
		if !strings.Contains(diagnostic, field+":") {
			t.Errorf("missing path %s", field)
		}
	}
	if strings.Contains(diagnostic, "connectors.1.assignee:") {
		t.Error("App-dependent check ran with unavailable App")
	}
	if strings.Index(diagnostic, "status_map.a:") >= strings.Index(diagnostic, "status_map.z:") || strings.Index(diagnostic, "limits.ready:") >= strings.Index(diagnostic, "limits.release:") {
		t.Error("diagnostics not in deterministic field order")
	}
	for _, secret := range []string{mounted, neutral, dbPassword, slack, app, mount} {
		quoted := strconv.Quote(secret)
		encoded, _ := json.Marshal(secret)
		for _, form := range []string{secret, quoted[1 : len(quoted)-1], string(encoded[1 : len(encoded)-1])} {
			if strings.Contains(stdout+diagnostic, form) {
				t.Error("credential or mount path leaked")
			}
		}
	}
	if strings.Contains(diagnostic, "github app:") {
		t.Error("startup banner leaked into pre-check")
	}
	_, _, again := checkRun(t, path, flags...)
	if diagnostic != again {
		t.Error("diagnostics changed across identical invocations")
	}
}

func TestConfigCheckShortNeutralNotionCredentialVetoesLoopPolicy(t *testing.T) {
	clearCheckApp(t)
	const token = "tiny"
	body := checkFixture(strings.Replace(checkNeutralNotion, `"token_env":`, `"publish":true,"status_map":{"claimed":"tiny"},"token_env":`, 1))
	path := writeCheckFile(t, body)
	for _, mounted := range []bool{false, true} {
		var flags []string
		if mounted {
			writeSecretTestFile(t, "EXAMPLE_NOTION", token)
			flags = []string{"--secret-file", "EXAMPLE_NOTION"}
		} else {
			t.Setenv("EXAMPLE_NOTION", token)
		}
		code, stdout, diagnostic := checkRun(t, path, flags...)
		if code != 3 || stdout != "" || !strings.Contains(diagnostic, "connectors.0.status_map.claimed:") || strings.Contains(diagnostic, token) {
			t.Errorf("mounted=%t: exit=%d, stdout=%q, stderr=%q", mounted, code, stdout, diagnostic)
		}
	}
}

func TestConfigCheckUnrelatedShortNeutralMountDoesNotVetoLoopPolicy(t *testing.T) {
	clearCheckApp(t)
	writeSecretTestFile(t, "EXAMPLE_VALUE", "tiny")
	path := writeCheckFile(t, checkFixture(`"connectors":[{"name":"tiny","kind":"http","allowed_prefixes":["https://example.com/"]}]`))
	if code, stdout, diagnostic := checkRun(t, path, "--secret-file", "EXAMPLE_VALUE"); code != 0 || stdout != "configuration ok\n" || diagnostic != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, diagnostic)
	}
}

func TestConfigCheckRuntimeLoopParameterNotionVeto(t *testing.T) {
	clearCheckApp(t)
	path := writeCheckFile(t, checkFixture(checkNeutralNotion+`,"commands":[{"name":"backlog","kind":"intake","command":["example"],"params":[{"name":"project","pattern":".+","required":true}]}]`))
	for _, mode := range []struct {
		name string
		all  bool
	}{{"serve", false}, {"check", true}} {
		for _, test := range []struct{ name, token, value string }{
			{"short", "tiny", "feed-tiny"},
			{"long", "opaque-key", "feed-opaque-key"},
			{"equal to redaction mask", "[redacted]", "[redacted]"},
		} {
			t.Run(mode.name+"/"+test.name, func(t *testing.T) {
				t.Setenv("EXAMPLE_NOTION", test.token)
				a := &app{client: &api.Client{Actor: "example"}, auth: &appAuth{getenv: os.Getenv}, errOut: io.Discard}
				if err := a.prepareServe([]string{"--config", path}); err != nil {
					t.Fatal(err)
				}
				prepared, err := a.validateBeforeDB(a.startup, &validation.Issues{All: mode.all})
				var wantErr error
				if mode.all && len(test.token) < minSecretLength {
					wantErr = errShortNotionBearer
				}
				if err != wantErr {
					t.Fatalf("pre-DB validation: got %v, want %v", err, wantErr)
				}
				validate := func(value string) error {
					return prepared.registry.ValidateLoop("default", "feed", "intake", "backlog", map[string]string{"project": value})
				}
				if err := validate("safe-project"); err != nil {
					t.Fatalf("safe parameter refused: %v", err)
				}
				if err := validate(test.value); err == nil || !strings.Contains(err.Error(), "invalid parameter project") || strings.Contains(err.Error(), test.token) {
					t.Fatal("expected an invalid parameter error without the bearer")
				}
			})
		}
	}
}

type checkNetworkSpy struct {
	transport, git, pull atomic.Int32
}

func (spy *checkNetworkSpy) RoundTrip(*http.Request) (*http.Response, error) {
	spy.transport.Add(1)
	return nil, errors.New("transport probe")
}

func (spy *checkNetworkSpy) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	spy.git.Add(1)
	return nil, errors.New("GitHub probe")
}

func (spy *checkNetworkSpy) PR(context.Context, string, int) (*github.PullRequest, error) {
	spy.pull.Add(1)
	return nil, errors.New("PR probe")
}

func (spy *checkNetworkSpy) LabelledPRs(context.Context, string, string) ([]github.LabelledPR, error) {
	spy.pull.Add(1)
	return nil, errors.New("labelled PR probe")
}

func TestConfigCheckIsolation(t *testing.T) {
	clearCheckApp(t)
	oldStore, oldSQLite, oldLoops := serveOpenStore, openSQLite, serveInstanceLoops
	oldNew, oldRun := serveSuperviseNew, serveSuperviseRun
	t.Cleanup(func() {
		serveOpenStore, openSQLite, serveInstanceLoops = oldStore, oldSQLite, oldLoops
		serveSuperviseNew, serveSuperviseRun = oldNew, oldRun
	})
	var stores, sqlite, loops, supervisors, runs atomic.Int32
	serveOpenStore = func(ctx context.Context, db string) (eventStore, string, error) {
		stores.Add(1)
		return oldStore(ctx, db)
	}
	openSQLite = func(ctx context.Context, db string) (*store.SQLite, error) {
		sqlite.Add(1)
		return oldSQLite(ctx, db)
	}
	serveInstanceLoops = func(local *app, cfg instance.Config) []supervise.Loop {
		loops.Add(1)
		return oldLoops(local, cfg)
	}
	serveSuperviseNew = func(ctx context.Context, options supervise.Options) *supervise.Supervisor {
		supervisors.Add(1)
		return oldNew(ctx, options)
	}
	serveSuperviseRun = func(ctx context.Context, loops []supervise.Loop, options supervise.Options) {
		runs.Add(1)
		oldRun(ctx, loops, options)
	}
	for _, database := range []string{"sqlite", "postgres"} {
		t.Run(database, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
			if err != nil {
				t.Fatal(err)
			}
			var accepts atomic.Int32
			firstDial, listenerDone := make(chan string, 1), make(chan struct{})
			go func() {
				defer close(listenerDone)
				for {
					accepted, err := listener.AcceptTCP()
					if err != nil {
						return
					}
					if accepts.Add(1) == 1 {
						firstDial <- accepted.RemoteAddr().String()
					}
					accepted.Close()
				}
			}()
			defer func() { listener.Close(); <-listenerDone }()
			setCheckApp(t)
			t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "fixture-slack-credential")
			t.Setenv("EXAMPLE_HTTP_ACCESS", "fixture-http-credential")

			dir := t.TempDir()
			script := filepath.Join(dir, "sentinel")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'ran\\n' > \"$1\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			command := func(kind string) string { return fmt.Sprintf(`[%q,%q]`, script, filepath.Join(dir, kind)) }
			body := fmt.Sprintf(`{"version":1,"actor":"example","branding":{"name":"Example"},
                "workstream_defaults":{"limits":{"ready":4},"review":{"fix_command":"/fix"}},
                "auth":{"issuer":%q,"audience":"board","actor_claim":"email","require_email_verified":true},
                "board_url":%q,"slack":{"email_domains":["example.com"]},
                "connectors":[{"name":"http","kind":"http","allowed_prefixes":[%q],"token_envs":["EXAMPLE_HTTP_ACCESS"]}],
                "workstreams":[{"name":"example","intake":{"every":"1m","command":%s},"manager":{"every":"1m","command":%s},
                  "notify":{"every":"1m","command":%s},"publish":[{"name":"publisher","every":"1m","command":%s}],
                  "dispatch":[{"name":"builder","runner":"example","command":%s}]}],
                "teams":[{"name":"example","repos":["acme/app"],"channel":"#example","mention":"@example","since":"2024-01-01T00:00:00Z"}],
                "team_notify":{"every":"1m","command":%s},"github_poll":{"every":"1m","adopt_repos":["acme/app"]}}`,
				server.URL, server.URL+"/board", server.URL+"/feed/", command("intake"), command("manager"),
				command("notify"), command("publish"), command("dispatch"), command("team_notify"))
			path := writeCheckFile(t, body)
			dbPath := filepath.Join(dir, "absent.sqlite")
			flags := []string{"--db", dbPath}
			if database == "postgres" {
				t.Setenv("METRONOME_DB", "postgres://example@"+listener.Addr().String()+"/board")
				flags = []string{"--db-env", "METRONOME_DB"}
			}
			spy := &checkNetworkSpy{}
			client := &http.Client{Transport: spy}
			var stdout, stderr bytes.Buffer
			before := slices.Sorted(slices.Values(os.Environ()))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			code := RunWithDeps(ctx, append(append([]string{"config", "check"}, flags...), path), &stdout, &stderr, Deps{HTTP: client, GitHub: spy, PullRequests: spy})
			if code != 0 || stdout.String() != "configuration ok\n" || stderr.Len() != 0 {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			if !slices.Equal(before, slices.Sorted(slices.Values(os.Environ()))) {
				t.Fatal("check mutated environment")
			}
			for _, counter := range []*atomic.Int32{&stores, &sqlite, &loops, &supervisors, &runs, &requests, &accepts, &spy.transport, &spy.git, &spy.pull} {
				if counter.Load() != 0 {
					t.Fatal("check crossed a runtime boundary")
				}
			}
			if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
				t.Fatal("check touched the SQLite path")
			}
			for _, kind := range []string{"intake", "manager", "notify", "publish", "dispatch", "team_notify"} {
				marker := filepath.Join(dir, kind)
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("%s ran during check", kind)
				}
				if err := exec.CommandContext(ctx, script, marker).Run(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("%s detector did not observe execution", kind)
				}
			}

			request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			_, _ = client.Do(request)
			_, _ = spy.PRForBranch(ctx, "acme/app", "example")
			_, _ = spy.PR(ctx, "acme/app", 1)
			_, _ = spy.LabelledPRs(ctx, "acme/app", "example")
			if requests.Load() != 1 || spy.transport.Load() != 1 || spy.git.Load() != 1 || spy.pull.Load() != 2 {
				t.Fatal("network spies failed positive controls")
			}
			dial, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer dial.Close()
			select {
			case address := <-firstDial:
				if address != dial.LocalAddr().String() || accepts.Load() != 1 {
					t.Fatal("check dialed the PostgreSQL listener before calibration")
				}
			case <-ctx.Done():
				t.Fatal("listener did not observe calibration dial")
			}
		})
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	calibratedRun := serveSuperviseRun
	var started atomic.Bool
	serveSuperviseRun = func(ctx context.Context, loops []supervise.Loop, options supervise.Options) {
		calibratedRun(ctx, append(loops, supervise.Loop{Name: "calibration", Every: time.Hour, Round: func(context.Context) error {
			started.Store(true)
			cancel()
			return nil
		}}), options)
	}
	path := writeCheckFile(t, checkBase)
	code := Run(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--config", path, "--db", filepath.Join(t.TempDir(), "calibration.sqlite")}, io.Discard, io.Discard)
	if code != 0 || !started.Load() || stores.Load() != 1 || sqlite.Load() != 1 || loops.Load() != 1 || supervisors.Load() != 1 || runs.Load() != 1 {
		t.Fatalf("serve did not exercise production boundaries: exit=%d store=%d sqlite=%d loops=%d new=%d run=%d", code, stores.Load(), sqlite.Load(), loops.Load(), supervisors.Load(), runs.Load())
	}
}

func TestConfigCheckAutoMergePolicyOffline(t *testing.T) {
	for _, scope := range []string{"workstream_defaults", "workstreams"} {
		field := `"workstream_defaults":{"merge":{"auto_tiers":[4],"approvers":["bad/login"],"auto_merge_delay":"0s"}}`
		if scope == "workstreams" {
			field = `"workstreams":[{"name":"team","merge":{"auto_tiers":[4],"approvers":["bad/login"],"auto_merge_delay":"0s"}}]`
		}
		file := writeCheckFile(t, checkFixture(field))
		code, out, errOut := checkRun(t, file)
		if code == 0 {
			t.Fatal(out, errOut)
		}
		for _, key := range []string{"auto_tiers", "approvers", "auto_merge_delay"} {
			if !strings.Contains(out+errOut, key) {
				t.Fatal(out, errOut)
			}
		}
	}
	file := writeCheckFile(t, checkFixture(`"workstream_defaults":{"merge":{"auto_tiers":[1,3],"approvers":["example[bot]"],"auto_merge_delay":"1s"}}`))
	if code, out, errOut := checkRun(t, file); code != 0 {
		t.Fatal(out, errOut)
	}
}

func TestConfigCheckSliceTypesAndPublisherDBEnv(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	const profile = `"connectors":[{"name":"boards","kind":"ado","instance":"team","assignee":"team@example.com","org":"https://dev.azure.com/example","projects":["Team"],"slice_types":`
	for _, test := range []struct {
		types string
		valid bool
	}{{`["Product Backlog Item","Task"]`, true}, {`[]`, true}, {`["Task","task"]`, false}, {`["-Task"]`, false}, {`["claimed"]`, false}} {
		path := writeCheckFile(t, checkFixture(profile+test.types+`}]`))
		code, out, diagnostic := checkRun(t, path)
		if (code == 0) != test.valid {
			t.Fatalf("%s: %d %s %s", test.types, code, out, diagnostic)
		}
		if !test.valid && !strings.Contains(out+diagnostic, "slice_types") {
			t.Fatal(out, diagnostic)
		}
	}
	path := writeCheckFile(t, checkBase)
	for _, name := range []string{"METRONOME_PUBLISH_ROUND", "METRONOME_PUBLISHER_ADOPTED_AWAY", "METRONOME_PUBLISHER_CONFIG", "METRONOME_BOARD_URL"} {
		for _, variant := range []string{name, strings.ToLower(name)} {
			code, out, diagnostic := checkRun(t, path, "--db-env", variant)
			if code == 0 || !strings.Contains(out+diagnostic, "reserved --db-env") {
				t.Fatalf("%s: %d %s %s", variant, code, out, diagnostic)
			}
		}
	}
}

func TestConfigCheckShortConnectorBearerDiagnostic(t *testing.T) {
	clearCheckApp(t)
	for _, bearer := range []string{"xyz", "contain", "token", "con"} {
		t.Run(bearer, func(t *testing.T) {
			t.Setenv("EXAMPLE_NOTION", bearer)
			path := writeCheckFile(t, checkFixture(checkNeutralNotion))
			code, stdout, diagnostic := checkRun(t, path)
			const want = "connectors.0.token_env: Notion token environment variable must contain at least 8 bytes\n"
			// This is fixed diagnostic prose, never an interpolation of the bearer.
			// Even bearers overlapping its words must leave the problem readable.
			if code != 3 || stdout != "" || diagnostic != want {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, diagnostic)
			}
			if bearer == "xyz" && strings.Contains(diagnostic, bearer) {
				t.Fatal("diagnostic exposed the bearer")
			}
		})
	}
}

func TestConfigCheckDroppedPRClosedWindow(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	for _, value := range []string{"omitted", "168h", "1s", "1000ms", "1.5m", "", "bad", "0s", "-1s", "1ms", "1500ms", "999999999999999h"} {
		t.Run(value, func(t *testing.T) {
			field := ""
			if value != "omitted" {
				field = fmt.Sprintf(`,"dropped_pr_closed_window":%q`, value)
			}
			path := writeCheckFile(t, checkFixture(`"github_poll":{"every":"1m"`+field+`}`))
			code, stdout, stderr := checkRun(t, path)
			valid := value == "omitted" || value == "168h" || value == "1s" || value == "1000ms" || value == "1.5m"
			if valid {
				if code != 0 {
					t.Fatal(code, stdout, stderr)
				}
			} else if code != 3 || !strings.Contains(stderr, "github_poll.dropped_pr_closed_window") || !strings.Contains(stderr, "positive whole-second Go duration") {
				t.Fatal(code, stdout, stderr)
			}
		})
	}
}

func TestConfigCheckCLISignInParity(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	for _, tc := range []struct{ fields, field string }{
		{`"cli_sign_in":"unknown"`, "cli_sign_in"},
		{`"cli_sign_in":"device","cli_code_client_id":"code-cli"`, "cli_code_client_id"},
		{`"client_id":"","cli_sign_in":"code"`, "client_id"},
		{`"client_id":"","cli_code_client_id":"code-cli"`, "client_id"},
		{`"cli_sign_in":"code","scopes":["profile"]`, "scopes"},
		{`"cli_code_client_id":"board","board_client_id":"board","board_origin":"https://board.example.com"`, "cli_code_client_id"},
		{`"cli_code_client_id":"code cli"`, "cli_code_client_id"},
		{`"cli_code_client_id":"code\ncli"`, "cli_code_client_id"},
		{`"idp_hint":" "`, "idp_hint"},
		{`"idp_hint":"example\n","idp_hint_param":"domain_hint"`, "idp_hint"},
		{`"idp_hint_param":"domain_hint"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"state"`, "idp_hint_param"},
		{`"idp_hint":"example"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"request"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"request_uri"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"id_token_hint"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"login_hint"`, "idp_hint_param"},
		{`"idp_hint":"example","idp_hint_param":"claims"`, "idp_hint_param"},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			path := writeCheckFile(t, checkFixture(`"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":"device-cli",`+tc.fields+`}`))
			if code, out, diag := checkRun(t, path); code == 0 || !strings.Contains(out+diag, "auth."+tc.field) {
				t.Fatalf("check=%d %s %s", code, out, diag)
			}
			database := filepath.Join(t.TempDir(), "metronome.db")
			var output bytes.Buffer
			if code := Run(t.Context(), []string{"serve", "--config", path, "--db", database, "--addr", "127.0.0.1:invalid"}, &output, &output); code == 0 || !strings.Contains(output.String(), "auth") {
				t.Fatalf("serve=%d %s", code, output.String())
			}
			if _, err := os.Stat(database); !os.IsNotExist(err) {
				t.Fatal("invalid auth reached database startup")
			}
		})
	}
	for _, fields := range []string{``, `,"cli_sign_in":"code"`, `,"cli_code_client_id":"code-cli"`, `,"cli_sign_in":"device"`, `,"idp_hint":"example","idp_hint_param":"domain_hint"`} {
		path := writeCheckFile(t, checkFixture(`"auth":{"issuer":"https://issuer.example.com","audience":"metronome","actor_claim":"email","client_id":"device-cli"`+fields+`}`))
		if code, out, diag := checkRun(t, path); code != 0 {
			t.Fatalf("valid check=%d %s %s", code, out, diag)
		}
	}
}

func TestConfigCheckMembersWarning(t *testing.T) {
	clearCheckApp(t)
	for _, members := range []string{`[]`, `["sam"]`} {
		t.Run(members, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(checkFixture(`"workstreams":[{"name":"team","members":`+members+`}]`)), 0600); err != nil {
				t.Fatal(err)
			}
			code, out, diagnostic := checkRun(t, path)
			if code != 0 || !strings.Contains(out, "configuration ok") || strings.Contains(diagnostic, "no longer grants") != (members != `[]`) {
				t.Fatalf("%d %s %s", code, out, diagnostic)
			}
		})
	}
}

func TestConfigCheckAndServeRejectReservedCollaborators(t *testing.T) {
	clearCheckApp(t)
	for _, test := range []struct{ name, fields, actor string }{
		{"poll", `"github_poll":{"actor":"poller","every":"1h"},`, "poller"},
		{"publisher", ``, "publisher"},
		{"manager", ``, "manager"},
		{"notify", ``, "notify"},
		{"team notify", `"team_notify":{"actor":"team-notifier","every":"1h","command":["true"]},`, "team-notifier"},
		{"Slack", checkSlack + `,`, "metronome"},
	} {
		t.Run(test.name, func(t *testing.T) {
			loop := ""
			switch test.name {
			case "publisher":
				loop = `,"publish":[{"name":"example","actor":"publisher","every":"1h","command":["true"]}]`
			case "manager":
				loop = `,"manager":{"actor":"manager","every":"1h","command":["true"]}`
			case "notify":
				loop = `,"notify":{"actor":"notify","every":"1h","command":["true"]}`
			}
			path := writeCheckFile(t, checkFixture(test.fields+`"workstreams":[{"name":"team","collaborators":["`+test.actor+`"]`+loop+`}]`))
			code, _, diagnostic := checkRun(t, path)
			if code != 3 || !strings.Contains(diagnostic, "workstreams.0.collaborators.0") {
				t.Fatalf("check %d %s", code, diagnostic)
			}
			var out, errOut bytes.Buffer
			if code = Run(t.Context(), []string{"serve", "--config", path}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "reserved collaborator identity") {
				t.Fatalf("serve %d %s", code, errOut.String())
			}
		})
	}
}

func TestConfigCheckDispatchTokenActiveApp(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	setCheckApp(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	t.Setenv("METRONOME_GITHUB_API_URL", server.URL)
	for _, fields := range []string{
		`"commands":[{"name":"build","kind":"dispatch","command":["example"],"github_token":{"permissions":{"actions":"read"}}}]`,
		`"workstreams":[{"name":"example","dispatch":[{"name":"build","runner":"example","command":["example"],"github_token":{"permissions":{"contents":"read"}}}]}]`,
		`"workstreams":[{"name":"example","dispatch":[{"name":"build","runner":"example","command":["example"],"github_token":{"permissions":{"contents":"read"}},"link_template":"https://example.com/tasks/{task}?run={run}"}]}]`,
	} {
		path := writeCheckFile(t, checkFixture(fields))
		code, out, stderr := checkRun(t, path)
		if code != 0 {
			t.Fatalf("active App rejected: %d %s %s", code, out, stderr)
		}
		var log bytes.Buffer
		if code := Run(t.Context(), []string{"serve", "--config", path, "--db", "host=example.com"}, io.Discard, &log); code != 2 || !strings.Contains(log.String(), "expected an SQLite file path") {
			t.Fatal("serve rejected before App loading", code, log.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatal("offline configuration check contacted GitHub")
	}
}

func TestConfigCheckDispatcherLinkTemplate(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	for _, raw := range []string{"", "https://example.com/{task}?run={run}&slice={slice}", "http://localhost:8080/{task}", "http://example.com/private-template", "https://example.com/#", "https://{task}/"} {
		encoded, _ := json.Marshal(raw)
		body := checkFixture(`"workstreams":[{"name":"default","dispatch":[{"name":"build","runner":"runner","command":["true"],"link_template":` + string(encoded) + `}]}]`)
		code, out, errout := checkRun(t, writeCheckFile(t, body))
		valid := raw == "" || strings.HasPrefix(raw, "https://example.com/{") || strings.HasPrefix(raw, "http://localhost")
		if valid {
			if code != 0 {
				t.Fatalf("valid config: %d %s %s", code, out, errout)
			}
		} else if code != 3 || !strings.Contains(out+errout, "workstreams.0.dispatch.0.link_template") || strings.Contains(out+errout, raw) {
			t.Fatalf("invalid diagnostic: %d %s %s", code, out, errout)
		}
	}
}
